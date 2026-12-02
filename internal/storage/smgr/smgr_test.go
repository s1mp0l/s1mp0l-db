package smgr

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

const dir = "/data/base"

// pg returns a page whose contents identify (rel, blk, version).
func pg(rel RelFileID, blk page.BlockNumber, version uint32) []byte {
	b := make([]byte, page.Size)
	for i := 0; i+12 <= len(b); i += 12 {
		binary.LittleEndian.PutUint32(b[i:], uint32(rel))
		binary.LittleEndian.PutUint32(b[i+4:], uint32(blk))
		binary.LittleEndian.PutUint32(b[i+8:], version)
	}
	return b
}

func newMgr(t *testing.T, fsys vfs.FS, segBlocks uint32) *Manager {
	t.Helper()
	m, err := New(fsys, dir, Options{SegmentBlocks: segBlocks})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func nblocks(t *testing.T, m *Manager, rel RelFileID, fork Fork) page.BlockNumber {
	t.Helper()
	n, err := m.NBlocks(rel, fork)
	must(t, err)
	return n
}

func checkBlock(t *testing.T, m *Manager, rel RelFileID, fork Fork, blk page.BlockNumber, want []byte) {
	t.Helper()
	buf := make([]byte, page.Size)
	if err := m.Read(rel, fork, blk, buf); err != nil {
		t.Fatalf("read blk %d: %v", blk, err)
	}
	if !bytes.Equal(buf, want) {
		t.Fatalf("blk %d: contents mismatch", blk)
	}
}

func listDir(t *testing.T, fsys vfs.FS) []string {
	t.Helper()
	names, err := fsys.List(dir)
	must(t, err)
	return names
}

func TestSegNames(t *testing.T) {
	cases := []struct {
		k    segKey
		name string
	}{
		{segKey{relFork{16384, MainFork}, 0}, "16384"},
		{segKey{relFork{16384, FSMFork}, 0}, "16384_fsm"},
		{segKey{relFork{16384, VMFork}, 0}, "16384_vm"},
		{segKey{relFork{7, MainFork}, 3}, "7.3"},
		{segKey{relFork{7, VMFork}, 12}, "7_vm.12"},
	}
	for _, c := range cases {
		if got := segName(c.k); got != c.name {
			t.Errorf("segName(%v) = %q, want %q", c.k, got, c.name)
		}
		if got, ok := parseSegName(c.name); !ok || got != c.k {
			t.Errorf("parseSegName(%q) = %v, %v", c.name, got, ok)
		}
	}
	for _, bad := range []string{"x", "7.0", "7.01", "07", "7_foo", "7.", "7_fsm.a", "-1"} {
		if k, ok := parseSegName(bad); ok {
			t.Errorf("parseSegName(%q) = %v, want failure", bad, k)
		}
	}
}

func TestCreateExistsUnlink(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 4)
	must(t, m.Create(1, MainFork))
	if err := m.Create(1, MainFork); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second Create: %v, want ErrExist", err)
	}
	must(t, m.CreateIfNotExists(1, MainFork))
	must(t, m.CreateIfNotExists(1, FSMFork))
	for _, c := range []struct {
		fork Fork
		want bool
	}{{MainFork, true}, {FSMFork, true}, {VMFork, false}} {
		ok, err := m.Exists(1, c.fork)
		must(t, err)
		if ok != c.want {
			t.Errorf("Exists(1, %s) = %v", c.fork, ok)
		}
	}
	if n := nblocks(t, m, 1, MainFork); n != 0 {
		t.Fatalf("NBlocks of new fork = %d", n)
	}
	if _, err := m.NBlocks(1, VMFork); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("NBlocks of missing fork: %v", err)
	}
	if err := m.Read(1, VMFork, 0, make([]byte, page.Size)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Read of missing fork: %v", err)
	}
	if err := m.Create(1, Fork(9)); err == nil {
		t.Fatal("Create with invalid fork succeeded")
	}

	// Several segments in two forks, plus an unrelated relation sharing a
	// name prefix.
	for b := page.BlockNumber(0); b < 10; b++ {
		must(t, m.Extend(1, MainFork, b, pg(1, b, 0)))
	}
	must(t, m.Extend(1, FSMFork, 5, pg(1, 5, 0)))
	must(t, m.Create(11, MainFork))
	must(t, m.Extend(11, MainFork, 0, pg(11, 0, 0)))
	want := []string{"1", "1.1", "1.2", "11", "1_fsm", "1_fsm.1"}
	if got := listDir(t, fsys); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	must(t, m.SyncAll())

	must(t, m.Unlink(1))
	if got := listDir(t, fsys); !slices.Equal(got, []string{"11"}) {
		t.Fatalf("after Unlink files = %v", got)
	}
	if ok, _ := m.Exists(1, MainFork); ok {
		t.Fatal("unlinked fork still exists")
	}
	must(t, m.Unlink(1)) // idempotent
	checkBlock(t, m, 11, MainFork, 0, pg(11, 0, 0))

	// Unlink is durable.
	c := fsys.Crash(vfs.CrashOptions{})
	if got, _ := c.List(dir); !slices.Equal(got, []string{"11"}) {
		t.Fatalf("after crash files = %v", got)
	}
	must(t, m.SyncAll())
}

