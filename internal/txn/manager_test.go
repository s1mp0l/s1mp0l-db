package txn

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn/clog"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

const (
	dataDir = "/db"
	relID   = smgr.RelFileID(16384)
)

var desc = tuple.NewDesc(
	tuple.Attribute{Name: "id", Type: types.Int8, Typmod: -1},
	tuple.Attribute{Name: "val", Type: types.Int8, Typmod: -1},
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testOptions(nbuffers int) Options {
	return Options{Engine: xlog.Options{NBuffers: nbuffers, WAL: wal.Options{SegmentSize: 64 << 10, BufferSize: 32 << 10}}}
}

func openMem(t testing.TB, fsys vfs.FS, nbuffers int) *Manager {
	t.Helper()
	m, err := Open(fsys, dataDir, testOptions(nbuffers))
	must(t, err)
	return m
}

func begin(t testing.TB, m *Manager, iso IsolationLevel) *Txn {
	t.Helper()
	tx, err := m.Begin(iso)
	must(t, err)
	return tx
}

func row(id, val int64) []types.Datum { return []types.Datum{types.NewInt8(id), types.NewInt8(val)} }

// scanRows returns id -> val of the rows visible to snapshot s, applying
// hint bits as it goes.
func scanRows(t testing.TB, m *Manager, r *heap.Relation, s *Snapshot) map[int64]int64 {
	t.Helper()
	v := m.HeapVisibility(r, s)
	sc, err := r.Scan(v)
	must(t, err)
	out := map[int64]int64{}
	vals := make([]types.Datum, 2)
	for {
		_, tup, err := sc.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		must(t, v.ApplyHints())
		must(t, sc.Deform(tup, vals))
		id := vals[0].Int8()
		if _, dup := out[id]; dup {
			t.Fatalf("row %d visible twice to %v", id, s)
		}
		out[id] = vals[1].Int8()
	}
	must(t, v.Err())
	return out
}

func TestLifecycle(t *testing.T) {
	m := openMem(t, vfs.NewMem(), 32)
	defer m.Close()
	e := m.Engine()

	// Read-only transactions write nothing.
	before := e.Log().InsertLSN()
	ro := begin(t, m, ReadCommitted)
	if _, err := ro.Snapshot(); err != nil {
		t.Fatal(err)
	}
	must(t, ro.Commit())
	ro2 := begin(t, m, RepeatableRead)
	must(t, ro2.Abort())
	if e.Log().InsertLSN() != before {
		t.Fatal("read-only transactions wrote WAL")
	}
	if ro.Commit() != ErrNotActive || ro2.Abort() != ErrNotActive {
		t.Fatal("ending an ended transaction")
	}

	t1 := begin(t, m, ReadCommitted)
	x1, err := t1.AssignXID()
	must(t, err)
	if x2, _ := t1.AssignXID(); x2 != x1 {
		t.Fatal("AssignXID not idempotent")
	}
	locks := m.Locks().(*lock.Manager)
	if !locks.Holds(t1.Owner(), lock.TransactionTag(x1), lock.Exclusive) {
		t.Fatal("no lock on own xid")
	}
	if st, _ := m.Status(x1); st != XidInProgress {
		t.Fatalf("status %s", st)
	}
	t2 := begin(t, m, ReadCommitted)
	x2, err := t2.AssignXID()
	must(t, err)
	if x2 <= x1 {
		t.Fatalf("xids not increasing: %d then %d", x1, x2)
	}
	must(t, t1.Commit())
	if e.Log().FlushedLSN() < e.Log().InsertLSN() {
		t.Fatal("commit record not flushed")
	}
	must(t, t2.Abort())
	if st, _ := m.Status(x1); st != XidCommitted {
		t.Fatalf("x1 %s", st)
	}
	if st, _ := m.Status(x2); st != XidAborted {
		t.Fatalf("x2 %s", st)
	}
	if ok, _ := m.DidAbort(x2); !ok {
		t.Fatal("DidAbort")
	}
	if locks.Holds(t1.Owner(), lock.TransactionTag(x1), lock.Exclusive) {
		t.Fatal("lock kept after commit")
	}
	if m.IsInProgress(x1) || m.IsInProgress(x2) {
		t.Fatal("still running")
	}

	// Command ids.
	t3 := begin(t, m, ReadCommitted)
	if t3.CurCID() != 0 {
		t.Fatal("cid")
	}
	must(t, t3.CommandCounterIncrement())
	s, _ := t3.Snapshot()
	if s.CurCID != 1 {
		t.Fatal("snapshot cid")
	}
	must(t, t3.Commit())
}

func TestOIDs(t *testing.T) {
	fsys := vfs.NewMem()
	m := openMem(t, fsys, 16)
	seen := map[uint32]bool{}
	var last uint32
	for i := 0; i < OIDBatch+10; i++ {
		o, err := m.AllocOID()
		must(t, err)
		if o < xlog.DefaultFirstOID || seen[o] || o <= last {
			t.Fatalf("bad oid %d after %d", o, last)
		}
		seen[o] = true
		last = o
	}
	// Crash without any flush of later work: OIDs are not reused.
	crashed := fsys.Crash(vfs.CrashOptions{Seed: 1, TornWrites: true})
	m2 := openMem(t, crashed, 16)
	o, err := m2.AllocOID()
	must(t, err)
	if o <= last {
		t.Fatalf("OID %d reused after crash (last %d)", o, last)
	}
	// Clean restart too.
	must(t, m2.Close())
	m3 := openMem(t, crashed, 16)
	o2, err := m3.AllocOID()
	must(t, err)
	if o2 <= o {
		t.Fatalf("OID %d reused after restart (last %d)", o2, o)
	}
	must(t, m3.Close())
}

// TestCommitAbortRedo: statuses survive a crash without checkpoint, an
// unacknowledged commit is not lost if its record was flushed by a later
// commit, running transactions become aborted, XIDs are never reused.
func TestCommitAbortRedo(t *testing.T) {
	fsys := vfs.NewMem()
	m := openMem(t, fsys, 16)
	var committed, aborted []uint64
	// Enough transactions to span three commit-log pages.
	for i := 0; i < 2*clog.XidsPerPage+100; i++ {
		tx := begin(t, m, ReadCommitted)
		xid, err := tx.AssignXID()
		must(t, err)
		switch {
		case i%500 == 0:
			must(t, tx.Commit())
			committed = append(committed, xid)
		case i%500 == 1:
			must(t, tx.Abort())
			aborted = append(aborted, xid)
		default:
			must(t, tx.Abort())
		}
	}
	runningTx := begin(t, m, ReadCommitted)
	runningXID, err := runningTx.AssignXID()
	must(t, err)
	unflushedTx := begin(t, m, ReadCommitted)
	_, err = unflushedTx.AssignXID()
	must(t, err)
	_ = unflushedTx.Abort() // abort record not flushed
	maxXID := m.NextXIDToAssign() - 1
	if clog.PageOf(maxXID) < 2 {
		t.Fatalf("test does not span pages: max xid %d", maxXID)
	}

	crashed := fsys.Crash(vfs.CrashOptions{Seed: 7, TornWrites: true})
	m2 := openMem(t, crashed, 16)
	defer m2.Close()
	if !m2.Engine().Recovered() {
		t.Fatal("no recovery")
	}
	for _, x := range committed {
		if st, err := m2.Status(x); err != nil || st != XidCommitted {
			t.Fatalf("committed xid %d: %s %v", x, st, err)
		}
	}
	for _, x := range aborted {
		if st, err := m2.Status(x); err != nil || st != XidAborted {
			t.Fatalf("aborted xid %d: %s %v", x, st, err)
		}
	}
	if st, _ := m2.Status(runningXID); st != XidAborted {
		t.Fatalf("crashed running xid: %s", st)
	}
	tx := begin(t, m2, ReadCommitted)
	x, err := tx.AssignXID()
	must(t, err)
	if x <= maxXID {
		t.Fatalf("xid %d reused (max before crash %d)", x, maxXID)
	}
	must(t, tx.Commit())
}

// TestXIDNotReusedWithoutWAL: XIDs that were assigned but never appeared
// in any record are not reused after a crash either.
func TestXIDNotReusedWithoutWAL(t *testing.T) {
	fsys := vfs.NewMem()
	m := openMem(t, fsys, 16)
	var last uint64
	for i := 0; i < 10; i++ {
		tx := begin(t, m, ReadCommitted)
		x, err := tx.AssignXID()
		must(t, err)
		last = x
		// No commit or abort: nothing but the limit record is logged.
	}
	crashed := fsys.Crash(vfs.CrashOptions{Seed: 3})
	m2 := openMem(t, crashed, 16)
	defer m2.Close()
	tx := begin(t, m2, ReadCommitted)
	x, err := tx.AssignXID()
	must(t, err)
	if x <= last {
		t.Fatalf("xid %d reused (last %d)", x, last)
	}
	must(t, tx.Commit())
	// Checkpoints record the limit, not just the next XID.
	if got := m2.Engine().Control().NextXID; got < last {
		t.Fatalf("control file next xid %d < %d", got, last)
	}
}

func TestWaitForXact(t *testing.T) {
	m := openMem(t, vfs.NewMem(), 16)
	defer m.Close()
	t1 := begin(t, m, ReadCommitted)
	x1, err := t1.AssignXID()
	must(t, err)
	t2 := begin(t, m, ReadCommitted)

	done := make(chan error, 1)
	go func() { done <- m.WaitForXact(context.Background(), t2, x1) }()
	// Wait until t2 is really waiting (not a fixed sleep).
	locks := m.Locks().(*lock.Manager)
	deadline := time.Now().Add(30 * time.Second)
	for len(locks.WaitsFor(t2.Owner())) == 0 {
		select {
		case err := <-done:
			t.Fatalf("WaitForXact returned before commit: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("WaitForXact did not wait:\n%s", locks.Dump())
		}
		time.Sleep(time.Millisecond)
	}
	must(t, t1.Commit())
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("WaitForXact did not return after commit")
	}

	// Finished xid: immediate.
	must(t, m.WaitForXact(context.Background(), t2, x1))
	// Context cancellation.
	t3 := begin(t, m, ReadCommitted)
	x3, err := t3.AssignXID()
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.WaitForXact(ctx, t2, x3); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled wait: %v", err)
	}
	if err := m.WaitForXact(context.Background(), t3, x3); err == nil {
		t.Fatal("waiting for oneself")
	}
	must(t, t3.Abort())
	must(t, t2.Commit())
}

