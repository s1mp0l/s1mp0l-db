package fsm

import (
	"sync"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

const rel = smgr.RelFileID(16384)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t testing.TB, nbuf int) (*vfs.MemFS, *smgr.Manager, *buffer.Pool, *FSM) {
	t.Helper()
	fsys := vfs.NewMem()
	sm, err := smgr.New(fsys, "/data", smgr.Options{})
	must(t, err)
	t.Cleanup(func() { sm.Close() })
	must(t, sm.Create(rel, smgr.MainFork))
	pool := buffer.New(sm, nbuf, buffer.Options{})
	return fsys, sm, pool, Open(sm, pool, rel)
}

func search(t *testing.T, f *FSM, min int) (page.BlockNumber, bool) {
	t.Helper()
	b, ok, err := f.Search(min)
	must(t, err)
	return b, ok
}

func TestCategory(t *testing.T) {
	cases := map[int]uint8{-5: 0, 0: 0, 31: 0, 32: 1, 63: 1, 8160: 255, 8164: 255, 1 << 20: 255}
	for in, want := range cases {
		if got := Category(in); got != want {
			t.Errorf("Category(%d) = %d, want %d", in, got, want)
		}
	}
	if neededCategory(1) != 1 || neededCategory(32) != 1 || neededCategory(33) != 2 || neededCategory(0) != 0 {
		t.Error("neededCategory")
	}
}

func TestEmptyAndMissingFork(t *testing.T) {
	_, _, _, f := setup(t, 8)
	if _, ok := search(t, f, 1); ok {
		t.Fatal("search in missing fork found something")
	}
	c, err := f.Get(5)
	must(t, err)
	if c != 0 {
		t.Fatal("Get on missing fork")
	}
	// Recording zero must not create the fork.
	must(t, f.Record(3, 0))
	n, err := f.npages()
	must(t, err)
	if n != 0 {
		t.Fatalf("Record(0) created %d pages", n)
	}
	must(t, f.Truncate(0))
}

func TestRecordSearch(t *testing.T) {
	_, _, _, f := setup(t, 8)
	must(t, f.Record(0, 100))
	must(t, f.Record(1, 4000))
	must(t, f.Record(2, 500))
	if c, _ := f.Get(1); c != Category(4000) {
		t.Fatalf("Get(1) = %d", c)
	}
	f.SetSearchHint(0)
	if b, ok := search(t, f, 3000); !ok || b != 1 {
		t.Fatalf("search 3000 = %d %v", b, ok)
	}
	if _, ok := search(t, f, 5000); ok {
		t.Fatal("found block with 5000 free")
	}
	if _, ok := search(t, f, 9000); ok {
		t.Fatal("found block with 9000 free")
	}
	// Category rounding: 100 bytes = category 3 (96 bytes); asking for 97
	// needs category 4.
	must(t, f.Record(1, 0))
	must(t, f.Record(2, 0))
	f.SetSearchHint(0)
	if b, ok := search(t, f, 96); !ok || b != 0 {
		t.Fatalf("search 96 = %d %v", b, ok)
	}
	if _, ok := search(t, f, 97); ok {
		t.Fatal("search 97 should fail (conservative rounding)")
	}
}

func TestSpread(t *testing.T) {
	_, _, _, f := setup(t, 8)
	for b := page.BlockNumber(0); b < 10; b++ {
		must(t, f.Record(b, 8000))
	}
	seen := map[page.BlockNumber]bool{}
	for i := 0; i < 10; i++ {
		b, ok := search(t, f, 100)
		if !ok {
			t.Fatal("not found")
		}
		seen[b] = true
	}
	if len(seen) != 10 {
		t.Fatalf("10 searches returned only %d distinct blocks", len(seen))
	}
	// Wrap-around: the 11th search starts over.
	if _, ok := search(t, f, 100); !ok {
		t.Fatal("no wrap-around")
	}
}

func TestMultiplePagesAndWrap(t *testing.T) {
	_, sm, _, f := setup(t, 8)
	far := page.BlockNumber(2*SlotsPerPage + 17)
	must(t, f.Record(far, 1000))
	n, err := sm.NBlocks(rel, smgr.FSMFork)
	must(t, err)
	if n != 3 {
		t.Fatalf("FSM has %d pages, want 3", n)
	}
	must(t, f.Record(5, 1000))
	f.SetSearchHint(SlotsPerPage + 3)
	if b, ok := search(t, f, 900); !ok || b != far {
		t.Fatalf("search = %d %v, want %d", b, ok, far)
	}
	if b, ok := search(t, f, 900); !ok || b != 5 {
		t.Fatalf("search after wrap = %d %v, want 5", b, ok)
	}
	// Hint in the middle of page 0 after block 5: wraps within page 0.
	f.SetSearchHint(10)
	must(t, f.Record(far, 0))
	if b, ok := search(t, f, 900); !ok || b != 5 {
		t.Fatalf("search wrapping within start page = %d %v", b, ok)
	}
	// Hint beyond the FSM.
	f.SetSearchHint(page.BlockNumber(100 * SlotsPerPage))
	if b, ok := search(t, f, 900); !ok || b != 5 {
		t.Fatalf("search with hint past end = %d %v", b, ok)
	}
}

