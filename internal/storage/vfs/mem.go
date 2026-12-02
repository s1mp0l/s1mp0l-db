package vfs

import (
	"errors"
	"io"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// SectorSize is the granularity, in bytes, at which MemFS.Crash tears
// unsynced writes when CrashOptions.TornWrites is set.
const SectorSize = 512

var (
	errIsDir    = errors.New("is a directory")
	errNotDir   = errors.New("not a directory")
	errNotEmpty = errors.New("directory not empty")
	errBadFD    = errors.New("bad file descriptor")
	errNegative = errors.New("negative offset or size")
)

// MemFS is an in-memory FS intended for deterministic crash and fault
// injection testing. It is safe for concurrent use.
//
// MemFS models durability. Every file has volatile contents (what reads
// observe) and durable contents (what survives a crash); File.Sync copies
// the former to the latter. Directory entries created, removed or renamed
// become durable only after SyncDir on the containing directory (unless
// strict directory sync is disabled with WithStrictDirSync(false)). Crash
// produces a new MemFS holding only the durable state.
//
// Paths are cleaned with filepath.Clean and resolved against a single root:
// "/", "." and "" all name the root, and "a/b" is the same as "/a/b". The
// root always exists and is always durable.
type MemFS struct {
	mu     sync.RWMutex
	root   *inode
	strict bool
	hook   FaultHook
}

var (
	_ FS   = (*MemFS)(nil)
	_ File = (*memFile)(nil)
)

// inode is a file or a directory.
type inode struct {
	dir bool

	// Directories: live entries and the entries that survive a crash.
	children        map[string]*inode
	durableChildren map[string]*inode

	// Files: volatile contents, durable contents, and writes issued since
	// the last Sync (used to model torn writes).
	data    []byte
	durable []byte
	pending []pendingWrite
}

type pendingWrite struct {
	off  int64
	data []byte
}

func newDir() *inode {
	return &inode{dir: true, children: map[string]*inode{}, durableChildren: map[string]*inode{}}
}

// MemOption configures a MemFS.
type MemOption func(*MemFS)

// WithStrictDirSync controls whether directory entry changes (create,
// remove, rename, mkdir) require SyncDir of the parent directory to become
// durable. The default is true. With false, such changes are durable as soon
// as the call returns (file data still requires File.Sync).
func WithStrictDirSync(strict bool) MemOption {
	return func(m *MemFS) { m.strict = strict }
}

// NewMem returns an empty in-memory file system.
func NewMem(opts ...MemOption) *MemFS {
	m := &MemFS{root: newDir(), strict: true}
	for _, o := range opts {
		o(m)
	}
	return m
}

// SetFaultHook installs hook, which is consulted before every operation (see
// FaultHook). A nil hook disables fault injection. The hook is called without
// MemFS locks held, so it may itself use the MemFS.
func (m *MemFS) SetFaultHook(hook func(op Op, name string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hook = hook
}

func (m *MemFS) fault(op Op, name string) error {
	m.mu.RLock()
	h := m.hook
	m.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h(op, name)
}

// CrashOptions controls how MemFS.Crash simulates a power loss.
type CrashOptions struct {
	// Seed drives all random choices, making a crash reproducible.
	Seed int64
	// TornWrites, if set, applies a random subset of the SectorSize-aligned
	// sectors of every unsynced write on top of the durable contents,
	// modelling torn pages. Otherwise unsynced writes are simply lost.
	TornWrites bool
}

// Crash returns a new MemFS representing the state after a power loss: only
// durable directory entries and durable file contents survive (plus, with
// TornWrites, fragments of unsynced writes). The receiver is not modified
// and the new MemFS has the same options but no fault hook. Files are
// visited in a deterministic order, so the result depends only on the
// receiver's state and opts.
func (m *MemFS) Crash(opts CrashOptions) *MemFS {
	m.mu.RLock()
	defer m.mu.RUnlock()

	rng := rand.New(rand.NewSource(opts.Seed))
	// memo maps old inodes to new ones; it preserves hard-link-like sharing
	// (possible when only one side of a rename was SyncDir'd) and
	// guarantees termination.
	memo := map[*inode]*inode{}
	var clone func(n *inode) *inode
	clone = func(n *inode) *inode {
		if c, ok := memo[n]; ok {
			return c
		}
		if n.dir {
			c := newDir()
			memo[n] = c
			for _, name := range slices.Sorted(maps.Keys(n.durableChildren)) {
				c.children[name] = clone(n.durableChildren[name])
			}
			c.durableChildren = maps.Clone(c.children)
			return c
		}
		data := slices.Clone(n.durable)
		if opts.TornWrites {
			for _, w := range n.pending {
				data = tearWrite(data, w, rng)
			}
		}
		c := &inode{data: data, durable: slices.Clone(data)}
		memo[n] = c
		return c
	}
	return &MemFS{root: clone(m.root), strict: m.strict}
}

// tearWrite applies each sector-aligned piece of w to data with
// probability 1/2.
func tearWrite(data []byte, w pendingWrite, rng *rand.Rand) []byte {
	end := w.off + int64(len(w.data))
	for s := w.off; s < end; {
		next := min((s/SectorSize+1)*SectorSize, end)
		if rng.Intn(2) == 1 {
			data = writeBytes(data, w.data[s-w.off:next-w.off], s)
		}
		s = next
	}
	return data
}

// writeBytes writes p at off, zero-extending data as needed.
func writeBytes(data, p []byte, off int64) []byte {
	if end := off + int64(len(p)); end > int64(len(data)) {
		data = resize(data, end)
	}
	copy(data[off:], p)
	return data
}

// resize returns data with length size, zero-filling any extension.
func resize(data []byte, size int64) []byte {
	if size <= int64(len(data)) {
		return data[:size]
	}
	if size <= int64(cap(data)) {
		old := len(data)
		data = data[:size]
		clear(data[old:])
		return data
	}
	return append(data, make([]byte, size-int64(len(data)))...)
}

// splitPath cleans name and splits it into components relative to the root.
func splitPath(name string) []string {
	p := path.Clean("/" + filepath.ToSlash(filepath.Clean(name)))
	if p == "/" {
		return nil
	}
	return strings.Split(p[1:], "/")
}

// lookup resolves parts from the root. Caller holds m.mu.
func (m *MemFS) lookup(parts []string) (*inode, error) {
	n := m.root
	for _, p := range parts {
		if !n.dir {
			return nil, errNotDir
		}
		c, ok := n.children[p]
		if !ok {
			return nil, fs.ErrNotExist
		}
		n = c
	}
	return n, nil
}

// lookupDir resolves parts and requires the result to be a directory.
func (m *MemFS) lookupDir(parts []string) (*inode, error) {
	n, err := m.lookup(parts)
	if err != nil {
		return nil, err
	}
	if !n.dir {
		return nil, errNotDir
	}
	return n, nil
}

// dirChanged records that d's live entries changed. Without strict
// directory sync the change is made durable immediately.
func (m *MemFS) dirChanged(d *inode) {
	if !m.strict {
		d.durableChildren = maps.Clone(d.children)
	}
}

// OpenFile opens or creates a file. Supported flags are the access modes
// (os.O_RDONLY, os.O_WRONLY, os.O_RDWR), os.O_CREATE, os.O_EXCL and
// os.O_TRUNC; perm is ignored. The parent directory must exist.
func (m *MemFS) OpenFile(name string, flag int, perm os.FileMode) (File, error) {
	if err := m.fault(OpOpen, name); err != nil {
		return nil, err
	}
	parts := splitPath(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(parts) == 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errIsDir}
	}
	parent, err := m.lookupDir(parts[:len(parts)-1])
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	base := parts[len(parts)-1]
	ino, ok := parent.children[base]
	switch {
	case ok && flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0:
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrExist}
	case ok && ino.dir:
		return nil, &fs.PathError{Op: "open", Path: name, Err: errIsDir}
	case !ok && flag&os.O_CREATE == 0:
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	case !ok:
		ino = &inode{}
		parent.children[base] = ino
		m.dirChanged(parent)
	}
	if flag&os.O_TRUNC != 0 {
		ino.data = resize(ino.data, 0)
	}
	acc := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	return &memFile{
		fs:       m,
		ino:      ino,
		name:     name,
		readable: acc != os.O_WRONLY,
		writable: acc == os.O_WRONLY || acc == os.O_RDWR,
	}, nil
}