func TestReadWriteExtendAcrossSegments(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 3)
	must(t, m.Create(5, MainFork))
	for b := page.BlockNumber(0); b < 8; b++ {
		must(t, m.Extend(5, MainFork, b, pg(5, b, 0)))
		if n := nblocks(t, m, 5, MainFork); n != b+1 {
			t.Fatalf("NBlocks = %d, want %d", n, b+1)
		}
	}
	if got := listDir(t, fsys); !slices.Equal(got, []string{"5", "5.1", "5.2"}) {
		t.Fatalf("files = %v", got)
	}
	for b := page.BlockNumber(0); b < 8; b++ {
		checkBlock(t, m, 5, MainFork, b, pg(5, b, 0))
	}
	// Overwrite blocks on both sides of segment boundaries.
	for _, b := range []page.BlockNumber{2, 3, 5, 6, 7} {
		must(t, m.Write(5, MainFork, b, pg(5, b, 1)))
	}
	for b := page.BlockNumber(0); b < 8; b++ {
		v := uint32(0)
		if slices.Contains([]page.BlockNumber{2, 3, 5, 6, 7}, b) {
			v = 1
		}
		checkBlock(t, m, 5, MainFork, b, pg(5, b, v))
	}

	buf := make([]byte, page.Size)
	for _, b := range []page.BlockNumber{8, 9, 100, page.InvalidBlockNumber - 1} {
		if err := m.Read(5, MainFork, b, buf); !errors.Is(err, ErrBlockOutOfRange) {
			t.Errorf("Read(%d): %v, want ErrBlockOutOfRange", b, err)
		}
		if err := m.Write(5, MainFork, b, buf); !errors.Is(err, ErrBlockOutOfRange) {
			t.Errorf("Write(%d): %v, want ErrBlockOutOfRange", b, err)
		}
	}
	if err := m.Read(5, MainFork, 0, buf[:100]); err == nil {
		t.Error("Read with short buffer succeeded")
	}
	if err := m.Extend(5, MainFork, 3, buf); err == nil {
		t.Error("Extend of existing block succeeded")
	}
	if err := m.Extend(5, MainFork, page.InvalidBlockNumber, buf); err == nil {
		t.Error("Extend to InvalidBlockNumber succeeded")
	}

	// Extending past the end zero-fills the gap, across a segment boundary.
	must(t, m.Extend(5, MainFork, 11, pg(5, 11, 0)))
	if n := nblocks(t, m, 5, MainFork); n != 12 {
		t.Fatalf("NBlocks after gap extend = %d", n)
	}
	zero := make([]byte, page.Size)
	for b := page.BlockNumber(8); b < 11; b++ {
		checkBlock(t, m, 5, MainFork, b, zero)
	}
	checkBlock(t, m, 5, MainFork, 11, pg(5, 11, 0))
	if got := listDir(t, fsys); !slices.Equal(got, []string{"5", "5.1", "5.2", "5.3"}) {
		t.Fatalf("files = %v", got)
	}
}

