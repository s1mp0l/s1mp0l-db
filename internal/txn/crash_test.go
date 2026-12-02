package txn

import (
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

// Crash test model. Rows are only ever deleted by the worker that
// inserted them, so there are no write conflicts; what is tested is
// atomicity and durability of commit/abort across crashes (with torn
// writes, concurrent checkpoints and hint-bit setting scans) and that no
// XID is reused.

type rowModel struct {
	id   int64
	ins  uint64   // inserting xid
	dels []uint64 // xids that set Xmax (in order)
}

type outcome int32

const (
	outUnknown outcome = iota
	outCommitted
	outAborted
)

type crashWorker struct {
	w   int
	rng *rand.Rand

	mu       sync.Mutex
	rows     map[int64]*rowModel
	tids     map[int64]tuple.TID
	outcomes map[uint64]outcome
	counted  map[uint64]bool
	maxXID   uint64
	nextID   int64
	live     []int64 // rows this worker believes committed and not deleted
}

func (wk *crashWorker) run(m *Manager, r *heap.Relation, maxOps int, stop *atomic.Bool, done *atomic.Int64) error {
	for op := 0; op < maxOps && !stop.Load(); op++ {
		tx, err := m.Begin(ReadCommitted)
		if err != nil {
			return err
		}
		xid, err := tx.AssignXID()
		if err != nil {
			return err
		}
		wk.mu.Lock()
		wk.outcomes[xid] = outUnknown
		wk.maxXID = max(wk.maxXID, xid)
		wk.mu.Unlock()

		var inserted, deleted []int64
		for n := wk.rng.Intn(3) + 1; n > 0; n-- {
			id := int64(wk.w)<<40 | wk.nextID
			wk.nextID++
			tid, err := r.Insert(row(id, int64(xid)), xid, tx.CurCID())
			if err != nil {
				return err
			}
			wk.mu.Lock()
			wk.rows[id] = &rowModel{id: id, ins: xid}
			wk.tids[id] = tid
			wk.mu.Unlock()
			inserted = append(inserted, id)
		}
		if len(wk.live) > 0 && wk.rng.Intn(2) == 0 {
			i := wk.rng.Intn(len(wk.live))
			id := wk.live[i]
			var res UpdateResult
			err := r.SetXmaxChecked(wk.tids[id], xid, tx.CurCID(), false, tx.UpdateCheck(&res))
			if err != nil {
				return fmt.Errorf("delete row %d: %w (%+v)", id, err, res)
			}
			wk.mu.Lock()
			wk.rows[id].dels = append(wk.rows[id].dels, xid)
			wk.mu.Unlock()
			deleted = append(deleted, id)
		}
		if err := tx.CommandCounterIncrement(); err != nil {
			return err
		}
		if wk.rng.Intn(4) == 0 {
			if err := tx.Abort(); err != nil {
				return err
			}
			wk.mu.Lock()
			wk.outcomes[xid] = outAborted
			wk.mu.Unlock()
			done.Add(1)
			continue
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		wk.mu.Lock()
		wk.outcomes[xid] = outCommitted
		wk.mu.Unlock()
		done.Add(1)
		wk.live = append(wk.live, inserted...)
		for _, id := range deleted {
			for i, l := range wk.live {
				if l == id {
					wk.live = append(wk.live[:i], wk.live[i+1:]...)
					break
				}
			}
		}
	}
	return nil
}

func TestRandomCrash(t *testing.T) {
	seeds, rounds, maxOps := 40, 3, 300
	if testing.Short() {
		seeds, rounds, maxOps = 8, 3, 120
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runRandomCrash(t, int64(seed), rounds, maxOps) })
	}
}

