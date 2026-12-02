// Package heap implements the heap access method: the physical storage of
// table rows as tuples on slotted pages, modelled on PostgreSQL's
// heapam.c and hio.c.
//
// This package performs physical operations only. Transaction visibility
// (MVCC, M4) and WAL logging (M3) plug in through two hooks:
//
//   - Visibility: Fetch and Scan take a Visibility that decides, for each
//     tuple header, whether the tuple is returned. SeeAll returns every
//     tuple. SetXmaxChecked and UpdateChecked take a Check that is run on
//     the target tuple under the exclusive buffer lock, right before it is
//     modified (the place for HeapTupleSatisfiesUpdate-style conflict
//     checks); the physical layer itself never refuses to overwrite Xmax.
//
//   - WAL: every page modification is a deterministic apply function
//     (apply.go) called with the buffer exclusively locked. The public
//     operation chooses its arguments (notably the line pointer offset of
//     a new tuple), applies, marks the buffer dirty and then, still under
//     the lock, passes a LogRecord to Relation.Logger (nil for now) and
//     stamps the returned LSN on every modified page. Redo replays a
//     LogRecord through the same apply functions. Search for "WAL: log
//     here" for the hook points.
//
// # Pages
//
// Heap pages are page.Init'ed with kind PageKind and no special space; one
// tuple (tuple.Tuple bytes) per normal line pointer. Pages are initialized
// lazily: a page added by extension stays all-zero until the first tuple
// is inserted, and the insert's record carries InitPage. An all-zero page
// found anywhere in the relation (e.g. after a crash during extension) is
// treated as empty.
//
// # Free space
//
// Inserts first try the relation's current target block (like
// PostgreSQL's rd_targblock; initially the last block), then blocks
// suggested by the free space map (package fsm), then extend the relation.
// The FSM is only a hint: the real free space is re-checked under the
// exclusive lock, and stale entries (wrong values, blocks past the end of
// the relation) are corrected with fsm.Record. After a modification the
// page's new free space is recorded if its FSM category changed.
//
// # Locking
//
// Operations hold at most two heap buffer locks at a time: Update locks the
// old and the new page in block number order, so concurrent updates cannot
// deadlock. Buffer locks are released before the FSM is updated. Scans
// share-lock one page at a time and copy the visible tuples out, so no
// lock or pin is held between calls to Next.
//
// # Hint bits
//
// SetHintBits sets MVCC hint bits under an EXCLUSIVE buffer lock (taking it
// if the caller holds no lock) and marks the buffer with MarkDirtyHint. A
// share lock is not enough in this implementation: the buffer pool copies
// pages with plain memory reads while holding a share lock, and readers
// copy tuples under share locks; Go has no 16-bit atomics and mixing atomic
// writes with plain reads is still a data race in Go's memory model, so
// writing under a share lock would be racy.
package heap

