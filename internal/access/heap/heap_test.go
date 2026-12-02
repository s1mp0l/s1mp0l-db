package heap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"sync"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/fsm"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

const (
	dataDir = "/data/base"
	relID   = smgr.RelFileID(16384)
)

var testDesc = tuple.NewDesc(
	tuple.Attribute{Name: "id", Type: types.Int8, Typmod: -1},
	tuple.Attribute{Name: "name", Type: types.Text, Typmod: -1},
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type env struct {
	fsys *vfs.MemFS
	sm   *smgr.Manager
	pool *buffer.Pool
	r    *Relation
}

func newSmgr(t testing.TB, fsys vfs.FS) *smgr.Manager {
	t.Helper()
	sm, err := smgr.New(fsys, dataDir, smgr.Options{})
	must(t, err)
	t.Cleanup(func() { sm.Close() })
	return sm
}

func setup(t testing.TB, nbuf int) *env {
	t.Helper()
	fsys := vfs.NewMem()
	sm := newSmgr(t, fsys)
	pool := buffer.New(sm, nbuf, buffer.Options{})
	r, err := Create(sm, pool, relID, testDesc)
	must(t, err)
	return &env{fsys, sm, pool, r}
}

func row(id int64, name string) []types.Datum {
	return []types.Datum{types.NewInt8(id), types.NewText(name)}
}

func decode(t testing.TB, r *Relation, tup tuple.Tuple) (int64, string) {
	t.Helper()
	vals := make([]types.Datum, 2)
	must(t, r.Deform(tup, vals))
	return vals[0].Int8(), vals[1].Text()
}

func fetch(t testing.TB, r *Relation, tid tuple.TID) tuple.Tuple {
	t.Helper()
	tup, ok, err := r.Fetch(tid, SeeAll)
	must(t, err)
	if !ok {
		t.Fatalf("tuple %s not found", tid)
	}
	return tup
}

// scanAll returns all tuples with SeeAll, checking TID order.
func scanAll(t testing.TB, r *Relation) ([]tuple.TID, []tuple.Tuple) {
	t.Helper()
	s, err := r.Scan(SeeAll)
	must(t, err)
	var tids []tuple.TID
	var tups []tuple.Tuple
	for {
		tid, tup, err := s.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		if len(tids) > 0 && tids[len(tids)-1].Compare(tid) >= 0 {
			t.Fatalf("scan out of order: %s after %s", tid, tids[len(tids)-1])
		}
		tids = append(tids, tid)
		tups = append(tups, tup)
	}
	return tids, tups
}

func TestInsertFetch(t *testing.T) {
	e := setup(t, 16)
	tid, err := e.r.Insert(row(42, "hello"), 7, 3)
	must(t, err)
	if tid != (tuple.TID{Block: 0, Offset: 1}) {
		t.Fatalf("first TID %s", tid)
	}
	tup := fetch(t, e.r, tid)
	if tup.Xmin() != 7 || tup.Cmin() != 3 || tup.Xmax() != 0 || tup.Cmax() != 0 {
		t.Fatalf("header xmin=%d cmin=%d xmax=%d cmax=%d", tup.Xmin(), tup.Cmin(), tup.Xmax(), tup.Cmax())
	}
	if tup.Ctid() != tid {
		t.Fatalf("ctid %s, want %s", tup.Ctid(), tid)
	}
	if want := tuple.InfomaskXmaxInvalid | tuple.InfomaskHasVarWidth; tup.Infomask() != want {
		t.Fatalf("infomask %#x, want %#x", tup.Infomask(), want)
	}
	if id, name := decode(t, e.r, tup); id != 42 || name != "hello" {
		t.Fatalf("got %d %q", id, name)
	}
	// The fetched tuple is a copy.
	tup.SetXmin(99)
	if fetch(t, e.r, tid).Xmin() != 7 {
		t.Fatal("Fetch returned an alias of the page")
	}

	// Pre-formed tuple with garbage header fields: InsertTuple resets them
	// and does not modify its argument.
	pre, err := tuple.Form(testDesc, row(1, "x"))
	must(t, err)
	pre.SetXmax(5)
	pre.SetInfomaskBits(tuple.InfomaskXminCommitted | tuple.InfomaskUpdated)
	orig := bytes.Clone(pre)
	tid2, err := e.r.InsertTuple(pre, 8, 0)
	must(t, err)
	if !bytes.Equal(pre, orig) {
		t.Fatal("InsertTuple modified its argument")
	}
	got := fetch(t, e.r, tid2)
	if got.Xmax() != 0 || got.Infomask() != tuple.InfomaskXmaxInvalid|tuple.InfomaskHasVarWidth || got.Ctid() != tid2 {
		t.Fatalf("pre-formed header not reset: xmax=%d mask=%#x ctid=%s", got.Xmax(), got.Infomask(), got.Ctid())
	}
}

func TestFetchMissing(t *testing.T) {
	e := setup(t, 16)
	tid, err := e.r.Insert(row(1, "a"), 1, 0)
	must(t, err)
	for _, bad := range []tuple.TID{
		{Block: 0, Offset: 0}, {Block: 0, Offset: 2}, {Block: 0, Offset: 500},
		{Block: 1, Offset: 1}, {Block: 1000, Offset: 1}, tuple.InvalidTID,
	} {
		if _, ok, err := e.r.Fetch(bad, SeeAll); ok || err != nil {
			t.Errorf("Fetch(%s) = %v, %v", bad, ok, err)
		}
		if err := e.r.SetXmax(bad, 2, 0, false); !errors.Is(err, ErrTupleNotFound) {
			t.Errorf("SetXmax(%s) = %v", bad, err)
		}
		if _, err := e.r.Update(bad, row(1, "b"), 2, 0); !errors.Is(err, ErrTupleNotFound) {
			t.Errorf("Update(%s) = %v", bad, err)
		}
	}
	none := VisibilityFunc(func(tuple.TID, tuple.Tuple) bool { return false })
	if _, ok, err := e.r.Fetch(tid, none); ok || err != nil {
		t.Fatalf("invisible tuple fetched: %v %v", ok, err)
	}
}

func TestVisibilityFilter(t *testing.T) {
	e := setup(t, 16)
	for i := 0; i < 1000; i++ {
		_, err := e.r.Insert(row(int64(i), "v"), uint64(i), 0)
		must(t, err)
	}
	even := VisibilityFunc(func(_ tuple.TID, t tuple.Tuple) bool { return t.Xmin()%2 == 0 })
	s, err := e.r.Scan(even)
	must(t, err)
	n := 0
	for {
		_, tup, err := s.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		vals := make([]types.Datum, 2)
		must(t, s.Deform(tup, vals))
		if vals[0].Int8()%2 != 0 {
			t.Fatalf("odd row %d visible", vals[0].Int8())
		}
		n++
	}
	if n != 500 {
		t.Fatalf("scan returned %d rows", n)
	}
}

func TestSetXmax(t *testing.T) {
	e := setup(t, 16)
	tid, err := e.r.Insert(row(1, "a"), 10, 0)
	must(t, err)
	must(t, e.r.SetXmax(tid, 11, 4, true))
	tup := fetch(t, e.r, tid)
	if tup.Xmax() != 11 || tup.Cmax() != 4 || !tup.HasInfomaskBits(tuple.InfomaskXmaxLockOnly) ||
		tup.HasInfomaskBits(tuple.InfomaskXmaxInvalid) || tup.Ctid() != tid {
		t.Fatalf("after lock: xmax=%d cmax=%d mask=%#x", tup.Xmax(), tup.Cmax(), tup.Infomask())
	}
	// Update, then delete: delete resets Updated and ctid.
	ntid, err := e.r.Update(tid, row(1, "b"), 12, 0)
	must(t, err)
	if old := fetch(t, e.r, tid); old.Ctid() != ntid || !old.HasInfomaskBits(tuple.InfomaskUpdated) ||
		old.HasInfomaskBits(tuple.InfomaskXmaxLockOnly) || old.Xmax() != 12 {
		t.Fatalf("after update: ctid=%s mask=%#x xmax=%d", old.Ctid(), old.Infomask(), old.Xmax())
	}
	must(t, e.r.SetXmax(tid, 13, 1, false))
	tup = fetch(t, e.r, tid)
	if tup.Xmax() != 13 || tup.Infomask()&(tuple.InfomaskUpdated|tuple.InfomaskXmaxLockOnly) != 0 || tup.Ctid() != tid {
		t.Fatalf("after delete: xmax=%d mask=%#x ctid=%s", tup.Xmax(), tup.Infomask(), tup.Ctid())
	}

	// Check hook aborts without modifying.
	errNo := errors.New("conflict")
	err = e.r.SetXmaxChecked(ntid, 99, 0, false, func(got tuple.TID, tt tuple.Tuple) error {
		if got != ntid || tt.Xmin() != 12 {
			t.Errorf("check got %s xmin %d", got, tt.Xmin())
		}
		return errNo
	})
	if !errors.Is(err, errNo) {
		t.Fatalf("SetXmaxChecked: %v", err)
	}
	if fetch(t, e.r, ntid).Xmax() != 0 {
		t.Fatal("check failure modified tuple")
	}
	if _, err := e.r.UpdateChecked(ntid, mustForm(t, row(2, "c")), 20, 0,
		func(tuple.TID, tuple.Tuple) error { return errNo }); !errors.Is(err, errNo) {
		t.Fatalf("UpdateChecked: %v", err)
	}
	_, tups := scanAll(t, e.r)
	if len(tups) != 2 {
		t.Fatalf("%d tuples after failed update", len(tups))
	}
}

func mustForm(t testing.TB, vals []types.Datum) tuple.Tuple {
	t.Helper()
	tup, err := tuple.Form(testDesc, vals)
	must(t, err)
	return tup
}

// TestUpdateChain updates one row many times, with versions of varying size
// so that some updates stay on the page and others move, and follows the
// ctid chain from the first version.
func TestUpdateChain(t *testing.T) {
	e := setup(t, 16)
	// Some filler so pages fill up.
	for i := 0; i < 50; i++ {
		_, err := e.r.Insert(row(int64(-i), strings.Repeat("f", 100)), 1, 0)
		must(t, err)
	}
	first, err := e.r.Insert(row(0, "v0"), 1, 0)
	must(t, err)
	tids := []tuple.TID{first}
	cur := first
	samePage, crossPage := 0, 0
	for v := 1; v <= 60; v++ {
		name := fmt.Sprintf("v%d-%s", v, strings.Repeat("x", (v*397)%3000))
		next, err := e.r.Update(cur, row(int64(v), name), uint64(100+v), uint32(v))
		must(t, err)
		if next.Block == cur.Block {
			samePage++
		} else {
			crossPage++
		}
		tids = append(tids, next)
		cur = next
	}
	if samePage == 0 || crossPage == 0 {
		t.Fatalf("same-page %d, cross-page %d updates: want both", samePage, crossPage)
	}
	// Follow the chain.
	tid := first
	for v := 0; ; v++ {
		tup := fetch(t, e.r, tid)
		id, name := decode(t, e.r, tup)
		if id != int64(v) || !strings.HasPrefix(name, fmt.Sprintf("v%d", v)) {
			t.Fatalf("version %d at %s: id %d name %.10q", v, tid, id, name)
		}
		if tid != tids[v] {
			t.Fatalf("chain diverges at version %d: %s vs %s", v, tid, tids[v])
		}
		if v > 0 && (tup.Xmin() != uint64(100+v) || tup.Cmin() != uint32(v)) {
			t.Fatalf("version %d xmin %d cmin %d", v, tup.Xmin(), tup.Cmin())
		}
		if tup.Ctid() == tid {
			if v != 60 {
				t.Fatalf("chain ends at version %d", v)
			}
			if tup.Xmax() != 0 || !tup.HasInfomaskBits(tuple.InfomaskXmaxInvalid) || tup.HasInfomaskBits(tuple.InfomaskUpdated) {
				t.Fatal("last version has xmax")
			}
			break
		}
		if !tup.HasInfomaskBits(tuple.InfomaskUpdated) || tup.Xmax() != uint64(100+v+1) || tup.Cmax() != uint32(v+1) ||
			tup.HasInfomaskBits(tuple.InfomaskXmaxInvalid) {
			t.Fatalf("version %d: mask %#x xmax %d cmax %d", v, tup.Infomask(), tup.Xmax(), tup.Cmax())
		}
		tid = tup.Ctid()
	}
	_, tups := scanAll(t, e.r)
	if len(tups) != 50+61 {
		t.Fatalf("scan found %d tuples", len(tups))
	}
}

// TestUpdateMovesWhenFull fills a page exactly so that the update must go
// to another page, including one created by extension.
func TestUpdateMovesWhenFull(t *testing.T) {
	e := setup(t, 16)
	big := strings.Repeat("b", 1980) // 4 per page, 20 bytes left
	var tids []tuple.TID
	for i := 0; i < 4; i++ {
		tid, err := e.r.Insert(row(int64(i), big), 1, 0)
		must(t, err)
		tids = append(tids, tid)
	}
	if tids[3].Block != 0 {
		t.Fatalf("4 rows did not fit block 0: %v", tids)
	}
	ntid, err := e.r.Update(tids[0], row(0, big), 2, 0)
	must(t, err)
	if ntid.Block != 1 {
		t.Fatalf("update went to %s", ntid)
	}
	// Update the new version from block 1 into ... block 1 (same page).
	n2, err := e.r.Update(ntid, row(0, big), 3, 0)
	must(t, err)
	if n2.Block != 1 {
		t.Fatalf("second update went to %s", n2)
	}
	// Update a row of block 0 while block 1 has room: FSM/target finds it.
	n3, err := e.r.Update(tids[1], row(1, "small"), 4, 0)
	must(t, err)
	if n3.Block != 1 {
		t.Fatalf("third update went to %s", n3)
	}
	if fetch(t, e.r, tids[1]).Ctid() != n3 {
		t.Fatal("old ctid wrong")
	}
}

func TestTupleSizeLimits(t *testing.T) {
	e := setup(t, 16)
	// natts=2, no nulls: hoff 40; int8 8 + text 4+len.
	maxText := tuple.MaxTupleSize - 40 - 8 - 4
	var tids []tuple.TID
	for i := 0; i < 3; i++ {
		tid, err := e.r.Insert(row(int64(i), strings.Repeat("m", maxText)), 1, 0)
		must(t, err)
		tids = append(tids, tid)
	}
	for i, tid := range tids {
		if tid.Block != page.BlockNumber(i) || tid.Offset != 1 {
			t.Fatalf("max-size tuple %d at %s", i, tid)
		}
		tup := fetch(t, e.r, tid)
		if len(tup) != tuple.MaxTupleSize {
			t.Fatalf("len %d", len(tup))
		}
	}
	if _, err := e.r.Insert(row(9, strings.Repeat("m", maxText+1)), 1, 0); !errors.Is(err, tuple.ErrTupleTooLarge) {
		t.Fatalf("too large insert: %v", err)
	}
	big := make(tuple.Tuple, tuple.MaxTupleSize+8)
	copy(big, mustForm(t, row(1, "x")))
	if _, err := e.r.InsertTuple(big, 1, 0); !errors.Is(err, ErrTupleTooLarge) {
		t.Fatalf("too large pre-formed insert: %v", err)
	}
	if _, err := e.r.InsertTuple(tuple.Tuple{1, 2, 3}, 1, 0); err == nil {
		t.Fatal("garbage tuple accepted")
	}
	// Max-size update of a max-size row must move to a new page.
	ntid, err := e.r.Update(tids[0], row(0, strings.Repeat("n", maxText)), 2, 0)
	must(t, err)
	if ntid.Block != 3 {
		t.Fatalf("max-size update at %s", ntid)
	}
	// Near-max: 8 bytes less leaves room for nothing but tiny tuples.
	tid, err := e.r.Insert(row(5, strings.Repeat("m", maxText-100)), 1, 0)
	must(t, err)
	if _, err := e.r.Insert(row(6, "tiny"), 1, 0); err != nil {
		t.Fatal(err)
	}
	_, tups := scanAll(t, e.r)
	if len(tups) != 6 {
		t.Fatalf("%d tuples", len(tups))
	}
	_ = tid
}

// deleteItemsForTest physically removes tuples (as VACUUM will) and
// records the page's free space in the FSM.
func deleteItemsForTest(t testing.TB, r *Relation, blk page.BlockNumber, offs []page.OffsetNumber) {
	t.Helper()
	buf, err := r.ReadBuffer(blk)
	must(t, err)
	buf.Lock(buffer.LockExclusive)
	p := buf.Page()
	for _, o := range offs {
		p.MarkUnused(o)
	}
	must(t, p.RepairFragmentation())
	buf.MarkDirty()
	free := p.FreeSpace()
	buf.UnlockRelease()
	must(t, r.FSM().Record(blk, free))
}

func TestFSMSpaceReuse(t *testing.T) {
	e := setup(t, 16)
	payload := strings.Repeat("p", 500)
	var tids []tuple.TID
	for i := 0; i < 200; i++ {
		tid, err := e.r.Insert(row(int64(i), payload), 1, 0)
		must(t, err)
		tids = append(tids, tid)
	}
	nb, err := e.r.NBlocks()
	must(t, err)
	// Free all tuples on block 2.
	var offs []page.OffsetNumber
	for _, tid := range tids {
		if tid.Block == 2 {
			offs = append(offs, tid.Offset)
		}
	}
	deleteItemsForTest(t, e.r, 2, offs)
	perPage := len(offs)
	lastFree := 0 // free slots on the (partially filled) last block
	for _, tid := range tids {
		if tid.Block == nb-1 {
			lastFree++
		}
	}
	lastFree = perPage - lastFree
	// A fresh Relation handle: it fills the last block first, then the FSM
	// leads it to block 2; nothing fits anywhere else, so the relation
	// must not grow.
	r2, err := Open(e.sm, e.pool, relID, testDesc)
	must(t, err)
	var reused int
	toInsert := perPage + lastFree
	for i := 0; i < toInsert; i++ {
		tid, err := r2.Insert(row(int64(1000+i), payload), 2, 0)
		must(t, err)
		if tid.Block == 2 {
			reused++
			if !containsOff(offs, tid.Offset) {
				t.Fatalf("reused page but new line pointer %s", tid)
			}
		}
	}
	nb2, err := e.r.NBlocks()
	must(t, err)
	if reused != perPage || nb2 != nb {
		t.Fatalf("reused %d of %d slots; blocks %d -> %d", reused, perPage, nb, nb2)
	}
	_, tups := scanAll(t, e.r)
	if len(tups) != 200-perPage+toInsert {
		t.Fatalf("%d tuples", len(tups))
	}
}

func containsOff(offs []page.OffsetNumber, o page.OffsetNumber) bool {
	for _, x := range offs {
		if x == o {
			return true
		}
	}
	return false
}

// TestStaleFSM feeds the heap a lying FSM: full pages claimed empty, blocks
// beyond the end of the relation, and a corrupt FSM page on disk.
func TestStaleFSM(t *testing.T) {
	e := setup(t, 16)
	payload := strings.Repeat("s", 300)
	for i := 0; i < 100; i++ {
		_, err := e.r.Insert(row(int64(i), payload), 1, 0)
		must(t, err)
	}
	nb, err := e.r.NBlocks()
	must(t, err)
	f := e.r.FSM()
	for b := page.BlockNumber(0); b < nb+50; b++ {
		must(t, f.Record(b, 8000)) // lies: full pages and non-existent blocks
	}
	r2, err := Open(e.sm, e.pool, relID, testDesc)
	must(t, err)
	r2.target.Store(uint32(page.InvalidBlockNumber))
	for i := 0; i < 100; i++ {
		_, err := r2.Insert(row(int64(100+i), payload), 1, 0)
		must(t, err)
	}
	_, tups := scanAll(t, e.r)
	if len(tups) != 200 {
		t.Fatalf("%d tuples", len(tups))
	}
	// The lies beyond the end were corrected.
	nb, _ = e.r.NBlocks()
	if c, _ := f.Get(nb + 20); c != 0 {
		t.Fatalf("stale entry beyond end not corrected: %d", c)
	}

	// Corrupt FSM page on disk: the heap keeps working.
	must(t, e.pool.FlushAll())
	sm2 := newSmgr(t, e.fsys)
	junk := bytes.Repeat([]byte{0xA5}, page.Size)
	must(t, sm2.Write(relID, smgr.FSMFork, 0, junk))
	pool2 := buffer.New(sm2, 16, buffer.Options{})
	r3, err := Open(sm2, pool2, relID, testDesc)
	must(t, err)
	for i := 0; i < 100; i++ {
		_, err := r3.Insert(row(int64(200+i), payload), 1, 0)
		must(t, err)
	}
	_, tups = scanAll(t, r3)
	if len(tups) != 300 {
		t.Fatalf("%d tuples", len(tups))
	}

	// FSM fork deleted entirely (e.g. never created): recreated on demand.
	must(t, pool2.FlushAll())
	sm3 := newSmgr(t, e.fsys)
	must(t, sm3.Truncate(relID, smgr.FSMFork, 0))
	pool3 := buffer.New(sm3, 16, buffer.Options{})
	r4, err := Open(sm3, pool3, relID, testDesc)
	must(t, err)
	for i := 0; i < 10; i++ {
		_, err := r4.Insert(row(int64(300+i), payload), 1, 0)
		must(t, err)
	}
	_, tups = scanAll(t, r4)
	if len(tups) != 310 {
		t.Fatalf("%d tuples", len(tups))
	}
}

// TestFSMSpread checks that inserters starting without a target block are
// spread over different pages with free space.
func TestFSMSpread(t *testing.T) {
	e := setup(t, 32)
	payload := strings.Repeat("q", 1000)
	var tids []tuple.TID
	for i := 0; i < 70; i++ {
		tid, err := e.r.Insert(row(int64(i), payload), 1, 0)
		must(t, err)
		tids = append(tids, tid)
	}
	nb, _ := e.r.NBlocks()
	// Free one tuple on each of the first 8 blocks.
	for b := page.BlockNumber(0); b < 8; b++ {
		deleteItemsForTest(t, e.r, b, []page.OffsetNumber{1})
	}
	e.r.FSM().SetSearchHint(0)
	seen := map[page.BlockNumber]bool{}
	for i := 0; i < 8; i++ {
		r2, err := Open(e.sm, e.pool, relID, testDesc)
		must(t, err)
		// Target the full last block so the FSM is consulted.
		tid, err := r2.Insert(row(int64(1000+i), payload), 1, 0)
		must(t, err)
		seen[tid.Block] = true
	}
	if len(seen) != 8 {
		t.Fatalf("8 inserts landed on %d distinct blocks: %v", len(seen), seen)
	}
	nb2, _ := e.r.NBlocks()
	if nb2 != nb {
		t.Fatalf("relation grew from %d to %d blocks", nb, nb2)
	}
}

func TestInsertScanMillion(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped with -short")
	}
	n := 1_000_000
	if raceEnabled {
		n = 200_000
	}
	e := setup(t, 64)
	for i := 0; i < n; i++ {
		if _, err := e.r.Insert(row(int64(i), fmt.Sprintf("row-%d", i)), 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	nb, _ := e.r.NBlocks()
	s, err := e.r.Scan(SeeAll)
	must(t, err)
	vals := make([]types.Datum, 2)
	count := 0
	var want int64
	for {
		_, tup, err := s.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		must(t, s.Deform(tup, vals))
		// Single inserter: rows come back in insertion order.
		if vals[0].Int8() != want || vals[1].Text() != fmt.Sprintf("row-%d", want) {
			t.Fatalf("row %d: got %v %v", want, vals[0], vals[1])
		}
		want++
		count++
	}
	if count != n {
		t.Fatalf("scanned %d rows, want %d", count, n)
	}
	st := e.pool.Stats()
	t.Logf("%d rows in %d blocks; pool: %+v", n, nb, st)
}

func TestConcurrentInsertScanUpdate(t *testing.T) {
	const (
		inserters = 6
		perWorker = 3000
		scanners  = 2
	)
	n := perWorker
	if testing.Short() {
		n = 500
	}
	e := setup(t, 64)
	var wg sync.WaitGroup
	var mu sync.Mutex
	final := map[int64]tuple.TID{} // id -> TID of the latest version
	stop := make(chan struct{})

	for w := 0; w < inserters; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			mine := map[int64]tuple.TID{}
			var ids []int64
			for i := 0; i < n; i++ {
				id := int64(w*1_000_000 + i)
				tid, err := e.r.Insert(row(id, strings.Repeat("c", rng.Intn(200))), uint64(id), 0)
				if err != nil {
					t.Error(err)
					return
				}
				mine[id] = tid
				ids = append(ids, id)
				if i%5 == 4 {
					// Update one of my rows; size varies so it may move.
					uid := ids[rng.Intn(len(ids))]
					ntid, err := e.r.Update(mine[uid], row(uid, strings.Repeat("u", rng.Intn(1500))), uint64(id), 1)
					if err != nil {
						t.Error(err)
						return
					}
					mine[uid] = ntid
				}
			}
			mu.Lock()
			for id, tid := range mine {
				final[id] = tid
			}
			mu.Unlock()
		}(w)
	}
	var scanWG sync.WaitGroup
	for s := 0; s < scanners; s++ {
		scanWG.Add(1)
		go func() {
			defer scanWG.Done()
			vals := make([]types.Datum, 2)
			for {
				select {
				case <-stop:
					return
				default:
				}
				sc, err := e.r.Scan(SeeAll)
				if err != nil {
					t.Error(err)
					return
				}
				seen := map[tuple.TID]bool{}
				for {
					tid, tup, err := sc.Next()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Error(err)
						return
					}
					if seen[tid] {
						t.Errorf("duplicate TID %s in scan", tid)
						return
					}
					seen[tid] = true
					if err := sc.Deform(tup, vals); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	scanWG.Wait()
	if t.Failed() {
		return
	}

	// Every row's latest version is reachable, distinct, and holds the id;
	// every chain from any version ends at it.
	tids, tups := scanAll(t, e.r)
	latest := map[tuple.TID]int64{}
	for i, tup := range tups {
		if tup.Ctid() == tids[i] {
			id, _ := decode(t, e.r, tup)
			if _, dup := latest[tids[i]]; dup {
				t.Fatalf("duplicate TID %s", tids[i])
			}
			latest[tids[i]] = id
		}
	}
	if len(final) != inserters*n || len(latest) != len(final) {
		for id, tid := range final {
			if _, ok := latest[tid]; !ok {
				tup, ok, err := e.r.Fetch(tid, SeeAll)
				if ok {
					gid, name := decode(t, e.r, tup)
					t.Logf("row %d at %s: found=%v err=%v id=%d len=%d ctid=%s mask=%#x xmin=%d xmax=%d",
						id, tid, ok, err, gid, len(name), tup.Ctid(), tup.Infomask(), tup.Xmin(), tup.Xmax())
				} else {
					t.Logf("row %d at %s: not found, err=%v", id, tid, err)
				}
			}
		}
		t.Fatalf("%d rows expected, %d latest versions found", len(final), len(latest))
	}
	for id, tid := range final {
		if got, ok := latest[tid]; !ok || got != id {
			t.Fatalf("row %d: latest version at %s holds %d (%v)", id, tid, got, ok)
		}
	}
	for i, tup := range tups {
		tid := tids[i]
		for steps := 0; tup.Ctid() != tid; steps++ {
			if steps > 10_000 {
				t.Fatal("ctid cycle")
			}
			tid = tup.Ctid()
			tup = fetch(t, e.r, tid)
		}
		if _, ok := latest[tid]; !ok {
			t.Fatalf("chain from %s ends at %s, not a latest version", tids[i], tid)
		}
	}
}

func TestPersistenceAcrossCrash(t *testing.T) {
	e := setup(t, 32)
	const n = 20_000
	tids := make([]tuple.TID, n)
	for i := 0; i < n; i++ {
		tid, err := e.r.Insert(row(int64(i), fmt.Sprintf("p%d", i)), 1, 0)
		must(t, err)
		tids[i] = tid
	}
	for i := 0; i < n; i += 100 {
		ntid, err := e.r.Update(tids[i], row(int64(i), fmt.Sprintf("updated-%d", i)), 2, 0)
		must(t, err)
		tids[i] = ntid
	}
	must(t, e.pool.FlushAll())
	// Unflushed changes after the checkpoint are lost by the crash (no WAL
	// yet); they must not corrupt anything.
	for i := 0; i < 1000; i++ {
		_, err := e.r.Insert(row(int64(n+i), "lost?"), 3, 0)
		must(t, err)
	}
	crashed := e.fsys.Crash(vfs.CrashOptions{Seed: 1})
	sm := newSmgr(t, crashed)
	pool := buffer.New(sm, 32, buffer.Options{})
	r, err := Open(sm, pool, relID, testDesc)
	must(t, err)
	_, tups := scanAll(t, r)
	byID := map[int64]string{}
	for _, tup := range tups {
		if tup.HasInfomaskBits(tuple.InfomaskUpdated) {
			continue
		}
		id, name := decode(t, r, tup)
		byID[id] = name
	}
	for i := 0; i < n; i++ {
		want := fmt.Sprintf("p%d", i)
		if i%100 == 0 {
			want = fmt.Sprintf("updated-%d", i)
		}
		if byID[int64(i)] != want {
			t.Fatalf("row %d = %q, want %q", i, byID[int64(i)], want)
		}
		tup := fetch(t, r, tids[i])
		if id, _ := decode(t, r, tup); id != int64(i) {
			t.Fatalf("fetch %s: id %d", tids[i], id)
		}
	}
	// The reopened relation accepts inserts.
	for i := 0; i < 1000; i++ {
		_, err := r.Insert(row(int64(2*n+i), "after"), 4, 0)
		must(t, err)
	}
	must(t, pool.FlushAll())
}

func TestSetHintBits(t *testing.T) {
	e := setup(t, 16)
	tid, err := e.r.Insert(row(1, "h"), 1, 0)
	must(t, err)
	buf, err := e.r.ReadBuffer(tid.Block)
	must(t, err)
	defer buf.Release()

	// No lock held: taken internally.
	must(t, SetHintBits(buf, tid.Offset, tuple.InfomaskXminCommitted))
	if !buf.IsDirty() {
		t.Fatal("not dirty")
	}
	buf.Lock(buffer.LockShared)
	if err := SetHintBits(buf, tid.Offset, tuple.InfomaskXmaxInvalid); err == nil {
		t.Fatal("share lock accepted")
	}
	lsn := buf.Page().LSN()
	buf.Unlock()
	buf.Lock(buffer.LockExclusive)
	if err := SetHintBits(buf, tid.Offset, tuple.InfomaskUpdated); err == nil {
		t.Fatal("non-hint bit accepted")
	}
	if err := SetHintBits(buf, 77, tuple.InfomaskXminCommitted); !errors.Is(err, ErrTupleNotFound) {
		t.Fatalf("bad offset: %v", err)
	}
	must(t, SetHintBits(buf, tid.Offset, tuple.InfomaskXmaxInvalid|tuple.InfomaskXminCommitted))
	if buf.Page().LSN() != lsn {
		t.Fatal("hint changed LSN")
	}
	buf.Unlock()
	if !fetch(t, e.r, tid).HasInfomaskBits(tuple.InfomaskXminCommitted) {
		t.Fatal("hint bit not set")
	}
}

// TestHintBitsConcurrentWithFlush sets hint bits while pages are flushed
// and scanned; run with -race.
func TestHintBitsConcurrentWithFlush(t *testing.T) {
	e := setup(t, 16)
	var tids []tuple.TID
	for i := 0; i < 500; i++ {
		tid, err := e.r.Insert(row(int64(i), "z"), 1, 0)
		must(t, err)
		tids = append(tids, tid)
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for _, tid := range tids {
			buf, err := e.r.ReadBuffer(tid.Block)
			if err != nil {
				t.Error(err)
				return
			}
			if err := SetHintBits(buf, tid.Offset, tuple.InfomaskXminCommitted); err != nil {
				t.Error(err)
			}
			buf.Release()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := e.pool.FlushAll(); err != nil {
				t.Error(err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			scanAll(t, e.r)
		}
	}()
	wg.Wait()
	_, tups := scanAll(t, e.r)
	for _, tup := range tups {
		if !tup.HasInfomaskBits(tuple.InfomaskXminCommitted) {
			t.Fatal("hint bit missing")
		}
	}
}

// TestApplyDeterministic applies the same random sequence of apply calls to
// two pages and compares them byte for byte.
func TestApplyDeterministic(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	a := make(page.Page, page.Size)
	b := make(page.Page, page.Size)
	const blk = 3
	var live []page.OffsetNumber
	for step := 0; step < 2000; step++ {
		switch op := rng.Intn(10); {
		case step == 0 || op < 5:
			tup := mustForm(t, row(int64(step), strings.Repeat("d", rng.Intn(300))))
			tup.SetXmin(uint64(step))
			init := step == 0
			if !init && pageFree(a) < align8(len(tup)) {
				continue
			}
			off := chooseOffset(a)
			if off != chooseOffset(b) {
				t.Fatal("chooseOffset differs")
			}
			must(t, applyInsert(a, blk, off, tup, init))
			must(t, applyInsert(b, blk, off, tup, init))
			if !containsOff(live, off) {
				live = append(live, off)
			}
		case op < 7 && len(live) > 0:
			off := live[rng.Intn(len(live))]
			lock := rng.Intn(2) == 0
			must(t, applySetXmax(a, blk, off, uint64(step), uint32(step), lock))
			must(t, applySetXmax(b, blk, off, uint64(step), uint32(step), lock))
		case op < 8 && len(live) > 0:
			off := live[rng.Intn(len(live))]
			tup := mustForm(t, row(int64(step), strings.Repeat("e", rng.Intn(100))))
			if pageFree(a) < align8(len(tup)) {
				continue
			}
			newOff := chooseOffset(a)
			must(t, applyUpdateSamePage(a, blk, off, newOff, tup, uint64(step), 1, false))
			must(t, applyUpdateSamePage(b, blk, off, newOff, tup, uint64(step), 1, false))
			if !containsOff(live, newOff) {
				live = append(live, newOff)
			}
		case op < 9 && len(live) > 0:
			off := live[rng.Intn(len(live))]
			newTID := tuple.TID{Block: 9, Offset: page.OffsetNumber(step)}
			must(t, applyUpdateOld(a, off, uint64(step), 2, newTID))
			must(t, applyUpdateOld(b, off, uint64(step), 2, newTID))
		case len(live) > 1:
			// Physically remove an item (as VACUUM will) to exercise
			// line pointer reuse.
			i := rng.Intn(len(live))
			off := live[i]
			live = append(live[:i], live[i+1:]...)
			for _, p := range []page.Page{a, b} {
				p.MarkUnused(off)
				must(t, p.RepairFragmentation())
			}
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("pages differ after step %d", step)
		}
	}
	if len(live) == 0 {
		t.Fatal("nothing applied")
	}
	must(t, a.Verify())
	// Errors leave the page unchanged.
	snap := bytes.Clone(a)
	if err := applySetXmax(a, blk, a.MaxOffset()+1, 1, 1, false); err == nil {
		t.Fatal("applySetXmax beyond MaxOffset")
	}
	if err := applyUpdateSamePage(a, blk, a.MaxOffset()+1, chooseOffset(a), mustForm(t, row(1, "")), 1, 1, false); err == nil {
		t.Fatal("applyUpdateSamePage with bad old offset")
	}
	if err := applyInsert(a, blk, a.MaxOffset()+2, mustForm(t, row(1, "")), false); err == nil {
		t.Fatal("applyInsert with offset gap")
	}
	if !bytes.Equal(a, snap) {
		t.Fatal("failed apply modified the page")
	}
	if err := applyInsert(make(page.Page, page.Size), blk, 1, mustForm(t, row(1, "")), false); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("insert into uninitialized page without init: %v", err)
	}
}

// recLogger records every LogRecord and hands out increasing LSNs.
type recLogger struct {
	mu   sync.Mutex
	lsn  page.LSN
	recs []*LogRecord
	lsns []page.LSN
}

func (l *recLogger) LogHeap(rec *LogRecord, bufs []*buffer.Buffer) (page.LSN, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	blocks := rec.Blocks()
	if len(bufs) != len(blocks) {
		return 0, fmt.Errorf("%d buffers for blocks %v", len(bufs), blocks)
	}
	for i, b := range bufs {
		if b.Block() != blocks[i] || b.LockMode() != buffer.LockExclusive {
			return 0, fmt.Errorf("buffer %d: block %d mode %d, want block %d exclusive", i, b.Block(), b.LockMode(), blocks[i])
		}
	}
	l.lsn += 100
	c := *rec
	l.recs = append(l.recs, &c)
	l.lsns = append(l.lsns, l.lsn)
	return l.lsn, nil
}

// TestRedoReproducesPages runs random operations with a recording Logger,
// then replays the records with Redo on zeroed pages and checks that the
// result is byte-identical to the heap's pages (the M3 redo contract).
func TestRedoReproducesPages(t *testing.T) {
	e := setup(t, 8) // small pool: pages get evicted and re-read
	lg := &recLogger{}
	e.r.Logger = lg
	rng := rand.New(rand.NewSource(3))
	var live []tuple.TID
	for i := 0; i < 3000; i++ {
		switch op := rng.Intn(10); {
		case op < 6 || len(live) == 0:
			tid, err := e.r.Insert(row(int64(i), strings.Repeat("r", rng.Intn(400))), uint64(i), 0)
			must(t, err)
			live = append(live, tid)
		case op < 8:
			j := rng.Intn(len(live))
			ntid, err := e.r.Update(live[j], row(int64(i), strings.Repeat("U", rng.Intn(2500))), uint64(i), 1)
			must(t, err)
			live[j] = ntid
		default:
			j := rng.Intn(len(live))
			must(t, e.r.SetXmax(live[j], uint64(i), 2, rng.Intn(2) == 0))
			live = append(live[:j], live[j+1:]...)
		}
	}
	nb, err := e.r.NBlocks()
	must(t, err)
	replay := make([]page.Page, nb)
	for i := range replay {
		replay[i] = make(page.Page, page.Size)
	}
	for i, rec := range lg.recs {
		for _, blk := range rec.Blocks() {
			p := replay[blk]
			must(t, Redo(rec, blk, p))
			p.SetLSN(lg.lsns[i])
		}
	}
	for blk := page.BlockNumber(0); blk < nb; blk++ {
		buf, err := e.r.ReadBuffer(blk)
		must(t, err)
		buf.Lock(buffer.LockShared)
		got := bytes.Clone(buf.Page())
		buf.UnlockRelease()
		// The checksum field is set by the buffer pool when writing.
		clear(got[8:12])
		if !bytes.Equal(got, replay[blk]) {
			t.Fatalf("block %d differs after redo", blk)
		}
	}
	if len(lg.recs) < 3000 {
		t.Fatalf("only %d records", len(lg.recs))
	}
	// Redo argument checks.
	if err := Redo(&LogRecord{Type: RecInsert, Block: 1}, 2, make(page.Page, page.Size)); err == nil {
		t.Fatal("redo on wrong block")
	}
	if err := Redo(&LogRecord{Type: 99}, 0, make(page.Page, page.Size)); err == nil {
		t.Fatal("redo of unknown type")
	}
	if RecUpdate.String() != "update" || RecordType(42).String() == "" {
		t.Fatal("RecordType.String")
	}
}

func TestLoggerFailurePanics(t *testing.T) {
	e := setup(t, 8)
	e.r.Logger = failLogger{}
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	_, _ = e.r.Insert(row(1, "x"), 1, 0)
}

type failLogger struct{}

func (failLogger) LogHeap(*LogRecord, []*buffer.Buffer) (page.LSN, error) {
	return 0, errors.New("disk full")
}

func TestCorruptHeapPage(t *testing.T) {
	e := setup(t, 8)
	_, err := e.r.Insert(row(1, "x"), 1, 0)
	must(t, err)
	// Make block 0 look like an FSM page.
	buf, err := e.r.ReadBuffer(0)
	must(t, err)
	buf.Lock(buffer.LockExclusive)
	buf.Page().SetKind(fsm.PageKind)
	buf.MarkDirty()
	buf.UnlockRelease()
	if _, err := e.r.Scan(SeeAll); err != nil {
		t.Fatal(err)
	}
	s, _ := e.r.Scan(SeeAll)
	if _, _, err := s.Next(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("scan of corrupt page: %v", err)
	}
	if _, err := e.r.Insert(row(2, "y"), 1, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("insert into corrupt page: %v", err)
	}
}

func TestOpenMissing(t *testing.T) {
	sm := newSmgr(t, vfs.NewMem())
	if _, err := Open(sm, buffer.New(sm, 4, buffer.Options{}), 1, testDesc); err == nil {
		t.Fatal("opened missing relation")
	}
}
