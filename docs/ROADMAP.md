# S1MP0L DB — Architecture & Roadmap (v2)

Goal: a relational database written in Go that follows PostgreSQL's design
wherever reasonable, with **ACID guarantees built in from the start** rather
than added at the end.

**Status:** M0–M7 are done (see the per-milestone status lines below); M8 is
next. The original prototype (`pkg/storage`) has been replaced.

## Guiding principles

1. **Correctness first.** Every milestone ends with tests: unit, `go test -race`,
   and crash/fault-injection tests where data reaches disk.
2. **WAL before features.** The write-ahead log is introduced right after the
   heap, so every later component (MVCC, catalog, indexes) is WAL-logged from
   day one instead of being retrofitted.
3. **PostgreSQL as reference.** Same big ideas (heap + MVCC, redo-only WAL,
   CLOG, clock-sweep buffers, system catalogs as tables, wire protocol), but
   simplified where PostgreSQL carries historical complexity.
4. **Standard library first.** External dependencies only for tests/tooling
   (e.g. `pgx` as a client in integration tests).

## Key design decisions

| Area | Decision | Why |
|---|---|---|
| Client interface | PostgreSQL wire protocol v3 | `psql`, `pgx`, DBeaver work out of the box |
| Storage layout | One file per relation (relfilenode), 8 KB pages | Mirrors PostgreSQL; simple DROP/TRUNCATE |
| Page format | PG-like: header (LSN, CRC32C checksum, lower/upper), line pointers, tuples from the end | Slotted page, torn-page detection |
| Concurrency control | MVCC with `xmin`/`xmax` in tuple headers, snapshots, CLOG | PostgreSQL model; readers never block writers |
| Transaction IDs | 64-bit | Removes XID wraparound and freezing |
| Recovery | Redo-only physiological WAL, full-page images after checkpoint, checkpoints | MVCC means aborted rows are just invisible — no undo needed |
| Commit | WAL flush (fsync) before ack, group commit | Durability (the D in ACID) |
| Isolation | Read Committed → Repeatable Read (snapshot) → Serializable (SSI) | Same levels and semantics as PostgreSQL |
| Locking | Row locks via `xmax`, table-level lock manager, deadlock detection | PG approach |
| Buffer pool | Fixed pool, clock-sweep eviction, pin counts, per-page RW latches | PG approach; concurrency-friendly |
| Catalog | System tables (`pg_class`, `pg_attribute`, `pg_type`, `pg_index`) stored as heaps | Transactional DDL for free |
| Indexes | B+tree (Lehman–Yao), index entries point to heap TIDs, visibility checked in heap | PG approach |
| SQL front end | Hand-written lexer + recursive-descent/Pratt parser | Learning goal, no cgo |
| Executor | Volcano iterator model (`Open/Next/Close`) | Simple, composable |
| File I/O | `VFS` interface with a real and a fault-injecting implementation | Deterministic crash tests |

## Architecture

```
 client (psql / pgx)
        │  PostgreSQL wire protocol
┌───────▼─────────┐
│ server/pgwire   │ sessions, protocol
├─────────────────┤
│ sql/parser      │ text → AST
│ sql/analyzer    │ names/types via catalog
│ planner         │ logical → physical plan
│ executor        │ iterators
├─────────────────┤
│ catalog         │ system tables
│ access/heap     │ tuples, MVCC visibility
│ access/btree    │ indexes
├─────────────────┤
│ txn             │ xids, CLOG, snapshots
│ lock            │ table locks, deadlocks
│ wal             │ log, checkpoints, recovery
├─────────────────┤
│ buffer          │ shared buffer pool
│ storage/smgr    │ relation files, pages
│ storage/vfs     │ file system abstraction
└─────────────────┘
```

Planned layout: `cmd/s1mp0ld` (server), `cmd/s1mp0l` (embedded REPL),
everything else under `internal/`.

## Milestones

Each milestone has a "done when" criterion.

### M0 — Foundation ✅ done
- New module layout, GitHub Actions CI (`go vet`, `go test -race`, staticcheck).
- `storage/vfs`: OS implementation + in-memory/fault-injecting implementation
  (drop unsynced writes, torn writes, fsync errors).
- Page format with header, checksums, line pointers.
- **Done when:** page round-trip and checksum/torn-write tests pass.

