// Package clog implements the commit log (PostgreSQL's pg_xact / clog.c):
// two status bits per transaction id recording whether the transaction is
// in progress (or crashed), committed or aborted.
//
// # Storage
//
// Unlike PostgreSQL, which keeps the commit log in SLRU files outside the
// shared buffer pool, the commit log here is an ordinary relation fork
// (RelFileID, main fork) whose 8 KB pages live in the shared buffer pool.
// This reuses everything the pool and package xlog already provide:
//
//   - WAL before data: every status change is made by a WAL record that
//     references the page (block reference 0) and stamps the page with the
//     record's end LSN, so the pool never writes a commit-log page before
//     the WAL describing its contents is durable. In particular a commit
//     that was not flushed can never reach disk in the commit log.
//   - Torn pages: the pool checksums pages. Because status changes are
//     regular block references, xlog.Engine.Insert attaches a full-page
//     image on the first change of a page after a checkpoint, and redo
//     restores it, exactly as for heap pages. Zeroing a new page is logged
//     with xlog.WillInit (an RMClog InfoZeroPage record), so redo recreates
//     the page without reading it.
//
// # Page layout
//
// A commit-log page is a standard page (header with LSN and checksum) of
// kind PageKind whose whole body is special space: bytes
// [page.HeaderSize, page.Size) hold the status of XidsPerPage consecutive
// transaction ids, four per byte, xid i of the page in bits 2*(i%4) and
// 2*(i%4)+1 of byte i/4. Page p covers xids [p*XidsPerPage,
// (p+1)*XidsPerPage). An all-zero (never initialized) page reads as "every
// xid in progress", which is also the status of a page that does not exist
// yet: both are possible after a crash and harmless, because a transaction
// that is neither running nor committed is treated as aborted.
//
// # Locking
//
// Commit-log buffer content locks are leaf locks: while one is held, no
// other buffer lock is acquired (setting a status only inserts a WAL
// record). It is therefore safe to read a status while holding a heap
// buffer lock, as visibility checks do (like PostgreSQL's SLRU locks).
// Reads are further served, without any lock, from a small cache of final
// (committed/aborted) statuses.
package clog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// RelFileID is the relation file id reserved for the commit log. File ids
// below xlog.DefaultFirstOID are reserved for system use; the catalog must
// not use this one.
const RelFileID smgr.RelFileID = 1

// PageKind is the page.Kind of commit-log pages (heap is 1, FSM 2).
const PageKind uint16 = 3

// bytesPerPage is the number of status bytes on a page.
const bytesPerPage = page.Size - page.HeaderSize

// XidsPerPage is the number of transaction ids covered by one page.
const XidsPerPage = bytesPerPage * 4

// Status is the commit-log status of a transaction id.
type Status uint8

const (
	// InProgress (zero) means no outcome was recorded: the transaction is
	// running, or it crashed (and is then treated as aborted).
	InProgress Status = 0
	// Committed means a commit record was written.
	Committed Status = 1
	// Aborted means an abort record was written.
	Aborted Status = 2
)

// String returns the status name.
func (s Status) String() string {
	switch s {
	case InProgress:
		return "in progress"
	case Committed:
		return "committed"
	case Aborted:
		return "aborted"
	}
	return fmt.Sprintf("Status(%d)", uint8(s))
}

// InfoZeroPage is the RMClog record initializing a new commit-log page.
// Block reference 0 is the page (logged with xlog.WillInit); the main data
// is the page number (8 bytes, little-endian).
const InfoZeroPage uint8 = 0x00

// cacheSize is the number of entries of the final-status cache (a power
// of two).
const cacheSize = 4096

// CLOG is the commit log of one xlog.Engine. It is safe for concurrent use.
type CLOG struct {
	e    *xlog.Engine
	pool *buffer.Pool

	extMu   sync.Mutex    // serializes Extend
	nblocks atomic.Uint32 // pages known to exist

	// cache is a direct-mapped cache of final statuses: entry
	// xid&(cacheSize-1) holds xid<<2|status for a committed or aborted
	// xid. Final statuses never change, so a hit is always correct.
	cache [cacheSize]atomic.Uint64
}

// Open opens the commit log of e, creating its relation fork (WAL-logged)
// if it does not exist yet. It must be called after recovery, i.e. on an
// engine returned by xlog.Open.
func Open(e *xlog.Engine) (*CLOG, error) {
	sm := e.Smgr()
	ok, err := sm.Exists(RelFileID, smgr.MainFork)
	if err != nil {
		return nil, fmt.Errorf("clog: %w", err)
	}
	if !ok {
		if _, err := e.CreateRelFork(RelFileID, smgr.MainFork); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("clog: %w", err)
		}
	}
	n, err := sm.NBlocks(RelFileID, smgr.MainFork)
	if err != nil {
		return nil, fmt.Errorf("clog: %w", err)
	}
	c := &CLOG{e: e, pool: e.Pool()}
	c.nblocks.Store(uint32(n))
	return c, nil
}

