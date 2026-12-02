package page

import (
	"encoding/binary"
	"hash/crc32"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

var zeroChecksum [4]byte

// blockMix is multiplied with the block number before it is folded into the
// checksum. It is odd, so the mapping from block number to mix value is a
// bijection: the same page content checksummed for two different blocks
// always yields two different checksums.
const blockMix = 0x9E3779B1

// ComputeChecksum returns the checksum of p as if stored in block blk: the
// CRC32C of the page with the checksum field treated as zero, XORed with a
// bijective mix of the block number. It does not modify p. It panics if
// len(p) != Size.
func (p Page) ComputeChecksum(blk BlockNumber) uint32 {
	_ = p[Size-1]
	crc := crc32.Update(0, castagnoli, p[:offChecksum])
	crc = crc32.Update(crc, castagnoli, zeroChecksum[:])
	crc = crc32.Update(crc, castagnoli, p[offChecksum+4:Size])
	return crc ^ uint32(blk)*blockMix
}

// SetChecksum computes the page checksum for block blk and stores it in the
// header. Call it immediately before writing the page to disk.
func (p Page) SetChecksum(blk BlockNumber) {
	binary.LittleEndian.PutUint32(p[offChecksum:], p.ComputeChecksum(blk))
}

// VerifyChecksum reports whether the stored checksum matches the page
// content and block number blk. An all-zero (IsNew) page verifies
// successfully. It never panics; a slice of the wrong length fails.
func (p Page) VerifyChecksum(blk BlockNumber) bool {
	if len(p) != Size {
		return false
	}
	if p.Checksum() == p.ComputeChecksum(blk) {
		return true
	}
	return p.IsNew()
}
