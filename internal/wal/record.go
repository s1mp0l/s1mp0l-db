package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
)

// Record format constants; see the package documentation.
const (
	// RecordHeaderSize is the size of the fixed record header.
	RecordHeaderSize = 32
	// BlockRefHeaderSize is the size of the fixed part of a block reference.
	BlockRefHeaderSize = 16
	// MaxRecordSize is the largest encoded record (header included) that
	// Insert accepts.
	MaxRecordSize = 64 << 20
	// MaxBlockRefs is the maximum number of block references per record.
	MaxBlockRefs = 32
)

const blockFlagImage = 1

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

var (
	// ErrInvalidRecord is returned (wrapped) by Insert for records that
	// cannot be encoded: too many block references, an image of the wrong
	// size, an invalid fork, or an encoding larger than MaxRecordSize.
	ErrInvalidRecord = errors.New("wal: invalid record")
	// ErrCorrupt is returned (wrapped) when the log contains data that has
	// a valid checksum but is inconsistent (which a torn write cannot
	// produce), or segments written with different settings.
	ErrCorrupt = errors.New("wal: corrupt log")
)

// Record is a WAL record. Its payload is opaque to this package: RM selects
// the resource manager (heap, btree, xact, ...) that interprets Info, the
// block references and Data during redo.
type Record struct {
	// RM is the resource manager id.
	RM uint8
	// Info holds resource-manager specific flags (e.g. the operation).
	Info uint8
	// XID is the transaction that wrote the record (0 if none).
	XID uint64
	// Blocks are the pages the record modifies.
	Blocks []BlockRef
	// Data is the record's main (not block-specific) payload.
	Data []byte
}

// BlockRef references a page modified by a record.
type BlockRef struct {
	// Rel, Fork and Block identify the page.
	Rel   smgr.RelFileID
	Fork  smgr.Fork
	Block page.BlockNumber
	// Image is an optional full-page image; if non-empty it must be exactly
	// page.Size bytes. Redo restores the image instead of applying Data.
	Image []byte
	// Data is per-block redo data.
	Data []byte
}

// encodedSize returns the encoded size of rec, validating it.
func encodedSize(rec *Record) (int, error) {
	if len(rec.Blocks) > MaxBlockRefs {
		return 0, fmt.Errorf("%w: %d block references (max %d)", ErrInvalidRecord, len(rec.Blocks), MaxBlockRefs)
	}
	n := RecordHeaderSize + len(rec.Data)
	for i := range rec.Blocks {
		b := &rec.Blocks[i]
		if !b.Fork.Valid() {
			return 0, fmt.Errorf("%w: block %d: invalid fork %d", ErrInvalidRecord, i, b.Fork)
		}
		if len(b.Image) != 0 && len(b.Image) != page.Size {
			return 0, fmt.Errorf("%w: block %d: image of %d bytes (want %d)", ErrInvalidRecord, i, len(b.Image), page.Size)
		}
		n += BlockRefHeaderSize + len(b.Image) + len(b.Data)
		if n > MaxRecordSize {
			break
		}
	}
	if n > MaxRecordSize {
		return 0, fmt.Errorf("%w: encoded size exceeds MaxRecordSize (%d bytes)", ErrInvalidRecord, MaxRecordSize)
	}
	return n, nil
}

