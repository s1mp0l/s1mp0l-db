# S1MP0L Database

A PostgreSQL-inspired relational database written in Go from scratch to learn database internals, with ACID guarantees built in from the start.

**Status:** milestones M0–M7 of the [roadmap](docs/ROADMAP.md) are done: storage, buffer pool, heap tables, a write-ahead log with crash recovery, transactions with MVCC (Read Committed / Repeatable Read, row and table locks, deadlock detection), system catalogs with transactional DDL, a SQL engine (parser, analyzer, Volcano executor, sessions with PostgreSQL transaction semantics), and a network server speaking the PostgreSQL wire protocol, so `psql`, `pgx` and other PostgreSQL clients can connect, and B+tree indexes (`CREATE INDEX`, enforced `PRIMARY KEY` / `UNIQUE`, index scans). Richer queries are next (M8). Standard library only (pgx is used by tests), Go 1.24.

## What's Already Implemented ✅

All code lives under `internal/` (commands under `cmd/`):

| Milestone | Package | What it does |
|---|---|---|
| M0 | `storage/vfs` | File system interface: real OS files, and an in-memory FS that simulates crashes (lost unsynced writes, torn writes) and I/O faults |
| M0 | `storage/page` | 8 KB slotted pages in PostgreSQL's layout: header with LSN and CRC32C checksum, line pointers, tuples from the end |
| M1 | `storage/smgr` | Storage manager: one file per relation fork (main, FSM), 1 GB segments, extend/read/write/truncate, fsync tracking |
| M1 | `buffer` | Shared buffer pool: clock-sweep eviction, pins, content locks, WAL-before-data rule, hint-bit torn-page hook |
| M2 | `types` | `bool, int4, int8, float8, text, varchar, timestamp` with PostgreSQL text I/O |
| M2 | `access/tuple` | Heap tuple format with MVCC header (`xmin, xmax, cid, ctid, infomask`) and NULL bitmap |
| M2 | `access/heap`, `access/fsm` | Heap tables: insert, fetch by TID, update (ctid chains), delete/lock (xmax), sequential scan, free space map |
| M3 | `wal` | Write-ahead log storage: CRC-protected records, segments, group commit, torn-tail detection |
| M3 | `xlog` | Control file, WAL insertion with full-page images, checkpoints, crash recovery (redo), resource managers |
| M3 | `access/heap` (`wal.go`) | Heap changes WAL-logged and replayed; relation creation logged |
| M4 | `lock` | Heavyweight lock manager: PostgreSQL's eight table lock modes, transaction and tuple locks, FIFO queues, deadlock detection |
| M4 | `txn` | Transaction manager: 64-bit XIDs, WAL-logged commit log, commit/abort, snapshots, MVCC visibility rules, hint bits |
| M4 | `access/table` | Transactional table access: insert, scan, update, delete, `SELECT FOR UPDATE` (NOWAIT, SKIP LOCKED), write-conflict waits, EvalPlanQual re-check in Read Committed, serialization failures in Repeatable Read |
| M4 | `errs` | Errors with PostgreSQL SQLSTATE codes (40001, 40P01, 25P02, ...) |
| M5 | `sql/ast`, `sql/parser` | SQL lexer, AST and recursive-descent parser (PostgreSQL syntax) |
| M5 | `catalog` | System catalogs as heap tables (`pg_class`, `pg_attribute`, `pg_type`, `pg_namespace`, `pg_attrdef`, `pg_constraint`, `pg_index`, `pg_database`), bootstrap, transactional `CREATE TABLE` / `DROP TABLE`, orphaned-file cleanup |
| M5 | `sql/expr` | Typed expressions: PostgreSQL type resolution and coercion rules, three-valued logic, built-in operators and functions |
| M5 | `sql/analyzer`, `sql/plan` | Semantic analysis against the catalog (names, aliases, `*`, types, defaults, constraints) producing plan trees |
| M5 | `sql/exec` | Volcano executor: seq scan, filter, projection, nested-loop joins, sort, distinct, limit, set operations, `FOR UPDATE`, insert/update/delete with `RETURNING`, `NOT NULL` / `CHECK` enforcement |
| M5 | `sql/session` | Sessions: autocommit, `BEGIN`/`COMMIT`/`ROLLBACK`, failed-transaction (25P02) handling, isolation levels, `SET`/`SHOW`, command tags, notices |
| M5 | `cmd/s1mp0l` | Embedded `psql`-like shell (`\dt`, `\d`, aligned output) |
| M5 | `test/sqllogic` | sqllogictest-style runner (with multi-session isolation tests) and SQL test files |
| M6 | `server/pgwire` | PostgreSQL wire protocol v3 server: startup (SSL declined, trust/password/MD5/SCRAM-SHA-256 auth, ParameterStatus, BackendKeyData), simple query with implicit transactions, extended query (Parse/Bind/Describe/Execute with row limits, text and binary formats), SQLSTATE errors and notices, CancelRequest, connection limit, graceful shutdown |
| M6 | `sql/session` (`extended.go`) | Prepared statements with parameter type inference, `ExecSimple` (multi-statement strings in one implicit transaction), `DEALLOCATE`, `DISCARD` |
| M6 | `cmd/s1mp0ld` | The database server: TCP and Unix-socket listeners, checkpoint and clean shutdown on SIGINT/SIGTERM |
| M7 | `access/btree` | B+tree access method: Lehman–Yao B-link tree (right-links, high keys, concurrent descents without lock coupling), heap TID as tie-breaker, WAL-logged splits with incomplete-split repair, race-free unique-insert protocol, sorted bottom-up build, ordered scans with bounds, structural verifier |
| M7 | `catalog`, `access/table`, `sql/analyzer`, `sql/exec` | `pg_index`, transactional `CREATE [UNIQUE] INDEX` / `DROP INDEX`, `PRIMARY KEY` / `UNIQUE` backed by unique indexes (MVCC-aware checks, 23505 with PostgreSQL's messages), index maintenance on every new row version, index scans for `=`, `<`, `<=`, `>`, `>=`, `BETWEEN`, `IS NULL` on index prefixes (also for `UPDATE`/`DELETE`/`FOR UPDATE`), `EXPLAIN` with `Index Scan ... Index Cond`, an amcheck-like heap↔index verifier |

Durability is tested end to end in `internal/test/crash`: randomized crashes with torn writes (including crashes during recovery) and real `kill -9` of a child process. After recovery every acknowledged change is present and every page passes its checksum. Concurrent bank transfers survive the same crashes with the total balance intact, every acknowledged commit present and no transaction half-applied; random SQL workloads (DDL, DML, committed and rolled-back blocks) recover to exactly their committed state, and concurrent workloads on tables with primary keys, unique constraints and secondary indexes (with `CREATE`/`DROP INDEX` in the mix) recover with every index consistent with its table (checked by the verifier) and unique keys unique. The isolation tests in `access/table` and the SQL isolation scenarios in `internal/test/sqllogic/testdata/isolation.slt` mirror PostgreSQL's documented behaviour at each level.

### SQL supported so far

`CREATE TABLE [IF NOT EXISTS]` (`NOT NULL`, `DEFAULT`, `CHECK`, `PRIMARY KEY`, `UNIQUE`), `DROP TABLE [IF EXISTS]`, `CREATE [UNIQUE] INDEX [IF NOT EXISTS] [name] ON t [USING btree] (col [ASC|DESC] [NULLS FIRST|LAST], ...)`, `DROP INDEX [IF EXISTS]`, `INSERT ... VALUES / SELECT / DEFAULT VALUES`, `UPDATE ... SET ... WHERE`, `DELETE ... WHERE`, `RETURNING`, `SELECT [DISTINCT [ON]] ... FROM` tables, subqueries and `[INNER|LEFT|RIGHT|CROSS] JOIN ... ON` / comma joins `WHERE ... ORDER BY ... LIMIT/OFFSET [FOR UPDATE [NOWAIT|SKIP LOCKED]]`, `VALUES`, `UNION/INTERSECT/EXCEPT [ALL]`, `EXPLAIN`, `BEGIN/START TRANSACTION [ISOLATION LEVEL ...] [READ ONLY]`, `COMMIT/END`, `ROLLBACK/ABORT`, `SET TRANSACTION`, `SET/RESET/SHOW` for a few settings (`transaction_isolation`, `default_transaction_isolation`, `statement_timeout`, ...), `DEALLOCATE`, `DISCARD`. The catalogs are queryable (`SELECT relname FROM pg_class`). Aggregates, `GROUP BY` and subquery expressions come with M8.

## How to Run

```bash
# requires Go 1.24+ (https://go.dev/dl/)

# Embedded SQL shell on a data directory (created on first use)
go run ./cmd/s1mp0l -D s1mp0l-data
go run ./cmd/s1mp0l -D s1mp0l-data -c "CREATE TABLE t (id int PRIMARY KEY, note text); INSERT INTO t VALUES (1, 'hi')"
go run ./cmd/s1mp0l -D s1mp0l-data -f script.sql

# The server (PostgreSQL wire protocol); Ctrl-C / SIGTERM shuts it down cleanly
go run ./cmd/s1mp0ld -D s1mp0l-data -listen 127.0.0.1:5432
#   optional: -unix /tmp (socket /tmp/.s.PGSQL.5432), -max-connections 100,
#             -auth scram-sha-256 -users alice:secret,bob:pw (default: trust)

# Connect with psql (the database is called "postgres"; any user name with trust auth)
psql -h 127.0.0.1 -p 5432 -U alice -d postgres
# or from Go with pgx: pgx.Connect(ctx, "postgres://alice@127.0.0.1:5432/postgres?sslmode=disable")

# Tests (the race detector needs cgo)
go test ./...
go test -race -short ./...
```

Example session (embedded shell; the same statements work in `psql` connected to `s1mp0ld`):

```
s1mp0l=> CREATE TABLE accounts (id int PRIMARY KEY, owner text NOT NULL, balance float8 DEFAULT 0 CHECK (balance >= 0));
CREATE TABLE
s1mp0l=> INSERT INTO accounts VALUES (1, 'alice', 100), (2, 'bob', DEFAULT);
INSERT 0 2
s1mp0l=> SELECT * FROM accounts ORDER BY id;
 id | owner | balance
----+-------+---------
  1 | alice |     100
  2 | bob   |       0
(2 rows)

s1mp0l=> UPDATE accounts SET balance = balance - 200 WHERE id = 1;
ERROR:  23514: new row for relation "accounts" violates check constraint "accounts_balance_check"
DETAIL:  Failing row contains (1, alice, -100).
s1mp0l=> INSERT INTO accounts VALUES (1, 'carol', 5);
ERROR:  23505: duplicate key value violates unique constraint "accounts_pkey"
DETAIL:  Key (id)=(1) already exists.
s1mp0l=> EXPLAIN SELECT owner FROM accounts WHERE id = 2;
                       QUERY PLAN
--------------------------------------------------------
 Project: owner
   ->  Filter: (id = 2)
         ->  Index Scan using accounts_pkey on accounts
               Index Cond: (id = 2)
(4 rows)
```

Data directories created before M7 lack the `pg_index` catalog and must be re-created (there is no catalog upgrade path).

Meta-commands of the embedded shell: `\dt` (list tables), `\d name` (describe a table and its indexes), `\?`, `\q`. In `psql`, queries, transactions, `\conninfo`, `\bind` (psql 16+) and Ctrl-C cancellation work; `\d`-style commands do not yet (they query catalog views and functions the server does not have).

## Roadmap 🔄

See **[docs/ROADMAP.md](docs/ROADMAP.md)** for the architecture, key design
decisions and milestones M0–M10. Next up is M8: aggregates, `GROUP BY`,
subqueries, hash and merge joins, `FOREIGN KEY`.

## What We're Learning

- **Go Programming**: interfaces, concurrency, memory model, testing
- **Database Internals**: pages, buffer pools, write-ahead logging, crash recovery, MVCC
- **System Programming**: file I/O, fsync semantics, torn writes, fault injection
- **Database Theory**: ACID, isolation levels, indexing, query optimization