func runRandomCrash(t *testing.T, seed int64, rounds, maxOps int) {
	const workers = 4
	rng := rand.New(rand.NewSource(seed))
	fsys := vfs.NewMem()
	m := openMem(t, fsys, 24)
	r, err := heap.CreateLogged(m.Engine(), relID, desc)
	must(t, err)
	must(t, m.Engine().Flush(m.Engine().Log().InsertLSN()))

	wks := make([]*crashWorker, workers)
	for w := range wks {
		wks[w] = &crashWorker{w: w, rows: map[int64]*rowModel{}, tids: map[int64]tuple.TID{}, outcomes: map[uint64]outcome{}, counted: map[uint64]bool{}}
	}
	var totalCommitted, totalAborted, totalUnknown int

	for round := 0; round < rounds; round++ {
		for w, wk := range wks {
			wk.rng = rand.New(rand.NewSource(seed*1000 + int64(round*workers+w)))
		}
		var (
			stop     atomic.Bool
			fsOps    atomic.Int64
			done     atomic.Int64 // transactions finished by the workers
			minDone  = 10 + rng.Int63n(30)
			snapMu   sync.Mutex
			snap     *vfs.MemFS
			acked    = make([]map[uint64]outcome, workers)
			present  = make([]map[uint64]bool, workers)
			crashAt  = 1 + rng.Int63n(int64(maxOps)*workers*4)
			crashOpt = vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true}
		)
		takeSnapshot := func() {
			snapMu.Lock()
			defer snapMu.Unlock()
			if snap != nil {
				return
			}
			// Outcomes acknowledged BEFORE the crash point.
			for w, wk := range wks {
				wk.mu.Lock()
				acked[w] = make(map[uint64]outcome, len(wk.outcomes))
				for x, o := range wk.outcomes {
					acked[w][x] = o
				}
				wk.mu.Unlock()
			}
			snap = fsys.Crash(crashOpt)
			// Workers kept running while the acknowledgements were
			// copied: every transaction that may have reached the
			// image is known by now.
			for w, wk := range wks {
				wk.mu.Lock()
				present[w] = make(map[uint64]bool, len(wk.outcomes))
				for x := range wk.outcomes {
					present[w][x] = true
				}
				wk.mu.Unlock()
			}
			stop.Store(true)
		}
		fsys.SetFaultHook(func(vfs.Op, string) error {
			// The checkpointer and the reader perform file operations
			// too, and with few CPUs (-cpu 1) they can run for a long
			// time before the workers are scheduled: only count
			// operations once the workers have finished minDone
			// transactions, so that every round crashes amid real work.
			if done.Load() < minDone {
				return nil
			}
			if fsOps.Add(1) == crashAt {
				takeSnapshot()
			}
			return nil
		})

		var wg sync.WaitGroup
		errs := make(chan error, workers+2)
		for _, wk := range wks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := wk.run(m, r, maxOps, &stop, &done); err != nil && !stop.Load() {
					errs <- err
				}
			}()
		}
		bgDone := make(chan struct{})
		var bg sync.WaitGroup
		bg.Add(2)
		go func() { // checkpointer
			defer bg.Done()
			for !stop.Load() {
				select {
				case <-bgDone:
					return
				case <-time.After(time.Duration(rng.Intn(3000)) * time.Microsecond):
				}
				if err := m.Engine().Checkpoint(false); err != nil && !stop.Load() {
					errs <- err
					return
				}
			}
		}()
		go func() { // hint-bit setting reader
			defer bg.Done()
			for !stop.Load() {
				select {
				case <-bgDone:
					return
				case <-time.After(time.Duration(rand.Intn(500)) * time.Microsecond):
				}
				tx, err := m.Begin(ReadCommitted)
				if err != nil {
					return
				}
				s, _ := tx.Snapshot()
				v := m.HeapVisibility(r, s)
				sc, err := r.Scan(v)
				if err == nil {
					for {
						if _, _, err := sc.Next(); err != nil {
							break
						}
						if err := v.ApplyHints(); err != nil && !stop.Load() {
							errs <- err
							break
						}
					}
				}
				_ = tx.Commit()
			}
		}()
		wg.Wait()
		close(bgDone)
		bg.Wait()
		takeSnapshot() // if the workload ended before crashAt
		fsys.SetFaultHook(nil)
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: workload: %v", round, err)
		}

		// Recover from the crashed image; the old manager is abandoned.
		fsys = snap
		if rng.Intn(2) == 0 {
			// Crash again in the middle of recovery.
			fsys.SetFaultHook(vfs.FailAfter(rng.Intn(60), vfs.OpWrite, vfs.OpSync, vfs.OpSyncDir,
				vfs.OpRename, vfs.OpTruncate, vfs.OpRemove))
			_, _ = Open(fsys, dataDir, testOptions(24)) // abandoned either way
			fsys.SetFaultHook(nil)
			fsys = fsys.Crash(vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true})
		}
		m, err = Open(fsys, dataDir, testOptions(24))
		if err != nil {
			t.Fatalf("round %d: recovery: %v", round, err)
		}
		r, err = heap.OpenLogged(m.Engine(), relID, desc)
		must(t, err)
		// Forget what the workers did after the crash point: those
		// transactions never happened (and their XIDs may be reused).
		for w, wk := range wks {
			// The outcomes as of the crash point: acknowledged ones,
			// unknown for those that may or may not have finished.
			// Transactions that only started afterwards are dropped.
			out := make(map[uint64]outcome, len(present[w]))
			for x := range present[w] {
				out[x] = acked[w][x] // outUnknown if missing
			}
			wk.outcomes = out
			for id, rm := range wk.rows {
				if _, ok := wk.outcomes[rm.ins]; !ok {
					delete(wk.rows, id)
					delete(wk.tids, id)
					continue
				}
				dels := rm.dels[:0]
				for _, d := range rm.dels {
					if _, ok := wk.outcomes[d]; ok {
						dels = append(dels, d)
					}
				}
				rm.dels = dels
			}
		}
		c, a, u := verifyCrash(t, round, m, r, wks, acked)
		totalCommitted += c
		totalAborted += a
		totalUnknown += u

		// Reset the workers' view to the recovered truth.
		for _, wk := range wks {
			wk.live = wk.live[:0]
			for x, o := range wk.outcomes {
				if o == outUnknown {
					st, err := m.Status(x)
					must(t, err)
					if st == XidCommitted {
						wk.outcomes[x] = outCommitted
					} else {
						wk.outcomes[x] = outAborted
					}
				}
			}
			for id, rm := range wk.rows {
				if wk.outcomes[rm.ins] == outCommitted && !anyCommitted(rm.dels, wk.outcomes) {
					wk.live = append(wk.live, id)
				}
			}
		}
	}

	// Clean restart keeps everything.
	tx := begin(t, m, ReadCommitted)
	s, _ := tx.Snapshot()
	before := scanRows(t, m, r, s)
	must(t, tx.Commit())
	must(t, m.Close())
	m = openMem(t, fsys, 24)
	defer m.Close()
	if m.Engine().Recovered() {
		t.Fatal("recovery after clean shutdown")
	}
	r, err = heap.OpenLogged(m.Engine(), relID, desc)
	must(t, err)
	tx = begin(t, m, ReadCommitted)
	s, _ = tx.Snapshot()
	after := scanRows(t, m, r, s)
	must(t, tx.Commit())
	if len(before) != len(after) {
		t.Fatalf("clean restart changed visible rows: %d -> %d", len(before), len(after))
	}
	if totalCommitted == 0 || totalAborted == 0 {
		t.Fatalf("workload did nothing useful: %d committed, %d aborted", totalCommitted, totalAborted)
	}
	t.Logf("acked committed %d, acked aborted %d, in flight at crash %d; %d rows visible at the end",
		totalCommitted, totalAborted, totalUnknown, len(after))
}

