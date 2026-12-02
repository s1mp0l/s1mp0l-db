package txn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/txn/clog"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// Info values of RMXact records.
//
//   - InfoCommit, InfoAbort: wal.Record.XID is the transaction; block
//     reference 0 is its commit-log page (see clog.SetStatus); the main
//     data is the time (Unix nanoseconds, 8 bytes little-endian),
//     optionally followed by the relation files the transaction drops
//     (PostgreSQL's xl_xact_relfilelocators): a 4-byte count n and n
//     4-byte relation file ids (see Txn.DropRelOnCommit and
//     DropRelOnAbort). Redo sets the commit-log status, then drops those
//     files: buffers discarded, files unlinked, remembered missing pages
//     of them forgotten (xlog.RedoContext.ForgetInvalidPages).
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

// EncodeXactData returns the main data of a commit or abort record: the
// time and the relation files to drop (see the Info constants).
func EncodeXactData(unixNano uint64, rels []smgr.RelFileID) []byte {
	b := u64(unixNano)
	if len(rels) == 0 {
		return b
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(rels)))
	for _, r := range rels {
		b = binary.LittleEndian.AppendUint32(b, uint32(r))
	}
	return b
}

// DecodeXactData decodes the main data of a commit or abort record.
func DecodeXactData(data []byte) (unixNano uint64, rels []smgr.RelFileID, err error) {
	if len(data) < 8 {
		return 0, nil, fmt.Errorf("txn: xact record data too short (%d bytes)", len(data))
	}
	unixNano = binary.LittleEndian.Uint64(data)
	rest := data[8:]
	if len(rest) == 0 {
		return unixNano, nil, nil
	}
	if len(rest) < 4 {
		return 0, nil, errors.New("txn: malformed relation list in xact record")
	}
	n := binary.LittleEndian.Uint32(rest)
	rest = rest[4:]
	if uint64(len(rest)) != 4*uint64(n) {
		return 0, nil, fmt.Errorf("txn: xact record lists %d relations in %d bytes", n, len(rest))
	}
	rels = make([]smgr.RelFileID, n)
	for i := range rels {
		rels[i] = smgr.RelFileID(binary.LittleEndian.Uint32(rest[4*i:]))
	}
	return unixNano, rels, nil
}

// DropRelFiles discards the buffers of rels without writing them and
// unlinks their files (PostgreSQL's smgrdounlinkall). Nobody may use the
// relations any more. Missing files are not an error.
func DropRelFiles(pool *buffer.Pool, sm *smgr.Manager, rels []smgr.RelFileID) error {
	var errList []error
	for _, r := range rels {
		pool.DropRel(r)
		if err := sm.Unlink(r); err != nil {
			errList = append(errList, err)
		}
	}
	return errors.Join(errList...)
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
		_, rels, err := DecodeXactData(rec.Data)
		if err != nil {
			return fmt.Errorf("txn: malformed xact record at %d: %w", start, err)
		}
		if rec.XID == 0 {
			return fmt.Errorf("txn: malformed xact record at %d: no XID", start)
		}
		s := clog.Committed
		if rec.Info == InfoAbort {
			s = clog.Aborted
		}
		if err := clog.RedoSetStatus(rc, rec, rec.XID, s); err != nil {
			return err
		}
		if len(rels) == 0 {
			return nil
		}
		if err := DropRelFiles(rc.Pool(), rc.Smgr(), rels); err != nil {
			return fmt.Errorf("txn: redo of xact record at %d: %w", start, err)
		}
		for _, r := range rels {
			for _, f := range []smgr.Fork{smgr.MainFork, smgr.FSMFork, smgr.VMFork} {
				rc.ForgetInvalidPages(r, f, 0)
			}
		}
		return nil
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