// PageOf returns the commit-log page holding xid's status.
func PageOf(xid uint64) page.BlockNumber { return page.BlockNumber(xid / XidsPerPage) }

func pos(xid uint64) (byteOff int, shift uint) {
	i := xid % XidsPerPage
	return page.HeaderSize + int(i/4), uint(i%4) * 2
}

// get returns xid's status on p (which must be an initialized commit-log
// page or all zero).
func get(p page.Page, xid uint64) Status {
	off, sh := pos(xid)
	return Status(p[off]>>sh) & 3
}

func set(p page.Page, xid uint64, s Status) {
	off, sh := pos(xid)
	p[off] = p[off]&^(3<<sh) | byte(s)<<sh
}

// initPage formats p as an empty commit-log page.
func initPage(p page.Page) { page.Init(p, bytesPerPage, PageKind) }

func checkPage(p page.Page, blk page.BlockNumber) error {
	if p.IsNew() {
		return nil
	}
	if p.Kind() != PageKind || p.SpecialOffset() != page.HeaderSize {
		return fmt.Errorf("clog: block %d is not a commit-log page", blk)
	}
	return nil
}

func (c *CLOG) cached(xid uint64) (Status, bool) {
	v := c.cache[xid&(cacheSize-1)].Load()
	if v>>2 == xid && v&3 != 0 {
		return Status(v & 3), true
	}
	return InProgress, false
}

func (c *CLOG) remember(xid uint64, s Status) {
	if s == Committed || s == Aborted {
		c.cache[xid&(cacheSize-1)].Store(xid<<2 | uint64(s))
	}
}

// Status returns the recorded status of xid. A page that does not exist
// yet yields InProgress. Status takes the page's content lock in share
// mode (a leaf lock; see the package documentation) unless the status is
// cached.
func (c *CLOG) Status(xid uint64) (Status, error) {
	if s, ok := c.cached(xid); ok {
		return s, nil
	}
	blk := PageOf(xid)
	if uint32(blk) >= c.nblocks.Load() {
		return InProgress, nil
	}
	buf, err := c.pool.ReadBuffer(RelFileID, smgr.MainFork, blk, buffer.ReadNormal)
	if err != nil {
		return InProgress, fmt.Errorf("clog: read status of xid %d: %w", xid, err)
	}
	buf.Lock(buffer.LockShared)
	p := buf.Page()
	err = checkPage(p, blk)
	s := get(p, xid)
	buf.UnlockRelease()
	if err != nil {
		return InProgress, err
	}
	c.remember(xid, s)
	return s, nil
}

// Extend makes sure the page holding xid exists, adding (and WAL-logging
// the initialization of) every missing page up to it (PostgreSQL's
// ExtendCLOG). It must be called before xid is handed out, so that the
// zero-page record precedes every record carrying xid in the WAL.
func (c *CLOG) Extend(xid uint64) error {
	blk := PageOf(xid)
	if uint32(blk) < c.nblocks.Load() {
		return nil
	}
	c.extMu.Lock()
	defer c.extMu.Unlock()
	for uint32(blk) >= c.nblocks.Load() {
		buf, err := c.pool.ExtendRel(RelFileID, smgr.MainFork)
		if err != nil {
			return fmt.Errorf("clog: extend: %w", err)
		}
		nb := buf.Block()
		if uint32(nb) != c.nblocks.Load() {
			buf.UnlockRelease()
			return fmt.Errorf("clog: extend: got block %d, expected %d", nb, c.nblocks.Load())
		}
		initPage(buf.Page())
		data := make([]byte, 8)
		binary.LittleEndian.PutUint64(data, uint64(nb))
		rec := &wal.Record{RM: xlog.RMClog, Info: InfoZeroPage, Data: data,
			Blocks: []wal.BlockRef{{Rel: RelFileID, Fork: smgr.MainFork, Block: nb}}}
		end, err := c.e.Insert(rec, []*buffer.Buffer{buf}, xlog.WillInit(0))
		if err != nil {
			// The page stays all-zero on disk and in the pool (not
			// dirty); it reads as "in progress" and is initialized by
			// the first SetStatus.
			clear(buf.Page())
			buf.UnlockRelease()
			c.nblocks.Store(uint32(nb) + 1)
			return fmt.Errorf("clog: extend: %w", err)
		}
		xlog.MarkModified(end, buf)
		buf.UnlockRelease()
		c.nblocks.Store(uint32(nb) + 1)
	}
	return nil
}

