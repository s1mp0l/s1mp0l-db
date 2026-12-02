// Package buffer implements the shared buffer pool, modelled on
// PostgreSQL's bufmgr.c and freelist.c.
//
// The pool caches a fixed number of 8 KB pages ("buffers") of relation forks
// stored by an smgr.Manager. Callers obtain a pinned *Buffer with
// ReadBuffer or ExtendRel, take the buffer's content lock (shared to read,
// exclusive to modify), and finally Unlock and Release it. A pinned buffer
// is never evicted or reassigned to another page.
//
// # Structure
//
// Each buffer has a descriptor with a small header mutex protecting its tag
// (which page it holds), pin count, usage count and the flags valid, dirty,
// just-dirtied and I/O-in-progress, plus a content lock (sync.RWMutex)
// protecting the page bytes. The mapping from Tag to buffer is a hash table
// split into partitions, each with its own RWMutex. Lock order is:
// extension lock -> content lock -> partition lock(s) (ascending index) ->
// header mutex. The header mutex is never held while blocking on anything
// but its own condition variable.
//
// # Replacement
//
// Free buffers (never used or dropped) are taken from a free list first.
// Otherwise a clock sweep (StrategyGetBuffer) walks the buffers: unpinned
// buffers with a non-zero usage count have it decremented, the first
// unpinned buffer with usage count zero is the victim. Every pin increments
// the usage count up to MaxUsageCount. If a full sweep finds only pinned
// buffers, ErrNoFreeBuffers is returned. A dirty victim is written out first.
//
// # Writing pages
//
// A dirty page is written (on eviction, FlushBuffer, FlushRel, FlushAll)
// while holding its content lock in share mode: the page is copied into a
// private buffer, Options.WALFlush is called with the page LSN (WAL before
// data), the checksum is set on the copy and the copy is written with
// smgr.Write. Because the copy is taken under a share lock, pages can be
// modified concurrently by MarkDirtyHint callers; if that happens during a
// write the buffer stays dirty (PostgreSQL's BM_JUST_DIRTIED). A failed
// write leaves the buffer dirty and the error is returned.
//
// # Reading pages
//
// When several goroutines request the same uncached page, exactly one
// performs the read; the others wait for it. A failed read (I/O error or,
// with ReadNormal, a page failing header or checksum verification) leaves
// the buffer invalid, so the next request retries the read.
package buffer

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
)

// MaxUsageCount is the maximum usage count of a buffer, as in PostgreSQL's
// BM_MAX_USAGE_COUNT.
const MaxUsageCount = 5

// numPartitions is the number of mapping table partitions (a power of two).
const numPartitions = 64

var (
	// ErrNoFreeBuffers is returned when a buffer is needed but every buffer
	// in the pool is pinned.
	ErrNoFreeBuffers = errors.New("buffer: no unpinned buffers available")
	// ErrCorruptPage is returned (wrapped) by ReadBuffer in ReadNormal mode
	// when a page read from disk fails header or checksum verification.
	ErrCorruptPage = errors.New("buffer: corrupt page")
)

// Tag identifies a page: a block of a relation fork.
type Tag struct {
	Rel   smgr.RelFileID
	Fork  smgr.Fork
	Block page.BlockNumber
}

// String returns a human-readable form of the tag.
func (t Tag) String() string {
	return fmt.Sprintf("rel %d fork %s blk %d", t.Rel, t.Fork, t.Block)
}

func (t Tag) hash() uint64 {
	h := uint64(t.Rel)*0x9E3779B97F4A7C15 ^ uint64(t.Fork)<<40 ^ uint64(t.Block)*0xC2B2AE3D27D4EB4F
	h ^= h >> 29
	h *= 0xBF58476D1CE4E5B9
	return h ^ h>>32
}

// ReadMode controls how ReadBuffer treats the page on disk.
type ReadMode int

