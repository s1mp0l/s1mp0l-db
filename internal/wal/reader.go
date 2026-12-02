package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

// errEnd signals the end of valid log inside the reader; Next turns it
// into io.EOF.
var errEnd = errors.New("end of valid log")

// readWindow is the size of the reader's read-ahead buffer.
const readWindow = 64 << 10

// Reader reads records sequentially from a log directory. It must not be
// used concurrently with a Log writing to the same directory. A Reader is
// not safe for concurrent use.
type Reader struct {
	fs      vfs.FS
	dir     string
	segSize int64

	pos      page.LSN // where the next record (or its padding/header) begins
	end      page.LSN // end of the last valid record (or the start position)
	prev     page.LSN // start of the last record, valid if havePrev
	havePrev bool
	err      error // sticky error (io.EOF at the end)

	// Current segment.
	seg    uint64
	f      vfs.File
	hdr    segHeader
	win    []byte // read-ahead data: segment bytes [winOff, winOff+len(win))
	winOff int64
	winBuf []byte
}

// NewReader returns a Reader that starts at start, which must be the start
// LSN of a record (or a segment boundary). If start is page.InvalidLSN the
// reader starts at the first record that begins in the oldest segment
// present in dir.
//
// Next returns io.EOF if there is no valid record at the start position,
// including when its segment does not exist.
func NewReader(fsys vfs.FS, dir string, start page.LSN, opts Options) (*Reader, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	r := &Reader{fs: fsys, dir: dir, segSize: opts.SegmentSize, winBuf: make([]byte, readWindow)}
	if start != page.InvalidLSN {
		if off := int64(start) % r.segSize; off < SegmentHeaderSize {
			start -= page.LSN(off) // inside a segment header: use its boundary
		}
		r.pos, r.end = start, start
		return r, nil
	}
	if err := r.seekOldest(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// seekOldest positions the reader at the first record beginning in the
// oldest segment, skipping the continuation of a record from an earlier
// (removed) segment.
func (r *Reader) seekOldest() error {
	segs, err := listSegments(r.fs, r.dir)
	if err != nil {
		return err
	}
	if len(segs) == 0 {
		r.havePrev = true // empty log
		r.err = io.EOF
		return nil
	}
	seg := segs[0]
	h, err := r.openSeg(seg)
	if errors.Is(err, errEnd) && seg == 0 {
		// Segment 0 was created but its header never became durable:
		// the log is empty.
		r.havePrev = true
		r.err = io.EOF
		return nil
	}
	if err != nil {
		if errors.Is(err, errEnd) {
			return fmt.Errorf("%w: oldest segment %s has no valid header", ErrCorrupt, segName(seg))
		}
		return err
	}
	r.prev, r.havePrev = h.prevLSN, true
	rem := int64(h.remLen)
	avail := r.segSize - SegmentHeaderSize
	for rem >= avail {
		// The whole segment is the continuation of one record.
		seg++
		rem -= avail
		h, err := r.openSeg(seg)
		if err != nil {
			if errors.Is(err, errEnd) {
				r.pos = page.LSN(int64(seg) * r.segSize)
				r.end = r.pos
				r.err = io.EOF
				return nil
			}
			return err
		}
		if int64(h.remLen) != rem || h.prevLSN != r.prev {
			r.pos = page.LSN(int64(seg) * r.segSize)
			r.end = r.pos
			r.err = io.EOF
			return nil
		}
	}
	r.pos = page.LSN(int64(seg)*r.segSize + SegmentHeaderSize + rem)
	r.end = r.pos
	return nil
}

// EndLSN returns the end LSN of the last valid record read, or the start
// position if none was read. After Next returned io.EOF it is the end of
// the valid log.
func (r *Reader) EndLSN() page.LSN { return r.end }

// Next returns the next record with its start and end LSNs. It returns
// io.EOF at the end of the valid log (see the package documentation:
// the first invalid record ends the log). Other errors indicate I/O
// failures or inconsistent data and are also sticky.
func (r *Reader) Next() (*Record, page.LSN, page.LSN, error) {
	if r.err != nil {
		return nil, 0, 0, r.err
	}
	rec, start, end, err := r.next()
	if err != nil {
		if errors.Is(err, errEnd) {
			err = io.EOF
		}
		r.err = err
		r.closeSeg()
		return nil, 0, 0, err
	}
	return rec, start, end, nil
}

func (r *Reader) next() (*Record, page.LSN, page.LSN, error) {
	start, boundary, needHeader := recordStart(r.pos, r.segSize)
	if needHeader {
		h, err := r.openSeg(r.segOf(boundary))
		if err != nil {
			return nil, 0, 0, err
		}
		if h.remLen != 0 || (r.havePrev && h.prevLSN != r.prev) {
			return nil, 0, 0, errEnd
		}
		if !r.havePrev {
			r.prev, r.havePrev = h.prevLSN, true
		}
	}
	var hb [RecordHeaderSize]byte
	if err := r.readAt(start, hb[:]); err != nil {
		return nil, 0, 0, err
	}
	le := binary.LittleEndian
	totLen := int64(le.Uint32(hb[0:]))
	if totLen < RecordHeaderSize || totLen > MaxRecordSize {
		return nil, 0, 0, errEnd
	}
	if prev := page.LSN(le.Uint64(hb[8:])); r.havePrev && prev != r.prev {
		return nil, 0, 0, errEnd
	}
	buf := make([]byte, totLen)
	copy(buf, hb[:])
	pos := start + RecordHeaderSize
	for done := int64(RecordHeaderSize); done < totLen; {
		if int64(pos)%r.segSize == 0 {
			h, err := r.openSeg(r.segOf(pos))
			if err != nil {
				return nil, 0, 0, err
			}
			if int64(h.remLen) != totLen-done || h.prevLSN != start {
				return nil, 0, 0, errEnd
			}
			pos += SegmentHeaderSize
		}
		n := min(totLen-done, r.segSize-int64(pos)%r.segSize)
		if err := r.readAt(pos, buf[done:done+n]); err != nil {
			return nil, 0, 0, err
		}
		pos += page.LSN(n)
		done += n
	}
	if !checkRecordCRC(buf) {
		return nil, 0, 0, errEnd
	}
	rec, err := decodeRecord(buf)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("%w (at LSN %d)", err, start)
	}
	r.prev, r.havePrev = start, true
	r.pos, r.end = pos, pos
	return rec, start, pos, nil
}

func (r *Reader) segOf(lsn page.LSN) uint64 { return uint64(int64(lsn) / r.segSize) }

// openSeg makes seg the current segment, validating its header. It returns
// errEnd if the segment is missing or its header is invalid.
func (r *Reader) openSeg(seg uint64) (segHeader, error) {
	if r.f != nil && r.seg == seg {
		return r.hdr, nil
	}
	r.closeSeg()
	f, err := r.fs.OpenFile(segPath(r.dir, seg), os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return segHeader{}, errEnd
	}
	if err != nil {
		return segHeader{}, fmt.Errorf("wal: open segment: %w", err)
	}
	r.f, r.seg, r.win = f, seg, nil
	h, err := r.readSegHeader(seg)
	if err != nil {
		r.closeSeg()
		return segHeader{}, err
	}
	r.hdr = h
	return h, nil
}

// readSegHeader reads and validates the header of the current segment.
func (r *Reader) readSegHeader(seg uint64) (segHeader, error) {
	var b [SegmentHeaderSize]byte
	if err := r.readSeg(0, b[:]); err != nil {
		return segHeader{}, err
	}
	h, err := decodeSegHeader(b[:])
	if errors.Is(err, errInvalidSegHeader) || err == nil && h.segno != seg {
		return segHeader{}, errEnd
	}
	if err != nil {
		return segHeader{}, fmt.Errorf("%w (segment %s)", err, segName(seg))
	}
	if int64(h.segSize) != r.segSize {
		return segHeader{}, fmt.Errorf("%w: segment %s has size %d, expected %d", ErrCorrupt, segName(seg), h.segSize, r.segSize)
	}
	return h, nil
}

func (r *Reader) closeSeg() {
	if r.f != nil {
		r.f.Close()
		r.f, r.win = nil, nil
	}
}

// readAt reads len(p) bytes at lsn, which must lie within one segment.
func (r *Reader) readAt(lsn page.LSN, p []byte) error {
	if _, err := r.openSeg(r.segOf(lsn)); err != nil {
		return err
	}
	return r.readSeg(int64(lsn)%r.segSize, p)
}

// readSeg reads len(p) bytes at offset off of the current segment through
// the read-ahead window. A short read means the end of the log.
func (r *Reader) readSeg(off int64, p []byte) error {
	if off >= r.winOff && off+int64(len(p)) <= r.winOff+int64(len(r.win)) {
		copy(p, r.win[off-r.winOff:])
		return nil
	}
	if len(p) >= len(r.winBuf) {
		n, err := r.f.ReadAt(p, off)
		return readResult(n, len(p), err)
	}
	n, err := r.f.ReadAt(r.winBuf, off)
	if err != nil && err != io.EOF {
		return fmt.Errorf("wal: read segment: %w", err)
	}
	r.win, r.winOff = r.winBuf[:n], off
	if n < len(p) {
		return errEnd
	}
	copy(p, r.win)
	return nil
}

func readResult(n, want int, err error) error {
	if n == want {
		return nil
	}
	if err == nil || err == io.EOF {
		return errEnd
	}
	return fmt.Errorf("wal: read segment: %w", err)
}

// Close releases the reader's resources.
func (r *Reader) Close() error {
	r.closeSeg()
	if r.err == nil {
		r.err = errors.New("wal: reader closed")
	}
	return nil
}