// Remove deletes a file or an empty directory.
func (m *MemFS) Remove(name string) error {
	if err := m.fault(OpRemove, name); err != nil {
		return err
	}
	parts := splitPath(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(parts) == 0 {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrInvalid}
	}
	parent, err := m.lookupDir(parts[:len(parts)-1])
	if err != nil {
		return &fs.PathError{Op: "remove", Path: name, Err: err}
	}
	base := parts[len(parts)-1]
	n, ok := parent.children[base]
	if !ok {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrNotExist}
	}
	if n.dir && len(n.children) > 0 {
		return &fs.PathError{Op: "remove", Path: name, Err: errNotEmpty}
	}
	delete(parent.children, base)
	m.dirChanged(parent)
	return nil
}

// Rename atomically renames oldName to newName, replacing newName if it is
// a file (or an empty directory when oldName is a directory). The change is
// durable only after SyncDir of both parent directories.
func (m *MemFS) Rename(oldName, newName string) error {
	if err := m.fault(OpRename, oldName); err != nil {
		return err
	}
	linkErr := func(err error) error {
		return &os.LinkError{Op: "rename", Old: oldName, New: newName, Err: err}
	}
	oldParts, newParts := splitPath(oldName), splitPath(newName)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(oldParts) == 0 || len(newParts) == 0 {
		return linkErr(fs.ErrInvalid)
	}
	oldParent, err := m.lookupDir(oldParts[:len(oldParts)-1])
	if err != nil {
		return linkErr(err)
	}
	newParent, err := m.lookupDir(newParts[:len(newParts)-1])
	if err != nil {
		return linkErr(err)
	}
	oldBase, newBase := oldParts[len(oldParts)-1], newParts[len(newParts)-1]
	src, ok := oldParent.children[oldBase]
	if !ok {
		return linkErr(fs.ErrNotExist)
	}
	if slices.Equal(oldParts, newParts) {
		return nil
	}
	if src.dir && len(newParts) > len(oldParts) && slices.Equal(newParts[:len(oldParts)], oldParts) {
		return linkErr(fs.ErrInvalid) // moving a directory into itself
	}
	if dst, ok := newParent.children[newBase]; ok {
		switch {
		case dst.dir && !src.dir:
			return linkErr(errIsDir)
		case !dst.dir && src.dir:
			return linkErr(errNotDir)
		case dst.dir && len(dst.children) > 0:
			return linkErr(errNotEmpty)
		}
	}
	delete(oldParent.children, oldBase)
	newParent.children[newBase] = src
	m.dirChanged(oldParent)
	m.dirChanged(newParent)
	return nil
}