const (
	// ReadNormal reads the page from disk if it is not cached and verifies
	// its header and checksum. An all-zero (new) page is accepted. On
	// verification failure an error wrapping ErrCorruptPage is returned
	// and the page is not cached.
	ReadNormal ReadMode = iota
	// ReadZeroOnError is like ReadNormal, but a page failing verification
	// is replaced by an all-zero page instead of returning an error. Used
	// by recovery. I/O errors are still returned.
	ReadZeroOnError
	// ReadZeroAndLock does not read the page: it returns an all-zero page,
	// pinned and locked in exclusive mode (PostgreSQL's RBM_ZERO_AND_LOCK),
	// for WAL redo that restores a full-page image or re-initializes the
	// page. If the block lies beyond the end of the fork, the fork is first
	// extended with zero pages up to and including it. A page that is
	// already cached is zeroed too; its dirty state is unchanged, so the
	// caller must MarkDirty after filling it in.
	ReadZeroAndLock
)

// Options configures a Pool.
type Options struct {
	// WALFlush, if non-nil, is called before a dirty page is written to
	// disk, with the page's LSN; it must return only once the WAL is
	// durable up to at least that LSN. If it fails the page is not written
	// and stays dirty. It is called with the page's content lock held in
	// share mode, so it must not acquire buffer content locks.
	WALFlush func(upTo page.LSN) error

	// HintWAL, if non-nil, is called by Buffer.MarkDirtyHint in place of
	// marking the buffer dirty, with the buffer (pinned and content-locked
	// by the caller) and a function that marks it dirty. It exists so that
	// the WAL layer can protect hint-only page changes against torn writes:
	// if the page has not been WAL-logged since the latest checkpoint's
	// redo pointer, the hook logs a full-page image and stamps the page
	// LSN before calling markDirty, atomically with respect to the redo
	// pointer moving (see xlog). The hook may also return without calling
	// markDirty (the hint is then kept in memory only). It must not take
	// buffer content locks.
	HintWAL func(b *Buffer, markDirty func()) error
}

// Stats holds cumulative buffer pool counters.
type Stats struct {
	Hits      uint64 // ReadBuffer requests that found the page in the mapping table
	Misses    uint64 // requests that had to allocate a buffer for the page
	Reads     uint64 // pages read from disk
	Writes    uint64 // pages written to disk
	Evictions uint64 // valid pages replaced to make room for another page
}

// desc is a buffer descriptor.
type desc struct {
	id int32

	mu   sync.Mutex // header lock: protects the fields below
	cond sync.Cond  // signalled when I/O ends or the pin count drops to 0 (if waiters > 0)

	tag          Tag
	tagValid     bool // tag is set and present in the mapping table
	valid        bool // page contents are valid
	dirty        bool
	justDirtied  bool // dirtied since the current write started
	ioInProgress bool
	refcount     int32
	usage        uint8
	waiters      int32

	content sync.RWMutex
	data    page.Page
}

func (d *desc) wait() {
	d.waiters++
	d.cond.Wait()
	d.waiters--
}

func (d *desc) wake() {
	if d.waiters > 0 {
		d.cond.Broadcast()
	}
}

type partition struct {
	mu sync.RWMutex
	m  map[Tag]int32
	_  [32]byte // reduce false sharing between partitions
}

type relFork struct {
	rel  smgr.RelFileID
	fork smgr.Fork
}

// Pool is a shared buffer pool. It is safe for concurrent use.
type Pool struct {
	sm       *smgr.Manager
	walFlush func(page.LSN) error
	hintWAL  func(*Buffer, func()) error
	descs    []desc
	parts    [numPartitions]partition

	freeMu sync.Mutex
	free   []int32

	hand atomic.Uint64 // clock sweep hand (monotonic; taken modulo len(descs))

	extMu    sync.Mutex
	extLocks map[relFork]*sync.Mutex

	scratch sync.Pool // *[page.Size]byte for write copies

	hits, misses, reads, writes, evictions atomic.Uint64
}

// New returns a pool of nbuffers buffers over sm. It panics if nbuffers < 1.
func New(sm *smgr.Manager, nbuffers int, opts Options) *Pool {
	if nbuffers < 1 {
		panic("buffer: nbuffers must be positive")
	}
	p := &Pool{
		sm:       sm,
		walFlush: opts.WALFlush,
		hintWAL:  opts.HintWAL,
		descs:    make([]desc, nbuffers),
		free:     make([]int32, nbuffers),
		extLocks: map[relFork]*sync.Mutex{},
	}
	p.scratch.New = func() any { return new([page.Size]byte) }
	mem := make([]byte, nbuffers*page.Size)
	for i := range p.descs {
		d := &p.descs[i]
		d.id = int32(i)
		d.cond.L = &d.mu
		d.data = page.Page(mem[i*page.Size : (i+1)*page.Size : (i+1)*page.Size])
		// Pop from the end: hand out buffer 0 first.
		p.free[nbuffers-1-i] = int32(i)
	}
	for i := range p.parts {
		p.parts[i].m = make(map[Tag]int32, nbuffers/numPartitions+1)
	}
	return p
}

