package page

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// Page header layout (HeaderSize = 24 bytes, all integers little-endian):
//
//	offset size field
//	0      8    LSN      LSN of the last WAL record that modified the page
//	8      4    Checksum CRC32C (Castagnoli) of the page, see SetChecksum
//	12     2    Flags    PageFlags (FlagHasFreeLines, FlagPageFull, FlagAllVisible)
//	14     2    Lower    end of the line pointer array (offset of first free byte)
//	16     2    Upper    start of item storage (offset of last free byte + 1)
//	18     2    Special  start of the special space (Size if there is none)
//	20     2    Version  page layout version, currently LayoutVersion
//	22     2    Kind     page kind, free for use by access methods
//
// The header is followed by an array of 4-byte line pointers (ItemIDs)
// growing towards the end of the page; items are stored from Upper downward,
// each starting at a MaxAlign-aligned offset. The special space occupies
// [Special, Size):
//
//	+--------+----------------+--------- free ---------+---------+---------+
//	| header | ItemID ItemID  | ->                  <- | items   | special |
//	+--------+----------------+------------------------+---------+---------+
//	0        24               Lower                    Upper     Special   Size
//
// A page consisting entirely of zero bytes is "new" (IsNew): it was never
// initialized, e.g. a freshly extended relation block. Such a page is valid
// for VerifyHeader and VerifyChecksum but must be Init'ed before use.
const (
	offLSN      = 0
	offChecksum = 8
	offFlags    = 12
	offLower    = 14
	offUpper    = 16
	offSpecial  = 18
	offVersion  = 20
	offKind     = 22
)

// HeaderSize is the size of the page header in bytes.
const HeaderSize = 24

// ItemIDSize is the size of one line pointer in bytes.
const ItemIDSize = 4

// MaxAlign is the alignment of item start offsets and of the special space.
const MaxAlign = 8

// LayoutVersion is the current page layout version stored in the header.
const LayoutVersion = 1

// MaxLinePointers is an upper bound on the number of line pointers a page
// can hold.
const MaxLinePointers = (Size - HeaderSize) / ItemIDSize

// MaxItemSize is the largest item that fits on an empty page without
// special space (together with its line pointer).
const MaxItemSize = Size - (HeaderSize+ItemIDSize+MaxAlign-1)/MaxAlign*MaxAlign

// maxItemField is the largest value representable in the 15-bit offset and
// length fields of a line pointer.
const maxItemField = 1<<15 - 1

// Sentinel errors returned by page operations.
var (
	// ErrNoSpace is returned when an item does not fit on the page.
	ErrNoSpace = errors.New("page: not enough free space")
	// ErrItemTooLarge is returned for items larger than MaxItemSize.
	ErrItemTooLarge = errors.New("page: item too large")
	// ErrEmptyItem is returned when adding a zero-length item.
	ErrEmptyItem = errors.New("page: empty item")
	// ErrInvalidOffset is returned for an offset number that cannot be used
	// for the requested operation.
	ErrInvalidOffset = errors.New("page: invalid offset number")
	// ErrSlotInUse is returned by AddItemAt when the target line pointer is
	// in use and overwrite was not requested.
	ErrSlotInUse = errors.New("page: line pointer in use")
	// ErrCorrupt is returned (wrapped) when a page fails sanity checks.
	ErrCorrupt = errors.New("page: corrupt page")
)

// PageFlags are bit flags stored in the page header.
type PageFlags uint16

// Page flags.
const (
	// FlagHasFreeLines is a hint that there are LPUnused line pointers
	// before MaxOffset. It may be set spuriously but is never left clear
	// while MarkUnused/SetItemID created an unused slot.
	FlagHasFreeLines PageFlags = 1 << iota
	// FlagPageFull is a hint that a recent attempt to add an item failed.
	FlagPageFull
	// FlagAllVisible means all tuples on the page are visible to everyone.
	FlagAllVisible

	knownFlags = FlagHasFreeLines | FlagPageFull | FlagAllVisible
)

// LPFlags is the state of a line pointer (2 bits).
type LPFlags uint8

// Line pointer states, as in PostgreSQL's ItemIdData.lp_flags.
const (
	// LPUnused means the line pointer is free (length is always 0).
	LPUnused LPFlags = 0
	// LPNormal means the line pointer points to an item (length > 0).
	LPNormal LPFlags = 1
	// LPRedirect means Offset holds the OffsetNumber the slot redirects to
	// (length is 0).
	LPRedirect LPFlags = 2
	// LPDead means the item is dead; it may or may not still have storage.
	LPDead LPFlags = 3
)

