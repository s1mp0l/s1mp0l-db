package btree

import (
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// crashWorker inserts entries and remembers them in order.
type crashWorker struct {
	w     int
	rng   *rand.Rand
	ops   []Entry      // attempted inserts of this round, in order
	acked atomic.Int64 // ops[:acked] are durable (WAL flushed after they returned)
}

// TestRandomCrash runs concurrent inserts (with many splits at all levels)
// and checkpoints, crashes at a random file system operation with torn
// writes (sometimes again during recovery), recovers, and checks:
//
//   - the tree is structurally valid (Verify);
//   - each worker's entries are exactly a prefix of its inserts, at
//     least as long as its acknowledged prefix (WAL is a prefix and
//     every insert is atomic);
//   - point lookups find recovered entries;
//
// then continues on the same database for several rounds, so that
// incomplete splits left by crashes are finished by later inserts.
func TestRandomCrash(t *testing.T) {
	seeds, rounds, perRound := 12, 3, 700
	if testing.Short() {
		seeds, rounds, perRound = 3, 2, 400
	}
	if raceEnabled {
		seeds = (seeds + 1) / 2
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runRandomCrash(t, int64(seed), rounds, perRound) })
	}
}

func runRandomCrash(t *testing.T, seed int64, rounds, perRound int) {
	const workers = 4
	rng := rand.New(rand.NewSource(seed))
	opts := engineOptions(t, 48)
	fsys := vfs.NewMem()
	e, err := xlog.Open(fsys, testDir, opts)
	must(t, err)
	ix, err := Create(e, testRel, padDesc)
	must(t, err)
	must(t, e.Flush(e.Log().InsertLSN()))
	// base[w]: worker w's entries present after the previous recovery.
	base := make([]map[tuple.TID]bool, workers)
	for w := range base {
		base[w] = map[tuple.TID]bool{}
	}
	nextTID := 0
	var totalIncomplete, totalOps, totalAcked int
	// Widen the window between a split and the insertion of its downlink:
	// make the split durable (as a concurrent commit would) and pause, so
	// that crashes often leave incomplete splits behind.
	var hookEngine atomic.Pointer[xlog.Engine]
	splitHook = func(uint32) error {
		if rand.Intn(3) == 0 {
			if he := hookEngine.Load(); he != nil {
				_ = he.Flush(he.Log().InsertLSN())
			}
			time.Sleep(100 * time.Microsecond)
		}
		return nil
	}
	defer func() { splitHook = nil }()

	for round := 0; round < rounds; round++ {
		wks := make([]*crashWorker, workers)
		for w := range wks {
			wks[w] = &crashWorker{w: w, rng: rand.New(rand.NewSource(seed*100 + int64(round*workers+w)))}
			for i := 0; i < perRound; i++ {
				// TIDs encode the worker (offset = w+1).
				tid := tuple.TID{Block: page.BlockNumber(nextTID), Offset: page.OffsetNumber(w + 1)}
				nextTID++
				r := wks[w].rng
				var v int64
				if r.Intn(3) == 0 {
					v = int64(round*1000000 + w*10000 + i) // ascending
				} else {
					v = r.Int63n(1 << 30)
				}
				wks[w].ops = append(wks[w].ops, Entry{Key: padKey(v, randText(r, r.Intn(400))), TID: tid})
			}
		}
		var (
			stop     atomic.Bool
			fsOps    atomic.Int64
			snapMu   sync.Mutex
			snap     *vfs.MemFS
			ackedAt  = make([]int, workers)
			crashAt  = 50 + rng.Int63n(int64(perRound*workers))
			crashOpt = vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true}
		)
		takeSnapshot := func() {
			snapMu.Lock()
			defer snapMu.Unlock()
			if snap != nil {
				return
			}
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
		hookEngine.Store(e)
		var wg sync.WaitGroup
		errs := make(chan error, workers+1)
		for _, wk := range wks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i, en := range wk.ops {
					if stop.Load() {
						return
					}
					if err := ix.Insert(en.Key, en.TID); err != nil {
						if !stop.Load() {
							errs <- fmt.Errorf("worker %d insert %d: %w", wk.w, i, err)
						}
						return
					}
					if wk.rng.Intn(8) == 0 {
						// "Commit": everything so far becomes durable.
						if err := e.Flush(e.Log().InsertLSN()); err != nil {
							errs <- err
							return
						}
						wk.acked.Store(int64(i + 1))
					}
				}
			}()
		}
		ckptDone := make(chan struct{})
		go func() {
			defer close(ckptDone)
			for !stop.Load() {
				time.Sleep(time.Duration(rng.Intn(2000)) * time.Microsecond)
				if err := e.Checkpoint(false); err != nil && !stop.Load() {
					errs <- err
					return
				}
			}
		}()
		wg.Wait()
		takeSnapshot()
		<-ckptDone
		fsys.SetFaultHook(nil)
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: workload: %v", round, err)
		}

		fsys = snap
		if rng.Intn(2) == 0 {
			// Crash in the middle of recovery too.
			fsys.SetFaultHook(vfs.FailAfter(rng.Intn(80), vfs.OpWrite, vfs.OpSync, vfs.OpSyncDir,
				vfs.OpRename, vfs.OpTruncate, vfs.OpRemove))
			if e1, err := xlog.Open(fsys, testDir, opts); err == nil {
				_ = e1
			}
			fsys.SetFaultHook(nil)
			fsys = fsys.Crash(vfs.CrashOptions{Seed: rng.Int63(), TornWrites: true})
		}
		e, err = xlog.Open(fsys, testDir, opts)
		if err != nil {
			t.Fatalf("round %d: recovery: %v", round, err)
		}
		ix, err = Open(e, testRel, padDesc)
		must(t, err)
		st, err := ix.Verify()
		if err != nil {
			t.Fatalf("round %d: after recovery: %v", round, err)
		}
		totalIncomplete += st.IncompleteSplits

		got := collect(t, ix, ScanOptions{})
		present := make([]map[tuple.TID]bool, workers)
		for w := range present {
			present[w] = map[tuple.TID]bool{}
		}
		for _, en := range got {
			w := int(en.TID.Offset) - 1
			if w < 0 || w >= workers || present[w][en.TID] {
				t.Fatalf("round %d: unexpected entry %s", round, en.TID)
			}
			present[w][en.TID] = true
		}
		for w, wk := range wks {
			// present[w] = base[w] + ops[:k] for some k >= acked.
			k := 0
			for k < len(wk.ops) && present[w][wk.ops[k].TID] {
				k++
			}
			if k < ackedAt[w] {
				t.Fatalf("round %d worker %d: acknowledged insert %d (of %d acked) lost", round, w, k, ackedAt[w])
			}
			if len(present[w]) != len(base[w])+k {
				t.Fatalf("round %d worker %d: recovered entries are not base + a prefix of the inserts (%d present, base %d, prefix %d)",
					round, w, len(present[w]), len(base[w]), k)
			}
			for tid := range base[w] {
				if !present[w][tid] {
					t.Fatalf("round %d worker %d: entry %s from an earlier round lost", round, w, tid)
				}
			}
			// Point lookups of a sample of recovered entries.
			for i := 0; i < k; i += 1 + k/20 {
				b := &Bound{Key: wk.ops[i].Key, Inclusive: true}
				if r := collect(t, ix, ScanOptions{Lower: b, Upper: b}); len(r) != 1 || r[0].TID != wk.ops[i].TID {
					t.Fatalf("round %d worker %d: lookup of insert %d: %v", round, w, i, r)
				}
			}
			base[w] = present[w]
			totalOps += len(wk.ops)
			totalAcked += ackedAt[w]
		}
	}
	hookEngine.Store(nil)
	// Finally, insert everywhere to finish incomplete splits.
	for i, en := range collect(t, ix, ScanOptions{}) {
		if i%3 == 0 {
			must(t, ix.Insert(en.Key, tuple.TID{Block: en.TID.Block, Offset: 100}))
		}
	}
	st := verify(t, ix)
	if st.IncompleteSplits != 0 {
		t.Fatalf("incomplete splits not finished: %+v", st)
	}
	must(t, e.Close())
	t.Logf("%d ops, %d acked, %d incomplete splits seen after recovery; final %+v", totalOps, totalAcked, totalIncomplete, st)
}
