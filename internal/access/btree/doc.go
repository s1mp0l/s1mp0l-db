// Package btree implements the B+tree index access method (milestone M7),
// modelled on PostgreSQL's nbtree: a Lehman–Yao B-link tree with high keys
// and right-links, WAL-logged through package xlog (resource manager
// xlog.RMBtree), with heap TIDs as the final key column (PostgreSQL 12+
// "heapkeyspace"), so that every entry is unique and duplicates of a key
// are ordered by TID.
//
// The package is purely physical: it stores (key, heap TID) entries and
// knows nothing about transactions. Visibility is the caller's business:
// scans return every entry (except those hinted LP_DEAD), and uniqueness is
// checked through a UniqueChecker callback that consults the heap.
//
// # API
//
//   - Create / Build / Open: a new empty index, a bottom-up sorted build
//     from a set of entries (CREATE INDEX), or an existing one. RegisterRM
//     installs the redo routines in an xlog.Registry.
//   - Insert(key, tid): add an entry; InsertUnique(ctx, key, tid, checker)
//     adds it after a race-free uniqueness check (see InsertUnique).
//   - Scan(ScanOptions): ordered iteration (forward or backward) over a
//     range given by lower/upper bounds on a prefix of the key columns.
//   - Verify: an amcheck-like structural check returning Stats.
//
// Keys are []types.Datum with one value per key column (KeyDesc). Each
// column has its own direction (Desc) and NULL placement (NullsFirst);
// NULLs are indexed. Comparison uses types.Compare (text by bytes).
//
// # Pages
//
// Block 0 is the metapage (root block and level). Tree pages use the
// standard slotted page (package page) with kind PageKind and a 16-byte
// special space: left and right sibling, level (0 = leaf), and flags
// (leaf, INCOMPLETE_SPLIT). Every page except the rightmost of its level
// has a high key as item 1: an upper bound (exclusive) for the keys on the
// page and equal to the low key (first key) of the right sibling. Items
// are leaf tuples (heap TID + key) or pivot tuples (separator key + TID
// + downlink); the first data item of an internal page is a "minus
// infinity" pivot without key. Page and item formats are documented in
// page.go, the key encoding in key.go.
//
// Invariants: the items of a page are strictly ascending, at or above its
// low key (the left sibling's high key) and below its high key; a
// downlink's key equals its child's low key. Since nothing is deleted yet
// (no VACUUM before M9), the low key of a non-leftmost leaf is also its
// first entry, and pages are never removed or reused.
//
// # Concurrency (Lehman–Yao)
//
// Searches descend from the root holding one share-locked page at a time,
// without lock coupling: a page that split after its downlink was read is
// recognized because the search key is >= its high key, and the search
// moves right. Inserters lock the leaf exclusively, move right if needed
// (coupling locks left to right when they must keep the first page, see
// InsertUnique), and insert or split.
//
// A split (split) allocates a new right page, moves the upper part of the
// items there, sets the left page's high key and right-link and the old
// right sibling's left-link, and marks the left page INCOMPLETE_SPLIT; all
// of this is one WAL record. Then the downlink of the new page is inserted
// into the parent (insertParent; another record, which also clears the
// flag) — recursively splitting the parent, or creating a new root
// (newRoot, which also updates the metapage). The left page stays locked
// until the flag is cleared, so the new page is reachable only through
// the left page in the meantime. If the downlink insertion does not happen
// (crash, I/O error) the tree is still valid: searches reach the right
// page through the right-link, and the next inserter that comes across a
// page flagged INCOMPLETE_SPLIT finishes the split first (finishSplit),
// as PostgreSQL does. The parent is found through the stack of pages
// visited during the descent, moving right as needed, or from the leftmost
// page of the parent level if the descent started below it.
//
// Locks are only ever acquired child before parent and left before right
// (and the metapage last), and descents never hold a lock while acquiring
// another one, so there are no deadlocks.
//
// Scans copy all matching entries of a leaf under its share lock and hold
// no lock or pin between pages; see Scan for why this is safe against
// concurrent splits.
//
// # WAL and recovery
//
// Page changes are deterministic apply functions (apply.go) shared by the
// do-path and redo; records are described in wal.go. New pages are
// registered with xlog.WillInit, existing pages get full-page images from
// xlog as needed. Build logs every page as a full-page image. Hints (LP_DEAD
// marks) are not WAL-logged (MarkDirtyHint).
package btree
