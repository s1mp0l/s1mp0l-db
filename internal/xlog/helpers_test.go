package xlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
)

// The counter resource manager used by the tests. A counter page is a
// slotted page whose items 1..n are 8-byte little-endian counters. A
// record has one block reference whose data is slot (2 bytes) and value
// (8 bytes); counterSet stores the value, counterAdd adds it (so applying
// a record twice is visible).
const (
	rmCounter   = RMCustomFirst
	counterSet  = 1
	counterAdd  = 2
	counterKind = 0x7E57
	dataDir     = "/db"
)

type counterRM struct {
	needsRedo, done, restored atomic.Int64
}

func (*counterRM) Name() string { return "counter" }

func (c *counterRM) Redo(rc *RedoContext, rec *wal.Record, start, end page.LSN) error {
	if len(rec.Blocks) != 1 {
		return fmt.Errorf("counter record with %d blocks", len(rec.Blocks))
	}
	buf, action, err := rc.ReadBufferForRedo(rec, 0)
	if err != nil {
		return err
	}
	switch action {
	case BlockNotFound:
		return fmt.Errorf("counter: block not found")
	case BlockNeedsRedo:
		c.needsRedo.Add(1)
		slot, v := decodeCounter(rec.Blocks[0].Data)
		if err := applyCounter(buf.Page(), rec.Info, slot, v); err != nil {
			buf.UnlockRelease()
			return err
		}
		rc.FinishRedo(buf, end)
	case BlockDone:
		c.done.Add(1)
		buf.UnlockRelease()
	case BlockRestored:
		c.restored.Add(1)
		buf.UnlockRelease()
	}
	return nil
}

func encodeCounter(slot int, v uint64) []byte {
	b := make([]byte, 10)
	binary.LittleEndian.PutUint16(b, uint16(slot))
	binary.LittleEndian.PutUint64(b[2:], v)
	return b
}

func decodeCounter(b []byte) (int, uint64) {
	return int(binary.LittleEndian.Uint16(b)), binary.LittleEndian.Uint64(b[2:])
}

// applyCounter applies a counter operation to a page (initializing a new
// page and creating slots as needed). It is deterministic.
func applyCounter(pg page.Page, op uint8, slot int, v uint64) error {
	if pg.IsNew() {
		page.Init(pg, 0, counterKind)
	}
	if pg.Kind() != counterKind {
		return fmt.Errorf("not a counter page (kind %#x)", pg.Kind())
	}
	var zero [8]byte
	for int(pg.MaxOffset()) < slot {
		if err := pg.AddItemAt(zero[:], pg.MaxOffset()+1, false); err != nil {
			return err
		}
	}
	item := pg.Item(page.OffsetNumber(slot))
	switch op {
	case counterSet:
		binary.LittleEndian.PutUint64(item, v)
	case counterAdd:
		binary.LittleEndian.PutUint64(item, binary.LittleEndian.Uint64(item)+v)
	default:
		return fmt.Errorf("bad counter op %d", op)
	}
	return nil
}

func testRegistry(rm *counterRM) *Registry {
	reg := NewRegistry()
	if err := reg.Register(rmCounter, rm); err != nil {
		panic(err)
	}
	return reg
}

func testOptions(rm *counterRM, nbuffers int) Options {
	return Options{
		WAL:      wal.Options{SegmentSize: 32 << 10, BufferSize: 16 << 10},
		NBuffers: nbuffers,
		Registry: testRegistry(rm),
	}
}

// extendMu serializes the tests' "extend the relation up to block b".
var extendMu sync.Mutex

// readBlock returns block blk of rel's main fork, pinned (not locked),
// extending the relation with zero pages as needed.
func readBlock(e *Engine, rel smgr.RelFileID, blk page.BlockNumber) (*buffer.Buffer, error) {
	extendMu.Lock()
	for {
		n, err := e.Smgr().NBlocks(rel, smgr.MainFork)
		if err != nil {
			extendMu.Unlock()
			return nil, err
		}
		if n > blk {
			break
		}
		b, err := e.Pool().ExtendRel(rel, smgr.MainFork)
		if err != nil {
			extendMu.Unlock()
			return nil, err
		}
		b.UnlockRelease()
	}
	extendMu.Unlock()
	return e.Pool().ReadBuffer(rel, smgr.MainFork, blk, buffer.ReadNormal)
}