### M1 — Storage manager & buffer pool ✅ done
- `smgr`: relation files, extend/read/write by `(rel, blockNo)` with `ReadAt/WriteAt`.
- Buffer pool: clock-sweep, pin/unpin, dirty tracking, page latches.
- **Done when:** concurrent stress test under `-race` passes; eviction never drops a pinned or unflushed page.

### M2 — Heap & tuples ✅ done
- Data types: `bool, int4, int8, float8, text/varchar, timestamp`, NULL bitmap.
- Tuple format with PG-like header (`xmin, xmax, cid, ctid, infomask`).
- Heap: insert, fetch by TID, sequential scan, simple free-space map.
- **Done when:** a million rows can be inserted and scanned back.

### M3 — WAL & crash recovery (Atomicity + Durability) ✅ done
- WAL records with LSN, CRC, page LSN, WAL-before-data rule in buffer pool.
- Heap operations WAL-logged; full-page images on first change after checkpoint.
- Checkpoints, redo recovery on startup.
- **Done when:** randomized crash tests (fault-injecting VFS + real `kill -9`)
  always recover to a state containing every acknowledged write and nothing torn.
- **Status:** `wal` (log storage), `xlog` (control file, FPIs, checkpoints,
  recovery, RMSmgr create records, hint-bit FPIs), heap WAL logging/redo
  (`access/heap/wal.go`), crash tests in `internal/test/crash` (MemFS torn
  writes incl. crashes during recovery, and real SIGKILL of a child process).
  Not yet WAL-logged: relation drop/truncate (no callers yet); the FSM is
  unlogged by design.

### M4 — Transactions & MVCC (Isolation + Atomicity) ✅ done
- XID allocation, CLOG (WAL-logged), commit/abort.
- Snapshots, visibility rules, UPDATE = new version + `xmax` on old one, DELETE = `xmax`.
- Write-write conflicts: wait for the other transaction, then re-check
  (Read Committed) or fail with a serialization error (Repeatable Read).
- Table-level lock manager with deadlock detection.
- **Done when:** isolation anomaly tests (dirty read, non-repeatable read, lost
  update) behave like PostgreSQL at each level; bank-transfer invariant test
  holds under concurrency and crashes.
- **Status:** `lock` (heavyweight lock manager: PG's eight modes, relation /
  transaction / tuple tags, FIFO queues, deadlock detection → 40P01), `txn`
  (64-bit XIDs, WAL-logged CLOG, commit/abort, snapshots, MVCC/update/dirty
  visibility with deferred hint bits, failed-transaction state),
  `access/table` (transactional insert/scan/fetch/update/delete/`FOR UPDATE`
  with table locks, wait-and-recheck on write conflicts with fair tuple-lock
  queueing, EvalPlanQual in Read Committed, 40001 in Repeatable Read, NOWAIT /
  SKIP LOCKED), `errs` (SQLSTATE-coded errors). Tests: isolation anomaly
  matrix per level (dirty read, non-repeatable read, phantom, lost update,
  write skew, delete/update races, FOR UPDATE, deadlock) and concurrent bank
  transfers in `access/table`; bank transfers under MemFS crashes with torn
  writes and under real `kill -9` in `internal/test/crash`.
  Deferred: Serializable is snapshot isolation until SSI (M10; write skew is
  allowed, as the tests document); row locks are exclusive only (no
  multixacts, so no `FOR SHARE` / `FOR KEY SHARE` / `FOR NO KEY UPDATE`); no
  subtransactions/savepoints; no HOT and no VACUUM, so update chains and dead
  versions accumulate until M9.

### M5 — Catalog & minimal SQL (Consistency) ✅ done
- System catalogs as heap tables, bootstrap on `initdb`.
- Parser + analyzer: `CREATE/DROP TABLE`, `INSERT`, `SELECT ... WHERE`,
  `UPDATE`, `DELETE`, `BEGIN/COMMIT/ROLLBACK`, transactional DDL.
