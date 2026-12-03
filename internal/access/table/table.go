// Package table is the transactional table access layer (PostgreSQL's
// heapam.c tuple-level entry points, heapam_handler.c's tuple_lock and the
// row-level parts of nodeModifyTable.c/nodeLockRows.c): inserts, scans,
// updates, deletes and row locks of a heap relation on behalf of a
// transaction (package txn), with MVCC visibility, write-write conflict
// handling and table-level locks.
//
// # Statements and snapshots
//
// The caller (the executor) drives statements: it takes the statement's
// snapshot with txn.Txn.Snapshot (a new one per statement in Read
// Committed, the transaction snapshot otherwise), scans with it, modifies
// the rows it found, and ends the statement with
// txn.Txn.CommandCounterIncrement. Rows written by the current command are
// invisible to its own scans (Cmin >= CurCID). UpdateWhere, DeleteWhere
// and SelectWhere run such a whole statement for a Go predicate.
//
// # Table locks
//
// Every operation first takes the table-level heavyweight lock PostgreSQL
// takes: AccessShare for Scan and Fetch, RowShare for LockTuple (SELECT FOR
// UPDATE), RowExclusive for Insert, Update and Delete. Locks are taken once
// per transaction (txn.Txn.LockOnce) and released when it ends. LockTable
// takes any mode (for DDL, LOCK TABLE).
//
// # Write-write conflicts
//
// Update, Delete and LockTuple decide with txn.SatisfiesUpdate inside the
// heap's Check hook, i.e. atomically under the exclusive lock of the
// tuple's buffer, right before the tuple is changed:
//
//   - TMOk: the change is made.
//   - TMBeingModified (another running transaction updated, deleted or
//     locked the tuple): the buffer is released, the transaction takes the
//     heavyweight tuple lock (lock.TupleTag, Exclusive) so that waiters for
//     the same tuple are served in FIFO order, waits for the other
//     transaction (txn.Manager.WaitForXact) and tries again; the tuple lock
//     is released when the operation is done (PostgreSQL's heap_update /
//     heap_lock_tuple). Waits can fail with a deadlock (SQLSTATE 40P01) or
//     the context's error (57014). WaitError (NOWAIT) fails with 55P03
//     instead of waiting, WaitSkip (SKIP LOCKED) returns TMBeingModified.
//   - TMUpdated / TMDeleted (a committed transaction changed the row): in
//     Repeatable Read and Serializable this is a serialization failure
//     (SQLSTATE 40001, "could not serialize access due to concurrent
//     update"). In Read Committed the Result is returned with the newer
//     version's TID; LockLatest follows the update chain to the latest
//     version and locks it, so that the caller can re-evaluate its
//     predicate on it and apply its change there (PostgreSQL's
//     EvalPlanQual). UpdateRow, DeleteRow and LockRow implement that loop
//     given the statement's predicate/SET list as callbacks. A deleted row
//     is skipped.
//   - TMSelfModified (the row was already changed by the current command):
//     the row is skipped, as PostgreSQL does for UPDATE/DELETE; if it was
//     changed by a later command the error 27000 is returned.
//   - TMInvisible: an error (the caller passed a tuple it cannot see).
//
// Row locks are exclusive (FOR UPDATE semantics: there are no multixacts,
// so FOR SHARE / FOR KEY SHARE are not provided).
//
// # Errors and aborts
//
// Errors carry a SQLSTATE (package errs; deadlocks are lock.ErrDeadlock,
// coded 40P01). Any error of an operation puts the transaction into the
// txn.InError state (txn.Txn.Fail): further operations fail with 25P02
// until it is aborted. Aborting needs no undo: the commit log makes the
// transaction's inserts invisible and its deletes/updates void.
//
// # Hint bits
//
// Scans and fetches set hint bits through txn.HeapVisibility's deferred
// mechanism; the hints derived by SatisfiesUpdate inside the Check hook
// (where the tuple must not be modified) are collected in a txn.Hints and
// applied after the heap operation released its buffer locks.
//
// # Indexes
//
// A Table may carry indexes (WithIndexes): Insert and Update add the new
// row version's entries to every index, checking unique indexes with an
// MVCC-aware, race-free protocol (23505; see index.go), and IndexScan
// scans a table through an index.
package table

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Table is a heap relation accessed on behalf of transactions. It is safe
// for concurrent use by several transactions; each transaction is used by
// one goroutine at a time.
type Table struct {
	m       *txn.Manager
	rel     *heap.Relation
	db      uint32
	relOID  uint32
	tag     lock.Tag
	indexes []*Index
}

