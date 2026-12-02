package btree

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// ErrUniqueViolation is wrapped by the *UniqueViolation errors of
// InsertUnique (SQLSTATE 23505 at the SQL level).
var ErrUniqueViolation = errors.New("btree: duplicate key value violates unique constraint")

// UniqueViolation describes a uniqueness conflict.
type UniqueViolation struct {
	Key      []types.Datum // the key being inserted
	Existing tuple.TID     // heap TID of the conflicting entry
}

func (e *UniqueViolation) Error() string {
	parts := make([]string, len(e.Key))
	for i, d := range e.Key {
		parts[i] = d.String()
	}
	return fmt.Sprintf("%v: key (%s) already exists (heap TID %s)", ErrUniqueViolation, strings.Join(parts, ", "), e.Existing)
}

// Unwrap returns ErrUniqueViolation.
func (e *UniqueViolation) Unwrap() error { return ErrUniqueViolation }

// ConflictResult is a UniqueChecker's verdict on one existing entry.
type ConflictResult struct {
	// Conflict: the heap tuple is live (committed and not deleted, or
	// inserted/deleted by the current transaction such that it is live
	// to it): inserting would violate uniqueness.
	Conflict bool
	// WaitXID, if non-zero, is a running transaction (the tuple's
	// inserter, or the deleter of an otherwise live tuple) whose outcome
	// decides; InsertUnique releases its locks, calls Wait and retries.
	// WaitXID takes precedence over Conflict.
	WaitXID uint64
	// Dead may be set when the heap tuple is dead to every transaction
	// (e.g. its inserter aborted). The entry is then marked LP_DEAD (a
	// hint, not WAL-logged) if it is on the page being inserted into, and
	// skipped by later scans and checks.
	Dead bool
}

// UniqueChecker supplies heap visibility to InsertUnique (the integration
// layer implements it with a heap fetch and txn.SatisfiesDirty, like
// PostgreSQL's _bt_check_unique with SnapshotDirty).
type UniqueChecker interface {
	// CheckConflict is called for each existing non-dead entry whose key
	// equals the new key. It runs while index pages are locked (the
	// insertion leaf exclusively), so it must not access this index and
	// must not block on other transactions; it may lock heap and CLOG
	// pages.
	CheckConflict(existing tuple.TID) (ConflictResult, error)
	// Wait blocks until transaction xid has finished (txn.WaitForXact).
	// It is called with no index locks held.
	Wait(ctx context.Context, xid uint64) error
}

// InsertUnique inserts (key, tid) like Insert, after checking that no
// conflicting entry with an equal key exists (PostgreSQL's
// _bt_doinsert/_bt_check_unique). Keys containing NULL never conflict and
// are inserted without a check.
//
// The protocol is race-free: the descent uses the key without TID, which
// leads every inserter of an equal key to the same first leaf page L where
// the key could appear. L is held exclusively locked from the start of the
// check until the entry has been inserted, so two inserters of equal keys
// are serialized on L. While holding L, equal entries are checked on L and,
// following right-links, on the following pages (share-locked one at a
// time); then the insertion point for (key, tid) is found by moving right
// from L with lock coupling. If an existing entry's transaction is still
// running, all locks are released, Wait is called, and the whole
// operation restarts. A conflict returns a *UniqueViolation.
func (ix *Index) InsertUnique(ctx context.Context, key []types.Datum, tid tuple.TID, uc UniqueChecker) error {
	vals, item, err := ix.makeEntry(key, tid)
	if err != nil {
		return err
	}
	if hasNull(vals) {
		return ix.Insert(vals, tid)
	}
	sk0 := &scanKey{vals: vals}
	full := &scanKey{vals: vals, tid: tid, hasTID: true}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		buf, stack, err := ix.search(sk0, true, false)
		if err != nil {
			return err
		}
		waitXID, err := ix.checkUnique(buf, sk0, uc)
		if err != nil {
			buf.UnlockRelease()
			return err
		}
		if waitXID != 0 {
			buf.UnlockRelease()
			if err := uc.Wait(ctx, waitXID); err != nil {
				return err
			}
			continue
		}
		if buf, err = ix.stepRight(buf, full, stack); err != nil {
			return err
		}
		off, eq := ix.leafPosition(buf.Page(), full)
		if eq {
			buf.UnlockRelease()
			return fmt.Errorf("%w: TID %s", ErrDuplicateEntry, tid)
		}
		return ix.insertOnPage(buf, off, item, stack, nil)
	}
}

// checkUnique runs the checker on every entry equal to sk (a key without
// TID) starting on buf's page (exclusively locked, kept locked) and
// continuing right. It returns a transaction to wait for, or an error
// (*UniqueViolation for a conflict).
func (ix *Index) checkUnique(buf *buffer.Buffer, sk *scanKey, uc UniqueChecker) (waitXID uint64, err error) {
	var (
		other  *buffer.Buffer // share-locked page right of buf
		marked bool
	)
	defer func() {
		if other != nil {
			other.UnlockRelease()
		}
		if marked {
			_ = buf.MarkDirtyHint() // losing the hint is harmless
		}
	}()
	cur := buf
	off, _ := ix.leafPosition(cur.Page(), sk)
	for {
		p := cur.Page()
		for max := p.MaxOffset(); off <= max; off++ {
			it := p.Item(off)
			if ix.kd.compareEncoded(sk.vals, itemKey(it)) != 0 {
				return 0, nil
			}
			if p.ItemID(off).IsDead() {
				continue
			}
			tid := itemTID(it)
			res, err := uc.CheckConflict(tid)
			if err != nil {
				return 0, err
			}
			if res.WaitXID != 0 {
				return res.WaitXID, nil
			}
			if res.Conflict {
				return 0, &UniqueViolation{Key: sk.vals, Existing: tid}
			}
			if res.Dead && cur == buf {
				p.MarkDead(off)
				marked = true
			}
		}
		if isRightmost(p) || ix.kd.compareEncoded(sk.vals, itemKey(p.Item(hikeyOff))) != 0 {
			return 0, nil
		}
		right := pRight(p)
		if other != nil {
			other.UnlockRelease()
			other = nil
		}
		if other, err = ix.readLocked(right, buffer.LockShared); err != nil {
			return 0, err
		}
		cur = other
		off = firstData(other.Page())
	}
}

// stepRight moves the insertion position from buf (an exclusively locked
// leaf) right while sk lies beyond the high key, coupling locks (the right
// page is locked before buf is released) and finishing incomplete splits
// of the pages to the right (PostgreSQL's _bt_stepright). On error buf is
// released.
func (ix *Index) stepRight(buf *buffer.Buffer, sk *scanKey, stack *stackEntry) (*buffer.Buffer, error) {
	for ix.beyondHighKey(buf.Page(), sk, false) {
		right := pRight(buf.Page())
		rbuf, err := ix.readLocked(right, buffer.LockExclusive)
		if err != nil {
			buf.UnlockRelease()
			return nil, err
		}
		if isIncomplete(rbuf.Page()) {
			if err := ix.finishSplit(rbuf, stack); err != nil {
				buf.UnlockRelease()
				return nil, err
			}
			continue
		}
		buf.UnlockRelease()
		buf = rbuf
	}
	return buf, nil
}
