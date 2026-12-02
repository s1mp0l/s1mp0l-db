// Package smgr is the storage manager: it maps (relation, fork, block) to
// byte ranges in files, in the spirit of PostgreSQL's smgr.c/md.c.
//
// Every relation fork is stored as one or more segment files in a single
// directory. The first segment of relation 16384's main fork is named
// "16384"; its free-space map and visibility map forks are "16384_fsm" and
// "16384_vm". Once a fork grows past Options.SegmentBlocks blocks, further
// blocks go to "16384.1", "16384.2", ... (likewise "16384_fsm.1", ...).
// Every segment but the last is exactly SegmentBlocks blocks long.
//
// The manager does not interpret page contents and does not cache pages;
// the buffer pool sits above it. It does cache open file handles (they are
// never evicted, so the number of open files grows with the number of
// segments touched).
//
// # Durability
//
// Write and Extend do not sync. Instead the manager remembers which segment
// files are dirty, and Sync (one fork) or SyncAll (everything, used by
// checkpoints) make them durable later — the equivalent of PostgreSQL's
// fsync request queue. Directory changes (Create, Unlink, Truncate, new
// segment files) are made durable with SyncDir before the call returns.
// Truncate also syncs the truncated segment before returning.
//
// # Concurrency
//
// A Manager is safe for concurrent use. Read and Write perform positional
// I/O without holding any manager-wide lock. Extend, Truncate, Unlink and
// Create are serialized per relation fork, so concurrent Extend calls never
// corrupt the block count. As in PostgreSQL, higher layers are responsible
// for not reading a block concurrently with writing or extending the same
// block, and for not using a relation concurrently with Unlink.
package smgr

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

// DefaultSegmentBlocks is the default number of blocks per segment file
// (131072 * 8 KiB = 1 GiB), as in PostgreSQL.
const DefaultSegmentBlocks = 131072

var (
	// ErrBlockOutOfRange is returned (wrapped) when reading or writing a
	// block at or beyond the end of a fork.
	ErrBlockOutOfRange = errors.New("smgr: block out of range")
	// ErrClosed is returned (wrapped) by operations on a closed Manager.
	ErrClosed = errors.New("smgr: manager closed")
	// ErrCorrupt is returned (wrapped) when the segment layout on disk is
	// inconsistent (for example a non-last segment that is over-long).
	ErrCorrupt = errors.New("smgr: corrupt segment layout")
)

// Errors for a missing relation fork satisfy errors.Is(err, fs.ErrNotExist);
// Create of an existing fork returns an error satisfying
// errors.Is(err, fs.ErrExist).

// RelFileID identifies a relation's files on disk (PostgreSQL's relfilenode).
type RelFileID uint32

// Fork identifies one of the files that make up a relation.
type Fork uint8

// Relation forks.
const (
	MainFork Fork = iota // table or index data
	FSMFork              // free-space map
	VMFork               // visibility map
	numForks
)

var forkNames = [numForks]string{"main", "fsm", "vm"}
var forkSuffix = [numForks]string{"", "_fsm", "_vm"}

// String returns the fork's name ("main", "fsm" or "vm").
func (f Fork) String() string {
	if f < numForks {
		return forkNames[f]
	}
	return fmt.Sprintf("Fork(%d)", uint8(f))
}

// Valid reports whether f is a known fork.
func (f Fork) Valid() bool { return f < numForks }

// Options configures a Manager.
type Options struct {
	// SegmentBlocks is the number of blocks per segment file. Zero means
	// DefaultSegmentBlocks. Tests use tiny values to exercise segment
	// boundaries.
	SegmentBlocks uint32
}

type relFork struct {
	rel  RelFileID
	fork Fork
}

type segKey struct {
	relFork
	seg uint32
}

// Manager is a storage manager over one directory. See the package
// documentation for semantics.
type Manager struct {
	fs        vfs.FS
	dir       string
	segBlocks uint32

	// syncMu serializes Sync/SyncAll so that a SyncAll never returns while
	// a concurrent Sync is still fsyncing a file it took from the dirty set.
	syncMu sync.Mutex

	mu       sync.Mutex // protects everything below
	closed   bool
	files    map[segKey]vfs.File
	dirty    map[segKey]vfs.File // segments written since their last successful Sync
	dirDirty bool                // a SyncDir of dir failed and must be retried
	forkMu   map[relFork]*sync.Mutex
}