func TestMaxHintLowered(t *testing.T) {
	_, _, pool, f := setup(t, 8)
	must(t, f.Record(7, 8000))
	must(t, f.Record(7, 0))
	buf, err := pool.ReadBuffer(rel, smgr.FSMFork, 0, buffer.ReadNormal)
	must(t, err)
	buf.Lock(buffer.LockShared)
	hint := buf.Page().Special()[0]
	buf.UnlockRelease()
	if hint != 250 {
		t.Fatalf("max hint %d, want 250", hint)
	}
	if _, ok := search(t, f, 100); ok {
		t.Fatal("found")
	}
	buf, err = pool.ReadBuffer(rel, smgr.FSMFork, 0, buffer.ReadNormal)
	must(t, err)
	buf.Lock(buffer.LockShared)
	hint = buf.Page().Special()[0]
	buf.UnlockRelease()
	if hint != 0 {
		t.Fatalf("max hint not lowered: %d", hint)
	}
}

func TestCorruptPageReadsAsZero(t *testing.T) {
	fsys, sm, pool, f := setup(t, 8)
	must(t, f.Record(3, 4000))
	must(t, pool.FlushAll())
	// Overwrite the FSM page on disk with garbage through a fresh stack.
	sm2, err := smgr.New(fsys, "/data", smgr.Options{})
	must(t, err)
	defer sm2.Close()
	junk := make([]byte, page.Size)
	for i := range junk {
		junk[i] = byte(i*7 + 1)
	}
	must(t, sm2.Write(rel, smgr.FSMFork, 0, junk))
	pool2 := buffer.New(sm2, 8, buffer.Options{})
	f2 := Open(sm2, pool2, rel)
	if _, ok, err := f2.Search(10); err != nil || ok {
		t.Fatalf("search on corrupt page: %v %v", ok, err)
	}
	if c, err := f2.Get(3); err != nil || c != 0 {
		t.Fatalf("Get on corrupt page: %d %v", c, err)
	}
	// Record re-initializes the page.
	must(t, f2.Record(3, 4000))
	if b, ok, err := f2.Search(10); err != nil || !ok || b != 3 {
		t.Fatalf("after re-init: %d %v %v", b, ok, err)
	}
	_ = sm
}

func TestTruncate(t *testing.T) {
	_, sm, _, f := setup(t, 8)
	for _, b := range []page.BlockNumber{1, 10, 20, SlotsPerPage + 1, 2*SlotsPerPage + 1} {
		must(t, f.Record(b, 5000))
	}
	must(t, f.Truncate(15))
	n, err := sm.NBlocks(rel, smgr.FSMFork)
	must(t, err)
	if n != 1 {
		t.Fatalf("FSM pages after truncate: %d", n)
	}
	for b, want := range map[page.BlockNumber]uint8{1: Category(5000), 10: Category(5000), 20: 0, SlotsPerPage + 1: 0} {
		if c, _ := f.Get(b); c != want {
			t.Errorf("Get(%d) = %d, want %d", b, c, want)
		}
	}
	must(t, f.Truncate(0))
	n, _ = sm.NBlocks(rel, smgr.FSMFork)
	if n != 0 {
		t.Fatalf("FSM pages after truncate(0): %d", n)
	}
	if _, ok := search(t, f, 1); ok {
		t.Fatal("found after truncate(0)")
	}
	// Grows again.
	must(t, f.Record(SlotsPerPage, 300))
	if b, ok := search(t, f, 1); !ok || b != SlotsPerPage {
		t.Fatalf("after regrow: %d %v", b, ok)
	}
}

func TestConcurrent(t *testing.T) {
	_, _, _, f := setup(t, 4)
	var wg sync.WaitGroup
	const workers = 8
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				b := page.BlockNumber((i*workers + w) % (2*SlotsPerPage + 100))
				if err := f.Record(b, (i*37)%8000); err != nil {
					t.Error(err)
					return
				}
				if _, _, err := f.Search(i % 8000); err != nil {
					t.Error(err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}
