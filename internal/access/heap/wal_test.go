package heap

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

const walDir = "/cluster"

func walRegistry(t testing.TB) *xlog.Registry {
	t.Helper()
	reg := xlog.NewRegistry()
	must(t, RegisterRM(reg))
	return reg
}

func openEngine(t testing.TB, fsys vfs.FS, nbuf int) *xlog.Engine {
	t.Helper()
	e, err := xlog.Open(fsys, walDir, xlog.Options{
		Registry: walRegistry(t),
		NBuffers: nbuf,
		WAL:      wal.Options{SegmentSize: 1 << 20},
	})
	must(t, err)
	return e
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	e := setup(t, 8)
	lg := &recLogger{}
	e.r.Logger = lg
	rng := rand.New(rand.NewSource(11))
	var live []tuple.TID
	for i := 0; i < 2000; i++ {
		switch op := rng.Intn(10); {
		case op < 6 || len(live) == 0:
			tid, err := e.r.Insert(row(int64(i), strings.Repeat("r", rng.Intn(300))), uint64(i), 0)
			must(t, err)
			live = append(live, tid)
		case op < 8:
			j := rng.Intn(len(live))
			ntid, err := e.r.Update(live[j], row(int64(i), strings.Repeat("U", rng.Intn(3000))), uint64(i), 1)
			must(t, err)
			live[j] = ntid
		default:
			j := rng.Intn(len(live))
			must(t, e.r.SetXmax(live[j], uint64(i), 2, rng.Intn(2) == 0))
			live = append(live[:j], live[j+1:]...)
		}
	}
	inits := 0
	for _, rec := range lg.recs {
		wr, initBlock, err := EncodeRecord(rec)
		must(t, err)
		if wr.RM != xlog.RMHeap || wr.XID != rec.Xid {
			t.Fatalf("bad header %+v", wr)
		}
		if (initBlock >= 0) != (rec.InitPage || rec.NewInitPage) || (initBlock >= 0) != (wr.Info&InfoInitPage != 0) {
			t.Fatalf("%s: init block %d, record %+v", rec.Type, initBlock, rec)
		}
		if initBlock >= 0 {
			inits++
		}
		got, err := DecodeRecord(wr)
		must(t, err)
		if rec.Type == RecSetXmax {
			// Not part of a set_xmax record.
			got.NewBlock, got.NewOffset = rec.NewBlock, rec.NewOffset
		}
		if got.Tuple == nil && rec.Tuple == nil {
			got.Tuple = rec.Tuple
		}
		if !reflect.DeepEqual(got, rec) {
			t.Fatalf("round trip:\n got %+v\nwant %+v", got, rec)
		}
	}
	if inits == 0 {
		t.Fatal("no page-initializing records")
	}
	// Malformed records are rejected.
	bad := []*wal.Record{
		{RM: xlog.RMHeap, Info: uint8(RecInsert), Data: make([]byte, 3)},
		{RM: xlog.RMHeap, Info: uint8(RecInsert), Data: make([]byte, walMainDataSize)},
		{RM: xlog.RMHeap, Info: 99, Data: make([]byte, walMainDataSize), Blocks: []wal.BlockRef{{Rel: 1}}},
		{RM: xlog.RMHeap, Info: uint8(RecUpdate), Data: make([]byte, walMainDataSize),
			Blocks: []wal.BlockRef{{Rel: 1, Block: 2}, {Rel: 1, Block: 2}}},
		{RM: xlog.RMHeap, Info: uint8(RecInsert), Data: make([]byte, walMainDataSize),
			Blocks: []wal.BlockRef{{Rel: 1, Fork: smgr.FSMFork}}},
		{RM: xlog.RMBtree, Data: make([]byte, walMainDataSize)},
	}
	for i, wr := range bad {
		if _, err := DecodeRecord(wr); err == nil {
			t.Errorf("bad record %d decoded", i)
		}
	}
}

// heapRows returns id -> name of the tuples without Xmax (live rows) and
// checks every block's checksum on disk.
func liveRows(t testing.TB, r *Relation) map[int64]string {
	t.Helper()
	_, tups := scanAll(t, r)
	rows := map[int64]string{}
	for _, tup := range tups {
		if tup.Xmax() != 0 {
			continue
		}
		id, name := decode(t, r, tup)
		if _, dup := rows[id]; dup {
			t.Fatalf("row %d is live twice", id)
		}
		rows[id] = name
	}
	return rows
}

func checkDiskPages(t testing.TB, sm *smgr.Manager, rel smgr.RelFileID) {
	t.Helper()
	n, err := sm.NBlocks(rel, smgr.MainFork)
	must(t, err)
	pg := page.Page(make([]byte, page.Size))
	for blk := page.BlockNumber(0); blk < n; blk++ {
		must(t, sm.Read(rel, smgr.MainFork, blk, pg))
		if pg.IsNew() {
			continue
		}
		if err := pg.VerifyHeader(); err != nil || !pg.VerifyChecksum(blk) {
			t.Fatalf("block %d on disk: header %v, checksum ok %v", blk, err, pg.VerifyChecksum(blk))
		}
	}
}

