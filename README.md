# S1MP0L Database

A small database engine written in Go from scratch to learn database internals. Currently it implements the bottom layer (fixed-size 4 KB pages and a disk manager); the rest of the stack is planned in the roadmap below.

**Status:** early-stage learning project: storage layer only, no tests yet, standard library only, Go 1.24.

## What's Already Implemented ✅

### 1. Storage Engine Basics
- **Page Structure** - fixed-size data pages (4KB)
- **Disk Manager** - database file management on disk
- **Basic Operations**: create, read, write pages

```bash
go run main.go  # runs a page write/read round-trip demo
```

## Why These Components Are Important?

### 🗃️ **Pages**
- Databases store data in **pages** - fixed-size blocks
- This allows efficient memory and disk operation management
- Operating systems also work with pages, which improves performance

### 💾 **Disk Manager**
- Manages physical data storage in files
- Provides abstraction over file operations
- Ensures data persistence

## Roadmap 🔄

The project is being redesigned as a PostgreSQL-inspired relational database
with ACID guarantees built in from the start (MVCC, redo-only WAL, crash
recovery, PostgreSQL wire protocol). See **[docs/ROADMAP.md](docs/ROADMAP.md)**
for the architecture, key design decisions and milestones M0–M10.

## How to Run

```bash
# Install Go (if not installed)
# requires Go 1.24+ (https://go.dev/dl/)

# Run the database
go run main.go

# After running, s1mp0l.db file will be created
ls -la *.db
```

## What We're Learning

- **Go Programming**: interfaces, structures, memory management
- **Algorithms & Data Structures**: B+ trees, hash tables, LRU cache
- **System Programming**: file operations, memory management, concurrency
- **Database Theory**: ACID, indexing, query optimization

---
*Each component will be added step by step with detailed explanations!* 