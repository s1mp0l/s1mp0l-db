package buffer

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

const (
	dir = "/data/base"
	rel = smgr.RelFileID(16384)
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newSmgr(t testing.TB, fsys vfs.FS) *smgr.Manager {
	t.Helper()
	sm, err := smgr.New(fsys, dir, smgr.Options{})
	must(t, err)
	t.Cleanup(func() { sm.Close() })
	return sm
}

// setup returns a MemFS, a manager with rel created and nblocks zero
// blocks, and a pool of nbuf buffers.
func setup(t testing.TB, nbuf int, nblocks int, opts Options) (*vfs.MemFS, *smgr.Manager, *Pool) {
	t.Helper()
	fsys := vfs.NewMem()
	sm := newSmgr(t, fsys)
	must(t, sm.Create(rel, smgr.MainFork))
	if nblocks > 0 {
		must(t, sm.Extend(rel, smgr.MainFork, page.BlockNumber(nblocks-1), make([]byte, page.Size)))
	}
	return fsys, sm, New(sm, nbuf, opts)
}

// counter page layout: initialized page with one 16-byte item holding
// (block number, counter).
func initCounterPage(p page.Page, blk page.BlockNumber) {
	page.Init(p, 0, 0)
	item := make([]byte, 16)
	binary.LittleEndian.PutUint64(item, uint64(blk))
	if _, err := p.AddItem(item); err != nil {
		panic(err)
	}
}

func counter(p page.Page) (blk page.BlockNumber, n uint64) {
	it := p.Item(page.FirstOffsetNumber)
	return page.BlockNumber(binary.LittleEndian.Uint64(it)), binary.LittleEndian.Uint64(it[8:])
}

func setCounter(p page.Page, n uint64) {
	binary.LittleEndian.PutUint64(p.Item(page.FirstOffsetNumber)[8:], n)
}

func read(t testing.TB, p *Pool, blk page.BlockNumber, mode ReadMode) *Buffer {
	t.Helper()
	b, err := p.ReadBuffer(rel, smgr.MainFork, blk, mode)
	if err != nil {
		t.Fatalf("read blk %d: %v", blk, err)
	}
	return b
}

// update reads blk, initializing it as a counter page if new, and sets its
// counter to n.
func update(t testing.TB, p *Pool, blk page.BlockNumber, n uint64, lsn page.LSN) {
	t.Helper()
	b := read(t, p, blk, ReadNormal)
	b.Lock(LockExclusive)
	if b.Page().IsNew() {
		initCounterPage(b.Page(), blk)
	}
	setCounter(b.Page(), n)
	b.Page().SetLSN(lsn)
	b.MarkDirty()
	b.UnlockRelease()
}

func checkCounter(t testing.TB, p *Pool, blk page.BlockNumber, want uint64) {
	t.Helper()
	b := read(t, p, blk, ReadNormal)
	b.Lock(LockShared)
	gotBlk, n := counter(b.Page())
	b.UnlockRelease()
	if gotBlk != blk || n != want {
		t.Fatalf("blk %d: got (blk %d, n %d), want n %d", blk, gotBlk, n, want)
	}
}

func checkDisk(t testing.TB, sm *smgr.Manager, blk page.BlockNumber, want uint64) {
	t.Helper()
	buf := page.Page(make([]byte, page.Size))
	must(t, sm.Read(rel, smgr.MainFork, blk, buf))
	if !buf.VerifyChecksum(blk) {
		t.Fatalf("blk %d: bad checksum on disk", blk)
	}
	must(t, buf.VerifyHeader())
	gotBlk, n := counter(buf)
	if gotBlk != blk || n != want {
		t.Fatalf("disk blk %d: got (blk %d, n %d), want n %d", blk, gotBlk, n, want)
	}
}

func TestRoundTrip(t *testing.T) {
	_, sm, p := setup(t, 8, 3, Options{})
	update(t, p, 1, 42, 0)
	checkCounter(t, p, 1, 42)

	b := read(t, p, 1, ReadNormal)
	if b.Tag() != (Tag{rel, smgr.MainFork, 1}) || b.Block() != 1 {
		t.Fatalf("tag %v", b.Tag())
	}
	if !b.IsDirty() {
		t.Fatal("not dirty")
	}
	must(t, p.FlushBuffer(b))
	if b.IsDirty() {
		t.Fatal("still dirty after flush")
	}
	b.Release()
	checkDisk(t, sm, 1, 42)

	// Unmodified new page is accepted and not written.
	b = read(t, p, 2, ReadNormal)
	if !b.Page().IsNew() {
		t.Fatal("block 2 not new")
	}
	b.Release()
	s := p.Stats()
	if s.Misses != 2 || s.Hits != 2 || s.Reads != 2 || s.Writes != 1 {
		t.Fatalf("stats %+v", s)
	}

	// Drop the cache and read back from disk.
	p.DropRel(rel)
	checkCounter(t, p, 1, 42)
	if p.Stats().Reads != 3 {
		t.Fatalf("stats %+v", p.Stats())
	}

	// Reading beyond the end fails.
	if _, err := p.ReadBuffer(rel, smgr.MainFork, 3, ReadNormal); !errors.Is(err, smgr.ErrBlockOutOfRange) {
		t.Fatalf("read beyond end: %v", err)
	}
}

func TestEvictionIntegrity(t *testing.T) {
	const nblocks = 100
	_, sm, p := setup(t, 4, nblocks, Options{})
	rng := rand.New(rand.NewSource(1))
	want := make([]uint64, nblocks)
	for i := 0; i < 2000; i++ {
		blk := page.BlockNumber(rng.Intn(nblocks))
		want[blk]++
		update(t, p, blk, want[blk], 0)
		if i%100 == 0 {
			// Verify a random page.
			c := page.BlockNumber(rng.Intn(nblocks))
			if want[c] > 0 {
				checkCounter(t, p, c, want[c])
			}
		}
	}
	for blk := range want {
		if want[blk] > 0 {
			checkCounter(t, p, page.BlockNumber(blk), want[blk])
		}
	}
	s := p.Stats()
	if s.Evictions == 0 || s.Writes == 0 {
		t.Fatalf("expected evictions and writes: %+v", s)
	}
	must(t, p.FlushAll())
	for blk := range want {
		if want[blk] > 0 {
			checkDisk(t, sm, page.BlockNumber(blk), want[blk])
		}
	}
}

func TestNoFreeBuffers(t *testing.T) {
	_, _, p := setup(t, 4, 10, Options{})
	var bufs []*Buffer
	for blk := page.BlockNumber(0); blk < 4; blk++ {
		bufs = append(bufs, read(t, p, blk, ReadNormal))
	}
	if _, err := p.ReadBuffer(rel, smgr.MainFork, 5, ReadNormal); !errors.Is(err, ErrNoFreeBuffers) {
		t.Fatalf("got %v, want ErrNoFreeBuffers", err)
	}
	if _, err := p.ExtendRel(rel, smgr.MainFork); !errors.Is(err, ErrNoFreeBuffers) {
		t.Fatalf("got %v, want ErrNoFreeBuffers", err)
	}
	// Cached pages are still reachable.
	b := read(t, p, 2, ReadNormal)
	b.Release()
	bufs[0].Release()
	b = read(t, p, 5, ReadNormal)
	if b.d != bufs[0].d {
		t.Fatal("expected the only unpinned buffer to be reused")
	}
	b.Release()
	for _, b := range bufs[1:] {
		b.Release()
	}
}

func TestPinnedNeverEvicted(t *testing.T) {
	_, _, p := setup(t, 3, 50, Options{})
	update(t, p, 0, 7, 0)
	pinned := read(t, p, 0, ReadNormal)
	for blk := page.BlockNumber(1); blk < 50; blk++ {
		update(t, p, blk, uint64(blk), 0)
	}
	if pinned.Tag().Block != 0 {
		t.Fatal("pinned buffer retagged")
	}
	pinned.Lock(LockShared)
	if _, n := counter(pinned.Page()); n != 7 {
		t.Fatalf("pinned page changed: %d", n)
	}
	pinned.UnlockRelease()
}

func TestHandleAssertions(t *testing.T) {
	_, _, p := setup(t, 4, 2, Options{})
	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: no panic", name)
			}
		}()
		f()
	}
	b := read(t, p, 0, ReadNormal)
	mustPanic("MarkDirty unlocked", b.MarkDirty)
	mustPanic("MarkDirtyHint unlocked", func() { _ = b.MarkDirtyHint() })
	b.Lock(LockShared)
	mustPanic("MarkDirty shared", b.MarkDirty)
	must(t, b.MarkDirtyHint())
	mustPanic("Release locked", b.Release)
	mustPanic("double lock", func() { b.Lock(LockShared) })
	b.Unlock()
	mustPanic("double unlock", b.Unlock)
	c := b.Clone()
	b.Release()
	mustPanic("double release", b.Release)
	mustPanic("page after release", func() { b.Page() })
	c.Lock(LockExclusive)
	c.MarkDirty()
	c.UnlockRelease()
	if d := &p.descs[c.d.id]; d.refcount != 0 {
		t.Fatalf("refcount %d", d.refcount)
	}
}