// SetStatus records status s for xid by inserting rec, the WAL record
// describing the change (an RMXact commit or abort record, say), whose redo
// must call RedoSetStatus. rec must not have block references: SetStatus
// adds the commit-log page as block reference 0 (so that a full-page image
// is attached when needed). Under the page's exclusive lock the status is
// set, rec is inserted and the page is stamped with the record's end LSN,
// which is returned. On error nothing is changed.
//
// The record is not flushed: the caller decides (a commit must flush it
// before reporting success, and before anyone may treat the transaction
// as committed — see package txn).
func (c *CLOG) SetStatus(xid uint64, s Status, rec *wal.Record) (page.LSN, error) {
	if len(rec.Blocks) != 0 {
		return 0, errors.New("clog: SetStatus: record must not have block references")
	}
	if s != Committed && s != Aborted {
		return 0, fmt.Errorf("clog: SetStatus: invalid status %s", s)
	}
	if err := c.Extend(xid); err != nil {
		return 0, err
	}
	blk := PageOf(xid)
	buf, err := c.pool.ReadBuffer(RelFileID, smgr.MainFork, blk, buffer.ReadNormal)
	if err != nil {
		return 0, fmt.Errorf("clog: set status of xid %d: %w", xid, err)
	}
	buf.Lock(buffer.LockExclusive)
	defer buf.UnlockRelease()
	p := buf.Page()
	if err := checkPage(p, blk); err != nil {
		return 0, err
	}
	if p.IsNew() {
		// The zero-page record was lost in a crash (the file extension
		// survived). Initializing here is safe: the page LSN is 0, so
		// the record below carries a full-page image.
		initPage(p)
	}
	old := get(p, xid)
	if old != InProgress && old != s {
		return 0, fmt.Errorf("clog: xid %d is already %s", xid, old)
	}
	set(p, xid, s)
	r := *rec
	r.Blocks = []wal.BlockRef{{Rel: RelFileID, Fork: smgr.MainFork, Block: blk}}
	end, err := c.e.Insert(&r, []*buffer.Buffer{buf})
	if err != nil {
		set(p, xid, old)
		return 0, fmt.Errorf("clog: %w", err)
	}
	xlog.MarkModified(end, buf)
	c.remember(xid, s)
	return end, nil
}

// RedoSetStatus replays a record inserted with SetStatus: it sets xid's
// status s on the page of block reference 0 if the page does not already
// contain the change (or restores the page's full-page image).
func RedoSetStatus(rc *xlog.RedoContext, rec *wal.Record, xid uint64, s Status) error {
	if len(rec.Blocks) != 1 || rec.Blocks[0].Rel != RelFileID || rec.Blocks[0].Fork != smgr.MainFork ||
		rec.Blocks[0].Block != PageOf(xid) {
		return fmt.Errorf("clog: redo at %d: bad commit-log block reference for xid %d", rc.StartLSN(), xid)
	}
	buf, action, err := rc.ReadBufferForRedo(rec, 0)
	if err != nil {
		return err
	}
	switch action {
	case xlog.BlockNotFound:
		// Remembered as invalid by the RedoContext.
		return nil
	case xlog.BlockNeedsRedo:
		p := buf.Page()
		if err := checkPage(p, rec.Blocks[0].Block); err != nil {
			buf.UnlockRelease()
			return err
		}
		if p.IsNew() {
			initPage(p)
		}
		set(p, xid, s)
		rc.FinishRedo(buf, rc.EndLSN())
	default:
		buf.UnlockRelease()
	}
	return nil
}

// RegisterRM registers the commit-log resource manager (xlog.RMClog) in
// reg.
func RegisterRM(reg *xlog.Registry) error { return reg.Register(xlog.RMClog, ResourceManager{}) }

// ResourceManager replays RMClog records.
type ResourceManager struct{}

// Name returns "clog".
func (ResourceManager) Name() string { return "clog" }

// Redo replays an InfoZeroPage record.
func (ResourceManager) Redo(rc *xlog.RedoContext, rec *wal.Record, start, end page.LSN) error {
	switch rec.Info {
	case InfoZeroPage:
		if len(rec.Blocks) != 1 || rec.Blocks[0].Rel != RelFileID || rec.Blocks[0].Fork != smgr.MainFork {
			return fmt.Errorf("clog: malformed zero-page record at %d", start)
		}
		buf, action, err := rc.InitBufferForRedo(rec, 0)
		if err != nil {
			return err
		}
		if action == xlog.BlockNeedsRedo {
			initPage(buf.Page())
			rc.FinishRedo(buf, end)
		} else {
			buf.UnlockRelease()
		}
		return nil
	}
	return fmt.Errorf("clog: unknown record info %#x at %d", rec.Info, start)
}
