package crash

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// worker runs heap operations on its own rows through its own Relation
// handle and records them.
type worker struct {
	w    int
	rng  *rand.Rand
	base model // state of the worker's rows at the start of the round
	cur  model // current expected state
	ops  []op  // operations of this round, in order

	liveIDs []int64
	liveTID map[int64]tuple.TID
	nextID  int64

	// acked is the number of operations of this round whose WAL was
	// flushed (Engine.Flush returned) — the acknowledged ones.
	acked atomic.Int64
}

func newWorker(w int, seed int64, base model) *worker {
	wk := &worker{w: w, rng: rand.New(rand.NewSource(seed)), base: base, cur: base.clone(),
		liveTID: map[int64]tuple.TID{}, nextID: int64(w) * idSpace}
	for tid, s := range base {
		if s.ID >= wk.nextID {
			wk.nextID = s.ID + 1
		}
		if s.Xmax == 0 || s.LockOnly {
			wk.liveIDs = append(wk.liveIDs, s.ID)
			wk.liveTID[s.ID] = tid
		}
	}
	return wk
}

func (wk *worker) removeLive(i int) {
	delete(wk.liveTID, wk.liveIDs[i])
	wk.liveIDs[i] = wk.liveIDs[len(wk.liveIDs)-1]
	wk.liveIDs = wk.liveIDs[:len(wk.liveIDs)-1]
}

// run performs up to maxOps operations until stop is set.
func (wk *worker) run(e *xlog.Engine, xids *atomic.Uint64, maxOps int, stop *atomic.Bool) error {
	r, err := heap.OpenLogged(e, relID, desc)
	if err != nil {
		return err
	}
	lg := &lsnLogger{inner: r.Logger}
	r.Logger = lg
	for n := 0; n < maxOps && !stop.Load(); n++ {
		padLen := wk.rng.Intn(200)
		if wk.rng.Intn(10) == 0 {
			padLen = 1500 + wk.rng.Intn(2500) // forces cross-page updates
		}
		o := op{xid: xids.Add(1), val: wk.rng.Int63n(1 << 40)}
		k := wk.rng.Intn(100)
		switch {
		case k < 45 || len(wk.liveIDs) == 0:
			o.kind, o.id = opInsert, wk.nextID
			wk.nextID++
			o.tid, err = r.Insert(rowValues(o.id, o.val, padding(padLen, 'a')), o.xid, 0)
			if err == nil {
				wk.liveIDs = append(wk.liveIDs, o.id)
				wk.liveTID[o.id] = o.tid
			}
		case k < 75:
			i := wk.rng.Intn(len(wk.liveIDs))
			o.kind, o.id, o.old = opUpdate, wk.liveIDs[i], wk.liveTID[wk.liveIDs[i]]
			o.tid, err = r.Update(o.old, rowValues(o.id, o.val, padding(padLen, 'A')), o.xid, 0)
			if err == nil {
				wk.liveTID[o.id] = o.tid
			}
		case k < 85:
			i := wk.rng.Intn(len(wk.liveIDs))
			o.kind, o.id, o.tid = opDelete, wk.liveIDs[i], wk.liveTID[wk.liveIDs[i]]
			if err = r.SetXmax(o.tid, o.xid, 0, false); err == nil {
				wk.removeLive(i)
			}
		case k < 95:
			i := wk.rng.Intn(len(wk.liveIDs))
			o.kind, o.id, o.tid = opLock, wk.liveIDs[i], wk.liveTID[wk.liveIDs[i]]
			err = r.SetXmax(o.tid, o.xid, 0, true)
		default:
			// Hint bits: not WAL-logged themselves, but the first one on
			// a page after a checkpoint logs a full-page image.
			tid := wk.liveTID[wk.liveIDs[wk.rng.Intn(len(wk.liveIDs))]]
			buf, err := r.ReadBuffer(tid.Block)
			if err != nil {
				return err
			}
			err = heap.SetHintBits(buf, tid.Offset, tuple.InfomaskXminCommitted)
			buf.Release()
			if err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("worker %d: %v of row %d: %w", wk.w, o.kind, o.id, err)
		}
		o.lsn = lg.last
		wk.ops = append(wk.ops, o)
		wk.cur.apply(o)
		if wk.rng.Intn(6) == 0 {
			// "Commit": acknowledge everything so far.
			if err := e.Flush(o.lsn); err != nil {
				return err
			}
			wk.acked.Store(int64(len(wk.ops)))
		}
	}
	return nil
}

