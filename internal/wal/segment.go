package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/bits"
	"path/filepath"
	"strconv"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

// Segment format and option limits.
const (
	// SegmentHeaderSize is the size of the header at the start of every
	// segment file.
	SegmentHeaderSize = 40
	// DefaultSegmentSize is the default segment size (16 MiB, as in
	// PostgreSQL).
	DefaultSegmentSize = 16 << 20
	// MinSegmentSize and MaxSegmentSize bound Options.SegmentSize.
	MinSegmentSize = 4 << 10
	// MaxSegmentSize is the largest allowed segment size.
	MaxSegmentSize = 1 << 30
	// DefaultBufferSize is the default size of the in-memory WAL buffer.
	DefaultBufferSize = 4 << 20
	// MinBufferSize is the smallest allowed WAL buffer size.
	MinBufferSize = 4 << 10
)

const (
	segMagic   = 0x57414C31
	segVersion = 1
)

// Options configures a Log or a Reader.
type Options struct {
	// SegmentSize is the size of each segment file: a power of two in
	// [MinSegmentSize, MaxSegmentSize]. Zero means DefaultSegmentSize. It
	// must be the same every time a log directory is opened.
	SegmentSize int64
	// BufferSize is the size of the in-memory WAL buffer in bytes (at least
	// MinBufferSize). Zero means DefaultBufferSize. Readers ignore it.
	BufferSize int
}

func (o Options) withDefaults() (Options, error) {
	if o.SegmentSize == 0 {
		o.SegmentSize = DefaultSegmentSize
	}
	if o.BufferSize == 0 {
		o.BufferSize = DefaultBufferSize
	}
	if o.SegmentSize < MinSegmentSize || o.SegmentSize > MaxSegmentSize || bits.OnesCount64(uint64(o.SegmentSize)) != 1 {
		return o, fmt.Errorf("wal: segment size %d is not a power of two in [%d, %d]", o.SegmentSize, MinSegmentSize, MaxSegmentSize)
	}
	if o.BufferSize < MinBufferSize {
		return o, fmt.Errorf("wal: buffer size %d is below the minimum %d", o.BufferSize, MinBufferSize)
	}
	return o, nil
}

// segHeader is the decoded header of a segment file.
type segHeader struct {
	segSize uint32
	remLen  uint32
	segno   uint64
	prevLSN page.LSN
}

func (h *segHeader) encode(b []byte) {
	le := binary.LittleEndian
	clear(b[:SegmentHeaderSize])
	le.PutUint32(b[0:], segMagic)
	le.PutUint16(b[8:], segVersion)
	le.PutUint32(b[12:], h.segSize)
	le.PutUint32(b[16:], h.remLen)
	le.PutUint64(b[24:], h.segno)
	le.PutUint64(b[32:], uint64(h.prevLSN))
	le.PutUint32(b[4:], segHeaderCRC(b))
}

func segHeaderCRC(b []byte) uint32 {
	crc := crc32.Update(0, castagnoli, b[0:4])
	return crc32.Update(crc, castagnoli, b[8:SegmentHeaderSize])
}

// errInvalidSegHeader means the header is torn, zero or garbage.
var errInvalidSegHeader = errors.New("invalid segment header")

// decodeSegHeader parses a segment header. It returns errInvalidSegHeader
// for headers that a crash could have produced (bad magic or CRC), and an
// ErrCorrupt error for checksummed headers that are incompatible.
func decodeSegHeader(b []byte) (segHeader, error) {
	le := binary.LittleEndian
	if le.Uint32(b[0:]) != segMagic || le.Uint32(b[4:]) != segHeaderCRC(b) {
		return segHeader{}, errInvalidSegHeader
	}
	if v := le.Uint16(b[8:]); v != segVersion {
		return segHeader{}, fmt.Errorf("%w: unsupported segment format version %d", ErrCorrupt, v)
	}
	if le.Uint16(b[10:]) != 0 || le.Uint32(b[20:]) != 0 {
		return segHeader{}, fmt.Errorf("%w: nonzero reserved segment header fields", ErrCorrupt)
	}
	return segHeader{
		segSize: le.Uint32(b[12:]),
		remLen:  le.Uint32(b[16:]),
		segno:   le.Uint64(b[24:]),
		prevLSN: page.LSN(le.Uint64(b[32:])),
	}, nil
}

// segName returns the file name of segment segno.
func segName(segno uint64) string { return fmt.Sprintf("%016X", segno) }

func segPath(dir string, segno uint64) string { return filepath.Join(dir, segName(segno)) }

// parseSegName parses a segment file name; other names are rejected.
func parseSegName(name string) (uint64, bool) {
	if len(name) != 16 {
		return 0, false
	}
	for _, c := range name {
		if !('0' <= c && c <= '9' || 'A' <= c && c <= 'F') {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(name, 16, 64)
	return n, err == nil
}

// listSegments returns the segment numbers present in dir, ascending.
func listSegments(fsys vfs.FS, dir string) ([]uint64, error) {
	names, err := fsys.List(dir)
	if err != nil {
		return nil, fmt.Errorf("wal: list %s: %w", dir, err)
	}
	var segs []uint64
	for _, n := range names {
		if s, ok := parseSegName(n); ok {
			segs = append(segs, s)
		}
	}
	return segs, nil // List is sorted and names are fixed-width hex
}

// recordStart returns where a record inserted at stream position pos
// starts, and whether a segment header must precede it: records never start
// with fewer than RecordHeaderSize bytes left in a segment, and never
// inside a segment header.
func recordStart(pos page.LSN, segSize int64) (start page.LSN, boundary page.LSN, needHeader bool) {
	off := int64(pos) % segSize
	if off == 0 {
		return pos + SegmentHeaderSize, pos, true
	}
	if segSize-off < RecordHeaderSize {
		b := pos + page.LSN(segSize-off)
		return b + SegmentHeaderSize, b, true
	}
	return pos, pos, false
}
