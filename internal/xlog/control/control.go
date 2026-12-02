// Package control reads and writes the control file, the equivalent of
// PostgreSQL's pg_control: a small fixed-size file recording where the
// last checkpoint is, whether the database was shut down cleanly, and
// cluster-wide settings that must never change (the WAL segment size).
//
// # Format
//
// The file is exactly Size (512) bytes, little-endian:
//
//	off size field
//	0   4    magic 0x53314354 ("TC1S" little-endian)
//	4   4    format version (Version)
//	8   8    system identifier
//	16  4    state (State)
//	20  4    reserved (0)
//	24  8    checkpoint LSN: start of the last checkpoint record
//	32  8    redo LSN: the redo pointer of that checkpoint
//	40  8    next transaction id
//	48  4    next OID / RelFileID
//	52  4    reserved (0)
//	56  8    time of the last update (Unix nanoseconds)
//	64  8    WAL segment size in bytes
//	72  436  reserved (0)
//	508 4    CRC32C (Castagnoli) of bytes [0, 508)
//
// # Crash safety
//
// Write never overwrites the live file in place. It writes the complete
// new image to FileName+".tmp", fsyncs it, renames it over FileName and
// fsyncs the directory. rename(2) atomically replaces the directory entry,
// so after a crash FileName refers either to the complete old file or to
// the complete (already fsynced) new one, regardless of whether the
// storage writes 512-byte sectors atomically (PostgreSQL relies on sector
// atomicity of an in-place write; we do not need to). Only when Write has
// returned is the new content guaranteed to be the one read after a crash.
//
// The CRC, the magic number, the version and a check that reserved bytes
// are zero detect any torn, truncated or otherwise corrupt file anyway
// (for example after media corruption or with a file system that does not
// honour rename atomicity): Read then fails with an error wrapping
// ErrCorrupt rather than returning garbage.
package control

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