func TestTruncate(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 3)
	must(t, m.Create(5, MainFork))
	for b := page.BlockNumber(0); b < 10; b++ {
		must(t, m.Extend(5, MainFork, b, pg(5, b, 0)))
	}
	must(t, m.SyncAll())
	if err := m.Truncate(5, MainFork, 11); !errors.Is(err, ErrBlockOutOfRange) {
		t.Fatalf("Truncate beyond end: %v", err)
	}
	steps := []struct {
		n     page.BlockNumber
		files []string
	}{
		{10, []string{"5", "5.1", "5.2", "5.3"}},
		{7, []string{"5", "5.1", "5.2"}},
		{6, []string{"5", "5.1"}}, // exactly at a segment boundary
		{4, []string{"5", "5.1"}},
		{3, []string{"5"}},
		{0, []string{"5"}},
	}
	for _, s := range steps {
		must(t, m.Truncate(5, MainFork, s.n))
		if n := nblocks(t, m, 5, MainFork); n != s.n {
			t.Fatalf("after Truncate(%d) NBlocks = %d", s.n, n)
		}
		if got := listDir(t, fsys); !slices.Equal(got, s.files) {
			t.Fatalf("after Truncate(%d) files = %v, want %v", s.n, got, s.files)
		}
		for b := page.BlockNumber(0); b < s.n; b++ {
			checkBlock(t, m, 5, MainFork, b, pg(5, b, 0))
		}
		if err := m.Read(5, MainFork, s.n, make([]byte, page.Size)); !errors.Is(err, ErrBlockOutOfRange) {
			t.Fatalf("Read past truncated end: %v", err)
		}
		// Truncation is durable on return.
		c := fsys.Crash(vfs.CrashOptions{})
		m2, err := New(c, dir, Options{SegmentBlocks: 3})
		must(t, err)
		if n := nblocks(t, m2, 5, MainFork); n != s.n {
			t.Fatalf("after crash NBlocks = %d, want %d", n, s.n)
		}
		m2.Close()
	}
	// Re-extending after truncation works and does not see stale data.
	for b := page.BlockNumber(0); b < 5; b++ {
		must(t, m.Extend(5, MainFork, b, pg(5, b, 2)))
	}
	for b := page.BlockNumber(0); b < 5; b++ {
		checkBlock(t, m, 5, MainFork, b, pg(5, b, 2))
	}
}

func TestTrailingPartialBlock(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 4)
	must(t, m.Create(9, MainFork))
	for b := page.BlockNumber(0); b < 5; b++ {
		must(t, m.Extend(9, MainFork, b, pg(9, b, 0)))
	}
	// Simulate a torn extension of block 5 (segment 1, offset 1 block).
	f, err := fsys.OpenFile(filepath.Join(dir, "9.1"), os.O_RDWR, 0)
	must(t, err)
	_, err = f.WriteAt(bytes.Repeat([]byte{0xAB}, 1000), page.Size)
	must(t, err)
	must(t, f.Close())

	if n := nblocks(t, m, 9, MainFork); n != 5 {
		t.Fatalf("NBlocks with partial block = %d, want 5", n)
	}
	buf := make([]byte, page.Size)
	if err := m.Read(9, MainFork, 5, buf); !errors.Is(err, ErrBlockOutOfRange) {
		t.Fatalf("Read of partial block: %v", err)
	}
	if err := m.Write(9, MainFork, 5, buf); !errors.Is(err, ErrBlockOutOfRange) {
		t.Fatalf("Write of partial block: %v", err)
	}
	// The next Extend overwrites the partial block.
	must(t, m.Extend(9, MainFork, 5, pg(9, 5, 0)))
	checkBlock(t, m, 9, MainFork, 5, pg(9, 5, 0))
	if n := nblocks(t, m, 9, MainFork); n != 6 {
		t.Fatalf("NBlocks = %d, want 6", n)
	}

	// Truncate to the current size discards a partial tail.
	f, err = fsys.OpenFile(filepath.Join(dir, "9.1"), os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	_, err = f.WriteAt([]byte{1, 2, 3}, 2*page.Size)
	must(t, err)
	must(t, m.Truncate(9, MainFork, 6))
	if size, _ := f.Size(); size != 2*page.Size {
		t.Fatalf("segment size after Truncate = %d", size)
	}
}

