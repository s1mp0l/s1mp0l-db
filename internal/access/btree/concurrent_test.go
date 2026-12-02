package btree

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// padKey is a two-column key (int8, text) whose text pads entries so that
// pages split often.
func padKey(v int64, pad string) []types.Datum {
	return []types.Datum{types.NewInt8(v), types.NewText(pad)}
}

var padDesc = NewKeyDesc(Column{Type: types.Int8}, Column{Type: types.Text})

// published is the set of entries whose Insert has returned.
type published struct {
	mu sync.Mutex
	es []Entry
}

func (p *published) add(e Entry) {
	p.mu.Lock()
	p.es = append(p.es, e)
	p.mu.Unlock()
}

func (p *published) snapshot() []Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.es[:len(p.es):len(p.es)]
}

// TestConcurrentInsertSearch runs inserters and searchers concurrently.
// Every entry whose Insert returned must be found by every search started
// afterwards: by point lookup, and by full forward and backward scans
// (which must also be strictly ordered).
func TestConcurrentInsertSearch(t *testing.T) {
	inserters, searchers, perInserter := 8, 6, 1500
	if testing.Short() || raceEnabled {
		perInserter = 600
	}
	ix, _ := newIndex(t, padDesc, 256)
	var pub published
	var done atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan error, inserters+searchers)
	for w := range inserters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := range perInserter {
				var v int64
				switch w % 3 {
				case 0: // random
					v = rng.Int63n(1 << 20)
				case 1: // ascending: rightmost splits
					v = int64(1<<20 + w*perInserter + i)
				default: // heavy duplicates
					v = rng.Int63n(20)
				}
				e := Entry{Key: padKey(v, randText(rng, rng.Intn(300))), TID: tid(w*perInserter + i)}
				if err := ix.Insert(e.Key, e.TID); err != nil {
					errs <- err
					return
				}
				pub.add(e)
			}
		}()
	}
	var swg sync.WaitGroup
	var lookups, scans atomic.Int64
	for s := range searchers {
		swg.Add(1)
		go func() {
			defer swg.Done()
			rng := rand.New(rand.NewSource(int64(100 + s)))
			for !done.Load() {
				snap := pub.snapshot()
				if len(snap) == 0 {
					continue
				}
				if rng.Intn(40) != 0 {
					e := snap[rng.Intn(len(snap))]
					b := &Bound{Key: e.Key, Inclusive: true}
					if rng.Intn(2) == 0 {
						b = &Bound{Key: e.Key[:1], Inclusive: true}
					}
					got := collect(t, ix, ScanOptions{Lower: b, Upper: b, Backward: rng.Intn(2) == 0})
					if !slices.ContainsFunc(got, func(g Entry) bool { return g.TID == e.TID }) {
						errs <- fmt.Errorf("lookup of %v %s: not found among %d entries", e.Key[0], e.TID, len(got))
						return
					}
					lookups.Add(1)
					continue
				}
				back := rng.Intn(2) == 0
				got := collect(t, ix, ScanOptions{Backward: back})
				seen := make(map[tuple.TID]bool, len(got))
				for i := 1; i < len(got); i++ {
					c := padDesc.compareDatums(got[i-1].Key, got[i].Key)
					if c == 0 {
						c = got[i-1].TID.Compare(got[i].TID)
					}
					if (c >= 0) != back || c == 0 {
						errs <- fmt.Errorf("scan out of order at %d", i)
						return
					}
				}
				for _, g := range got {
					seen[g.TID] = true
				}
				for _, e := range snap {
					if !seen[e.TID] {
						errs <- fmt.Errorf("full scan (backward=%v) missed %v %s", back, e.Key[0], e.TID)
						return
					}
				}
				scans.Add(1)
			}
		}()
	}
	wg.Wait()
	done.Store(true)
	swg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	st := verify(t, ix)
	if st.LeafItems != inserters*perInserter || st.IncompleteSplits != 0 {
		t.Fatalf("stats %+v", st)
	}
	t.Logf("%d lookups, %d full scans; %+v", lookups.Load(), scans.Load(), st)
}

