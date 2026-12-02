// Package tuple implements the on-disk heap tuple format, modelled on
// PostgreSQL's htup_details.h but adapted to 64-bit transaction ids.
//
// # Layout
//
// All multi-byte integers are little-endian.
//
//	offset size field
//	     0    8 Xmin      inserting transaction id (0 = invalid)
//	     8    8 Xmax      deleting/locking transaction id (0 = invalid)
//	    16    4 Cmin      command id of the insert within Xmin
//	    20    4 Cmax      command id of the delete/lock within Xmax
//	    24    4 Ctid.Block   \ TID of this tuple, or of the newer
//	    28    2 Ctid.Offset  / version if the row was updated
//	    30    2 Infomask  flag bits, see Infomask*
//	    32    2 Natts     number of attributes stored in the tuple
//	    34    1 Hoff      offset of the user data (multiple of 8)
//	    35    - null bitmap, ceil(Natts/8) bytes, only if InfomaskHasNulls;
//	              bit i (byte i/8, bit i%8) set = attribute i is NOT NULL
//	     -    - zero padding up to Hoff
//	  Hoff    - attribute data
//
// Differences from PostgreSQL:
//
//   - Transaction ids are 64 bits wide, so there is no wraparound and no
//     freezing; 0 is the invalid xid.
//   - Cmin and Cmax are stored separately (no combo command ids), which
//     costs 4 bytes per tuple but removes the combo-cid cache.
//   - Natts has its own field instead of sharing t_infomask2 with flags.
//
// # Attribute data
//
// Non-NULL attributes are stored back to back in attribute order with NO
// alignment padding between them (PostgreSQL aligns each attribute to its
// typalign). Packing saves space and makes the format independent of the
// platform; the cost is that values cannot be read in place through
// aligned pointers, which Go does not do anyway (encoding/binary reads
// unaligned bytes). NULL attributes occupy no space.
//
//	boolean            1 byte, 0 or 1
//	integer            4 bytes
//	bigint             8 bytes
//	double precision   8 bytes, IEEE 754 bits
//	timestamp          8 bytes, microseconds since 2000-01-01
//	text, varchar      4-byte payload length + UTF-8 bytes (no TOAST,
//	                   no short 1-byte headers)
//
// A tuple may store fewer attributes than its descriptor has; the missing
// trailing attributes read as NULL. This lets ALTER TABLE ADD COLUMN (with
// no default) avoid rewriting the table.
package tuple

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Header field offsets.
const (
	offXmin     = 0
	offXmax     = 8
	offCmin     = 16
	offCmax     = 20
	offCtid     = 24
	offInfomask = 30
	offNatts    = 32
	offHoff     = 34
	offBitmap   = 35
)

// HeaderSize is the size of the fixed tuple header, excluding the null
// bitmap and padding. The minimal tuple (no nulls) has Hoff = 40.
const HeaderSize = offBitmap

// MaxAttrs is the maximum number of attributes in a tuple (as PostgreSQL's
// MaxHeapAttributeNumber). With it the header plus bitmap always fits the
// uint8 Hoff field.
const MaxAttrs = 1600

// MaxTupleSize is the largest tuple that fits on an empty page: the page
// size minus the 24-byte page header and one 4-byte line pointer, rounded
// down to a multiple of 8.
const MaxTupleSize = (page.Size - 24 - 4) &^ 7

// Errors returned by this package. Errors are wrapped with details; test
// with errors.Is.
var (
	// ErrTupleTooLarge is returned by Form when the tuple would exceed
	// MaxTupleSize.
	ErrTupleTooLarge = errors.New("tuple: row is too big")
	// ErrMismatch is returned by Form when the values do not match the
	// descriptor (count or types).
	ErrMismatch = errors.New("tuple: values do not match descriptor")
	// ErrCorrupt is returned when decoding a malformed or truncated tuple,
	// or one that is inconsistent with the descriptor.
	ErrCorrupt = errors.New("tuple: corrupt tuple")
)

// Infomask holds tuple flag bits, as PostgreSQL's t_infomask.
type Infomask uint16

