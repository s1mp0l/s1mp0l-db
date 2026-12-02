package table

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/access/btree"
	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// This file is the index side of the table layer (PostgreSQL's
// execIndexing.c and nodeIndexscan.c heap access): index maintenance on
// INSERT and UPDATE, the MVCC-aware uniqueness check, and index scans that
// fetch the heap tuples with the statement's snapshot.
//
// Indexes (package btree) are transaction-unaware: an entry is added for
// every new row version and never removed (there is no VACUUM yet), so
// they contain entries for aborted inserts and dead versions. Index scans
// therefore check every entry's heap tuple against the snapshot, and the
// uniqueness check consults the heap with a dirty snapshot.
//
// There are no HOT updates: every UPDATE creates a new heap version, which
// gets an entry in every index of the table, even if no key changed.

// CodeUniqueViolation is the SQLSTATE of a unique constraint violation.
const CodeUniqueViolation errs.Code = "23505"

// codeProgramLimitExceeded is the SQLSTATE for oversized index rows.
const codeProgramLimitExceeded errs.Code = "54000"

// Index is an index of a table, maintained by Insert and Update.
type Index struct {
	// OID identifies the index (its pg_class OID).
	OID uint32
	// Name is the index name (for error messages).
	Name string
	// Tree is the B+tree.
	Tree *btree.Index
	// Cols are the 0-based positions of the key columns in the table's
	// rows; ColNames their names.
	Cols     []int
	ColNames []string
	// Unique makes Insert and Update check uniqueness (InsertUnique).
	Unique bool
}

// Key extracts the index key of a table row.
func (ix *Index) Key(row []types.Datum) []types.Datum {
	key := make([]types.Datum, len(ix.Cols))
	for i, c := range ix.Cols {
		key[i] = row[c]
	}
	return key
}

// WithIndexes returns a copy of t that maintains (and can scan) the given
// indexes.
func (t *Table) WithIndexes(ixs []*Index) *Table {
	n := *t
	n.indexes = ixs
	return &n
}

// Indexes returns the indexes maintained by t.
func (t *Table) Indexes() []*Index { return t.indexes }

// insertIndexEntries adds the entries of the row version at tid (with
// values vals) to every index (PostgreSQL's ExecInsertIndexTuples). Unique
// indexes are checked with InsertUnique: a conflicting live row is error
// 23505; a conflicting row whose inserter or deleter is still running is
// waited for, then the check is repeated (so the outcome is the same in
// Read Committed and Repeatable Read: uniqueness is checked against the
// latest committed state, not against the snapshot).
func (t *Table) insertIndexEntries(ctx context.Context, tx *txn.Txn, tid tuple.TID, vals []types.Datum) error {
	for _, ix := range t.indexes {
		key := ix.Key(vals)
		var err error
		if ix.Unique {
			err = ix.Tree.InsertUnique(ctx, key, tid, &uniqueChecker{t: t, tx: tx})
		} else {
			err = ix.Tree.Insert(key, tid)
		}
		if err != nil {
			return indexError(ix, key, err)
		}
	}
	return nil
}