func TestWaitForXactDeadlock(t *testing.T) {
	m := openMem(t, vfs.NewMem(), 16)
	defer m.Close()
	t1 := begin(t, m, ReadCommitted)
	t2 := begin(t, m, ReadCommitted)
	x1, err := t1.AssignXID()
	must(t, err)
	x2, err := t2.AssignXID()
	must(t, err)
	errs := make(chan error, 2)
	go func() { errs <- m.WaitForXact(context.Background(), t1, x2) }()
	go func() { errs <- m.WaitForXact(context.Background(), t2, x1) }()
	// One of them is the deadlock victim; it aborts, which lets the other
	// one finish.
	var first error
	select {
	case first = <-errs:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock not detected")
	}
	if !errors.Is(first, lock.ErrDeadlock) {
		t.Fatalf("expected deadlock error, got %v", first)
	}
	// We don't know which one was the victim: abort both, in turn the
	// survivor's wait ends.
	_ = t1.Abort()
	_ = t2.Abort()
	select {
	case <-errs:
	case <-time.After(10 * time.Second):
		t.Fatal("survivor still waiting")
	}
}

// TestHeapMVCC exercises the snapshot rules end to end on a heap: RC vs
// RR, own changes and command ids, aborted changes, hint bits.
func TestHeapMVCC(t *testing.T) {
	m := openMem(t, vfs.NewMem(), 32)
	defer m.Close()
	r, err := heap.CreateLogged(m.Engine(), relID, desc)
	must(t, err)

	insert := func(tx *Txn, id, val int64) tuple.TID {
		xid, err := tx.AssignXID()
		must(t, err)
		tid, err := r.Insert(row(id, val), xid, tx.CurCID())
		must(t, err)
		return tid
	}
	snapRows := func(tx *Txn) map[int64]int64 {
		s, err := tx.Snapshot()
		must(t, err)
		return scanRows(t, m, r, s)
	}

	setup := begin(t, m, ReadCommitted)
	tidA := insert(setup, 1, 10)
	insert(setup, 2, 20)
	// Own inserts: invisible to the current command, visible after CCI.
	if got := snapRows(setup); len(got) != 0 {
		t.Fatalf("own insert visible to the inserting command: %v", got)
	}
	must(t, setup.CommandCounterIncrement())
	if got := snapRows(setup); len(got) != 2 {
		t.Fatalf("own inserts after CCI: %v", got)
	}
	must(t, setup.Commit())

	rc := begin(t, m, ReadCommitted)
	rr := begin(t, m, RepeatableRead)
	if got := snapRows(rr); len(got) != 2 {
		t.Fatalf("rr first: %v", got)
	}
	// A concurrent writer updates row 1 and inserts row 3, and an
	// aborted one inserts row 4.
	w := begin(t, m, ReadCommitted)
	wx, err := w.AssignXID()
	must(t, err)
	var res UpdateResult
	_, err = r.UpdateChecked(tidA, mustForm(t, row(1, 11)), wx, w.CurCID(), w.UpdateCheck(&res))
	must(t, err)
	insert(w, 3, 30)
	ab := begin(t, m, ReadCommitted)
	insert(ab, 4, 40)
	// Uncommitted changes are invisible (no dirty reads).
	if got := snapRows(rc); got[1] != 10 || len(got) != 2 {
		t.Fatalf("rc saw uncommitted: %v", got)
	}
	// A second updater of row 1 must wait.
	other := begin(t, m, ReadCommitted)
	ox, err := other.AssignXID()
	must(t, err)
	_, err = r.UpdateChecked(tidA, mustForm(t, row(1, 12)), ox, other.CurCID(), other.UpdateCheck(&res))
	if !errors.Is(err, ErrConflict) || res.Result != TMBeingModified || res.Xmax != wx {
		t.Fatalf("concurrent update: %v %+v", err, res)
	}
	must(t, w.Commit())
	must(t, ab.Abort())
	// Now the second updater sees the committed update.
	_, err = r.UpdateChecked(tidA, mustForm(t, row(1, 12)), ox, other.CurCID(), other.UpdateCheck(&res))
	if !errors.Is(err, ErrConflict) || res.Result != TMUpdated || res.Xmax != wx {
		t.Fatalf("update after commit: %v %+v", err, res)
	}
	must(t, other.Abort())

	// RC sees the commit (non-repeatable read), RR does not.
	if got := snapRows(rc); got[1] != 11 || got[3] != 30 || len(got) != 3 {
		t.Fatalf("rc after commit: %v", got)
	}
	if got := snapRows(rr); got[1] != 10 || len(got) != 2 {
		t.Fatalf("rr after commit: %v", got)
	}
	must(t, rc.Commit())
	must(t, rr.Commit())

	// Hint bits were set by the scans: every remaining tuple has its xmin
	// hinted, the aborted insert XminInvalid, the old version of row 1
	// XmaxCommitted.
	sc, err := r.Scan(heap.SeeAll)
	must(t, err)
	n := 0
	for {
		_, tup, err := sc.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		n++
		im := tup.Infomask()
		switch {
		case tup.Xmin() == setup.XID() && tup.Xmax() == wx:
			if im&xmaxC == 0 || im&xminC == 0 {
				t.Errorf("old version of row 1: infomask %#x", im)
			}
		case tup.Xmin() == ab.XID():
			if im&xminI == 0 {
				t.Errorf("aborted insert: infomask %#x", im)
			}
		default:
			if im&xminC == 0 {
				t.Errorf("tuple xmin %d: infomask %#x", tup.Xmin(), im)
			}
		}
	}
	if n != 5 {
		t.Fatalf("%d tuples", n)
	}
}

