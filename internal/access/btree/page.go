package btree

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
)

// Page kinds (page.Kind) of index pages. Heap pages are 1, FSM pages 2.
const (
	// PageKind is the kind of B+tree leaf and internal pages.
	PageKind uint16 = 3
	// MetaPageKind is the kind of the metapage (block 0).
	MetaPageKind uint16 = 4
)

// MetaBlock is the block number of the metapage.
const MetaBlock page.BlockNumber = 0

// ErrCorrupt is returned (wrapped) for index pages or WAL records that
// fail sanity checks.
var ErrCorrupt = errors.New("btree: corrupt index")

// Special space of tree pages (specialSize bytes, little-endian):
//
//	0  4 left sibling  (InvalidBlockNumber if leftmost)
//	4  4 right sibling (InvalidBlockNumber if rightmost)
//	8  4 level         (0 = leaf)
//	12 2 flags         (flagLeaf, flagIncompleteSplit)
//	14 2 reserved
const specialSize = 16

const (
	flagLeaf            uint16 = 1
	flagIncompleteSplit uint16 = 2
)

func spec(p page.Page) []byte { return p[page.Size-specialSize:] }

func pLeft(p page.Page) page.BlockNumber {
	return page.BlockNumber(binary.LittleEndian.Uint32(spec(p)[0:]))
}
func pRight(p page.Page) page.BlockNumber {
	return page.BlockNumber(binary.LittleEndian.Uint32(spec(p)[4:]))
}
func pLevel(p page.Page) uint32 { return binary.LittleEndian.Uint32(spec(p)[8:]) }
func pFlags(p page.Page) uint16 { return binary.LittleEndian.Uint16(spec(p)[12:]) }

func setLeft(p page.Page, b page.BlockNumber) {
	binary.LittleEndian.PutUint32(spec(p)[0:], uint32(b))
}
func setRight(p page.Page, b page.BlockNumber) {
	binary.LittleEndian.PutUint32(spec(p)[4:], uint32(b))
}
func setFlags(p page.Page, f uint16) { binary.LittleEndian.PutUint16(spec(p)[12:], f) }

func isLeaf(p page.Page) bool       { return pFlags(p)&flagLeaf != 0 }
func isRightmost(p page.Page) bool  { return pRight(p) == page.InvalidBlockNumber }
func isIncomplete(p page.Page) bool { return pFlags(p)&flagIncompleteSplit != 0 }

// hikeyOff is the offset of the high key on non-rightmost pages.
const hikeyOff page.OffsetNumber = 1

// firstData returns the offset of the first data item (PostgreSQL's
// P_FIRSTDATAKEY): 2 if the page has a high key, else 1.
func firstData(p page.Page) page.OffsetNumber {
	if isRightmost(p) {
		return 1
	}
	return 2
}

// initTreePage formats p as an empty tree page.
func initTreePage(p page.Page, level uint32, flags uint16, left, right page.BlockNumber) {
	page.Init(p, specialSize, PageKind)
	s := spec(p)
	binary.LittleEndian.PutUint32(s[0:], uint32(left))
	binary.LittleEndian.PutUint32(s[4:], uint32(right))
	binary.LittleEndian.PutUint32(s[8:], level)
	binary.LittleEndian.PutUint16(s[12:], flags)
}

// checkTreePage performs cheap sanity checks on a tree page.
func checkTreePage(p page.Page, blk page.BlockNumber) error {
	if p.IsNew() || p.Kind() != PageKind || p.SpecialOffset() != page.Size-specialSize {
		return fmt.Errorf("%w: block %d is not a btree page", ErrCorrupt, blk)
	}
	if (pLevel(p) == 0) != isLeaf(p) {
		return fmt.Errorf("%w: block %d: level %d with flags %#x", ErrCorrupt, blk, pLevel(p), pFlags(p))
	}
	return nil
}

// Metapage: page.Init'ed with MetaPageKind and a metaSize special space:
//
//	0  4 magic   (metaMagic)
//	4  4 version (metaVersion)
//	8  4 root block
//	12 4 root level
const (
	metaSize    = 16
	metaMagic   = 0x0BEE7EE5
	metaVersion = 1
)

func initMetaPage(p page.Page, root page.BlockNumber, level uint32) {
	page.Init(p, metaSize, MetaPageKind)
	s := p.Special()
	binary.LittleEndian.PutUint32(s[0:], metaMagic)
	binary.LittleEndian.PutUint32(s[4:], metaVersion)
	setMetaRoot(p, root, level)
}

func setMetaRoot(p page.Page, root page.BlockNumber, level uint32) {
	s := p.Special()
	binary.LittleEndian.PutUint32(s[8:], uint32(root))
	binary.LittleEndian.PutUint32(s[12:], level)
}