// New returns a Manager storing files in dir, which is created (durably)
// if it does not exist.
func New(fsys vfs.FS, dir string, opts Options) (*Manager, error) {
	if opts.SegmentBlocks == 0 {
		opts.SegmentBlocks = DefaultSegmentBlocks
	}
	if err := fsys.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("smgr: create directory %s: %w", dir, err)
	}
	// MkdirAll may have created several levels: make the directory and
	// every ancestor's entries durable.
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if err := fsys.SyncDir(d); err != nil {
			return nil, fmt.Errorf("smgr: sync directory %s: %w", d, err)
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return &Manager{
		fs:        fsys,
		dir:       dir,
		segBlocks: opts.SegmentBlocks,
		files:     map[segKey]vfs.File{},
		dirty:     map[segKey]vfs.File{},
		forkMu:    map[relFork]*sync.Mutex{},
	}, nil
}

// Close closes all cached file handles. It does not sync: data written
// since the last Sync/SyncAll is not durable. Call SyncAll first for a
// clean shutdown. Operations after Close fail with ErrClosed.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	var errs []error
	for k, f := range m.files {
		if err := f.Close(); err != nil {
			errs = append(errs, fmt.Errorf("smgr: close %s: %w", m.segPath(k), err))
		}
	}
	m.files = nil
	m.dirty = nil
	return errors.Join(errs...)
}

// segName returns the file name (without directory) of a segment.
func segName(k segKey) string {
	name := strconv.FormatUint(uint64(k.rel), 10) + forkSuffix[k.fork]
	if k.seg > 0 {
		name += "." + strconv.FormatUint(uint64(k.seg), 10)
	}
	return name
}

func (m *Manager) segPath(k segKey) string { return filepath.Join(m.dir, segName(k)) }

// parseSegName is the inverse of segName.
func parseSegName(name string) (segKey, bool) {
	base, segStr, hasSeg := strings.Cut(name, ".")
	var k segKey
	if hasSeg {
		s, err := strconv.ParseUint(segStr, 10, 32)
		if err != nil || s == 0 || strconv.FormatUint(s, 10) != segStr {
			return k, false
		}
		k.seg = uint32(s)
	}
	relStr := base
	k.fork = MainFork
	for f := FSMFork; f < numForks; f++ {
		if r, ok := strings.CutSuffix(base, forkSuffix[f]); ok {
			relStr, k.fork = r, f
			break
		}
	}
	r, err := strconv.ParseUint(relStr, 10, 32)
	if err != nil || strconv.FormatUint(r, 10) != relStr {
		return k, false
	}
	k.rel = RelFileID(r)
	return k, true
}

func checkFork(rel RelFileID, fork Fork) error {
	if !fork.Valid() {
		return fmt.Errorf("smgr: rel %d: invalid fork %d", rel, uint8(fork))
	}
	return nil
}

