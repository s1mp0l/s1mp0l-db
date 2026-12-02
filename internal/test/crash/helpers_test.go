package crash

import (
	"fmt"
	"io"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

const (
	dataDir = "/db"
	relID   = smgr.RelFileID(16384)
	// idSpace: worker w owns row ids [w*idSpace, (w+1)*idSpace).
	idSpace = 1 << 30
)

var desc = tuple.NewDesc(
	tuple.Attribute{Name: "id", Type: types.Int8, Typmod: -1},
	tuple.Attribute{Name: "val", Type: types.Int8, Typmod: -1},
	tuple.Attribute{Name: "pad", Type: types.Text, Typmod: -1},
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func padding(n int, c byte) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = c + byte(i%7)
	}
	return string(b)
}

func rowValues(id, val int64, pad string) []types.Datum {
	return []types.Datum{types.NewInt8(id), types.NewInt8(val), types.NewText(pad)}
}

// engineOptions returns engine options with the heap resource manager
// registered, small WAL segments and buffers (to exercise segment switches,
// WAL buffer write-outs and page eviction).
func engineOptions(t testing.TB, nbuffers int) xlog.Options {
	t.Helper()
	reg := xlog.NewRegistry()
	must(t, heap.RegisterRM(reg))
	return xlog.Options{
		Registry: reg,
		NBuffers: nbuffers,
		WAL:      wal.Options{SegmentSize: 64 << 10, BufferSize: 32 << 10},
	}
}

// lsnLogger wraps a heap Logger and remembers the LSN of the last record
// logged through it. Each worker uses its own Relation handle with its own
// lsnLogger, so after an operation returns, last is that operation's LSN.
type lsnLogger struct {
	inner heap.Logger
	last  page.LSN
}

func (l *lsnLogger) LogHeap(rec *heap.LogRecord, bufs []*buffer.Buffer) (page.LSN, error) {
	lsn, err := l.inner.LogHeap(rec, bufs)
	l.last = lsn
	return lsn, err
}

// tupState is the part of a heap tuple the tests model exactly. Hint bits
// (which may be lost) are not part of it.
type tupState struct {
	ID, Val           int64
	Xmin, Xmax        uint64
	LockOnly, Updated bool
	Ctid              tuple.TID
}

// model is the expected physical contents of (part of) the relation.
type model map[tuple.TID]tupState

func (m model) clone() model {
	c := make(model, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (m model) equal(o model) bool {
	if len(m) != len(o) {
		return false
	}
	for k, v := range m {
		if w, ok := o[k]; !ok || w != v {
			return false
		}
	}
	return true
}

type opKind int

const (
	opInsert opKind = iota + 1
	opUpdate
	opDelete
	opLock
)

// op is one heap operation of a worker, with the end LSN of its WAL record.
type op struct {
	kind    opKind
	id, val int64
	xid     uint64
	tid     tuple.TID // insert, update: the new tuple; delete, lock: the target
	old     tuple.TID // update: the old version
	lsn     page.LSN
}

func (m model) apply(o op) {
	switch o.kind {
	case opInsert:
		m[o.tid] = tupState{ID: o.id, Val: o.val, Xmin: o.xid, Ctid: o.tid}
	case opUpdate:
		m[o.tid] = tupState{ID: o.id, Val: o.val, Xmin: o.xid, Ctid: o.tid}
		s := m[o.old]
		s.Xmax, s.LockOnly, s.Updated, s.Ctid = o.xid, false, true, o.tid
		m[o.old] = s
	case opDelete, opLock:
		s := m[o.tid]
		s.Xmax, s.LockOnly, s.Updated, s.Ctid = o.xid, o.kind == opLock, false, o.tid
		m[o.tid] = s
	}
}

// checkDiskPages verifies the header and checksum of every initialized
// page of the relation's main fork as stored on disk.
func checkDiskPages(sm *smgr.Manager, rel smgr.RelFileID) error {
	n, err := sm.NBlocks(rel, smgr.MainFork)
	if err != nil {
		return err
	}
	pg := page.Page(make([]byte, page.Size))
	for blk := page.BlockNumber(0); blk < n; blk++ {
		if err := sm.Read(rel, smgr.MainFork, blk, pg); err != nil {
			return err
		}
		if pg.IsNew() {
			continue
		}
		if err := pg.VerifyHeader(); err != nil {
			return fmt.Errorf("block %d: %w", blk, err)
		}
		if !pg.VerifyChecksum(blk) {
			return fmt.Errorf("block %d: checksum mismatch", blk)
		}
	}
	return nil
}

// readState scans the whole relation and returns its tuples, after
// checking every page on disk and the tuples' internal consistency:
// Xmax==0 iff XmaxInvalid, and ctid chains (an updated tuple points to a
// version of the same row whose Xmin is its Xmax; any other tuple points
// to itself).
func readState(r *heap.Relation, sm *smgr.Manager) (model, error) {
	if err := checkDiskPages(sm, r.RelFileID()); err != nil {
		return nil, err
	}
	s, err := r.Scan(heap.SeeAll)
	if err != nil {
		return nil, err
	}
	m := model{}
	vals := make([]types.Datum, 3)
	for {
		tid, tup, err := s.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if err := r.Deform(tup, vals); err != nil {
			return nil, fmt.Errorf("tuple %s: %w", tid, err)
		}
		if (tup.Xmax() == 0) != tup.HasInfomaskBits(tuple.InfomaskXmaxInvalid) {
			return nil, fmt.Errorf("tuple %s: xmax %d with infomask %#x", tid, tup.Xmax(), tup.Infomask())
		}
		m[tid] = tupState{
			ID: vals[0].Int8(), Val: vals[1].Int8(),
			Xmin: tup.Xmin(), Xmax: tup.Xmax(),
			LockOnly: tup.HasInfomaskBits(tuple.InfomaskXmaxLockOnly),
			Updated:  tup.HasInfomaskBits(tuple.InfomaskUpdated),
			Ctid:     tup.Ctid(),
		}
	}
	for tid, s := range m {
		if !s.Updated {
			if s.Ctid != tid {
				return nil, fmt.Errorf("tuple %s (row %d) not updated but ctid %s", tid, s.ID, s.Ctid)
			}
			continue
		}
		next, ok := m[s.Ctid]
		if !ok || next.ID != s.ID || next.Xmin != s.Xmax {
			return nil, fmt.Errorf("tuple %s (row %d, xmax %d): broken ctid chain to %s (%+v, found %v)",
				tid, s.ID, s.Xmax, s.Ctid, next, ok)
		}
	}
	return m, nil
}

// liveRows returns id -> val of the current versions in m (no Xmax or a
// lock-only Xmax), failing on a row with two current versions.
func liveRows(m model) (map[int64]int64, error) {
	rows := map[int64]int64{}
	for tid, s := range m {
		if s.Xmax != 0 && !s.LockOnly {
			continue
		}
		if _, dup := rows[s.ID]; dup {
			return nil, fmt.Errorf("row %d has two current versions (one at %s)", s.ID, tid)
		}
		rows[s.ID] = s.Val
	}
	return rows, nil
}