// match returns the length k >= acked of the prefix of the worker's
// operations whose result is got, or -1.
func (wk *worker) match(got model, acked int) int {
	m := wk.base.clone()
	for k := 0; ; k++ {
		if k >= acked && len(m) == len(got) && m.equal(got) {
			return k
		}
		if k == len(wk.ops) {
			return -1
		}
		m.apply(wk.ops[k])
	}
}

func split(m model, workers int) []model {
	parts := make([]model, workers)
	for i := range parts {
		parts[i] = model{}
	}
	for tid, s := range m {
		parts[s.ID/idSpace][tid] = s
	}
	return parts
}

// TestRandomCrash runs a concurrent heap workload (inserts, updates,
// deletes, row locks, hint bits) with periodic checkpoints on a MemFS,
// crashes it at a random file system operation with torn writes, sometimes
// crashes again during recovery, recovers and checks that:
//
//   - every page on disk has a valid header and checksum;
//   - tuples are internally consistent (ctid chains, xmax/infomask);
//   - each worker's rows are exactly the result of a prefix of its
//     operations, at least as long as its acknowledged prefix;
//   - the prefixes are consistent with one WAL cut: every included
//     operation's LSN is below every excluded one's.
//
// Each seed runs several crash/recover rounds on the same database.
func TestRandomCrash(t *testing.T) {
	seeds, rounds, maxOps := 150, 4, 400
	if testing.Short() {
		seeds, rounds, maxOps = 20, 3, 150
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runRandomCrash(t, int64(seed), rounds, maxOps) })
	}
}

