package btree

import (
	"fmt"
	"slices"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// BuildOptions configures Build.
type BuildOptions struct {
	// OnDuplicate, if set, is called for every group of two or more
	// entries with equal keys not containing NULL, in key order, with the
	// group's heap TIDs in ascending order (for CREATE UNIQUE INDEX: the
	// callback decides with heap visibility whether the group is a
	// violation). An error aborts the build and is returned.
	OnDuplicate func(key []types.Datum, tids []tuple.TID) error
}

// Build creates a new WAL-logged index in relation file rel containing
// entries (in any order), using a bottom-up sorted build (PostgreSQL's
// nbtsort.c): the entries are sorted by key and heap TID, leaf pages are
// filled left to right to fillFactorLeaf, and each upper level is built
// from the downlinks of the level below (filled to fillFactorInternal).
// Every page is written through the buffer pool and WAL-logged as a
// full-page image (log_newpage); the metapage is written last. Build must
// complete before the index is used; a crash in the middle leaves an
// unusable relation, which the caller (whose transaction does not commit)
// discards. entries is sorted in place.
func Build(e *xlog.Engine, rel smgr.RelFileID, kd *KeyDesc, entries []Entry, opts *BuildOptions) (*Index, error) {
	if err := kd.validate(); err != nil {
		return nil, err
	}
	ix := &Index{e: e, pool: e.Pool(), rel: rel, kd: kd}
	items := make([][]byte, len(entries))
	for i := range entries {
		vals, _, err := ix.makeEntry(entries[i].Key, entries[i].TID)
		if err != nil {
			return nil, err
		}
		entries[i].Key = vals
	}
	slices.SortFunc(entries, func(a, b Entry) int {
		if c := kd.compareDatums(a.Key, b.Key); c != 0 {
			return c
		}
		return a.TID.Compare(b.TID)
	})
	for i := range entries {
		if i > 0 && kd.compareDatums(entries[i-1].Key, entries[i].Key) == 0 && entries[i-1].TID == entries[i].TID {
			return nil, fmt.Errorf("%w: TID %s", ErrDuplicateEntry, entries[i].TID)
		}
		items[i] = makeLeafItem(entries[i].TID, kd.appendKey(nil, entries[i].Key))
	}
	if opts != nil && opts.OnDuplicate != nil {
		for i := 0; i < len(entries); {
			j := i + 1
			for j < len(entries) && kd.compareDatums(entries[i].Key, entries[j].Key) == 0 {
				j++
			}
			if j-i > 1 && !hasNull(entries[i].Key) {
				tids := make([]tuple.TID, 0, j-i)
				for _, en := range entries[i:j] {
					tids = append(tids, en.TID)
				}
				if err := opts.OnDuplicate(entries[i].Key, tids); err != nil {
					return nil, err
				}
			}
			i = j
		}
	}

	if _, err := e.CreateRelFork(rel, smgr.MainFork); err != nil {
		return nil, fmt.Errorf("btree: create: %w", err)
	}
	b := &builder{ix: ix, nextBlk: MetaBlock + 1}
	for _, it := range items {
		if err := b.add(0, it); err != nil {
			return nil, err
		}
	}
	root, level, err := b.finish()
	if err != nil {
		return nil, err
	}
	err = b.writePage(MetaBlock, func(p page.Page) error {
		initMetaPage(p, root, level)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ix, nil
}

// levelState is the page being filled at one level of a sorted build.
type levelState struct {
	blk    page.BlockNumber
	left   page.BlockNumber
	items  [][]byte // data items (internal pages: the first is minus infinity)
	space  int      // space used by items
	lowKey []byte   // pivot (without downlink) of the first key, nil if leftmost
}

type builder struct {
	ix      *Index
	nextBlk page.BlockNumber
	levels  []*levelState
}

func (b *builder) alloc() page.BlockNumber {
	blk := b.nextBlk
	b.nextBlk++
	return blk
}

// writePage formats block blk with fill and WAL-logs it as a full-page
// image. Blocks may be written in any order: the relation is extended
// with zero pages as needed.
func (b *builder) writePage(blk page.BlockNumber, fill func(page.Page) error) error {
	buf, err := b.ix.pool.ReadBuffer(b.ix.rel, smgr.MainFork, blk, buffer.ReadZeroAndLock)
	if err != nil {
		return fmt.Errorf("btree: build: %w", err)
	}
	defer buf.UnlockRelease()
	if err := fill(buf.Page()); err != nil {
		return err
	}
	if _, err := b.ix.e.LogNewPage(buf); err != nil {
		return fmt.Errorf("btree: build: %w", err)
	}
	return nil
}

// add appends item (a leaf item at level 0, a pivot with downlink above)
// to the current page of the level, starting a new page if the current
// one is full.
func (b *builder) add(level int, item []byte) error {
	if level == len(b.levels) {
		b.levels = append(b.levels, &levelState{blk: b.alloc(), left: page.InvalidBlockNumber})
	}
	ls := b.levels[level]
	ff := fillFactorLeaf
	if level > 0 {
		ff = fillFactorInternal
	}
	limit := int(float64(usableSpace) * ff)
	hkSpace := itemSpace(len(itemKey(item)) + pivotHeader)
	if len(ls.items) > 0 && ls.space+itemSpace(len(item))+hkSpace > limit {
		// Finish the page. Its high key is the new item's key, unless
		// that does not fit: then the last items move to the new page
		// and the high key is the first of them (the page keeps at least
		// one item; three items always fit, see MaxItemSize).
		moved := 0
		for ls.space+hkSpace > usableSpace && len(ls.items)-moved > 1 {
			moved++
			last := ls.items[len(ls.items)-moved]
			ls.space -= itemSpace(len(last))
			hkSpace = itemSpace(len(itemKey(last)) + pivotHeader)
		}
		carry := slices.Clone(ls.items[len(ls.items)-moved:])
		ls.items = ls.items[:len(ls.items)-moved]
		first := item
		if moved > 0 {
			first = carry[0]
		}
		hk := makePivot(first, page.InvalidBlockNumber)
		newBlk := b.alloc()
		if err := b.flushPage(level, ls, newBlk, hk); err != nil {
			return err
		}
		*ls = levelState{blk: newBlk, left: ls.blk, lowKey: hk}
		for _, it := range carry {
			b.appendItem(level, ls, it)
		}
	}
	b.appendItem(level, ls, item)
	return nil
}

func (b *builder) appendItem(level int, ls *levelState, item []byte) {
	if level > 0 && len(ls.items) == 0 {
		item = makeMinusInf(downlink(item))
	}
	ls.items = append(ls.items, item)
	ls.space += itemSpace(len(item))
}

// flushPage writes the finished page of a level (right sibling right,
// high key hk, both InvalidBlockNumber/nil for the last page of the
// level) and adds its downlink to the level above.
func (b *builder) flushPage(level int, ls *levelState, right page.BlockNumber, hk []byte) error {
	var flags uint16
	if level == 0 {
		flags = flagLeaf
	}
	items := ls.items
	if hk != nil {
		items = append([][]byte{hk}, items...)
	}
	err := b.writePage(ls.blk, func(p page.Page) error {
		return fillPage(p, uint32(level), flags, ls.left, right, items)
	})
	if err != nil {
		return err
	}
	if right == page.InvalidBlockNumber && level == len(b.levels)-1 {
		return nil // the root
	}
	var dl []byte
	if ls.lowKey == nil {
		dl = makeMinusInf(ls.blk)
	} else {
		dl = makePivot(ls.lowKey, ls.blk)
	}
	return b.add(level+1, dl)
}

// finish writes the last page of every level, bottom-up, and returns the
// root.
func (b *builder) finish() (page.BlockNumber, uint32, error) {
	if len(b.levels) == 0 {
		b.levels = append(b.levels, &levelState{blk: b.alloc(), left: page.InvalidBlockNumber})
	}
	for level := 0; level < len(b.levels); level++ {
		ls := b.levels[level]
		if err := b.flushPage(level, ls, page.InvalidBlockNumber, nil); err != nil {
			return 0, 0, err
		}
	}
	top := len(b.levels) - 1
	return b.levels[top].blk, uint32(top), nil
}