func anyCommitted(xids []uint64, out map[uint64]outcome) bool {
	for _, x := range xids {
		if out[x] == outCommitted {
			return true
		}
	}
	return false
}

// verifyCrash checks the recovered state against the model and returns
// the number of acked commits, acked aborts and in-flight transactions of
// this round.
func verifyCrash(t *testing.T, round int, m *Manager, r *heap.Relation, wks []*crashWorker, acked []map[uint64]outcome) (int, int, int) {
	t.Helper()
	var nc, na, nu int
	status := map[uint64]XidStatus{}
	var maxXID uint64
	for w, wk := range wks {
		for x := range wk.outcomes {
			maxXID = max(maxXID, x)
			st, err := m.Status(x)
			if err != nil {
				t.Fatalf("round %d: status of %d: %v", round, x, err)
			}
			if st == XidInProgress {
				t.Fatalf("round %d: xid %d in progress after recovery", round, x)
			}
			status[x] = st
			switch o, ok := acked[w][x]; {
			case ok && o == outCommitted:
				if st != XidCommitted {
					cs, cerr := m.CLOG().Status(x)
					t.Fatalf("round %d: acknowledged commit of xid %d lost (%s) clog=%s %v nextxid=%d", round, x, st, cs, cerr, m.Engine().RecoveredNextXID())
				}
			case ok && o == outAborted:
				if st != XidAborted {
					t.Fatalf("round %d: acknowledged abort of xid %d is %s", round, x, st)
				}
			}
		}
		for x, o := range acked[w] {
			if wk.counted[x] {
				continue // counted in an earlier round
			}
			wk.counted[x] = true
			switch o {
			case outCommitted:
				nc++
			case outAborted:
				na++
			default:
				nu++
			}
		}
	}
	// No XID reuse.
	tx := begin(t, m, ReadCommitted)
	nx, err := tx.AssignXID()
	must(t, err)
	if nx <= maxXID {
		t.Fatalf("round %d: xid %d handed out again after recovery (max before %d)", round, nx, maxXID)
	}
	must(t, tx.Abort())

	// Visible rows are exactly those inserted by a committed transaction
	// and not deleted by a committed one.
	tx = begin(t, m, ReadCommitted)
	s, err := tx.Snapshot()
	must(t, err)
	got := scanRows(t, m, r, s)
	must(t, tx.Commit())
	committed := func(x uint64) bool { return status[x] == XidCommitted }
	want := 0
	for _, wk := range wks {
		for id, rm := range wk.rows {
			vis := committed(rm.ins)
			for _, d := range rm.dels {
				if committed(d) {
					vis = false
				}
			}
			val, present := got[id]
			if vis != present {
				t.Fatalf("round %d: row %d (ins %d %s, dels %v): visible=%v, want %v",
					round, id, rm.ins, status[rm.ins], rm.dels, present, vis)
			}
			if vis {
				want++
				if uint64(val) != rm.ins {
					t.Fatalf("round %d: row %d has val %d, want %d", round, id, val, rm.ins)
				}
			}
		}
	}
	if len(got) != want {
		t.Fatalf("round %d: %d visible rows, model has %d", round, len(got), want)
	}
	return nc, na, nu
}