func TestCrashDurability(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 2)
	must(t, m.Create(1, MainFork))
	must(t, m.Create(2, MainFork))
	for b := page.BlockNumber(0); b < 3; b++ {
		must(t, m.Extend(1, MainFork, b, pg(1, b, 0)))
		must(t, m.Extend(2, MainFork, b, pg(2, b, 0)))
	}
	must(t, m.Sync(1, MainFork)) // only rel 1 synced
	must(t, m.Write(1, MainFork, 0, pg(1, 0, 1)))
	must(t, m.Extend(1, MainFork, 3, pg(1, 3, 0))) // unsynced

	for seed := int64(0); seed < 5; seed++ {
		c := fsys.Crash(vfs.CrashOptions{Seed: seed})
		m2, err := New(c, dir, Options{SegmentBlocks: 2})
		must(t, err)
		// Rel 1: synced state survives, later changes lost.
		if n := nblocks(t, m2, 1, MainFork); n != 3 {
			t.Fatalf("rel 1 NBlocks after crash = %d, want 3", n)
		}
		for b := page.BlockNumber(0); b < 3; b++ {
			checkBlock(t, m2, 1, MainFork, b, pg(1, b, 0))
		}
		// Rel 2: created durably but its data was never synced.
		if ok, _ := m2.Exists(2, MainFork); !ok {
			t.Fatal("rel 2 lost after crash")
		}
		if n := nblocks(t, m2, 2, MainFork); n != 0 {
			t.Fatalf("rel 2 NBlocks after crash = %d, want 0", n)
		}
		m2.Close()
	}

	// After SyncAll, everything survives.
	must(t, m.SyncAll())
	c := fsys.Crash(vfs.CrashOptions{})
	m2, err := New(c, dir, Options{SegmentBlocks: 2})
	must(t, err)
	defer m2.Close()
	checkBlock(t, m2, 1, MainFork, 0, pg(1, 0, 1))
	checkBlock(t, m2, 1, MainFork, 3, pg(1, 3, 0))
	for b := page.BlockNumber(0); b < 3; b++ {
		checkBlock(t, m2, 2, MainFork, b, pg(2, b, 0))
	}
}

func TestCrashTornExtension(t *testing.T) {
	// With torn writes, an unsynced extension may leave a partial block;
	// NBlocks must ignore it and Extend must reuse the slot.
	for seed := int64(0); seed < 20; seed++ {
		fsys := vfs.NewMem()
		m := newMgr(t, fsys, 4)
		must(t, m.Create(1, MainFork))
		must(t, m.Extend(1, MainFork, 0, pg(1, 0, 0)))
		must(t, m.SyncAll())
		must(t, m.Extend(1, MainFork, 1, pg(1, 1, 0)))
		c := fsys.Crash(vfs.CrashOptions{Seed: seed, TornWrites: true})
		m2, err := New(c, dir, Options{SegmentBlocks: 4})
		must(t, err)
		n := nblocks(t, m2, 1, MainFork)
		if n != 1 && n != 2 {
			t.Fatalf("seed %d: NBlocks = %d", seed, n)
		}
		if n == 1 {
			must(t, m2.Extend(1, MainFork, 1, pg(1, 1, 7)))
			checkBlock(t, m2, 1, MainFork, 1, pg(1, 1, 7))
		}
		checkBlock(t, m2, 1, MainFork, 0, pg(1, 0, 0))
		m2.Close()
	}
}

func TestCreateDurableOnlyAfterReturn(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 4)

	// The directory sync fails: Create reports an error and the file does
	// not survive a crash.
	fsys.SetFaultHook(vfs.FailAfter(0, vfs.OpSyncDir))
	if err := m.Create(1, MainFork); !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("Create with failing SyncDir: %v", err)
	}
	c := fsys.Crash(vfs.CrashOptions{})
	if ok, _ := c.Exists(filepath.Join(dir, "1")); ok {
		t.Fatal("file survived crash although Create failed")
	}
	fsys.SetFaultHook(nil)

	// A pending directory sync is retried by SyncAll.
	must(t, m.SyncAll())
	c = fsys.Crash(vfs.CrashOptions{})
	if ok, _ := c.Exists(filepath.Join(dir, "1")); !ok {
		t.Fatal("file lost after SyncAll")
	}

	// A successful Create is durable as soon as it returns.
	must(t, m.Create(2, VMFork))
	c = fsys.Crash(vfs.CrashOptions{})
	m2, err := New(c, dir, Options{SegmentBlocks: 4})
	must(t, err)
	defer m2.Close()
	if ok, _ := m2.Exists(2, VMFork); !ok {
		t.Fatal("created fork lost in crash")
	}
}

