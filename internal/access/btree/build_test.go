package btree

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

func buildEntries(rng *rand.Rand, n int, padMax int) []Entry {
	es := make([]Entry, n)
	for i := range es {
		k := []types.Datum{types.NewInt8(int64(rng.Intn(n/3 + 1))), types.NewText(randText(rng, rng.Intn(padMax+1)))}
		if rng.Intn(20) == 0 {
			k[1] = types.NullOf(types.Text)
		}
		es[i] = Entry{Key: k, TID: tid(i)}
	}
	return es
}

// TestBuildRoundTrip builds indexes of various sizes bottom-up, checks
// them, inserts into them, and recovers them after a crash.
func TestBuildRoundTrip(t *testing.T) {
	kd := NewKeyDesc(Column{Type: types.Int8}, Column{Type: types.Text, Desc: true, NullsFirst: true})
	for _, tc := range []struct{ n, pad int }{{0, 10}, {1, 10}, {300, 10}, {20000, 20}, {3000, 2000}} {
		t.Run(fmt.Sprint(tc.n, "/", tc.pad), func(t *testing.T) {
			rng := rand.New(rand.NewSource(int64(tc.n)))
			fsys := vfs.NewMem()
			e := openEngine(t, fsys, 64)
			es := buildEntries(rng, tc.n, tc.pad)
			model := slices.Clone(es)
			ix, err := Build(e, testRel, kd, es, nil)
			must(t, err)
			st := verify(t, ix)
			t.Logf("%+v", st)
			sortEntries(kd, model)
			if err := entriesEqual(kd, collect(t, ix, ScanOptions{}), model); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 500; i++ {
				en := Entry{Key: []types.Datum{types.NewInt8(int64(rng.Intn(tc.n/3 + 1))), types.NewText(randText(rng, 5))}, TID: tid(tc.n + i)}
				must(t, ix.Insert(en.Key, en.TID))
				model = append(model, en)
			}
			sortEntries(kd, model)
			verify(t, ix)
			for q := 0; q < 30; q++ {
				checkRandomRange(t, rng, ix, model)
			}
			// Crash (all WAL flushed, no data pages written) and recover.
			must(t, e.Flush(e.Log().InsertLSN()))
			e2, err := xlog.Open(fsys.Crash(vfs.CrashOptions{Seed: 1, TornWrites: true}), testDir, engineOptions(t, 64))
			must(t, err)
			defer e2.Close()
			ix2, err := Open(e2, testRel, kd)
			must(t, err)
			verify(t, ix2)
			if err := entriesEqual(kd, collect(t, ix2, ScanOptions{}), model); err != nil {
				t.Fatal(err)
			}
			must(t, e.Close())
		})
	}
}

func TestBuildDuplicates(t *testing.T) {
	kd := int8Desc()
	e := openEngine(t, vfs.NewMem(), 32)
	defer e.Close()
	es := []Entry{
		{i8(1), tid(5)}, {i8(2), tid(1)}, {i8(1), tid(3)}, {[]types.Datum{types.NullOf(types.Int8)}, tid(7)},
		{[]types.Datum{types.NullOf(types.Int8)}, tid(8)}, {i8(1), tid(4)},
	}
	var groups [][]tuple.TID
	_, err := Build(e, testRel, kd, es, &BuildOptions{OnDuplicate: func(key []types.Datum, tids []tuple.TID) error {
		if key[0].Int8() != 1 {
			t.Fatalf("group key %v", key)
		}
		groups = append(groups, slices.Clone(tids))
		return nil
	}})
	must(t, err)
	if len(groups) != 1 || !slices.Equal(groups[0], []tuple.TID{tid(3), tid(4), tid(5)}) {
		t.Fatalf("groups %v", groups)
	}
	boom := errors.New("violation")
	_, err = Build(e, testRel+1, kd, es, &BuildOptions{OnDuplicate: func([]types.Datum, []tuple.TID) error { return boom }})
	if !errors.Is(err, boom) {
		t.Fatalf("err %v", err)
	}
}