// TestScanAcrossSplits suspends scans in the middle while many inserts
// split the pages around their position; each scan must still return
// every entry that existed when it started exactly once, in order.
func TestScanAcrossSplits(t *testing.T) {
	for _, back := range []bool{false, true} {
		t.Run(fmt.Sprint("backward=", back), func(t *testing.T) {
			ix, _ := newIndex(t, padDesc, 128)
			rng := rand.New(rand.NewSource(5))
			n := 3000
			var model []Entry
			for i := range n {
				e := Entry{Key: padKey(int64(i*10), randText(rng, 50)), TID: tid(i)}
				must(t, ix.Insert(e.Key, e.TID))
				model = append(model, e)
			}
			var scans []*Scan
			var got [][]Entry
			for range 6 {
				s, err := ix.Scan(ScanOptions{Backward: back})
				must(t, err)
				scans = append(scans, s)
				got = append(got, nil)
			}
			next := n
			for step := 0; ; step++ {
				active := false
				for i, s := range scans {
					// Scans advance at different speeds.
					for range 1 + i*7 {
						e, err := s.Next()
						if err != nil {
							break
						}
						got[i] = append(got[i], e)
						active = true
					}
				}
				if !active {
					break
				}
				// Split pages everywhere, especially near the scans.
				for k := 0; k < 40 && step < 150; k++ {
					v := rng.Int63n(int64(n * 10))
					if rng.Intn(2) == 0 && len(got[0]) > 0 {
						v = got[0][len(got[0])-1].Key[0].Int8() + rng.Int63n(30) - 15
					}
					must(t, ix.Insert(padKey(v, randText(rng, 200)), tid(next)))
					next++
				}
			}
			verify(t, ix)
			for i := range scans {
				var tids = map[tuple.TID]int{}
				for j, e := range got[i] {
					tids[e.TID]++
					if j > 0 {
						c := padDesc.compareDatums(got[i][j-1].Key, e.Key)
						if c == 0 {
							c = got[i][j-1].TID.Compare(e.TID)
						}
						if (c >= 0) != back || c == 0 {
							t.Fatalf("scan %d: out of order at %d", i, j)
						}
					}
				}
				for _, e := range model {
					if tids[e.TID] != 1 {
						t.Fatalf("scan %d: entry %s returned %d times", i, e.TID, tids[e.TID])
					}
				}
			}
		})
	}
}

var errHook = errors.New("injected failure before downlink insertion")