func TestNewSegmentDurable(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 2)
	must(t, m.Create(1, MainFork))
	for b := page.BlockNumber(0); b < 5; b++ {
		must(t, m.Extend(1, MainFork, b, pg(1, b, 0)))
	}
	must(t, m.Sync(1, MainFork))
	c := fsys.Crash(vfs.CrashOptions{})
	m2, err := New(c, dir, Options{SegmentBlocks: 2})
	must(t, err)
	defer m2.Close()
	if n := nblocks(t, m2, 1, MainFork); n != 5 {
		t.Fatalf("NBlocks after crash = %d", n)
	}
	checkBlock(t, m2, 1, MainFork, 4, pg(1, 4, 0))
}

func TestSyncFault(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 2)
	must(t, m.Create(1, MainFork))
	must(t, m.Create(2, MainFork))
	for b := page.BlockNumber(0); b < 3; b++ {
		must(t, m.Extend(1, MainFork, b, pg(1, b, 0)))
		must(t, m.Extend(2, MainFork, b, pg(2, b, 0)))
	}

	// Fail every fsync of rel 1's second segment.
	bad := filepath.Join(dir, "1.1")
	fsys.SetFaultHook(func(op vfs.Op, name string) error {
		if op == vfs.OpSync && name == bad {
			return vfs.ErrInjected
		}
		return nil
	})
	if err := m.Sync(1, MainFork); !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("Sync: %v, want injected fault", err)
	}
	if err := m.SyncAll(); !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("SyncAll: %v, want injected fault", err)
	}
	// Everything except the failing file was synced.
	c := fsys.Crash(vfs.CrashOptions{})
	m2, err := New(c, dir, Options{SegmentBlocks: 2})
	must(t, err)
	if n := nblocks(t, m2, 2, MainFork); n != 3 {
		t.Fatalf("rel 2 NBlocks after crash = %d", n)
	}
	if n := nblocks(t, m2, 1, MainFork); n != 2 {
		t.Fatalf("rel 1 NBlocks after crash = %d, want 2", n)
	}
	m2.Close()

	// The failed file stays dirty and a later SyncAll retries it.
	fsys.SetFaultHook(nil)
	m.mu.Lock()
	ndirty := len(m.dirty)
	m.mu.Unlock()
	if ndirty != 1 {
		t.Fatalf("dirty files = %d, want 1", ndirty)
	}
	must(t, m.SyncAll())
	c = fsys.Crash(vfs.CrashOptions{})
	m2, err = New(c, dir, Options{SegmentBlocks: 2})
	must(t, err)
	defer m2.Close()
	checkBlock(t, m2, 1, MainFork, 2, pg(1, 2, 0))
	must(t, m.SyncAll()) // nothing left to do
}

func TestIOFaultsPropagate(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 2)
	must(t, m.Create(1, MainFork))
	must(t, m.Extend(1, MainFork, 0, pg(1, 0, 0)))
	buf := make([]byte, page.Size)
	for _, op := range []vfs.Op{vfs.OpRead, vfs.OpWrite, vfs.OpSize, vfs.OpOpen, vfs.OpRemove, vfs.OpTruncate} {
		fsys.SetFaultHook(vfs.FailAfter(0, op))
		var err error
		switch op {
		case vfs.OpRead:
			err = m.Read(1, MainFork, 0, buf)
		case vfs.OpWrite:
			err = m.Write(1, MainFork, 0, buf)
		case vfs.OpSize:
			_, err = m.NBlocks(1, MainFork)
		case vfs.OpOpen:
			err = m.Extend(1, MainFork, 2, buf) // needs a new segment
		case vfs.OpTruncate:
			err = m.Truncate(1, MainFork, 0)
		case vfs.OpRemove:
			err = m.Unlink(1)
		}
		if !errors.Is(err, vfs.ErrInjected) {
			t.Errorf("%s fault: got %v", op, err)
		}
		fsys.SetFaultHook(nil)
	}
}

func TestClosed(t *testing.T) {
	m, err := New(vfs.NewMem(), dir, Options{})
	must(t, err)
	must(t, m.Create(1, MainFork))
	must(t, m.Close())
	must(t, m.Close())
	if err := m.Read(1, MainFork, 0, make([]byte, page.Size)); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read after Close: %v", err)
	}
	if err := m.SyncAll(); !errors.Is(err, ErrClosed) {
		t.Fatalf("SyncAll after Close: %v", err)
	}
}