// New returns a Table for rel, whose heavyweight locks use database db and
// relation OID relOID (lock.RelationTag(db, relOID) for the table,
// lock.TupleTag(db, relOID, ...) for tuples). rel must have a tuple
// descriptor.
func New(m *txn.Manager, rel *heap.Relation, db, relOID uint32) *Table {
	return &Table{m: m, rel: rel, db: db, relOID: relOID, tag: lock.RelationTag(db, relOID)}
}

// Relation returns the heap relation.
func (t *Table) Relation() *heap.Relation { return t.rel }

// Manager returns the transaction manager.
func (t *Table) Manager() *txn.Manager { return t.m }

// LockTag returns the table's heavyweight lock tag.
func (t *Table) LockTag() lock.Tag { return t.tag }

// Row is a row version: its TID, a private copy of the tuple (header
// included) and the decoded values.
type Row struct {
	TID    tuple.TID
	Tuple  tuple.Tuple
	Values []types.Datum
}

// WaitPolicy tells row-modifying operations what to do when the row is
// being modified or locked by another running transaction.
type WaitPolicy int

const (
	// WaitBlock waits for the other transaction (the default).
	WaitBlock WaitPolicy = iota
	// WaitError fails with SQLSTATE 55P03 (FOR UPDATE NOWAIT).
	WaitError
	// WaitSkip returns a Result with Status TMBeingModified without
	// waiting (FOR UPDATE SKIP LOCKED).
	WaitSkip
)

// Result describes the outcome of Update, Delete and LockTuple
// (PostgreSQL's TM_Result + TM_FailureData).
type Result struct {
	// Status is TMOk if the operation was performed. Otherwise the row
	// was not changed: TMUpdated / TMDeleted (Read Committed only; see
	// LockLatest), TMSelfModified (already changed by the current
	// command: skip it), TMBeingModified (WaitSkip only).
	Status txn.TMResult
	// Ctid is the newer version's TID for TMUpdated.
	Ctid tuple.TID
	// Xmax is the transaction that changed the row (not TMOk).
	Xmax uint64
	// Cmax is the command that changed the row (TMSelfModified).
	Cmax uint32
}

// fail marks tx failed because of err and returns err.
func fail(tx *txn.Txn, err error) error {
	if err != nil {
		tx.Fail(err)
	}
	return err
}

// start checks that tx can run commands and takes the table lock.
func (t *Table) start(ctx context.Context, tx *txn.Txn, mode lock.Mode) error {
	if err := tx.Usable(); err != nil {
		return err
	}
	if err := tx.LockOnce(ctx, t.tag, mode); err != nil {
		return fail(tx, fmt.Errorf("table: lock relation %d: %w", t.relOID, err))
	}
	return nil
}

// startWrite is start with RowExclusive/RowShare plus XID assignment.
func (t *Table) startWrite(ctx context.Context, tx *txn.Txn, mode lock.Mode) (uint64, error) {
	if err := t.start(ctx, tx, mode); err != nil {
		return 0, err
	}
	xid, err := tx.AssignXID()
	if err != nil {
		return 0, fail(tx, err)
	}
	return xid, nil
}

// LockTable acquires the table-level lock mode for tx until it ends.
func (t *Table) LockTable(ctx context.Context, tx *txn.Txn, mode lock.Mode) error {
	return t.start(ctx, tx, mode)
}

// Insert inserts a row with values (PostgreSQL's heap_insert): the
// transaction gets an XID if it has none, and the row is stamped with it
// and the current command id. It is visible to the transaction's later
// commands, and to others once it commits.
func (t *Table) Insert(ctx context.Context, tx *txn.Txn, values []types.Datum) (tuple.TID, error) {
	xid, err := t.startWrite(ctx, tx, lock.RowExclusive)
	if err != nil {
		return tuple.InvalidTID, err
	}
	tid, err := t.rel.Insert(values, xid, tx.CurCID())
	if err != nil {
		return tuple.InvalidTID, fail(tx, fmt.Errorf("table: insert: %w", err))
	}
	if err := t.insertIndexEntries(ctx, tx, tid, values); err != nil {
		return tuple.InvalidTID, fail(tx, err)
	}
	return tid, nil
}