func readMeta(p page.Page) (root page.BlockNumber, level uint32, err error) {
	if p.IsNew() || p.Kind() != MetaPageKind || p.SpecialOffset() != page.Size-metaSize {
		return 0, 0, fmt.Errorf("%w: bad metapage", ErrCorrupt)
	}
	s := p.Special()
	if binary.LittleEndian.Uint32(s[0:]) != metaMagic || binary.LittleEndian.Uint32(s[4:]) != metaVersion {
		return 0, 0, fmt.Errorf("%w: bad metapage magic/version", ErrCorrupt)
	}
	return page.BlockNumber(binary.LittleEndian.Uint32(s[8:])), binary.LittleEndian.Uint32(s[12:]), nil
}

// Index tuples ("items"). All integers little-endian.
//
// Leaf tuple:
//
//	0 6 heap TID (block u32, offset u16)
//	6 2 item flags (0)
//	8 . key (see key.go)
//
// Pivot tuple (internal-page entry or high key):
//
//	0  6 heap TID of the separator key (key + TID is a complete,
//	     unique key, since the heap TID is the last key column)
//	6  2 item flags: itemPivot, itemMinusInf
//	8  4 downlink (child block; InvalidBlockNumber in high keys)
//	12 . key
//
// The first data item of every internal page is a "minus infinity" pivot
// (itemPivot|itemMinusInf, no key, zero TID): it compares below every key.
const (
	itemPivot    uint16 = 1
	itemMinusInf uint16 = 2

	leafHeader  = 8
	pivotHeader = 12
)

func itemTID(it []byte) tuple.TID {
	return tuple.TID{
		Block:  page.BlockNumber(binary.LittleEndian.Uint32(it[0:])),
		Offset: page.OffsetNumber(binary.LittleEndian.Uint16(it[4:])),
	}
}

func itemFlags(it []byte) uint16 { return binary.LittleEndian.Uint16(it[6:]) }
func isPivot(it []byte) bool     { return itemFlags(it)&itemPivot != 0 }
func isMinusInf(it []byte) bool  { return itemFlags(it)&itemMinusInf != 0 }
func downlink(it []byte) page.BlockNumber {
	return page.BlockNumber(binary.LittleEndian.Uint32(it[8:]))
}

// itemKey returns the encoded key of an item (nil for minus infinity).
func itemKey(it []byte) []byte {
	if isPivot(it) {
		return it[pivotHeader:]
	}
	return it[leafHeader:]
}

// validItem checks the structure of an item's header.
func validItem(it []byte) bool {
	if len(it) < leafHeader {
		return false
	}
	f := itemFlags(it)
	switch {
	case f == 0:
		return true
	case f == itemPivot:
		return len(it) >= pivotHeader
	case f == itemPivot|itemMinusInf:
		return len(it) == pivotHeader
	}
	return false
}

func makeLeafItem(tid tuple.TID, key []byte) []byte {
	it := make([]byte, leafHeader, leafHeader+len(key))
	tid.Encode(it)
	return append(it, key...)
}

// makePivot returns a pivot tuple with the key and TID of it (a leaf or
// pivot item, not minus infinity) and the given downlink.
func makePivot(it []byte, child page.BlockNumber) []byte {
	key := itemKey(it)
	p := make([]byte, pivotHeader, pivotHeader+len(key))
	copy(p, it[:6])
	binary.LittleEndian.PutUint16(p[6:], itemPivot)
	binary.LittleEndian.PutUint32(p[8:], uint32(child))
	return append(p, key...)
}

func makeMinusInf(child page.BlockNumber) []byte {
	p := make([]byte, pivotHeader)
	binary.LittleEndian.PutUint16(p[6:], itemPivot|itemMinusInf)
	binary.LittleEndian.PutUint32(p[8:], uint32(child))
	return p
}

func align8(n int) int { return (n + page.MaxAlign - 1) &^ (page.MaxAlign - 1) }

// itemSpace is the page space an item takes: aligned storage plus its line
// pointer.
func itemSpace(n int) int { return align8(n) + page.ItemIDSize }

// usableSpace is the space for items on an empty tree page.
const usableSpace = page.Size - page.HeaderSize - specialSize

// MaxItemSize is the largest leaf index tuple (8 bytes of header plus the
// encoded key). Like PostgreSQL's BTMaxItemSize it guarantees that three
// items (as pivots, which are 4 bytes larger) fit on a page, so a split
// always succeeds.
const MaxItemSize = ((usableSpace/3 - page.ItemIDSize) &^ (page.MaxAlign - 1)) - 8

// fits reports whether an item of n bytes can be added to p.
func fits(p page.Page, n int) bool { return p.FreeSpace() >= align8(n) }

// pageItems returns copies of the items of p from offset from on.
func pageItems(p page.Page, from page.OffsetNumber) [][]byte {
	max := p.MaxOffset()
	items := make([][]byte, 0, int(max)-int(from)+1)
	for o := from; o <= max; o++ {
		items = append(items, append([]byte(nil), p.Item(o)...))
	}
	return items
}
