package heap

import (
	"fmt"
	"io"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Scan is a sequential scan over a heap relation, working a page at a time
// like PostgreSQL's heapgetpage in page mode: for each block it pins the
// buffer, takes a share lock, copies every visible tuple out, and unlocks
// and releases the buffer before returning any of them. No lock or pin is
// held between calls to Next, so a scan never blocks writers for long and
// may be abandoned without cleanup.
//
// The number of blocks is fixed when the scan starts: blocks added later
// (by concurrent inserts) are not visited. Tuples are returned in TID
// order. A Scan must not be used by several goroutines concurrently.
type Scan struct {
	r       *Relation
	vis     Visibility
	nblocks page.BlockNumber
	next    page.BlockNumber // next block to read

	tids []tuple.TID
	tups []tuple.Tuple
	pos  int
}

// Scan starts a sequential scan returning the tuples vis reports visible.
func (r *Relation) Scan(vis Visibility) (*Scan, error) {
	n, err := r.NBlocks()
	if err != nil {
		return nil, err
	}
	return &Scan{r: r, vis: vis, nblocks: n}, nil
}

// NBlocks returns the number of blocks the scan covers.
func (s *Scan) NBlocks() page.BlockNumber { return s.nblocks }

// Next returns the next visible tuple and its TID. The tuple is a private
// copy that stays valid indefinitely. At the end of the scan it returns
// io.EOF.
func (s *Scan) Next() (tuple.TID, tuple.Tuple, error) {
	for s.pos >= len(s.tups) {
		if s.next >= s.nblocks {
			return tuple.InvalidTID, nil, io.EOF
		}
		if err := s.readPage(s.next); err != nil {
			return tuple.InvalidTID, nil, err
		}
		s.next++
	}
	i := s.pos
	s.pos++
	return s.tids[i], s.tups[i], nil
}

// Deform decodes a tuple returned by Next with the relation's descriptor.
func (s *Scan) Deform(t tuple.Tuple, dst []types.Datum) error { return s.r.Deform(t, dst) }

// readPage collects the visible tuples of blk.
func (s *Scan) readPage(blk page.BlockNumber) error {
	s.tids = s.tids[:0]
	s.tups = s.tups[:0]
	s.pos = 0
	buf, err := s.r.readBuffer(blk)
	if err != nil {
		return fmt.Errorf("heap: scan: %w", err)
	}
	defer buf.Release()
	buf.Lock(buffer.LockShared)
	defer buf.Unlock()
	p := buf.Page()
	if p.IsNew() {
		return nil
	}
	if !isHeapPage(p) {
		return fmt.Errorf("%w: block %d of rel %d is not a heap page", ErrCorrupt, blk, s.r.rel)
	}
	// One fresh arena per page: tuples handed out earlier keep their own
	// memory, so they stay valid after later pages are read.
	arena := make([]byte, 0, page.Size-p.Upper())
	maxOff := p.MaxOffset()
	for off := page.FirstOffsetNumber; off <= maxOff; off++ {
		if !p.ItemID(off).IsNormal() {
			continue
		}
		t := tuple.Tuple(p.Item(off))
		if err := t.CheckHeader(); err != nil {
			return fmt.Errorf("%w: item (%d,%d): %w", ErrCorrupt, blk, off, err)
		}
		tid := tuple.TID{Block: blk, Offset: off}
		if !s.vis.Visible(tid, t) {
			continue
		}
		start := len(arena)
		arena = append(arena, t...)
		s.tids = append(s.tids, tid)
		s.tups = append(s.tups, tuple.Tuple(arena[start:len(arena):len(arena)]))
	}
	return nil
}