// walRecorder implements Options.WALFlush and a vfs write hook that checks
// every data write is preceded by a WAL flush.
type walRecorder struct {
	mu       sync.Mutex
	flushes  []page.LSN
	pending  bool // a flush happened since the last write
	badWrite int
	fail     error
}

func (w *walRecorder) flush(lsn page.LSN) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return w.fail
	}
	w.flushes = append(w.flushes, lsn)
	w.pending = true
	return nil
}

func (w *walRecorder) hook(op vfs.Op, name string) error {
	if op != vfs.OpWrite {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.pending {
		w.badWrite++
	}
	w.pending = false
	return nil
}

func TestWALBeforeData(t *testing.T) {
	const nblocks = 20
	w := &walRecorder{}
	fsys, sm, p := setup(t, 3, nblocks, Options{WALFlush: w.flush})
	fsys.SetFaultHook(w.hook)
	lsnOf := func(blk page.BlockNumber) page.LSN { return page.LSN(1000 + 10*int(blk)) }
	for blk := page.BlockNumber(0); blk < nblocks; blk++ {
		update(t, p, blk, uint64(blk), lsnOf(blk))
	}
	must(t, p.FlushAll())
	w.mu.Lock()
	if w.badWrite != 0 {
		t.Fatalf("%d writes without preceding WAL flush", w.badWrite)
	}
	if len(w.flushes) != nblocks {
		t.Fatalf("%d WAL flushes, want %d", len(w.flushes), nblocks)
	}
	seen := map[page.LSN]bool{}
	for _, l := range w.flushes {
		seen[l] = true
	}
	w.mu.Unlock()
	buf := page.Page(make([]byte, page.Size))
	for blk := page.BlockNumber(0); blk < nblocks; blk++ {
		must(t, sm.Read(rel, smgr.MainFork, blk, buf))
		if buf.LSN() != lsnOf(blk) || !seen[buf.LSN()] {
			t.Fatalf("blk %d: disk LSN %d not WAL-flushed first", blk, buf.LSN())
		}
	}

	// A WAL flush failure prevents the write and keeps the page dirty.
	update(t, p, 0, 99, 5000)
	walErr := errors.New("wal down")
	w.mu.Lock()
	w.fail = walErr
	w.mu.Unlock()
	writes := p.Stats().Writes
	if err := p.FlushAll(); !errors.Is(err, walErr) {
		t.Fatalf("FlushAll: %v", err)
	}
	// Eviction of the dirty page also fails.
	var evictErr error
	for blk := page.BlockNumber(1); blk < nblocks && evictErr == nil; blk++ {
		var b *Buffer
		b, evictErr = p.ReadBuffer(rel, smgr.MainFork, blk, ReadNormal)
		if evictErr == nil {
			b.Release()
		}
	}
	if !errors.Is(evictErr, walErr) {
		t.Fatalf("eviction: %v", evictErr)
	}
	if p.Stats().Writes != writes {
		t.Fatal("page written despite WAL flush failure")
	}
	checkDisk(t, sm, 0, 0)
	checkCounter(t, p, 0, 99)
	w.mu.Lock()
	w.fail = nil
	w.mu.Unlock()
	must(t, p.FlushAll())
	checkDisk(t, sm, 0, 99)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.badWrite != 0 {
		t.Fatalf("%d writes without preceding WAL flush", w.badWrite)
	}
	if last := w.flushes[len(w.flushes)-1]; last < 5000 {
		t.Fatalf("last WAL flush %d < page LSN 5000", last)
	}
}

func corruptByte(t *testing.T, fsys *vfs.MemFS, blk page.BlockNumber, off int) {
	t.Helper()
	f, err := fsys.OpenFile(filepath.Join(dir, strconv.Itoa(int(rel))), os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	b := make([]byte, 1)
	pos := int64(blk)*page.Size + int64(off)
	_, err = f.ReadAt(b, pos)
	must(t, err)
	b[0] ^= 0x40
	_, err = f.WriteAt(b, pos)
	must(t, err)
}

func TestChecksumCorruption(t *testing.T) {
	fsys, sm, p := setup(t, 4, 4, Options{})
	for blk := page.BlockNumber(0); blk < 3; blk++ {
		update(t, p, blk, 10+uint64(blk), 0)
	}
	must(t, p.FlushAll())
	for blk := page.BlockNumber(0); blk < 3; blk++ {
		checkDisk(t, sm, blk, 10+uint64(blk))
	}
	p.DropRel(rel)

	corruptByte(t, fsys, 1, 5000) // data area: checksum failure
	corruptByte(t, fsys, 2, 12)   // pd_lower: header failure
	for _, blk := range []page.BlockNumber{1, 2, 1} {
		_, err := p.ReadBuffer(rel, smgr.MainFork, blk, ReadNormal)
		if !errors.Is(err, ErrCorruptPage) {
			t.Fatalf("blk %d: got %v, want ErrCorruptPage", blk, err)
		}
	}
	checkCounter(t, p, 0, 10)
	// All-zero block 3 is fine.
	b := read(t, p, 3, ReadNormal)
	b.Release()

	b = read(t, p, 1, ReadZeroOnError)
	if !b.Page().IsNew() || b.IsDirty() {
		t.Fatal("ReadZeroOnError did not return a clean zeroed page")
	}
	b.Release()
	// Now cached as zero page.
	b = read(t, p, 1, ReadNormal)
	if !b.Page().IsNew() {
		t.Fatal("expected cached zero page")
	}
	b.Release()

	// A zeroed (new) page that is dirtied is written without a checksum
	// and reads back as new.
	b = read(t, p, 1, ReadNormal)
	b.Lock(LockExclusive)
	b.MarkDirty()
	b.UnlockRelease()
	must(t, p.FlushAll())
	p.DropRel(rel)
	b = read(t, p, 1, ReadNormal)
	if !b.Page().IsNew() {
		t.Fatal("expected new page")
	}
	b.Release()
}

func TestSingleReadIO(t *testing.T) {
	fsys, _, p := setup(t, 8, 2, Options{})
	var reads atomic.Int32
	fsys.SetFaultHook(func(op vfs.Op, name string) error {
		if op == vfs.OpRead {
			reads.Add(1)
			time.Sleep(20 * time.Millisecond)
		}
		return nil
	})
	const n = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	descs := make([]*desc, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			b, err := p.ReadBuffer(rel, smgr.MainFork, 1, ReadNormal)
			if err != nil {
				t.Error(err)
				return
			}
			descs[i] = b.d
			b.Lock(LockShared)
			if !b.Page().IsNew() {
				t.Error("unexpected content")
			}
			b.UnlockRelease()
		}()
	}
	close(start)
	wg.Wait()
	if r := reads.Load(); r != 1 {
		t.Fatalf("%d disk reads, want 1", r)
	}
	for _, d := range descs {
		if d != descs[0] {
			t.Fatal("different buffers for the same page")
		}
	}
}

func TestFailedReadRetriable(t *testing.T) {
	fsys, _, p := setup(t, 4, 2, Options{})
	update(t, p, 1, 5, 0)
	must(t, p.FlushAll())
	p.DropRel(rel)

	fsys.SetFaultHook(vfs.FailAfter(0, vfs.OpRead))
	for i := 0; i < 2; i++ {
		if _, err := p.ReadBuffer(rel, smgr.MainFork, 1, ReadNormal); !errors.Is(err, vfs.ErrInjected) {
			t.Fatalf("got %v, want injected error", err)
		}
	}
	// ReadZeroOnError does not hide I/O errors.
	if _, err := p.ReadBuffer(rel, smgr.MainFork, 1, ReadZeroOnError); !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("got %v, want injected error", err)
	}
	fsys.SetFaultHook(nil)
	checkCounter(t, p, 1, 5)
}