// TestWALRecovery runs inserts, updates and deletes on a WAL-logged heap,
// flushes the WAL (no checkpoint, so the relation exists only through the
// WAL and whatever pages were evicted), crashes and recovers.
func TestWALRecovery(t *testing.T) {
	for _, removeFile := range []bool{false, true} {
		t.Run(fmt.Sprintf("removeFile=%v", removeFile), func(t *testing.T) {
			fsys := vfs.NewMem()
			e := openEngine(t, fsys, 8)
			r, err := CreateLogged(e, relID, testDesc)
			must(t, err)
			want := map[int64]string{}
			tids := map[int64]tuple.TID{}
			rng := rand.New(rand.NewSource(5))
			for i := int64(0); i < 1500; i++ {
				switch op := rng.Intn(10); {
				case op < 6 || len(tids) == 0:
					name := fmt.Sprintf("r%d-%s", i, strings.Repeat("x", rng.Intn(200)))
					tid, err := r.Insert(row(i, name), 10, 0)
					must(t, err)
					want[i], tids[i] = name, tid
				case op < 8:
					for id, tid := range tids {
						name := fmt.Sprintf("u%d-%s", i, strings.Repeat("y", rng.Intn(1000)))
						ntid, err := r.Update(tid, row(id, name), 11, 0)
						must(t, err)
						want[id], tids[id] = name, ntid
						break
					}
				default:
					for id, tid := range tids {
						must(t, r.SetXmax(tid, 12, 0, false))
						delete(want, id)
						delete(tids, id)
						break
					}
				}
			}
			must(t, e.Flush(e.Log().InsertLSN()))
			crashed := fsys.Crash(vfs.CrashOptions{Seed: 9, TornWrites: true})
			if removeFile {
				// Simulate the relation file not surviving: redo must
				// re-create it from the smgr create record and the
				// page-initializing heap records alone.
				must(t, crashed.Remove(filepath.Join(walDir, xlog.BaseDir, fmt.Sprint(relID))))
			}
			e2 := openEngine(t, crashed, 8)
			defer e2.Close()
			if !e2.Recovered() {
				t.Fatal("no recovery performed")
			}
			if e2.RecoveredNextXID() <= 12 {
				t.Fatalf("recovered next XID %d", e2.RecoveredNextXID())
			}
			r2, err := OpenLogged(e2, relID, testDesc)
			must(t, err)
			if got := liveRows(t, r2); !reflect.DeepEqual(got, want) {
				t.Fatalf("recovered %d live rows, want %d", len(got), len(want))
			}
			for id, tid := range tids {
				if gid, _ := decode(t, r2, fetch(t, r2, tid)); gid != id {
					t.Fatalf("tid %s holds %d, want %d", tid, gid, id)
				}
			}
			checkDiskPages(t, e2.Smgr(), relID)
			// The recovered relation keeps working.
			_, err = r2.Insert(row(-1, "after"), 20, 0)
			must(t, err)
		})
	}
}

// TestInitPageHasNoImage checks that page-initializing records carry no
// full-page image while the first change of an existing page after a
// checkpoint does.
func TestInitPageHasNoImage(t *testing.T) {
	fsys := vfs.NewMem()
	e := openEngine(t, fsys, 16)
	defer e.Close()
	r, err := CreateLogged(e, relID, testDesc)
	must(t, err)
	start := e.Log().InsertLSN()
	tid, err := r.Insert(row(1, "a"), 5, 0)
	must(t, err)
	must(t, e.Checkpoint(false))
	_, err = r.Insert(row(2, "b"), 5, 0)
	must(t, err)
	must(t, e.Flush(e.Log().InsertLSN()))

	rd, err := wal.NewReader(fsys, filepath.Join(walDir, xlog.WALDir), start, wal.Options{SegmentSize: 1 << 20})
	must(t, err)
	defer rd.Close()
	var heapRecs []*wal.Record
	for {
		rec, _, _, err := rd.Next()
		if err != nil {
			break
		}
		if rec.RM == xlog.RMHeap {
			heapRecs = append(heapRecs, rec)
		}
	}
	if len(heapRecs) != 2 {
		t.Fatalf("%d heap records", len(heapRecs))
	}
	if heapRecs[0].Info != uint8(RecInsert)|InfoInitPage || len(heapRecs[0].Blocks[0].Image) != 0 {
		t.Fatalf("first insert: info %#x, image %d bytes", heapRecs[0].Info, len(heapRecs[0].Blocks[0].Image))
	}
	if heapRecs[1].Info != uint8(RecInsert) || len(heapRecs[1].Blocks[0].Image) != page.Size {
		t.Fatalf("insert after checkpoint: info %#x, image %d bytes", heapRecs[1].Info, len(heapRecs[1].Blocks[0].Image))
	}
	if tid.Block != 0 {
		t.Fatalf("tid %s", tid)
	}
}