// Infomask bits. Bits 8-15 are reserved for future use (e.g. lock modes,
// HOT flags).
const (
	// InfomaskHasNulls: the tuple has a null bitmap.
	InfomaskHasNulls Infomask = 1 << 0
	// InfomaskHasVarWidth: the tuple has variable-width attributes.
	InfomaskHasVarWidth Infomask = 1 << 1
	// InfomaskXminCommitted: hint bit, Xmin is known committed.
	InfomaskXminCommitted Infomask = 1 << 2
	// InfomaskXminInvalid: hint bit, Xmin is known aborted/invalid.
	InfomaskXminInvalid Infomask = 1 << 3
	// InfomaskXmaxCommitted: hint bit, Xmax is known committed.
	InfomaskXmaxCommitted Infomask = 1 << 4
	// InfomaskXmaxInvalid: hint bit, Xmax is invalid or known aborted.
	InfomaskXmaxInvalid Infomask = 1 << 5
	// InfomaskXmaxLockOnly: Xmax only locks the row, it did not delete or
	// update it.
	InfomaskXmaxLockOnly Infomask = 1 << 6
	// InfomaskUpdated: the row was updated and Ctid points to the newer
	// version.
	InfomaskUpdated Infomask = 1 << 7
)

// TIDSize is the encoded size of a TID.
const TIDSize = 6

// TID (tuple identifier) is the physical address of a tuple: block number
// and line pointer offset within the block.
type TID struct {
	Block  page.BlockNumber
	Offset page.OffsetNumber
}

// InvalidTID is a TID that refers to no tuple.
var InvalidTID = TID{Block: page.InvalidBlockNumber, Offset: page.InvalidOffsetNumber}

// IsValid reports whether t can refer to a tuple: the block number is not
// InvalidBlockNumber and the offset is not InvalidOffsetNumber.
func (t TID) IsValid() bool {
	return t.Block != page.InvalidBlockNumber && t.Offset != page.InvalidOffsetNumber
}

// String formats t like PostgreSQL's tidout: "(block,offset)".
func (t TID) String() string { return fmt.Sprintf("(%d,%d)", t.Block, t.Offset) }

// Compare orders TIDs by block, then offset; it returns -1, 0 or +1.
func (t TID) Compare(u TID) int {
	switch {
	case t.Block < u.Block:
		return -1
	case t.Block > u.Block:
		return 1
	case t.Offset < u.Offset:
		return -1
	case t.Offset > u.Offset:
		return 1
	}
	return 0
}

// Encode writes t into the first TIDSize bytes of dst (block uint32 LE,
// offset uint16 LE). It panics if len(dst) < TIDSize.
func (t TID) Encode(dst []byte) {
	_ = dst[TIDSize-1]
	binary.LittleEndian.PutUint32(dst, uint32(t.Block))
	binary.LittleEndian.PutUint16(dst[4:], uint16(t.Offset))
}

// DecodeTID reads a TID written by Encode. It returns an error if src is
// shorter than TIDSize.
func DecodeTID(src []byte) (TID, error) {
	if len(src) < TIDSize {
		return TID{}, fmt.Errorf("tuple: TID needs %d bytes, got %d", TIDSize, len(src))
	}
	return TID{
		Block:  page.BlockNumber(binary.LittleEndian.Uint32(src)),
		Offset: page.OffsetNumber(binary.LittleEndian.Uint16(src[4:])),
	}, nil
}

// Attribute describes one column of a relation.
type Attribute struct {
	Name   string
	Type   types.ID
	Typmod int32 // type modifier, e.g. varchar length; -1 if none
	// NotNull is informational for this package: Form accepts NULLs in
	// NOT NULL columns. Enforcing constraints is the executor's job, so
	// that it can report the proper SQLSTATE (23502) with the column name.
	NotNull bool
}

// Desc is a tuple descriptor: the ordered list of attributes of a relation.
type Desc struct {
	Attrs []Attribute
}

// NewDesc returns a descriptor with the given attributes.
func NewDesc(attrs ...Attribute) *Desc { return &Desc{Attrs: attrs} }

// Natts returns the number of attributes.
func (d *Desc) Natts() int { return len(d.Attrs) }

// Tuple is an encoded heap tuple. Header accessors read and write the
// underlying bytes in place (e.g. directly in a buffer page) without
// copying. They require len(t) >= HeaderSize and panic otherwise; call
// CheckHeader first on untrusted data.
type Tuple []byte

// Xmin returns the inserting transaction id.
func (t Tuple) Xmin() uint64 { return binary.LittleEndian.Uint64(t[offXmin:]) }

// SetXmin sets the inserting transaction id.
func (t Tuple) SetXmin(x uint64) { binary.LittleEndian.PutUint64(t[offXmin:], x) }

// Xmax returns the deleting or locking transaction id (0 if none).
func (t Tuple) Xmax() uint64 { return binary.LittleEndian.Uint64(t[offXmax:]) }

