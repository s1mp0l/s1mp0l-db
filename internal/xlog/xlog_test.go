package xlog

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog/control"
)

func mustOpen(t *testing.T, fsys vfs.FS, opts Options) *Engine {
	t.Helper()
	e, err := Open(fsys, dataDir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestBootstrapAndCleanRestart(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 16)
	opts.SystemID = 42
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	if e.Recovered() {
		t.Fatal("new cluster recovered")
	}
	if e.RecoveredNextXID() != DefaultFirstXID || e.RecoveredNextOID() != DefaultFirstOID {
		t.Fatalf("ids %d %d", e.RecoveredNextXID(), e.RecoveredNextOID())
	}
	if c := e.Control(); c.State != control.StateInProduction || c.SystemID != 42 {
		t.Fatalf("control %+v", c)
	}
	if err := e.Smgr().Create(1, smgr.MainFork); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		if _, err := update(e, 1, page.BlockNumber(i%3), counterAdd, i%4+1, 1, uint64(100+i)); err != nil {
			t.Fatal(err)
		}
	}
	e.SetIDSource(fixedIDs{xid: 500, oid: 20000})
	want, err := func() (state, error) {
		if err := e.Checkpoint(false); err != nil {
			return nil, err
		}
		return diskState(e.Smgr(), 1)
	}()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.Checkpoint(false); !errors.Is(err, ErrClosed) {
		t.Fatalf("checkpoint after close: %v", err)
	}
	c, err := control.Read(fsys, dataDir)
	if err != nil || c.State != control.StateShutDown {
		t.Fatalf("control after close: %+v %v", c, err)
	}

	// Clean restart, even after a power loss: no recovery.
	e = mustOpen(t, fsys.Crash(vfs.CrashOptions{TornWrites: true}), opts)
	defer e.Close()
	if e.Recovered() {
		t.Fatal("recovery after clean shutdown")
	}
	if e.RecoveredNextXID() != 500 || e.RecoveredNextOID() != 20000 {
		t.Fatalf("ids %d %d", e.RecoveredNextXID(), e.RecoveredNextOID())
	}
	got, err := diskState(e.Smgr(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !got.equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

type fixedIDs struct {
	xid uint64
	oid uint32
}

func (f fixedIDs) NextXID() uint64 { return f.xid }
func (f fixedIDs) NextOID() uint32 { return f.oid }

func TestSegmentSizeMismatch(t *testing.T) {
	rm := &counterRM{}
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, testOptions(rm, 8))
	e.Close()
	opts := testOptions(rm, 8)
	opts.WAL.SegmentSize *= 2
	if _, err := Open(fsys, dataDir, opts); err == nil {
		t.Fatal("segment size mismatch accepted")
	}
	opts.WAL.SegmentSize = 0
	e = mustOpen(t, fsys, opts)
	e.Close()
}

// TestBootstrapCrash crashes at every file system operation of the
// bootstrap and checks that the next Open completes it.
func TestBootstrapCrash(t *testing.T) {
	rm := &counterRM{}
	for k := 1; ; k++ {
		fsys := vfs.NewMem()
		n := 0
		var snap *vfs.MemFS
		fsys.SetFaultHook(func(op vfs.Op, name string) error {
			if n++; n == k {
				snap = fsys.Crash(vfs.CrashOptions{Seed: int64(k), TornWrites: true})
			}
			return nil
		})
		e := mustOpen(t, fsys, testOptions(rm, 8))
		e.Close()
		if snap == nil {
			return
		}
		e, err := Open(snap, dataDir, testOptions(rm, 8))
		if err != nil {
			t.Fatalf("crash at op %d: %v", k, err)
		}
		if _, err := update(e, 1, 0, counterSet, 1, 7, 0); err == nil {
			t.Fatal("update of nonexistent relation succeeded")
		}
		e.Close()
	}
}

func TestControlFileProblems(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 8)
	fresh := func() *vfs.MemFS {
		fsys := vfs.NewMem()
		e := mustOpen(t, fsys, opts)
		e.Smgr().Create(1, smgr.MainFork)
		update(e, 1, 0, counterSet, 1, 1, 0)
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		return fsys
	}
	path := control.Path(dataDir)

	t.Run("corrupt", func(t *testing.T) {
		fsys := fresh()
		f, _ := fsys.OpenFile(path, os.O_RDWR, 0)
		f.WriteAt([]byte{0xFF, 0xFF}, 26)
		f.Close()
		if _, err := Open(fsys, dataDir, opts); !errors.Is(err, control.ErrCorrupt) {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("torn", func(t *testing.T) {
		fsys := fresh()
		f, _ := fsys.OpenFile(path, os.O_RDWR, 0)
		f.WriteAt(make([]byte, 256), 256)
		f.Close()
		if _, err := Open(fsys, dataDir, opts); !errors.Is(err, control.ErrCorrupt) {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("missing checkpoint", func(t *testing.T) {
		fsys := fresh()
		c, err := control.Read(fsys, dataDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, lsn := range []page.LSN{c.CheckpointLSN + 8, c.CheckpointLSN + 1<<20, wal.SegmentHeaderSize} {
			d := *c
			d.CheckpointLSN = lsn
			d.RedoLSN = min(d.RedoLSN, lsn)
			if err := control.Write(fsys, dataDir, &d); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(fsys, dataDir, opts); !errors.Is(err, ErrBadCheckpoint) {
				t.Fatalf("checkpoint LSN %d: err %v", lsn, err)
			}
		}
		// Mismatching redo pointer.
		d := *c
		d.RedoLSN--
		control.Write(fsys, dataDir, &d)
		if _, err := Open(fsys, dataDir, opts); !errors.Is(err, ErrBadCheckpoint) {
			t.Fatalf("redo mismatch: err %v", err)
		}
		// The original is fine.
		control.Write(fsys, dataDir, c)
		e := mustOpen(t, fsys, opts)
		e.Close()
	})
	t.Run("deleted", func(t *testing.T) {
		fsys := fresh()
		fsys.Remove(path)
		if _, err := Open(fsys, dataDir, opts); !errors.Is(err, ErrNoControlFile) {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("unknown rmgr", func(t *testing.T) {
		fsys := vfs.NewMem()
		e := mustOpen(t, fsys, opts)
		e.Smgr().Create(1, smgr.MainFork)
		end, err := update(e, 1, 0, counterSet, 1, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		e.Flush(end)
		crashed := fsys.Crash(vfs.CrashOptions{})
		if _, err := Open(crashed, dataDir, Options{}); err == nil {
			t.Fatal("recovery without the counter rmgr succeeded")
		}
		e = mustOpen(t, crashed, opts) // still recoverable with it
		e.Close()
	})
}

// TestFullPageImageRepairsTornPage tears a page on disk by hand and checks
// that recovery rebuilds it from the full-page image.
func TestFullPageImageRepairsTornPage(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 16)
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	e.Smgr().Create(1, smgr.MainFork)
	for s := 1; s <= 50; s++ {
		update(e, 1, 0, counterSet, s, uint64(s), 0)
	}
	if err := e.Checkpoint(false); err != nil {
		t.Fatal(err)
	}
	// First change after the checkpoint: must carry an image.
	end, err := update(e, 1, 0, counterAdd, 3, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	end2, _ := update(e, 1, 0, counterAdd, 4, 1000, 0) // no image
	e.Flush(end2)
	var fpi, noFPI bool
	for _, r := range readWAL(t, fsys, opts.WAL) {
		if r.rec.RM == rmCounter && r.end == end {
			fpi = len(r.rec.Blocks[0].Image) == page.Size
		}
		if r.rec.RM == rmCounter && r.end == end2 {
			noFPI = len(r.rec.Blocks[0].Image) == 0
		}
	}
	if !fpi || !noFPI {
		t.Fatalf("image on first change after checkpoint: %v, none on second: %v", fpi, noFPI)
	}
	// Write the page (without fsync), then crash and tear it by hand:
	// second half old garbage.
	buf, _ := e.Pool().ReadBuffer(1, smgr.MainFork, 0, buffer.ReadNormal)
	if err := e.Pool().FlushBuffer(buf); err != nil {
		t.Fatal(err)
	}
	buf.Release()
	crashed := fsys.Crash(vfs.CrashOptions{})
	f, err := crashed.OpenFile(dataDir+"/"+BaseDir+"/1", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	garbage := make([]byte, page.Size/2)
	for i := range garbage {
		garbage[i] = byte(i * 7)
	}
	f.WriteAt(garbage, page.Size/2)
	f.Sync()
	f.Close()

	e = mustOpen(t, crashed, opts)
	defer e.Close()
	if !e.Recovered() || rm.restored.Load() == 0 {
		t.Fatalf("recovered %v restored %d", e.Recovered(), rm.restored.Load())
	}
	got, err := diskState(e.Smgr(), 1)
	if err != nil {
		t.Fatal(err)
	}
	want := state{}
	for s := 1; s <= 50; s++ {
		want[cell{1, 0, s}] = uint64(s)
	}
	want[cell{1, 0, 3}] += 1000
	want[cell{1, 0, 4}] += 1000
	if !got.equal(want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

// TestIdempotentRedo replays records whose changes are already on disk:
// the non-idempotent "add" must not be applied twice.
func TestIdempotentRedo(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 16)
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	e.Smgr().Create(1, smgr.MainFork)
	want := state{}
	for i := range 200 {
		c := cell{1, page.BlockNumber(i % 5), i%7 + 1}
		if _, err := update(e, 1, c.blk, counterAdd, c.slot, uint64(i+1), 0); err != nil {
			t.Fatal(err)
		}
		want.apply(counterAdd, c, uint64(i+1))
		if i == 50 {
			if err := e.Checkpoint(false); err != nil {
				t.Fatal(err)
			}
		}
	}
	// All pages on disk with their latest LSN, then crash.
	if err := e.Pool().FlushAll(); err != nil {
		t.Fatal(err)
	}
	crashed := fsys.Crash(vfs.CrashOptions{TornWrites: true})
	for round := range 3 {
		// Each round: recover, then crash right away (before anything
		// else is written); the redo must stay idempotent. Replay
		// restores each page from its first image after the redo pointer
		// and reapplies later changes: "add" must not be doubled.
		rm.restored.Store(0)
		e = mustOpen(t, crashed, opts)
		if round == 0 && rm.restored.Load() != 5 {
			t.Fatalf("restored %d pages, want 5", rm.restored.Load())
		}
		got, err := diskState(e.Smgr(), 1)
		if err != nil {
			t.Fatal(err)
		}
		if !got.equal(want) {
			t.Fatalf("round %d: got %v\nwant %v", round, got, want)
		}
		crashed = crashed.Crash(vfs.CrashOptions{TornWrites: true})
	}
}

// TestRedoSkipsNewerPages replays records without images against pages
// that already contain them: ReadBufferForRedo must report BlockDone (LSN
// interlock), and the change must not be applied again.
func TestRedoSkipsNewerPages(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 16)
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	defer e.Close()
	e.Smgr().Create(1, smgr.MainFork)
	for range 5 {
		if _, err := update(e, 1, 0, counterAdd, 1, 10, 0); err != nil {
			t.Fatal(err)
		}
	}
	e.Flush(e.Log().InsertLSN())
	rc := newRedoContext(e.Pool(), e.Smgr())
	var replayed int
	for _, r := range readWAL(t, fsys, opts.WAL) {
		if r.rec.RM != rmCounter || len(r.rec.Blocks[0].Image) > 0 {
			continue
		}
		rc.start, rc.end = r.start, r.end
		if err := rm.Redo(rc, r.rec, r.start, r.end); err != nil {
			t.Fatal(err)
		}
		replayed++
	}
	if replayed != 4 || rm.done.Load() != 4 || rm.needsRedo.Load() != 0 {
		t.Fatalf("replayed %d done %d needsRedo %d", replayed, rm.done.Load(), rm.needsRedo.Load())
	}
	if err := e.Checkpoint(false); err != nil {
		t.Fatal(err)
	}
	got, _ := diskState(e.Smgr(), 1)
	if !got.equal(state{{1, 0, 1}: 50}) {
		t.Fatalf("got %v", got)
	}
}

// TestLogNewPage logs a freshly initialized page with LogNewPage.
func TestLogNewPage(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 16)
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	e.Smgr().Create(7, smgr.MainFork)
	buf, err := e.Pool().ExtendRel(7, smgr.MainFork)
	if err != nil {
		t.Fatal(err)
	}
	applyCounter(buf.Page(), counterSet, 2, 99)
	end, err := e.LogNewPage(buf)
	if err != nil {
		t.Fatal(err)
	}
	if buf.Page().LSN() != end || !buf.IsDirty() {
		t.Fatal("page not stamped/dirtied")
	}
	buf.UnlockRelease()
	e.Flush(end)
	// The relation file itself is lost in the crash (its creation is not
	// WAL-logged here): redo of the image recreates it.
	crashed := fsys.Crash(vfs.CrashOptions{})
	crashed.Remove(dataDir + "/" + BaseDir + "/7")
	crashed.SyncDir(dataDir + "/" + BaseDir)
	e = mustOpen(t, crashed, opts)
	defer e.Close()
	got, err := diskState(e.Smgr(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !got.equal(state{{7, 0, 2}: 99}) {
		t.Fatalf("got %v", got)
	}
}

// TestInvalidPage: a record without image for a nonexistent page fails
// recovery loudly.
func TestInvalidPage(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 16)
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	e.Smgr().Create(1, smgr.MainFork)
	// Insert directly through the log, bypassing the image logic.
	if _, _, err := e.Log().Insert(&wal.Record{RM: RMXLog, Info: InfoFPI + 100}); err != nil {
		t.Fatal(err)
	}
	rc := newRedoContext(e.Pool(), e.Smgr())
	rec := &wal.Record{Blocks: []wal.BlockRef{{Rel: 1, Block: 5}}}
	buf, action, err := rc.ReadBufferForRedo(rec, 0)
	if err != nil || buf != nil || action != BlockNotFound {
		t.Fatalf("%v %v %v", buf, action, err)
	}
	if err := rc.checkInvalidPages(); !errors.Is(err, ErrInvalidPages) {
		t.Fatalf("err %v", err)
	}
	rc.ForgetInvalidPages(1, smgr.MainFork, 3)
	if err := rc.checkInvalidPages(); err != nil {
		t.Fatal(err)
	}
	// Unknown xlog info fails recovery.
	e.Flush(e.Log().InsertLSN())
	if _, err := Open(fsys.Crash(vfs.CrashOptions{}), dataDir, opts); err == nil {
		t.Fatal("bad xlog record accepted")
	}
}

// TestRandomCrash runs random workloads (updates, WAL flushes, page
// writes, checkpoints) on a small buffer pool, crashes at a random file
// system operation with torn writes, and checks the recovered state: no
// torn pages, every update durable at the crash present, and equal to a
// prefix of the update history. It then crashes again during recovery.
func TestRandomCrash(t *testing.T) {
	seeds := 150
	if testing.Short() {
		seeds = 30
	}
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			runCrash(t, int64(seed))
		})
	}
}

func runCrash(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	rm := &counterRM{}
	opts := testOptions(rm, 4)
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	rels := []smgr.RelFileID{1, 2}
	for _, r := range rels {
		if err := e.Smgr().Create(r, smgr.MainFork); err != nil {
			t.Fatal(err)
		}
	}

	var (
		hist    []histEntry
		snap    *vfs.MemFS
		durable page.LSN
		nops    int
	)
	crashAt := 1 + rng.Intn(2600)
	fsys.SetFaultHook(func(op vfs.Op, name string) error {
		if nops++; nops == crashAt {
			durable = e.Log().FlushedLSN()
			snap = fsys.Crash(vfs.CrashOptions{Seed: int64(seed), TornWrites: true})
		}
		return nil
	})
	for i := 0; i < 500 && snap == nil; i++ {
		rel := rels[rng.Intn(len(rels))]
		blk := page.BlockNumber(rng.Intn(8))
		switch r := rng.Intn(100); {
		case r < 75:
			op := uint8(counterSet + rng.Intn(2))
			c := cell{rel, blk, 1 + rng.Intn(10)}
			v := uint64(1 + rng.Intn(1000))
			end, err := update(e, rel, blk, op, c.slot, v, uint64(i+10))
			if err != nil {
				t.Fatal(err)
			}
			hist = append(hist, histEntry{end, op, c, v})
		case r < 85:
			if err := e.Flush(e.Log().InsertLSN()); err != nil {
				t.Fatal(err)
			}
		case r < 92:
			if err := e.Checkpoint(false); err != nil {
				t.Fatal(err)
			}
		default:
			buf, err := readBlock(e, rel, blk)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Pool().FlushBuffer(buf); err != nil {
				t.Fatal(err)
			}
			buf.Release()
		}
	}
	if snap == nil {
		durable = e.Log().FlushedLSN()
		snap = fsys.Crash(vfs.CrashOptions{Seed: int64(seed), TornWrites: true})
	}

	check := func(e *Engine) int {
		t.Helper()
		got, err := diskState(e.Smgr(), rels...)
		if err != nil {
			t.Fatal(err)
		}
		n, err := matchPrefix(hist, durable, got)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	// First recovery, with a second crash at a random point during it.
	work := snap.Crash(vfs.CrashOptions{})
	var snap2 *vfs.MemFS
	crash2At, n2 := 1+rng.Intn(160), 0
	work.SetFaultHook(func(op vfs.Op, name string) error {
		if n2++; n2 == crash2At {
			snap2 = work.Crash(vfs.CrashOptions{Seed: seed + 1, TornWrites: true})
		}
		return nil
	})
	e1, err := Open(work, dataDir, opts)
	if err != nil {
		t.Fatalf("recovery: %v", err)
	}
	work.SetFaultHook(nil)
	prefix := check(e1)
	final := e1
	if snap2 != nil {
		e2, err := Open(snap2, dataDir, opts)
		if err != nil {
			t.Fatalf("recovery after crash during recovery (op %d): %v", crash2At, err)
		}
		if p := check(e2); p != prefix {
			t.Fatalf("second recovery recovered prefix %d, first %d", p, prefix)
		}
		final = e2
	}

	// Keep working on the recovered database, shut down cleanly, reopen.
	hist = hist[:prefix]
	for i := range 30 {
		c := cell{rels[i%2], page.BlockNumber(rng.Intn(10)), 1 + rng.Intn(10)}
		end, err := update(final, c.rel, c.blk, counterAdd, c.slot, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		hist = append(hist, histEntry{end, counterAdd, c, 1})
	}
	if err := final.Close(); err != nil {
		t.Fatal(err)
	}
	fs3 := work
	if final != e1 {
		fs3 = snap2
	}
	e3 := mustOpen(t, fs3.Crash(vfs.CrashOptions{TornWrites: true}), opts)
	defer e3.Close()
	if e3.Recovered() {
		t.Fatal("recovery after clean shutdown")
	}
	durable = page.LSN(^uint64(0)) // everything acknowledged before Close
	if n := check(e3); n != len(hist) {
		t.Fatalf("after clean restart: prefix %d of %d", n, len(hist))
	}
}

// TestConcurrentInsertCheckpoint runs inserters concurrently with
// checkpoints and asserts the full-page-image invariant on the resulting
// WAL: for every checkpoint with redo pointer R, the first record at or
// after R touching any page carries an image of it.
func TestConcurrentInsertCheckpoint(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 12)
	opts.WAL.SegmentSize = 64 << 20 // keep all WAL for the check
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	const nblocks = 16
	if err := e.Smgr().Create(1, smgr.MainFork); err != nil {
		t.Fatal(err)
	}
	const workers, perWorker = 8, 300
	var wg sync.WaitGroup
	var stop atomic.Bool
	errc := make(chan error, workers+2)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := range perWorker {
				blk := page.BlockNumber(rng.Intn(nblocks))
				if _, err := update(e, 1, blk, counterAdd, 1+rng.Intn(8), 1, uint64(w*perWorker+i+1)); err != nil {
					errc <- err
					return
				}
				if i%50 == 0 {
					if err := e.Flush(e.Log().InsertLSN()); err != nil {
						errc <- err
						return
					}
				}
			}
		}()
	}
	var bg sync.WaitGroup
	for range 2 {
		bg.Add(1)
		go func() {
			defer bg.Done()
			for !stop.Load() {
				if err := e.Checkpoint(false); err != nil {
					errc <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	stop.Store(true)
	bg.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	recs := readWAL(t, fsys, opts.WAL)
	var redos []page.LSN
	sum := uint64(0)
	for _, r := range recs {
		if IsCheckpoint(r.rec) {
			c, err := DecodeCheckpoint(r.rec)
			if err != nil {
				t.Fatal(err)
			}
			redos = append(redos, c.Redo)
		}
		if r.rec.RM == rmCounter {
			sum++
		}
	}
	if sum != workers*perWorker {
		t.Fatalf("%d counter records, want %d", sum, workers*perWorker)
	}
	if len(redos) < 5 {
		t.Fatalf("only %d checkpoints", len(redos))
	}
	type key struct {
		rel smgr.RelFileID
		blk page.BlockNumber
	}
	images := 0
	for _, redo := range redos {
		seen := map[key]bool{}
		for _, r := range recs {
			if r.start < redo {
				continue
			}
			for _, b := range r.rec.Blocks {
				k := key{b.Rel, b.Block}
				if !seen[k] {
					seen[k] = true
					if len(b.Image) == 0 {
						t.Fatalf("record at %d: first change of %v after redo pointer %d has no image", r.start, k, redo)
					}
					images++
				}
			}
		}
	}
	if images == 0 {
		t.Fatal("no images checked")
	}

	// And the data is all there after a crash-free reopen.
	e = mustOpen(t, fsys, opts)
	defer e.Close()
	got, err := diskState(e.Smgr(), 1)
	if err != nil {
		t.Fatal(err)
	}
	total := uint64(0)
	for _, v := range got {
		total += v
	}
	if total != workers*perWorker {
		t.Fatalf("sum of counters %d, want %d", total, workers*perWorker)
	}
	if e.RecoveredNextXID() <= workers*perWorker {
		t.Fatalf("next xid %d", e.RecoveredNextXID())
	}
}

// TestConcurrentCrash crashes in the middle of a concurrent workload and
// checks that every update durable at the crash survives.
func TestConcurrentCrash(t *testing.T) {
	for seed := range 10 {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rm := &counterRM{}
			opts := testOptions(rm, 6)
			fsys := vfs.NewMem()
			e := mustOpen(t, fsys, opts)
			e.Smgr().Create(1, smgr.MainFork)
			const workers = 4
			var (
				mu      sync.Mutex
				acked   = state{} // updates whose commit flush returned before the crash
				snap    *vfs.MemFS
				crashed atomic.Bool
			)
			var wg sync.WaitGroup
			for w := range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					rng := rand.New(rand.NewSource(int64(seed*100 + w)))
					for i := 0; i < 400 && !crashed.Load(); i++ {
						// Each worker owns slot w+1 of every block, so
						// acknowledged values are exact.
						c := cell{1, page.BlockNumber(rng.Intn(10)), w + 1}
						end, err := update(e, 1, c.blk, counterAdd, c.slot, 1, 0)
						if err == nil {
							err = e.Flush(end)
						}
						if err != nil {
							t.Error(err)
							return
						}
						mu.Lock()
						if snap == nil {
							acked.apply(counterAdd, c, 1)
						}
						mu.Unlock()
						if i%97 == 0 {
							if err := e.Checkpoint(false); err != nil {
								t.Error(err)
								return
							}
						}
					}
				}()
			}
			crashAt := int64(2000 + seed*500)
			var nops atomic.Int64
			fsys.SetFaultHook(func(op vfs.Op, name string) error {
				if nops.Add(1) == crashAt {
					mu.Lock()
					snap = fsys.Crash(vfs.CrashOptions{Seed: int64(seed), TornWrites: true})
					mu.Unlock()
					crashed.Store(true)
				}
				return nil
			})
			wg.Wait()
			mu.Lock()
			if snap == nil {
				snap = fsys.Crash(vfs.CrashOptions{Seed: int64(seed), TornWrites: true})
			}
			mu.Unlock()
			e2 := mustOpen(t, snap, opts)
			defer e2.Close()
			got, err := diskState(e2.Smgr(), 1)
			if err != nil {
				t.Fatal(err)
			}
			for c, v := range acked {
				if got[c] < v {
					t.Fatalf("%v: recovered %d < acknowledged %d", c, got[c], v)
				}
			}
		})
	}
}
