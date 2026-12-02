package xlog

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog/control"
)

// Data directory layout.
const (
	// WALDir is the subdirectory holding the WAL segments.
	WALDir = "wal"
	// BaseDir is the subdirectory holding relation files (the smgr
	// directory).
	BaseDir = "base"
)

// Defaults.
const (
	// DefaultNBuffers is the default buffer pool size.
	DefaultNBuffers = 128
	// DefaultFirstXID is the next transaction id of a new cluster (as in
	// PostgreSQL, ids below 3 are reserved for special purposes).
	DefaultFirstXID uint64 = 3
	// DefaultFirstOID is the next OID of a new cluster (PostgreSQL's
	// FirstNormalObjectId; lower OIDs are reserved for the bootstrap
	// catalog).
	DefaultFirstOID uint32 = 16384
)

var (
	// ErrClosed is returned by operations on a closed Engine.
	ErrClosed = errors.New("xlog: engine closed")
	// ErrNoControlFile is returned by Open when the control file is
	// missing but the WAL directory contains records of an existing
	// cluster (refusing to start rather than silently re-initializing).
	ErrNoControlFile = errors.New("xlog: control file missing but WAL contains records")
	// ErrBadCheckpoint is returned (wrapped) by Open when the checkpoint
	// the control file points to is missing, invalid or inconsistent with
	// the control file.
	ErrBadCheckpoint = errors.New("xlog: invalid checkpoint")
	// ErrInvalidPages is returned (wrapped) by Open when, at the end of
	// replay, records without images referenced pages that do not exist
	// (see RedoContext).
	ErrInvalidPages = errors.New("xlog: WAL references missing pages")
)

// IDSource supplies the id counters recorded in checkpoints. It is
// implemented by the transaction manager / OID allocator, which must
// return values greater than every id handed out so far.
type IDSource interface {
	NextXID() uint64
	NextOID() uint32
}

// Options configures an Engine.
type Options struct {
	// WAL configures the log. SegmentSize is used when a new cluster is
	// created; for an existing cluster it must be zero or equal to the
	// size recorded in the control file.
	WAL wal.Options
	// Smgr configures the storage manager.
	Smgr smgr.Options
	// NBuffers is the buffer pool size (DefaultNBuffers if zero).
	NBuffers int
	// Registry supplies the resource managers for recovery. Nil means a
	// registry with only the built-in RMXLog and RMSmgr; any other record makes
	// recovery fail.
	Registry *Registry
	// SystemID is the system identifier of a new cluster (random if
	// zero). Ignored for existing clusters.
	SystemID uint64
	// FirstXID and FirstOID are the id counters of a new cluster
	// (DefaultFirstXID and DefaultFirstOID if zero).
	FirstXID uint64
	FirstOID uint32
}

// Engine ties together the control file, the WAL, the storage manager and
// the buffer pool: it performs startup (bootstrap or crash recovery),
// WAL insertion with full-page images, and checkpoints. See the package
// documentation.
type Engine struct {
	fs      vfs.FS
	dir     string
	walDir  string
	walOpts wal.Options
	reg     *Registry

	log  *wal.Log
	sm   *smgr.Manager
	pool *buffer.Pool

	// insertMu makes "decide whether to attach full-page images, then
	// insert" atomic with respect to a checkpoint moving the redo pointer:
	// inserters hold it shared, the checkpointer exclusively.
	insertMu sync.RWMutex
	redoPtr  page.LSN // guarded by insertMu

	// ckptMu serializes checkpoints and Close.
	ckptMu sync.Mutex
	ctl    control.Data // guarded by ckptMu

	idMu   sync.Mutex
	ids    IDSource
	maxXID atomic.Uint64 // largest XID of an inserted record

	hintFPIs atomic.Uint64 // FPI records written for hint-bit changes

	recXID    uint64 // recovered next XID
	recOID    uint32 // recovered next OID
	recovered bool   // crash recovery was performed

	closed atomic.Bool
}