func TestFlushFailureKeepsDirty(t *testing.T) {
	fsys, _, p := setup(t, 4, 4, Options{})
	for blk := page.BlockNumber(0); blk < 4; blk++ {
		update(t, p, blk, 100+uint64(blk), 0)
	}
	fsys.SetFaultHook(vfs.FailAfter(1, vfs.OpWrite))
	if err := p.FlushAll(); !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("FlushAll: %v", err)
	}
	dirty := 0
	for blk := page.BlockNumber(0); blk < 4; blk++ {
		b := read(t, p, blk, ReadNormal)
		if b.IsDirty() {
			dirty++
		}
		b.Release()
	}
	if dirty != 3 {
		t.Fatalf("%d dirty buffers, want 3", dirty)
	}
	// Sync failure is reported too.
	fsys.SetFaultHook(vfs.FailAfter(0, vfs.OpSync))
	if err := p.FlushAll(); !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("FlushAll: %v", err)
	}
	fsys.SetFaultHook(nil)
	must(t, p.FlushAll())

	crashed := fsys.Crash(vfs.CrashOptions{Seed: 1, TornWrites: true})
	sm2 := newSmgr(t, crashed)
	for blk := page.BlockNumber(0); blk < 4; blk++ {
		checkDisk(t, sm2, blk, 100+uint64(blk))
	}
}

