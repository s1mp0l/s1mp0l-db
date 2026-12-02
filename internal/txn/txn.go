package txn

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/txn/clog"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// IsolationLevel is a transaction isolation level.
type IsolationLevel int

const (
	// ReadCommitted takes a new snapshot for every statement.
	ReadCommitted IsolationLevel = iota
	// RepeatableRead uses one snapshot, taken at the first statement,
	// for the whole transaction.
	RepeatableRead
	// Serializable currently behaves like RepeatableRead (snapshot
	// isolation); SSI is milestone M10.
	Serializable
)

// String returns the SQL name of the level.
func (l IsolationLevel) String() string {
	switch l {
	case ReadCommitted:
		return "READ COMMITTED"
	case RepeatableRead:
		return "REPEATABLE READ"
	case Serializable:
		return "SERIALIZABLE"
	}
	return fmt.Sprintf("IsolationLevel(%d)", int(l))
}

// State is the state of a transaction.
type State int

const (
	// Active: in progress.
	Active State = iota
	// Committed: Commit succeeded.
	Committed
	// Aborted: Abort was called.
	Aborted
	// Failed: the commit record may or may not be durable (WAL flush
	// failure); the transaction stays "running" until restart.
	Failed
	// InError: a statement of the transaction failed (Fail was called;
	// PostgreSQL's "failed transaction block", libpq's PQTRANS_INERROR).
	// Every operation except Abort and Commit (which aborts) fails with
	// an error coded errs.InFailedSQLTransaction until the transaction
	// ends.
	InError
)