- Constraints: `NOT NULL`, `CHECK`, `DEFAULT`.
- Executor: seq scan, filter, projection, insert/update/delete. Embedded REPL.
- **Done when:** sqllogictest-style test files pass.
- **Status:** `catalog` (self-describing system catalogs with PostgreSQL's
  bootstrap OIDs, transactional CREATE/DROP TABLE with pending file drops in
  the commit/abort records, orphaned-file cleanup), `sql/expr` (typed
  expressions with PostgreSQL's type resolution and coercion rules),
  `sql/analyzer` + `sql/plan` (name resolution with aliases, `*` expansion,
  output column naming, defaults, assignment coercion, CHECK binding),
  `sql/exec` (Volcano operators: seq scan with the statement snapshot, filter,
  project, nested-loop inner/left/right/cross joins, sort, distinct [on],
  limit/offset, union/intersect/except [all], FOR UPDATE, insert/update/delete
  with RETURNING, NOT NULL/CHECK enforcement, EvalPlanQual in Read Committed,
  40001 in Repeatable Read), `sql/session` (autocommit, transaction blocks,
  25P02 after errors, COMMIT of a failed block = ROLLBACK, PG warnings, SET
  TRANSACTION, READ ONLY, SET/SHOW/RESET with transactional and LOCAL
  semantics, statement_timeout, command tags, notices, result descriptions
  ready for the wire protocol), `cmd/s1mp0l` (embedded psql-like shell with
  `\dt`, `\d`, `-c`, `-f`). Tests: sqllogictest-style files in
  `internal/test/sqllogic/testdata` (DDL, types, expressions, INSERT,
  constraints, UPDATE/DELETE, SELECT, transactions, catalog queries, and
  Read Committed vs Repeatable Read scenarios with two connections and
  blocking statements), session tests (tags, statuses, deadlock, concurrent
  increments), and a SQL crash test (random DDL/DML, MemFS crashes with torn
  writes while a transaction is open, recovery checked through SQL).
  Deferred: aggregates, GROUP BY/HAVING and subquery expressions (M8);
  USING/NATURAL/FULL joins, LATERAL, UPDATE ... FROM, DELETE ... USING;
  enforcement of PRIMARY KEY/UNIQUE (M7); savepoints; FOR SHARE / FOR KEY
  SHARE (no multixacts); ALTER TABLE and other DDL; `numeric`, `date`,
  `interval`, `timestamptz` types; implicit transaction blocks for
  multi-statement query strings (done in M6: `Session.ExecSimple`;
  `Session.Exec` still runs the statements of a script in separate
  transactions, like `psql -f`); streaming results (rows are
  materialized); EXPLAIN ANALYZE and costs.

### M6 — PostgreSQL wire protocol ✅ done
- Startup, simple query protocol, error codes (SQLSTATE), multiple sessions.
- **Done when:** `psql` connects, and a Go test suite runs through `pgx`.
- **Status:** `server/pgwire` speaks protocol 3.0 over TCP and Unix
  sockets. Startup: SSLRequest/GSSENCRequest declined ('N'),
  NegotiateProtocolVersion for 3.x > 3.0 and `_pq_.` options, startup
  settings and `options=-c name=value` as session defaults, trust /
  clear-text / MD5 / SCRAM-SHA-256 authentication, unknown database →
  3D000, ParameterStatus for PostgreSQL's GUC_REPORT set (server_version,
  server/client_encoding, DateStyle, TimeZone, integer_datetimes,
  standard_conforming_strings, application_name, ...; re-reported when
  changed), BackendKeyData, `MaxConnections` → 53300. Simple query with
  PostgreSQL's implicit-transaction rules for multi-statement strings
  (`Session.ExecSimple`), RowDescription with type OIDs, typlen, typmod,
  table OID and column number, ErrorResponse (S/V/C/M/D/P) and
  NoticeResponse (filtered by `client_min_messages`). The extended
  protocol was done ahead of M10: Parse (parameter type inference),
  Bind (text and binary parameters and results for bool, int2/4/8,
  float4/8, text/varchar, timestamp), Describe, Execute with row limits
  (PortalSuspended), Close, Sync, Flush, skip-to-Sync after errors, one
  implicit transaction per batch, portals destroyed when their
  transaction ends; `DEALLOCATE`, `DISCARD`. CancelRequest cancels the
  running statement (57014, including lock waits); Terminate and lost
  connections roll back; `Server.Shutdown` (SIGINT/SIGTERM in
  `cmd/s1mp0ld`) ends every connection with FATAL 57P01, and the server
  checkpoints and closes the database. `cmd/s1mp0ld` is the real server
  (`-D`, `-listen`, `-unix`, `-max-connections`, `-auth`, `-users`).
  Tests: protocol-level tests with pgproto3 (startup, malformed and
  oversized messages, simple and extended flows, portal lifetime,
  shutdown, limits) and a pgx suite run in every query-exec mode
  including the simple protocol (DDL/DML, parameter and result types,
  binary/text formats, errors, transactions, batches, prepared
  statements, notices, large results, concurrent bank transfers,
  deadlocks, cancellation, restart persistence). Checked by hand with
  psql 17 (connect, `\conninfo`, DDL/DML, errors with positions,
  transaction blocks, `\bind`, Ctrl-C cancel, SCRAM, Unix socket,
  shutdown while a transaction is open).
  Deferred: SSL/GSS encryption; COPY; the function-call protocol;
  cursors (`DECLARE`/`FETCH`, so no psql `FETCH_COUNT`); streaming
  results (an Execute materializes the whole result, row limits only
  chunk the output); the catalog views and functions psql's `\d`
  commands query (`pg_catalog.pg_am`, `OPERATOR(...)` syntax, regex
  operators, `format_type`, ...) — the embedded shell `cmd/s1mp0l` has
  `\d`/`\dt`; error positions for analyzer errors (only syntax errors
  carry P); client encodings other than UTF8 and SQL_ASCII; SQL-level
  `PREPARE`/`EXECUTE`; protocol 3.2 (longer cancel keys);
  `pg_hba.conf`-style per-host rules.