// SetXmax sets the deleting or locking transaction id.
func (t Tuple) SetXmax(x uint64) { binary.LittleEndian.PutUint64(t[offXmax:], x) }

// Cmin returns the inserting command id.
func (t Tuple) Cmin() uint32 { return binary.LittleEndian.Uint32(t[offCmin:]) }

// SetCmin sets the inserting command id.
func (t Tuple) SetCmin(c uint32) { binary.LittleEndian.PutUint32(t[offCmin:], c) }

// Cmax returns the deleting command id.
func (t Tuple) Cmax() uint32 { return binary.LittleEndian.Uint32(t[offCmax:]) }

// SetCmax sets the deleting command id.
func (t Tuple) SetCmax(c uint32) { binary.LittleEndian.PutUint32(t[offCmax:], c) }

// Ctid returns the TID of this tuple or of its newer version.
func (t Tuple) Ctid() TID {
	return TID{
		Block:  page.BlockNumber(binary.LittleEndian.Uint32(t[offCtid:])),
		Offset: page.OffsetNumber(binary.LittleEndian.Uint16(t[offCtid+4:])),
	}
}

// SetCtid sets the ctid field.
func (t Tuple) SetCtid(tid TID) { tid.Encode(t[offCtid : offCtid+TIDSize]) }

// Infomask returns the flag bits.
func (t Tuple) Infomask() Infomask { return Infomask(binary.LittleEndian.Uint16(t[offInfomask:])) }

// SetInfomask replaces all flag bits.
func (t Tuple) SetInfomask(m Infomask) { binary.LittleEndian.PutUint16(t[offInfomask:], uint16(m)) }

// SetInfomaskBits sets the given flag bits, leaving the others unchanged.
func (t Tuple) SetInfomaskBits(m Infomask) { t.SetInfomask(t.Infomask() | m) }

// ClearInfomaskBits clears the given flag bits, leaving the others unchanged.
func (t Tuple) ClearInfomaskBits(m Infomask) { t.SetInfomask(t.Infomask() &^ m) }

// HasInfomaskBits reports whether all of the given flag bits are set.
func (t Tuple) HasInfomaskBits(m Infomask) bool { return t.Infomask()&m == m }

// Natts returns the number of attributes stored in the tuple.
func (t Tuple) Natts() int { return int(binary.LittleEndian.Uint16(t[offNatts:])) }

// Hoff returns the offset of the attribute data.
func (t Tuple) Hoff() int { return int(t[offHoff]) }

// HasNulls reports whether the tuple has a null bitmap.
func (t Tuple) HasNulls() bool { return t.Infomask()&InfomaskHasNulls != 0 }

// Data returns the attribute data area t[Hoff:]. Call CheckHeader first on
// untrusted data.
func (t Tuple) Data() []byte { return t[t.Hoff():] }

// AttIsNull reports whether stored attribute i (0-based) is NULL according
// to the null bitmap. Attributes at or beyond Natts are reported NULL.
// Call CheckHeader first on untrusted data.
func (t Tuple) AttIsNull(i int) bool {
	if i < 0 || i >= t.Natts() {
		return true
	}
	return t.HasNulls() && t[offBitmap+i/8]&(1<<(i%8)) == 0
}

func bitmapLen(natts int) int { return (natts + 7) / 8 }

func align8(n int) int { return (n + 7) &^ 7 }

// headerLen returns Hoff for a tuple with natts attributes.
func headerLen(natts int, hasNulls bool) int {
	n := HeaderSize
	if hasNulls {
		n += bitmapLen(natts)
	}
	return align8(n)
}

// CheckHeader validates the header of untrusted bytes: the length covers
// the header, Natts does not exceed MaxAttrs, and Hoff is exactly the
// offset implied by Natts and InfomaskHasNulls and lies within t. After it
// succeeds, all header accessors are safe to call.
func (t Tuple) CheckHeader() error {
	if len(t) < HeaderSize {
		return fmt.Errorf("%w: length %d shorter than header (%d)", ErrCorrupt, len(t), HeaderSize)
	}
	natts := t.Natts()
	if natts > MaxAttrs {
		return fmt.Errorf("%w: natts %d exceeds %d", ErrCorrupt, natts, MaxAttrs)
	}
	want := headerLen(natts, t.HasNulls())
	if hoff := t.Hoff(); hoff != want {
		return fmt.Errorf("%w: hoff %d, expected %d", ErrCorrupt, hoff, want)
	}
	if want > len(t) {
		return fmt.Errorf("%w: hoff %d beyond tuple length %d", ErrCorrupt, want, len(t))
	}
	return nil
}
