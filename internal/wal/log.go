package wal

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

var (
	// ErrClosed is returned by operations on a closed Log.
	ErrClosed = errors.New("wal: log closed")
	// ErrFailed is wrapped by every error returned once the Log has failed
	// (after a write or fsync error); see the package documentation.
	ErrFailed = errors.New("wal: log failed")
	// ErrFlushBeyondInsert is returned (wrapped) by Flush when asked to
	// flush past the end of the inserted log.
	ErrFlushBeyondInsert = errors.New("wal: flush request beyond end of inserted log")
)

var zeroPad [RecordHeaderSize]byte

// Log is an open write-ahead log. It is safe for concurrent use.
//
// Positions, in increasing order: FlushedLSN <= written <= copyPos and
// InsertLSN <= copyPos. Bytes in [written, copyPos) live only in the
// circular WAL buffer, where the byte at LSN x is buf[x % len(buf)].
type Log struct {
	fs      vfs.FS
	dir     string
	segSize int64
	bufSize int64
	buf     []byte

	// mu serializes inserters. Lock order: mu, then writeMu.
	mu        sync.Mutex
	copyPos   page.LSN // end of the bytes copied into buf (guarded by mu)
	prevStart page.LSN // start of the last inserted record (guarded by mu)

	insertPos atomic.Uint64 // end of the last completely copied record
	written   atomic.Uint64 // end of the bytes handed to the OS (set under writeMu)
	flushed   atomic.Uint64 // end of the durable log (set under writeMu)

	// writeMu serializes writing out and syncing (the group-commit lock).
	writeMu sync.Mutex
	files   map[uint64]vfs.File // open segment files (guarded by writeMu)
	dirty   map[uint64]bool     // segments written since their last fsync

	failed atomic.Pointer[error]
	closed atomic.Bool
}

// Open opens (creating if needed) the log in dir, scanning from the first
// record of the oldest segment to find the end of the valid log. Use OpenAt
// to avoid scanning old segments.
func Open(fsys vfs.FS, dir string, opts Options) (*Log, error) {
	return OpenAt(fsys, dir, page.InvalidLSN, opts)
}

// OpenAt opens the log in dir, scanning for the end of the valid log from
// start, which must be the start LSN of a durable, valid record (for
// example a checkpoint's redo pointer or the checkpoint record itself).
// Everything before start is assumed valid and is not read. If start is
// page.InvalidLSN, OpenAt behaves like Open (and creates an empty log if
// dir holds no segments).
//
// The end found becomes the durable end of the log (see the package
// documentation) and new records are appended from there.
func OpenAt(fsys vfs.FS, dir string, start page.LSN, opts Options) (*Log, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	if err := ensureDir(fsys, dir); err != nil {
		return nil, err
	}
	segs, err := listSegments(fsys, dir)
	if err != nil {
		return nil, err
	}
	var end, prev page.LSN
	if len(segs) > 0 || start != page.InvalidLSN {
		if end, prev, err = findEnd(fsys, dir, start, opts); err != nil {
			return nil, err
		}
	}
	l := &Log{
		fs:        fsys,
		dir:       dir,
		segSize:   opts.SegmentSize,
		bufSize:   int64(opts.BufferSize),
		buf:       make([]byte, opts.BufferSize),
		copyPos:   end,
		prevStart: prev,
		files:     map[uint64]vfs.File{},
		dirty:     map[uint64]bool{},
	}
	l.insertPos.Store(uint64(end))
	l.written.Store(uint64(end))
	l.flushed.Store(uint64(end))
	if err := l.makeEndDurable(segs, end); err != nil {
		return nil, err
	}
	return l, nil
}

// findEnd scans the log from start and returns the end of the valid log and
// the start of the last record before it.
func findEnd(fsys vfs.FS, dir string, start page.LSN, opts Options) (end, prev page.LSN, err error) {
	r, err := NewReader(fsys, dir, start, opts)
	if err != nil {
		return 0, 0, err
	}
	defer r.Close()
	for {
		_, _, _, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, err
		}
	}
	if !r.havePrev {
		return 0, 0, fmt.Errorf("%w: no valid record at start LSN %d", ErrCorrupt, start)
	}
	return r.end, r.prev, nil
}

// makeEndDurable deletes segments after end, truncates the segment holding
// end there, and fsyncs all remaining segments, so that nothing beyond end
// (torn or stale data) can ever be read back after a future crash, and
// everything before end that was read as valid is actually durable.
func (l *Log) makeEndDurable(segs []uint64, end page.LSN) error {
	last, haveLast := uint64(0), end > 0
	if haveLast {
		last = uint64((int64(end) - 1) / l.segSize)
	}
	removed := false
	for _, s := range slices.Backward(segs) {
		if haveLast && s <= last {
			continue
		}
		if err := l.fs.Remove(segPath(l.dir, s)); err != nil {
			return fmt.Errorf("wal: remove stale segment: %w", err)
		}
		removed = true
	}
	if removed {
		if err := l.fs.SyncDir(l.dir); err != nil {
			return fmt.Errorf("wal: sync dir: %w", err)
		}
	}
	for _, s := range segs {
		if !haveLast || s > last {
			break
		}
		f, err := l.fs.OpenFile(segPath(l.dir, s), os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("wal: open segment: %w", err)
		}
		if s == last {
			err = f.Truncate(int64(end) - int64(s)*l.segSize)
		}
		if err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("wal: prepare segment %s: %w", segName(s), err)
		}
	}
	return nil
}