// lockFork acquires the per-fork lock serializing extension, truncation,
// creation and unlinking.
func (m *Manager) lockFork(rf relFork) func() {
	m.mu.Lock()
	l, ok := m.forkMu[rf]
	if !ok {
		l = &sync.Mutex{}
		m.forkMu[rf] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// file returns the cached handle of segment k, opening it if necessary. If
// create is set a missing segment is created and its directory entry made
// durable. A missing segment yields an error satisfying
// errors.Is(err, fs.ErrNotExist).
func (m *Manager) file(k segKey, create bool) (vfs.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	if f, ok := m.files[k]; ok {
		return f, nil
	}
	p := m.segPath(k)
	f, err := m.fs.OpenFile(p, os.O_RDWR, 0o600)
	if err != nil && create && errors.Is(err, fs.ErrNotExist) {
		f, err = m.fs.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, err
		}
		m.files[k] = f
		if err := m.syncDirLocked(); err != nil {
			return nil, err
		}
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	m.files[k] = f
	return f, nil
}

// syncDirLocked syncs the directory, remembering a failure so SyncAll
// retries it. Caller holds m.mu.
func (m *Manager) syncDirLocked() error {
	if err := m.fs.SyncDir(m.dir); err != nil {
		m.dirDirty = true
		return fmt.Errorf("smgr: sync directory %s: %w", m.dir, err)
	}
	m.dirDirty = false
	return nil
}

// markDirty records that segment k (handle f) has unsynced writes. It must
// be called after the write completed (see syncKeys).
func (m *Manager) markDirty(k segKey, f vfs.File) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.files[k] != f {
		return // file was closed/unlinked meanwhile; nothing to sync
	}
	m.dirty[k] = f
}

// forget drops segment k from the handle cache and dirty set and closes it.
// Caller holds m.mu. Like PostgreSQL's "forget fsync requests" for
// unlinked files.
func (m *Manager) forgetLocked(k segKey) {
	if f, ok := m.files[k]; ok {
		f.Close()
		delete(m.files, k)
	}
	delete(m.dirty, k)
}

// Create creates the first (empty) segment of a relation fork. The new
// file's directory entry is durable when Create returns. It is an error
// (satisfying errors.Is(err, fs.ErrExist)) if the fork already exists.
func (m *Manager) Create(rel RelFileID, fork Fork) error {
	return m.create(rel, fork, false)
}

// CreateIfNotExists is like Create but succeeds if the fork already exists.
// In that case it still syncs the directory, so a previous Create whose
// SyncDir failed becomes durable.
func (m *Manager) CreateIfNotExists(rel RelFileID, fork Fork) error {
	return m.create(rel, fork, true)
}

func (m *Manager) create(rel RelFileID, fork Fork, ifNotExists bool) error {
	if err := checkFork(rel, fork); err != nil {
		return err
	}
	rf := relFork{rel, fork}
	defer m.lockFork(rf)()
	k := segKey{rf, 0}
	wrap := func(err error) error {
		return fmt.Errorf("smgr: create rel %d fork %s: %w", rel, fork, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return wrap(ErrClosed)
	}
	if _, ok := m.files[k]; !ok {
		f, err := m.fs.OpenFile(m.segPath(k), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		switch {
		case err == nil:
			m.files[k] = f
		case errors.Is(err, fs.ErrExist) && ifNotExists:
		default:
			return wrap(err)
		}
	} else if !ifNotExists {
		return wrap(fs.ErrExist)
	}
	if err := m.syncDirLocked(); err != nil {
		return wrap(err)
	}
	return nil
}

// Exists reports whether the fork exists (its first segment is present).
func (m *Manager) Exists(rel RelFileID, fork Fork) (bool, error) {
	if err := checkFork(rel, fork); err != nil {
		return false, err
	}
	k := segKey{relFork{rel, fork}, 0}
	m.mu.Lock()
	closed := m.closed
	_, cached := m.files[k]
	m.mu.Unlock()
	if closed {
		return false, ErrClosed
	}
	if cached {
		return true, nil
	}
	ok, err := m.fs.Exists(m.segPath(k))
	if err != nil {
		return false, fmt.Errorf("smgr: exists rel %d fork %s: %w", rel, fork, err)
	}
	return ok, nil
}

// listSegments returns all segment files on disk belonging to rel,
// restricted to fork if fork is valid.
func (m *Manager) listSegments(rel RelFileID, fork Fork) ([]segKey, error) {
	names, err := m.fs.List(m.dir)
	if err != nil {
		return nil, err
	}
	var keys []segKey
	for _, n := range names {
		k, ok := parseSegName(n)
		if !ok || k.rel != rel || (fork.Valid() && k.fork != fork) {
			continue
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// ListRels returns the ids of all relations with at least one file in the
// directory, in ascending order (for orphan-file cleanup at startup).
func (m *Manager) ListRels() ([]RelFileID, error) {
	names, err := m.fs.List(m.dir)
	if err != nil {
		return nil, fmt.Errorf("smgr: list %s: %w", m.dir, err)
	}
	seen := map[RelFileID]bool{}
	var rels []RelFileID
	for _, n := range names {
		if k, ok := parseSegName(n); ok && !seen[k.rel] {
			seen[k.rel] = true
			rels = append(rels, k.rel)
		}
	}
	slices.Sort(rels)
	return rels, nil
}

// Unlink removes all forks and segments of rel. Pending sync requests for
// its files are forgotten. The removal is durable when Unlink returns.
// Unlinking a relation that has no files is not an error.
func (m *Manager) Unlink(rel RelFileID) error {
	for f := Fork(0); f < numForks; f++ {
		defer m.lockFork(relFork{rel, f})()
	}
	wrap := func(err error) error { return fmt.Errorf("smgr: unlink rel %d: %w", rel, err) }

	keys, err := m.listSegments(rel, numForks)
	if err != nil {
		return wrap(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return wrap(ErrClosed)
	}
	// Forget cached handles even for files not seen by List.
	for k := range m.files {
		if k.rel == rel {
			m.forgetLocked(k)
		}
	}
	// Remove higher segments first so that an interrupted Unlink never
	// leaves a gap before a surviving segment.
	var errs []error
	for i := len(keys) - 1; i >= 0; i-- {
		k := keys[i]
		if err := m.fs.Remove(m.segPath(k)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := m.syncDirLocked(); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return wrap(err)
	}
	return nil
}

// NBlocks returns the number of blocks in a fork, summed over its
// segments. A trailing partial block (left by an extension torn by a crash)
// is not counted; the next Extend overwrites it.
func (m *Manager) NBlocks(rel RelFileID, fork Fork) (page.BlockNumber, error) {
	if err := checkFork(rel, fork); err != nil {
		return 0, err
	}
	n, err := m.nblocks(relFork{rel, fork})
	if err != nil {
		return 0, fmt.Errorf("smgr: nblocks rel %d fork %s: %w", rel, fork, err)
	}
	return n, nil
}

func (m *Manager) nblocks(rf relFork) (page.BlockNumber, error) {
	var total uint64
	for seg := uint32(0); ; seg++ {
		k := segKey{rf, seg}
		f, err := m.file(k, false)
		if err != nil {
			if seg > 0 && errors.Is(err, fs.ErrNotExist) {
				return page.BlockNumber(total), nil
			}
			return 0, err
		}
		size, err := f.Size()
		if err != nil {
			return 0, err
		}
		blocks := uint64(size / page.Size)
		if blocks > uint64(m.segBlocks) {
			return 0, fmt.Errorf("%w: segment %s has %d blocks, max %d",
				ErrCorrupt, m.segPath(k), blocks, m.segBlocks)
		}
		total += blocks
		if blocks < uint64(m.segBlocks) {
			return page.BlockNumber(total), nil
		}
	}
}

// locate returns the segment and byte offset of blk.
func (m *Manager) locate(rf relFork, blk page.BlockNumber) (segKey, int64) {
	seg := uint32(blk) / m.segBlocks
	off := int64(uint32(blk)%m.segBlocks) * page.Size
	return segKey{rf, seg}, off
}

func checkBuf(buf []byte) error {
	if len(buf) != page.Size {
		return fmt.Errorf("buffer length %d, want %d", len(buf), page.Size)
	}
	return nil
}

// Read reads block blk into buf, which must be page.Size bytes long.
// Reading a block at or beyond NBlocks (including a torn trailing partial
// block) returns an error wrapping ErrBlockOutOfRange.
func (m *Manager) Read(rel RelFileID, fork Fork, blk page.BlockNumber, buf []byte) error {
	if err := m.read(rel, fork, blk, buf); err != nil {
		return fmt.Errorf("smgr: read rel %d fork %s blk %d: %w", rel, fork, blk, err)
	}
	return nil
}

func (m *Manager) read(rel RelFileID, fork Fork, blk page.BlockNumber, buf []byte) error {
	if err := checkFork(rel, fork); err != nil {
		return err
	}
	if err := checkBuf(buf); err != nil {
		return err
	}
	k, off := m.locate(relFork{rel, fork}, blk)
	f, err := m.file(k, false)
	if err != nil {
		if k.seg > 0 && errors.Is(err, fs.ErrNotExist) {
			return ErrBlockOutOfRange
		}
		return err
	}
	n, err := f.ReadAt(buf, off)
	if n == len(buf) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		return ErrBlockOutOfRange
	}
	return err
}

// Write overwrites existing block blk with buf (page.Size bytes). The block
// must be below NBlocks, otherwise an error wrapping ErrBlockOutOfRange is
// returned. The write is not durable until Sync or SyncAll.
func (m *Manager) Write(rel RelFileID, fork Fork, blk page.BlockNumber, buf []byte) error {
	if err := m.write(rel, fork, blk, buf); err != nil {
		return fmt.Errorf("smgr: write rel %d fork %s blk %d: %w", rel, fork, blk, err)
	}
	return nil
}

func (m *Manager) write(rel RelFileID, fork Fork, blk page.BlockNumber, buf []byte) error {
	if err := checkFork(rel, fork); err != nil {
		return err
	}
	if err := checkBuf(buf); err != nil {
		return err
	}
	k, off := m.locate(relFork{rel, fork}, blk)
	f, err := m.file(k, false)
	if err != nil {
		if k.seg > 0 && errors.Is(err, fs.ErrNotExist) {
			return ErrBlockOutOfRange
		}
		return err
	}
	size, err := f.Size()
	if err != nil {
		return err
	}
	if size < off+page.Size {
		return ErrBlockOutOfRange
	}
	return m.writeAt(k, f, buf, off)
}

func (m *Manager) writeAt(k segKey, f vfs.File, buf []byte, off int64) error {
	if _, err := f.WriteAt(buf, off); err != nil {
		// Part of the data may have been written; make sure it gets synced.
		m.markDirty(k, f)
		return err
	}
	m.markDirty(k, f)
	return nil
}

// Extend appends block blk with contents buf (page.Size bytes) to a fork.
//
// Like PostgreSQL's mdextend, blk may be greater than the current NBlocks:
// the gap is filled with zero pages (which the layer above must treat as
// "new", uninitialized pages). blk less than NBlocks is an error, since
// Extend never overwrites existing blocks; use Write for that. Extensions
// of one fork are serialized. New segment files are created as needed and
// their directory entries synced; the block data itself is not durable
// until Sync or SyncAll.
func (m *Manager) Extend(rel RelFileID, fork Fork, blk page.BlockNumber, buf []byte) error {
	if err := m.extend(rel, fork, blk, buf); err != nil {
		return fmt.Errorf("smgr: extend rel %d fork %s blk %d: %w", rel, fork, blk, err)
	}
	return nil
}

func (m *Manager) extend(rel RelFileID, fork Fork, blk page.BlockNumber, buf []byte) error {
	if err := checkFork(rel, fork); err != nil {
		return err
	}
	if err := checkBuf(buf); err != nil {
		return err
	}
	if blk == page.InvalidBlockNumber {
		return errors.New("cannot extend to InvalidBlockNumber")
	}
	rf := relFork{rel, fork}
	defer m.lockFork(rf)()
	n, err := m.nblocks(rf)
	if err != nil {
		return err
	}
	if blk < n {
		return fmt.Errorf("block already exists (nblocks %d)", n)
	}
	var zero []byte
	for b := n; b <= blk; b++ {
		data := buf
		if b < blk {
			if zero == nil {
				zero = make([]byte, page.Size)
			}
			data = zero
		}
		k, off := m.locate(rf, b)
		f, err := m.file(k, true)
		if err != nil {
			return err
		}
		if err := m.writeAt(k, f, data, off); err != nil {
			return err
		}
	}
	return nil
}

// Truncate shrinks a fork to nblocks blocks. Segments entirely beyond the
// new end are removed (highest first, then the directory is synced), and
// the segment containing the new end is truncated and synced, so the
// truncation is durable when Truncate returns. nblocks greater than the
// current NBlocks is an error. Truncating to the current size discards any
// torn trailing partial block.
func (m *Manager) Truncate(rel RelFileID, fork Fork, nblocks page.BlockNumber) error {
	if err := m.truncate(rel, fork, nblocks); err != nil {
		return fmt.Errorf("smgr: truncate rel %d fork %s to %d blocks: %w", rel, fork, nblocks, err)
	}
	return nil
}

func (m *Manager) truncate(rel RelFileID, fork Fork, nblocks page.BlockNumber) error {
	if err := checkFork(rel, fork); err != nil {
		return err
	}
	rf := relFork{rel, fork}
	defer m.lockFork(rf)()
	cur, err := m.nblocks(rf)
	if err != nil {
		return err
	}
	if nblocks > cur {
		return fmt.Errorf("%w: fork has only %d blocks", ErrBlockOutOfRange, cur)
	}
	keys, err := m.listSegments(rel, fork)
	if err != nil {
		return err
	}
	keepSeg := uint32(nblocks) / m.segBlocks
	if uint32(nblocks)%m.segBlocks == 0 && nblocks > 0 {
		keepSeg-- // new end is exactly at a segment boundary
	}

	// Remove whole segments past the new end, highest first. Doing this
	// before shrinking the last kept segment means a crash in between
	// leaves a consistent (just longer) fork, never a short segment
	// followed by stale ones.
	m.mu.Lock()
	removed := false
	for i := len(keys) - 1; i >= 0; i-- {
		k := keys[i]
		if k.seg <= keepSeg {
			continue
		}
		m.forgetLocked(k)
		if err := m.fs.Remove(m.segPath(k)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			m.mu.Unlock()
			return err
		}
		removed = true
	}
	if removed {
		if err := m.syncDirLocked(); err != nil {
			m.mu.Unlock()
			return err
		}
	}
	m.mu.Unlock()

	k := segKey{rf, keepSeg}
	f, err := m.file(k, false)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(uint32(nblocks)-keepSeg*m.segBlocks) * page.Size); err != nil {
		m.markDirty(k, f)
		return err
	}
	m.markDirty(k, f)
	return m.syncKeys([]segKey{k})
}

// Sync makes all writes and extensions of a fork durable.
//
// If it fails, the affected segments stay marked dirty so that a later
// Sync/SyncAll retries, but the caller must NOT assume the retry repairs
// anything. PostgreSQL's "fsyncgate" (2018) showed that after a failed
// fsync the kernel may have dropped the dirty pages and cleared the error,
// so a subsequent fsync can succeed while the data is lost. The only safe
// reaction to a Sync/SyncAll error is to treat it as fatal (PANIC) and
// recover from the WAL.
func (m *Manager) Sync(rel RelFileID, fork Fork) error {
	if err := checkFork(rel, fork); err != nil {
		return err
	}
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	rf := relFork{rel, fork}
	m.mu.Lock()
	var keys []segKey
	for k := range m.dirty {
		if k.relFork == rf {
			keys = append(keys, k)
		}
	}
	m.mu.Unlock()
	if err := m.syncKeysLocked(keys); err != nil {
		return fmt.Errorf("smgr: sync rel %d fork %s: %w", rel, fork, err)
	}
	return nil
}

// SyncAll makes every dirty segment file (and, if a previous directory sync
// failed, the directory) durable. It is what a checkpoint calls. On error
// the failed files remain dirty; see Sync for why the caller must
// nevertheless treat the error as fatal.
func (m *Manager) SyncAll() error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return fmt.Errorf("smgr: sync all: %w", ErrClosed)
	}
	keys := make([]segKey, 0, len(m.dirty))
	for k := range m.dirty {
		keys = append(keys, k)
	}
	m.mu.Unlock()
	if err := m.syncKeysLocked(keys); err != nil {
		return fmt.Errorf("smgr: sync all: %w", err)
	}
	return nil
}

// syncKeys acquires syncMu and calls syncKeysLocked.
func (m *Manager) syncKeys(keys []segKey) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	return m.syncKeysLocked(keys)
}

// syncKeysLocked fsyncs the given segments if dirty, after first retrying
// a previously failed directory sync, if any. Caller holds syncMu.
//
// Each dirty flag is cleared before the fsync starts and writers set it
// after their write completes, so a write racing with the fsync either is
// covered by it or leaves the flag set. A failed fsync restores the flag
// (unless the file was unlinked or truncated away meanwhile).
func (m *Manager) syncKeysLocked(keys []segKey) error {
	var errs []error
	m.mu.Lock()
	if m.dirDirty && !m.closed {
		if err := m.syncDirLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	m.mu.Unlock()
	for _, k := range keys {
		m.mu.Lock()
		f, ok := m.dirty[k]
		delete(m.dirty, k)
		m.mu.Unlock()
		if !ok {
			continue
		}
		if err := f.Sync(); err != nil {
			m.mu.Lock()
			stillOpen := !m.closed && m.files[k] == f
			if stillOpen {
				m.dirty[k] = f
			}
			m.mu.Unlock()
			if stillOpen {
				errs = append(errs, fmt.Errorf("fsync %s: %w", m.segPath(k), err))
			}
		}
	}
	return errors.Join(errs...)
}