// MkdirAll creates a directory and all missing parents; perm is ignored.
// New entries are durable only after SyncDir of their parents.
func (m *MemFS) MkdirAll(name string, perm os.FileMode) error {
	if err := m.fault(OpMkdir, name); err != nil {
		return err
	}
	parts := splitPath(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.root
	for _, p := range parts {
		c, ok := n.children[p]
		if !ok {
			c = newDir()
			n.children[p] = c
			m.dirChanged(n)
		} else if !c.dir {
			return &fs.PathError{Op: "mkdir", Path: name, Err: errNotDir}
		}
		n = c
	}
	return nil
}

// Exists reports whether a file or directory exists.
func (m *MemFS) Exists(name string) (bool, error) {
	if err := m.fault(OpExists, name); err != nil {
		return false, err
	}
	parts := splitPath(name)
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, err := m.lookup(parts)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
}

// List returns the sorted names of the entries in dir.
func (m *MemFS) List(dir string) ([]string, error) {
	if err := m.fault(OpList, dir); err != nil {
		return nil, err
	}
	parts := splitPath(dir)
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, err := m.lookupDir(parts)
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: dir, Err: err}
	}
	return slices.Sorted(maps.Keys(d.children)), nil
}

// SyncDir makes the current entries of dir durable.
func (m *MemFS) SyncDir(dir string) error {
	if err := m.fault(OpSyncDir, dir); err != nil {
		return err
	}
	parts := splitPath(dir)
	m.mu.Lock()
	defer m.mu.Unlock()
	d, err := m.lookupDir(parts)
	if err != nil {
		return &fs.PathError{Op: "sync", Path: dir, Err: err}
	}
	d.durableChildren = maps.Clone(d.children)
	return nil
}

