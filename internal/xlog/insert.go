package xlog

import (
	"fmt"
	"slices"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
)

// InsertOption modifies an Insert call.
type InsertOption func(*insertConfig)

type insertConfig struct {
	forceFPI bool
	willInit []int
}

// ForceFPI makes Insert attach a full-page image of every referenced page,
// whether or not it is the first change since the last checkpoint
// (PostgreSQL's REGBUF_FORCE_IMAGE). It does not apply to blocks marked
// with WillInit.
func ForceFPI() InsertOption { return func(c *insertConfig) { c.forceFPI = true } }

// WillInit declares that the record's redo completely re-initializes the
// page of block reference i from the record's own data, without looking at
// the page's previous contents (PostgreSQL's REGBUF_WILL_INIT, used e.g.
// for XLOG_HEAP_INIT_PAGE). No full-page image is attached for that block
// (one already set by the caller is dropped too), and its redo must use
// RedoContext.InitBufferForRedo, which zeroes the page (creating the fork
// or extending it as needed) instead of reading it. This is safe for torn
// pages: replay re-creates the page from scratch at this record and then
// re-applies every later change, all of which are in the log.
func WillInit(i int) InsertOption {
	return func(c *insertConfig) { c.willInit = append(c.willInit, i) }
}

// Insert appends rec to the WAL and returns its end LSN, attaching
// full-page images as needed for torn-page protection (PostgreSQL's
// XLogInsert).
//
// rec.Blocks[i] describes a change to the page held by bufs[i]; Rel, Fork
// and Block must match the buffer's tag. Every buffer must be pinned and
// exclusively locked by the caller and already contain the change. For
// every block whose page LSN is at or below the current redo pointer —
// i.e. the first change to the page since the latest checkpoint began —
// a copy of the page is attached as BlockRef.Image (as is one already set
// by the caller, or for every block with ForceFPI), except for blocks
// declared with WillInit. Redo restores the image instead of applying the
// change, so a page torn by a crash while being written is fully repaired.
//
// rec itself is not modified. After Insert succeeds the caller must stamp
// each page with the returned LSN and mark it dirty (see MarkModified)
// before unlocking it; if Insert fails the change must not be kept.
//
// The decision and the insertion happen atomically with respect to a
// checkpoint choosing a new redo pointer: a record that ends up after a
// checkpoint's redo pointer was always checked against that redo pointer
// (or a later one).
func (e *Engine) Insert(rec *wal.Record, bufs []*buffer.Buffer, opts ...InsertOption) (page.LSN, error) {
	var cfg insertConfig
	for _, o := range opts {
		o(&cfg)
	}
	e.insertMu.RLock()
	defer e.insertMu.RUnlock()
	return e.insertLocked(rec, bufs, &cfg)
}

// insertLocked does the work of Insert. The caller holds insertMu shared.
func (e *Engine) insertLocked(rec *wal.Record, bufs []*buffer.Buffer, cfg *insertConfig) (page.LSN, error) {
	if len(bufs) != len(rec.Blocks) {
		return 0, fmt.Errorf("xlog: insert: %d block references but %d buffers", len(rec.Blocks), len(bufs))
	}
	for _, i := range cfg.willInit {
		if i < 0 || i >= len(bufs) {
			return 0, fmt.Errorf("xlog: insert: WillInit(%d) with %d block references", i, len(bufs))
		}
	}
	r := *rec
	r.Blocks = slices.Clone(rec.Blocks)
	for i, b := range bufs {
		if b == nil {
			return 0, fmt.Errorf("xlog: insert: nil buffer for block reference %d", i)
		}
		ref := &r.Blocks[i]
		if t := b.Tag(); t.Rel != ref.Rel || t.Fork != ref.Fork || t.Block != ref.Block {
			return 0, fmt.Errorf("xlog: insert: block reference %d (rel %d fork %s blk %d) does not match buffer %s",
				i, ref.Rel, ref.Fork, ref.Block, t)
		}
		if b.LockMode() != buffer.LockExclusive {
			return 0, fmt.Errorf("xlog: insert: buffer %s is not exclusively locked", b.Tag())
		}
	}

	redo := e.redoPtr
	for i, b := range bufs {
		if slices.Contains(cfg.willInit, i) {
			r.Blocks[i].Image = nil
			continue
		}
		if pg := b.Page(); cfg.forceFPI || pg.LSN() <= redo {
			// No copy needed: wal.Log.Insert encodes the record before
			// returning, and we hold the exclusive content lock.
			r.Blocks[i].Image = pg
		}
	}
	_, end, err := e.log.Insert(&r)
	if err != nil {
		return 0, fmt.Errorf("xlog: insert: %w", err)
	}
	if rec.XID != 0 {
		for {
			cur := e.maxXID.Load()
			if rec.XID <= cur || e.maxXID.CompareAndSwap(cur, rec.XID) {
				break
			}
		}
	}
	return end, nil
}

