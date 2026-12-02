package xlog

import (
	"encoding/binary"
	"fmt"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
)

// Info values of RMXLog records.
const (
	// InfoCheckpointShutdown is a checkpoint written at clean shutdown (or
	// at bootstrap): nothing was running, its redo pointer is its own
	// start LSN.
	InfoCheckpointShutdown uint8 = 0x01
	// InfoCheckpointOnline is a checkpoint taken while the system was
	// running (including the end-of-recovery checkpoint).
	InfoCheckpointOnline uint8 = 0x02
	// InfoFPI carries one or more full-page images and nothing else
	// (PostgreSQL's XLOG_FPI); see Engine.LogNewPage.
	InfoFPI uint8 = 0x03
)

// checkpointSize is the size of the main data of a checkpoint record:
//
//	0  8 redo LSN
//	8  8 next XID
//	16 4 next OID
//	20 4 reserved (0)
//	24 8 system identifier
//	32 8 time (Unix nanoseconds)
const checkpointSize = 40

// Checkpoint is the content of a checkpoint record.
type Checkpoint struct {
	// Redo is the redo pointer: replay of this checkpoint starts here.
	Redo page.LSN
	// NextXID and NextOID are the id counters at checkpoint time.
	NextXID uint64
	NextOID uint32
	// SystemID is the cluster's system identifier.
	SystemID uint64
	// Time is when the checkpoint was taken.
	Time time.Time
	// Shutdown is set for shutdown checkpoints.
	Shutdown bool
}

// record returns the WAL record describing c.
func (c *Checkpoint) record() *wal.Record {
	b := make([]byte, checkpointSize)
	le := binary.LittleEndian
	le.PutUint64(b[0:], uint64(c.Redo))
	le.PutUint64(b[8:], c.NextXID)
	le.PutUint32(b[16:], c.NextOID)
	le.PutUint64(b[24:], c.SystemID)
	le.PutUint64(b[32:], uint64(c.Time.UnixNano()))
	info := InfoCheckpointOnline
	if c.Shutdown {
		info = InfoCheckpointShutdown
	}
	return &wal.Record{RM: RMXLog, Info: info, Data: b}
}

// IsCheckpoint reports whether rec is a checkpoint record.
func IsCheckpoint(rec *wal.Record) bool {
	return rec.RM == RMXLog && (rec.Info == InfoCheckpointShutdown || rec.Info == InfoCheckpointOnline)
}

// DecodeCheckpoint decodes a checkpoint record.
func DecodeCheckpoint(rec *wal.Record) (*Checkpoint, error) {
	if !IsCheckpoint(rec) {
		return nil, fmt.Errorf("xlog: not a checkpoint record (rmgr %d info %#x)", rec.RM, rec.Info)
	}
	if len(rec.Data) != checkpointSize || len(rec.Blocks) != 0 {
		return nil, fmt.Errorf("xlog: malformed checkpoint record (%d data bytes, %d blocks)", len(rec.Data), len(rec.Blocks))
	}
	le := binary.LittleEndian
	return &Checkpoint{
		Redo:     page.LSN(le.Uint64(rec.Data[0:])),
		NextXID:  le.Uint64(rec.Data[8:]),
		NextOID:  le.Uint32(rec.Data[16:]),
		SystemID: le.Uint64(rec.Data[24:]),
		Time:     time.Unix(0, int64(le.Uint64(rec.Data[32:]))),
		Shutdown: rec.Info == InfoCheckpointShutdown,
	}, nil
}

// xlogRM is the built-in RMXLog resource manager.
type xlogRM struct{}

func (xlogRM) Name() string { return "xlog" }

func (xlogRM) Redo(rc *RedoContext, rec *wal.Record, start, end page.LSN) error {
	switch rec.Info {
	case InfoCheckpointShutdown, InfoCheckpointOnline:
		c, err := DecodeCheckpoint(rec)
		if err != nil {
			return err
		}
		rc.AdvanceNextXID(c.NextXID)
		rc.AdvanceNextOID(c.NextOID)
		return nil
	case InfoFPI:
		for i := range rec.Blocks {
			if len(rec.Blocks[i].Image) == 0 {
				return fmt.Errorf("xlog: FPI record at %d: block %d has no image", start, i)
			}
			buf, _, err := rc.ReadBufferForRedo(rec, i)
			if err != nil {
				return err
			}
			buf.UnlockRelease()
		}
		return nil
	}
	return fmt.Errorf("xlog: unknown xlog record info %#x at %d", rec.Info, start)
}
