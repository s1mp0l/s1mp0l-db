package btree

import (
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
)

// This file contains the page-level apply functions. Each performs one
// page modification as a deterministic function of the page contents and
// its explicit arguments, so the do-path (btree.go) and WAL redo (wal.go)
// share them and produce identical pages (up to LP_DEAD hints, which are
// not WAL-logged). They never touch the page LSN or checksum.

// applyInsert inserts item at offset off of p, shifting the line pointers
// at off and above one position up (PostgreSQL's PageAddItem with
// shuffling). off must be in [1, MaxOffset()+1].
func applyInsert(p page.Page, off page.OffsetNumber, item []byte) error {
	maxOff := p.MaxOffset()
	if off < page.FirstOffsetNumber || off > maxOff+1 {
		return fmt.Errorf("%w: insert at offset %d of page with %d items", ErrCorrupt, off, maxOff)
	}
	if err := p.AddItemAt(item, maxOff+1, false); err != nil {
		return fmt.Errorf("btree: insert item: %w", err)
	}
	id := p.ItemID(maxOff + 1)
	for o := maxOff; o >= off; o-- {
		p.SetItemID(o+1, p.ItemID(o))
	}
	p.SetItemID(off, id)
	return nil
}

func applyClearIncomplete(p page.Page) {
	setFlags(p, pFlags(p)&^flagIncompleteSplit)
}

// fillPage formats p as a tree page with the given special fields and
// items (high key first, if any). The page LSN is preserved.
func fillPage(p page.Page, level uint32, flags uint16, left, right page.BlockNumber, items [][]byte) error {
	tmp := page.Page(make([]byte, page.Size))
	initTreePage(tmp, level, flags, left, right)
	for i, it := range items {
		if _, err := tmp.AddItem(it); err != nil {
			return fmt.Errorf("btree: fill page: item %d of %d (%d bytes): %w", i, len(items), len(it), err)
		}
	}
	tmp.SetLSN(p.LSN())
	copy(p, tmp)
	return nil
}

// splitPlan describes a page split: the original page L (the left half
// afterwards) receives newItem at newItemOff, and the resulting data
// items from index firstRight on move to the new right page R.
type splitPlan struct {
	level      uint32
	leftBlk    page.BlockNumber // L
	rightBlk   page.BlockNumber // R, the new page
	oldRight   page.BlockNumber // L's right sibling before the split
	newItemOff page.OffsetNumber
	newItem    []byte
	// firstRight indexes the combined data item list (L's data items with
	// newItem inserted at newItemOff).
	firstRight int
	// leftHK is L's new high key.
	leftHK []byte
	// rightItems is R's complete item list (high key first, if R is not
	// rightmost).
	rightItems [][]byte
}

// combinedItems returns L's data items with the new item inserted.
func (sp *splitPlan) combinedItems(p page.Page) ([][]byte, error) {
	fd := firstData(p)
	if sp.newItemOff < fd || sp.newItemOff > p.MaxOffset()+1 {
		return nil, fmt.Errorf("%w: split: new item offset %d outside [%d,%d]", ErrCorrupt, sp.newItemOff, fd, p.MaxOffset()+1)
	}
	old := pageItems(p, fd)
	pos := int(sp.newItemOff - fd)
	items := make([][]byte, 0, len(old)+1)
	items = append(items, old[:pos]...)
	items = append(items, sp.newItem)
	items = append(items, old[pos:]...)
	return items, nil
}

// applySplitLeft rebuilds the original page as the left half of the split.
func applySplitLeft(p page.Page, sp *splitPlan) error {
	items, err := sp.combinedItems(p)
	if err != nil {
		return err
	}
	if sp.firstRight < 1 || sp.firstRight >= len(items) {
		return fmt.Errorf("%w: split point %d of %d items", ErrCorrupt, sp.firstRight, len(items))
	}
	left := make([][]byte, 0, sp.firstRight+1)
	left = append(left, sp.leftHK)
	left = append(left, items[:sp.firstRight]...)
	return fillPage(p, pLevel(p), pFlags(p)|flagIncompleteSplit, pLeft(p), sp.rightBlk, left)
}

// applySplitRight formats the (new) right page of a split.
func applySplitRight(p page.Page, sp *splitPlan) error {
	var flags uint16
	if sp.level == 0 {
		flags = flagLeaf
	}
	return fillPage(p, sp.level, flags, sp.leftBlk, sp.oldRight, sp.rightItems)
}

// applyNewRoot formats p as a new root page with the given items.
func applyNewRoot(p page.Page, level uint32, items [][]byte) error {
	return fillPage(p, level, 0, page.InvalidBlockNumber, page.InvalidBlockNumber, items)
}