func runRandomCrash(t *testing.T, seed int64, rounds, maxOps int) {
	const workers = 4
	rng := rand.New(rand.NewSource(seed))
	opts := engineOptions(t, 24)
	fsys := vfs.NewMem()
	e, err := xlog.Open(fsys, dataDir, opts)
	must(t, err)
	_, err = heap.CreateLogged(e, relID, desc)
	must(t, err)
	must(t, e.Flush(e.Log().InsertLSN()))
	bases := make([]model, workers)
	for i := range bases {
		bases[i] = model{}
	}
	var totalOps, totalAcked, midCrashes int

	for round := 0; round < rounds; round++ {
		var xids atomic.Uint64
		xids.Store(e.RecoveredNextXID())
		wks := make([]*worker, workers)
		for w := range wks {
			wks[w] = newWorker(w, seed*1000+int64(round*workers+w), bases[w])
		}

		// Crash at a random file system operation.
		var (
			stop     atomic.Bool
			fsOps    atomic.Int64
			snapMu   sync.Mutex
			snap     *vfs.MemFS
			ackedAt  = make([]int, workers)
			crashAt  = 20 + rng.Int63n(int64(maxOps)*workers/2)
			crashOpt = vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true}
		)
		takeSnapshot := func() {
			snapMu.Lock()
			defer snapMu.Unlock()
			if snap != nil {
				return
			}
			// Read the acknowledgements BEFORE the snapshot: an operation
			// counted here had its WAL fsynced before the crash.
			for w, wk := range wks {
				ackedAt[w] = int(wk.acked.Load())
			}
			snap = fsys.Crash(crashOpt)
			stop.Store(true)
		}
		fsys.SetFaultHook(func(vfs.Op, string) error {
			if fsOps.Add(1) == crashAt {
				takeSnapshot()
			}
			return nil
		})

		var wg sync.WaitGroup
		errs := make(chan error, workers+1)
		for _, wk := range wks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := wk.run(e, &xids, maxOps, &stop); err != nil && !stop.Load() {
					errs <- err
				}
			}()
		}
		ckptDone := make(chan struct{})
		go func() {
			defer close(ckptDone)
			for !stop.Load() {
				time.Sleep(time.Duration(rng.Intn(3000)) * time.Microsecond)
				if err := e.Checkpoint(false); err != nil && !stop.Load() {
					errs <- err
					return
				}
			}
		}()
		wg.Wait()
		if stop.Load() {
			midCrashes++
		}
		takeSnapshot() // if the workload ended before crashAt
		<-ckptDone
		fsys.SetFaultHook(nil)
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: workload: %v", round, err)
		}
		// The old engine is abandoned, as after a power loss.

		// Sometimes crash again in the middle of recovery.
		fsys = snap
		if rng.Intn(2) == 0 {
			fsys.SetFaultHook(vfs.FailAfter(rng.Intn(60), vfs.OpWrite, vfs.OpSync, vfs.OpSyncDir,
				vfs.OpRename, vfs.OpTruncate, vfs.OpRemove))
			if e1, err := xlog.Open(fsys, dataDir, opts); err == nil {
				_ = e1 // recovery got through; abandon it too
			}
			fsys.SetFaultHook(nil)
			fsys = fsys.Crash(vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true})
		}

		e, err = xlog.Open(fsys, dataDir, opts)
		if err != nil {
			t.Fatalf("round %d: recovery: %v", round, err)
		}
		r, err := heap.OpenLogged(e, relID, desc)
		must(t, err)
		got, err := readState(r, e.Smgr())
		if err != nil {
			t.Fatalf("round %d: after recovery: %v", round, err)
		}
		if _, err := liveRows(got); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		parts := split(got, workers)
		included := page.LSN(0)
		excluded := page.LSN(1<<63 - 1)
		var maxXID uint64
		for w, wk := range wks {
			k := wk.match(parts[w], ackedAt[w])
			if k < 0 {
				t.Fatalf("round %d worker %d: recovered rows (%d tuples) match no prefix of its %d operations with at least %d acknowledged",
					round, w, len(parts[w]), len(wk.ops), ackedAt[w])
			}
			if k > 0 {
				included = max(included, wk.ops[k-1].lsn)
				for _, o := range wk.ops[:k] {
					maxXID = max(maxXID, o.xid)
				}
			}
			if k < len(wk.ops) {
				excluded = min(excluded, wk.ops[k].lsn)
			}
			totalOps += len(wk.ops)
			totalAcked += ackedAt[w]
			bases[w] = parts[w]
		}
		if included >= excluded {
			t.Fatalf("round %d: recovered state is not a WAL prefix: an operation at LSN %d is included but one at %d is not",
				round, included, excluded)
		}
		if e.RecoveredNextXID() <= maxXID {
			t.Fatalf("round %d: recovered next XID %d <= replayed XID %d", round, e.RecoveredNextXID(), maxXID)
		}
	}

	// Clean shutdown and restart: nothing replayed, same contents.
	r, err := heap.OpenLogged(e, relID, desc)
	must(t, err)
	before, err := readState(r, e.Smgr())
	must(t, err)
	must(t, e.Close())
	e, err = xlog.Open(fsys, dataDir, opts)
	must(t, err)
	defer e.Close()
	if e.Recovered() {
		t.Fatal("recovery after clean shutdown")
	}
	r, err = heap.OpenLogged(e, relID, desc)
	must(t, err)
	after, err := readState(r, e.Smgr())
	must(t, err)
	if !before.equal(after) {
		t.Fatal("contents changed across clean restart")
	}
	if totalOps == 0 || totalAcked == 0 {
		t.Fatalf("workload did nothing useful: %d ops, %d acknowledged", totalOps, totalAcked)
	}
	t.Logf("%d rounds (%d crashed mid-workload): %d operations, %d acknowledged, %d tuples at the end",
		rounds, midCrashes, totalOps, totalAcked, len(after))
}

func (k opKind) String() string {
	switch k {
	case opInsert:
		return "insert"
	case opUpdate:
		return "update"
	case opDelete:
		return "delete"
	case opLock:
		return "lock"
	}
	return fmt.Sprintf("opKind(%d)", int(k))
}
