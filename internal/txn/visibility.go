package txn

import (
	"fmt"
	"slices"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
)

// Special transaction ids (as in PostgreSQL's transam.h). 0 is invalid.
const (
	// InvalidXID is the invalid transaction id (no Xmax, no XID assigned).
	InvalidXID uint64 = 0
	// BootstrapXID is used for rows created by initdb; it is always
	// considered committed.
	BootstrapXID uint64 = 1
	// FrozenXID is always considered committed (kept for compatibility;
	// with 64-bit XIDs nothing needs to be frozen).
	FrozenXID uint64 = 2
	// FirstNormalXID is the first XID handed out to transactions.
	FirstNormalXID uint64 = 3
)

// Snapshot is an MVCC snapshot (PostgreSQL's SnapshotData for
// SNAPSHOT_MVCC): the set of transactions whose effects it sees.
//
// A transaction xid is considered running ("in the snapshot", i.e. its
// effects are invisible) if xid >= Xmax, or Xmin <= xid < Xmax and xid is
// in Xip. Every other xid (below Xmax and not in Xip) had finished when the
// snapshot was taken, so its commit-log status is final.
//
// The taking transaction's own changes are judged by command id instead:
// rows it inserted are visible if inserted by an earlier command (Cmin <
// CurCID), rows it deleted are invisible if deleted by an earlier command
// (Cmax < CurCID).
type Snapshot struct {
	// Xmin is the smallest XID running when the snapshot was taken (or
	// Xmax if none): every xid below it had finished.
	Xmin uint64
	// Xmax is the next XID to be assigned when the snapshot was taken:
	// every xid at or above it is invisible.
	Xmax uint64
	// Xip holds the XIDs running when the snapshot was taken, sorted
	// ascending; all are in [Xmin, Xmax). It is shared between copies
	// and must not be modified.
	Xip []uint64
	// CurXID is the XID of the snapshot's own transaction (0 if it had
	// none when the snapshot was taken; see IsCurrent).
	CurXID uint64
	// CurCID is the command id of the statement using the snapshot.
	CurCID uint32

	// txn, if non-nil, is consulted by IsCurrent for an XID assigned
	// after the snapshot was taken.
	txn *Txn
}

// XidInSnapshot reports whether xid must be considered running by the
// snapshot (PostgreSQL's XidInMVCCSnapshot). The caller checks for the
// snapshot's own transaction first.
func (s *Snapshot) XidInSnapshot(xid uint64) bool {
	if xid < s.Xmin {
		return false
	}
	if xid >= s.Xmax {
		return true
	}
	_, found := slices.BinarySearch(s.Xip, xid)
	return found
}

// IsCurrent reports whether xid is the snapshot's own transaction
// (PostgreSQL's TransactionIdIsCurrentTransactionId).
func (s *Snapshot) IsCurrent(xid uint64) bool {
	if xid == InvalidXID {
		return false
	}
	if xid == s.CurXID {
		return true
	}
	return s.txn != nil && xid == s.txn.XID()
}

// String returns a compact description of the snapshot.
func (s *Snapshot) String() string {
	return fmt.Sprintf("snapshot{xmin=%d xmax=%d xip=%v cur=%d/%d}", s.Xmin, s.Xmax, s.Xip, s.CurXID, s.CurCID)
}

// Oracle answers transaction status questions for the visibility
// functions. Manager implements it. Both methods may be called while a
// heap buffer is share-locked, so they must not take heap buffer locks.
type Oracle interface {
	// IsInProgress reports whether xid is currently running.
	IsInProgress(xid uint64) bool
	// DidCommit reports whether xid committed. For an xid that is not
	// running the answer is final; a finished xid that did not commit
	// aborted (or crashed).
	DidCommit(xid uint64) (bool, error)
}

// Header is the part of a heap tuple header the visibility functions look
// at.
type Header struct {
	Xmin, Xmax uint64
	Cmin, Cmax uint32
	Infomask   tuple.Infomask
	// Ctid points to the newer version if the row was updated.
	Ctid tuple.TID
}

// HeaderOf extracts the header of t.
func HeaderOf(t tuple.Tuple) Header {
	return Header{Xmin: t.Xmin(), Xmax: t.Xmax(), Cmin: t.Cmin(), Cmax: t.Cmax(), Infomask: t.Infomask(), Ctid: t.Ctid()}
}