// corrupt applies f to block blk of the index (exclusively locked) and
// marks it dirty without WAL (test only).
func corrupt(t *testing.T, ix *Index, blk page.BlockNumber, f func(p page.Page)) {
	t.Helper()
	buf, err := ix.pool.ReadBuffer(ix.rel, smgr.MainFork, blk, buffer.ReadNormal)
	must(t, err)
	buf.Lock(buffer.LockExclusive)
	f(buf.Page())
	buf.MarkDirty()
	buf.UnlockRelease()
}

// TestVerifyDetectsCorruption checks that the verifier notices broken
// trees.
func TestVerifyDetectsCorruption(t *testing.T) {
	setup := func(t *testing.T) (*Index, *Stats) {
		kd := NewKeyDesc(Column{Type: types.Text})
		rng := rand.New(rand.NewSource(4))
		es := make([]Entry, 3000)
		for i := range es {
			es[i] = Entry{Key: []types.Datum{types.NewText(randText(rng, 200))}, TID: tid(i)}
		}
		e := openEngine(t, vfs.NewMem(), 64)
		t.Cleanup(func() { _ = e.Close() })
		ix, err := Build(e, testRel, kd, es, nil)
		must(t, err)
		return ix, verify(t, ix)
	}
	root := func(ix *Index) page.BlockNumber {
		r, _, _ := ix.getRoot()
		return r
	}
	// A leaf in the middle: the first downlink's right sibling.
	someLeaf := func(t *testing.T, ix *Index) page.BlockNumber {
		blk, err := ix.leftmostAt(0)
		must(t, err)
		for range 5 {
			buf, _ := ix.readLocked(blk, buffer.LockShared)
			blk = pRight(buf.Page())
			buf.UnlockRelease()
		}
		return blk
	}
	cases := map[string]func(t *testing.T, ix *Index){
		"swap items": func(t *testing.T, ix *Index) {
			corrupt(t, ix, someLeaf(t, ix), func(p page.Page) {
				a, b := p.ItemID(3), p.ItemID(4)
				p.SetItemID(3, b)
				p.SetItemID(4, a)
			})
		},
		"broken left link": func(t *testing.T, ix *Index) {
			corrupt(t, ix, someLeaf(t, ix), func(p page.Page) { setLeft(p, 1) })
		},
		"skipped page": func(t *testing.T, ix *Index) {
			blk := someLeaf(t, ix)
			var next page.BlockNumber
			corrupt(t, ix, blk, func(p page.Page) { next = pRight(p) })
			corrupt(t, ix, blk, func(p page.Page) {
				buf, _ := ix.readLocked(next, buffer.LockShared)
				setRight(p, pRight(buf.Page()))
				buf.UnlockRelease()
			})
		},
		"wrong downlink": func(t *testing.T, ix *Index) {
			corrupt(t, ix, root(ix), func(p page.Page) {
				it := p.Item(firstData(p) + 1)
				it[8]++
			})
		},
		"high key too low": func(t *testing.T, ix *Index) {
			corrupt(t, ix, someLeaf(t, ix), func(p page.Page) {
				// All keys have the same length: copy the first data
				// item's key and TID into the high key.
				hk, first := p.Item(hikeyOff), p.Item(firstData(p))
				copy(hk[:6], first[:6])
				copy(hk[pivotHeader:], itemKey(first))
			})
		},
		"spurious incomplete flag": func(t *testing.T, ix *Index) {
			corrupt(t, ix, someLeaf(t, ix), func(p page.Page) { setFlags(p, pFlags(p)|flagIncompleteSplit) })
		},
		"orphan page": func(t *testing.T, ix *Index) {
			buf, err := ix.pool.ExtendRel(ix.rel, smgr.MainFork)
			must(t, err)
			initTreePage(buf.Page(), 0, flagLeaf, page.InvalidBlockNumber, page.InvalidBlockNumber)
			buf.MarkDirty()
			buf.UnlockRelease()
		},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			ix, _ := setup(t)
			f(t, ix)
			if _, err := ix.Verify(); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("corruption not detected: %v", err)
			} else {
				t.Log(err)
			}
		})
	}
}