// update performs and WAL-logs one counter operation, returning the
// record's end LSN and whether it carried a full-page image.
func update(e *Engine, rel smgr.RelFileID, blk page.BlockNumber, op uint8, slot int, v uint64, xid uint64) (page.LSN, error) {
	buf, err := readBlock(e, rel, blk)
	if err != nil {
		return 0, err
	}
	buf.Lock(buffer.LockExclusive)
	defer buf.UnlockRelease()
	if err := applyCounter(buf.Page(), op, slot, v); err != nil {
		return 0, err
	}
	rec := &wal.Record{
		RM:     rmCounter,
		Info:   op,
		XID:    xid,
		Blocks: []wal.BlockRef{{Rel: rel, Fork: smgr.MainFork, Block: blk, Data: encodeCounter(slot, v)}},
	}
	end, err := e.Insert(rec, []*buffer.Buffer{buf})
	if err != nil {
		return 0, err
	}
	MarkModified(end, buf)
	return end, nil
}

// cell identifies a counter.
type cell struct {
	rel  smgr.RelFileID
	blk  page.BlockNumber
	slot int
}

// state maps counters to non-zero values.
type state map[cell]uint64

func (s state) apply(op uint8, c cell, v uint64) {
	switch op {
	case counterSet:
		s[c] = v
	case counterAdd:
		s[c] += v
	}
	if s[c] == 0 {
		delete(s, c)
	}
}

func (s state) equal(o state) bool {
	if len(s) != len(o) {
		return false
	}
	for k, v := range s {
		if o[k] != v {
			return false
		}
	}
	return true
}

// diskState reads the counters of rels straight from the relation files,
// verifying every page's checksum and structure. Call it when all buffers
// are clean (e.g. right after Open or a checkpoint).
func diskState(sm *smgr.Manager, rels ...smgr.RelFileID) (state, error) {
	s := state{}
	pg := page.Page(make([]byte, page.Size))
	for _, rel := range rels {
		ok, err := sm.Exists(rel, smgr.MainFork)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		n, err := sm.NBlocks(rel, smgr.MainFork)
		if err != nil {
			return nil, err
		}
		for b := page.BlockNumber(0); b < n; b++ {
			if err := sm.Read(rel, smgr.MainFork, b, pg); err != nil {
				return nil, err
			}
			if pg.IsNew() {
				continue
			}
			if !pg.VerifyChecksum(b) {
				return nil, fmt.Errorf("rel %d blk %d: checksum mismatch (torn page)", rel, b)
			}
			if err := pg.Verify(); err != nil {
				return nil, fmt.Errorf("rel %d blk %d: %w", rel, b, err)
			}
			if pg.Kind() != counterKind {
				return nil, fmt.Errorf("rel %d blk %d: kind %#x", rel, b, pg.Kind())
			}
			for o := page.FirstOffsetNumber; o <= pg.MaxOffset(); o++ {
				if v := binary.LittleEndian.Uint64(pg.Item(o)); v != 0 {
					s[cell{rel, b, int(o)}] = v
				}
			}
		}
	}
	return s, nil
}

// histEntry is one acknowledged (inserted) update.
type histEntry struct {
	end page.LSN
	op  uint8
	c   cell
	v   uint64
}

// matchPrefix checks that got equals the state after some prefix of hist
// that includes every entry ending at or before durable. It returns the
// prefix length.
func matchPrefix(hist []histEntry, durable page.LSN, got state) (int, error) {
	must := 0
	for i, h := range hist {
		if h.end <= durable {
			must = i + 1
		}
	}
	s := state{}
	for n := 0; n <= len(hist); n++ {
		if n > 0 {
			h := hist[n-1]
			s.apply(h.op, h.c, h.v)
		}
		if n >= must && s.equal(got) {
			return n, nil
		}
	}
	return 0, fmt.Errorf("recovered state (%d counters) matches no prefix of the %d-entry history containing the %d durable entries", len(got), len(hist), must)
}

// walRecord is a summary of a WAL record for invariant checks.
type walRecord struct {
	start, end page.LSN
	rec        *wal.Record
}

func readWAL(t *testing.T, fsys vfs.FS, opts wal.Options) []walRecord {
	t.Helper()
	r, err := wal.NewReader(fsys, dataDir+"/"+WALDir, page.InvalidLSN, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out []walRecord
	for {
		rec, s, e, err := r.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			return out
		}
		out = append(out, walRecord{s, e, rec})
	}
}
