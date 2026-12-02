package xlog

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
)

// RedoAction tells a resource manager what ReadBufferForRedo did.
type RedoAction int

const (
	// BlockNeedsRedo: the page is older than the record; the resource
	// manager must apply the change and then call FinishRedo.
	BlockNeedsRedo RedoAction = iota + 1
	// BlockDone: the page already contains the change (its LSN is at or
	// past the record's end); nothing to do but UnlockRelease.
	BlockDone
	// BlockRestored: the record's full-page image was restored, which
	// already includes the change; nothing to do but UnlockRelease.
	BlockRestored
	// BlockNotFound: the block (or its whole relation fork) does not
	// exist and the record carries no image. The returned buffer is nil.
	// The page is remembered as invalid; see RedoContext.
	BlockNotFound
)

// String returns the action's name.
func (a RedoAction) String() string {
	switch a {
	case BlockNeedsRedo:
		return "needs redo"
	case BlockDone:
		return "done"
	case BlockRestored:
		return "restored"
	case BlockNotFound:
		return "not found"
	}
	return fmt.Sprintf("RedoAction(%d)", int(a))
}

// RedoContext is passed to ResourceManager.Redo. It gives access to the
// buffer pool and storage manager and provides the redo helpers
// (PostgreSQL's xlogutils.c).
//
// # Missing pages
//
// A record that carries a full-page image for a block can always be
// replayed: a missing relation fork is created and a short fork is
// extended (with zero pages) up to the block. Because every first change
// of a page after a checkpoint's redo pointer carries an image, every page
// touched during replay is restored from an image before any record
// without one touches it, even if the page was truncated away, its
// relation dropped, or its on-disk copy torn after the redo pointer.
//
// A record without an image for a block that does not exist can therefore
// only be legitimate if the block is removed again later in the log (by a
// truncation or drop whose redo calls ForgetInvalidPages). Like
// PostgreSQL's invalid-page table, ReadBufferForRedo returns BlockNotFound
// for such a block and remembers it; if it has not been forgotten by the
// end of replay, recovery fails.
type RedoContext struct {
	pool *buffer.Pool
	sm   *smgr.Manager

	start, end page.LSN

	nextXID uint64
	nextOID uint32

	invalid map[buffer.Tag]page.LSN // missing blocks -> LSN of first reference
}

func newRedoContext(pool *buffer.Pool, sm *smgr.Manager) *RedoContext {
	return &RedoContext{pool: pool, sm: sm, invalid: map[buffer.Tag]page.LSN{}}
}

// Pool returns the buffer pool.
func (rc *RedoContext) Pool() *buffer.Pool { return rc.pool }

// Smgr returns the storage manager.
func (rc *RedoContext) Smgr() *smgr.Manager { return rc.sm }

// StartLSN returns the start LSN of the record being replayed.
func (rc *RedoContext) StartLSN() page.LSN { return rc.start }

// EndLSN returns the end LSN of the record being replayed.
func (rc *RedoContext) EndLSN() page.LSN { return rc.end }

// AdvanceNextXID makes the recovered next transaction id at least xid.
func (rc *RedoContext) AdvanceNextXID(xid uint64) { rc.nextXID = max(rc.nextXID, xid) }

// AdvanceNextOID makes the recovered next OID at least oid.
func (rc *RedoContext) AdvanceNextOID(oid uint32) { rc.nextOID = max(rc.nextOID, oid) }

// ReadBufferForRedo prepares block reference rec.Blocks[block] of the
// record being replayed (PostgreSQL's XLogReadBufferForRedo):
//
//   - if the reference has a full-page image, the page is restored from
//     it, stamped with the record's end LSN and marked dirty
//     (BlockRestored);
//   - otherwise the page is read; if its LSN is at or past the record's
//     end the change is already present (BlockDone), else the caller
//     must apply it and call FinishRedo (BlockNeedsRedo);
//   - a nonexistent block without an image yields BlockNotFound and a nil
//     buffer (see RedoContext).
//
// For every action but BlockNotFound the returned buffer is pinned and
// exclusively locked; the caller must UnlockRelease it (FinishRedo does so).
// Errors (I/O, a corrupt page without an image) are fatal for recovery.
func (rc *RedoContext) ReadBufferForRedo(rec *wal.Record, block int) (*buffer.Buffer, RedoAction, error) {
	if block < 0 || block >= len(rec.Blocks) {
		return nil, 0, fmt.Errorf("xlog: redo at %d: no block reference %d", rc.start, block)
	}
	ref := &rec.Blocks[block]
	if len(ref.Image) > 0 {
		buf, err := rc.zeroAndLock(ref.Rel, ref.Fork, ref.Block)
		if err != nil {
			return nil, 0, err
		}
		pg := buf.Page()
		copy(pg, ref.Image)
		pg.SetLSN(rc.end)
		buf.MarkDirty()
		return buf, BlockRestored, nil
	}
	buf, err := rc.pool.ReadBuffer(ref.Rel, ref.Fork, ref.Block, buffer.ReadNormal)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, smgr.ErrBlockOutOfRange) {
			tag := buffer.Tag{Rel: ref.Rel, Fork: ref.Fork, Block: ref.Block}
			if _, ok := rc.invalid[tag]; !ok {
				rc.invalid[tag] = rc.start
			}
			return nil, BlockNotFound, nil
		}
		return nil, 0, fmt.Errorf("xlog: redo at %d: %w", rc.start, err)
	}
	buf.Lock(buffer.LockExclusive)
	if buf.Page().LSN() >= rc.end {
		return buf, BlockDone, nil
	}
	return buf, BlockNeedsRedo, nil
}