// indexError converts an index insertion error to a SQL error.
func indexError(ix *Index, key []types.Datum, err error) error {
	var uv *btree.UniqueViolation
	switch {
	case errors.As(err, &uv):
		return &errs.Error{Code: CodeUniqueViolation,
			Message: fmt.Sprintf("duplicate key value violates unique constraint \"%s\"", ix.Name),
			Detail:  fmt.Sprintf("Key (%s)=(%s) already exists.", strings.Join(ix.ColNames, ", "), FormatKey(key))}
	case errors.Is(err, btree.ErrKeyTooLarge):
		return errs.Wrap(codeProgramLimitExceeded, err, "index row size exceeds btree maximum (%d) for index \"%s\"", btree.MaxItemSize, ix.Name)
	case errs.CodeOf(err) != errs.InternalError, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return errs.Wrap(errs.InternalError, err, "could not insert into index \"%s\"", ix.Name)
}

// FormatKey renders key values as PostgreSQL does in DETAIL messages
// ("1, abc"; NULL as "null").
func FormatKey(key []types.Datum) string {
	parts := make([]string, len(key))
	for i, d := range key {
		if d.IsNull() {
			parts[i] = "null"
		} else {
			parts[i] = types.Format(d)
		}
	}
	return strings.Join(parts, ", ")
}

// uniqueChecker implements btree.UniqueChecker with heap fetches and
// txn.SatisfiesDirty (PostgreSQL's _bt_check_unique with SnapshotDirty).
type uniqueChecker struct {
	t  *Table
	tx *txn.Txn
}

// CheckConflict judges an existing entry with an equal key: a row that is
// live to a dirty snapshot (committed and not deleted by a committed
// transaction, or the current transaction's own live row) is a conflict;
// a row being inserted or deleted by another running transaction makes the
// inserter wait for it; a row whose inserter aborted is dead to everyone.
// It runs under index page locks: the heap page is only share-locked and
// nothing waits.
func (u *uniqueChecker) CheckConflict(tid tuple.TID) (btree.ConflictResult, error) {
	var (
		res  btree.ConflictResult
		ferr error
	)
	_, _, err := u.t.rel.Fetch(tid, heap.VisibilityFunc(func(_ tuple.TID, tup tuple.Tuple) bool {
		h := txn.HeaderOf(tup)
		r, err := txn.SatisfiesDirty(h, u.tx.XID(), u.t.m)
		if err != nil {
			ferr = err
			return false
		}
		switch {
		case !r.Visible:
			res.Dead = XminAborted(h, r)
		case r.XminInProgress != txn.InvalidXID:
			res.WaitXID = r.XminInProgress
		case r.XmaxInProgress != txn.InvalidXID:
			res.WaitXID = r.XmaxInProgress
		default:
			res.Conflict = true
		}
		return false
	}))
	if err == nil {
		err = ferr
	}
	return res, err
}

// Wait waits for a conflicting transaction (txn.Manager.WaitForXact,
// which detects deadlocks).
func (u *uniqueChecker) Wait(ctx context.Context, xid uint64) error {
	return u.t.m.WaitForXact(ctx, u.tx, xid)
}

// XminAborted reports whether a tuple judged invisible by SatisfiesDirty
// (result r) is so because its inserter aborted: it is then dead to every
// transaction.
func XminAborted(h txn.Header, r txn.DirtyResult) bool {
	return !r.Visible && (h.Xmin == txn.InvalidXID || h.Infomask&tuple.InfomaskXminInvalid != 0 ||
		r.Hints&tuple.InfomaskXminInvalid != 0)
}

// IndexScanner is an index scan of a table (PostgreSQL's IndexScan node):
// it walks the index entries within the scan bounds in index order and
// returns the heap tuples they point to that are visible to the snapshot.
type IndexScanner struct {
	t   *Table
	tx  *txn.Txn
	vis *txn.HeapVisibility
	sc  *btree.Scan
}

// IndexScan starts an index scan of ix (one of t's indexes) with the given
// bounds, returning the rows visible to snap (the statement snapshot of tx
// if nil). It takes AccessShare on the table, like Scan.
func (t *Table) IndexScan(ctx context.Context, tx *txn.Txn, snap *txn.Snapshot, ix *Index, opts btree.ScanOptions) (*IndexScanner, error) {
	if err := t.start(ctx, tx, lock.AccessShare); err != nil {
		return nil, err
	}
	snap, err := snapshot(tx, snap)
	if err != nil {
		return nil, fail(tx, err)
	}
	sc, err := ix.Tree.Scan(opts)
	if err != nil {
		return nil, fail(tx, fmt.Errorf("table: index scan of %q: %w", ix.Name, err))
	}
	return &IndexScanner{t: t, tx: tx, vis: t.m.HeapVisibility(t.rel, snap), sc: sc}, nil
}

// Snapshot returns the scan's snapshot.
func (s *IndexScanner) Snapshot() *txn.Snapshot { return s.vis.Snapshot() }

// Next returns the next visible row in index order, or io.EOF.
func (s *IndexScanner) Next() (Row, error) {
	for {
		e, err := s.sc.Next()
		if err == io.EOF {
			return Row{}, io.EOF
		}
		if err != nil {
			return Row{}, fail(s.tx, fmt.Errorf("table: index scan: %w", err))
		}
		tup, found, err := s.t.rel.Fetch(e.TID, s.vis)
		if herr := s.vis.ApplyHints(); herr != nil && err == nil {
			err = herr
		}
		if verr := s.vis.Err(); verr != nil {
			err = verr
		}
		if err != nil {
			return Row{}, fail(s.tx, fmt.Errorf("table: index scan: fetch %s: %w", e.TID, err))
		}
		if !found {
			continue
		}
		row, err := s.t.makeRow(e.TID, tup)
		if err != nil {
			return Row{}, fail(s.tx, err)
		}
		return row, nil
	}
}

// Close ends the scan.
func (s *IndexScanner) Close() { s.sc.Close() }