import (
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"

	"github.com/s1mp0l/s1mp0l-db/internal/access/fsm"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// PageKind is the page.Kind value of heap pages.
const PageKind uint16 = 1

// Errors returned by heap operations (possibly wrapped; test with
// errors.Is).
var (
	// ErrTupleNotFound is returned when a TID does not refer to a normal
	// tuple (SetXmax, Update).
	ErrTupleNotFound = errors.New("heap: tuple not found")
	// ErrCorrupt is returned for pages or tuples that fail sanity checks.
	ErrCorrupt = errors.New("heap: corrupt data")
	// ErrTupleTooLarge is returned when a tuple exceeds
	// tuple.MaxTupleSize. It wraps tuple.ErrTupleTooLarge.
	ErrTupleTooLarge = fmt.Errorf("heap: %w", tuple.ErrTupleTooLarge)
)

// Visibility decides which tuples Fetch and Scan return.
type Visibility interface {
	// Visible reports whether the tuple t stored at tid is visible. It is
	// called with the tuple's buffer share-locked, and t aliases the
	// buffer: Visible must not modify t, retain it, or acquire buffer
	// locks.
	Visible(tid tuple.TID, t tuple.Tuple) bool
}

// VisibilityFunc adapts a function to the Visibility interface.
type VisibilityFunc func(tid tuple.TID, t tuple.Tuple) bool

// Visible calls f(tid, t).
func (f VisibilityFunc) Visible(tid tuple.TID, t tuple.Tuple) bool { return f(tid, t) }

// SeeAll is a Visibility that returns every tuple with storage, regardless
// of its transaction status.
var SeeAll Visibility = VisibilityFunc(func(tuple.TID, tuple.Tuple) bool { return true })

// Check is run by SetXmaxChecked and UpdateChecked on the target tuple
// while its buffer is exclusively locked, just before the tuple is
// modified; a non-nil error aborts the operation (nothing is modified) and
// is returned. t aliases the buffer and must not be modified or retained.
type Check func(tid tuple.TID, t tuple.Tuple) error

// Logger receives a description of every heap page modification (WAL
// hook). LogHeap is called after the change has been applied and the
// buffers marked dirty, while the modified buffers (bufs, in the order of
// rec.Blocks()) are still exclusively locked; it may read their pages
// (e.g. for full-page images) but not modify them. It returns the LSN to
// stamp on the modified pages. As in PostgreSQL, a failure here happens
// inside a critical section, after the page was changed: the heap panics.
type Logger interface {
	LogHeap(rec *LogRecord, bufs []*buffer.Buffer) (page.LSN, error)
}

// Relation is an open heap relation. It is safe for concurrent use.
type Relation struct {
	sm   *smgr.Manager
	pool *buffer.Pool
	rel  smgr.RelFileID
	desc *tuple.Desc
	fsm  *fsm.FSM

	// target is the block inserts try first (InvalidBlockNumber: none).
	target atomic.Uint32

	// ext is shared by all Relation handles of (pool, rel); see extLock.
	ext *sync.RWMutex

	// Logger, if non-nil, is called for every page modification. Set it
	// before the relation is used concurrently. nil until M3 (WAL).
	Logger Logger
}

// Create creates the main and FSM forks of a new heap relation rel and
// opens it.
func Create(sm *smgr.Manager, pool *buffer.Pool, rel smgr.RelFileID, desc *tuple.Desc) (*Relation, error) {
	if err := sm.Create(rel, smgr.MainFork); err != nil {
		return nil, fmt.Errorf("heap: create: %w", err)
	}
	if err := sm.CreateIfNotExists(rel, smgr.FSMFork); err != nil {
		return nil, fmt.Errorf("heap: create: %w", err)
	}
	return Open(sm, pool, rel, desc)
}

// Open opens the existing heap relation rel with tuple descriptor desc
// (which may be nil if only pre-formed tuples are used). The storage
// manager is needed for the relation size, which the buffer pool does not
// expose.
func Open(sm *smgr.Manager, pool *buffer.Pool, rel smgr.RelFileID, desc *tuple.Desc) (*Relation, error) {
	if ok, err := sm.Exists(rel, smgr.MainFork); err != nil {
		return nil, fmt.Errorf("heap: open: %w", err)
	} else if !ok {
		return nil, fmt.Errorf("heap: open rel %d: %w", rel, fs.ErrNotExist)
	}
	r := &Relation{sm: sm, pool: pool, rel: rel, desc: desc, fsm: fsm.Open(sm, pool, rel), ext: extLock(pool, rel)}
	r.target.Store(uint32(page.InvalidBlockNumber))
	return r, nil
}

// extLocks maps extKey to *sync.RWMutex.
var extLocks sync.Map

type extKey struct {
	pool *buffer.Pool
	rel  smgr.RelFileID
}

// extLock returns the extension guard of rel in pool.
//
// buffer.Pool.ExtendRel makes the new block visible (smgr.Extend) before
// it maps and locks the block's buffer, and then zeroes that buffer even if
// it is already valid. A concurrent ReadBuffer of the new block in that
// window would cache it, and a writer that found it through NBlocks could
// initialize it and insert a tuple which ExtendRel then wipes out. The
// heap therefore performs ExtendRel under the guard's write lock and every
// ReadBuffer of a block that may be in the middle of extension (insertion
// candidates from the target hint, NBlocks or the FSM) under its read
// lock. Readers that only read (scans, Fetch) need no guard: they at worst
// see the new page as all-zero, which is treated as empty. The guard can
// be removed once ExtendRel locks the buffer before the block becomes
// visible.
func extLock(pool *buffer.Pool, rel smgr.RelFileID) *sync.RWMutex {
	m, _ := extLocks.LoadOrStore(extKey{pool, rel}, new(sync.RWMutex))
	return m.(*sync.RWMutex)
}

// RelFileID returns the relation's file id.
func (r *Relation) RelFileID() smgr.RelFileID { return r.rel }

// Desc returns the tuple descriptor given to Open.
func (r *Relation) Desc() *tuple.Desc { return r.desc }

// FSM returns the relation's free space map.
func (r *Relation) FSM() *fsm.FSM { return r.fsm }

// NBlocks returns the current number of blocks of the relation.
func (r *Relation) NBlocks() (page.BlockNumber, error) {
	n, err := r.sm.NBlocks(r.rel, smgr.MainFork)
	if err != nil {
		return 0, fmt.Errorf("heap: %w", err)
	}
	return n, nil
}

// Deform decodes tuple t with the relation's descriptor into dst (see
// tuple.Deform).
func (r *Relation) Deform(t tuple.Tuple, dst []types.Datum) error {
	if r.desc == nil {
		return errors.New("heap: relation opened without a tuple descriptor")
	}
	return tuple.Deform(r.desc, t, dst)
}

// readBuffer pins heap block blk.
func (r *Relation) readBuffer(blk page.BlockNumber) (*buffer.Buffer, error) {
	return r.pool.ReadBuffer(r.rel, smgr.MainFork, blk, buffer.ReadNormal)
}

// log is the WAL hook. It must be called after the change was applied and
// the buffers marked dirty, with bufs still exclusively locked.
func (r *Relation) log(rec *LogRecord, bufs ...*buffer.Buffer) {
	if r.Logger == nil {
		return
	}
	rec.Rel = r.rel
	lsn, err := r.Logger.LogHeap(rec, bufs)
	if err != nil {
		panic(fmt.Sprintf("heap: WAL insert failed in critical section: %v", err))
	}
	for _, b := range bufs {
		b.Page().SetLSN(lsn)
	}
}

// recordFree updates the FSM entry of blk if the page's free space
// category changed from before to after. FSM errors are ignored: the map
// is only a hint.
func (r *Relation) recordFree(blk page.BlockNumber, before, after int) {
	if fsm.Category(before) != fsm.Category(after) {
		_ = r.fsm.Record(blk, after)
	}
}

// prepareTuple returns t, or a private copy of it unless owned, with the
// header set up for insertion by xid/cid: Xmin=xid, Cmin=cid, Xmax=0,
// Cmax=0, all visibility bits cleared except XmaxInvalid. Ctid is set when
// the tuple is placed.
func prepareTuple(t tuple.Tuple, owned bool, xid uint64, cid uint32) (tuple.Tuple, error) {
	if len(t) > tuple.MaxTupleSize {
		return nil, fmt.Errorf("%w: size %d, maximum size %d", ErrTupleTooLarge, len(t), tuple.MaxTupleSize)
	}
	if err := t.CheckHeader(); err != nil {
		return nil, err
	}
	c := t
	if !owned {
		c = append(tuple.Tuple(nil), t...)
	}
	c.SetXmin(xid)
	c.SetCmin(cid)
	c.SetXmax(0)
	c.SetCmax(0)
	c.SetCtid(tuple.InvalidTID)
	c.SetInfomask(c.Infomask()&(tuple.InfomaskHasNulls|tuple.InfomaskHasVarWidth) | tuple.InfomaskXmaxInvalid)
	return c, nil
}

func (r *Relation) form(values []types.Datum) (tuple.Tuple, error) {
	if r.desc == nil {
		return nil, errors.New("heap: relation opened without a tuple descriptor")
	}
	t, err := tuple.Form(r.desc, values)
	if errors.Is(err, tuple.ErrTupleTooLarge) {
		return nil, fmt.Errorf("heap: %w", err)
	}
	return t, err
}

// Insert forms a tuple from values with the relation's descriptor and
// inserts it as InsertTuple does.
func (r *Relation) Insert(values []types.Datum, xid uint64, cid uint32) (tuple.TID, error) {
	t, err := r.form(values)
	if err != nil {
		return tuple.InvalidTID, err
	}
	return r.insert(t, true, xid, cid)
}

// InsertTuple inserts a copy of the pre-formed tuple t (t is not modified)
// with Xmin=xid, Cmin=cid, invalid Xmax (InfomaskXmaxInvalid) and Ctid
// pointing at the new tuple itself, and returns its TID. Tuples larger
// than tuple.MaxTupleSize are rejected with ErrTupleTooLarge.
func (r *Relation) InsertTuple(t tuple.Tuple, xid uint64, cid uint32) (tuple.TID, error) {
	return r.insert(t, false, xid, cid)
}

func (r *Relation) insert(t tuple.Tuple, owned bool, xid uint64, cid uint32) (tuple.TID, error) {
	tup, err := prepareTuple(t, owned, xid, cid)
	if err != nil {
		return tuple.InvalidTID, err
	}
	buf, err := r.getBufferForTuple(align8(len(tup)), nil)
	if err != nil {
		return tuple.InvalidTID, err
	}
	p := buf.Page()
	blk := buf.Block()
	before := pageFree(p)
	initPage := p.IsNew()
	off := chooseOffset(p)

	// Critical section: apply, mark dirty, log.
	if err := applyInsert(p, blk, off, tup, initPage); err != nil {
		buf.UnlockRelease()
		return tuple.InvalidTID, err
	}
	buf.MarkDirty()
	// WAL: log here.
	r.log(&LogRecord{Type: RecInsert, Xid: xid, Block: blk, Offset: off, InitPage: initPage, Tuple: tup}, buf)
	after := p.FreeSpace()
	buf.UnlockRelease()

	r.target.Store(uint32(blk))
	r.recordFree(blk, before, after)
	return tuple.TID{Block: blk, Offset: off}, nil
}

func align8(n int) int { return (n + page.MaxAlign - 1) &^ (page.MaxAlign - 1) }

// maxFSMTries bounds the number of FSM suggestions tried before extending.
const maxFSMTries = 100

// lockPair exclusively locks a and (if non-nil) b in block number order.
func lockPair(a, b *buffer.Buffer) {
	if b == nil {
		a.Lock(buffer.LockExclusive)
		return
	}
	if a.Block() > b.Block() {
		a, b = b, a
	}
	a.Lock(buffer.LockExclusive)
	b.Lock(buffer.LockExclusive)
}

func unlockPair(a, b *buffer.Buffer) {
	a.Unlock()
	if b != nil {
		b.Unlock()
	}
}

// getBufferForTuple returns a pinned, exclusively locked heap buffer whose
// page is new or a heap page with at least need bytes free (PostgreSQL's
// RelationGetBufferForTuple). If other is non-nil it must be pinned and
// unlocked; it is never chosen, and on success it is exclusively locked
// too, with the two locks taken in block number order. On error no lock is
// held.
func (r *Relation) getBufferForTuple(need int, other *buffer.Buffer) (*buffer.Buffer, error) {
	for {
		buf, err := r.findExistingBuffer(need, other)
		if err != nil || buf != nil {
			return buf, err
		}
		r.ext.Lock()
		nb, err := r.pool.ExtendRel(r.rel, smgr.MainFork)
		r.ext.Unlock()
		if err != nil {
			return nil, fmt.Errorf("heap: %w", err)
		}
		if other == nil {
			return nb, nil
		}
		// The new block is the highest, so relock both in block order.
		// While nb is unlocked, other inserters may find it (through an
		// NBlocks-based guess) and fill it, hence the re-check.
		nb.Unlock()
		lockPair(nb, other)
		free := pageFree(nb.Page())
		if free >= need {
			return nb, nil
		}
		blk := nb.Block()
		unlockPair(nb, other)
		nb.Release()
		_ = r.fsm.Record(blk, free)
	}
}

// findExistingBuffer is getBufferForTuple without extension: it tries the
// target block and FSM suggestions and returns nil (no error) if none has
// room.
func (r *Relation) findExistingBuffer(need int, other *buffer.Buffer) (*buffer.Buffer, error) {
	blk := page.BlockNumber(r.target.Load())
	if blk == page.InvalidBlockNumber {
		r.ext.RLock()
		n, err := r.NBlocks()
		r.ext.RUnlock()
		if err != nil {
			return nil, err
		}
		if n > 0 {
			blk = n - 1
		}
	}
	for tries := 0; tries < maxFSMTries; tries++ {
		if blk == page.InvalidBlockNumber || (other != nil && blk == other.Block()) {
			b, ok, err := r.fsm.Search(need)
			if err != nil {
				return nil, err
			}
			if !ok {
				break
			}
			if other != nil && b == other.Block() {
				// Stale entry for the page the caller found too full.
				blk = page.InvalidBlockNumber
				continue
			}
			blk = b
		}
		r.ext.RLock()
		buf, err := r.readBuffer(blk)
		r.ext.RUnlock()
		if errors.Is(err, smgr.ErrBlockOutOfRange) {
			// Stale FSM entry beyond the end of the relation.
			_ = r.fsm.Record(blk, 0)
			blk = page.InvalidBlockNumber
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("heap: %w", err)
		}
		lockPair(buf, other)
		p := buf.Page()
		if !p.IsNew() && !isHeapPage(p) {
			unlockPair(buf, other)
			buf.Release()
			return nil, fmt.Errorf("%w: block %d of rel %d is not a heap page", ErrCorrupt, blk, r.rel)
		}
		free := pageFree(p)
		if free >= need {
			return buf, nil
		}
		unlockPair(buf, other)
		buf.Release()
		_ = r.fsm.Record(blk, free)
		blk = page.InvalidBlockNumber
	}
	return nil, nil
}

// Fetch returns a copy of the tuple at tid if it exists and vis reports it
// visible. found is false (with a nil error) if tid does not refer to a
// normal tuple, including TIDs beyond the end of the relation.
func (r *Relation) Fetch(tid tuple.TID, vis Visibility) (t tuple.Tuple, found bool, err error) {
	if !tid.IsValid() {
		return nil, false, nil
	}
	buf, err := r.readBuffer(tid.Block)
	if errors.Is(err, smgr.ErrBlockOutOfRange) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("heap: %w", err)
	}
	defer buf.Release()
	buf.Lock(buffer.LockShared)
	defer buf.Unlock()
	p := buf.Page()
	if p.IsNew() {
		return nil, false, nil
	}
	src, err := tupleAt(p, tid.Offset)
	if errors.Is(err, ErrTupleNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !vis.Visible(tid, src) {
		return nil, false, nil
	}
	return append(tuple.Tuple(nil), src...), true, nil
}

// SetXmax is SetXmaxChecked without a check.
func (r *Relation) SetXmax(tid tuple.TID, xmax uint64, cmax uint32, lockOnly bool) error {
	return r.SetXmaxChecked(tid, xmax, cmax, lockOnly, nil)
}

// SetXmaxChecked is the physical part of DELETE (lockOnly=false) and of
// row locking (lockOnly=true): it sets Xmax and Cmax of the tuple at tid,
// resets its Xmax hint bits and Updated bit, sets XmaxLockOnly if lockOnly
// and points its Ctid at itself. If check is non-nil it is run first under
// the exclusive lock. Returns ErrTupleNotFound if tid is not a normal
// tuple.
func (r *Relation) SetXmaxChecked(tid tuple.TID, xmax uint64, cmax uint32, lockOnly bool, check Check) error {
	buf, err := r.readTarget(tid)
	if err != nil {
		return err
	}
	defer buf.Release()
	buf.Lock(buffer.LockExclusive)
	defer buf.Unlock()
	p := buf.Page()
	if err := checkTarget(p, tid, check); err != nil {
		return err
	}
	if err := applySetXmax(p, tid.Block, tid.Offset, xmax, cmax, lockOnly); err != nil {
		return err
	}
	buf.MarkDirty()
	// WAL: log here.
	r.log(&LogRecord{Type: RecSetXmax, Xid: xmax, Block: tid.Block, Offset: tid.Offset,
		Xmax: xmax, Cmax: cmax, LockOnly: lockOnly}, buf)
	return nil
}

// readTarget pins the block of tid, mapping a block beyond the end of the
// relation to ErrTupleNotFound.
func (r *Relation) readTarget(tid tuple.TID) (*buffer.Buffer, error) {
	if !tid.IsValid() {
		return nil, ErrTupleNotFound
	}
	buf, err := r.readBuffer(tid.Block)
	if errors.Is(err, smgr.ErrBlockOutOfRange) {
		return nil, ErrTupleNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("heap: %w", err)
	}
	return buf, nil
}

// checkTarget verifies that tid refers to a normal tuple on p and runs
// check on it.
func checkTarget(p page.Page, tid tuple.TID, check Check) error {
	if p.IsNew() {
		return ErrTupleNotFound
	}
	t, err := tupleAt(p, tid.Offset)
	if err != nil {
		return err
	}
	if check != nil {
		return check(tid, t)
	}
	return nil
}

// Update forms the new version from newValues and calls UpdateChecked
// without a check.
func (r *Relation) Update(oldTID tuple.TID, newValues []types.Datum, xid uint64, cid uint32) (tuple.TID, error) {
	t, err := r.form(newValues)
	if err != nil {
		return tuple.InvalidTID, err
	}
	return r.update(oldTID, t, true, xid, cid, nil)
}

// UpdateChecked replaces the tuple at oldTID by a new version: a copy of
// newTup is inserted as by InsertTuple (on the old tuple's page if it
// fits, otherwise on another page), and the old version gets Xmax=xid,
// Cmax=cid, reset Xmax hint bits, the Updated bit, and Ctid pointing at the
// new version, whose TID is returned. If check is non-nil it is run on the
// old tuple under the exclusive lock right before the change (on a
// cross-page update possibly twice: the lock is released while a page for
// the new version is found). Both changes are described by one LogRecord.
// There are no HOT updates yet.
func (r *Relation) UpdateChecked(oldTID tuple.TID, newTup tuple.Tuple, xid uint64, cid uint32, check Check) (tuple.TID, error) {
	return r.update(oldTID, newTup, false, xid, cid, check)
}

func (r *Relation) update(oldTID tuple.TID, newTup tuple.Tuple, owned bool, xid uint64, cid uint32, check Check) (tuple.TID, error) {
	tup, err := prepareTuple(newTup, owned, xid, cid)
	if err != nil {
		return tuple.InvalidTID, err
	}
	need := align8(len(tup))
	ob, err := r.readTarget(oldTID)
	if err != nil {
		return tuple.InvalidTID, err
	}
	defer ob.Release()
	ob.Lock(buffer.LockExclusive)
	op := ob.Page()
	if err := checkTarget(op, oldTID, check); err != nil {
		ob.Unlock()
		return tuple.InvalidTID, err
	}
	oblk := oldTID.Block
	if free := pageFree(op); free >= need {
		newOff := chooseOffset(op)
		if err := applyUpdateSamePage(op, oblk, oldTID.Offset, newOff, tup, xid, cid, false); err != nil {
			ob.Unlock()
			return tuple.InvalidTID, err
		}
		ob.MarkDirty()
		// WAL: log here.
		r.log(&LogRecord{Type: RecUpdate, Xid: xid, Block: oblk, Offset: oldTID.Offset,
			Tuple: tup, Xmax: xid, Cmax: cid, NewBlock: oblk, NewOffset: newOff}, ob)
		after := op.FreeSpace()
		ob.Unlock()
		r.recordFree(oblk, free, after)
		return tuple.TID{Block: oblk, Offset: newOff}, nil
	}
	oldFree := pageFree(op)
	ob.Unlock()
	_ = r.fsm.Record(oblk, oldFree)

	nb, err := r.getBufferForTuple(need, ob)
	if err != nil {
		return tuple.InvalidTID, err
	}
	defer nb.Release()
	// The old page was unlocked meanwhile: check the old tuple again.
	if err := checkTarget(op, oldTID, check); err != nil {
		unlockPair(nb, ob)
		return tuple.InvalidTID, err
	}
	np := nb.Page()
	nblk := nb.Block()
	before := pageFree(np)
	initPage := np.IsNew()
	newOff := chooseOffset(np)
	newTID := tuple.TID{Block: nblk, Offset: newOff}

	// Critical section. Both functions were validated above (target tuple
	// exists, space checked), so neither can fail half-way.
	if err := applyInsert(np, nblk, newOff, tup, initPage); err != nil {
		unlockPair(nb, ob)
		return tuple.InvalidTID, err
	}
	if err := applyUpdateOld(op, oldTID.Offset, xid, cid, newTID); err != nil {
		panic(fmt.Sprintf("heap: update of %s failed after inserting new version: %v", oldTID, err))
	}
	nb.MarkDirty()
	ob.MarkDirty()
	// WAL: log here.
	r.log(&LogRecord{Type: RecUpdate, Xid: xid, Block: oblk, Offset: oldTID.Offset,
		Tuple: tup, Xmax: xid, Cmax: cid, NewBlock: nblk, NewOffset: newOff, NewInitPage: initPage}, ob, nb)
	after := np.FreeSpace()
	unlockPair(nb, ob)

	r.target.Store(uint32(nblk))
	r.recordFree(nblk, before, after)
	return newTID, nil
}

// SetHintBits ORs MVCC hint bits (a subset of InfomaskXminCommitted,
// InfomaskXminInvalid, InfomaskXmaxCommitted, InfomaskXmaxInvalid) into the
// infomask of the tuple at off on buf's heap page and marks the buffer
// with MarkDirtyHint (not WAL-logged, page LSN unchanged). buf must be
// pinned. If the caller holds an exclusive lock through buf it is used;
// if it holds no lock, an exclusive lock is taken and released; a share
// lock is not sufficient (see the package documentation) and yields an
// error. The caller is responsible for the bits still being correct, i.e.
// for having checked Xmin/Xmax under the lock used here.
func SetHintBits(buf *buffer.Buffer, off page.OffsetNumber, bits tuple.Infomask) error {
	if bits&^hintBits != 0 {
		return fmt.Errorf("heap: SetHintBits: %#x are not hint bits", uint16(bits&^hintBits))
	}
	switch buf.LockMode() {
	case buffer.LockExclusive:
	case 0:
		buf.Lock(buffer.LockExclusive)
		defer buf.Unlock()
	default:
		return errors.New("heap: SetHintBits requires an exclusive buffer lock")
	}
	t, err := tupleAt(buf.Page(), off)
	if err != nil {
		return err
	}
	if t.Infomask()&bits == bits {
		return nil
	}
	if err := applyHintBits(buf.Page(), off, bits); err != nil {
		return err
	}
	buf.MarkDirtyHint()
	return nil
}

// ReadBuffer pins heap block blk of the relation (for callers such as
// SetHintBits users that work on buffers directly). The caller must
// Release it.
func (r *Relation) ReadBuffer(blk page.BlockNumber) (*buffer.Buffer, error) {
	buf, err := r.readBuffer(blk)
	if err != nil {
		return nil, fmt.Errorf("heap: %w", err)
	}
	return buf, nil
}
