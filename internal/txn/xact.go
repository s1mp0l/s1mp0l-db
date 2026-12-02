package txn

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/txn/clog"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// Info values of RMXact records.
//
//   - InfoCommit, InfoAbort: wal.Record.XID is the transaction; block
//     reference 0 is its commit-log page (see clog.SetStatus); the main
//     data is the time (Unix nanoseconds, 8 bytes little-endian). Redo
//     sets the commit-log status.
//   - InfoNextXID: main data is an 8-byte XID limit: no XID at or above it
//     has been handed out. Redo advances the recovered next XID to it.
//   - InfoNextOID: main data is an 8-byte OID limit, likewise (PostgreSQL's
//     XLOG_NEXTOID, which lives in RMXLog there).
const (
	InfoCommit  uint8 = 0x10
	InfoAbort   uint8 = 0x20
	InfoNextXID uint8 = 0x30
	InfoNextOID uint8 = 0x40
)

func u64(v uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, v)
	return b
}

// RegisterRM registers the resource managers of this package in reg:
// RMXact (commit/abort/id-limit records) and RMClog (commit-log pages).
func RegisterRM(reg *xlog.Registry) error {
	if err := reg.Register(xlog.RMXact, XactRM{}); err != nil {
		return err
	}
	return clog.RegisterRM(reg)
}

// XactRM is the RMXact resource manager.
type XactRM struct{}

// Name returns "xact".
func (XactRM) Name() string { return "xact" }

// Redo replays an RMXact record.
func (XactRM) Redo(rc *xlog.RedoContext, rec *wal.Record, start, end page.LSN) error {
	switch rec.Info {
	case InfoCommit, InfoAbort:
		if rec.XID == 0 || len(rec.Data) != 8 {
			return fmt.Errorf("txn: malformed xact record at %d", start)
		}
		s := clog.Committed
		if rec.Info == InfoAbort {
			s = clog.Aborted
		}
		return clog.RedoSetStatus(rc, rec, rec.XID, s)
	case InfoNextXID:
		if len(rec.Data) != 8 {
			return fmt.Errorf("txn: malformed next-xid record at %d", start)
		}
		rc.AdvanceNextXID(binary.LittleEndian.Uint64(rec.Data))
		return nil
	case InfoNextOID:
		if len(rec.Data) != 8 {
			return fmt.Errorf("txn: malformed next-oid record at %d", start)
		}
		rc.AdvanceNextOID(uint32(min(binary.LittleEndian.Uint64(rec.Data), math.MaxUint32)))
		return nil
	}
	return fmt.Errorf("txn: unknown xact record info %#x at %d", rec.Info, start)
}
