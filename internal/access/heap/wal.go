package heap

import (
	"encoding/binary"
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// This file connects the heap to the write-ahead log (package xlog): the
// Logger implementation that turns LogRecords into WAL records, the RMHeap
// resource manager that replays them, and constructors for WAL-logged
// relations. It lives in package heap (which imports xlog; xlog knows
// nothing about the heap and must never import it) so that the encoding and
// the apply functions stay private to the package that owns the page
// format. Crash tests that need both live outside both packages
// (internal/test/crash).
//
// # WAL record format (RMHeap)
//
// wal.Record.Info is the RecordType, with InfoInitPage set if a block is
// re-initialized; XID is LogRecord.Xid. Block references are main-fork
// blocks of the relation: block 0 is LogRecord.Block; a cross-page update
// has block 1 = NewBlock. The new tuple (RecInsert, RecUpdate) is the
// per-block data of the block it is inserted on. The main data is
// (little-endian):
//
//	0  2 Offset
//	2  2 NewOffset (RecUpdate)
//	4  1 flags: 1 InitPage, 2 NewInitPage, 4 LockOnly
//	5  3 reserved (0)
//	8  8 Xmax (RecSetXmax, RecUpdate)
//	16 4 Cmax (RecSetXmax, RecUpdate)
//
// A block whose page is (re)initialized by the record — the target of an
// insert with InitPage or the new page of an update with NewInitPage — is
// registered with xlog.WillInit, so no full-page image is taken for it
// (the page was all-zero anyway), and redo uses InitBufferForRedo, which
// zeroes the page (creating/extending the file as needed) instead of
// reading it: PostgreSQL's XLOG_HEAP_INIT_PAGE + RBM_ZERO_AND_LOCK.
//
// # Relation creation
//
// CreateLogged creates the main fork through xlog.Engine.CreateRelFork,
// which logs an RMSmgr create record, so redo of a relation created after
// the last checkpoint finds (or re-creates) its file. The FSM fork is not
// logged, as in PostgreSQL: it is created lazily and may be stale or
// missing after recovery, which the heap tolerates.

// InfoInitPage is set in wal.Record.Info of heap records that initialize a
// page (PostgreSQL's XLOG_HEAP_INIT_PAGE).
const InfoInitPage uint8 = 0x80

const (
	walFlagInitPage    = 1
	walFlagNewInitPage = 2
	walFlagLockOnly    = 4
	walMainDataSize    = 20
)

// WALLogger is a Logger that writes heap changes to the WAL of an
// xlog.Engine. It is safe for concurrent use.
type WALLogger struct {
	e *xlog.Engine
}

// NewWALLogger returns a Logger writing to e's WAL.
func NewWALLogger(e *xlog.Engine) *WALLogger { return &WALLogger{e: e} }

// LogHeap encodes rec and inserts it with xlog.Engine.Insert (which
// attaches full-page images as needed) and returns the record's end LSN.
func (l *WALLogger) LogHeap(rec *LogRecord, bufs []*buffer.Buffer) (page.LSN, error) {
	wr, initBlock, err := EncodeRecord(rec)
	if err != nil {
		return 0, err
	}
	var opts []xlog.InsertOption
	if initBlock >= 0 {
		opts = append(opts, xlog.WillInit(initBlock))
	}
	return l.e.Insert(wr, bufs, opts...)
}

// EncodeRecord returns the WAL record describing rec and the index of the
// block reference whose page the record initializes (-1 if none).
func EncodeRecord(rec *LogRecord) (*wal.Record, int, error) {
	if rec.Block == page.InvalidBlockNumber {
		return nil, -1, fmt.Errorf("heap: encode %s: invalid block", rec.Type)
	}
	var flags byte
	if rec.InitPage {
		flags |= walFlagInitPage
	}
	if rec.NewInitPage {
		flags |= walFlagNewInitPage
	}
	if rec.LockOnly {
		flags |= walFlagLockOnly
	}
	d := make([]byte, walMainDataSize)
	le := binary.LittleEndian
	le.PutUint16(d[0:], uint16(rec.Offset))
	le.PutUint16(d[2:], uint16(rec.NewOffset))
	d[4] = flags
	le.PutUint64(d[8:], rec.Xmax)
	le.PutUint32(d[16:], rec.Cmax)

	wr := &wal.Record{RM: xlog.RMHeap, Info: uint8(rec.Type), XID: rec.Xid, Data: d}
	ref := func(blk page.BlockNumber) wal.BlockRef {
		return wal.BlockRef{Rel: rec.Rel, Fork: smgr.MainFork, Block: blk}
	}
	initBlock := -1
	switch rec.Type {
	case RecInsert:
		if rec.NewInitPage {
			return nil, -1, fmt.Errorf("heap: encode %s: NewInitPage set", rec.Type)
		}
		b := ref(rec.Block)
		b.Data = rec.Tuple
		wr.Blocks = []wal.BlockRef{b}
		if rec.InitPage {
			initBlock = 0
		}
	case RecSetXmax:
		if rec.InitPage || rec.NewInitPage {
			return nil, -1, fmt.Errorf("heap: encode %s: init flag set", rec.Type)
		}
		wr.Blocks = []wal.BlockRef{ref(rec.Block)}
	case RecUpdate:
		if rec.InitPage {
			return nil, -1, fmt.Errorf("heap: encode %s: InitPage set", rec.Type)
		}
		if rec.NewBlock == rec.Block {
			if rec.NewInitPage {
				return nil, -1, fmt.Errorf("heap: encode %s: same-page update on a new page", rec.Type)
			}
			b := ref(rec.Block)
			b.Data = rec.Tuple
			wr.Blocks = []wal.BlockRef{b}
		} else {
			if rec.NewBlock == page.InvalidBlockNumber {
				return nil, -1, fmt.Errorf("heap: encode %s: invalid new block", rec.Type)
			}
			nb := ref(rec.NewBlock)
			nb.Data = rec.Tuple
			wr.Blocks = []wal.BlockRef{ref(rec.Block), nb}
			if rec.NewInitPage {
				initBlock = 1
			}
		}
	default:
		return nil, -1, fmt.Errorf("heap: encode: unknown record type %d", rec.Type)
	}
	if initBlock >= 0 {
		wr.Info |= InfoInitPage
	}
	return wr, initBlock, nil
}

// DecodeRecord decodes a heap WAL record into the LogRecord it was made
// from. The returned record's Tuple aliases wr.
func DecodeRecord(wr *wal.Record) (*LogRecord, error) {
	if wr.RM != xlog.RMHeap {
		return nil, fmt.Errorf("heap: decode: record of rmgr %d", wr.RM)
	}
	if len(wr.Data) != walMainDataSize {
		return nil, fmt.Errorf("%w: heap record with %d bytes of main data", ErrCorrupt, len(wr.Data))
	}
	le := binary.LittleEndian
	flags := wr.Data[4]
	rec := &LogRecord{
		Type:        RecordType(wr.Info &^ InfoInitPage),
		Xid:         wr.XID,
		Offset:      page.OffsetNumber(le.Uint16(wr.Data[0:])),
		NewOffset:   page.OffsetNumber(le.Uint16(wr.Data[2:])),
		InitPage:    flags&walFlagInitPage != 0,
		NewInitPage: flags&walFlagNewInitPage != 0,
		LockOnly:    flags&walFlagLockOnly != 0,
		Xmax:        le.Uint64(wr.Data[8:]),
		Cmax:        le.Uint32(wr.Data[16:]),
	}
	nblocks := 1
	if rec.Type == RecUpdate && len(wr.Blocks) == 2 {
		nblocks = 2
	}
	if len(wr.Blocks) != nblocks {
		return nil, fmt.Errorf("%w: heap %s record with %d block references", ErrCorrupt, rec.Type, len(wr.Blocks))
	}
	for i := range wr.Blocks {
		b := &wr.Blocks[i]
		if b.Fork != smgr.MainFork || b.Rel != wr.Blocks[0].Rel {
			return nil, fmt.Errorf("%w: heap record block %d is rel %d fork %s", ErrCorrupt, i, b.Rel, b.Fork)
		}
	}
	rec.Rel = wr.Blocks[0].Rel
	rec.Block = wr.Blocks[0].Block
	switch rec.Type {
	case RecInsert:
		rec.Tuple = wr.Blocks[0].Data
	case RecSetXmax:
	case RecUpdate:
		rec.NewBlock = wr.Blocks[nblocks-1].Block
		rec.Tuple = wr.Blocks[nblocks-1].Data
		if nblocks == 2 && rec.NewBlock == rec.Block {
			return nil, fmt.Errorf("%w: cross-page heap update on one block", ErrCorrupt)
		}
	default:
		return nil, fmt.Errorf("%w: unknown heap record type %d", ErrCorrupt, rec.Type)
	}
	return rec, nil
}

// initsBlock reports whether replaying rec re-initializes block blk.
func (rec *LogRecord) initsBlock(blk page.BlockNumber) bool {
	switch rec.Type {
	case RecInsert:
		return rec.InitPage
	case RecUpdate:
		return rec.NewInitPage && blk == rec.NewBlock && blk != rec.Block
	}
	return false
}

// RegisterRM registers the heap resource manager (xlog.RMHeap) in reg.
func RegisterRM(reg *xlog.Registry) error { return reg.Register(xlog.RMHeap, ResourceManager{}) }

// ResourceManager is the xlog resource manager replaying heap records.
type ResourceManager struct{}

// Name returns "heap".
func (ResourceManager) Name() string { return "heap" }

// Redo replays a heap record: for each block reference it obtains the page
// with ReadBufferForRedo (or InitBufferForRedo for a page the record
// initializes) and, if the change is not already there, re-applies it with
// Redo and stamps the page with the record's end LSN.
func (ResourceManager) Redo(rc *xlog.RedoContext, wr *wal.Record, start, end page.LSN) error {
	rec, err := DecodeRecord(wr)
	if err != nil {
		return err
	}
	for i := range wr.Blocks {
		blk := wr.Blocks[i].Block
		var buf *buffer.Buffer
		var action xlog.RedoAction
		if rec.initsBlock(blk) {
			buf, action, err = rc.InitBufferForRedo(wr, i)
		} else {
			buf, action, err = rc.ReadBufferForRedo(wr, i)
		}
		if err != nil {
			return err
		}
		switch action {
		case xlog.BlockNotFound:
			// Remembered as invalid by the RedoContext; recovery fails
			// unless a later record explains it.
		case xlog.BlockNeedsRedo:
			if err := Redo(rec, blk, buf.Page()); err != nil {
				buf.UnlockRelease()
				return err
			}
			rc.FinishRedo(buf, end)
		default:
			buf.UnlockRelease()
		}
	}
	return nil
}

// CreateLogged creates a new WAL-logged heap relation on e: the main fork
// is created and its creation WAL-logged (xlog.Engine.CreateRelFork), the
// FSM fork is created unlogged, and the relation is opened with a
// WALLogger.
func CreateLogged(e *xlog.Engine, rel smgr.RelFileID, desc *tuple.Desc) (*Relation, error) {
	if _, err := e.CreateRelFork(rel, smgr.MainFork); err != nil {
		return nil, fmt.Errorf("heap: create: %w", err)
	}
	if err := e.Smgr().CreateIfNotExists(rel, smgr.FSMFork); err != nil {
		return nil, fmt.Errorf("heap: create: %w", err)
	}
	return OpenLogged(e, rel, desc)
}

// OpenLogged opens an existing heap relation on e with a WALLogger.
func OpenLogged(e *xlog.Engine, rel smgr.RelFileID, desc *tuple.Desc) (*Relation, error) {
	r, err := Open(e.Smgr(), e.Pool(), rel, desc)
	if err != nil {
		return nil, err
	}
	r.Logger = NewWALLogger(e)
	return r, nil
}
