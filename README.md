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

## Roadmap 🔄 (not implemented yet)

### 2. Buffer Pool Manager (Page Cache in Memory)
**Why needed?** Disk operations are slow, so pages need to be cached in memory.

**What we'll implement:**
- LRU (Least Recently Used) eviction algorithm
- Pin/Unpin mechanism for page lifecycle management
- Dirty page tracking for change detection

### 3. Record Management
**Why needed?** Pages contain records (table rows).

**What we'll implement:**
- Slots for records inside pages
- Variable length records
- Record deletion and updates

### 4. B+ Tree Index (Fast Search Indexes)
**Why needed?** Search without index = full table scan.

**What we'll implement:**
- Internal nodes for navigation
- Leaf nodes for data
- Split/Merge operations as tree grows

### 5. Transaction Manager (Transactions)
**Why needed?** ACID properties - foundation of database reliability.

**What we'll implement:**
- Write-Ahead Logging (WAL)
- Lock Manager for transaction isolation
- Recovery mechanism

### 6. Query Engine (SQL Parser and Executor)
**Why needed?** Users need SQL interface.

**What we'll implement:**
- Simple SQL parser (SELECT, INSERT, UPDATE, DELETE)
- Query planner
- Operation executor

## Architecture

```
┌─────────────────┐
│   Query Engine  │  ← SQL parsing and execution
├─────────────────┤
│ Transaction Mgr │  ← Transactions and locking
├─────────────────┤
│   B+ Tree Index │  ← Fast data search
├─────────────────┤
│ Record Manager  │  ← Record management
├─────────────────┤
│ Buffer Pool Mgr │  ← Page cache in memory  
├─────────────────┤
│  Disk Manager   │  ← File operations
└─────────────────┘
```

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