// Package fsm implements a simple free space map for heap relations, in the
// spirit of PostgreSQL's freespace.c but without its tree of FSM pages.
//
// # What is stored
//
// For every heap block the map stores one byte, its free space category:
// the block's free bytes divided by CategorySize (32), capped at 255. A
// category c therefore promises at least c*32 free bytes. The map is only
// a hint: it is not WAL-logged, may be stale (too high or too low), and may
// be zeroed by a crash or by a page that fails verification. Callers must
// re-check the real free space after locking a heap page and report the
// actual value back with Record.
//
// # Layout
//
// The map lives in the relation's FSM fork (smgr.FSMFork) and is accessed
// through the shared buffer pool. FSM page N covers heap blocks
// [N*SlotsPerPage, (N+1)*SlotsPerPage). Each FSM page is a regular page
// (page.Init with kind PageKind) whose entire body after the 24-byte page
// header is special space, used as a plain byte array:
//
//	special[0]     max-category hint: an upper bound of the categories on
//	               the page (raised by Record, lowered lazily by Search)
//	special[1:8]   reserved, zero
//	special[8:]    SlotsPerPage category bytes, one per heap block
//
// FSM pages are read with buffer.ReadZeroOnError, so a torn or corrupt FSM
// page reads as all zeros ("no free space known") instead of failing. A
// page that is new (all zero) or does not look like an FSM page is treated
// as all zeros and re-initialized by the next Record that touches it.
//
// # Concurrency
//
// An FSM is safe for concurrent use. Each operation locks one FSM page at a
// time (share lock to search, exclusive to update) and never takes heap
// buffer locks, so callers may hold heap page locks while calling it,
// although the heap releases them first to keep FSM contention short.
package fsm

import (
	"errors"
	"fmt"
	"io/fs"
	"sync/atomic"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
)

// PageKind is the page.Kind value of FSM pages.
const PageKind uint16 = 2

// CategorySize is the number of free bytes represented by one category step.
const CategorySize = 32

// MaxCategory is the largest category.
const MaxCategory = 255

// specialHeader is the number of bytes at the start of the special space
// before the slot array.
const specialHeader = 8

// specialSize is the size of an FSM page's special space: everything after
// the page header.
const specialSize = page.Size - page.HeaderSize

// SlotsPerPage is the number of heap blocks covered by one FSM page.
const SlotsPerPage = specialSize - specialHeader

// Category returns the free space category for freeBytes: the largest c
// with c*CategorySize <= freeBytes, capped at MaxCategory.
func Category(freeBytes int) uint8 {
	if freeBytes <= 0 {
		return 0
	}
	c := freeBytes / CategorySize
	if c > MaxCategory {
		c = MaxCategory
	}
	return uint8(c)
}

// neededCategory returns the smallest category guaranteeing minBytes free
// bytes, or MaxCategory+1 if none does.
func neededCategory(minBytes int) int {
	if minBytes <= 0 {
		return 0
	}
	return (minBytes + CategorySize - 1) / CategorySize
}

// FSM is the free space map of one relation.
type FSM struct {
	sm   *smgr.Manager
	pool *buffer.Pool
	rel  smgr.RelFileID

	// next is the heap block where the next Search starts. It is advanced
	// past every block handed out so that concurrent inserters are spread
	// over different pages (PostgreSQL's fp_next_slot).
	next atomic.Uint32
}

// Open returns the free space map of rel. The FSM fork need not exist yet:
// Search then finds nothing and the first Record creates it. The storage
// manager is used to learn the size of the FSM fork, which the buffer pool
// does not expose.
func Open(sm *smgr.Manager, pool *buffer.Pool, rel smgr.RelFileID) *FSM {
	return &FSM{sm: sm, pool: pool, rel: rel}
}

func location(blk page.BlockNumber) (page.BlockNumber, int) {
	return blk / SlotsPerPage, int(blk % SlotsPerPage)
}

// isFSMPage reports whether p looks like an initialized FSM page.
func isFSMPage(p page.Page) bool {
	return p.Kind() == PageKind && p.SpecialOffset() == page.HeaderSize &&
		p.Lower() == page.HeaderSize && p.Upper() == page.HeaderSize &&
		p.Version() == page.LayoutVersion
}