func mustForm(t testing.TB, vals []types.Datum) tuple.Tuple {
	t.Helper()
	tup, err := tuple.Form(desc, vals)
	must(t, err)
	return tup
}

// TestSnapshotStress checks snapshot invariants under concurrent
// assignment, commit and abort: a transaction known to have finished
// before a snapshot was taken is never in it, every XID in Xip is in
// [Xmin, Xmax), and a committed one is visible to later snapshots.
func TestSnapshotStress(t *testing.T) {
	m := openMem(t, vfs.NewMem(), 64)
	defer m.Close()
	const writers, readers = 6, 4
	iters := 400
	if testing.Short() {
		iters = 150
	}
	var (
		mu       sync.Mutex
		finished = map[uint64]XidStatus{}
	)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errc := make(chan error, writers+readers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				tx, err := m.Begin(ReadCommitted)
				if err != nil {
					errc <- err
					return
				}
				xid, err := tx.AssignXID()
				if err != nil {
					errc <- err
					return
				}
				st := XidCommitted
				if (i+w)%3 == 0 {
					st = XidAborted
					err = tx.Abort()
				} else {
					err = tx.Commit()
				}
				if err != nil {
					errc <- err
					return
				}
				mu.Lock()
				finished[xid] = st
				mu.Unlock()
			}
		}(w)
	}
	var rwg sync.WaitGroup
	for rd := 0; rd < readers; rd++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				mu.Lock()
				known := make(map[uint64]XidStatus, len(finished))
				for x, s := range finished {
					known[x] = s
				}
				mu.Unlock()
				tx, err := m.Begin(RepeatableRead)
				if err != nil {
					errc <- err
					return
				}
				s, err := tx.Snapshot()
				if err != nil {
					errc <- err
					return
				}
				if !slices.IsSorted(s.Xip) || s.Xmin > s.Xmax {
					errc <- errors.New("malformed snapshot " + s.String())
					return
				}
				for _, x := range s.Xip {
					if x < s.Xmin || x >= s.Xmax {
						errc <- errors.New("xip outside bounds " + s.String())
						return
					}
					if _, ok := known[x]; ok {
						errc <- errors.New("finished xid in snapshot " + s.String())
						return
					}
				}
				for x, st := range known {
					if s.XidInSnapshot(x) {
						errc <- errors.New("finished xid considered running")
						return
					}
					ok, err := m.DidCommit(x)
					if err != nil || ok != (st == XidCommitted) {
						errc <- errors.New("commit status mismatch")
						return
					}
				}
				_ = tx.Commit()
			}
		}()
	}
	wg.Wait()
	close(stop)
	rwg.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}
	if got := m.OldestXmin(); got != m.NextXIDToAssign() {
		t.Fatalf("OldestXmin %d with nothing running, next %d", got, m.NextXIDToAssign())
	}
}