// NBuffers returns the number of buffers in the pool.
func (p *Pool) NBuffers() int { return len(p.descs) }

// Stats returns a snapshot of the pool's counters.
func (p *Pool) Stats() Stats {
	return Stats{
		Hits:      p.hits.Load(),
		Misses:    p.misses.Load(),
		Reads:     p.reads.Load(),
		Writes:    p.writes.Load(),
		Evictions: p.evictions.Load(),
	}
}

func (p *Pool) partIndex(t Tag) int { return int(t.hash() & (numPartitions - 1)) }

// pinLocked pins d; d.mu must be held.
func pinLocked(d *desc) {
	d.refcount++
	if d.usage < MaxUsageCount {
		d.usage++
	}
}

func (p *Pool) unpin(d *desc) {
	d.mu.Lock()
	if d.refcount <= 0 {
		d.mu.Unlock()
		panic("buffer: unpin of unpinned buffer")
	}
	d.refcount--
	if d.refcount == 0 {
		d.wake()
	}
	d.mu.Unlock()
}

func (p *Pool) handle(d *desc) *Buffer { return &Buffer{pool: p, d: d} }

// ReadBuffer returns the buffer holding block blk of the given relation
// fork, reading it from disk if necessary. The buffer is pinned (and, for
// ReadZeroAndLock, locked exclusively); the caller must Release it.
func (p *Pool) ReadBuffer(rel smgr.RelFileID, fork smgr.Fork, blk page.BlockNumber, mode ReadMode) (*Buffer, error) {
	tag := Tag{rel, fork, blk}
	if mode == ReadZeroAndLock {
		unlock := p.lockExtension(relFork{rel, fork})
		defer unlock()
		d, err := p.getBuffer(tag)
		if err != nil {
			return nil, err
		}
		extend := func() error {
			n, err := p.sm.NBlocks(rel, fork)
			if err == nil && blk >= n {
				err = p.sm.Extend(rel, fork, blk, zeroPage[:])
			}
			if err != nil {
				return fmt.Errorf("buffer: %w", err)
			}
			return nil
		}
		if err := p.zeroAndLock(d, extend, true); err != nil {
			p.unpin(d)
			return nil, err
		}
		return &Buffer{pool: p, d: d, mode: LockExclusive}, nil
	}

	d, err := p.getBuffer(tag)
	if err != nil {
		return nil, err
	}
	if err := p.readIn(d, mode); err != nil {
		p.unpin(d)
		return nil, err
	}
	return p.handle(d), nil
}

var zeroPage [page.Size]byte

// ExtendRel extends the relation fork by one zero page and returns its
// buffer, pinned and locked in exclusive mode. Concurrent callers get
// distinct blocks. The new page is written to disk (as zeros) by
// smgr.Extend before ExtendRel returns, but the buffer is not dirty; the
// caller initializes the page and calls MarkDirty.
//
// The buffer of the new block is mapped, marked I/O-in-progress and
// exclusively locked before smgr.Extend makes the block visible. A
// concurrent ReadBuffer of the block (for example by a caller that saw the
// new size through smgr.NBlocks) therefore finds the mapping, waits for
// ExtendRel to finish and then blocks on the content lock: it can never
// cache the block independently, and ExtendRel never wipes a page that
// someone else has already modified.
func (p *Pool) ExtendRel(rel smgr.RelFileID, fork smgr.Fork) (*Buffer, error) {
	unlock := p.lockExtension(relFork{rel, fork})
	defer unlock()
	n, err := p.sm.NBlocks(rel, fork)
	if err != nil {
		return nil, fmt.Errorf("buffer: extend: %w", err)
	}
	if n == page.InvalidBlockNumber {
		return nil, fmt.Errorf("buffer: extend rel %d fork %s: relation too large", rel, fork)
	}
	d, err := p.getBuffer(Tag{rel, fork, n})
	if err != nil {
		return nil, err
	}
	extend := func() error {
		if err := p.sm.Extend(rel, fork, n, zeroPage[:]); err != nil {
			return fmt.Errorf("buffer: extend: %w", err)
		}
		return nil
	}
	if err := p.zeroAndLock(d, extend, false); err != nil {
		p.unpin(d)
		return nil, err
	}
	return &Buffer{pool: p, d: d, mode: LockExclusive}, nil
}

