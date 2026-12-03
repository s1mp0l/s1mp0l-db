package btree

import (
	"encoding/binary"
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// WAL records (resource manager xlog.RMBtree). wal.Record.Info selects the
// record type; all block references are main-fork blocks of the index.
// Integers are little-endian; "bytes" are a u16 length followed by data.
//
//	InfoInsertLeaf   blocks: [leaf]
//	                 data:   offset u16, item bytes
//	InfoInsertUpper  blocks: [internal page, child]
//	                 data:   offset u16, item bytes
//	                 The child's INCOMPLETE_SPLIT flag is cleared.
//	InfoSplit        blocks: [left (original), right (new, WillInit),
//	                          old right sibling (if flag 1),
//	                          child (if flag 2)]
//	                 data:   flags u8, level u32, newItemOff u16,
//	                         firstRight u16, leftHK bytes, newItem bytes,
//	                         n u16, n right-page items as bytes
//	                 Left is rebuilt from its old contents (applySplitLeft)
//	                 and flagged INCOMPLETE_SPLIT, right is formatted from
//	                 the logged items, the old right sibling's left link
//	                 is set to right, and the child's INCOMPLETE_SPLIT flag
//	                 is cleared (when the split was caused by inserting the
//	                 child's downlink).
//	InfoNewRoot      blocks: [new root (WillInit), left child, metapage]
//	                 data:   level u32, n u16, n root items as bytes
//	                 The child's INCOMPLETE_SPLIT flag is cleared and the
//	                 metapage points to the new root.
//
// The metapage and the pages written by Build are logged as full-page
// images (xlog.Engine.LogNewPage, PostgreSQL's log_newpage).
const (
	InfoInsertLeaf  uint8 = 0x10
	InfoInsertUpper uint8 = 0x20
	InfoSplit       uint8 = 0x30
	InfoNewRoot     uint8 = 0x40
)

const (
	splitHasOldRight = 1
	splitHasChild    = 2
)

type encoder struct{ b []byte }

func (e *encoder) u8(v uint8)   { e.b = append(e.b, v) }
func (e *encoder) u16(v uint16) { e.b = binary.LittleEndian.AppendUint16(e.b, v) }
func (e *encoder) u32(v uint32) { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *encoder) bytes(v []byte) {
	e.u16(uint16(len(v)))
	e.b = append(e.b, v...)
}

type decoder struct {
	b   []byte
	err bool
}

func (d *decoder) take(n int) []byte {
	if d.err || len(d.b) < n {
		d.err = true
		return make([]byte, n)
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}
func (d *decoder) u8() uint8   { return d.take(1)[0] }
func (d *decoder) u16() uint16 { return binary.LittleEndian.Uint16(d.take(2)) }
func (d *decoder) u32() uint32 { return binary.LittleEndian.Uint32(d.take(4)) }
func (d *decoder) bytes() []byte {
	n := int(d.u16())
	return d.take(n)
}

func blockRef(rel smgr.RelFileID, blk page.BlockNumber) wal.BlockRef {
	return wal.BlockRef{Rel: rel, Fork: smgr.MainFork, Block: blk}
}

func insertRecord(info uint8, rel smgr.RelFileID, off page.OffsetNumber, item []byte, blks ...page.BlockNumber) *wal.Record {
	e := encoder{b: make([]byte, 0, 4+len(item))}
	e.u16(uint16(off))
	e.bytes(item)
	r := &wal.Record{RM: xlog.RMBtree, Info: info, Data: e.b}
	for _, b := range blks {
		r.Blocks = append(r.Blocks, blockRef(rel, b))
	}
	return r
}

func splitRecord(rel smgr.RelFileID, sp *splitPlan, child page.BlockNumber) *wal.Record {
	var flags uint8
	blks := []wal.BlockRef{blockRef(rel, sp.leftBlk), blockRef(rel, sp.rightBlk)}
	if sp.oldRight != page.InvalidBlockNumber {
		flags |= splitHasOldRight
		blks = append(blks, blockRef(rel, sp.oldRight))
	}
	if child != page.InvalidBlockNumber {
		flags |= splitHasChild
		blks = append(blks, blockRef(rel, child))
	}
	e := encoder{b: make([]byte, 0, page.Size)}
	e.u8(flags)
	e.u32(sp.level)
	e.u16(uint16(sp.newItemOff))
	e.u16(uint16(sp.firstRight))
	e.bytes(sp.leftHK)
	e.bytes(sp.newItem)
	e.u16(uint16(len(sp.rightItems)))
	for _, it := range sp.rightItems {
		e.bytes(it)
	}
	return &wal.Record{RM: xlog.RMBtree, Info: InfoSplit, Blocks: blks, Data: e.b}
}

func decodeSplit(r *wal.Record) (*splitPlan, int, int, error) {
	d := decoder{b: r.Data}
	flags := d.u8()
	sp := &splitPlan{
		level:      d.u32(),
		newItemOff: page.OffsetNumber(d.u16()),
		firstRight: int(d.u16()),
		leftHK:     d.bytes(),
		newItem:    d.bytes(),
	}
	n := int(d.u16())
	for i := 0; i < n && !d.err; i++ {
		sp.rightItems = append(sp.rightItems, d.bytes())
	}
	want := 2
	oldRightIdx, childIdx := -1, -1
	if flags&splitHasOldRight != 0 {
		oldRightIdx = want
		want++
	}
	if flags&splitHasChild != 0 {
		childIdx = want
		want++
	}
	if d.err || len(d.b) != 0 || len(r.Blocks) != want {
		return nil, 0, 0, fmt.Errorf("%w: malformed split record", ErrCorrupt)
	}
	sp.leftBlk, sp.rightBlk = r.Blocks[0].Block, r.Blocks[1].Block
	sp.oldRight = page.InvalidBlockNumber
	if oldRightIdx >= 0 {
		sp.oldRight = r.Blocks[oldRightIdx].Block
	}
	return sp, oldRightIdx, childIdx, nil
}

func newRootRecord(rel smgr.RelFileID, root, left page.BlockNumber, level uint32, items [][]byte) *wal.Record {
	e := encoder{}
	e.u32(level)
	e.u16(uint16(len(items)))
	for _, it := range items {
		e.bytes(it)
	}
	return &wal.Record{RM: xlog.RMBtree, Info: InfoNewRoot, Data: e.b,
		Blocks: []wal.BlockRef{blockRef(rel, root), blockRef(rel, left), blockRef(rel, MetaBlock)}}
}

// RegisterRM registers the B+tree resource manager (xlog.RMBtree) in reg.
func RegisterRM(reg *xlog.Registry) error { return reg.Register(xlog.RMBtree, ResourceManager{}) }

// ResourceManager is the xlog resource manager replaying B+tree records.
type ResourceManager struct{}

// Name returns "btree".
func (ResourceManager) Name() string { return "btree" }

// redoBlock replays the change to block reference i with apply (nil:
// nothing beyond the image), using InitBufferForRedo if init is set.
func redoBlock(rc *xlog.RedoContext, r *wal.Record, i int, init bool, end page.LSN, apply func(page.Page) error) error {
	var (
		buf    *buffer.Buffer
		action xlog.RedoAction
		err    error
	)
	if init {
		buf, action, err = rc.InitBufferForRedo(r, i)
	} else {
		buf, action, err = rc.ReadBufferForRedo(r, i)
	}
	if err != nil {
		return err
	}
	switch action {
	case xlog.BlockNotFound:
		return nil
	case xlog.BlockNeedsRedo:
		if err := apply(buf.Page()); err != nil {
			buf.UnlockRelease()
			return fmt.Errorf("btree: redo at %d: %w", rc.StartLSN(), err)
		}
		rc.FinishRedo(buf, end)
	default:
		buf.UnlockRelease()
	}
	return nil
}

func clearIncomplete(p page.Page) error {
	applyClearIncomplete(p)
	return nil
}

// Redo replays a B+tree WAL record.
func (ResourceManager) Redo(rc *xlog.RedoContext, r *wal.Record, start, end page.LSN) error {
	for i := range r.Blocks {
		if r.Blocks[i].Fork != smgr.MainFork || r.Blocks[i].Rel != r.Blocks[0].Rel {
			return fmt.Errorf("%w: record at %d references a foreign block", ErrCorrupt, start)
		}
	}
	switch r.Info {
	case InfoInsertLeaf, InfoInsertUpper:
		d := decoder{b: r.Data}
		off := page.OffsetNumber(d.u16())
		item := d.bytes()
		want := 1
		if r.Info == InfoInsertUpper {
			want = 2
		}
		if d.err || len(d.b) != 0 || len(r.Blocks) != want {
			return fmt.Errorf("%w: malformed insert record at %d", ErrCorrupt, start)
		}
		if err := redoBlock(rc, r, 0, false, end, func(p page.Page) error { return applyInsert(p, off, item) }); err != nil {
			return err
		}
		if want == 2 {
			return redoBlock(rc, r, 1, false, end, clearIncomplete)
		}
		return nil
	case InfoSplit:
		sp, oldRightIdx, childIdx, err := decodeSplit(r)
		if err != nil {
			return err
		}
		if err := redoBlock(rc, r, 0, false, end, func(p page.Page) error { return applySplitLeft(p, sp) }); err != nil {
			return err
		}
		if err := redoBlock(rc, r, 1, true, end, func(p page.Page) error { return applySplitRight(p, sp) }); err != nil {
			return err
		}
		if oldRightIdx >= 0 {
			err := redoBlock(rc, r, oldRightIdx, false, end, func(p page.Page) error {
				setLeft(p, sp.rightBlk)
				return nil
			})
			if err != nil {
				return err
			}
		}
		if childIdx >= 0 {
			return redoBlock(rc, r, childIdx, false, end, clearIncomplete)
		}
		return nil
	case InfoNewRoot:
		d := decoder{b: r.Data}
		level := d.u32()
		n := int(d.u16())
		var items [][]byte
		for i := 0; i < n && !d.err; i++ {
			items = append(items, d.bytes())
		}
		if d.err || len(d.b) != 0 || len(r.Blocks) != 3 || r.Blocks[2].Block != MetaBlock {
			return fmt.Errorf("%w: malformed new-root record at %d", ErrCorrupt, start)
		}
		root := r.Blocks[0].Block
		if err := redoBlock(rc, r, 0, true, end, func(p page.Page) error { return applyNewRoot(p, level, items) }); err != nil {
			return err
		}
		if err := redoBlock(rc, r, 1, false, end, clearIncomplete); err != nil {
			return err
		}
		return redoBlock(rc, r, 2, false, end, func(p page.Page) error {
			if _, _, err := readMeta(p); err != nil {
				return err
			}
			setMetaRoot(p, root, level)
			return nil
		})
	}
	return fmt.Errorf("%w: unknown btree record info %#x at %d", ErrCorrupt, r.Info, start)
}