// snapshot returns snap, or the statement snapshot of tx if nil.
func snapshot(tx *txn.Txn, snap *txn.Snapshot) (*txn.Snapshot, error) {
	if snap != nil {
		return snap, nil
	}
	return tx.Snapshot()
}

// Scanner is a sequential scan of a table with an MVCC snapshot.
type Scanner struct {
	t   *Table
	tx  *txn.Txn
	vis *txn.HeapVisibility
	sc  *heap.Scan
}

// Scan starts a sequential scan returning the rows visible to snap (the
// statement snapshot of tx if nil).
func (t *Table) Scan(ctx context.Context, tx *txn.Txn, snap *txn.Snapshot) (*Scanner, error) {
	if err := t.start(ctx, tx, lock.AccessShare); err != nil {
		return nil, err
	}
	snap, err := snapshot(tx, snap)
	if err != nil {
		return nil, fail(tx, err)
	}
	vis := t.m.HeapVisibility(t.rel, snap)
	sc, err := t.rel.Scan(vis)
	if err != nil {
		return nil, fail(tx, err)
	}
	return &Scanner{t: t, tx: tx, vis: vis, sc: sc}, nil
}

// Snapshot returns the scan's snapshot.
func (s *Scanner) Snapshot() *txn.Snapshot { return s.vis.Snapshot() }

// Next returns the next visible row, or io.EOF at the end.
func (s *Scanner) Next() (Row, error) {
	tid, tup, err := s.sc.Next()
	if herr := s.vis.ApplyHints(); herr != nil && err == nil {
		err = herr
	}
	if verr := s.vis.Err(); verr != nil {
		err = verr
	}
	if err == io.EOF {
		return Row{}, io.EOF
	}
	if err != nil {
		return Row{}, fail(s.tx, fmt.Errorf("table: scan: %w", err))
	}
	row, err := s.t.makeRow(tid, tup)
	if err != nil {
		return Row{}, fail(s.tx, err)
	}
	return row, nil
}

func (t *Table) makeRow(tid tuple.TID, tup tuple.Tuple) (Row, error) {
	vals := make([]types.Datum, t.rel.Desc().Natts())
	if err := t.rel.Deform(tup, vals); err != nil {
		return Row{}, fmt.Errorf("table: tuple %s: %w", tid, err)
	}
	return Row{TID: tid, Tuple: tup, Values: vals}, nil
}

// Fetch returns the row version at tid if it is visible to snap (the
// statement snapshot of tx if nil).
func (t *Table) Fetch(ctx context.Context, tx *txn.Txn, snap *txn.Snapshot, tid tuple.TID) (Row, bool, error) {
	if err := t.start(ctx, tx, lock.AccessShare); err != nil {
		return Row{}, false, err
	}
	snap, err := snapshot(tx, snap)
	if err != nil {
		return Row{}, false, fail(tx, err)
	}
	vis := t.m.HeapVisibility(t.rel, snap)
	tup, found, err := t.rel.Fetch(tid, vis)
	if herr := vis.ApplyHints(); herr != nil && err == nil {
		err = herr
	}
	if verr := vis.Err(); verr != nil {
		err = verr
	}
	if err != nil {
		return Row{}, false, fail(tx, fmt.Errorf("table: fetch %s: %w", tid, err))
	}
	if !found {
		return Row{}, false, nil
	}
	row, err := t.makeRow(tid, tup)
	if err != nil {
		return Row{}, false, fail(tx, err)
	}
	return row, true, nil
}

// errAlreadyLocked makes the LockTuple check skip a tuple already locked
// by the own transaction.
var errAlreadyLocked = errors.New("table: tuple already locked by own transaction")