// TestIncompleteSplits makes some splits stop before inserting their
// downlink (as a crash would), checks that the tree stays valid and
// searchable, crashes and recovers, and checks that later inserts finish
// all incomplete splits.
func TestIncompleteSplits(t *testing.T) {
	fsys := vfs.NewMem()
	e := openEngine(t, fsys, 128)
	ix, err := Create(e, testRel, padDesc)
	must(t, err)
	rng := rand.New(rand.NewSource(6))
	var fail atomic.Bool
	var model []Entry
	splitHook = func(level uint32) error {
		if fail.Load() && (len(model) > 1700 || rng.Intn(3) == 0) {
			return errHook
		}
		return nil
	}
	defer func() { splitHook = nil }()

	insert := func(v int64) {
		en := Entry{Key: padKey(v, randText(rng, 100+rng.Intn(200))), TID: tid(len(model))}
		err := ix.Insert(en.Key, en.TID)
		if err != nil && !errors.Is(err, errHook) {
			t.Fatal(err)
		}
		if err != nil {
			// The hook failed either while finishing an older split
			// during the descent (the entry was not inserted) or
			// after the entry's own split (it was).
			b := &Bound{Key: en.Key, Inclusive: true}
			if len(collect(t, ix, ScanOptions{Lower: b, Upper: b})) == 0 {
				return
			}
		}
		model = append(model, en)
	}
	// Every split fails with probability 1/3, all of them near the end.
	fail.Store(true)
	for len(model) < 2000 {
		insert(rng.Int63n(100000))
	}
	st := verify(t, ix)
	if st.IncompleteSplits == 0 {
		t.Fatalf("no incomplete splits: %+v", st)
	}
	t.Logf("with incomplete splits: %+v", st)
	sortEntries(padDesc, model)
	if err := entriesEqual(padDesc, collect(t, ix, ScanOptions{}), model); err != nil {
		t.Fatal(err)
	}
	for q := 0; q < 100; q++ {
		checkRandomRange(t, rng, ix, model)
	}

	// Crash and recover: incomplete splits survive recovery.
	must(t, e.Flush(e.Log().InsertLSN()))
	e2, err := xlog.Open(fsys.Crash(vfs.CrashOptions{Seed: 2, TornWrites: true}), testDir, engineOptions(t, 128))
	must(t, err)
	defer e2.Close()
	ix, err = Open(e2, testRel, padDesc)
	must(t, err)
	st2 := verify(t, ix)
	if st2.IncompleteSplits != st.IncompleteSplits || st2.LeafItems != len(model) {
		t.Fatalf("after recovery %+v, before %+v", st2, st)
	}

	// Insert next to every existing entry: every page is visited by a
	// write-mode descent, which finishes the incomplete splits.
	fail.Store(false)
	for _, en := range slices.Clone(model) {
		insert(en.Key[0].Int8())
	}
	st = verify(t, ix)
	if st.IncompleteSplits != 0 {
		t.Fatalf("incomplete splits left: %+v", st)
	}
	t.Logf("after finishing: %+v", st)
	sortEntries(padDesc, model)
	if err := entriesEqual(padDesc, collect(t, ix, ScanOptions{Backward: false}), model); err != nil {
		t.Fatal(err)
	}
	must(t, e.Close())
}

// TestIncompleteRootSplit leaves the split of the root incomplete, crashes,
// and checks that the next insert creates the new root.
func TestIncompleteRootSplit(t *testing.T) {
	fsys := vfs.NewMem()
	e := openEngine(t, fsys, 64)
	defer e.Close()
	ix, err := Create(e, testRel, padDesc)
	must(t, err)
	splitHook = func(uint32) error { return errHook }
	defer func() { splitHook = nil }()
	rng := rand.New(rand.NewSource(7))
	var model []Entry
	for i := 0; ; i++ {
		en := Entry{Key: padKey(int64(i), randText(rng, 500)), TID: tid(i)}
		err := ix.Insert(en.Key, en.TID)
		model = append(model, en)
		if errors.Is(err, errHook) {
			break
		}
		must(t, err)
	}
	splitHook = nil
	st := verify(t, ix)
	if st.Levels != 1 || st.Pages[0] != 2 || st.IncompleteSplits != 1 {
		t.Fatalf("stats %+v", st)
	}
	must(t, e.Flush(e.Log().InsertLSN()))
	e2, err := xlog.Open(fsys.Crash(vfs.CrashOptions{Seed: 3, TornWrites: true}), testDir, engineOptions(t, 64))
	must(t, err)
	defer e2.Close()
	ix, err = Open(e2, testRel, padDesc)
	must(t, err)
	if st := verify(t, ix); st.IncompleteSplits != 1 {
		t.Fatalf("after recovery: %+v", st)
	}
	if err := entriesEqual(padDesc, collect(t, ix, ScanOptions{Backward: true}), reversed(model)); err != nil {
		t.Fatal(err)
	}
	must(t, ix.Insert(padKey(-1, "x"), tid(100000)))
	st = verify(t, ix)
	if st.Levels != 2 || st.IncompleteSplits != 0 {
		t.Fatalf("after insert: %+v", st)
	}
}

func reversed(es []Entry) []Entry {
	r := slices.Clone(es)
	slices.Reverse(r)
	return r
}