// ItemID is a decoded line pointer. On the page it is packed into a
// little-endian uint32: bits 0..14 Offset, bits 15..16 Flags, bits 17..31 Len.
type ItemID struct {
	// Offset is the byte offset of the item within the page, or the target
	// OffsetNumber for LPRedirect.
	Offset uint16
	// Len is the unaligned item length in bytes (0 = no storage).
	Len uint16
	// Flags is the line pointer state.
	Flags LPFlags
}

// IsUsed reports whether the line pointer is not LPUnused.
func (id ItemID) IsUsed() bool { return id.Flags != LPUnused }

// IsNormal reports whether the line pointer is LPNormal.
func (id ItemID) IsNormal() bool { return id.Flags == LPNormal }

// IsDead reports whether the line pointer is LPDead.
func (id ItemID) IsDead() bool { return id.Flags == LPDead }

// IsRedirect reports whether the line pointer is LPRedirect.
func (id ItemID) IsRedirect() bool { return id.Flags == LPRedirect }

// HasStorage reports whether the line pointer references item bytes.
func (id ItemID) HasStorage() bool {
	return (id.Flags == LPNormal || id.Flags == LPDead) && id.Len != 0
}

// RedirectTarget returns the offset number a redirect line pointer points to.
func (id ItemID) RedirectTarget() OffsetNumber { return OffsetNumber(id.Offset) }

func (id ItemID) encode() uint32 {
	return uint32(id.Offset)&maxItemField | uint32(id.Flags&3)<<15 | uint32(id.Len)&maxItemField<<17
}

func decodeItemID(v uint32) ItemID {
	return ItemID{
		Offset: uint16(v & maxItemField),
		Flags:  LPFlags(v >> 15 & 3),
		Len:    uint16(v >> 17),
	}
}

// Page is a slotted page backed by a byte slice of exactly Size bytes. All
// methods operate in place without allocating. A Page performs no internal
// synchronization; callers (the buffer manager) must provide latching.
//
// Methods other than VerifyHeader, Verify, VerifyChecksum and IsNew assume a
// page that has been initialized and verified; on a corrupt page they may
// panic. Methods taking an OffsetNumber panic if it is outside
// [FirstOffsetNumber, MaxOffset()] unless documented otherwise; this is
// treated as a programmer error.
type Page []byte

func align(n int) int { return (n + MaxAlign - 1) &^ (MaxAlign - 1) }

func (p Page) u16(off int) uint16       { return binary.LittleEndian.Uint16(p[off:]) }
func (p Page) setU16(off int, v uint16) { binary.LittleEndian.PutUint16(p[off:], v) }

// Init formats p as an empty page with specialSize bytes (rounded up to
// MaxAlign) of special space at the end and the given page kind. It panics if
// len(p) != Size or specialSize is out of range.
func Init(p Page, specialSize int, kind uint16) {
	if len(p) != Size {
		panic(fmt.Sprintf("page: Init on slice of length %d", len(p)))
	}
	if specialSize < 0 || align(specialSize) > Size-align(HeaderSize) {
		panic(fmt.Sprintf("page: invalid special size %d", specialSize))
	}
	specialSize = align(specialSize)
	clear(p)
	p.setU16(offLower, HeaderSize)
	p.setU16(offUpper, uint16(Size-specialSize))
	p.setU16(offSpecial, uint16(Size-specialSize))
	p.setU16(offVersion, LayoutVersion)
	p.setU16(offKind, kind)
}

// IsNew reports whether the page consists entirely of zero bytes, i.e. was
// never initialized.
func (p Page) IsNew() bool {
	for i := 0; i+8 <= len(p); i += 8 {
		if binary.LittleEndian.Uint64(p[i:]) != 0 {
			return false
		}
	}
	for i := len(p) &^ 7; i < len(p); i++ {
		if p[i] != 0 {
			return false
		}
	}
	return true
}

// LSN returns the LSN of the last WAL record that modified the page.
func (p Page) LSN() LSN { return LSN(binary.LittleEndian.Uint64(p[offLSN:])) }

// SetLSN sets the page LSN.
func (p Page) SetLSN(lsn LSN) { binary.LittleEndian.PutUint64(p[offLSN:], uint64(lsn)) }

// Checksum returns the checksum stored in the header.
func (p Page) Checksum() uint32 { return binary.LittleEndian.Uint32(p[offChecksum:]) }

// Flags returns the page flags.
func (p Page) Flags() PageFlags { return PageFlags(p.u16(offFlags)) }