func initPage(p page.Page) { page.Init(p, specialSize, PageKind) }

// npages returns the number of blocks of the FSM fork (0 if it does not
// exist).
func (f *FSM) npages() (page.BlockNumber, error) {
	n, err := f.sm.NBlocks(f.rel, smgr.FSMFork)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return n, err
}

// readPage pins FSM page fblk, or returns (nil, nil) if it does not exist.
func (f *FSM) readPage(fblk page.BlockNumber) (*buffer.Buffer, error) {
	buf, err := f.pool.ReadBuffer(f.rel, smgr.FSMFork, fblk, buffer.ReadZeroOnError)
	if err != nil {
		if errors.Is(err, smgr.ErrBlockOutOfRange) || errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("fsm: %w", err)
	}
	return buf, nil
}

// getPage pins FSM page fblk, extending (and creating) the FSM fork as
// needed.
func (f *FSM) getPage(fblk page.BlockNumber) (*buffer.Buffer, error) {
	for {
		buf, err := f.readPage(fblk)
		if err != nil || buf != nil {
			return buf, err
		}
		if err := f.sm.CreateIfNotExists(f.rel, smgr.FSMFork); err != nil {
			return nil, fmt.Errorf("fsm: %w", err)
		}
		// Extend one block at a time until fblk exists. Concurrent callers
		// may extend past fblk; the extra pages are harmless (all zero).
		// buffer.Pool.ExtendRel zeroes the new block's buffer even if a
		// concurrent reader cached and updated it in the meantime; for the
		// FSM that merely loses a hint, so no guard is needed here (unlike
		// in the heap).
		nb, err := f.pool.ExtendRel(f.rel, smgr.FSMFork)
		if err != nil {
			return nil, fmt.Errorf("fsm: %w", err)
		}
		initPage(nb.Page())
		nb.MarkDirty()
		got := nb.Block()
		if got == fblk {
			nb.Unlock()
			return nb, nil
		}
		nb.UnlockRelease()
	}
}

// Record sets the free space of heap block blk to freeBytes (stored as its
// category). It does nothing if the value is unchanged.
func (f *FSM) Record(blk page.BlockNumber, freeBytes int) error {
	if blk == page.InvalidBlockNumber {
		return nil
	}
	fblk, slot := location(blk)
	cat := Category(freeBytes)
	buf, err := f.readPage(fblk)
	if err != nil {
		return err
	}
	if buf == nil {
		if cat == 0 {
			return nil // missing page means 0 already
		}
		if buf, err = f.getPage(fblk); err != nil {
			return err
		}
	}
	defer buf.Release()
	buf.Lock(buffer.LockExclusive)
	defer buf.Unlock()
	p := buf.Page()
	if !isFSMPage(p) {
		if cat == 0 {
			return nil
		}
		initPage(p)
	}
	sp := p.Special()
	if sp[specialHeader+slot] == cat {
		return nil
	}
	sp[specialHeader+slot] = cat
	if cat > sp[0] {
		sp[0] = cat
	}
	buf.MarkDirty()
	return nil
}

// Get returns the recorded free space category of heap block blk (0 if
// unknown).
func (f *FSM) Get(blk page.BlockNumber) (uint8, error) {
	fblk, slot := location(blk)
	buf, err := f.readPage(fblk)
	if err != nil || buf == nil {
		return 0, err
	}
	defer buf.Release()
	buf.Lock(buffer.LockShared)
	defer buf.Unlock()
	p := buf.Page()
	if !isFSMPage(p) {
		return 0, nil
	}
	return p.Special()[specialHeader+slot], nil
}

// SetSearchHint sets the heap block where the next Search starts.
func (f *FSM) SetSearchHint(blk page.BlockNumber) { f.next.Store(uint32(blk)) }

