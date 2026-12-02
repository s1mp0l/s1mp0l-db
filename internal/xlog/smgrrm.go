package xlog

import (
	"encoding/binary"
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
)

// Info values of RMSmgr records.
const (
	// InfoSmgrCreate records the creation of a relation fork
	// (PostgreSQL's XLOG_SMGR_CREATE). Main data: relation (4 bytes,
	// little-endian) and fork (1 byte).
	InfoSmgrCreate uint8 = 0x10
)

const smgrCreateSize = 5

// CreateRelFork creates a relation fork with smgr.Create (durably: the
// directory entry is synced) and WAL-logs the creation, returning the
// record's end LSN (PostgreSQL's RelationCreateStorage + log_smgrcreate).
// It fails, logging nothing, if the fork already exists.
//
// Like every WAL record, the creation record becomes durable with the next
// Flush covering it — at the latest together with the first record that
// modifies a page of the fork, which follows it in the log. Redo creates
// the fork if it is missing, so that replay of a relation created after
// the last checkpoint does not depend on the file system having kept the
// file, and so that an (empty) relation created after the checkpoint
// exists after recovery even if it was later removed from disk by an
// operation not yet WAL-logged. A crash between the file creation and the
// WAL insertion leaves an orphaned empty file, as in PostgreSQL.
func (e *Engine) CreateRelFork(rel smgr.RelFileID, fork smgr.Fork) (page.LSN, error) {
	if e.closed.Load() {
		return 0, ErrClosed
	}
	if err := e.sm.Create(rel, fork); err != nil {
		return 0, fmt.Errorf("xlog: %w", err)
	}
	data := make([]byte, smgrCreateSize)
	binary.LittleEndian.PutUint32(data, uint32(rel))
	data[4] = byte(fork)
	end, err := e.Insert(&wal.Record{RM: RMSmgr, Info: InfoSmgrCreate, Data: data}, nil)
	if err != nil {
		return 0, err
	}
	return end, nil
}

// DecodeSmgrCreate decodes an InfoSmgrCreate record.
func DecodeSmgrCreate(rec *wal.Record) (smgr.RelFileID, smgr.Fork, error) {
	if rec.RM != RMSmgr || rec.Info != InfoSmgrCreate {
		return 0, 0, fmt.Errorf("xlog: not an smgr create record (rmgr %d info %#x)", rec.RM, rec.Info)
	}
	if len(rec.Data) != smgrCreateSize || len(rec.Blocks) != 0 {
		return 0, 0, fmt.Errorf("xlog: malformed smgr create record (%d data bytes, %d blocks)", len(rec.Data), len(rec.Blocks))
	}
	fork := smgr.Fork(rec.Data[4])
	if !fork.Valid() {
		return 0, 0, fmt.Errorf("xlog: smgr create record with invalid fork %d", fork)
	}
	return smgr.RelFileID(binary.LittleEndian.Uint32(rec.Data)), fork, nil
}

// smgrRM is the built-in RMSmgr resource manager.
type smgrRM struct{}

func (smgrRM) Name() string { return "smgr" }

func (smgrRM) Redo(rc *RedoContext, rec *wal.Record, start, end page.LSN) error {
	switch rec.Info {
	case InfoSmgrCreate:
		rel, fork, err := DecodeSmgrCreate(rec)
		if err != nil {
			return err
		}
		if err := rc.sm.CreateIfNotExists(rel, fork); err != nil {
			return fmt.Errorf("xlog: redo smgr create at %d: %w", start, err)
		}
		return nil
	}
	return fmt.Errorf("xlog: unknown smgr record info %#x at %d", rec.Info, start)
}