func (p *Pool) lockExtension(rf relFork) func() {
	p.extMu.Lock()
	m, ok := p.extLocks[rf]
	if !ok {
		m = new(sync.Mutex)
		p.extLocks[rf] = m
	}
	p.extMu.Unlock()
	m.Lock()
	return m.Unlock
}

// zeroAndLock locks pinned buffer d exclusively and zeroes its page. The
// caller holds the fork's extension lock.
//
// If d is not valid, it is marked I/O-in-progress (so that concurrent
// pinners wait), exclusively locked and zeroed, and then extend is called
// to make the block exist on disk; only then does the buffer become valid,
// with the content lock still held, so whoever pins it meanwhile blocks on
// the content lock until the caller is done. If extend fails, the buffer
// stays invalid, nothing is locked and the error is returned.
//
// If d is already valid (a cached existing page) it is locked and zeroed if
// allowValid is set; otherwise an error is returned (a valid buffer for a
// block that is being added means the pool and the file disagree).
func (p *Pool) zeroAndLock(d *desc, extend func() error, allowValid bool) error {
	d.mu.Lock()
	for d.ioInProgress {
		d.wait()
	}
	if d.valid {
		tag := d.tag
		d.mu.Unlock()
		if !allowValid {
			return fmt.Errorf("buffer: extend: %s is already cached", tag)
		}
		d.content.Lock()
		clear(d.data)
		return nil
	}
	d.ioInProgress = true
	d.mu.Unlock()
	// Nobody holds the content lock of an invalid buffer: pinners wait for
	// validity before returning it.
	d.content.Lock()
	clear(d.data)
	err := extend()
	d.mu.Lock()
	d.valid = err == nil
	d.ioInProgress = false
	d.wake()
	d.mu.Unlock()
	if err != nil {
		d.content.Unlock()
	}
	return err
}

// readIn makes pinned buffer d valid, reading it from disk if needed. If
// another goroutine is already reading it, readIn waits for that read.
func (p *Pool) readIn(d *desc, mode ReadMode) error {
	d.mu.Lock()
	for {
		if d.valid {
			d.mu.Unlock()
			return nil
		}
		if !d.ioInProgress {
			break
		}
		d.wait()
	}
	d.ioInProgress = true
	tag := d.tag
	d.mu.Unlock()

	err := p.sm.Read(tag.Rel, tag.Fork, tag.Block, d.data)
	if err == nil {
		p.reads.Add(1)
		if verr := verify(d.data, tag.Block); verr != nil {
			if mode == ReadZeroOnError {
				clear(d.data)
			} else {
				err = fmt.Errorf("%w: %s: %w", ErrCorruptPage, tag, verr)
			}
		}
	} else {
		err = fmt.Errorf("buffer: %w", err)
	}

	d.mu.Lock()
	d.ioInProgress = false
	d.valid = err == nil
	d.wake()
	d.mu.Unlock()
	return err
}

var errChecksum = errors.New("checksum mismatch")

func verify(pg page.Page, blk page.BlockNumber) error {
	if err := pg.VerifyHeader(); err != nil {
		return err
	}
	if !pg.VerifyChecksum(blk) {
		return errChecksum
	}
	return nil
}