func (h *Header) has(m tuple.Infomask) bool { return h.Infomask&m != 0 }

// xmaxInvalid reports whether Xmax is known to be invalid or aborted.
func (h *Header) xmaxInvalid() bool { return h.Xmax == InvalidXID || h.has(tuple.InfomaskXmaxInvalid) }

func (h *Header) lockOnly() bool { return h.has(tuple.InfomaskXmaxLockOnly) }

// didCommit is Oracle.DidCommit with the special XIDs handled.
func didCommit(o Oracle, xid uint64) (bool, error) {
	switch xid {
	case InvalidXID:
		return false, nil
	case BootstrapXID, FrozenXID:
		return true, nil
	}
	return o.DidCommit(xid)
}

func isInProgress(o Oracle, xid uint64) bool {
	if xid < FirstNormalXID {
		return false
	}
	return o.IsInProgress(xid)
}

// Hint bits. Every function below returns, besides its verdict, the hint
// bits (a subset of InfomaskXminCommitted, InfomaskXminInvalid,
// InfomaskXmaxCommitted, InfomaskXmaxInvalid) that may be set on the tuple
// because they were derived from a final transaction status: a commit is
// final and durable once the committer has left the running set (commits
// are flushed before that), and a finished transaction that did not commit
// never will. XmaxCommitted is never returned for a lock-only Xmax (a
// finished locker yields XmaxInvalid instead). The bits are only valid for
// the exact Xmin/Xmax values the decision was made on.

// SatisfiesMVCC reports whether the tuple with header h is visible to
// snapshot s (PostgreSQL's HeapTupleSatisfiesMVCC, without multixacts and
// subtransactions).
func SatisfiesMVCC(h Header, s *Snapshot, o Oracle) (visible bool, hints tuple.Infomask, err error) {
	if !h.has(tuple.InfomaskXminCommitted) {
		switch {
		case h.has(tuple.InfomaskXminInvalid) || h.Xmin == InvalidXID:
			return false, 0, nil
		case s.IsCurrent(h.Xmin):
			if h.Cmin >= s.CurCID {
				return false, 0, nil // inserted after the scan started
			}
			if h.xmaxInvalid() || h.lockOnly() {
				return true, 0, nil
			}
			if !s.IsCurrent(h.Xmax) {
				// Deleted by someone else: impossible without
				// subtransactions (nobody else sees the row); the
				// deleter cannot have committed. Treat as not deleted.
				return true, 0, nil
			}
			return h.Cmax >= s.CurCID, 0, nil // deleted after the scan started?
		case s.XidInSnapshot(h.Xmin):
			return false, 0, nil
		default:
			ok, err := didCommit(o, h.Xmin)
			if err != nil {
				return false, 0, err
			}
			if !ok {
				return false, tuple.InfomaskXminInvalid, nil
			}
			hints |= tuple.InfomaskXminCommitted
		}
	} else if !s.IsCurrent(h.Xmin) && s.XidInSnapshot(h.Xmin) {
		// Committed by now, but not yet when the snapshot was taken.
		return false, hints, nil
	}

	// Xmin is visible.
	if h.xmaxInvalid() || h.lockOnly() {
		return true, hints, nil
	}
	if !h.has(tuple.InfomaskXmaxCommitted) {
		if s.IsCurrent(h.Xmax) {
			return h.Cmax >= s.CurCID, hints, nil
		}
		if s.XidInSnapshot(h.Xmax) {
			return true, hints, nil
		}
		ok, err := didCommit(o, h.Xmax)
		if err != nil {
			return false, 0, err
		}
		if !ok {
			return true, hints | tuple.InfomaskXmaxInvalid, nil
		}
		return false, hints | tuple.InfomaskXmaxCommitted, nil
	}
	// Xmax committed (hint): deleted unless the deleter was still running
	// for the snapshot.
	if s.XidInSnapshot(h.Xmax) {
		return true, hints, nil
	}
	return false, hints, nil
}

// TMResult is the result of SatisfiesUpdate (PostgreSQL's TM_Result).
type TMResult int