// memFile is an open MemFS file. Like a POSIX file descriptor it keeps
// referring to the same inode even if the file is renamed or removed.
type memFile struct {
	fs       *MemFS
	ino      *inode
	name     string
	readable bool
	writable bool
	closed   atomic.Bool
}

// check verifies the file is open and runs the fault hook.
func (f *memFile) check(op Op, opName string) error {
	if f.closed.Load() {
		return &fs.PathError{Op: opName, Path: f.name, Err: os.ErrClosed}
	}
	return f.fs.fault(op, f.name)
}

func (f *memFile) Name() string { return f.name }

func (f *memFile) Close() error {
	if f.closed.Swap(true) {
		return &fs.PathError{Op: "close", Path: f.name, Err: os.ErrClosed}
	}
	return nil
}

func (f *memFile) ReadAt(p []byte, off int64) (int, error) {
	if err := f.check(OpRead, "read"); err != nil {
		return 0, err
	}
	if !f.readable {
		return 0, &fs.PathError{Op: "read", Path: f.name, Err: errBadFD}
	}
	if off < 0 {
		return 0, &fs.PathError{Op: "readat", Path: f.name, Err: errNegative}
	}
	if len(p) == 0 {
		return 0, nil
	}
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	data := f.ino.data
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(p, data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *memFile) WriteAt(p []byte, off int64) (int, error) {
	if err := f.check(OpWrite, "write"); err != nil {
		return 0, err
	}
	if !f.writable {
		return 0, &fs.PathError{Op: "write", Path: f.name, Err: errBadFD}
	}
	if off < 0 {
		return 0, &fs.PathError{Op: "writeat", Path: f.name, Err: errNegative}
	}
	if len(p) == 0 {
		return 0, nil
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.ino.data = writeBytes(f.ino.data, p, off)
	f.ino.pending = append(f.ino.pending, pendingWrite{off: off, data: slices.Clone(p)})
	return len(p), nil
}

func (f *memFile) Sync() error {
	if err := f.check(OpSync, "sync"); err != nil {
		return err
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.ino.durable = slices.Clone(f.ino.data)
	f.ino.pending = nil
	return nil
}

func (f *memFile) Truncate(size int64) error {
	if err := f.check(OpTruncate, "truncate"); err != nil {
		return err
	}
	if !f.writable {
		return &fs.PathError{Op: "truncate", Path: f.name, Err: errBadFD}
	}
	if size < 0 {
		return &fs.PathError{Op: "truncate", Path: f.name, Err: errNegative}
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.ino.data = resize(f.ino.data, size)
	return nil
}

func (f *memFile) Size() (int64, error) {
	if err := f.check(OpSize, "stat"); err != nil {
		return 0, err
	}
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	return int64(len(f.ino.data)), nil
}