// getBuffer returns the (pinned) buffer assigned to tag, allocating one if
// the tag is not in the mapping table. A newly allocated buffer is not
// valid.
func (p *Pool) getBuffer(tag Tag) (*desc, error) {
	pi := p.partIndex(tag)
	part := &p.parts[pi]
	for {
		part.mu.RLock()
		if id, ok := part.m[tag]; ok {
			d := &p.descs[id]
			d.mu.Lock()
			pinLocked(d)
			d.mu.Unlock()
			part.mu.RUnlock()
			p.hits.Add(1)
			return d, nil
		}
		part.mu.RUnlock()

		v, err := p.getVictim()
		if err != nil {
			return nil, err
		}
		v.mu.Lock()
		oldTagValid, oldTag, needFlush := v.tagValid, v.tag, v.valid && v.dirty
		v.mu.Unlock()
		if needFlush {
			if err := p.flush(v, false); err != nil {
				p.unpin(v)
				return nil, err
			}
		}

		// Lock the old and new partitions in index order.
		opi := -1
		if oldTagValid {
			opi = p.partIndex(oldTag)
		}
		unlockParts := p.lockParts(pi, opi)

		if id, ok := part.m[tag]; ok {
			// Someone else loaded the page meanwhile; use theirs.
			d := &p.descs[id]
			d.mu.Lock()
			pinLocked(d)
			d.mu.Unlock()
			unlockParts()
			p.unpin(v)
			p.hits.Add(1)
			return d, nil
		}

		v.mu.Lock()
		if v.refcount != 1 || v.tagValid != oldTagValid || (oldTagValid && v.tag != oldTag) || v.dirty {
			// Pinned, re-dirtied or retagged by someone else meanwhile.
			v.mu.Unlock()
			unlockParts()
			p.unpin(v)
			continue
		}
		if oldTagValid {
			delete(p.parts[opi].m, oldTag)
			if v.valid {
				p.evictions.Add(1)
			}
		}
		v.tag = tag
		v.tagValid = true
		v.valid = false
		v.justDirtied = false
		v.usage = 1
		part.m[tag] = v.id
		v.mu.Unlock()
		unlockParts()
		p.misses.Add(1)
		return v, nil
	}
}

func (p *Pool) lockParts(a, b int) func() {
	switch {
	case b < 0 || a == b:
		p.parts[a].mu.Lock()
		return p.parts[a].mu.Unlock
	case a > b:
		a, b = b, a
	}
	p.parts[a].mu.Lock()
	p.parts[b].mu.Lock()
	return func() {
		p.parts[b].mu.Unlock()
		p.parts[a].mu.Unlock()
	}
}

// getVictim returns an unpinned buffer, pinned by the caller (refcount 1),
// from the free list or by clock sweep.
func (p *Pool) getVictim() (*desc, error) {
	for {
		p.freeMu.Lock()
		if len(p.free) == 0 {
			p.freeMu.Unlock()
			break
		}
		id := p.free[len(p.free)-1]
		p.free = p.free[:len(p.free)-1]
		p.freeMu.Unlock()
		d := &p.descs[id]
		d.mu.Lock()
		if d.refcount == 0 && !d.tagValid {
			d.refcount = 1
			d.mu.Unlock()
			return d, nil
		}
		d.mu.Unlock()
	}

	n := uint64(len(p.descs))
	tries := len(p.descs)
	for {
		d := &p.descs[(p.hand.Add(1)-1)%n]
		d.mu.Lock()
		if d.refcount == 0 {
			if d.usage > 0 {
				d.usage--
				tries = len(p.descs)
			} else {
				d.refcount = 1
				d.mu.Unlock()
				return d, nil
			}
		} else if tries--; tries == 0 {
			d.mu.Unlock()
			return nil, ErrNoFreeBuffers
		}
		d.mu.Unlock()
	}
}

// flush writes pinned buffer d if it is valid and dirty. If haveLock is
// false, flush takes the content lock in share mode; otherwise the caller
// holds it (in either mode).
func (p *Pool) flush(d *desc, haveLock bool) error {
	if !haveLock {
		d.content.RLock()
		defer d.content.RUnlock()
	}
	d.mu.Lock()
	for {
		// A buffer being read in is invalid, so we never wait for input
		// I/O here (whose doer may need the content lock exclusively).
		if !d.valid || !d.dirty {
			d.mu.Unlock()
			return nil
		}
		if !d.ioInProgress {
			break
		}
		d.wait()
	}
	d.ioInProgress = true
	d.justDirtied = false
	tag := d.tag
	d.mu.Unlock()

	buf := p.scratch.Get().(*[page.Size]byte)
	pg := page.Page(buf[:])
	copy(pg, d.data)
	var err error
	if p.walFlush != nil {
		if werr := p.walFlush(pg.LSN()); werr != nil {
			err = fmt.Errorf("buffer: WAL flush to %d before writing %s: %w", pg.LSN(), tag, werr)
		}
	}
	if err == nil {
		// Like PageSetChecksumCopy, leave new (all-zero) pages alone so
		// they still read back as new.
		if !pg.IsNew() {
			pg.SetChecksum(tag.Block)
		}
		if werr := p.sm.Write(tag.Rel, tag.Fork, tag.Block, pg); werr != nil {
			err = fmt.Errorf("buffer: %w", werr)
		} else {
			p.writes.Add(1)
		}
	}
	p.scratch.Put(buf)

	d.mu.Lock()
	d.ioInProgress = false
	if err == nil && !d.justDirtied {
		d.dirty = false
	}
	d.wake()
	d.mu.Unlock()
	return err
}