// SetFlags replaces the page flags.
func (p Page) SetFlags(f PageFlags) { p.setU16(offFlags, uint16(f)) }

// HasFlag reports whether all bits of f are set.
func (p Page) HasFlag(f PageFlags) bool { return p.Flags()&f == f }

// Lower returns the offset of the end of the line pointer array.
func (p Page) Lower() int { return int(p.u16(offLower)) }

// Upper returns the offset of the start of item storage.
func (p Page) Upper() int { return int(p.u16(offUpper)) }

// SpecialOffset returns the offset of the special space (Size if none).
func (p Page) SpecialOffset() int { return int(p.u16(offSpecial)) }

// Special returns the special space, aliasing the page.
func (p Page) Special() []byte { return p[p.SpecialOffset():Size:Size] }

// Version returns the page layout version.
func (p Page) Version() uint16 { return p.u16(offVersion) }

// Kind returns the access-method specific page kind.
func (p Page) Kind() uint16 { return p.u16(offKind) }

// SetKind sets the access-method specific page kind.
func (p Page) SetKind(k uint16) { p.setU16(offKind, k) }

// MaxOffset returns the number of line pointers on the page, i.e. the
// highest valid OffsetNumber (0 if the page has none).
func (p Page) MaxOffset() OffsetNumber {
	l := p.Lower()
	if l <= HeaderSize {
		return 0
	}
	return OffsetNumber((l - HeaderSize) / ItemIDSize)
}

// ExactFreeSpace returns Upper-Lower: the number of free bytes between the
// line pointer array and item storage.
func (p Page) ExactFreeSpace() int {
	if s := p.Upper() - p.Lower(); s > 0 {
		return s
	}
	return 0
}

// FreeSpace returns the free space available for a new item, reserving room
// for one new line pointer (PostgreSQL PageGetFreeSpace). Never negative.
func (p Page) FreeSpace() int {
	if s := p.Upper() - p.Lower() - ItemIDSize; s > 0 {
		return s
	}
	return 0
}

func (p Page) lpPos(off OffsetNumber) int {
	if off < FirstOffsetNumber || off > p.MaxOffset() {
		panic(fmt.Sprintf("page: offset number %d out of range [1,%d]", off, p.MaxOffset()))
	}
	return HeaderSize + int(off-1)*ItemIDSize
}

// ItemID returns the line pointer at off. It panics if off is out of range.
func (p Page) ItemID(off OffsetNumber) ItemID {
	return decodeItemID(binary.LittleEndian.Uint32(p[p.lpPos(off):]))
}

// SetItemID overwrites the line pointer at off. It does not move item
// storage. Setting an LPUnused line pointer sets FlagHasFreeLines. It panics
// if off is out of range or a field does not fit in 15 bits.
func (p Page) SetItemID(off OffsetNumber, id ItemID) {
	if id.Offset > maxItemField || id.Len > maxItemField || id.Flags > LPDead {
		panic(fmt.Sprintf("page: invalid ItemID %+v", id))
	}
	binary.LittleEndian.PutUint32(p[p.lpPos(off):], id.encode())
	if id.Flags == LPUnused {
		p.SetFlags(p.Flags() | FlagHasFreeLines)
	}
}

// MarkDead marks the line pointer at off LPDead, keeping its storage (like
// PostgreSQL's ItemIdMarkDead).
func (p Page) MarkDead(off OffsetNumber) {
	id := p.ItemID(off)
	id.Flags = LPDead
	p.SetItemID(off, id)
}

// SetDead marks the line pointer at off LPDead without storage (like
// PostgreSQL's ItemIdSetDead); the space is reclaimed by
// RepairFragmentation.
func (p Page) SetDead(off OffsetNumber) {
	p.SetItemID(off, ItemID{Flags: LPDead})
}

// SetRedirect turns the line pointer at off into a redirect to target,
// dropping its storage.
func (p Page) SetRedirect(off, target OffsetNumber) {
	p.SetItemID(off, ItemID{Offset: uint16(target), Flags: LPRedirect})
}

// MarkUnused frees the line pointer at off and sets FlagHasFreeLines. Its
// storage becomes a hole that RepairFragmentation reclaims.
func (p Page) MarkUnused(off OffsetNumber) {
	p.SetItemID(off, ItemID{})
}

// Item returns the bytes of the item at off, aliasing the page (no copy). It
// returns nil if the line pointer has no storage (unused, redirect, or dead
// without storage). It panics if off is out of range.
func (p Page) Item(off OffsetNumber) []byte {
	id := p.ItemID(off)
	if !id.HasStorage() {
		return nil
	}
	start := int(id.Offset)
	end := start + int(id.Len)
	return p[start:end:end]
}