// encodeRecord encodes rec with PrevLSN and CRC left blank. It returns the
// encoding and the CRC of the body (everything after the header); call
// sealRecord to complete it.
func encodeRecord(rec *Record) ([]byte, uint32, error) {
	n, err := encodedSize(rec)
	if err != nil {
		return nil, 0, err
	}
	b := make([]byte, n)
	le := binary.LittleEndian
	le.PutUint32(b[0:], uint32(n))
	le.PutUint64(b[16:], rec.XID)
	b[24] = rec.RM
	b[25] = rec.Info
	le.PutUint16(b[26:], uint16(len(rec.Blocks)))
	le.PutUint32(b[28:], uint32(len(rec.Data)))
	p := RecordHeaderSize
	for i := range rec.Blocks {
		blk := &rec.Blocks[i]
		h := b[p : p+BlockRefHeaderSize]
		le.PutUint32(h[0:], uint32(blk.Rel))
		le.PutUint32(h[4:], uint32(blk.Block))
		h[8] = uint8(blk.Fork)
		if len(blk.Image) > 0 {
			h[9] = blockFlagImage
		}
		le.PutUint32(h[12:], uint32(len(blk.Data)))
		p += BlockRefHeaderSize
		p += copy(b[p:], blk.Image)
		p += copy(b[p:], blk.Data)
	}
	copy(b[p:], rec.Data)
	return b, crc32.Update(0, castagnoli, b[RecordHeaderSize:]), nil
}

// headerCRC extends the body CRC with the header fields.
func headerCRC(bodyCRC uint32, b []byte) uint32 {
	crc := crc32.Update(bodyCRC, castagnoli, b[0:4])
	return crc32.Update(crc, castagnoli, b[8:RecordHeaderSize])
}

// sealRecord stores PrevLSN and the CRC into an encoded record.
func sealRecord(b []byte, bodyCRC uint32, prev page.LSN) {
	binary.LittleEndian.PutUint64(b[8:], uint64(prev))
	binary.LittleEndian.PutUint32(b[4:], headerCRC(bodyCRC, b))
}

// checkRecordCRC reports whether the stored CRC of an encoded record matches.
func checkRecordCRC(b []byte) bool {
	crc := headerCRC(crc32.Update(0, castagnoli, b[RecordHeaderSize:]), b)
	return crc == binary.LittleEndian.Uint32(b[4:])
}

// decodeRecord parses an encoded record whose CRC has been verified. The
// returned record's slices alias b.
func decodeRecord(b []byte) (*Record, error) {
	le := binary.LittleEndian
	corrupt := func(format string, args ...any) (*Record, error) {
		return nil, fmt.Errorf("%w: record: "+format, append([]any{ErrCorrupt}, args...)...)
	}
	if len(b) < RecordHeaderSize || int(le.Uint32(b[0:])) != len(b) {
		return corrupt("bad length")
	}
	rec := &Record{
		XID:  le.Uint64(b[16:]),
		RM:   b[24],
		Info: b[25],
	}
	nblocks := int(le.Uint16(b[26:]))
	dataLen := int(le.Uint32(b[28:]))
	if nblocks > MaxBlockRefs {
		return corrupt("%d block references", nblocks)
	}
	p := RecordHeaderSize
	take := func(n int) ([]byte, bool) {
		if n < 0 || n > len(b)-p {
			return nil, false
		}
		s := b[p : p+n : p+n]
		p += n
		if n == 0 {
			s = nil
		}
		return s, true
	}
	if nblocks > 0 {
		rec.Blocks = make([]BlockRef, nblocks)
	}
	for i := range rec.Blocks {
		h, ok := take(BlockRefHeaderSize)
		if !ok {
			return corrupt("truncated block reference %d", i)
		}
		blk := &rec.Blocks[i]
		blk.Rel = smgr.RelFileID(le.Uint32(h[0:]))
		blk.Block = page.BlockNumber(le.Uint32(h[4:]))
		blk.Fork = smgr.Fork(h[8])
		flags := h[9]
		if !blk.Fork.Valid() || flags&^blockFlagImage != 0 || le.Uint16(h[10:]) != 0 {
			return corrupt("bad block reference %d header", i)
		}
		if flags&blockFlagImage != 0 {
			if blk.Image, ok = take(page.Size); !ok {
				return corrupt("truncated image in block %d", i)
			}
		}
		if blk.Data, ok = take(int(le.Uint32(h[12:]))); !ok {
			return corrupt("truncated data in block %d", i)
		}
	}
	var ok bool
	if rec.Data, ok = take(dataLen); !ok || p != len(b) {
		return corrupt("main data length mismatch")
	}
	return rec, nil
}
