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
}

// ForceFPI makes Insert attach a full-page image of every referenced page,
// whether or not it is the first change since the last checkpoint
// (PostgreSQL's REGBUF_FORCE_IMAGE).
func ForceFPI() InsertOption { return func(c *insertConfig) { c.forceFPI = true } }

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
// by the caller, or for every block with ForceFPI). Redo restores the image
// instead of applying the change, so a page torn by a crash while being
// written is fully repaired.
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
	if len(bufs) != len(rec.Blocks) {
		return 0, fmt.Errorf("xlog: insert: %d block references but %d buffers", len(rec.Blocks), len(bufs))
	}
	var cfg insertConfig
	for _, o := range opts {
		o(&cfg)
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

	e.insertMu.RLock()
	redo := e.redoPtr
	for i, b := range bufs {
		if pg := b.Page(); cfg.forceFPI || pg.LSN() <= redo {
			// No copy needed: wal.Log.Insert encodes the record before
			// returning, and we hold the exclusive content lock.
			r.Blocks[i].Image = pg
		}
	}
	_, end, err := e.log.Insert(&r)
	e.insertMu.RUnlock()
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
	t := buf.Tag()
	rec := &wal.Record{
		RM:     RMXLog,
		Info:   InfoFPI,
		Blocks: []wal.BlockRef{{Rel: t.Rel, Fork: t.Fork, Block: t.Block}},
	}
	end, err := e.Insert(rec, []*buffer.Buffer{buf}, ForceFPI())
	if err != nil {
		return 0, err
	}
	MarkModified(end, buf)
	return end, nil
}