// MarkModified stamps every buffer's page with lsn (the end LSN returned
// by Insert) and marks it dirty. The buffers must be exclusively locked.
func MarkModified(lsn page.LSN, bufs ...*buffer.Buffer) {
	for _, b := range bufs {
		b.Page().SetLSN(lsn)
		b.MarkDirty()
	}
}

// LogNewPage WAL-logs the complete current contents of buf's page (for
// example a freshly initialized page) as an RMXLog full-page-image record,
// then stamps the page with the record's end LSN and marks it dirty. buf
// must be exclusively locked. It returns the end LSN.
func (e *Engine) LogNewPage(buf *buffer.Buffer) (page.LSN, error) {
	end, err := e.Insert(fpiRecord(buf), []*buffer.Buffer{buf}, ForceFPI())
	if err != nil {
		return 0, err
	}
	MarkModified(end, buf)
	return end, nil
}

func fpiRecord(buf *buffer.Buffer) *wal.Record {
	t := buf.Tag()
	return &wal.Record{
		RM:     RMXLog,
		Info:   InfoFPI,
		Blocks: []wal.BlockRef{{Rel: t.Rel, Fork: t.Fork, Block: t.Block}},
	}
}

// logHint is the buffer pool's HintWAL hook (PostgreSQL's
// MarkBufferDirtyHint with wal_log_hints / data checksums, and
// XLogSaveBufferForHint).
//
// A page changed only by hint bits gets no WAL record of its own, so if it
// was last WAL-logged at or before the redo pointer, the next record
// touching it (which would carry a full-page image) may never come: a torn
// write of the page after the checkpoint would then be unrepairable. So the
// first hint-bit change of such a page logs an FPI record (the image
// includes the hint) and stamps the page with its LSN; later hints see a
// page LSN past the redo pointer and just mark the buffer dirty.
//
// The check, the FPI and marking the buffer dirty all happen under
// insertMu held shared. A checkpoint moves the redo pointer under insertMu
// held exclusively and only then flushes the buffer pool, so either this
// hint was checked against the new redo pointer, or the buffer was dirty
// before the checkpoint's FlushAll started and is written and fsynced by
// it (PostgreSQL's DELAY_CHKPT_START plays this role there).
//
// Changing the page LSN requires the exclusive content lock. A caller
// holding only a share lock on a page that needs an image gets its hint
// kept in memory without dirtying the buffer: the hint may be lost, which
// is allowed, and the next WAL-logged change of the page carries an image
// anyway since its LSN is still at or below the redo pointer.
func (e *Engine) logHint(b *buffer.Buffer, markDirty func()) error {
	e.insertMu.RLock()
	defer e.insertMu.RUnlock()
	if b.Page().LSN() > e.redoPtr {
		markDirty()
		return nil
	}
	if b.LockMode() != buffer.LockExclusive {
		return nil
	}
	end, err := e.insertLocked(fpiRecord(b), []*buffer.Buffer{b}, &insertConfig{forceFPI: true})
	if err != nil {
		return err
	}
	b.Page().SetLSN(end)
	e.hintFPIs.Add(1)
	markDirty()
	return nil
}