// FlushBuffer writes b's page to disk if it is dirty. b must be pinned. If
// the caller holds b's content lock (in either mode) it is used; otherwise
// a share lock is taken for the duration of the write. FlushBuffer does not
// sync the file.
func (p *Pool) FlushBuffer(b *Buffer) error {
	b.checkPinned()
	return p.flush(b.d, b.mode != 0)
}

// flushMatching writes every valid dirty buffer whose tag satisfies match.
// All buffers are attempted; the errors are joined.
func (p *Pool) flushMatching(match func(Tag) bool) error {
	var errs []error
	for i := range p.descs {
		d := &p.descs[i]
		d.mu.Lock()
		if !d.valid || !d.dirty || (match != nil && !match(d.tag)) {
			d.mu.Unlock()
			continue
		}
		// Pin without bumping the usage count; a write is not a use.
		d.refcount++
		d.mu.Unlock()
		if err := p.flush(d, false); err != nil {
			errs = append(errs, err)
		}
		p.unpin(d)
	}
	return errors.Join(errs...)
}

// FlushRel writes all dirty buffers of every fork of rel. It does not sync
// the files.
func (p *Pool) FlushRel(rel smgr.RelFileID) error {
	return p.flushMatching(func(t Tag) bool { return t.Rel == rel })
}

// FlushAll writes every dirty buffer and then syncs all files with
// smgr.SyncAll, as a checkpoint does. Pages dirtied concurrently may or may
// not be included. Write errors do not stop the other writes; all errors
// are returned joined.
func (p *Pool) FlushAll() error {
	err := p.flushMatching(nil)
	if serr := p.sm.SyncAll(); serr != nil {
		err = errors.Join(err, fmt.Errorf("buffer: %w", serr))
	}
	return err
}

// dropMatching discards, without writing, every buffer whose tag satisfies
// match. Like PostgreSQL's InvalidateBuffer, it waits for transient pins
// (e.g. a concurrent FlushAll) to go away; a pin that is never released
// makes it wait forever.
func (p *Pool) dropMatching(match func(Tag) bool) {
	for i := range p.descs {
		d := &p.descs[i]
		for {
			d.mu.Lock()
			if !d.tagValid || !match(d.tag) {
				d.mu.Unlock()
				break
			}
			tag := d.tag
			if d.refcount > 0 {
				d.wait()
				d.mu.Unlock()
				continue
			}
			d.mu.Unlock()

			part := &p.parts[p.partIndex(tag)]
			part.mu.Lock()
			d.mu.Lock()
			done := false
			if d.tagValid && d.tag == tag && d.refcount == 0 {
				delete(part.m, tag)
				d.tag = Tag{}
				d.tagValid = false
				d.valid = false
				d.dirty = false
				d.justDirtied = false
				d.usage = 0
				done = true
			}
			d.mu.Unlock()
			part.mu.Unlock()
			if done {
				p.freeMu.Lock()
				p.free = append(p.free, d.id)
				p.freeMu.Unlock()
				break
			}
		}
	}
}

// DropRel discards all buffers of every fork of rel without writing them,
// for a dropped relation. Callers must ensure nobody else uses the relation
// (in particular, holds pins on its buffers).
func (p *Pool) DropRel(rel smgr.RelFileID) {
	p.dropMatching(func(t Tag) bool { return t.Rel == rel })
}

// DropRelBlocksFrom discards, without writing, the buffers of blocks >=
// firstBlk of a relation fork, before truncating it to firstBlk blocks.
// The same restrictions as for DropRel apply.
func (p *Pool) DropRelBlocksFrom(rel smgr.RelFileID, fork smgr.Fork, firstBlk page.BlockNumber) {
	p.dropMatching(func(t Tag) bool { return t.Rel == rel && t.Fork == fork && t.Block >= firstBlk })
}