func (p Page) checkItem(item []byte) error {
	if len(item) == 0 {
		return ErrEmptyItem
	}
	if len(item) > MaxItemSize {
		return ErrItemTooLarge
	}
	return nil
}

// AddItem stores item on the page and returns its offset number. If
// FlagHasFreeLines is set, the first LPUnused line pointer is reused
// (clearing the hint if none is found); otherwise a new line pointer is
// appended. Returns ErrEmptyItem, ErrItemTooLarge or ErrNoSpace.
func (p Page) AddItem(item []byte) (OffsetNumber, error) {
	if err := p.checkItem(item); err != nil {
		return InvalidOffsetNumber, err
	}
	maxOff := p.MaxOffset()
	off := maxOff + 1
	if p.HasFlag(FlagHasFreeLines) {
		for o := FirstOffsetNumber; o <= maxOff; o++ {
			if !p.ItemID(o).IsUsed() {
				off = o
				break
			}
		}
		if off > maxOff {
			p.SetFlags(p.Flags() &^ FlagHasFreeLines)
		}
	}
	if err := p.place(item, off); err != nil {
		return InvalidOffsetNumber, err
	}
	return off, nil
}

// AddItemAt stores item at line pointer off, for deterministic placement
// during WAL redo. off must be an existing line pointer or MaxOffset()+1
// (which appends a new one); otherwise ErrInvalidOffset is returned. If the
// existing line pointer is in use and overwrite is false, ErrSlotInUse is
// returned; with overwrite the line pointer is replaced and its old storage
// (if any) becomes a hole reclaimed by RepairFragmentation. Line pointers are
// never shuffled. Item storage is allocated exactly as in AddItem, so the
// same sequence of operations produces byte-identical pages.
func (p Page) AddItemAt(item []byte, off OffsetNumber, overwrite bool) error {
	if err := p.checkItem(item); err != nil {
		return err
	}
	maxOff := p.MaxOffset()
	if off < FirstOffsetNumber || off > maxOff+1 {
		return ErrInvalidOffset
	}
	if off <= maxOff && !overwrite && p.ItemID(off).IsUsed() {
		return ErrSlotInUse
	}
	return p.place(item, off)
}

// place stores item at off, where off is in [1, MaxOffset()+1].
func (p Page) place(item []byte, off OffsetNumber) error {
	lower := p.Lower()
	if off > p.MaxOffset() {
		if off > MaxLinePointers {
			return ErrNoSpace
		}
		lower += ItemIDSize
	}
	upper := p.Upper() - align(len(item))
	if upper < lower {
		return ErrNoSpace
	}
	copy(p[upper:], item)
	p.setU16(offUpper, uint16(upper))
	p.setU16(offLower, uint16(lower))
	binary.LittleEndian.PutUint32(p[p.lpPos(off):], ItemID{
		Offset: uint16(upper), Len: uint16(len(item)), Flags: LPNormal,
	}.encode())
	return nil
}

type itemRef struct {
	idx    uint16 // line pointer index (0-based)
	offset uint16
	length uint16
}