func TestRedirtyDuringFlush(t *testing.T) {
	inWAL := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	walFlush := func(page.LSN) error {
		once.Do(func() {
			close(inWAL)
			<-resume
		})
		return nil
	}
	_, sm, p := setup(t, 4, 2, Options{WALFlush: walFlush})
	update(t, p, 0, 1, 10)

	done := make(chan error)
	go func() { done <- p.FlushAll() }()
	<-inWAL
	// The flusher holds a share lock and has copied the page; set a "hint"
	// under a share lock.
	b := read(t, p, 0, ReadNormal)
	b.Lock(LockShared)
	must(t, b.MarkDirtyHint())
	b.Unlock()
	close(resume)
	must(t, <-done)
	if !b.IsDirty() {
		t.Fatal("hint-dirtied page lost its dirty state")
	}
	b.Release()
	checkDisk(t, sm, 0, 1)
	must(t, p.FlushAll())
	b = read(t, p, 0, ReadNormal)
	if b.IsDirty() {
		t.Fatal("still dirty")
	}
	b.Release()
}

func TestExtendConcurrent(t *testing.T) {
	const workers, per = 8, 40
	fsys, sm, p := setup(t, 2*workers+1, 0, Options{})
	var mu sync.Mutex
	seen := map[page.BlockNumber]bool{}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				b, err := p.ExtendRel(rel, smgr.MainFork)
				if err != nil {
					t.Error(err)
					return
				}
				if b.LockMode() != LockExclusive || !b.Page().IsNew() {
					t.Error("extended buffer not locked or not new")
				}
				blk := b.Block()
				initCounterPage(b.Page(), blk)
				setCounter(b.Page(), uint64(blk)*3)
				b.MarkDirty()
				b.UnlockRelease()
				mu.Lock()
				if seen[blk] {
					t.Errorf("block %d returned twice", blk)
				}
				seen[blk] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	n, err := sm.NBlocks(rel, smgr.MainFork)
	must(t, err)
	if n != workers*per || len(seen) != workers*per {
		t.Fatalf("nblocks %d, distinct %d, want %d", n, len(seen), workers*per)
	}
	must(t, p.FlushAll())
	sm2 := newSmgr(t, fsys.Crash(vfs.CrashOptions{Seed: 2}))
	for blk := page.BlockNumber(0); blk < n; blk++ {
		checkDisk(t, sm2, blk, uint64(blk)*3)
	}
}

