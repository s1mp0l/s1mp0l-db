// Package page implements the on-disk page format: a PostgreSQL-like slotted
// page with a header, line pointers growing forward and items growing
// backward from the end of the page.
package page

// Size is the size of every page in bytes.
const Size = 8192

// BlockNumber identifies a page within a relation fork (0-based).
type BlockNumber uint32

// InvalidBlockNumber is a sentinel for "no block".
const InvalidBlockNumber BlockNumber = ^BlockNumber(0)

// OffsetNumber identifies a line pointer within a page. It is 1-based;
// 0 is InvalidOffsetNumber.
type OffsetNumber uint16

// InvalidOffsetNumber is a sentinel for "no item".
const InvalidOffsetNumber OffsetNumber = 0

// FirstOffsetNumber is the first valid offset number on a page.
const FirstOffsetNumber OffsetNumber = 1

// LSN is a log sequence number: a byte position in the write-ahead log.
type LSN uint64

// InvalidLSN is the zero LSN.
const InvalidLSN LSN = 0
