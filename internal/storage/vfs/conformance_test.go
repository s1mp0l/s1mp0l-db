package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// fsFactory returns a fresh FS and a root directory inside it to work in.
type fsFactory func(t *testing.T) (FS, string)

var factories = map[string]fsFactory{
	"OS": func(t *testing.T) (FS, string) { return NewOS(), t.TempDir() },
	"Mem": func(t *testing.T) (FS, string) {
		m := NewMem()
		if err := m.MkdirAll("/work", 0o755); err != nil {
			t.Fatal(err)
		}
		return m, "/work"
	},
}

func TestConformance(t *testing.T) {
	for name, factory := range factories {
		t.Run(name, func(t *testing.T) { runConformance(t, factory) })
	}
}

const rw = os.O_RDWR | os.O_CREATE

func mustOpen(t *testing.T, fsys FS, name string, flag int) File {
	t.Helper()
	f, err := fsys.OpenFile(name, flag, 0o644)
	if err != nil {
		t.Fatalf("OpenFile(%q): %v", name, err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func mustWrite(t *testing.T, f File, p []byte, off int64) {
	t.Helper()
	if n, err := f.WriteAt(p, off); err != nil || n != len(p) {
		t.Fatalf("WriteAt(len=%d, off=%d) = %d, %v", len(p), off, n, err)
	}
}

func mustSize(t *testing.T, f File) int64 {
	t.Helper()
	n, err := f.Size()
	if err != nil {
		t.Fatalf("Size: %v", err)
	}
	return n
}

// readAll reads the full contents of an open file.
func readAll(t *testing.T, f File) []byte {
	t.Helper()
	buf := make([]byte, mustSize(t, f))
	if n, err := f.ReadAt(buf, 0); err != nil && !(err == io.EOF && n == len(buf)) {
		t.Fatalf("ReadAt: %d, %v", n, err)
	}
	return buf
}

func runConformance(t *testing.T, factory fsFactory) {
	t.Run("WriteReadSize", func(t *testing.T) {
		fsys, root := factory(t)
		name := filepath.Join(root, "f")
		f := mustOpen(t, fsys, name, rw)
		if f.Name() != name {
			t.Errorf("Name() = %q, want %q", f.Name(), name)
		}
		if got := mustSize(t, f); got != 0 {
			t.Errorf("new file size = %d", got)
		}
		mustWrite(t, f, []byte("hello world"), 0)
		mustWrite(t, f, []byte("WORLD"), 6)
		if got := readAll(t, f); string(got) != "hello WORLD" {
			t.Errorf("contents = %q", got)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		// Reopen and verify persistence across handles.
		g := mustOpen(t, fsys, name, os.O_RDONLY)
		if got := readAll(t, g); string(got) != "hello WORLD" {
			t.Errorf("reopened contents = %q", got)
		}
	})

	t.Run("ReadAtEOF", func(t *testing.T) {
		fsys, root := factory(t)
		f := mustOpen(t, fsys, filepath.Join(root, "f"), rw)
		mustWrite(t, f, []byte("abcdef"), 0)
		buf := make([]byte, 4)
		n, err := f.ReadAt(buf, 4)
		if n != 2 || err != io.EOF || string(buf[:n]) != "ef" {
			t.Errorf("partial ReadAt = %d, %v, %q", n, err, buf[:n])
		}
		n, err = f.ReadAt(buf, 6)
		if n != 0 || err != io.EOF {
			t.Errorf("ReadAt at EOF = %d, %v", n, err)
		}
		n, err = f.ReadAt(buf, 100)
		if n != 0 || err != io.EOF {
			t.Errorf("ReadAt past EOF = %d, %v", n, err)
		}
		n, err = f.ReadAt(buf, 0)
		if n != 4 || err != nil {
			t.Errorf("full ReadAt = %d, %v", n, err)
		}
		if _, err := f.ReadAt(buf, -1); err == nil {
			t.Error("ReadAt negative offset succeeded")
		}
	})

	t.Run("WriteAtPastEOFZeroFills", func(t *testing.T) {
		fsys, root := factory(t)
		f := mustOpen(t, fsys, filepath.Join(root, "f"), rw)
		mustWrite(t, f, []byte("ab"), 0)
		mustWrite(t, f, []byte("xy"), 6)
		want := []byte{'a', 'b', 0, 0, 0, 0, 'x', 'y'}
		if got := readAll(t, f); !bytes.Equal(got, want) {
			t.Errorf("contents = %q, want %q", got, want)
		}
		if _, err := f.WriteAt([]byte("z"), -1); err == nil {
			t.Error("WriteAt negative offset succeeded")
		}
	})

	t.Run("Truncate", func(t *testing.T) {
		fsys, root := factory(t)
		f := mustOpen(t, fsys, filepath.Join(root, "f"), rw)
		mustWrite(t, f, []byte("abcdef"), 0)
		if err := f.Truncate(3); err != nil {
			t.Fatal(err)
		}
		if got := readAll(t, f); string(got) != "abc" {
			t.Errorf("after shrink = %q", got)
		}
		if err := f.Truncate(5); err != nil {
			t.Fatal(err)
		}
		if got := readAll(t, f); !bytes.Equal(got, []byte{'a', 'b', 'c', 0, 0}) {
			t.Errorf("after grow = %q (old bytes must not reappear)", got)
		}
		if err := f.Truncate(-1); err == nil {
			t.Error("Truncate(-1) succeeded")
		}
	})

	t.Run("OpenFlags", func(t *testing.T) {
		fsys, root := factory(t)
		name := filepath.Join(root, "f")
		if _, err := fsys.OpenFile(name, os.O_RDWR, 0o644); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("open missing without O_CREATE: %v", err)
		}
		f := mustOpen(t, fsys, name, rw|os.O_EXCL)
		mustWrite(t, f, []byte("data"), 0)
		if _, err := fsys.OpenFile(name, rw|os.O_EXCL, 0o644); !errors.Is(err, fs.ErrExist) {
			t.Errorf("O_EXCL on existing: %v", err)
		}
		g := mustOpen(t, fsys, name, rw)
		if got := readAll(t, g); string(got) != "data" {
			t.Errorf("O_CREATE on existing changed contents: %q", got)
		}
		h := mustOpen(t, fsys, name, os.O_RDWR|os.O_TRUNC)
		if got := mustSize(t, h); got != 0 {
			t.Errorf("O_TRUNC size = %d", got)
		}
		if _, err := fsys.OpenFile(filepath.Join(root, "nodir", "f"), rw, 0o644); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("create in missing dir: %v", err)
		}
	})

	t.Run("ReadOnly", func(t *testing.T) {
		fsys, root := factory(t)
		name := filepath.Join(root, "f")
		f := mustOpen(t, fsys, name, rw)
		mustWrite(t, f, []byte("x"), 0)
		r := mustOpen(t, fsys, name, os.O_RDONLY)
		if _, err := r.WriteAt([]byte("y"), 0); err == nil {
			t.Error("WriteAt on read-only file succeeded")
		}
		if err := r.Truncate(0); err == nil {
			t.Error("Truncate on read-only file succeeded")
		}
	})

	t.Run("Closed", func(t *testing.T) {
		fsys, root := factory(t)
		f, err := fsys.OpenFile(filepath.Join(root, "f"), rw, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 1)
		checks := map[string]error{
			"Close":    f.Close(),
			"Sync":     f.Sync(),
			"Truncate": f.Truncate(0),
		}
		_, checks["ReadAt"] = f.ReadAt(buf, 0)
		_, checks["WriteAt"] = f.WriteAt(buf, 0)
		_, checks["Size"] = f.Size()
		for op, err := range checks {
			if !errors.Is(err, os.ErrClosed) {
				t.Errorf("%s after Close: %v, want os.ErrClosed", op, err)
			}
		}
	})

	t.Run("Remove", func(t *testing.T) {
		fsys, root := factory(t)
		name := filepath.Join(root, "f")
		f := mustOpen(t, fsys, name, rw)
		f.Close()
		if err := fsys.Remove(name); err != nil {
			t.Fatal(err)
		}
		if ok, err := fsys.Exists(name); ok || err != nil {
			t.Errorf("Exists after Remove = %v, %v", ok, err)
		}
		if err := fsys.Remove(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Remove missing: %v", err)
		}
		dir := filepath.Join(root, "d")
		if err := fsys.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		mustOpen(t, fsys, filepath.Join(dir, "x"), rw).Close()
		if err := fsys.Remove(dir); err == nil {
			t.Error("Remove of non-empty dir succeeded")
		}
		if err := fsys.Remove(filepath.Join(dir, "x")); err != nil {
			t.Fatal(err)
		}
		if err := fsys.Remove(dir); err != nil {
			t.Errorf("Remove of empty dir: %v", err)
		}
	})

	t.Run("Rename", func(t *testing.T) {
		fsys, root := factory(t)
		a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
		fa := mustOpen(t, fsys, a, rw)
		mustWrite(t, fa, []byte("AAA"), 0)
		fb := mustOpen(t, fsys, b, rw)
		mustWrite(t, fb, []byte("B"), 0)
		if err := fsys.Rename(a, b); err != nil {
			t.Fatal(err)
		}
		if ok, _ := fsys.Exists(a); ok {
			t.Error("old name still exists")
		}
		g := mustOpen(t, fsys, b, os.O_RDONLY)
		if got := readAll(t, g); string(got) != "AAA" {
			t.Errorf("renamed contents = %q", got)
		}
		// The open handle follows the file.
		mustWrite(t, fa, []byte("Z"), 0)
		if got := readAll(t, g); string(got) != "ZAA" {
			t.Errorf("write via old handle not visible: %q", got)
		}
		if err := fsys.Rename(a, b); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Rename missing: %v", err)
		}
		// Rename across directories.
		sub := filepath.Join(root, "sub")
		if err := fsys.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := fsys.Rename(b, filepath.Join(sub, "c")); err != nil {
			t.Fatal(err)
		}
		if names, _ := fsys.List(sub); !slices.Equal(names, []string{"c"}) {
			t.Errorf("List(sub) = %v", names)
		}
	})

	t.Run("MkdirAllExistsList", func(t *testing.T) {
		fsys, root := factory(t)
		deep := filepath.Join(root, "x", "y", "z")
		if err := fsys.MkdirAll(deep, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := fsys.MkdirAll(deep, 0o755); err != nil {
			t.Errorf("MkdirAll is not idempotent: %v", err)
		}
		for _, p := range []string{root, filepath.Join(root, "x"), deep} {
			if ok, err := fsys.Exists(p); !ok || err != nil {
				t.Errorf("Exists(%q) = %v, %v", p, ok, err)
			}
		}
		if ok, err := fsys.Exists(filepath.Join(root, "nope")); ok || err != nil {
			t.Errorf("Exists(missing) = %v, %v", ok, err)
		}
		for _, n := range []string{"c", "a", "b"} {
			mustOpen(t, fsys, filepath.Join(root, n), rw).Close()
		}
		names, err := fsys.List(root)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"a", "b", "c", "x"}; !slices.Equal(names, want) {
			t.Errorf("List = %v, want %v", names, want)
		}
		if names, err := fsys.List(deep); err != nil || len(names) != 0 {
			t.Errorf("List(empty) = %v, %v", names, err)
		}
		if _, err := fsys.List(filepath.Join(root, "nope")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("List(missing): %v", err)
		}
		if err := fsys.MkdirAll(filepath.Join(root, "a", "sub"), 0o755); err == nil {
			t.Error("MkdirAll through a file succeeded")
		}
	})

	t.Run("SyncDir", func(t *testing.T) {
		fsys, root := factory(t)
		mustOpen(t, fsys, filepath.Join(root, "f"), rw).Close()
		if err := fsys.SyncDir(root); err != nil {
			t.Errorf("SyncDir: %v", err)
		}
		if err := fsys.SyncDir(filepath.Join(root, "nope")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("SyncDir(missing): %v", err)
		}
	})

	t.Run("ConcurrentReadWrite", func(t *testing.T) {
		fsys, root := factory(t)
		f := mustOpen(t, fsys, filepath.Join(root, "f"), rw)
		const workers, blocks, blockSize = 8, 32, 256
		var wg sync.WaitGroup
		errs := make(chan error, workers*2)
		for w := range workers {
			wg.Add(2)
			go func() { // writer: owns blocks w, w+workers, ...
				defer wg.Done()
				for i := w; i < blocks; i += workers {
					p := bytes.Repeat([]byte{byte(i + 1)}, blockSize)
					if _, err := f.WriteAt(p, int64(i*blockSize)); err != nil {
						errs <- err
						return
					}
				}
			}()
			go func() { // reader: any block is either all zero or all i+1
				defer wg.Done()
				buf := make([]byte, blockSize)
				for i := range blocks {
					n, err := f.ReadAt(buf, int64(i*blockSize))
					if err != nil && err != io.EOF {
						errs <- err
						return
					}
					for _, c := range buf[:n] {
						if c != 0 && c != byte(i+1) {
							errs <- fmt.Errorf("block %d: unexpected byte %d", i, c)
							return
						}
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		got := readAll(t, f)
		for i := range blocks {
			want := bytes.Repeat([]byte{byte(i + 1)}, blockSize)
			if !bytes.Equal(got[i*blockSize:(i+1)*blockSize], want) {
				t.Fatalf("block %d corrupted", i)
			}
		}
	})
}