// TestCrashBeforeFlushIsAborted: a transaction whose commit record never
// reached disk is aborted after the crash, its rows invisible; an
// acknowledged one survives.
func TestCrashBeforeFlushIsAborted(t *testing.T) {
	fsys := vfs.NewMem()
	m := openMem(t, fsys, 16)
	r, err := heap.CreateLogged(m.Engine(), relID, desc)
	must(t, err)
	ok := begin(t, m, ReadCommitted)
	okX, err := ok.AssignXID()
	must(t, err)
	_, err = r.Insert(row(1, 1), okX, 0)
	must(t, err)
	must(t, ok.Commit())

	lost := begin(t, m, ReadCommitted)
	lostX, err := lost.AssignXID()
	must(t, err)
	_, err = r.Insert(row(2, 2), lostX, 0)
	must(t, err)
	// Write the heap pages (WAL is flushed up to their LSN first, so the
	// insert record is durable) but the commit record never is.
	must(t, m.Engine().Pool().FlushAll())

	crashed := fsys.Crash(vfs.CrashOptions{Seed: 1, TornWrites: true})
	m2 := openMem(t, crashed, 16)
	defer m2.Close()
	r2, err := heap.OpenLogged(m2.Engine(), relID, desc)
	must(t, err)
	if st, _ := m2.Status(lostX); st != XidAborted {
		t.Fatalf("unflushed commit: %s", st)
	}
	if st, _ := m2.Status(okX); st != XidCommitted {
		t.Fatalf("acked commit: %s", st)
	}
	tx := begin(t, m2, ReadCommitted)
	s, _ := tx.Snapshot()
	got := scanRows(t, m2, r2, s)
	if len(got) != 1 || got[1] != 1 {
		t.Fatalf("visible after crash: %v", got)
	}
	must(t, tx.Commit())
	// The row of the crashed transaction got XminInvalid.
	sc, err := r2.Scan(heap.SeeAll)
	must(t, err)
	for {
		_, tup, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		must(t, err)
		if tup.Xmin() == lostX && tup.Infomask()&tuple.InfomaskXminInvalid == 0 {
			t.Fatal("no XminInvalid hint on crashed insert")
		}
	}
}
