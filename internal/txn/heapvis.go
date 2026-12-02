package txn

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
)

var (
	_ heap.Visibility = (*HeapVisibility)(nil)
	_ Oracle          = (*Manager)(nil)
)

// maxPendingHints bounds the hint bits a HeapVisibility remembers between
// ApplyHints calls; further hints are dropped (they are an optimization).
const maxPendingHints = 4096

type pendingHint struct {
	tid        tuple.TID
	xmin, xmax uint64
	bits       tuple.Infomask
}

// HeapVisibility is a heap.Visibility deciding with SatisfiesMVCC for a
// snapshot. It is used by one scan (goroutine) at a time.
//
// # Hint bits
//
// Visible runs under the heap page's share lock, where hint bits cannot be
// set (heap.SetHintBits needs the exclusive lock, and Visible must not take
// buffer locks). So Visible only remembers the hints its decisions allow;
// ApplyHints, called by the scan's user while holding no buffer lock
// (e.g. after every heap.Scan.Next or Relation.Fetch), re-reads each page
// under the exclusive lock and sets the hints of tuples whose Xmin/Xmax
// are still the values the hint was derived from (the hint is a function
// of those XIDs only, since their outcome is final). Hints that were not
// applied are simply lost, which is harmless.
//
// # Errors
//
// A commit-log read error makes Visible return false; the first such
// error is reported by Err, which the user must check at the end of the
// scan (and after Fetch).
type HeapVisibility struct {
	snap  *Snapshot
	o     Oracle
	hints Hints
	err   error
}

// Hints collects hint bits derived by the visibility functions while a
// buffer lock prevented setting them, and sets them later with Apply (see
// HeapVisibility). It is used by one goroutine at a time.
type Hints struct {
	rel     *heap.Relation
	pending []pendingHint
}

// NewHints returns an empty hint collection for tuples of rel.
func NewHints(rel *heap.Relation) *Hints { return &Hints{rel: rel} }

// Add remembers that bits may be set on the tuple at tid as long as its
// Xmin/Xmax are still those of h. Bits already set in h are ignored; when
// maxPendingHints hints are pending, further ones are dropped.
func (hs *Hints) Add(tid tuple.TID, h Header, bits tuple.Infomask) {
	if bits&^h.Infomask != 0 && len(hs.pending) < maxPendingHints {
		hs.pending = append(hs.pending, pendingHint{tid: tid, xmin: h.Xmin, xmax: h.Xmax, bits: bits})
	}
}

// Len returns the number of pending hints.
func (hs *Hints) Len() int { return len(hs.pending) }

// Apply sets the pending hints whose tuples still carry the XIDs they were
// derived from, and forgets all of them. The caller must not hold any
// buffer lock. Pages that cannot be read are skipped; only an error from
// WAL-logging a hint-bit full-page image is returned (after which the
// remaining hints are dropped).
func (hs *Hints) Apply() error {
	if len(hs.pending) == 0 {
		return nil
	}
	p := hs.pending
	hs.pending = hs.pending[:0]
	if hs.rel == nil {
		return nil
	}
	slices.SortFunc(p, func(a, b pendingHint) int { return cmp.Compare(a.tid.Block, b.tid.Block) })
	for i := 0; i < len(p); {
		j := i
		for j < len(p) && p[j].tid.Block == p[i].tid.Block {
			j++
		}
		if err := applyHints(hs.rel, p[i].tid.Block, p[i:j]); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// NewHeapVisibility returns a HeapVisibility for scans of rel with
// snapshot s and status oracle o (normally the Manager). rel may be nil if
// ApplyHints is never called.
func NewHeapVisibility(rel *heap.Relation, s *Snapshot, o Oracle) *HeapVisibility {
	return &HeapVisibility{snap: s, o: o, hints: Hints{rel: rel}}
}

// Snapshot returns the snapshot.
func (v *HeapVisibility) Snapshot() *Snapshot { return v.snap }

// Visible implements heap.Visibility.
func (v *HeapVisibility) Visible(tid tuple.TID, t tuple.Tuple) bool {
	h := HeaderOf(t)
	ok, hints, err := SatisfiesMVCC(h, v.snap, v.o)
	if err != nil {
		if v.err == nil {
			v.err = err
		}
		return false
	}
	v.hints.Add(tid, h, hints)
	return ok
}

// Err returns the first error encountered by Visible.
func (v *HeapVisibility) Err() error { return v.err }

// PendingHints returns the number of hints waiting for ApplyHints.
func (v *HeapVisibility) PendingHints() int { return v.hints.Len() }

// ApplyHints sets the remembered hint bits (see the type documentation).
// The caller must not hold any buffer lock. Pages that cannot be read are
// skipped; only an error from WAL-logging a hint-bit full-page image is
// returned (after which the remaining hints are dropped).
func (v *HeapVisibility) ApplyHints() error { return v.hints.Apply() }

func applyHints(rel *heap.Relation, blk page.BlockNumber, hs []pendingHint) error {
	buf, err := rel.ReadBuffer(blk)
	if err != nil {
		return nil // e.g. truncated away or unreadable: hints are optional
	}
	defer buf.Release()
	buf.Lock(buffer.LockExclusive)
	defer buf.Unlock()
	p := buf.Page()
	if p.IsNew() || p.Kind() != heap.PageKind || p.VerifyHeader() != nil {
		return nil
	}
	for _, h := range hs {
		off := h.tid.Offset
		if off < page.FirstOffsetNumber || off > p.MaxOffset() || !p.ItemID(off).IsNormal() {
			continue
		}
		t := tuple.Tuple(p.Item(off))
		if t.CheckHeader() != nil {
			continue
		}
		bits := h.bits
		if t.Xmin() != h.xmin {
			bits &^= tuple.InfomaskXminCommitted | tuple.InfomaskXminInvalid
		}
		if t.Xmax() != h.xmax {
			bits &^= tuple.InfomaskXmaxCommitted | tuple.InfomaskXmaxInvalid
		} else if t.Infomask()&tuple.InfomaskXmaxLockOnly != 0 {
			bits &^= tuple.InfomaskXmaxCommitted // never for a locker
		}
		if bits == 0 || t.Infomask()&bits == bits {
			continue
		}
		if err := heap.SetHintBits(buf, off, bits); err != nil {
			return fmt.Errorf("txn: set hint bits at %v: %w", h.tid, err)
		}
	}
	return nil
}