const (
	// TMOk: the tuple may be updated/deleted/locked.
	TMOk TMResult = iota
	// TMInvisible: the tuple is not visible to the command at all (e.g.
	// inserted by a later command of the own transaction, or by a
	// transaction that aborted).
	TMInvisible
	// TMSelfModified: the tuple was already updated/deleted by the own
	// transaction, by the current or a later command (Cmax >= CurCID).
	TMSelfModified
	// TMUpdated: the tuple was updated by a committed transaction; Ctid
	// points to the newer version.
	TMUpdated
	// TMDeleted: the tuple was deleted by a committed transaction.
	TMDeleted
	// TMBeingModified: another running transaction (Xmax) updated,
	// deleted or locked the tuple: wait for it (WaitForXact) and check
	// again.
	TMBeingModified
)

// String returns the result name.
func (r TMResult) String() string {
	switch r {
	case TMOk:
		return "Ok"
	case TMInvisible:
		return "Invisible"
	case TMSelfModified:
		return "SelfModified"
	case TMUpdated:
		return "Updated"
	case TMDeleted:
		return "Deleted"
	case TMBeingModified:
		return "BeingModified"
	}
	return fmt.Sprintf("TMResult(%d)", int(r))
}

// UpdateResult is returned by SatisfiesUpdate.
type UpdateResult struct {
	Result TMResult
	// Xmax is the transaction that modified/locks the tuple (TMUpdated,
	// TMDeleted, TMBeingModified, TMSelfModified).
	Xmax uint64
	// Cmax is the command id of the own modification (TMSelfModified).
	Cmax uint32
	// Ctid is the tuple's Ctid: the newer version for TMUpdated.
	Ctid tuple.TID
	// Hints are hint bits that may be set (see above).
	Hints tuple.Infomask
}

// SatisfiesUpdate decides whether the command curCID of the transaction
// curXID (0 if it has no XID yet) may update, delete or lock the tuple
// with header h (PostgreSQL's HeapTupleSatisfiesUpdate). It does not use a
// snapshot: it reports the tuple's current state. Unlike PostgreSQL, a
// row locked only by the own transaction yields TMOk (there are no lock
// strengths to compare: XmaxLockOnly is an exclusive row lock).
func SatisfiesUpdate(h Header, curXID uint64, curCID uint32, o Oracle) (UpdateResult, error) {
	isCur := func(x uint64) bool { return x != InvalidXID && x == curXID }
	res := UpdateResult{Xmax: h.Xmax, Ctid: h.Ctid}
	ret := func(r TMResult) (UpdateResult, error) { res.Result = r; return res, nil }

	if !h.has(tuple.InfomaskXminCommitted) {
		switch {
		case h.has(tuple.InfomaskXminInvalid) || h.Xmin == InvalidXID:
			return ret(TMInvisible)
		case isCur(h.Xmin):
			if h.Cmin >= curCID {
				return ret(TMInvisible) // inserted after the scan started
			}
			if h.xmaxInvalid() {
				return ret(TMOk)
			}
			if h.lockOnly() {
				if isCur(h.Xmax) || !isInProgress(o, h.Xmax) {
					return ret(TMOk)
				}
				return ret(TMBeingModified)
			}
			if !isCur(h.Xmax) {
				// Impossible without subtransactions; the other
				// transaction cannot have committed a change of a row
				// it could not see.
				return ret(TMOk)
			}
			res.Cmax = h.Cmax
			if h.Cmax >= curCID {
				return ret(TMSelfModified) // updated after the scan started
			}
			return ret(TMInvisible) // updated before the scan started
		case isInProgress(o, h.Xmin):
			return ret(TMInvisible)
		default:
			ok, err := didCommit(o, h.Xmin)
			if err != nil {
				return UpdateResult{}, err
			}
			if !ok {
				res.Hints |= tuple.InfomaskXminInvalid
				return ret(TMInvisible)
			}
			res.Hints |= tuple.InfomaskXminCommitted
		}
	}

	// Xmin committed.
	if h.xmaxInvalid() {
		return ret(TMOk)
	}
	if h.has(tuple.InfomaskXmaxCommitted) {
		if h.lockOnly() {
			return ret(TMOk) // never set together; be lenient
		}
		if h.has(tuple.InfomaskUpdated) {
			return ret(TMUpdated)
		}
		return ret(TMDeleted)
	}
	if isCur(h.Xmax) {
		if h.lockOnly() {
			return ret(TMOk)
		}
		res.Cmax = h.Cmax
		if h.Cmax >= curCID {
			return ret(TMSelfModified)
		}
		return ret(TMInvisible)
	}
	if isInProgress(o, h.Xmax) {
		return ret(TMBeingModified)
	}
	ok, err := didCommit(o, h.Xmax)
	if err != nil {
		return UpdateResult{}, err
	}
	if !ok || h.lockOnly() {
		// Aborted/crashed modifier, or a finished locker: the lock is
		// gone either way.
		res.Hints |= tuple.InfomaskXmaxInvalid
		return ret(TMOk)
	}
	res.Hints |= tuple.InfomaskXmaxCommitted
	if h.has(tuple.InfomaskUpdated) {
		return ret(TMUpdated)
	}
	return ret(TMDeleted)
}