func TestConcurrentExtendRead(t *testing.T) {
	fsys := vfs.NewMem()
	m := newMgr(t, fsys, 5)
	const (
		rels      = 3
		writers   = 4
		perWriter = 25
	)
	for r := RelFileID(1); r <= rels; r++ {
		must(t, m.Create(r, MainFork))
	}
	var wg sync.WaitGroup
	errc := make(chan error, 100)
	// Writers extend by "NBlocks then Extend", retrying on conflict; the
	// stored page records which block it was written as.
	for r := RelFileID(1); r <= rels; r++ {
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for done := 0; done < perWriter; {
					n, err := m.NBlocks(r, MainFork)
					if err != nil {
						errc <- err
						return
					}
					if err := m.Extend(r, MainFork, n, pg(r, n, 0)); err != nil {
						continue // lost the race; another writer took block n
					}
					done++
				}
			}()
		}
	}
	// Readers read blocks below a previously observed NBlocks and verify.
	stop := make(chan struct{})
	var rwg sync.WaitGroup
	for i := 0; i < 4; i++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			buf := make([]byte, page.Size)
			for {
				select {
				case <-stop:
					return
				default:
				}
				for r := RelFileID(1); r <= rels; r++ {
					n, err := m.NBlocks(r, MainFork)
					if err != nil {
						errc <- err
						return
					}
					if n == 0 {
						continue
					}
					// Block n-1 may still be being written; read older ones.
					for b := page.BlockNumber(0); b+1 < n; b += 3 {
						if err := m.Read(r, MainFork, b, buf); err != nil {
							errc <- err
							return
						}
						if !bytes.Equal(buf, pg(r, b, 0)) {
							errc <- errors.New("read wrong contents")
							return
						}
					}
				}
			}
		}()
	}
	// Concurrent SyncAll calls (checkpoints).
	rwg.Add(1)
	go func() {
		defer rwg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := m.SyncAll(); err != nil {
				errc <- err
				return
			}
		}
	}()
	wg.Wait()
	close(stop)
	rwg.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}
	for r := RelFileID(1); r <= rels; r++ {
		if n := nblocks(t, m, r, MainFork); n != writers*perWriter {
			t.Fatalf("rel %d NBlocks = %d, want %d", r, n, writers*perWriter)
		}
		for b := page.BlockNumber(0); b < writers*perWriter; b++ {
			checkBlock(t, m, r, MainFork, b, pg(r, b, 0))
		}
	}
	must(t, m.SyncAll())
	c := fsys.Crash(vfs.CrashOptions{})
	m2, err := New(c, dir, Options{SegmentBlocks: 5})
	must(t, err)
	defer m2.Close()
	for r := RelFileID(1); r <= rels; r++ {
		if n := nblocks(t, m2, r, MainFork); n != writers*perWriter {
			t.Fatalf("after crash rel %d NBlocks = %d", r, n)
		}
	}
}

func TestOSSmoke(t *testing.T) {
	d := filepath.Join(t.TempDir(), "base")
	m, err := New(vfs.NewOS(), d, Options{SegmentBlocks: 2})
	must(t, err)
	defer m.Close()
	must(t, m.Create(42, MainFork))
	must(t, m.Create(42, FSMFork))
	for b := page.BlockNumber(0); b < 5; b++ {
		must(t, m.Extend(42, MainFork, b, pg(42, b, 0)))
	}
	must(t, m.Write(42, MainFork, 3, pg(42, 3, 1)))
	must(t, m.SyncAll())
	if n := nblocks(t, m, 42, MainFork); n != 5 {
		t.Fatalf("NBlocks = %d", n)
	}
	checkBlock(t, m, 42, MainFork, 3, pg(42, 3, 1))
	checkBlock(t, m, 42, MainFork, 4, pg(42, 4, 0))
	names, err := vfs.NewOS().List(d)
	must(t, err)
	if want := []string{"42", "42.1", "42.2", "42_fsm"}; !slices.Equal(names, want) {
		t.Fatalf("files = %v, want %v", names, want)
	}
	must(t, m.Truncate(42, MainFork, 1))
	must(t, m.Unlink(42))
	names, err = vfs.NewOS().List(d)
	must(t, err)
	if len(names) != 0 {
		t.Fatalf("files after Unlink = %v", names)
	}
}