const (
	// FileName is the name of the control file inside the data directory.
	FileName = "s1mp0l_control"
	// Size is the exact size of the control file in bytes.
	Size = 512
	// Version is the current control file format version.
	Version = 1

	magic     = 0x53314354
	crcOffset = Size - 4
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ErrCorrupt is returned (wrapped) by Read and Unmarshal when the control
// file is truncated, torn, has a bad checksum or is otherwise invalid.
var ErrCorrupt = errors.New("control: corrupt control file")

// State is the database cluster state recorded in the control file.
type State uint32

// Cluster states.
const (
	// StateShutDown: the database was shut down cleanly; the last
	// checkpoint is a shutdown checkpoint and nothing follows it.
	StateShutDown State = iota + 1
	// StateInProduction: the database is (or was, when it crashed) running
	// normally; startup must perform crash recovery.
	StateInProduction
	// StateInCrashRecovery: crash recovery was in progress (and possibly
	// interrupted by another crash); startup must perform it again.
	StateInCrashRecovery
)

// String returns the state's name.
func (s State) String() string {
	switch s {
	case StateShutDown:
		return "shut down"
	case StateInProduction:
		return "in production"
	case StateInCrashRecovery:
		return "in crash recovery"
	}
	return fmt.Sprintf("State(%d)", uint32(s))
}

// Valid reports whether s is a known state.
func (s State) Valid() bool { return s >= StateShutDown && s <= StateInCrashRecovery }

// Data is the content of the control file.
type Data struct {
	// SystemID identifies the database cluster; WAL and control file of
	// different clusters must never be mixed.
	SystemID uint64
	// State is the cluster state.
	State State
	// CheckpointLSN is the start LSN of the last checkpoint record.
	CheckpointLSN page.LSN
	// RedoLSN is the redo pointer of that checkpoint: replay starts here.
	RedoLSN page.LSN
	// NextXID is the next transaction id as of the last checkpoint.
	NextXID uint64
	// NextOID is the next OID / RelFileID as of the last checkpoint.
	NextOID uint32
	// Time is when the file was last updated (stored with nanosecond
	// precision as Unix time).
	Time time.Time
	// WALSegmentSize is the WAL segment size the cluster was created with.
	WALSegmentSize int64
}

// Marshal encodes d into its Size-byte on-disk form, CRC included.
func (d *Data) Marshal() []byte {
	b := make([]byte, Size)
	le := binary.LittleEndian
	le.PutUint32(b[0:], magic)
	le.PutUint32(b[4:], Version)
	le.PutUint64(b[8:], d.SystemID)
	le.PutUint32(b[16:], uint32(d.State))
	le.PutUint64(b[24:], uint64(d.CheckpointLSN))
	le.PutUint64(b[32:], uint64(d.RedoLSN))
	le.PutUint64(b[40:], d.NextXID)
	le.PutUint32(b[48:], d.NextOID)
	var ts int64
	if !d.Time.IsZero() {
		ts = d.Time.UnixNano()
	}
	le.PutUint64(b[56:], uint64(ts))
	le.PutUint64(b[64:], uint64(d.WALSegmentSize))
	le.PutUint32(b[crcOffset:], crc32.Checksum(b[:crcOffset], castagnoli))
	return b
}

// Unmarshal decodes and validates an on-disk control file image. Any
// inconsistency yields an error wrapping ErrCorrupt.
func Unmarshal(b []byte) (*Data, error) {
	if len(b) != Size {
		return nil, fmt.Errorf("%w: size %d, want %d", ErrCorrupt, len(b), Size)
	}
	le := binary.LittleEndian
	if crc32.Checksum(b[:crcOffset], castagnoli) != le.Uint32(b[crcOffset:]) {
		return nil, fmt.Errorf("%w: checksum mismatch", ErrCorrupt)
	}
	if m := le.Uint32(b[0:]); m != magic {
		return nil, fmt.Errorf("%w: bad magic %#x", ErrCorrupt, m)
	}
	if v := le.Uint32(b[4:]); v != Version {
		return nil, fmt.Errorf("%w: unsupported version %d (want %d)", ErrCorrupt, v, Version)
	}
	if le.Uint32(b[20:]) != 0 || le.Uint32(b[52:]) != 0 {
		return nil, fmt.Errorf("%w: reserved fields not zero", ErrCorrupt)
	}
	for _, c := range b[72:crcOffset] {
		if c != 0 {
			return nil, fmt.Errorf("%w: reserved area not zero", ErrCorrupt)
		}
	}
	d := &Data{
		SystemID:       le.Uint64(b[8:]),
		State:          State(le.Uint32(b[16:])),
		CheckpointLSN:  page.LSN(le.Uint64(b[24:])),
		RedoLSN:        page.LSN(le.Uint64(b[32:])),
		NextXID:        le.Uint64(b[40:]),
		NextOID:        le.Uint32(b[48:]),
		WALSegmentSize: int64(le.Uint64(b[64:])),
	}
	if ts := int64(le.Uint64(b[56:])); ts != 0 {
		d.Time = time.Unix(0, ts)
	}
	if !d.State.Valid() {
		return nil, fmt.Errorf("%w: invalid state %d", ErrCorrupt, uint32(d.State))
	}
	if d.RedoLSN > d.CheckpointLSN {
		return nil, fmt.Errorf("%w: redo LSN %d after checkpoint LSN %d", ErrCorrupt, d.RedoLSN, d.CheckpointLSN)
	}
	if d.WALSegmentSize <= 0 {
		return nil, fmt.Errorf("%w: invalid WAL segment size %d", ErrCorrupt, d.WALSegmentSize)
	}
	return d, nil
}

// Path returns the path of the control file in data directory dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Read reads and validates the control file of data directory dir. If the
// file does not exist the error satisfies errors.Is(err, fs.ErrNotExist);
// if it is invalid, errors.Is(err, ErrCorrupt).
func Read(fsys vfs.FS, dir string) (*Data, error) {
	f, err := fsys.OpenFile(Path(dir), os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("control: open: %w", err)
	}
	defer f.Close()
	size, err := f.Size()
	if err != nil {
		return nil, fmt.Errorf("control: %w", err)
	}
	if size != Size {
		return nil, fmt.Errorf("%w: file size %d, want %d", ErrCorrupt, size, Size)
	}
	b := make([]byte, Size)
	if n, err := f.ReadAt(b, 0); n != Size {
		if err == nil || errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: short read", ErrCorrupt)
		}
		return nil, fmt.Errorf("control: read: %w", err)
	}
	return Unmarshal(b)
}

// Write atomically and durably replaces the control file of data
// directory dir (which must exist) with d; see the package documentation.
// When Write returns nil, d is what Read returns, even after a crash.
func Write(fsys vfs.FS, dir string, d *Data) error {
	b := d.Marshal()
	tmp := Path(dir) + ".tmp"
	f, err := fsys.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("control: create temp file: %w", err)
	}
	_, err = f.WriteAt(b, 0)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("control: write temp file: %w", err)
	}
	if err := fsys.Rename(tmp, Path(dir)); err != nil {
		return fmt.Errorf("control: rename: %w", err)
	}
	if err := fsys.SyncDir(dir); err != nil {
		return fmt.Errorf("control: sync dir: %w", err)
	}
	return nil
}