// InitBufferForRedo prepares block reference rec.Blocks[block] of a record
// that completely re-initializes the page (one inserted with WillInit for
// that block; PostgreSQL's XLogInitBufferForRedo): the page is not read but
// zeroed, creating the relation fork and extending it with zero pages as
// needed, and BlockNeedsRedo is returned. The resource manager rebuilds
// the page from the record and calls FinishRedo. If the reference
// nevertheless carries an image it is restored (BlockRestored), as by
// ReadBufferForRedo.
//
// Because the page's previous contents are ignored, a torn or missing
// on-disk page is harmless, and repeating the replay (crash during
// recovery) re-creates the page and re-applies every later change again.
func (rc *RedoContext) InitBufferForRedo(rec *wal.Record, block int) (*buffer.Buffer, RedoAction, error) {
	if block < 0 || block >= len(rec.Blocks) {
		return nil, 0, fmt.Errorf("xlog: redo at %d: no block reference %d", rc.start, block)
	}
	ref := &rec.Blocks[block]
	if len(ref.Image) > 0 {
		return rc.ReadBufferForRedo(rec, block)
	}
	buf, err := rc.zeroAndLock(ref.Rel, ref.Fork, ref.Block)
	if err != nil {
		return nil, 0, err
	}
	return buf, BlockNeedsRedo, nil
}

// zeroAndLock returns the zeroed, exclusively locked buffer of a block,
// creating the fork and extending it as needed.
func (rc *RedoContext) zeroAndLock(rel smgr.RelFileID, fork smgr.Fork, blk page.BlockNumber) (*buffer.Buffer, error) {
	ok, err := rc.sm.Exists(rel, fork)
	if err == nil && !ok {
		err = rc.sm.CreateIfNotExists(rel, fork)
	}
	if err != nil {
		return nil, fmt.Errorf("xlog: redo at %d: %w", rc.start, err)
	}
	buf, err := rc.pool.ReadBuffer(rel, fork, blk, buffer.ReadZeroAndLock)
	if err != nil {
		return nil, fmt.Errorf("xlog: redo at %d: %w", rc.start, err)
	}
	// The block exists now: it is no longer invalid.
	delete(rc.invalid, buffer.Tag{Rel: rel, Fork: fork, Block: blk})
	return buf, nil
}

// FinishRedo completes the replay of a change applied after BlockNeedsRedo:
// it stamps the page with end (the record's end LSN), marks the buffer
// dirty and unlocks and releases it.
func (rc *RedoContext) FinishRedo(buf *buffer.Buffer, end page.LSN) {
	buf.Page().SetLSN(end)
	buf.MarkDirty()
	buf.UnlockRelease()
}

// ForgetInvalidPages removes the remembered missing blocks of a relation
// fork numbered fromBlock and above, for redo of a truncation (or, with
// fromBlock 0 for every fork, a drop) that explains why they were missing.
func (rc *RedoContext) ForgetInvalidPages(rel smgr.RelFileID, fork smgr.Fork, fromBlock page.BlockNumber) {
	for t := range rc.invalid {
		if t.Rel == rel && t.Fork == fork && t.Block >= fromBlock {
			delete(rc.invalid, t)
		}
	}
}

// checkInvalidPages fails if references to missing pages remain.
func (rc *RedoContext) checkInvalidPages() error {
	if len(rc.invalid) == 0 {
		return nil
	}
	tags := make([]buffer.Tag, 0, len(rc.invalid))
	for t := range rc.invalid {
		tags = append(tags, t)
	}
	slices.SortFunc(tags, func(a, b buffer.Tag) int { return cmp.Compare(rc.invalid[a], rc.invalid[b]) })
	t := tags[0]
	return fmt.Errorf("%w: %d missing page(s) referenced without image, first %s by record at %d",
		ErrInvalidPages, len(tags), t, rc.invalid[t])
}