// TestHintBitTornPage is the wal_log_hints test: a page dirtied only by a
// hint bit after a checkpoint and then written must survive a torn write.
// The first hint change logs a full-page image; recovery restores it.
func TestHintBitTornPage(t *testing.T) {
	torn := 0
	for seed := int64(1); seed <= 20 && torn < 3; seed++ {
		fsys := vfs.NewMem()
		e := openEngine(t, fsys, 16)
		r, err := CreateLogged(e, relID, testDesc)
		must(t, err)
		var tids []tuple.TID
		for i := 0; i < 40; i++ {
			// Varied tuple contents so that every sector of the page
			// differs between versions.
			tid, err := r.Insert(row(int64(i), strings.Repeat(fmt.Sprint(i%10), 150)), 7, 0)
			must(t, err)
			tids = append(tids, tid)
		}
		must(t, e.Checkpoint(false)) // the page is now clean, LSN <= redo
		before := e.HintFPIs()
		buf, err := r.ReadBuffer(0)
		must(t, err)
		for _, tid := range tids {
			must(t, SetHintBits(buf, tid.Offset, tuple.InfomaskXminCommitted))
		}
		if got := e.HintFPIs() - before; got != 1 {
			t.Fatalf("%d hint FPIs, want exactly 1", got)
		}
		if !buf.IsDirty() || buf.Page().LSN() <= e.RedoPtr() {
			t.Fatalf("hinted page: dirty %v, LSN %d, redo %d", buf.IsDirty(), buf.Page().LSN(), e.RedoPtr())
		}
		// Write the page (WAL is flushed first by the pool), without fsync.
		must(t, e.Pool().FlushBuffer(buf))
		buf.Release()

		crashed := fsys.Crash(vfs.CrashOptions{Seed: seed, TornWrites: true})
		// Is the page actually torn in this crash?
		sm, err := smgr.New(crashed.Crash(vfs.CrashOptions{}), filepath.Join(walDir, xlog.BaseDir), smgr.Options{})
		must(t, err)
		pg := page.Page(make([]byte, page.Size))
		must(t, sm.Read(relID, smgr.MainFork, 0, pg))
		sm.Close()
		if pg.VerifyChecksum(0) {
			continue
		}
		torn++
		e2 := openEngine(t, crashed, 16)
		r2, err := OpenLogged(e2, relID, testDesc)
		must(t, err)
		checkDiskPages(t, e2.Smgr(), relID)
		_, tups := scanAll(t, r2)
		if len(tups) != len(tids) {
			t.Fatalf("seed %d: %d tuples after recovery, want %d", seed, len(tups), len(tids))
		}
		// The image was taken at the first hint change, so it contains
		// the first tuple's hint; the later hints were not WAL-logged and
		// are legitimately lost.
		if !tups[0].HasInfomaskBits(tuple.InfomaskXminCommitted) {
			t.Fatalf("seed %d: hint bit contained in the flushed FPI was lost", seed)
		}
		must(t, e2.Close())
	}
	if torn == 0 {
		t.Fatal("no seed produced a torn page")
	}
}

// TestHintShareLockNoFPI checks the share-lock path of the hint hook: a page
// needing an image is not dirtied (and not logged) under a share lock.
func TestHintShareLockNoFPI(t *testing.T) {
	e := openEngine(t, vfs.NewMem(), 16)
	defer e.Close()
	r, err := CreateLogged(e, relID, testDesc)
	must(t, err)
	_, err = r.Insert(row(1, "a"), 7, 0)
	must(t, err)
	must(t, e.Checkpoint(false))
	buf, err := r.ReadBuffer(0)
	must(t, err)
	buf.Lock(buffer.LockShared)
	lsn := buf.Page().LSN()
	must(t, buf.MarkDirtyHint())
	if buf.IsDirty() || buf.Page().LSN() != lsn || e.HintFPIs() != 0 {
		t.Fatalf("share-locked hint: dirty %v, LSN %d->%d, FPIs %d", buf.IsDirty(), lsn, buf.Page().LSN(), e.HintFPIs())
	}
	buf.Unlock()
	buf.Lock(buffer.LockExclusive)
	must(t, buf.MarkDirtyHint())
	if !buf.IsDirty() || e.HintFPIs() != 1 {
		t.Fatal("exclusive hint not logged")
	}
	// A second hint needs no image.
	must(t, buf.MarkDirtyHint())
	if e.HintFPIs() != 1 {
		t.Fatal("second hint logged an image")
	}
	buf.Unlock()
	// Share lock on a page past the redo pointer: dirtied, no image.
	must(t, e.Pool().FlushBuffer(buf))
	buf.Lock(buffer.LockShared)
	must(t, buf.MarkDirtyHint())
	if !buf.IsDirty() || e.HintFPIs() != 1 {
		t.Fatal("share-locked hint on recent page")
	}
	buf.UnlockRelease()
}
