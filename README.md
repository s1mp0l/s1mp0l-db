# S1MP0L Database

A PostgreSQL-inspired relational database written in Go from scratch to learn database internals, with ACID guarantees built in from the start.

**Status:** milestones M0–M4 of the [roadmap](docs/ROADMAP.md) are done: storage, buffer pool, heap tables, a write-ahead log with crash recovery, and transactions with MVCC (Read Committed / Repeatable Read, row and table locks, deadlock detection). A SQL parser exists; the executor and network server do not yet. Standard library only, Go 1.24.

## What's Already Implemented ✅

All code lives under `internal/`:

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

Durability is tested end to end in `internal/test/crash`: randomized crashes with torn writes (including crashes during recovery) and real `kill -9` of a child process. After recovery every acknowledged change is present and every page passes its checksum. Concurrent bank transfers survive the same crashes with the total balance intact, every acknowledged commit present and no transaction half-applied; the isolation tests in `access/table` mirror PostgreSQL's documented behaviour at each level.

## How to Run

```bash
# requires Go 1.24+ (https://go.dev/dl/)

# Demo: opens (or recovers) a database in ./s1mp0l-data, creates a table on
# first use, inserts rows durably, prints the row count and shuts down.
go run ./cmd/s1mp0ld -D s1mp0l-data -rows 1000

# Tests (the race detector needs cgo)
go test ./...
go test -race -short ./...
```

## Roadmap 🔄

See **[docs/ROADMAP.md](docs/ROADMAP.md)** for the architecture, key design
decisions and milestones M0–M10. Next up is M5: catalog and a minimal SQL executor.

## What We're Learning

- **Go Programming**: interfaces, concurrency, memory model, testing
- **Database Internals**: pages, buffer pools, write-ahead logging, crash recovery, MVCC
- **System Programming**: file I/O, fsync semantics, torn writes, fault injection
- **Database Theory**: ACID, isolation levels, indexing, query optimization