// Open opens (creating if needed) the database cluster in dir. A new
// cluster is bootstrapped with an initial shutdown checkpoint. For an
// existing one, if it was not shut down cleanly, the WAL is replayed from
// the last checkpoint's redo pointer through the registered resource
// managers and an end-of-recovery checkpoint is taken. When Open returns,
// the engine is in production and the control file says so.
func Open(fsys vfs.FS, dir string, opts Options) (*Engine, error) {
	if opts.Registry == nil {
		opts.Registry = NewRegistry()
	}
	if opts.NBuffers == 0 {
		opts.NBuffers = DefaultNBuffers
	}
	if opts.NBuffers < 0 {
		return nil, fmt.Errorf("xlog: invalid NBuffers %d", opts.NBuffers)
	}
	if err := ensureDir(fsys, dir); err != nil {
		return nil, err
	}
	walDir := filepath.Join(dir, WALDir)
	ctl, err := control.Read(fsys, dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := bootstrap(fsys, dir, walDir, opts); err != nil {
			return nil, err
		}
		ctl, err = control.Read(fsys, dir)
	}
	if err != nil {
		return nil, err
	}
	if opts.WAL.SegmentSize != 0 && opts.WAL.SegmentSize != ctl.WALSegmentSize {
		return nil, fmt.Errorf("xlog: WAL segment size %d does not match the cluster's %d", opts.WAL.SegmentSize, ctl.WALSegmentSize)
	}
	walOpts := opts.WAL
	walOpts.SegmentSize = ctl.WALSegmentSize
	e := &Engine{
		fs:      fsys,
		dir:     dir,
		walDir:  walDir,
		walOpts: walOpts,
		reg:     opts.Registry,
	}
	if err := e.startup(ctl, opts); err != nil {
		e.closeFiles()
		return nil, err
	}
	return e, nil
}

// ensureDir creates dir if needed and makes it and its ancestors durable.
func ensureDir(fsys vfs.FS, dir string) error {
	if err := fsys.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("xlog: create %s: %w", dir, err)
	}
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if err := fsys.SyncDir(d); err != nil {
			return fmt.Errorf("xlog: sync dir %s: %w", d, err)
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

// bootstrap creates a new cluster: an initial shutdown checkpoint in the
// WAL, then the control file pointing to it. The control file is the
// commit point: if a crash happens before it is written, the next Open
// finds no control file and a WAL holding at most the bootstrap
// checkpoint, and simply completes the bootstrap.
func bootstrap(fsys vfs.FS, dir, walDir string, opts Options) error {
	walOpts := opts.WAL
	if walOpts.SegmentSize == 0 {
		walOpts.SegmentSize = wal.DefaultSegmentSize
	}
	// Look for an interrupted bootstrap (or refuse an existing cluster).
	var found *Checkpoint
	var foundStart page.LSN
	if ok, err := fsys.Exists(walDir); err != nil {
		return fmt.Errorf("xlog: %w", err)
	} else if ok {
		r, err := wal.NewReader(fsys, walDir, page.InvalidLSN, walOpts)
		if err != nil {
			return fmt.Errorf("xlog: bootstrap: %w", err)
		}
		n := 0
		for {
			rec, start, _, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				r.Close()
				return fmt.Errorf("xlog: bootstrap: %w", err)
			}
			n++
			if n == 1 && IsCheckpoint(rec) {
				if c, err := DecodeCheckpoint(rec); err == nil && c.Shutdown && c.Redo == page.InvalidLSN {
					found, foundStart = c, start
				}
			}
		}
		r.Close()
		if n > 1 || (n == 1 && found == nil) {
			return ErrNoControlFile
		}
	}
	log, err := wal.Open(fsys, walDir, walOpts)
	if err != nil {
		return fmt.Errorf("xlog: bootstrap: %w", err)
	}
	if found == nil {
		c := &Checkpoint{
			Redo:     log.InsertLSN(),
			NextXID:  opts.FirstXID,
			NextOID:  opts.FirstOID,
			SystemID: opts.SystemID,
			Time:     time.Now(),
			Shutdown: true,
		}
		if c.NextXID == 0 {
			c.NextXID = DefaultFirstXID
		}
		if c.NextOID == 0 {
			c.NextOID = DefaultFirstOID
		}
		for c.SystemID == 0 {
			var b [8]byte
			if _, err := rand.Read(b[:]); err != nil {
				log.Close()
				return fmt.Errorf("xlog: bootstrap: %w", err)
			}
			c.SystemID = binary.LittleEndian.Uint64(b[:])
		}
		start, end, err := log.Insert(c.record())
		if err == nil {
			err = log.Flush(end)
		}
		if err != nil {
			log.Close()
			return fmt.Errorf("xlog: bootstrap: %w", err)
		}
		found, foundStart = c, start
	}
	if err := log.Close(); err != nil {
		return fmt.Errorf("xlog: bootstrap: %w", err)
	}
	return control.Write(fsys, dir, &control.Data{
		SystemID:       found.SystemID,
		State:          control.StateShutDown,
		CheckpointLSN:  foundStart,
		RedoLSN:        found.Redo,
		NextXID:        found.NextXID,
		NextOID:        found.NextOID,
		Time:           time.Now(),
		WALSegmentSize: walOpts.SegmentSize,
	})
}

