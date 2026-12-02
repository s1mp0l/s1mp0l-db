package vfs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sync"
	"testing"
)

// readFile returns the contents of name in fsys, failing the test on error.
func readFile(t *testing.T, fsys FS, name string) []byte {
	t.Helper()
	f := mustOpen(t, fsys, name, os.O_RDONLY)
	return readAll(t, f)
}

func exists(t *testing.T, fsys FS, name string) bool {
	t.Helper()
	ok, err := fsys.Exists(name)
	if err != nil {
		t.Fatalf("Exists(%q): %v", name, err)
	}
	return ok
}

// writeFile creates name with data, optionally syncing data and parent dir.
func writeFile(t *testing.T, m *MemFS, name string, data []byte, syncFile, syncDir bool) File {
	t.Helper()
	f := mustOpen(t, m, name, rw)
	mustWrite(t, f, data, 0)
	if syncFile {
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
	}
	if syncDir {
		if err := m.SyncDir("/"); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestMemPaths(t *testing.T) {
	m := NewMem()
	for _, root := range []string{"/", ".", ""} {
		if !exists(t, m, root) {
			t.Errorf("root %q does not exist", root)
		}
	}
	if err := m.MkdirAll("/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	f := mustOpen(t, m, "a/b/../b/./f", rw)
	mustWrite(t, f, []byte("x"), 0)
	if got := readFile(t, m, "/a/b/f"); string(got) != "x" {
		t.Errorf("cleaned path contents = %q", got)
	}
	if names, _ := m.List("/a/b/"); !slices.Equal(names, []string{"f"}) {
		t.Errorf("List = %v", names)
	}
	if _, err := m.OpenFile("/a", rw, 0); err == nil {
		t.Error("opening a directory as a file succeeded")
	}
	if err := m.Remove("/"); err == nil {
		t.Error("removing root succeeded")
	}
	if err := m.Rename("/a", "/a/b/c"); err == nil {
		t.Error("renaming a directory into itself succeeded")
	}
}

func TestMemOpenAfterRemoveStillUsable(t *testing.T) {
	m := NewMem()
	f := writeFile(t, m, "/f", []byte("abc"), false, false)
	if err := m.Remove("/f"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, f, []byte("d"), 3)
	if got := readAll(t, f); string(got) != "abcd" {
		t.Errorf("unlinked file contents = %q", got)
	}
}

func TestCrashUnsyncedDataLost(t *testing.T) {
	m := NewMem()
	f := writeFile(t, m, "/f", []byte("durable"), true, true)
	mustWrite(t, f, []byte("VOLATILE!"), 0)
	if err := f.Truncate(100); err != nil {
		t.Fatal(err)
	}
	c := m.Crash(CrashOptions{Seed: 1})
	if got := readFile(t, c, "/f"); string(got) != "durable" {
		t.Errorf("after crash = %q, want %q", got, "durable")
	}
	// The original FS is unaffected.
	if got := readFile(t, m, "/f"); len(got) != 100 || string(got[:9]) != "VOLATILE!" {
		t.Errorf("original modified by Crash: %q", got)
	}
}

func TestCrashSyncedDataKept(t *testing.T) {
	m := NewMem()
	f := writeFile(t, m, "/f", []byte("one"), true, true)
	mustWrite(t, f, []byte("two-two"), 0)
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(3); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	c := m.Crash(CrashOptions{Seed: 1, TornWrites: true})
	if got := readFile(t, c, "/f"); string(got) != "two" {
		t.Errorf("after crash = %q, want %q", got, "two")
	}
	// The crashed FS is fully usable and itself crashable.
	g := mustOpen(t, c, "/f", os.O_RDWR)
	mustWrite(t, g, []byte("x"), 0)
	if got := readFile(t, c.Crash(CrashOptions{}), "/f"); string(got) != "two" {
		t.Errorf("second crash = %q", got)
	}
}

func TestCrashCreateNeedsSyncDir(t *testing.T) {
	m := NewMem()
	writeFile(t, m, "/f", []byte("data"), true, false)
	if exists(t, m.Crash(CrashOptions{}), "/f") {
		t.Error("file created without SyncDir survived crash")
	}
	if err := m.SyncDir("/"); err != nil {
		t.Fatal(err)
	}
	c := m.Crash(CrashOptions{})
	if got := readFile(t, c, "/f"); string(got) != "data" {
		t.Errorf("after SyncDir+crash = %q", got)
	}
}

func TestCrashSyncDirWithoutFileSync(t *testing.T) {
	m := NewMem()
	writeFile(t, m, "/f", []byte("data"), false, true)
	c := m.Crash(CrashOptions{})
	if !exists(t, c, "/f") {
		t.Fatal("entry lost despite SyncDir")
	}
	if got := readFile(t, c, "/f"); len(got) != 0 {
		t.Errorf("unsynced data survived: %q", got)
	}
}

func TestCrashNestedDirs(t *testing.T) {
	m := NewMem()
	if err := m.MkdirAll("/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	f := mustOpen(t, m, "/a/b/f", rw)
	mustWrite(t, f, []byte("x"), 0)
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := m.SyncDir("/a/b"); err != nil {
		t.Fatal(err)
	}
	// /a is not durable in /, so nothing below it survives.
	if exists(t, m.Crash(CrashOptions{}), "/a") {
		t.Error("/a survived without SyncDir(/)")
	}
	if err := m.SyncDir("/"); err != nil {
		t.Fatal(err)
	}
	// /a survives but /a/b is not durable in /a.
	c := m.Crash(CrashOptions{})
	if !exists(t, c, "/a") || exists(t, c, "/a/b") {
		t.Error("expected /a without /a/b")
	}
	if err := m.SyncDir("/a"); err != nil {
		t.Fatal(err)
	}
	c = m.Crash(CrashOptions{})
	if got := readFile(t, c, "/a/b/f"); string(got) != "x" {
		t.Errorf("/a/b/f = %q", got)
	}
}

func TestCrashRemoveNeedsSyncDir(t *testing.T) {
	m := NewMem()
	writeFile(t, m, "/f", []byte("data"), true, true)
	if err := m.Remove("/f"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, m.Crash(CrashOptions{}), "/f"); string(got) != "data" {
		t.Errorf("unsynced remove: file = %q", got)
	}
	if err := m.SyncDir("/"); err != nil {
		t.Fatal(err)
	}
	if exists(t, m.Crash(CrashOptions{}), "/f") {
		t.Error("removed file survived after SyncDir")
	}
}

func TestCrashRenameDurability(t *testing.T) {
	m := NewMem()
	writeFile(t, m, "/old", []byte("new contents"), true, false)
	writeFile(t, m, "/target", []byte("old contents"), true, true)

	// Classic atomic replace: write temp, fsync, rename over target.
	if err := m.Rename("/old", "/target"); err != nil {
		t.Fatal(err)
	}
	c := m.Crash(CrashOptions{})
	if got := readFile(t, c, "/target"); string(got) != "old contents" {
		t.Errorf("before SyncDir: target = %q", got)
	}
	if !exists(t, c, "/old") {
		t.Error("before SyncDir: temp file lost")
	}
	if err := m.SyncDir("/"); err != nil {
		t.Fatal(err)
	}
	c = m.Crash(CrashOptions{})
	if got := readFile(t, c, "/target"); string(got) != "new contents" {
		t.Errorf("after SyncDir: target = %q", got)
	}
	if exists(t, c, "/old") {
		t.Error("after SyncDir: old name survived")
	}
}

func TestCrashRenameAcrossDirs(t *testing.T) {
	m := NewMem()
	for _, d := range []string{"/a", "/b"} {
		if err := m.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SyncDir("/"); err != nil {
		t.Fatal(err)
	}
	f := mustOpen(t, m, "/a/f", rw)
	mustWrite(t, f, []byte("x"), 0)
	f.Sync()
	m.SyncDir("/a")
	if err := m.Rename("/a/f", "/b/f"); err != nil {
		t.Fatal(err)
	}
	if err := m.SyncDir("/b"); err != nil {
		t.Fatal(err)
	}
	// Only the destination directory was synced: the file is visible under
	// both names after a crash (like a hard link).
	c := m.Crash(CrashOptions{})
	if !exists(t, c, "/a/f") || !exists(t, c, "/b/f") {
		t.Error("expected file under both names")
	}
	if err := m.SyncDir("/a"); err != nil {
		t.Fatal(err)
	}
	c = m.Crash(CrashOptions{})
	if exists(t, c, "/a/f") || !exists(t, c, "/b/f") {
		t.Error("expected file only under /b")
	}
}

func TestLaxDirSync(t *testing.T) {
	m := NewMem(WithStrictDirSync(false))
	if err := m.MkdirAll("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	f := mustOpen(t, m, "/d/f", rw)
	mustWrite(t, f, []byte("x"), 0)
	mustOpen(t, m, "/d/g", rw)
	if err := m.Remove("/d/g"); err != nil {
		t.Fatal(err)
	}
	c := m.Crash(CrashOptions{})
	if !exists(t, c, "/d/f") || exists(t, c, "/d/g") {
		t.Error("lax mode: directory ops should be immediately durable")
	}
	if got := readFile(t, c, "/d/f"); len(got) != 0 {
		t.Errorf("lax mode: unsynced data survived: %q", got)
	}
	// The option is inherited by the crashed FS.
	mustOpen(t, c, "/h", rw)
	if !exists(t, c.Crash(CrashOptions{}), "/h") {
		t.Error("crashed FS lost lax option")
	}
}

// tornSetup creates a 4-sector file of 'A's (synced), then overwrites
// sectors 1..2 with 'B's and appends sector 4 of 'C's without syncing.
func tornSetup(t *testing.T) *MemFS {
	m := NewMem()
	f := writeFile(t, m, "/f", bytes.Repeat([]byte("A"), 4*SectorSize), true, true)
	mustWrite(t, f, bytes.Repeat([]byte("B"), 2*SectorSize), SectorSize)
	mustWrite(t, f, bytes.Repeat([]byte("C"), SectorSize), 4*SectorSize)
	return m
}

func TestCrashTornWrites(t *testing.T) {
	m := tornSetup(t)
	sawB, sawA, sawC, sawNoC := false, false, false, false
	for seed := range int64(64) {
		got := readFile(t, m.Crash(CrashOptions{Seed: seed, TornWrites: true}), "/f")
		if len(got) != 4*SectorSize && len(got) != 5*SectorSize {
			t.Fatalf("seed %d: size %d", seed, len(got))
		}
		sector := func(i int) []byte { return got[i*SectorSize : (i+1)*SectorSize] }
		for _, i := range []int{0, 3} {
			if !bytes.Equal(sector(i), bytes.Repeat([]byte("A"), SectorSize)) {
				t.Fatalf("seed %d: synced sector %d altered", seed, i)
			}
		}
		for _, i := range []int{1, 2} {
			switch s := sector(i); {
			case bytes.Equal(s, bytes.Repeat([]byte("A"), SectorSize)):
				sawA = true
			case bytes.Equal(s, bytes.Repeat([]byte("B"), SectorSize)):
				sawB = true
			default:
				t.Fatalf("seed %d: sector %d torn within a sector", seed, i)
			}
		}
		if len(got) == 5*SectorSize {
			if !bytes.Equal(sector(4), bytes.Repeat([]byte("C"), SectorSize)) {
				t.Fatalf("seed %d: appended sector wrong", seed)
			}
			sawC = true
		} else {
			sawNoC = true
		}
		// Determinism: same seed, same result.
		again := readFile(t, m.Crash(CrashOptions{Seed: seed, TornWrites: true}), "/f")
		if !bytes.Equal(got, again) {
			t.Fatalf("seed %d: non-deterministic crash", seed)
		}
	}
	if !sawA || !sawB || !sawC || !sawNoC {
		t.Errorf("expected all outcomes across seeds: A=%v B=%v C=%v noC=%v", sawA, sawB, sawC, sawNoC)
	}
	// Without TornWrites, unsynced writes are always lost.
	got := readFile(t, m.Crash(CrashOptions{Seed: 3}), "/f")
	if !bytes.Equal(got, bytes.Repeat([]byte("A"), 4*SectorSize)) {
		t.Error("unsynced data survived without TornWrites")
	}
}

func TestCrashTornUnalignedWrite(t *testing.T) {
	m := NewMem()
	f := writeFile(t, m, "/f", make([]byte, 2*SectorSize), true, true)
	// A write straddling a sector boundary is split at the boundary.
	mustWrite(t, f, bytes.Repeat([]byte("X"), 20), SectorSize-10)
	for seed := range int64(32) {
		got := readFile(t, m.Crash(CrashOptions{Seed: seed, TornWrites: true}), "/f")
		left, right := got[SectorSize-10:SectorSize], got[SectorSize:SectorSize+10]
		for _, part := range [][]byte{left, right} {
			if !bytes.Equal(part, make([]byte, 10)) && !bytes.Equal(part, bytes.Repeat([]byte("X"), 10)) {
				t.Fatalf("seed %d: piece torn below sector granularity: %q", seed, part)
			}
		}
	}
}

func TestFaultHook(t *testing.T) {
	m := NewMem()
	f := writeFile(t, m, "/f", []byte("abc"), true, true)
	boom := errors.New("boom")
	var calls []string
	var mu sync.Mutex
	m.SetFaultHook(func(op Op, name string) error {
		mu.Lock()
		calls = append(calls, op.String()+" "+name)
		mu.Unlock()
		if op == OpWrite || op == OpSyncDir || op == OpRemove {
			return boom
		}
		return nil
	})
	if _, err := f.WriteAt([]byte("zzz"), 0); !errors.Is(err, boom) {
		t.Errorf("WriteAt error = %v", err)
	}
	if got := readAll(t, f); string(got) != "abc" {
		t.Errorf("failed write had an effect: %q", got)
	}
	if err := m.Remove("/f"); !errors.Is(err, boom) {
		t.Errorf("Remove error = %v", err)
	}
	if !exists(t, m, "/f") {
		t.Error("failed Remove had an effect")
	}
	mustOpen(t, m, "/g", rw)
	if err := m.SyncDir("/"); !errors.Is(err, boom) {
		t.Errorf("SyncDir error = %v", err)
	}
	m.SetFaultHook(nil)
	if exists(t, m.Crash(CrashOptions{}), "/g") {
		t.Error("failed SyncDir had an effect")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(calls, "write /f") || !slices.Contains(calls, "open /g") {
		t.Errorf("hook calls = %v", calls)
	}
}

func TestFaultHookFailedSyncKeepsDataVolatile(t *testing.T) {
	m := NewMem()
	f := writeFile(t, m, "/f", []byte("v1"), true, true)
	mustWrite(t, f, []byte("v2"), 0)
	m.SetFaultHook(FailAfter(0, OpSync))
	if err := f.Sync(); !errors.Is(err, ErrInjected) {
		t.Fatalf("Sync error = %v", err)
	}
	if got := readFile(t, m.Crash(CrashOptions{}), "/f"); string(got) != "v1" {
		t.Errorf("after failed sync + crash = %q", got)
	}
}

func TestFailAfter(t *testing.T) {
	m := NewMem()
	m.SetFaultHook(FailAfter(2, OpOpen))
	for i, want := range []bool{true, true, false, false} {
		_, err := m.OpenFile("/f", rw, 0o644)
		if ok := err == nil; ok != want {
			t.Errorf("open #%d: err = %v, want success=%v", i, err, want)
		}
		if err != nil && !errors.Is(err, ErrInjected) {
			t.Errorf("open #%d: err = %v, want ErrInjected", i, err)
		}
	}
	// Non-matching ops are unaffected.
	if err := m.MkdirAll("/d", 0o755); err != nil {
		t.Errorf("MkdirAll: %v", err)
	}

	// With no ops, every operation counts.
	m.SetFaultHook(FailAfter(1))
	if err := m.MkdirAll("/e", 0o755); err != nil {
		t.Errorf("first op: %v", err)
	}
	if _, err := m.Exists("/e"); !errors.Is(err, ErrInjected) {
		t.Errorf("second op: %v", err)
	}
	if err := m.Rename("/d", "/x"); !errors.Is(err, ErrInjected) {
		t.Errorf("third op: %v", err)
	}
	m.SetFaultHook(nil)
	if !exists(t, m, "/d") || exists(t, m, "/x") {
		t.Error("failed Rename had an effect")
	}
}

func TestFaultHookMayUseFS(t *testing.T) {
	m := NewMem()
	m.SetFaultHook(func(op Op, name string) error {
		if op == OpOpen {
			_, err := m.List("/") // must not deadlock
			return err
		}
		return nil
	})
	mustOpen(t, m, "/f", rw)
}

func TestOpString(t *testing.T) {
	if OpSyncDir.String() != "syncdir" || Op(99).String() != "Op(99)" {
		t.Errorf("unexpected Op strings: %s %s", OpSyncDir, Op(99))
	}
}

func TestMemErrors(t *testing.T) {
	m := NewMem()
	mustOpen(t, m, "/f", rw)
	if _, err := m.List("/f"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("List(file) = %v", err)
	}
	if err := m.SyncDir("/f"); err == nil {
		t.Error("SyncDir(file) succeeded")
	}
	if err := m.MkdirAll("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.Rename("/f", "/d"); err == nil {
		t.Error("renaming file over directory succeeded")
	}
	if err := m.Rename("/d", "/f"); err == nil {
		t.Error("renaming directory over file succeeded")
	}
	w := mustOpen(t, m, "/f", os.O_WRONLY)
	if _, err := w.ReadAt(make([]byte, 1), 0); err == nil {
		t.Error("ReadAt on write-only file succeeded")
	}
}

func TestMemConcurrentCrash(t *testing.T) {
	// Crash while writers are active must be race-free.
	m := NewMem()
	f := writeFile(t, m, "/f", nil, true, true)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 100 {
				f.WriteAt([]byte{byte(j)}, int64(i*100+j))
				if j%10 == 0 {
					f.Sync()
				}
			}
		}()
	}
	for seed := range int64(20) {
		m.Crash(CrashOptions{Seed: seed, TornWrites: true})
	}
	wg.Wait()
}