// modify runs do (a heap operation taking a Check) on the tuple at tid
// until the conflict check passes or yields a final result, waiting for
// other transactions as described in the package documentation. lockOnly
// makes a tuple already locked by tx count as done.
func (t *Table) modify(ctx context.Context, tx *txn.Txn, tid tuple.TID, wait WaitPolicy, lockOnly bool,
	do func(heap.Check) error) (res Result, err error) {
	xid, cid := tx.XID(), tx.CurCID()
	hints := txn.NewHints(t.rel)
	defer func() {
		if herr := hints.Apply(); herr != nil && err == nil {
			err = herr
		}
	}()
	tupTag := lock.TupleTag(t.db, t.relOID, uint32(tid.Block), uint16(tid.Offset))
	haveTupleLock := false
	defer func() {
		if haveTupleLock {
			if rerr := t.m.Locks().Release(tx.Owner(), tupTag, lock.Exclusive); rerr != nil && err == nil {
				err = rerr
			}
		}
	}()
	for {
		var ur txn.UpdateResult
		check := func(ctid tuple.TID, tup tuple.Tuple) error {
			h := txn.HeaderOf(tup)
			r, err := txn.SatisfiesUpdate(h, xid, cid, t.m)
			if err != nil {
				return err
			}
			hints.Add(ctid, h, r.Hints)
			ur = r
			if r.Result != txn.TMOk {
				return txn.ErrConflict
			}
			if lockOnly && h.Xmax == xid && h.Infomask&tuple.InfomaskXmaxLockOnly != 0 {
				return errAlreadyLocked
			}
			return nil
		}
		err := do(check)
		switch {
		case err == nil, errors.Is(err, errAlreadyLocked):
			return Result{Status: txn.TMOk}, nil
		case errors.Is(err, heap.ErrTupleNotFound):
			return Result{}, errs.Wrap(errs.InternalError, err, "table: no tuple at %s", tid)
		case !errors.Is(err, txn.ErrConflict):
			return Result{}, err
		}
		res := Result{Status: ur.Result, Ctid: ur.Ctid, Xmax: ur.Xmax, Cmax: ur.Cmax}
		if ur.Result != txn.TMBeingModified {
			return res, nil
		}
		switch wait {
		case WaitError:
			return Result{}, errs.New(errs.LockNotAvailable, "could not obtain lock on row in relation %d", t.relOID)
		case WaitSkip:
			return res, nil
		}
		if !haveTupleLock {
			// Queue fairly behind earlier waiters for this tuple.
			if err := t.m.Locks().Acquire(ctx, tx.Owner(), tupTag, lock.Exclusive); err != nil {
				return Result{}, err
			}
			haveTupleLock = true
		}
		if err := t.m.WaitForXact(ctx, tx, ur.Xmax); err != nil {
			return Result{}, err
		}
	}
}

// finish turns a final non-Ok result into an error where PostgreSQL
// raises one (what is "update"/"delete"/"lock" for messages).
func finish(tx *txn.Txn, res Result, what string) (Result, error) {
	switch res.Status {
	case txn.TMUpdated, txn.TMDeleted:
		if tx.Isolation() != txn.ReadCommitted {
			kind := "update"
			if res.Status == txn.TMDeleted {
				kind = "delete"
			}
			return res, errs.New(errs.SerializationFailure, "could not serialize access due to concurrent %s", kind)
		}
	case txn.TMSelfModified:
		if res.Cmax != tx.CurCID() {
			return res, errs.New(errs.TriggeredDataChangeViolation,
				"tuple to be %s was already modified by an operation triggered by the current command", what)
		}
	case txn.TMInvisible:
		return res, errs.New(errs.InternalError, "attempted to %s invisible tuple", what)
	}
	return res, nil
}

// Update replaces the row version at tid by a new version with newValues
// (PostgreSQL's heap_update) and returns the new version's TID if
// res.Status is TMOk. See the package documentation for the other
// results; in Repeatable Read and Serializable, TMUpdated and TMDeleted
// are returned as serialization failures (SQLSTATE 40001).
func (t *Table) Update(ctx context.Context, tx *txn.Txn, tid tuple.TID, newValues []types.Datum) (tuple.TID, Result, error) {
	if _, err := t.startWrite(ctx, tx, lock.RowExclusive); err != nil {
		return tuple.InvalidTID, Result{}, err
	}
	tup, err := tuple.Form(t.rel.Desc(), newValues)
	if err != nil {
		return tuple.InvalidTID, Result{}, fail(tx, fmt.Errorf("table: update: %w", err))
	}
	newTID := tuple.InvalidTID
	res, err := t.modify(ctx, tx, tid, WaitBlock, false, func(check heap.Check) error {
		var err error
		newTID, err = t.rel.UpdateChecked(tid, tup, tx.XID(), tx.CurCID(), check)
		return err
	})
	if err == nil {
		res, err = finish(tx, res, "updated")
	}
	if err != nil {
		return tuple.InvalidTID, res, fail(tx, fmt.Errorf("table: update %s: %w", tid, err))
	}
	if res.Status != txn.TMOk {
		newTID = tuple.InvalidTID
	} else if err := t.insertIndexEntries(ctx, tx, newTID, newValues); err != nil {
		return tuple.InvalidTID, res, fail(tx, err)
	}
	return newTID, res, nil
}