// TestExtendVsConcurrentReader is the regression test for a race in
// ExtendRel: it used to make the new block visible (smgr.Extend) before
// mapping and locking its buffer, and then zeroed the buffer even if it was
// valid. A reader that found the block through NBlocks could cache it,
// initialize it and modify it, and ExtendRel then wiped the change. Now a
// reader must always find the page initialized by its extender, and no
// increment may be lost.
func TestExtendVsConcurrentReader(t *testing.T) {
	const extenders, readers = 2, 4
	per := 300
	if testing.Short() {
		per = 100
	}
	_, sm, p := setup(t, 64, 0, Options{})
	var incs atomic.Uint64
	var done atomic.Bool
	var wg, rwg sync.WaitGroup
	for r := 0; r < readers; r++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for !done.Load() {
				n, err := sm.NBlocks(rel, smgr.MainFork)
				if err != nil {
					t.Error(err)
					return
				}
				if n == 0 {
					continue
				}
				b, err := p.ReadBuffer(rel, smgr.MainFork, n-1, ReadNormal)
				if err != nil {
					t.Error(err)
					return
				}
				b.Lock(LockExclusive)
				if b.Page().IsNew() {
					t.Errorf("blk %d: reader saw the page before its extender initialized it", n-1)
					b.UnlockRelease()
					return
				}
				_, c := counter(b.Page())
				setCounter(b.Page(), c+1)
				b.MarkDirty()
				b.UnlockRelease()
				incs.Add(1)
			}
		}()
	}
	for w := 0; w < extenders; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				b, err := p.ExtendRel(rel, smgr.MainFork)
				if err != nil {
					t.Error(err)
					return
				}
				if !b.Page().IsNew() {
					t.Errorf("blk %d: extended page not new", b.Block())
				}
				initCounterPage(b.Page(), b.Block())
				b.MarkDirty()
				b.UnlockRelease()
			}
		}()
	}
	wg.Wait()
	done.Store(true)
	rwg.Wait()
	n, err := sm.NBlocks(rel, smgr.MainFork)
	must(t, err)
	if n != page.BlockNumber(extenders*per) {
		t.Fatalf("nblocks %d, want %d", n, extenders*per)
	}
	var sum uint64
	for blk := page.BlockNumber(0); blk < n; blk++ {
		b := read(t, p, blk, ReadNormal)
		b.Lock(LockShared)
		gotBlk, c := counter(b.Page())
		b.UnlockRelease()
		if gotBlk != blk {
			t.Fatalf("blk %d holds block number %d", blk, gotBlk)
		}
		sum += c
	}
	if sum != incs.Load() {
		t.Fatalf("counters sum to %d, but %d increments were made", sum, incs.Load())
	}
}