// DirtyResult is returned by SatisfiesDirty.
type DirtyResult struct {
	Visible bool
	// XminInProgress / XmaxInProgress are set to the running inserter /
	// deleter of a visible tuple (PostgreSQL returns them in the dirty
	// snapshot's xmin/xmax), so that the caller can wait for it.
	XminInProgress, XmaxInProgress uint64
	Hints                          tuple.Infomask
}

// SatisfiesDirty reports whether the tuple is visible to a "dirty"
// snapshot (PostgreSQL's HeapTupleSatisfiesDirty): the effects of
// committed and of running transactions are both visible, as are the own
// transaction's (curXID) changes regardless of command id. Used by
// uniqueness checks, which must wait for running inserters/deleters.
func SatisfiesDirty(h Header, curXID uint64, o Oracle) (DirtyResult, error) {
	isCur := func(x uint64) bool { return x != InvalidXID && x == curXID }
	var r DirtyResult
	if !h.has(tuple.InfomaskXminCommitted) {
		switch {
		case h.has(tuple.InfomaskXminInvalid) || h.Xmin == InvalidXID:
			return r, nil
		case isCur(h.Xmin):
			if h.xmaxInvalid() || h.lockOnly() || !isCur(h.Xmax) {
				r.Visible = true
			}
			return r, nil
		case isInProgress(o, h.Xmin):
			r.XminInProgress = h.Xmin
			r.Visible = true
			return r, nil
		default:
			ok, err := didCommit(o, h.Xmin)
			if err != nil {
				return DirtyResult{}, err
			}
			if !ok {
				r.Hints = tuple.InfomaskXminInvalid
				return r, nil
			}
			r.Hints = tuple.InfomaskXminCommitted
		}
	}
	if h.xmaxInvalid() || h.lockOnly() {
		r.Visible = true
		return r, nil
	}
	if h.has(tuple.InfomaskXmaxCommitted) {
		return r, nil
	}
	if isCur(h.Xmax) {
		return r, nil
	}
	if isInProgress(o, h.Xmax) {
		r.XmaxInProgress = h.Xmax
		r.Visible = true
		return r, nil
	}
	ok, err := didCommit(o, h.Xmax)
	if err != nil {
		return DirtyResult{}, err
	}
	if !ok {
		r.Hints |= tuple.InfomaskXmaxInvalid
		r.Visible = true
		return r, nil
	}
	r.Hints |= tuple.InfomaskXmaxCommitted
	return r, nil
}

// SatisfiesSelf reports whether the tuple is visible to a "self" snapshot
// (PostgreSQL's HeapTupleSatisfiesSelf): committed effects plus all of the
// own transaction's (curXID) changes so far, regardless of command id;
// running transactions' effects are invisible.
func SatisfiesSelf(h Header, curXID uint64, o Oracle) (bool, tuple.Infomask, error) {
	r, err := SatisfiesDirty(h, curXID, o)
	if err != nil {
		return false, 0, err
	}
	if r.XminInProgress != 0 {
		return false, r.Hints, nil // running inserter: invisible
	}
	// A running deleter leaves the row visible: already so in r.
	return r.Visible, r.Hints, nil
}
