package heap

import (
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
)

// This file contains the page-level "apply" functions. Each one performs
// one heap page modification as a deterministic function of the page
// contents and its explicit arguments: applying the same sequence of calls
// to byte-identical pages yields byte-identical pages. The public
// operations in heap.go choose all arguments (in particular the line
// pointer offset of a new tuple) while holding the buffer exclusively
// locked, call the apply function, and describe the call in a LogRecord;
// WAL redo (M3) will replay the record by calling the same functions
// through Redo. Apply functions never touch the page LSN or checksum.

// xmaxBits are the infomask bits describing Xmax; they are reset whenever
// Xmax is (re)set.
const xmaxBits = tuple.InfomaskXmaxCommitted | tuple.InfomaskXmaxInvalid |
	tuple.InfomaskXmaxLockOnly | tuple.InfomaskUpdated

// RecordType identifies the kind of heap change described by a LogRecord.
type RecordType uint8

// Heap record types.
const (
	// RecInsert: a tuple was inserted at (Block, Offset).
	RecInsert RecordType = iota + 1
	// RecSetXmax: Xmax/Cmax of the tuple at (Block, Offset) were set
	// (DELETE or row lock).
	RecSetXmax
	// RecUpdate: the tuple at (Block, Offset) was updated; the new version
	// was inserted at (NewBlock, NewOffset), possibly on the same page.
	RecUpdate
)

// String returns the record type's name.
func (t RecordType) String() string {
	switch t {
	case RecInsert:
		return "insert"
	case RecSetXmax:
		return "set_xmax"
	case RecUpdate:
		return "update"
	}
	return fmt.Sprintf("RecordType(%d)", uint8(t))
}

// LogRecord describes one heap change: exactly the arguments of the apply
// functions that performed it, so that Redo can repeat it. It is handed to
// Logger.LogHeap while the affected buffers are still exclusively locked.
type LogRecord struct {
	Type RecordType
	Rel  smgr.RelFileID
	// Xid is the transaction performing the change (Xmin of an inserted
	// tuple, Xmax of a deleted/locked/updated one).
	Xid uint64

	// Block and Offset locate the inserted tuple (RecInsert) or the
	// tuple whose Xmax is set (RecSetXmax, RecUpdate).
	Block  page.BlockNumber
	Offset page.OffsetNumber
	// InitPage (RecInsert) means the page was new and was initialized
	// before the insert.
	InitPage bool

	// Tuple is the new tuple (RecInsert, RecUpdate) with its header fully
	// set except Ctid, which the apply function sets to the tuple's own
	// TID. The slice is owned by the heap and not modified afterwards.
	Tuple []byte

	// Xmax, Cmax and LockOnly are the values set on the old tuple
	// (RecSetXmax, RecUpdate; LockOnly only for RecSetXmax).
	Xmax     uint64
	Cmax     uint32
	LockOnly bool

	// NewBlock, NewOffset and NewInitPage (RecUpdate) locate the new
	// version; NewBlock == Block for a same-page update.
	NewBlock    page.BlockNumber
	NewOffset   page.OffsetNumber
	NewInitPage bool
}

// Blocks returns the heap blocks modified by the change described by rec
// (one or two).
func (rec *LogRecord) Blocks() []page.BlockNumber {
	if rec.Type == RecUpdate && rec.NewBlock != rec.Block {
		return []page.BlockNumber{rec.Block, rec.NewBlock}
	}
	return []page.BlockNumber{rec.Block}
}