// TestExtendFailureLeavesBufferInvalid checks that a failed smgr extension
// does not leave a valid (or locked) buffer for the missing block.
func TestExtendFailureLeavesBufferInvalid(t *testing.T) {
	fsys, sm, p := setup(t, 4, 1, Options{})
	fsys.SetFaultHook(vfs.FailAfter(0, vfs.OpWrite))
	if _, err := p.ExtendRel(rel, smgr.MainFork); err == nil {
		t.Fatal("ExtendRel succeeded despite write failure")
	}
	fsys.SetFaultHook(nil)
	if _, err := p.ReadBuffer(rel, smgr.MainFork, 1, ReadNormal); !errors.Is(err, smgr.ErrBlockOutOfRange) {
		t.Fatalf("read of unextended block: %v, want ErrBlockOutOfRange", err)
	}
	b, err := p.ExtendRel(rel, smgr.MainFork)
	must(t, err)
	if b.Block() != 1 || !b.Page().IsNew() {
		t.Fatalf("retry got blk %d", b.Block())
	}
	b.UnlockRelease()
	n, err := sm.NBlocks(rel, smgr.MainFork)
	must(t, err)
	if n != 2 {
		t.Fatalf("nblocks %d, want 2", n)
	}
}

func TestReadZeroAndLock(t *testing.T) {
	_, sm, p := setup(t, 4, 2, Options{})
	update(t, p, 1, 9, 0)
	// Cached page is zeroed.
	b := read(t, p, 1, ReadZeroAndLock)
	if b.LockMode() != LockExclusive || !b.Page().IsNew() {
		t.Fatal("not locked/zeroed")
	}
	initCounterPage(b.Page(), 1)
	setCounter(b.Page(), 11)
	b.MarkDirty()
	b.UnlockRelease()
	checkCounter(t, p, 1, 11)

	// Beyond the end: the fork is extended, and no read happens.
	reads := p.Stats().Reads
	b = read(t, p, 5, ReadZeroAndLock)
	if !b.Page().IsNew() {
		t.Fatal("not zeroed")
	}
	initCounterPage(b.Page(), 5)
	setCounter(b.Page(), 55)
	b.MarkDirty()
	b.UnlockRelease()
	if p.Stats().Reads != reads {
		t.Fatal("ReadZeroAndLock read from disk")
	}
	n, err := sm.NBlocks(rel, smgr.MainFork)
	must(t, err)
	if n != 6 {
		t.Fatalf("nblocks %d, want 6", n)
	}
	must(t, p.FlushAll())
	checkDisk(t, sm, 1, 11)
	checkDisk(t, sm, 5, 55)
}