// String returns the state name.
func (s State) String() string {
	switch s {
	case Active:
		return "active"
	case Committed:
		return "committed"
	case Aborted:
		return "aborted"
	case Failed:
		return "failed"
	case InError:
		return "in error"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Txn is a transaction. It is used by one session (goroutine) at a time;
// only XID may be called concurrently (snapshots and visibility checks of
// other goroutines do).
type Txn struct {
	m     *Manager
	owner lock.Owner
	iso   IsolationLevel

	xid   atomic.Uint64
	cid   uint32
	state State

	snap *Snapshot // transaction snapshot (RepeatableRead, Serializable)
	xmin uint64    // xmin of the latest snapshot; guarded by m.procMu

	failCause error                 // why the transaction is InError
	locks     map[heldLock]struct{} // locks taken by LockOnce

	pendingDrops []pendingDrop          // relation files to drop at commit/abort
	onEnd        []func(committed bool) // OnEnd callbacks
}

// pendingDrop is a relation file to drop when the transaction ends
// (PostgreSQL's PendingRelDelete).
type pendingDrop struct {
	rel      smgr.RelFileID
	atCommit bool // drop at commit (DROP TABLE); otherwise at abort (CREATE)
}

type heldLock struct {
	tag  lock.Tag
	mode lock.Mode
}

// Begin starts a transaction. It writes nothing: an XID is assigned
// lazily by AssignXID, on the first write.
func (m *Manager) Begin(iso IsolationLevel) (*Txn, error) {
	if err := m.Err(); err != nil {
		return nil, err
	}
	if iso < ReadCommitted || iso > Serializable {
		return nil, fmt.Errorf("txn: invalid isolation level %d", int(iso))
	}
	t := &Txn{m: m, owner: lock.Owner(m.nextOwner.Add(1)), iso: iso}
	m.procMu.Lock()
	m.active[t] = struct{}{}
	m.procMu.Unlock()
	return t, nil
}

// Owner returns the transaction's lock owner id.
func (t *Txn) Owner() lock.Owner { return t.owner }

// Isolation returns the isolation level.
func (t *Txn) Isolation() IsolationLevel { return t.iso }

// State returns the transaction state.
func (t *Txn) State() State { return t.state }

// XID returns the transaction's XID, or InvalidXID if none was assigned.
func (t *Txn) XID() uint64 { return t.xid.Load() }

// Manager returns the transaction's manager.
func (t *Txn) Manager() *Manager { return t.m }

// AssignXID returns the transaction's XID, assigning one first if needed
// (PostgreSQL's GetCurrentTransactionId): the XID is added to the running
// set and the transaction takes lock.Exclusive on
// lock.TransactionTag(xid), which it holds until it ends, so that others
// can wait for it (WaitForXact). Call it before writing the XID anywhere.
func (t *Txn) AssignXID() (uint64, error) {
	if xid := t.XID(); xid != InvalidXID {
		return xid, nil
	}
	if err := t.Usable(); err != nil {
		return 0, err
	}
	if err := t.m.Err(); err != nil {
		return 0, err
	}
	xid, err := t.m.assignXID(t)
	if err != nil {
		return 0, err
	}
	// Cannot block: nobody else knows the XID yet, except waiters that
	// found it in the running set, and those only take Share after
	// seeing it in a tuple, which we have not written.
	if err := t.m.locks.Acquire(context.Background(), t.owner, lock.TransactionTag(xid), lock.Exclusive); err != nil {
		return xid, fmt.Errorf("txn: lock own xid %d: %w", xid, err)
	}
	return xid, nil
}

// CurCID returns the current command id.
func (t *Txn) CurCID() uint32 { return t.cid }

// CommandCounterIncrement starts a new command within the transaction:
// its changes so far become visible to the following commands
// (snapshots obtained afterwards).
func (t *Txn) CommandCounterIncrement() error {
	if err := t.Usable(); err != nil {
		return err
	}
	if t.cid == math.MaxUint32-1 {
		return ErrCIDOverflow
	}
	t.cid++
	return nil
}

// Snapshot returns the snapshot for a new statement (PostgreSQL's
// GetTransactionSnapshot): in ReadCommitted a new snapshot on every call,
// otherwise the transaction snapshot taken on the first call. The returned
// snapshot is a private copy with CurCID set to the current command id.
func (t *Txn) Snapshot() (*Snapshot, error) {
	if err := t.Usable(); err != nil {
		return nil, err
	}
	var s *Snapshot
	if t.iso == ReadCommitted {
		s = t.m.takeSnapshot(t, true)
	} else {
		if t.snap == nil {
			t.snap = t.m.takeSnapshot(t, true)
		}
		c := *t.snap
		s = &c
	}
	s.CurXID = t.XID()
	s.CurCID = t.cid
	return s, nil
}

// CatalogSnapshot returns a new MVCC snapshot for reading system catalogs
// (PostgreSQL's GetCatalogSnapshot): unlike Snapshot it is taken afresh on
// every call at every isolation level, so that catalog lookups see the
// latest committed DDL (after taking the lock on the object, which waits
// for a concurrent DDL transaction to end) plus the transaction's own
// changes from earlier commands. It does not advance the transaction's
// xmin.
func (t *Txn) CatalogSnapshot() (*Snapshot, error) {
	if err := t.Usable(); err != nil {
		return nil, err
	}
	s := t.m.takeSnapshot(t, false)
	s.CurXID = t.XID()
	s.CurCID = t.cid
	return s, nil
}

// DropRelOnCommit schedules the files of relation rel to be dropped when
// the transaction commits (DROP TABLE; PostgreSQL's RelationDropStorage).
// The relation ids are listed in the commit record, whose redo drops them
// again, and the files are unlinked after the commit is durable, before
// the transaction's locks are released. Nothing happens on abort. The
// transaction must have an XID by commit time.
func (t *Txn) DropRelOnCommit(rel smgr.RelFileID) {
	t.pendingDrops = append(t.pendingDrops, pendingDrop{rel: rel, atCommit: true})
}

// DropRelOnAbort schedules the files of relation rel, created by the
// transaction, to be dropped if it aborts (CREATE TABLE; PostgreSQL's
// RelationCreateStorage). The relation ids are listed in the abort record,
// whose redo drops them again. A crash before the abort record is written
// leaves the file orphaned (as in PostgreSQL); the catalog removes orphans
// at startup.
func (t *Txn) DropRelOnAbort(rel smgr.RelFileID) {
	t.pendingDrops = append(t.pendingDrops, pendingDrop{rel: rel, atCommit: false})
}

// pendingRels returns the relation files to drop at commit or abort.
func (t *Txn) pendingRels(commit bool) []smgr.RelFileID {
	var rels []smgr.RelFileID
	seen := map[smgr.RelFileID]bool{}
	for _, p := range t.pendingDrops {
		// A relation created and dropped by the transaction is in
		// both lists: it goes either way.
		if p.atCommit == commit && !seen[p.rel] {
			seen[p.rel] = true
			rels = append(rels, p.rel)
		}
	}
	return rels
}

// OnEnd registers f to be called when the transaction commits or aborts,
// after the outcome is durable (commit) or recorded (abort), before its
// pending relation files are dropped and its locks released. Callbacks run
// in registration order; they are used to invalidate caches (e.g. the
// catalog's relation cache). They are not called if a commit fails.
func (t *Txn) OnEnd(f func(committed bool)) { t.onEnd = append(t.onEnd, f) }

func (t *Txn) xactRecord(info uint8, rels []smgr.RelFileID) *wal.Record {
	return &wal.Record{RM: xlog.RMXact, Info: info, XID: t.XID(), Data: EncodeXactData(uint64(time.Now().UnixNano()), rels)}
}

// end removes t from the running and active sets, runs the OnEnd
// callbacks, drops the pending relation files of outcome s (PostgreSQL's
// smgrDoPendingDeletes) and releases its locks.
func (t *Txn) end(s State) {
	m := t.m
	m.procMu.Lock()
	if xid := t.XID(); xid != InvalidXID {
		delete(m.running, xid)
	}
	delete(m.active, t)
	t.xmin = 0
	m.procMu.Unlock()
	t.state = s
	committed := s == Committed
	for _, f := range t.onEnd {
		f(committed)
	}
	t.onEnd = nil
	if rels := t.pendingRels(committed); len(rels) > 0 {
		// The outcome is decided (and, for a commit, durable). A failure
		// leaves an orphaned file, which is harmless (relation file ids
		// are never reused) and removed by the catalog at the next
		// startup; redo of the commit/abort record also drops it.
		_ = DropRelFiles(m.e.Pool(), m.e.Smgr(), rels)
	}
	t.pendingDrops = nil
	t.locks = nil
	m.locks.ReleaseAll(t.owner)
}

// Usable returns nil if the transaction can run commands: ErrNotActive if
// it has ended, an error wrapping ErrInFailedTransaction (SQLSTATE 25P02)
// if it is InError.
func (t *Txn) Usable() error {
	switch t.state {
	case Active:
		return nil
	case InError:
		return &errs.Error{Code: errs.InFailedSQLTransaction, Message: ErrInFailedTransaction.Error(), Err: ErrInFailedTransaction}
	}
	return ErrNotActive
}

// Fail puts an active transaction into the InError state because one of
// its statements failed with cause (PostgreSQL aborts the transaction
// block on any error): from now on every command fails until Abort (or
// Commit, which then aborts). The transaction keeps its locks and stays
// running until then. Fail on a transaction that is not Active does
// nothing.
func (t *Txn) Fail(cause error) {
	if t.state == Active {
		t.state = InError
		t.failCause = cause
	}
}

// FailCause returns the error passed to Fail, if the transaction is (or
// was) InError.
func (t *Txn) FailCause() error { return t.failCause }

// LockOnce acquires the heavyweight lock (tag, mode) for the transaction
// unless it already holds it through an earlier LockOnce call
// (PostgreSQL's local lock table: a relation is locked once per
// transaction, not once per statement or row). Locks are released when the
// transaction ends. Errors (deadlock, ctx done) do not change the
// transaction's state.
func (t *Txn) LockOnce(ctx context.Context, tag lock.Tag, mode lock.Mode) error {
	if err := t.Usable(); err != nil {
		return err
	}
	k := heldLock{tag, mode}
	if _, ok := t.locks[k]; ok {
		return nil
	}
	if err := t.m.locks.Acquire(ctx, t.owner, tag, mode); err != nil {
		return err
	}
	if t.locks == nil {
		t.locks = map[heldLock]struct{}{}
	}
	t.locks[k] = struct{}{}
	return nil
}

// Commit commits the transaction (PostgreSQL's RecordTransactionCommit and
// CommitTransaction). A transaction without an XID writes nothing.
// Otherwise:
//
//  1. a commit record is inserted, setting the XID's commit-log status
//     (clog.SetStatus);
//  2. the WAL is flushed through it (synchronous commit; concurrent
//     commits share flushes);
//  3. the XID leaves the running set — only now can anyone treat it as
//     committed, so a commit observed by another transaction is durable;
//  4. OnEnd callbacks run, the relation files scheduled with
//     DropRelOnCommit are unlinked (they are also listed in the commit
//     record, whose redo unlinks them) and all locks are released.
//
// A transaction that is InError is aborted instead, and an error coded
// errs.TransactionRollback wrapping ErrRolledBack is returned.
//
// If inserting the record fails nothing happened; the transaction stays
// active and should be aborted. If the flush fails, the commit's fate is
// unknown: the transaction becomes Failed (it stays in the running set),
// the manager fails (see ErrFailed) and the error is returned.
func (t *Txn) Commit() error {
	if t.state == InError {
		// PostgreSQL turns COMMIT of a failed transaction into ROLLBACK.
		if err := t.Abort(); err != nil {
			return err
		}
		return &errs.Error{Code: errs.TransactionRollback, Message: ErrRolledBack.Error(), Err: ErrRolledBack}
	}
	if t.state != Active {
		return ErrNotActive
	}
	xid := t.XID()
	if xid == InvalidXID && len(t.pendingRels(true)) > 0 {
		// The drop must be WAL-logged in a commit record.
		var err error
		if xid, err = t.AssignXID(); err != nil {
			return err
		}
	}
	if xid == InvalidXID {
		t.end(Committed)
		return nil
	}
	if err := t.m.Err(); err != nil {
		return err
	}
	end, err := t.m.clog.SetStatus(xid, clog.Committed, t.xactRecord(InfoCommit, t.pendingRels(true)))
	if err != nil {
		return fmt.Errorf("txn: commit of xid %d: %w", xid, err)
	}
	if err := t.m.e.Flush(end); err != nil {
		t.state = Failed
		return t.m.fail(fmt.Errorf("WAL flush of commit record of xid %d: %w", xid, err))
	}
	t.end(Committed)
	return nil
}

// Abort aborts the transaction (PostgreSQL's RecordTransactionAbort and
// AbortTransaction): if it has an XID, an abort record setting the
// commit-log status is inserted (not flushed: a crash has the same
// effect; it lists the relation files scheduled with DropRelOnAbort),
// then the transaction leaves the running set, OnEnd callbacks run, those
// files are unlinked and its locks are released. Errors writing the abort record are returned, but the
// transaction is aborted anyway (a finished transaction without a commit
// is aborted).
func (t *Txn) Abort() error {
	if t.state != Active && t.state != InError {
		return ErrNotActive
	}
	var err error
	if xid := t.XID(); xid != InvalidXID && t.m.Err() == nil {
		if _, e := t.m.clog.SetStatus(xid, clog.Aborted, t.xactRecord(InfoAbort, t.pendingRels(false))); e != nil {
			err = fmt.Errorf("txn: abort of xid %d: %w", xid, e)
		}
	}
	t.end(Aborted)
	return err
}

// ErrConflict is returned by the heap.Check made by UpdateCheck when the
// tuple cannot be modified now; the UpdateResult tells why.
var ErrConflict = errors.New("txn: tuple concurrently modified")

// UpdateCheck returns a heap.Check (for heap.Relation.UpdateChecked and
// SetXmaxChecked) that runs SatisfiesUpdate for the transaction's XID and
// current command id, stores the outcome in *res and fails with
// ErrConflict unless it is TMOk. The XID must have been assigned. Typical
// use (PostgreSQL's heap_update/heap_delete):
//
//	err := rel.UpdateChecked(tid, newTup, xid, t.CurCID(), t.UpdateCheck(&res))
//	if errors.Is(err, txn.ErrConflict) {
//		switch res.Result {
//		case txn.TMBeingModified: // m.WaitForXact(ctx, t, res.Xmax), then retry
//		case txn.TMUpdated, txn.TMDeleted: // RC: re-check the newer version; RR: serialization failure
//		case txn.TMSelfModified, txn.TMInvisible: // skip the row
//		}
//	}
//
// The returned hint bits are not applied (the check runs under the
// exclusive lock but must not modify the tuple).
func (t *Txn) UpdateCheck(res *UpdateResult) heap.Check {
	return func(_ tuple.TID, tup tuple.Tuple) error {
		r, err := SatisfiesUpdate(HeaderOf(tup), t.XID(), t.cid, t.m)
		if err != nil {
			return err
		}
		*res = r
		if r.Result != TMOk {
			return ErrConflict
		}
		return nil
	}
}