// Redo re-applies the part of rec that concerns heap block blk to page p,
// by calling the same apply functions as the original operation. It is the
// entry point for WAL redo; deciding whether the record must be applied at
// all (page LSN < record LSN) and stamping the page LSN afterwards are the
// caller's job.
func Redo(rec *LogRecord, blk page.BlockNumber, p page.Page) error {
	switch rec.Type {
	case RecInsert:
		if blk != rec.Block {
			return fmt.Errorf("heap: redo %s: record is for block %d, not %d", rec.Type, rec.Block, blk)
		}
		return applyInsert(p, blk, rec.Offset, rec.Tuple, rec.InitPage)
	case RecSetXmax:
		if blk != rec.Block {
			return fmt.Errorf("heap: redo %s: record is for block %d, not %d", rec.Type, rec.Block, blk)
		}
		return applySetXmax(p, blk, rec.Offset, rec.Xmax, rec.Cmax, rec.LockOnly)
	case RecUpdate:
		newTID := tuple.TID{Block: rec.NewBlock, Offset: rec.NewOffset}
		switch {
		case blk == rec.Block && blk == rec.NewBlock:
			return applyUpdateSamePage(p, blk, rec.Offset, rec.NewOffset, rec.Tuple, rec.Xmax, rec.Cmax, rec.NewInitPage)
		case blk == rec.NewBlock:
			return applyInsert(p, blk, rec.NewOffset, rec.Tuple, rec.NewInitPage)
		case blk == rec.Block:
			return applyUpdateOld(p, rec.Offset, rec.Xmax, rec.Cmax, newTID)
		}
		return fmt.Errorf("heap: redo %s: record does not touch block %d", rec.Type, blk)
	}
	return fmt.Errorf("heap: redo: unknown record type %d", rec.Type)
}

// initHeapPage formats p as an empty heap page.
func initHeapPage(p page.Page) { page.Init(p, 0, PageKind) }

// isHeapPage reports whether p is an initialized heap page.
func isHeapPage(p page.Page) bool {
	return p.Kind() == PageKind && p.Version() == page.LayoutVersion && p.VerifyHeader() == nil
}

// emptyPageFree is the free space (as page.FreeSpace reports it) of a
// freshly initialized heap page.
const emptyPageFree = page.Size - page.HeaderSize - page.ItemIDSize

// pageFree returns the space available for a new tuple on p, treating a
// new (all-zero) page as empty. The caller must have checked that p is new
// or a heap page.
func pageFree(p page.Page) int {
	if p.IsNew() {
		return emptyPageFree
	}
	if !p.HasFlag(page.FlagHasFreeLines) && p.MaxOffset() >= page.MaxLinePointers {
		return 0
	}
	return p.FreeSpace()
}

// chooseOffset returns the offset a new tuple will be stored at on p: the
// first unused line pointer if the page hints there is one, otherwise a new
// line pointer (FirstOffsetNumber on a new page). It does not modify p.
func chooseOffset(p page.Page) page.OffsetNumber {
	if p.IsNew() {
		return page.FirstOffsetNumber
	}
	maxOff := p.MaxOffset()
	if p.HasFlag(page.FlagHasFreeLines) {
		for o := page.FirstOffsetNumber; o <= maxOff; o++ {
			if !p.ItemID(o).IsUsed() {
				return o
			}
		}
	}
	return maxOff + 1
}

// tupleAt returns the normal tuple stored at off on heap page p, aliasing
// the page, or an error if there is none.
func tupleAt(p page.Page, off page.OffsetNumber) (tuple.Tuple, error) {
	if !isHeapPage(p) {
		return nil, fmt.Errorf("%w: not a heap page", ErrCorrupt)
	}
	if off < page.FirstOffsetNumber || off > p.MaxOffset() {
		return nil, ErrTupleNotFound
	}
	id := p.ItemID(off)
	if !id.IsNormal() {
		return nil, ErrTupleNotFound
	}
	t := tuple.Tuple(p.Item(off))
	if err := t.CheckHeader(); err != nil {
		return nil, fmt.Errorf("%w: item %d: %w", ErrCorrupt, off, err)
	}
	return t, nil
}

