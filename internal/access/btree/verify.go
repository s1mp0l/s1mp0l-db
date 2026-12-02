package btree

import (
	"bytes"
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Stats summarizes the structure of an index (returned by Verify).
type Stats struct {
	// Levels is the number of levels (1 = the root is a leaf).
	Levels int
	// Pages[l] is the number of pages at level l (0 = leaves).
	Pages []int
	// LeafItems is the number of leaf entries, DeadItems how many of
	// them are marked LP_DEAD.
	LeafItems, DeadItems int
	// IncompleteSplits is the number of pages flagged INCOMPLETE_SPLIT.
	IncompleteSplits int
	// Blocks is the relation size; UnusedBlocks counts all-zero pages
	// (allocated by splits that never happened because of a crash).
	Blocks, UnusedBlocks int
}

// vpage is a verified copy of a tree page.
type vpage struct {
	blk        page.BlockNumber
	p          page.Page
	lowKey     []byte // high key of the left sibling (nil if leftmost)
	incomplete bool
}

// Verify checks the structure of the whole index, like PostgreSQL's
// amcheck bt_index_parent_check, and returns its statistics. The index must
// not be modified concurrently (pages are read one at a time). It checks:
//
//   - the metapage, and that the root is the leftmost page of the top
//     level, with right siblings only through incomplete splits;
//   - on every page: page header and line pointers, page kind, level,
//     leaf flag, item formats (leaf items on leaves, pivots with valid
//     downlinks on internal pages, minus infinity first), and that the
//     items are strictly ascending, at or above the page's low key (the
//     left sibling's high key) and below its own high key;
//   - sibling links: each level is a chain from its leftmost page whose
//     left-links mirror the right-links, without cycles;
//   - downlinks: the downlinks of each internal level, in order, point
//     to exactly the pages of the level below that have no left sibling
//     with an incomplete split, and each downlink's key equals the
//     child's low key (minus infinity: the parent's low key), so the
//     parent's keys bound the children;
//   - every block of the relation is the metapage, reachable, or never
//     initialized (all zeros).
func (ix *Index) Verify() (*Stats, error) {
	nblocks, err := ix.e.Smgr().NBlocks(ix.rel, smgr.MainFork)
	if err != nil {
		return nil, fmt.Errorf("btree: verify: %w", err)
	}
	root, rootLevel, err := ix.getRoot()
	if err != nil {
		return nil, err
	}
	if root == MetaBlock || root >= nblocks {
		return nil, fmt.Errorf("%w: root block %d out of range (%d blocks)", ErrCorrupt, root, nblocks)
	}
	st := &Stats{Levels: int(rootLevel) + 1, Pages: make([]int, rootLevel+1), Blocks: int(nblocks)}
	seen := map[page.BlockNumber]bool{MetaBlock: true}

	var upper []*vpage
	start := root
	for level := int(rootLevel); level >= 0; level-- {
		pages, err := ix.verifyLevel(start, uint32(level), nblocks, seen, st)
		if err != nil {
			return nil, err
		}
		if level == int(rootLevel) {
			for k, vp := range pages[1:] {
				if !pages[k].incomplete {
					return nil, fmt.Errorf("%w: root level has sibling %d without incomplete root split", ErrCorrupt, vp.blk)
				}
			}
		} else if err := ix.verifyDownlinks(upper, pages); err != nil {
			return nil, err
		}
		st.Pages[level] = len(pages)
		upper = pages
		if level > 0 {
			p := pages[0].p
			start = downlink(p.Item(firstData(p)))
		}
	}

	// Every block is reachable or unused.
	for blk := page.BlockNumber(0); blk < nblocks; blk++ {
		if seen[blk] {
			continue
		}
		buf, err := ix.read(blk)
		if err != nil {
			return nil, err
		}
		buf.Lock(buffer.LockShared)
		isNew := buf.Page().IsNew()
		buf.UnlockRelease()
		if !isNew {
			return nil, fmt.Errorf("%w: block %d is initialized but unreachable", ErrCorrupt, blk)
		}
		st.UnusedBlocks++
	}
	return st, nil
}

// verifyLevel walks one level from its leftmost page and checks each page.
func (ix *Index) verifyLevel(start page.BlockNumber, level uint32, nblocks page.BlockNumber,
	seen map[page.BlockNumber]bool, st *Stats) ([]*vpage, error) {
	var pages []*vpage
	prev := page.InvalidBlockNumber
	var lowKey []byte
	for blk := start; blk != page.InvalidBlockNumber; {
		if blk >= nblocks || seen[blk] {
			return nil, fmt.Errorf("%w: level %d: bad or repeated block %d", ErrCorrupt, level, blk)
		}
		seen[blk] = true
		buf, err := ix.read(blk)
		if err != nil {
			return nil, err
		}
		buf.Lock(buffer.LockShared)
		p := page.Page(bytes.Clone(buf.Page()))
		buf.UnlockRelease()
		vp := &vpage{blk: blk, p: p, lowKey: lowKey, incomplete: isIncomplete(p)}
		if err := ix.verifyPage(vp, level, prev, st); err != nil {
			return nil, fmt.Errorf("%w: level %d block %d: %v", ErrCorrupt, level, blk, err)
		}
		if vp.incomplete {
			st.IncompleteSplits++
		}
		pages = append(pages, vp)
		if !isRightmost(p) {
			lowKey = p.Item(hikeyOff)
		}
		prev, blk = blk, pRight(p)
	}
	return pages, nil
}

// cmpItems compares the complete keys (key, heap TID) of two items; minus
// infinity sorts first.
func (ix *Index) cmpItems(a, b []byte) (int, error) {
	switch ma, mb := isMinusInf(a), isMinusInf(b); {
	case ma && mb:
		return 0, nil
	case ma:
		return -1, nil
	case mb:
		return 1, nil
	}
	ka := make([]types.Datum, len(ix.kd.Columns))
	if err := ix.kd.decodeKey(itemKey(a), ka); err != nil {
		return 0, err
	}
	kb := make([]types.Datum, len(ix.kd.Columns))
	if err := ix.kd.decodeKey(itemKey(b), kb); err != nil {
		return 0, err
	}
	if c := ix.kd.compareDatums(ka, kb); c != 0 {
		return c, nil
	}
	return itemTID(a).Compare(itemTID(b)), nil
}

func (ix *Index) verifyPage(vp *vpage, level uint32, prev page.BlockNumber, st *Stats) error {
	p := vp.p
	if err := p.Verify(); err != nil {
		return err
	}
	if err := checkTreePage(p, vp.blk); err != nil {
		return err
	}
	if pLevel(p) != level {
		return fmt.Errorf("level %d", pLevel(p))
	}
	if pLeft(p) != prev {
		return fmt.Errorf("left link %d, expected %d", pLeft(p), prev)
	}
	if pFlags(p)&^(flagLeaf|flagIncompleteSplit) != 0 {
		return fmt.Errorf("unknown flags %#x", pFlags(p))
	}
	if vp.incomplete && isRightmost(p) {
		return fmt.Errorf("incomplete split on rightmost page")
	}
	leaf := level == 0
	fd, max := firstData(p), p.MaxOffset()
	for o := page.FirstOffsetNumber; o <= max; o++ {
		id := p.ItemID(o)
		if !id.HasStorage() {
			return fmt.Errorf("item %d has no storage", o)
		}
		if id.IsDead() && (!leaf || o < fd) {
			return fmt.Errorf("item %d: LP_DEAD outside leaf data", o)
		}
		it := p.Item(o)
		if !validItem(it) {
			return fmt.Errorf("item %d: malformed header", o)
		}
		var keyDst = make([]types.Datum, len(ix.kd.Columns))
		switch {
		case o < fd: // high key
			if !isPivot(it) || isMinusInf(it) || downlink(it) != page.InvalidBlockNumber {
				return fmt.Errorf("bad high key")
			}
		case leaf:
			if isPivot(it) {
				return fmt.Errorf("item %d: pivot on leaf", o)
			}
			st.LeafItems++
			if id.IsDead() {
				st.DeadItems++
			}
		default:
			if !isPivot(it) || isMinusInf(it) != (o == fd) {
				return fmt.Errorf("item %d: bad internal item (flags %#x)", o, itemFlags(it))
			}
			if downlink(it) == page.InvalidBlockNumber || downlink(it) == MetaBlock {
				return fmt.Errorf("item %d: bad downlink %d", o, downlink(it))
			}
		}
		if !isMinusInf(it) {
			if err := ix.kd.decodeKey(itemKey(it), keyDst); err != nil {
				return fmt.Errorf("item %d: %v", o, err)
			}
		}
	}
	// Ordering: low key <= first data item < ... < last < high key (on
	// internal pages the first data item is minus infinity, standing for
	// the low key, so the second must be above the low key).
	cmp := func(a, b []byte, what string, strict bool) error {
		c, err := ix.cmpItems(a, b)
		if err != nil {
			return err
		}
		if c > 0 || (c == 0 && strict) {
			return fmt.Errorf("%s", what)
		}
		return nil
	}
	if vp.lowKey != nil {
		if leaf && fd <= max {
			if err := cmp(vp.lowKey, p.Item(fd), "first item below low key", false); err != nil {
				return err
			}
		}
		if !leaf && fd+1 <= max {
			if err := cmp(vp.lowKey, p.Item(fd+1), "second item not above low key", true); err != nil {
				return err
			}
		}
		if !isRightmost(p) {
			if err := cmp(vp.lowKey, p.Item(hikeyOff), "high key not above low key", true); err != nil {
				return err
			}
		}
	}
	for o := fd + 1; o <= max; o++ {
		if err := cmp(p.Item(o-1), p.Item(o), fmt.Sprintf("items %d and %d out of order", o-1, o), true); err != nil {
			return err
		}
	}
	if !isRightmost(p) && fd <= max {
		if err := cmp(p.Item(max), p.Item(hikeyOff), "last item not below high key", true); err != nil {
			return err
		}
	}
	if leaf && fd > max && (pLeft(p) != page.InvalidBlockNumber || !isRightmost(p)) {
		return fmt.Errorf("empty leaf that is not the only leaf")
	}
	if !leaf && fd > max {
		return fmt.Errorf("empty internal page")
	}
	return nil
}

// verifyDownlinks checks that the downlinks of the internal level parents
// lead exactly to the pages of the level children below that are not
// right halves of incomplete splits, with keys equal to their low keys.
func (ix *Index) verifyDownlinks(parents, children []*vpage) error {
	i := 0
	next := func() (*vpage, error) {
		for i < len(children) {
			c := children[i]
			i++
			if i > 1 && children[i-2].incomplete {
				continue // no downlink yet
			}
			return c, nil
		}
		return nil, fmt.Errorf("%w: more downlinks than child pages", ErrCorrupt)
	}
	for _, pp := range parents {
		p := pp.p
		for o := firstData(p); o <= p.MaxOffset(); o++ {
			it := p.Item(o)
			c, err := next()
			if err != nil {
				return err
			}
			if downlink(it) != c.blk {
				return fmt.Errorf("%w: block %d item %d: downlink to %d, expected %d", ErrCorrupt, pp.blk, o, downlink(it), c.blk)
			}
			want := pp.lowKey // minus infinity stands for the parent's low key
			if !isMinusInf(it) {
				want = it
			}
			switch {
			case want == nil && c.lowKey == nil:
			case want == nil || c.lowKey == nil:
				return fmt.Errorf("%w: block %d item %d: child %d low key mismatch (leftmost)", ErrCorrupt, pp.blk, o, c.blk)
			default:
				if !bytes.Equal(itemKey(want), itemKey(c.lowKey)) || itemTID(want) != itemTID(c.lowKey) {
					return fmt.Errorf("%w: block %d item %d: downlink key differs from child %d's low key", ErrCorrupt, pp.blk, o, c.blk)
				}
			}
		}
	}
	for i < len(children) {
		if !children[i-1].incomplete {
			return fmt.Errorf("%w: child page %d has no downlink", ErrCorrupt, children[i].blk)
		}
		i++
	}
	return nil
}