// ensureDir creates dir if needed, making the new directory entries durable.
func ensureDir(fsys vfs.FS, dir string) error {
	var missing []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		ok, err := fsys.Exists(d)
		if err != nil {
			return fmt.Errorf("wal: %w", err)
		}
		if ok || d == filepath.Dir(d) {
			break
		}
		missing = append(missing, d)
	}
	if len(missing) == 0 {
		return nil
	}
	if err := fsys.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("wal: %w", err)
	}
	for _, d := range slices.Backward(missing) {
		if err := fsys.SyncDir(filepath.Dir(d)); err != nil {
			return fmt.Errorf("wal: %w", err)
		}
	}
	return nil
}

// check returns the error any operation must fail with, if any.
func (l *Log) check() error {
	if l.closed.Load() {
		return ErrClosed
	}
	if p := l.failed.Load(); p != nil {
		return *p
	}
	return nil
}

// fail puts the log into the failed state (if not already) and returns
// the failure error.
func (l *Log) fail(cause error) error {
	err := fmt.Errorf("%w: %w", ErrFailed, cause)
	l.failed.CompareAndSwap(nil, &err)
	return *l.failed.Load()
}

// InsertLSN returns the end LSN of the last inserted record.
func (l *Log) InsertLSN() page.LSN { return page.LSN(l.insertPos.Load()) }

// FlushedLSN returns the LSN up to which the log is known to be durable.
func (l *Log) FlushedLSN() page.LSN { return page.LSN(l.flushed.Load()) }

// Insert appends rec to the log and returns its start and end LSNs. The
// record is only in memory (or written to the OS without fsync) until a
// Flush covering end returns. Callers modifying a page must set the page
// LSN to end. Insert is safe for concurrent use; records are ordered by LSN
// in the order their Insert calls serialize.
func (l *Log) Insert(rec *Record) (start, end page.LSN, err error) {
	b, bodyCRC, err := encodeRecord(rec)
	if err != nil {
		return 0, 0, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.check(); err != nil {
		return 0, 0, err
	}
	start, boundary, needHeader := recordStart(l.copyPos, l.segSize)
	if needHeader {
		if err := l.appendRing(zeroPad[:boundary-l.copyPos]); err != nil {
			return 0, 0, err
		}
		if err := l.appendSegHeader(0, l.prevStart); err != nil {
			return 0, 0, err
		}
	}
	sealRecord(b, bodyCRC, l.prevStart)
	for len(b) > 0 {
		if int64(l.copyPos)%l.segSize == 0 {
			if err := l.appendSegHeader(uint32(len(b)), start); err != nil {
				return 0, 0, err
			}
		}
		n := min(int64(len(b)), l.segSize-int64(l.copyPos)%l.segSize)
		if err := l.appendRing(b[:n]); err != nil {
			return 0, 0, err
		}
		b = b[n:]
	}
	l.prevStart = start
	l.insertPos.Store(uint64(l.copyPos))
	return start, l.copyPos, nil
}

// appendSegHeader appends the header of the segment starting at copyPos.
// Caller holds mu.
func (l *Log) appendSegHeader(remLen uint32, prev page.LSN) error {
	var b [SegmentHeaderSize]byte
	h := segHeader{
		segSize: uint32(l.segSize),
		remLen:  remLen,
		segno:   uint64(int64(l.copyPos) / l.segSize),
		prevLSN: prev,
	}
	h.encode(b[:])
	return l.appendRing(b[:])
}

// appendRing copies p into the WAL buffer at copyPos, writing the buffer
// out when it is full. Caller holds mu.
func (l *Log) appendRing(p []byte) error {
	for len(p) > 0 {
		free := int64(l.written.Load()) + l.bufSize - int64(l.copyPos)
		if free == 0 {
			if err := l.writeOut(l.copyPos); err != nil {
				return err
			}
			continue
		}
		ri := int64(l.copyPos) % l.bufSize
		n := min(int64(len(p)), free, l.bufSize-ri)
		copy(l.buf[ri:ri+n], p[:n])
		p = p[n:]
		l.copyPos += page.LSN(n)
	}
	return nil
}

// writeOut writes the buffer up to target to the OS, without fsync.
func (l *Log) writeOut(target page.LSN) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if err := l.check(); err != nil {
		return err
	}
	return l.writeOutLocked(target)
}