// Delete deletes the row version at tid (PostgreSQL's heap_delete); see
// Update for the results.
func (t *Table) Delete(ctx context.Context, tx *txn.Txn, tid tuple.TID) (Result, error) {
	if _, err := t.startWrite(ctx, tx, lock.RowExclusive); err != nil {
		return Result{}, err
	}
	res, err := t.modify(ctx, tx, tid, WaitBlock, false, func(check heap.Check) error {
		return t.rel.SetXmaxChecked(tid, tx.XID(), tx.CurCID(), false, check)
	})
	if err == nil {
		res, err = finish(tx, res, "deleted")
	}
	if err != nil {
		return res, fail(tx, fmt.Errorf("table: delete %s: %w", tid, err))
	}
	return res, nil
}

// LockTuple locks the row version at tid FOR UPDATE (PostgreSQL's
// heap_lock_tuple with LockTupleExclusive): until tx ends, other
// transactions cannot update, delete or lock it. Locking a row tx already
// locked or changed earlier is a no-op success. See Update for the
// results and wait for the wait policy.
func (t *Table) LockTuple(ctx context.Context, tx *txn.Txn, tid tuple.TID, wait WaitPolicy) (Result, error) {
	res, err := t.lockTuple(ctx, tx, tid, wait)
	if err == nil {
		res, err = finish(tx, res, "locked")
	}
	if err != nil {
		return res, fail(tx, fmt.Errorf("table: lock tuple %s: %w", tid, err))
	}
	return res, nil
}

// lockTuple is LockTuple without the final result processing.
func (t *Table) lockTuple(ctx context.Context, tx *txn.Txn, tid tuple.TID, wait WaitPolicy) (Result, error) {
	if _, err := t.startWrite(ctx, tx, lock.RowShare); err != nil {
		return Result{}, err
	}
	return t.modify(ctx, tx, tid, wait, true, func(check heap.Check) error {
		return t.rel.SetXmaxChecked(tid, tx.XID(), tx.CurCID(), true, check)
	})
}

// LockLatest is the EvalPlanQual helper (PostgreSQL's table_tuple_lock
// with TUPLE_LOCK_FLAG_FIND_LAST_VERSION) for Read Committed: starting at
// the row version at tid, it follows the update chain to the latest
// version, waiting for running updaters, locks it FOR UPDATE and returns
// it. found is false if the row was deleted (or the latest version was
// already changed by the current command). In Repeatable Read and
// Serializable a concurrent change is a serialization failure instead.
// The caller re-checks its predicate on the returned row and applies its
// change to it (it stays locked either way).
func (t *Table) LockLatest(ctx context.Context, tx *txn.Txn, tid tuple.TID) (row Row, found bool, err error) {
	cur := tid
	for {
		res, err := t.lockTuple(ctx, tx, cur, WaitBlock)
		if err == nil && res.Status != txn.TMUpdated {
			res, err = finish(tx, res, "locked")
		}
		if err != nil {
			return Row{}, false, fail(tx, fmt.Errorf("table: lock latest version of %s: %w", tid, err))
		}
		switch res.Status {
		case txn.TMOk:
			tup, ok, err := t.rel.Fetch(cur, heap.SeeAll)
			if err == nil && !ok {
				err = errs.New(errs.InternalError, "table: locked tuple %s vanished", cur)
			}
			if err == nil {
				row, err = t.makeRow(cur, tup)
			}
			if err != nil {
				return Row{}, false, fail(tx, err)
			}
			return row, true, nil
		case txn.TMUpdated:
			if tx.Isolation() != txn.ReadCommitted {
				_, err := finish(tx, res, "locked")
				return Row{}, false, fail(tx, err)
			}
			// The newer version must have been created by the updater
			// (PostgreSQL checks Xmin against the prior Xmax because
			// VACUUM may have reused the slot).
			next, ok, err := t.rel.Fetch(res.Ctid, heap.SeeAll)
			if err != nil {
				return Row{}, false, fail(tx, err)
			}
			if !ok || next.Xmin() != res.Xmax {
				return Row{}, false, nil
			}
			cur = res.Ctid
		default: // TMDeleted, TMSelfModified
			return Row{}, false, nil
		}
	}
}