// applyInsert stores tup at line pointer off of heap block blk's page p
// (initializing p first if initPage) and sets the stored copy's Ctid to
// its own TID. tup itself is not modified. Afterwards FlagHasFreeLines
// is set iff an unused line pointer remains.
func applyInsert(p page.Page, blk page.BlockNumber, off page.OffsetNumber, tup []byte, initPage bool) error {
	if initPage {
		initHeapPage(p)
	} else if !isHeapPage(p) {
		return fmt.Errorf("%w: insert into block %d: not a heap page", ErrCorrupt, blk)
	}
	if err := p.AddItemAt(tup, off, false); err != nil {
		return fmt.Errorf("heap: insert at (%d,%d): %w", blk, off, err)
	}
	tuple.Tuple(p.Item(off)).SetCtid(tuple.TID{Block: blk, Offset: off})
	if p.HasFlag(page.FlagHasFreeLines) {
		free := false
		for o := page.FirstOffsetNumber; o <= p.MaxOffset(); o++ {
			if !p.ItemID(o).IsUsed() {
				free = true
				break
			}
		}
		if !free {
			p.SetFlags(p.Flags() &^ page.FlagHasFreeLines)
		}
	}
	return nil
}

// applySetXmax sets Xmax and Cmax of the tuple at off of heap block blk's
// page p, resets the Xmax hint bits and the Updated bit, sets
// XmaxLockOnly if lockOnly, and points Ctid back at the tuple itself (a
// deleted or locked tuple has no newer version, as in PostgreSQL).
func applySetXmax(p page.Page, blk page.BlockNumber, off page.OffsetNumber, xmax uint64, cmax uint32, lockOnly bool) error {
	t, err := tupleAt(p, off)
	if err != nil {
		return err
	}
	t.SetXmax(xmax)
	t.SetCmax(cmax)
	m := t.Infomask() &^ xmaxBits
	if lockOnly {
		m |= tuple.InfomaskXmaxLockOnly
	}
	t.SetInfomask(m)
	t.SetCtid(tuple.TID{Block: blk, Offset: off})
	return nil
}

// applyUpdateOld marks the tuple at off of page p as updated: Xmax/Cmax
// set, Xmax hint bits reset, Updated set and Ctid pointing at newTID.
func applyUpdateOld(p page.Page, off page.OffsetNumber, xmax uint64, cmax uint32, newTID tuple.TID) error {
	t, err := tupleAt(p, off)
	if err != nil {
		return err
	}
	t.SetXmax(xmax)
	t.SetCmax(cmax)
	t.SetInfomask(t.Infomask()&^xmaxBits | tuple.InfomaskUpdated)
	t.SetCtid(newTID)
	return nil
}

// applyUpdateSamePage performs an update whose old and new versions are on
// the same page: applyInsert of the new version at newOff, then
// applyUpdateOld of the old version at oldOff.
func applyUpdateSamePage(p page.Page, blk page.BlockNumber, oldOff, newOff page.OffsetNumber,
	tup []byte, xmax uint64, cmax uint32, initPage bool) error {
	if initPage {
		return fmt.Errorf("%w: same-page update on a new page", ErrCorrupt)
	}
	// Validate the old tuple first so that a failure leaves p unchanged.
	if _, err := tupleAt(p, oldOff); err != nil {
		return err
	}
	if err := applyInsert(p, blk, newOff, tup, false); err != nil {
		return err
	}
	return applyUpdateOld(p, oldOff, xmax, cmax, tuple.TID{Block: blk, Offset: newOff})
}

// hintBits are the infomask bits SetHintBits may set.
const hintBits = tuple.InfomaskXminCommitted | tuple.InfomaskXminInvalid |
	tuple.InfomaskXmaxCommitted | tuple.InfomaskXmaxInvalid

// applyHintBits ORs bits into the infomask of the tuple at off. Not
// WAL-logged.
func applyHintBits(p page.Page, off page.OffsetNumber, bits tuple.Infomask) error {
	t, err := tupleAt(p, off)
	if err != nil {
		return err
	}
	t.SetInfomaskBits(bits)
	return nil
}