// readCheckpoint reads and decodes the checkpoint record at lsn.
func (e *Engine) readCheckpoint(lsn page.LSN) (*Checkpoint, page.LSN, error) {
	r, err := wal.NewReader(e.fs, e.walDir, lsn, e.walOpts)
	if err != nil {
		return nil, 0, fmt.Errorf("%w at %d: %w", ErrBadCheckpoint, lsn, err)
	}
	defer r.Close()
	rec, start, end, err := r.Next()
	if err == io.EOF {
		return nil, 0, fmt.Errorf("%w: no valid WAL record at checkpoint LSN %d", ErrBadCheckpoint, lsn)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("%w at %d: %w", ErrBadCheckpoint, lsn, err)
	}
	if start != lsn {
		return nil, 0, fmt.Errorf("%w: record found at %d, not at checkpoint LSN %d", ErrBadCheckpoint, start, lsn)
	}
	c, err := DecodeCheckpoint(rec)
	if err != nil {
		return nil, 0, fmt.Errorf("%w at %d: %w", ErrBadCheckpoint, lsn, err)
	}
	return c, end, nil
}

// startup verifies the last checkpoint, opens the log, storage and buffer
// pool, and performs crash recovery if needed.
func (e *Engine) startup(ctl *control.Data, opts Options) error {
	// Check the checkpoint before OpenAt, which would otherwise happily
	// treat any valid record as the place to start scanning from.
	ckpt, ckptEnd, err := e.readCheckpoint(ctl.CheckpointLSN)
	if err != nil {
		return err
	}
	if ckpt.Redo != ctl.RedoLSN || ckpt.SystemID != ctl.SystemID {
		return fmt.Errorf("%w: checkpoint at %d (redo %d, system %d) does not match control file (redo %d, system %d)",
			ErrBadCheckpoint, ctl.CheckpointLSN, ckpt.Redo, ckpt.SystemID, ctl.RedoLSN, ctl.SystemID)
	}
	// Opening the log first finds the end of the valid WAL, removes
	// anything after it and fsyncs the rest. Everything replayed below is
	// therefore durable before any page carrying its LSN can be written
	// (the WALFlush hook is a no-op for LSNs up to the end).
	if e.log, err = wal.OpenAt(e.fs, e.walDir, ctl.CheckpointLSN, e.walOpts); err != nil {
		return fmt.Errorf("xlog: open WAL: %w", err)
	}
	if e.sm, err = smgr.New(e.fs, filepath.Join(e.dir, BaseDir), opts.Smgr); err != nil {
		return fmt.Errorf("xlog: %w", err)
	}
	e.pool = buffer.New(e.sm, opts.NBuffers, buffer.Options{WALFlush: e.log.Flush, HintWAL: e.logHint})
	e.ctl = *ctl
	e.recXID, e.recOID = ckpt.NextXID, ckpt.NextOID
	logEnd := e.log.InsertLSN()

	if ctl.State == control.StateShutDown && ckpt.Shutdown && logEnd == ckptEnd {
		// Clean shutdown: every page is on disk, nothing to replay.
		e.redoPtr = ckpt.Redo
		e.ctl.State = control.StateInProduction
		e.ctl.Time = time.Now()
		return e.writeControl(&e.ctl)
	}

	e.ctl.State = control.StateInCrashRecovery
	e.ctl.Time = time.Now()
	if err := e.writeControl(&e.ctl); err != nil {
		return err
	}
	if err := e.replay(ckpt.Redo, logEnd); err != nil {
		return err
	}
	e.recovered = true
	// End-of-recovery checkpoint: makes all replayed changes durable, so
	// that the next crash does not need to replay them again, and moves
	// the redo pointer (first changes from now on carry images again).
	e.ckptMu.Lock()
	defer e.ckptMu.Unlock()
	return e.checkpoint(false)
}