// UpdateFunc evaluates an UPDATE on a row version: it re-checks the
// statement's predicate (ok=false: the row no longer qualifies) and
// computes the new values (the SET list).
type UpdateFunc func(row Row) (newValues []types.Datum, ok bool, err error)

// UpdateRow updates row, found by a scan with the statement's snapshot,
// as an UPDATE statement does (PostgreSQL's ExecUpdate): fn computes the
// new values from row. If a committed transaction changed the row
// meanwhile, Read Committed re-evaluates fn on the latest version (locked
// by LockLatest) and updates that one, or skips the row if it was deleted
// or fn rejects it; Repeatable Read fails with SQLSTATE 40001. A row
// already changed by the current command is skipped. It returns the new
// version and whether the row was updated.
func (t *Table) UpdateRow(ctx context.Context, tx *txn.Txn, row Row, fn UpdateFunc) (Row, bool, error) {
	cur := row
	for {
		vals, ok, err := fn(cur)
		if err != nil {
			return Row{}, false, fail(tx, err)
		}
		if !ok {
			return Row{}, false, nil
		}
		newTID, res, err := t.Update(ctx, tx, cur.TID, vals)
		if err != nil {
			return Row{}, false, err
		}
		switch res.Status {
		case txn.TMOk:
			return Row{TID: newTID, Values: vals}, true, nil
		case txn.TMUpdated:
			latest, found, err := t.LockLatest(ctx, tx, cur.TID)
			if err != nil || !found {
				return Row{}, false, err
			}
			cur = latest
		default: // TMDeleted, TMSelfModified: skip
			return Row{}, false, nil
		}
	}
}

// DeleteRow deletes row, found by a scan with the statement's snapshot, as
// a DELETE statement does (PostgreSQL's ExecDelete), with the same
// concurrent-update handling as UpdateRow: where re-checks the predicate
// on a newer version (nil: always true). It reports whether a row was
// deleted.
func (t *Table) DeleteRow(ctx context.Context, tx *txn.Txn, row Row, where func(Row) (bool, error)) (bool, error) {
	cur := row
	for {
		res, err := t.Delete(ctx, tx, cur.TID)
		if err != nil {
			return false, err
		}
		switch res.Status {
		case txn.TMOk:
			return true, nil
		case txn.TMUpdated:
			latest, found, err := t.LockLatest(ctx, tx, cur.TID)
			if err != nil || !found {
				return false, err
			}
			if where != nil {
				ok, err := where(latest)
				if err != nil {
					return false, fail(tx, err)
				}
				if !ok {
					return false, nil
				}
			}
			cur = latest
		default:
			return false, nil
		}
	}
}

// LockRow locks row, found by a scan with the statement's snapshot, FOR
// UPDATE as SELECT ... FOR UPDATE does (PostgreSQL's ExecLockRows): if a
// committed transaction updated it meanwhile, Read Committed locks the
// latest version and returns it if where (nil: always true) accepts it.
// It returns the locked row (the latest version) and whether it qualifies;
// with WaitSkip, rows locked by others are skipped.
func (t *Table) LockRow(ctx context.Context, tx *txn.Txn, row Row, wait WaitPolicy, where func(Row) (bool, error)) (Row, bool, error) {
	res, err := t.LockTuple(ctx, tx, row.TID, wait)
	if err != nil {
		return Row{}, false, err
	}
	switch res.Status {
	case txn.TMOk:
		return row, true, nil
	case txn.TMUpdated:
		latest, found, err := t.LockLatest(ctx, tx, row.TID)
		if err != nil || !found {
			return Row{}, false, err
		}
		if where != nil {
			ok, err := where(latest)
			if err != nil {
				return Row{}, false, fail(tx, err)
			}
			if !ok {
				return Row{}, false, nil
			}
		}
		return latest, true, nil
	}
	return Row{}, false, nil
}