func TestDropRel(t *testing.T) {
	const other = smgr.RelFileID(20000)
	_, sm, p := setup(t, 8, 4, Options{})
	must(t, sm.Create(other, smgr.MainFork))
	must(t, sm.Extend(other, smgr.MainFork, 0, make([]byte, page.Size)))
	for blk := page.BlockNumber(0); blk < 4; blk++ {
		update(t, p, blk, 1, 0)
	}
	must(t, p.FlushAll())
	for blk := page.BlockNumber(0); blk < 4; blk++ {
		update(t, p, blk, 2, 0)
	}
	ob, err := p.ReadBuffer(other, smgr.MainFork, 0, ReadNormal)
	must(t, err)
	ob.Lock(LockExclusive)
	initCounterPage(ob.Page(), 0)
	ob.MarkDirty()
	ob.UnlockRelease()

	// Truncate to 2 blocks.
	p.DropRelBlocksFrom(rel, smgr.MainFork, 2)
	must(t, sm.Truncate(rel, smgr.MainFork, 2))
	checkCounter(t, p, 0, 2)
	checkCounter(t, p, 1, 2)
	writes := p.Stats().Writes
	p.DropRel(rel)
	if p.Stats().Writes != writes {
		t.Fatal("DropRel wrote pages")
	}
	// Dirty changes were discarded; disk has version 1.
	checkCounter(t, p, 0, 1)
	checkCounter(t, p, 1, 1)
	// The other relation is untouched and still dirty.
	ob, err = p.ReadBuffer(other, smgr.MainFork, 0, ReadNormal)
	must(t, err)
	if !ob.IsDirty() {
		t.Fatal("other relation's buffer lost")
	}
	ob.Release()
	must(t, p.FlushAll())
	if p.Stats().Writes != writes+1 {
		t.Fatalf("writes %d, want %d", p.Stats().Writes, writes+1)
	}
}