// replay redoes every record from redo to the end of the log.
func (e *Engine) replay(redo, logEnd page.LSN) error {
	r, err := wal.NewReader(e.fs, e.walDir, redo, e.walOpts)
	if err != nil {
		return fmt.Errorf("xlog: recovery: %w", err)
	}
	defer r.Close()
	rc := newRedoContext(e.pool, e.sm)
	rc.nextXID, rc.nextOID = e.recXID, e.recOID
	for {
		rec, start, end, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("xlog: recovery: %w", err)
		}
		rm := e.reg.Lookup(rec.RM)
		if rm == nil {
			return fmt.Errorf("xlog: recovery: record at %d has unknown resource manager %d", start, rec.RM)
		}
		rc.start, rc.end = start, end
		if rec.XID != 0 {
			rc.AdvanceNextXID(rec.XID + 1)
		}
		if err := rm.Redo(rc, rec, start, end); err != nil {
			return fmt.Errorf("xlog: recovery: redo of %s record at %d: %w", rm.Name(), start, err)
		}
	}
	if got := r.EndLSN(); got != logEnd {
		return fmt.Errorf("xlog: recovery: replay ended at %d, but the log ends at %d", got, logEnd)
	}
	if err := rc.checkInvalidPages(); err != nil {
		return err
	}
	e.recXID, e.recOID = rc.nextXID, rc.nextOID
	return nil
}

func (e *Engine) writeControl(d *control.Data) error {
	if err := control.Write(e.fs, e.dir, d); err != nil {
		return fmt.Errorf("xlog: %w", err)
	}
	return nil
}

// Checkpoint performs a checkpoint (PostgreSQL's CreateCheckPoint):
//
//  1. under the insert lock, the redo pointer becomes the current end of
//     the WAL; from now on the first change of every page carries a
//     full-page image;
//  2. every dirty buffer is written and all relation files are fsynced
//     (buffer.Pool.FlushAll), so every change before the redo pointer is
//     on disk;
//  3. a checkpoint record (redo pointer, id counters) is inserted and the
//     WAL flushed through it;
//  4. the control file is atomically updated to point to it;
//  5. WAL segments wholly before the redo pointer are removed.
//
// With shutdown set the record is a shutdown checkpoint and the control
// file state becomes ShutDown; this is meant for Close, when nothing else
// runs. If records were inserted concurrently after the redo pointer was
// chosen, an online checkpoint is written instead (state stays
// InProduction), so startup never skips replay of changes that may be
// missing from disk.
//
// Concurrent checkpoints are serialized. An error leaves the database in a
// state that recovery can handle but the engine should not be used further
// (a failed fsync cannot be retried safely; see package wal).
func (e *Engine) Checkpoint(shutdown bool) error {
	e.ckptMu.Lock()
	defer e.ckptMu.Unlock()
	if e.closed.Load() {
		return ErrClosed
	}
	return e.checkpoint(shutdown)
}

// checkpoint does the work of Checkpoint. Caller holds ckptMu.
func (e *Engine) checkpoint(shutdown bool) error {
	e.insertMu.Lock()
	redo := e.log.InsertLSN()
	e.redoPtr = redo
	e.insertMu.Unlock()

	if err := e.pool.FlushAll(); err != nil {
		return fmt.Errorf("xlog: checkpoint: %w", err)
	}

	c := &Checkpoint{Redo: redo, SystemID: e.ctl.SystemID, Time: time.Now()}
	c.NextXID, c.NextOID = e.nextIDs()
	e.insertMu.Lock()
	c.Shutdown = shutdown && e.log.InsertLSN() == redo
	start, end, err := e.log.Insert(c.record())
	e.insertMu.Unlock()
	if err == nil {
		err = e.log.Flush(end)
	}
	if err != nil {
		return fmt.Errorf("xlog: checkpoint: %w", err)
	}

	ctl := e.ctl
	ctl.CheckpointLSN = start
	ctl.RedoLSN = redo
	ctl.NextXID = c.NextXID
	ctl.NextOID = c.NextOID
	ctl.Time = c.Time
	ctl.State = control.StateInProduction
	if c.Shutdown {
		ctl.State = control.StateShutDown
	}
	if err := e.writeControl(&ctl); err != nil {
		return fmt.Errorf("xlog: checkpoint: %w", err)
	}
	e.ctl = ctl
	// Only now that the control file durably points past them may the
	// old segments go.
	if err := e.log.RemoveBefore(redo); err != nil {
		return fmt.Errorf("xlog: checkpoint: %w", err)
	}
	return nil
}