// writeOutLocked writes buffered bytes in [written, target) to the segment
// files. Caller holds writeMu, and the bytes must be completely copied.
func (l *Log) writeOutLocked(target page.LSN) error {
	w := int64(l.written.Load())
	for w < int64(target) {
		seg, off := uint64(w/l.segSize), w%l.segSize
		ri := w % l.bufSize
		n := min(int64(target)-w, l.segSize-off, l.bufSize-ri)
		f, err := l.segFile(seg, off)
		if err != nil {
			return l.fail(err)
		}
		if _, err := f.WriteAt(l.buf[ri:ri+n], off); err != nil {
			return l.fail(fmt.Errorf("write segment %s: %w", segName(seg), err))
		}
		l.dirty[seg] = true
		w += n
		l.written.Store(uint64(w))
	}
	return nil
}

// segFile returns the open file of segment seg, creating the segment if a
// write at offset 0 (its header) is about to happen. Caller holds writeMu.
func (l *Log) segFile(seg uint64, off int64) (vfs.File, error) {
	if f, ok := l.files[seg]; ok {
		return f, nil
	}
	flag := os.O_RDWR
	if off == 0 {
		flag |= os.O_CREATE | os.O_TRUNC
	}
	f, err := l.fs.OpenFile(segPath(l.dir, seg), flag, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open segment %s: %w", segName(seg), err)
	}
	if off == 0 {
		// Make the new directory entry durable before anything in it is
		// reported as flushed.
		if err := l.fs.SyncDir(l.dir); err != nil {
			f.Close()
			return nil, fmt.Errorf("sync dir: %w", err)
		}
	}
	l.files[seg] = f
	return f, nil
}

// Flush makes the log durable up to at least upTo (normally the end LSN of
// a commit record, or a page LSN before writing the page). Concurrent calls
// are coalesced: the caller that acquires the write lock writes and fsyncs
// everything inserted so far, so the others usually return without an
// fsync of their own (group commit).
func (l *Log) Flush(upTo page.LSN) error {
	if err := l.check(); err != nil {
		return err
	}
	if upTo <= l.FlushedLSN() {
		return nil
	}
	if ins := l.InsertLSN(); upTo > ins {
		return fmt.Errorf("%w: %d > %d", ErrFlushBeyondInsert, upTo, ins)
	}
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if err := l.check(); err != nil {
		return err
	}
	if upTo <= l.FlushedLSN() {
		return nil // a group-commit leader flushed it for us
	}
	target := l.InsertLSN()
	if err := l.writeOutLocked(target); err != nil {
		return err
	}
	if err := l.syncLocked(); err != nil {
		return err
	}
	l.flushed.Store(uint64(target))
	return nil
}

// syncLocked fsyncs all dirty segments and closes files of segments that
// will not be written again. Caller holds writeMu.
func (l *Log) syncLocked() error {
	for _, seg := range slices.Sorted(maps.Keys(l.dirty)) {
		if err := l.files[seg].Sync(); err != nil {
			return l.fail(fmt.Errorf("fsync segment %s: %w", segName(seg), err))
		}
		delete(l.dirty, seg)
	}
	cur := l.written.Load() / uint64(l.segSize)
	for seg, f := range l.files {
		if seg < cur && !l.dirty[seg] {
			f.Close()
			delete(l.files, seg)
		}
	}
	return nil
}

// RemoveBefore deletes the segments that lie wholly before lsn (typically
// the redo pointer of the latest checkpoint). Segments that are not yet
// completely durable, and the segment holding the last flushed byte, are
// always kept, so the oldest remaining segment has a durable header.
func (l *Log) RemoveBefore(lsn page.LSN) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if err := l.check(); err != nil {
		return err
	}
	flushed := int64(l.flushed.Load())
	if flushed == 0 {
		return nil
	}
	limit := uint64(min(int64(lsn)/l.segSize, (flushed-1)/l.segSize))
	segs, err := listSegments(l.fs, l.dir)
	if err != nil {
		return err
	}
	removed := false
	for _, s := range segs {
		if s >= limit {
			break
		}
		if f, ok := l.files[s]; ok {
			f.Close()
			delete(l.files, s)
		}
		if err := l.fs.Remove(segPath(l.dir, s)); err != nil {
			return fmt.Errorf("wal: remove segment %s: %w", segName(s), err)
		}
		removed = true
	}
	if removed {
		if err := l.fs.SyncDir(l.dir); err != nil {
			return fmt.Errorf("wal: sync dir: %w", err)
		}
	}
	return nil
}

// Close flushes everything inserted, closes the log's files, and makes
// further operations fail with ErrClosed. If the log has failed, Close
// releases resources and returns the failure.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed.Load() {
		return ErrClosed
	}
	err := l.Flush(l.InsertLSN())
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	l.closed.Store(true)
	for seg, f := range l.files {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("wal: close segment: %w", cerr)
		}
		delete(l.files, seg)
	}
	return err
}