// TestConcurrentStress runs many goroutines doing random read/modify
// operations on a small pool, with concurrent flushes, then verifies the
// final state after FlushAll and a crash.
func TestConcurrentStress(t *testing.T) {
	const (
		workers = 8
		nblocks = 64
	)
	ops := 3000
	if testing.Short() {
		ops = 500
	}
	var walMax, lsnGen atomic.Uint64
	walFlush := func(upTo page.LSN) error {
		for {
			cur := walMax.Load()
			if uint64(upTo) <= cur || walMax.CompareAndSwap(cur, uint64(upTo)) {
				return nil
			}
		}
	}
	// Each worker pins at most 2 buffers transiently (its page plus a
	// victim), and the background flusher one.
	fsys, _, p := setup(t, 2*workers+2, nblocks, Options{WALFlush: walFlush})
	for blk := page.BlockNumber(0); blk < nblocks; blk++ {
		b, err := p.ReadBuffer(rel, smgr.MainFork, blk, ReadZeroAndLock)
		must(t, err)
		initCounterPage(b.Page(), blk)
		b.MarkDirty()
		b.UnlockRelease()
	}
	var counts [nblocks]atomic.Uint64
	stop := make(chan struct{})
	flusherDone := make(chan struct{})
	go func() {
		defer close(flusherDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := p.FlushAll(); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			for i := 0; i < ops; i++ {
				blk := page.BlockNumber(rng.Intn(nblocks))
				b, err := p.ReadBuffer(rel, smgr.MainFork, blk, ReadNormal)
				if err != nil {
					t.Error(err)
					return
				}
				if rng.Intn(3) == 0 {
					b.Lock(LockShared)
					if gotBlk, _ := counter(b.Page()); gotBlk != blk {
						t.Errorf("buffer for blk %d holds blk %d", blk, gotBlk)
					}
					b.UnlockRelease()
					continue
				}
				b.Lock(LockExclusive)
				gotBlk, n := counter(b.Page())
				if gotBlk != blk {
					t.Errorf("buffer for blk %d holds blk %d", blk, gotBlk)
				}
				setCounter(b.Page(), n+1)
				b.Page().SetLSN(page.LSN(lsnGen.Add(1)))
				b.MarkDirty()
				b.UnlockRelease()
				counts[blk].Add(1)
				if rng.Intn(50) == 0 {
					if err := p.FlushRel(rel); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}(int64(w))
	}
	wg.Wait()
	close(stop)
	<-flusherDone
	if t.Failed() {
		return
	}
	must(t, p.FlushAll())
	for blk := page.BlockNumber(0); blk < nblocks; blk++ {
		checkCounter(t, p, blk, counts[blk].Load())
	}
	crashed := fsys.Crash(vfs.CrashOptions{Seed: 3, TornWrites: true})
	sm2 := newSmgr(t, crashed)
	p2 := New(sm2, 4, Options{})
	buf := page.Page(make([]byte, page.Size))
	for blk := page.BlockNumber(0); blk < nblocks; blk++ {
		must(t, sm2.Read(rel, smgr.MainFork, blk, buf))
		if uint64(buf.LSN()) > walMax.Load() {
			t.Fatalf("blk %d: page LSN %d beyond flushed WAL %d", blk, buf.LSN(), walMax.Load())
		}
		checkCounter(t, p2, blk, counts[blk].Load())
	}
	t.Logf("stats %+v", p.Stats())
}

func BenchmarkReadBufferHit(b *testing.B) {
	_, _, p := setup(b, 128, 64, Options{})
	for blk := page.BlockNumber(0); blk < 64; blk++ {
		read(b, p, blk, ReadNormal).Release()
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf, err := p.ReadBuffer(rel, smgr.MainFork, page.BlockNumber(i&63), ReadNormal)
		if err != nil {
			b.Fatal(err)
		}
		buf.Release()
	}
}

func BenchmarkReadBufferHitParallel(b *testing.B) {
	_, _, p := setup(b, 128, 64, Options{})
	for blk := page.BlockNumber(0); blk < 64; blk++ {
		read(b, p, blk, ReadNormal).Release()
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := rand.Int()
		for pb.Next() {
			i++
			buf, err := p.ReadBuffer(rel, smgr.MainFork, page.BlockNumber(i&63), ReadNormal)
			if err != nil {
				b.Error(err)
				return
			}
			buf.Lock(LockShared)
			buf.UnlockRelease()
		}
	})
}

func TestHintWALHook(t *testing.T) {
	var calls int
	skip := false
	hookErr := errors.New("hook failed")
	var fail bool
	_, _, p := setup(t, 4, 1, Options{HintWAL: func(b *Buffer, markDirty func()) error {
		calls++
		if b.LockMode() == 0 {
			t.Error("hook called without content lock")
		}
		if fail {
			return hookErr
		}
		if !skip {
			markDirty()
		}
		return nil
	}})
	b := read(t, p, 0, ReadNormal)
	defer b.Release()
	b.Lock(LockShared)
	defer b.Unlock()
	skip = true
	must(t, b.MarkDirtyHint())
	if calls != 1 || b.IsDirty() {
		t.Fatalf("calls %d, dirty %v: hook declined but buffer dirtied", calls, b.IsDirty())
	}
	fail = true
	if err := b.MarkDirtyHint(); !errors.Is(err, hookErr) || b.IsDirty() {
		t.Fatalf("hook error: %v, dirty %v", err, b.IsDirty())
	}
	fail, skip = false, false
	must(t, b.MarkDirtyHint())
	if calls != 3 || !b.IsDirty() {
		t.Fatalf("calls %d, dirty %v", calls, b.IsDirty())
	}
}