// nextIDs returns the id counters to record in a checkpoint: the largest
// of the recovered values, the IDSource's values and the ids seen in
// inserted records.
func (e *Engine) nextIDs() (uint64, uint32) {
	xid, oid := e.recXID, e.recOID
	if m := e.maxXID.Load(); m != 0 {
		xid = max(xid, m+1)
	}
	e.idMu.Lock()
	src := e.ids
	e.idMu.Unlock()
	if src != nil {
		xid = max(xid, src.NextXID())
		oid = max(oid, src.NextOID())
	}
	return xid, oid
}

// SetIDSource installs the source of the id counters recorded by later
// checkpoints (normally the transaction manager, initialized from
// RecoveredNextXID and RecoveredNextOID).
func (e *Engine) SetIDSource(src IDSource) {
	e.idMu.Lock()
	e.ids = src
	e.idMu.Unlock()
}

// RecoveredNextXID returns the next transaction id determined at startup:
// at least the last checkpoint's value and greater than the XID of every
// replayed record.
func (e *Engine) RecoveredNextXID() uint64 { return e.recXID }

// RecoveredNextOID returns the next OID determined at startup.
func (e *Engine) RecoveredNextOID() uint32 { return e.recOID }

// Recovered reports whether Open performed crash recovery.
func (e *Engine) Recovered() bool { return e.recovered }

// Control returns a copy of the current control file contents.
func (e *Engine) Control() control.Data {
	e.ckptMu.Lock()
	defer e.ckptMu.Unlock()
	return e.ctl
}

// RedoPtr returns the redo pointer of the latest (possibly in-progress)
// checkpoint: pages whose LSN is at or below it get a full-page image on
// their next change.
func (e *Engine) RedoPtr() page.LSN {
	e.insertMu.RLock()
	defer e.insertMu.RUnlock()
	return e.redoPtr
}

// Log returns the WAL.
func (e *Engine) Log() *wal.Log { return e.log }

// Pool returns the buffer pool (whose WAL-before-data hook flushes Log).
func (e *Engine) Pool() *buffer.Pool { return e.pool }

// Smgr returns the storage manager.
func (e *Engine) Smgr() *smgr.Manager { return e.sm }

// Flush makes the WAL durable up to at least upTo (e.g. a commit record's
// end LSN).
func (e *Engine) Flush(upTo page.LSN) error { return e.log.Flush(upTo) }

// Close shuts the engine down cleanly: it takes a shutdown checkpoint
// (which writes all dirty pages and sets the control file state to
// ShutDown) and closes the WAL and the storage manager. Nothing may use
// the engine concurrently with or after Close.
func (e *Engine) Close() error {
	e.ckptMu.Lock()
	defer e.ckptMu.Unlock()
	if e.closed.Swap(true) {
		return ErrClosed
	}
	err := e.checkpoint(true)
	return errors.Join(err, e.closeFiles())
}

// closeFiles closes the WAL and storage manager, if open.
func (e *Engine) closeFiles() error {
	var errs []error
	if e.log != nil {
		if err := e.log.Close(); err != nil && !errors.Is(err, wal.ErrClosed) {
			errs = append(errs, err)
		}
	}
	if e.sm != nil {
		errs = append(errs, e.sm.Close())
	}
	return errors.Join(errs...)
}

// HintFPIs returns the number of full-page-image records written to
// protect hint-bit-only page changes against torn writes (see
// buffer.Options.HintWAL).
func (e *Engine) HintFPIs() uint64 { return e.hintFPIs.Load() }
