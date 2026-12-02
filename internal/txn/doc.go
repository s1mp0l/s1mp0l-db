// Package txn is the transaction manager (PostgreSQL's xact.c, varsup.c,
// procarray.c, snapmgr.c and heapam_visibility.c): transaction ids, the
// commit log (sub-package clog), commit/abort, snapshots and the MVCC
// visibility rules. Transaction ids are 64 bits wide; there is no
// wraparound and no freezing.
//
// # Startup
//
// Open registers the heap, btree, xact and clog resource managers, opens the
// xlog engine (running crash recovery if needed) and returns a Manager.
// Alternatively register with RegisterRM (plus heap.RegisterRM and
// btree.RegisterRM), call xlog.Open and NewManager.
//
// # Transaction ids
//
// Begin writes nothing; AssignXID assigns an XID on the first write. XIDs
// increase monotonically. Before a batch of XIDBatch XIDs is handed out, an
// RMXact InfoNextXID record with the new limit is WAL-logged and flushed,
// and the Manager reports the limit as xlog.IDSource.NextXID (recorded in
// checkpoints). Recovery advances the next XID past every limit record,
// checkpoint and record XID it replays, so no XID is ever handed out twice,
// even if it was only used in memory (e.g. shown to a client) before a
// crash. A restart therefore skips the rest of the batch. OIDs (AllocOID)
// work the same way with InfoNextOID records.
//
// Before an XID is handed out, the commit-log page holding it exists and
// its initialization is WAL-logged (clog.Extend), so every record
// mentioning the XID follows it in the log.
//
// # Running set, commit and abort
//
// The running set ("procarray") maps the XIDs of running transactions to
// them, under a mutex. An assigned XID enters it together with advancing
// the next XID, atomically with respect to snapshots. Each transaction has
// a lock.Owner and, once it has an XID, holds lock.Exclusive on
// lock.TransactionTag(xid) until it ends; WaitForXact waits for a
// transaction by acquiring Share on that tag (deadlocks among waiters are
// detected by the lock manager).
//
// Commit inserts an RMXact commit record that sets the commit-log status
// (clog.SetStatus), flushes the WAL through it, removes the XID from the
// running set and releases the locks. Abort inserts an abort record (not
// flushed), removes the XID and releases the locks. A transaction without
// an XID writes nothing. Because the XID leaves the running set only after
// the commit is durable, and every status check consults the running set
// (or a snapshot) before the commit log, nobody can observe a commit that
// a crash could still undo.
//
// After a crash, transactions that were running are neither running nor
// committed: they read as aborted (their commit-log status stays "in
// progress", which for a finished XID means aborted, as in PostgreSQL).
//
// # Snapshots and visibility
//
// Txn.Snapshot returns the snapshot for a statement: a new one per call in
// ReadCommitted, the transaction's first one in RepeatableRead and
// Serializable (which is snapshot isolation until SSI, M10). Command ids
// (CurCID, CommandCounterIncrement) order the transaction's own changes;
// tuples carry Cmin and Cmax separately.
//
// SatisfiesMVCC, SatisfiesUpdate, SatisfiesDirty and SatisfiesSelf are
// pure functions over a tuple Header and an Oracle (the Manager: running
// set + commit log); they also return the hint bits their decision
// justifies. HeapVisibility adapts SatisfiesMVCC to heap.Visibility and
// applies the hints later, outside the share lock (see its documentation).
// Txn.UpdateCheck adapts SatisfiesUpdate to heap.Check.
//
// Row locks are exclusive (XmaxLockOnly); there are no multixacts or
// subtransactions. Hints collects hint bits derived under a buffer lock
// (e.g. by SatisfiesUpdate in a heap.Check) for setting later.
//
// # Failed transactions and local locks
//
// Fail moves a transaction whose statement failed into the InError state
// (PostgreSQL's failed transaction block): every command then fails with
// SQLSTATE 25P02 (errs.InFailedSQLTransaction) until Abort; Commit aborts
// and reports errs.TransactionRollback. LockOnce takes a heavyweight lock
// at most once per transaction (the local lock table); the transaction
// layer for tables (package access/table) uses it for relation locks.
package txn
