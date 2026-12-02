// Package wal implements the storage layer of the write-ahead log: appending
// records, making them durable, and reading them back. It follows
// PostgreSQL's redo-only, physiological WAL design; resource-manager
// specific redo logic lives elsewhere and only sees the generic Record.
//
// # LSNs and segments
//
// An LSN (page.LSN) is a byte position in the logical log stream. The stream
// is stored in segment files of Options.SegmentSize bytes (a power of two,
// 16 MiB by default) in one directory. Segment i is named by i as 16
// upper-case hex digits and covers LSNs [i*SegmentSize, (i+1)*SegmentSize):
// the byte at LSN x lives at offset x%SegmentSize of segment x/SegmentSize.
//
// Every segment starts with a SegmentHeaderSize-byte header (little-endian):
//
//	off size field
//	0   4    magic 0x57414C31 ("1LAW" little-endian)
//	4   4    CRC32C of bytes [0,4) and [8,40)
//	8   2    format version (1)
//	10  2    reserved (0)
//	12  4    segment size
//	16  4    RemLen: bytes of a record continued from the previous segment
//	20  4    reserved (0)
//	24  8    segment number
//	32  8    PrevLSN: start of the last record that began before the first
//	         record beginning in this segment
//
// The segment number and size let readers reject stale, renamed or
// misconfigured files. RemLen and PrevLSN let a reader start at the
// beginning of any segment (Open without a start LSN starts at the oldest
// one) without reading older segments.
//
// # Records
//
// A record is laid out as (little-endian):
//
//	RecordHeaderSize (32) bytes:
//	  0  4  TotLen  total record length including this header
//	  4  4  CRC     CRC32C of everything after the header, then bytes [0,4)
//	                and [8,32) of the header
//	  8  8  PrevLSN start LSN of the previous record (0 for the first)
//	  16 8  XID
//	  24 1  RM
//	  25 1  Info
//	  26 2  number of block references
//	  28 4  length of the main data
//	per block reference, BlockRefHeaderSize (16) bytes:
//	  0  4  relation (smgr.RelFileID)
//	  4  4  block number
//	  8  1  fork
//	  9  1  flags (1 = has full-page image)
//	  10 2  reserved (0)
//	  12 4  length of the per-block data
//	followed by the image (page.Size bytes, if flagged) and the block data;
//	then the main data.
//
// Records are packed back to back with no alignment. A record never starts
// with fewer than RecordHeaderSize bytes left in its segment: the remainder
// is zero padding and the record starts after the next segment header. A
// record that does not fit in the rest of its segment continues after the
// header of the next segment (as PostgreSQL's continuation records do), so
// records may be larger than a segment; they are limited only by
// MaxRecordSize (64 MiB).
//
// The start LSN of a record is the position of its first header byte. Its
// end LSN is the position just past its last byte (this may be exactly a
// segment boundary). By convention callers stamp a modified page with the
// END LSN of the record describing the modification: the WAL-before-data
// rule then becomes "Flush(pageLSN) before writing the page", and redo
// applies a record to a page only if the page LSN is below the record's end.
//
// # End of log
//
// The log ends at the first record that is not valid: a header with an
// impossible length (including an all-zero header), a PrevLSN that does not
// match the previous record, a missing or invalid segment (header), a
// short read, or a CRC mismatch. A torn tail left by a crash looks exactly
// like this, and so does corruption in the middle of the log: the two cannot
// be distinguished, so everything after the first invalid record is ignored.
//
// When a Log is opened it finds that end, then makes it the durable end:
// later segment files are deleted and the segment holding the end is
// truncated there, and the remaining segments are fsynced. Only then is new
// WAL appended. This guarantees that stale bytes from before a crash — which
// may contain records that are individually valid and even line up with the
// new records' PrevLSN chain — can never reappear after the end of the new
// log in a later crash.
//
// # Durability and failure
//
// Insert only copies a record into the in-memory WAL buffer (writing the
// buffer out to the OS, without fsync, when it is full). Flush writes and
// fsyncs. Concurrent Flush calls are coalesced (group commit): one caller
// becomes the leader, writes and fsyncs everything inserted so far, and the
// others find their LSN already flushed.
//
// A failed write or fsync is fatal: the Log enters a failed state and every
// later operation returns an error wrapping ErrFailed. Retrying fsync is not
// safe: after a failed fsync, Linux (and other kernels) may mark the dirty
// pages clean or drop them and report the error only once, so a retried
// fsync can succeed although the data never reached the disk ("fsyncgate",
// PostgreSQL 2018). The only safe recovery is to restart and replay the WAL
// from what is actually on disk, which is what PostgreSQL does by PANICking.
package wal