// Search returns a heap block whose recorded free space is at least
// minBytes (rounded up to a whole category), or ok=false if there is none.
// The search starts at an internal hint and wraps around; the hint is then
// moved past the returned block, so successive and concurrent searches are
// spread over different blocks. The result is only a hint: the caller must
// verify the block's real free space (and that the block exists) and
// Record the actual value if it is insufficient.
func (f *FSM) Search(minBytes int) (blk page.BlockNumber, ok bool, err error) {
	need := neededCategory(minBytes)
	if need > MaxCategory {
		return 0, false, nil
	}
	n, err := f.npages()
	if err != nil || n == 0 {
		return 0, false, err
	}
	start := page.BlockNumber(f.next.Load())
	sp, sslot := location(start)
	if sp >= n {
		sp, sslot = 0, 0
	}
	// Scan [sslot, end) of the start page, then all other pages, then
	// [0, sslot) of the start page.
	try := func(fblk page.BlockNumber, from, to int) (page.BlockNumber, bool, error) {
		slot, found, err := f.searchPage(fblk, uint8(need), from, to)
		if err != nil || !found {
			return 0, false, err
		}
		b := fblk*SlotsPerPage + page.BlockNumber(slot)
		f.next.Store(uint32(b + 1))
		return b, true, nil
	}
	if b, found, err := try(sp, sslot, SlotsPerPage); err != nil || found {
		return b, found, err
	}
	for i := page.BlockNumber(1); i < n; i++ {
		if b, found, err := try((sp+i)%n, 0, SlotsPerPage); err != nil || found {
			return b, found, err
		}
	}
	if sslot > 0 {
		return try(sp, 0, sslot)
	}
	return 0, false, nil
}

// searchPage scans slots [from, to) of FSM page fblk for a category >= need.
// If a whole-page scan finds nothing although the max hint claims
// otherwise, the hint is lowered to the true maximum.
func (f *FSM) searchPage(fblk page.BlockNumber, need uint8, from, to int) (int, bool, error) {
	buf, err := f.readPage(fblk)
	if err != nil || buf == nil {
		return 0, false, err
	}
	defer buf.Release()
	buf.Lock(buffer.LockShared)
	p := buf.Page()
	if !isFSMPage(p) {
		buf.Unlock()
		return 0, false, nil
	}
	sp := p.Special()
	if sp[0] < need {
		buf.Unlock()
		return 0, false, nil
	}
	slots := sp[specialHeader:]
	for i := from; i < to; i++ {
		if slots[i] >= need {
			buf.Unlock()
			return i, true, nil
		}
	}
	buf.Unlock()
	if from == 0 && to == SlotsPerPage {
		f.fixMaxHint(buf)
	}
	return 0, false, nil
}

// fixMaxHint recomputes the max-category hint of the pinned FSM page.
func (f *FSM) fixMaxHint(buf *buffer.Buffer) {
	buf.Lock(buffer.LockExclusive)
	defer buf.Unlock()
	p := buf.Page()
	if !isFSMPage(p) {
		return
	}
	sp := p.Special()
	var m uint8
	for _, c := range sp[specialHeader:] {
		m = max(m, c)
	}
	if sp[0] != m {
		sp[0] = m
		buf.MarkDirty()
	}
}

// Truncate forgets all heap blocks >= nblocks, after the heap itself was
// truncated to nblocks blocks: their categories are zeroed and FSM pages
// lying entirely beyond them are removed from the buffer pool and the FSM
// fork. Like buffer.Pool.DropRelBlocksFrom it must not run concurrently
// with other users of the FSM.
func (f *FSM) Truncate(nblocks page.BlockNumber) error {
	n, err := f.npages()
	if err != nil || n == 0 {
		return err
	}
	fblk, slot := location(nblocks)
	keep := fblk
	if slot > 0 && fblk < n {
		keep = fblk + 1
		buf, err := f.readPage(fblk)
		if err != nil {
			return err
		}
		if buf != nil {
			buf.Lock(buffer.LockExclusive)
			p := buf.Page()
			if isFSMPage(p) {
				clear(p.Special()[specialHeader+slot:])
				buf.MarkDirty()
			}
			buf.UnlockRelease()
		}
	}
	if keep < n {
		f.pool.DropRelBlocksFrom(f.rel, smgr.FSMFork, keep)
		if err := f.sm.Truncate(f.rel, smgr.FSMFork, keep); err != nil {
			return fmt.Errorf("fsm: %w", err)
		}
	}
	if page.BlockNumber(f.next.Load()) >= nblocks {
		f.next.Store(0)
	}
	return nil
}