// RepairFragmentation compacts item storage so that all items with storage
// are contiguous directly below the special space, eliminating holes left by
// unused, redirected or storage-less dead line pointers and by overwritten
// items. OffsetNumbers stay stable; trailing unused line pointers are not
// truncated. The freed region is zeroed. FlagHasFreeLines is set iff any
// line pointer is LPUnused. If the line pointers are inconsistent (items out
// of bounds or overlapping), ErrCorrupt is returned and the page is left
// unchanged.
func (p Page) RepairFragmentation() error {
	if err := p.VerifyHeader(); err != nil {
		return err
	}
	if p.IsNew() {
		return fmt.Errorf("%w: page is not initialized", ErrCorrupt)
	}
	var buf [MaxLinePointers]itemRef
	refs := buf[:0]
	maxOff := p.MaxOffset()
	hasFree := false
	upper, special := p.Upper(), p.SpecialOffset()
	for o := FirstOffsetNumber; o <= maxOff; o++ {
		id := p.ItemID(o)
		if !id.IsUsed() {
			hasFree = true
		}
		if !id.HasStorage() {
			continue
		}
		if int(id.Offset) < upper || int(id.Offset)+int(id.Len) > special {
			return fmt.Errorf("%w: item %d out of bounds", ErrCorrupt, o)
		}
		refs = append(refs, itemRef{idx: uint16(o - 1), offset: id.Offset, length: id.Len})
	}
	slices.SortFunc(refs, func(a, b itemRef) int { return int(b.offset) - int(a.offset) })
	for i := 1; i < len(refs); i++ {
		if int(refs[i].offset)+int(refs[i].length) > int(refs[i-1].offset) {
			return fmt.Errorf("%w: overlapping items", ErrCorrupt)
		}
	}
	// Items are processed from the highest offset down; each moves to an
	// offset >= its current one, so copy never clobbers an unmoved item.
	newUpper := special
	for _, r := range refs {
		newUpper -= align(int(r.length))
		copy(p[newUpper:newUpper+int(r.length)], p[r.offset:int(r.offset)+int(r.length)])
		pos := HeaderSize + int(r.idx)*ItemIDSize
		id := decodeItemID(binary.LittleEndian.Uint32(p[pos:]))
		id.Offset = uint16(newUpper)
		binary.LittleEndian.PutUint32(p[pos:], id.encode())
	}
	clear(p[p.Lower():newUpper])
	// Zero alignment padding after each item so the page content is fully
	// determined by its items.
	for i := range refs {
		pos := HeaderSize + int(refs[i].idx)*ItemIDSize
		id := decodeItemID(binary.LittleEndian.Uint32(p[pos:]))
		end := int(id.Offset) + int(id.Len)
		clear(p[end : int(id.Offset)+align(int(id.Len))])
	}
	p.setU16(offUpper, uint16(newUpper))
	if hasFree {
		p.SetFlags(p.Flags() | FlagHasFreeLines)
	} else {
		p.SetFlags(p.Flags() &^ FlagHasFreeLines)
	}
	return nil
}

// VerifyHeader performs sanity checks on the page header and returns an
// error wrapping ErrCorrupt if they fail. An all-zero (IsNew) page is valid.
// It never panics.
func (p Page) VerifyHeader() error {
	if len(p) != Size {
		return fmt.Errorf("%w: page length %d", ErrCorrupt, len(p))
	}
	lower, upper, special := p.Lower(), p.Upper(), p.SpecialOffset()
	if upper == 0 && p.IsNew() {
		return nil
	}
	switch {
	case p.Version() != LayoutVersion:
		return fmt.Errorf("%w: layout version %d", ErrCorrupt, p.Version())
	case p.Flags()&^knownFlags != 0:
		return fmt.Errorf("%w: unknown flags %#x", ErrCorrupt, uint16(p.Flags()))
	case lower < HeaderSize || lower > upper || upper > special || special > Size:
		return fmt.Errorf("%w: bad bounds lower=%d upper=%d special=%d", ErrCorrupt, lower, upper, special)
	case (lower-HeaderSize)%ItemIDSize != 0:
		return fmt.Errorf("%w: misaligned lower %d", ErrCorrupt, lower)
	case upper%MaxAlign != 0 || special%MaxAlign != 0:
		return fmt.Errorf("%w: misaligned upper=%d special=%d", ErrCorrupt, upper, special)
	}
	return nil
}

// Verify runs VerifyHeader and additionally checks every line pointer:
// items with storage must be aligned and lie within [Upper, Special), normal
// items must have storage, and unused/redirect line pointers must have none
// (redirect targets must be valid offsets). It never panics.
func (p Page) Verify() error {
	if err := p.VerifyHeader(); err != nil {
		return err
	}
	if p.IsNew() {
		return nil
	}
	upper, special := p.Upper(), p.SpecialOffset()
	maxOff := p.MaxOffset()
	for o := FirstOffsetNumber; o <= maxOff; o++ {
		id := p.ItemID(o)
		switch id.Flags {
		case LPUnused:
			if id.Len != 0 || id.Offset != 0 {
				return fmt.Errorf("%w: unused item %d has storage", ErrCorrupt, o)
			}
		case LPRedirect:
			if id.Len != 0 || id.Offset == 0 || OffsetNumber(id.Offset) > maxOff {
				return fmt.Errorf("%w: bad redirect at %d", ErrCorrupt, o)
			}
		case LPNormal, LPDead:
			if id.Len == 0 {
				if id.Flags == LPNormal {
					return fmt.Errorf("%w: normal item %d without storage", ErrCorrupt, o)
				}
				continue
			}
			if int(id.Offset) < upper || int(id.Offset)+int(id.Len) > special || id.Offset%MaxAlign != 0 {
				return fmt.Errorf("%w: item %d out of bounds (off=%d len=%d)", ErrCorrupt, o, id.Offset, id.Len)
			}
		}
	}
	return nil
}