### M7 — B+tree indexes ✅ done
- WAL-logged B+tree with concurrent access (Lehman–Yao right-links).
- `CREATE INDEX`, `PRIMARY KEY`, `UNIQUE` (MVCC-aware uniqueness check).
- Index scan in the planner.
- **Done when:** index and heap stay consistent across crash tests; point lookups use the index.
- **Status:** `access/btree` (Lehman–Yao B-link tree modelled on nbtree:
  high keys and right-links, descents without lock coupling, heap TID as
  the last key column so every entry is unique, per-column DESC / NULLS
  FIRST, WAL-logged inserts/splits/new roots with redo, incomplete splits
  finished by the next inserter, sorted bottom-up build logged as
  full-page images, forward/backward scans with prefix bounds that are
  safe against concurrent splits, race-free `InsertUnique` with a
  heap-visibility callback, an amcheck-like structural `Verify`).
  `catalog`: `pg_index` (indkey/indoption as int2vector text),
  `pg_constraint.conindid`, indexes as `pg_class` rows of relkind `i`
  sharing the relation namespace; transactional `CREATE [UNIQUE] INDEX
  [IF NOT EXISTS] [name] ON t [USING btree] (cols [ASC|DESC] [NULLS
  FIRST|LAST])` under a Share lock (blocks writers, not readers), indexing
  every tuple whose inserter did not abort (so snapshots older than the
  build find their versions), with CREATE UNIQUE INDEX checking equal keys
  among the tuples live to a dirty snapshot (23505 "could not create
  unique index", `Key (...)=(...) is duplicated.`); `DROP INDEX [IF
  EXISTS]` under AccessExclusive on the table (2BP01 for constraint
  indexes); `DROP TABLE` drops the indexes; index files follow the
  pending-drop / orphan-cleanup rules of tables; PostgreSQL's generated
  names (`t_pkey`, `t_a_key`, `t_a_idx`, numbered while taken); `PRIMARY
  KEY` / `UNIQUE` in `CREATE TABLE` build their unique indexes (primary
  key first); table lookups reject index names (42809); `\d` in the
  shell lists indexes. `access/table`: every new row version (INSERT and
  every UPDATE — no HOT) gets an entry in every index; unique indexes use
  `InsertUnique` with a checker built on heap fetch + `SatisfiesDirty`
  (live row → 23505 `duplicate key value violates unique constraint "t_pkey"`,
  `Key (id)=(1) already exists.`; running inserter or deleter → wait for
  it and re-check; aborted inserter → dead), so concurrent inserts of a
  key wait for each other and the second fails if the first commits, in
  Read Committed and Repeatable Read alike; checks are immediate per row
  (non-deferrable), so `UPDATE t SET id = id + 1` can fail exactly as in
  PostgreSQL. Index scans fetch every entry's heap tuple with the
  statement snapshot (the index is transaction-unaware). Planner
  (rule-based until M9): a single-table scan with top-level AND-ed
  conditions `col =|<|<=|>|>= value`, `BETWEEN`, `col IS NULL` (value:
  constants, parameters, stable expressions; int4/int8 and text/varchar
  mixed freely) on an index prefix becomes an index scan (most equality
  columns, then unique, then range, then narrower index), for `SELECT`,
  `UPDATE`, `DELETE` and `FOR UPDATE` target scans (EvalPlanQual
  unchanged), with the whole WHERE clause re-checked above it; `EXPLAIN`
  shows `Index Scan using t_pkey on t` and `Index Cond: (id = 1)`.
  Verification: `catalog.VerifyIndexes` / `VerifyTableIndexes` (B+tree
  structure, every heap tuple not dead to everyone has exactly one entry
  with its key, every entry points to a tuple with its key, unique keys
  unique among live tuples; XX002 otherwise). Tests: btree unit,
  concurrency and crash tests; `indexes.slt` (DDL, names, errors, unique
  violations, NULLs, multi-column, DESC / NULLS ordering, transactional
  CREATE/DROP INDEX, EXPLAIN, index paths for UPDATE/DELETE/FOR UPDATE)
  and `isolation_indexes.slt` (concurrent duplicate inserts committing or
  aborting, RC and RR, deletes in flight, CREATE/DROP INDEX blocking);
  a pgx test of 23505 / DETAIL / HINT; a randomized differential test
  (index scans vs sequential scans on random data, random predicates and
  random modifications, inside and outside transactions, verifier after
  each round); and `TestIndexCrash` (concurrent sessions with
  inserts/updates/key moves/deletes/duplicate attempts on tables with
  primary keys, unique and secondary indexes, CREATE/DROP INDEX in the
  mix, checkpoints, MemFS power loss with torn writes and crashes during
  recovery: the verifier passes, each worker's rows are its acknowledged
  or in-flight state, index scans equal sequential scans). The catalog
  and SQL crash tests run the verifier too.
  Deferred: `CREATE INDEX CONCURRENTLY`, expression and partial indexes,
  `INCLUDE`, other access methods, `ALTER TABLE ... ADD CONSTRAINT`,
  deferrable constraints, `ON CONFLICT`; removal of dead index entries
  and page deletion (VACUUM, M9; LP_DEAD hints only for aborted inserts
  found by unique checks); index-only scans, bitmap scans, `OR`/`IN`
  index paths, index scans for joins (parameterized nested loops) and for
  `ORDER BY` / `LIMIT` (scans can go backward but the planner never asks),
  cost-based choice between index and sequential scans (M9); indexes on
  the system catalogs (catalog lookups still scan); FOREIGN KEY (M8); the
  `kill -9` tests do not exercise indexes (MemFS crash tests do); data
  directories from before M7 are not upgraded.
### M8 — Richer queries
- Joins (nested loop, hash, merge), `ORDER BY` (external sort), `GROUP BY`,
  aggregates, `LIMIT/OFFSET`, subqueries, `FOREIGN KEY`.
- `EXPLAIN`.
- (Since M5: nested-loop joins, in-memory sort, `LIMIT/OFFSET`, `DISTINCT`,
  set operations and a basic `EXPLAIN` without costs.)

### M9 — Maintenance & cost-based planning
- `VACUUM` (dead tuples, FSM), visibility map, background writer.
- `ANALYZE` statistics and cost-based join ordering.

### M10 — Serializable & extended protocol
- Serializable Snapshot Isolation (SSI) via predicate (SIREAD) locks.
- Extended query protocol, prepared statements, `COPY`. (Extended protocol
  and protocol-level prepared statements were done in M6; SQL-level
  `PREPARE`/`EXECUTE` and `COPY` remain.)

### Later / out of scope for now
TOAST (large values), replication, partitioning, parallel query, extensions.

## Testing strategy
- Unit tests per package; `go test -race` in CI.
- Crash tests: fault-injecting VFS (deterministic) + process `kill -9` (real).
- SQL tests in sqllogictest format; optionally diff results against a real
  PostgreSQL in Docker.
- Concurrency/ACID tests: bank transfers, isolation anomaly matrix.
