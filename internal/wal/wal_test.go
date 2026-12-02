package wal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

const dir = "/db/pg_wal"

var smallOpts = Options{SegmentSize: 16 << 10, BufferSize: 8 << 10}

// randRecord returns a random record. Sizes are skewed towards small
// records but include full-page images and records spanning several
// segments.
func randRecord(rng *rand.Rand, id int) *Record {
	rec := &Record{RM: uint8(rng.Intn(8)), Info: uint8(rng.Intn(256)), XID: uint64(id)}
	nb := rng.Intn(3)
	if rng.Intn(50) == 0 {
		nb = 5 + rng.Intn(6) // several full pages
	}
	for i := range nb {
		b := BlockRef{
			Rel:   smgr.RelFileID(rng.Uint32()),
			Fork:  smgr.Fork(rng.Intn(3)),
			Block: page.BlockNumber(rng.Uint32()),
			Data:  randBytes(rng, rng.Intn(64)),
		}
		if nb > 2 || rng.Intn(4) == 0 {
			b.Image = randBytes(rng, page.Size)
			b.Image[0] = byte(i)
		}
		rec.Blocks = append(rec.Blocks, b)
	}
	n := rng.Intn(200)
	if rng.Intn(20) == 0 {
		n = rng.Intn(3 * page.Size)
	}
	rec.Data = randBytes(rng, n)
	return rec
}

func randBytes(rng *rand.Rand, n int) []byte {
	if n == 0 {
		return nil
	}
	b := make([]byte, n)
	rng.Read(b)
	return b
}

func recEqual(a, b *Record) bool {
	if a.RM != b.RM || a.Info != b.Info || a.XID != b.XID || len(a.Blocks) != len(b.Blocks) || !bytes.Equal(a.Data, b.Data) {
		return false
	}
	for i := range a.Blocks {
		x, y := a.Blocks[i], b.Blocks[i]
		if x.Rel != y.Rel || x.Fork != y.Fork || x.Block != y.Block || !bytes.Equal(x.Image, y.Image) || !bytes.Equal(x.Data, y.Data) {
			return false
		}
	}
	return true
}

type logged struct {
	rec        *Record
	start, end page.LSN
}

func readAll(t testing.TB, fsys vfs.FS, start page.LSN, opts Options) []logged {
	t.Helper()
	r, err := NewReader(fsys, dir, start, opts)
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	defer r.Close()
	var out []logged
	for {
		rec, s, e, err := r.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("Next after %d records: %v", len(out), err)
		}
		out = append(out, logged{rec, s, e})
	}
}

func mustOpen(t testing.TB, fsys vfs.FS, opts Options) *Log {
	t.Helper()
	l, err := Open(fsys, dir, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return l
}

func mustInsert(t testing.TB, l *Log, rec *Record) logged {
	t.Helper()
	s, e, err := l.Insert(rec)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	return logged{rec, s, e}
}

// checkPrefix verifies that got is a prefix of want (records and LSNs) of
// length at least minLen.
func checkPrefix(t *testing.T, got, want []logged, minLen int, ctx string) {
	t.Helper()
	if len(got) > len(want) {
		t.Fatalf("%s: read %d records, only %d were inserted", ctx, len(got), len(want))
	}
	if len(got) < minLen {
		t.Fatalf("%s: read %d records, %d were flushed", ctx, len(got), minLen)
	}
	for i := range got {
		if got[i].start != want[i].start || got[i].end != want[i].end || !recEqual(got[i].rec, want[i].rec) {
			t.Fatalf("%s: record %d differs: got [%d,%d) want [%d,%d)", ctx, i, got[i].start, got[i].end, want[i].start, want[i].end)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	for _, opts := range []Options{smallOpts, {SegmentSize: MinSegmentSize, BufferSize: MinBufferSize}, {}} {
		t.Run(fmt.Sprintf("seg%d_buf%d", opts.SegmentSize, opts.BufferSize), func(t *testing.T) {
			fsys := vfs.NewMem()
			l := mustOpen(t, fsys, opts)
			rng := rand.New(rand.NewSource(1))
			var want []logged
			for i := range 1500 {
				w := mustInsert(t, l, randRecord(rng, i))
				if len(want) > 0 && w.start < want[len(want)-1].end {
					t.Fatalf("record %d starts at %d before previous end %d", i, w.start, want[len(want)-1].end)
				}
				want = append(want, w)
				if rng.Intn(100) == 0 {
					if err := l.Flush(w.end); err != nil {
						t.Fatal(err)
					}
				}
			}
			// A record larger than several segments and the buffer.
			big := &Record{RM: 1, Data: randBytes(rng, 5*int(max(opts.SegmentSize, 16<<10))+123)}
			if len(big.Data) < MaxRecordSize-RecordHeaderSize {
				want = append(want, mustInsert(t, l, big))
			}
			want = append(want, mustInsert(t, l, &Record{RM: 2}))
			if got := l.InsertLSN(); got != want[len(want)-1].end {
				t.Fatalf("InsertLSN = %d, want %d", got, want[len(want)-1].end)
			}
			if err := l.Close(); err != nil {
				t.Fatal(err)
			}
			got := readAll(t, fsys, page.InvalidLSN, opts)
			checkPrefix(t, got, want, len(want), "full read")

			// Start in the middle.
			mid := len(want) / 2
			checkPrefix(t, readAll(t, fsys, want[mid].start, opts), want[mid:], len(want)-mid, "mid read")

			// Reopen continues after the end; the durable state matches.
			l = mustOpen(t, fsys.Crash(vfs.CrashOptions{}), opts)
			if l.InsertLSN() != want[len(want)-1].end || l.FlushedLSN() != l.InsertLSN() {
				t.Fatalf("reopen: InsertLSN %d FlushedLSN %d, want %d", l.InsertLSN(), l.FlushedLSN(), want[len(want)-1].end)
			}
			l.Close()
		})
	}
}

func TestRecordValidation(t *testing.T) {
	l := mustOpen(t, vfs.NewMem(), smallOpts)
	defer l.Close()
	bad := []*Record{
		{Blocks: []BlockRef{{Image: make([]byte, 100)}}},
		{Blocks: []BlockRef{{Fork: 9}}},
		{Blocks: make([]BlockRef, MaxBlockRefs+1)},
		{Data: make([]byte, MaxRecordSize)},
	}
	for i, rec := range bad {
		if _, _, err := l.Insert(rec); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("record %d: err = %v, want ErrInvalidRecord", i, err)
		}
	}
	if _, _, err := l.Insert(&Record{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Flush(l.InsertLSN() + 1); !errors.Is(err, ErrFlushBeyondInsert) {
		t.Fatalf("Flush beyond insert: %v", err)
	}
}

func TestOptions(t *testing.T) {
	for _, o := range []Options{{SegmentSize: 3000}, {SegmentSize: 5000}, {BufferSize: 100}, {SegmentSize: 2 * MaxSegmentSize}} {
		if _, err := Open(vfs.NewMem(), dir, o); err == nil {
			t.Errorf("Open(%+v) succeeded", o)
		}
	}
	// Reopening with a different segment size is detected.
	fsys := vfs.NewMem()
	l := mustOpen(t, fsys, smallOpts)
	mustInsert(t, l, &Record{Data: []byte("x")})
	l.Close()
	if _, err := Open(fsys, dir, Options{SegmentSize: 32 << 10}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open with other segment size: %v", err)
	}
}

func TestEmptyLog(t *testing.T) {
	fsys := vfs.NewMem()
	l := mustOpen(t, fsys, smallOpts)
	if l.InsertLSN() != 0 || l.FlushedLSN() != 0 {
		t.Fatal("new log not at 0")
	}
	if err := l.Flush(0); err != nil {
		t.Fatal(err)
	}
	l.Close()
	if got := readAll(t, fsys, page.InvalidLSN, smallOpts); len(got) != 0 {
		t.Fatalf("read %d records from empty log", len(got))
	}
	// The directory itself was made durable.
	if ok, _ := fsys.Crash(vfs.CrashOptions{}).Exists(dir); !ok {
		t.Fatal("WAL directory not durable")
	}
	// First record lands right after the first segment header.
	l = mustOpen(t, fsys, smallOpts)
	w := mustInsert(t, l, &Record{})
	if w.start != SegmentHeaderSize || w.end != SegmentHeaderSize+RecordHeaderSize {
		t.Fatalf("first record at [%d,%d)", w.start, w.end)
	}
	l.Close()
}

// TestFlushCrash: everything flushed survives a crash; what is read back is
// always a valid prefix of what was inserted.
func TestFlushCrash(t *testing.T) {
	for seed := range int64(60) {
		rng := rand.New(rand.NewSource(seed))
		fsys := vfs.NewMem()
		l := mustOpen(t, fsys, smallOpts)
		var want []logged
		flushedN := 0
		n := 50 + rng.Intn(300)
		for i := range n {
			want = append(want, mustInsert(t, l, randRecord(rng, i)))
			if rng.Intn(30) == 0 {
				if err := l.Flush(want[len(want)-1].end); err != nil {
					t.Fatal(err)
				}
				flushedN = len(want)
			}
		}
		if flushedN > 0 && l.FlushedLSN() < want[flushedN-1].end {
			t.Fatal("FlushedLSN behind")
		}
		crashed := fsys.Crash(vfs.CrashOptions{Seed: seed, TornWrites: seed%4 != 0})
		got := readAll(t, crashed, page.InvalidLSN, smallOpts)
		checkPrefix(t, got, want, flushedN, fmt.Sprintf("seed %d", seed))
	}
}

// TestReopenAfterCrash runs several crash/reopen cycles. In every cycle a
// lot of unflushed WAL is written out (small buffer), so torn and intact
// stale records lie beyond the end; after reopening, new records overwrite
// that region and a later crash must never resurrect stale records.
func TestReopenAfterCrash(t *testing.T) {
	for seed := range int64(40) {
		rng := rand.New(rand.NewSource(seed))
		fixed := seed%2 == 0 // equal-sized records make stale records line up exactly
		mk := func(id int) *Record {
			if fixed {
				return &Record{RM: 1, XID: uint64(id), Data: randBytes(rng, 300)}
			}
			return randRecord(rng, id)
		}
		opts := smallOpts
		fsys := vfs.NewMem()
		var durable []logged // records known to be in the log
		id := 0
		for cycle := range 5 {
			l := mustOpen(t, fsys, opts)
			ctx := fmt.Sprintf("seed %d cycle %d", seed, cycle)
			if want := page.InvalidLSN; len(durable) > 0 {
				want = durable[len(durable)-1].end
				if l.InsertLSN() != want {
					t.Fatalf("%s: reopened at %d, want %d", ctx, l.InsertLSN(), want)
				}
			}
			all := append([]logged(nil), durable...)
			flushedN := len(all)
			n := 5 + rng.Intn(20)
			if cycle == 0 {
				n = 200 + rng.Intn(200) // long first log, short later ones
			}
			for range n {
				all = append(all, mustInsert(t, l, mk(id)))
				id++
				if rng.Intn(15) == 0 {
					if err := l.Flush(l.InsertLSN()); err != nil {
						t.Fatal(err)
					}
					flushedN = len(all)
				}
			}
			fsys = fsys.Crash(vfs.CrashOptions{Seed: seed*100 + int64(cycle), TornWrites: true})
			got := readAll(t, fsys, page.InvalidLSN, opts)
			checkPrefix(t, got, all, flushedN, ctx)
			durable = got
		}
		// Final open and read must agree.
		l := mustOpen(t, fsys, opts)
		l.Close()
		checkPrefix(t, readAll(t, fsys, page.InvalidLSN, opts), durable, len(durable), fmt.Sprintf("seed %d final", seed))
	}
}

// TestOpenAtCheckpoint opens from a mid-log position (as recovery does from
// a checkpoint redo pointer) and checks that the end found matches a full
// scan, then appends and reads across.
func TestOpenAtCheckpoint(t *testing.T) {
	fsys := vfs.NewMem()
	l := mustOpen(t, fsys, smallOpts)
	rng := rand.New(rand.NewSource(7))
	var want []logged
	for i := range 400 {
		want = append(want, mustInsert(t, l, randRecord(rng, i)))
	}
	if err := l.Flush(want[300].end); err != nil {
		t.Fatal(err)
	}
	fsys = fsys.Crash(vfs.CrashOptions{Seed: 3, TornWrites: true})
	full := readAll(t, fsys, page.InvalidLSN, smallOpts)
	checkPrefix(t, full, want, 301, "full")

	// Opening at a record start with no valid record there is an error.
	if _, err := OpenAt(fsys, dir, want[len(full)-1].end+7, smallOpts); err == nil {
		t.Fatal("OpenAt past the end succeeded")
	}
	l, err := OpenAt(fsys, dir, want[250].start, smallOpts)
	if err != nil {
		t.Fatal(err)
	}
	if l.InsertLSN() != full[len(full)-1].end {
		t.Fatalf("OpenAt end %d, full scan end %d", l.InsertLSN(), full[len(full)-1].end)
	}
	extra := mustInsert(t, l, &Record{RM: 9, Data: []byte("after")})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	got := readAll(t, fsys, page.InvalidLSN, smallOpts)
	checkPrefix(t, got, append(full, extra), len(full)+1, "after OpenAt")
}

func TestCorruptionEndsLog(t *testing.T) {
	fsys := vfs.NewMem()
	l := mustOpen(t, fsys, smallOpts)
	var want []logged
	for i := range 20 {
		want = append(want, mustInsert(t, l, &Record{XID: uint64(i), Data: bytes.Repeat([]byte{byte(i)}, 100)}))
	}
	l.Close()
	// Flip a byte inside record 10's data.
	f, err := fsys.OpenFile(dir+"/"+segName(0), 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte{0xFF}, int64(want[10].start)+RecordHeaderSize+5)
	f.Close()
	got := readAll(t, fsys, page.InvalidLSN, smallOpts)
	checkPrefix(t, got, want, 10, "corrupt")
	if len(got) != 10 {
		t.Fatalf("read %d records past corruption", len(got))
	}
}

func TestConcurrentGroupCommit(t *testing.T) {
	fsys := vfs.NewMem()
	var syncs atomic.Int64
	l := mustOpen(t, fsys, Options{SegmentSize: 64 << 10, BufferSize: 32 << 10})
	fsys.SetFaultHook(func(op vfs.Op, name string) error {
		if op == vfs.OpSync {
			syncs.Add(1)
			time.Sleep(200 * time.Microsecond) // disk latency makes groups form
		}
		return nil
	})
	const workers, perWorker = 16, 150
	var flushes atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := range perWorker {
				rec := &Record{RM: uint8(w), XID: uint64(w)<<32 | uint64(i), Data: randBytes(rng, rng.Intn(500))}
				_, end, err := l.Insert(rec)
				if err != nil {
					t.Error(err)
					return
				}
				if i%2 == 0 {
					if err := l.Flush(end); err != nil {
						t.Error(err)
						return
					}
					flushes.Add(1)
					if l.FlushedLSN() < end {
						t.Error("FlushedLSN < flushed end")
					}
				}
			}
		}()
	}
	wg.Wait()
	fsys.SetFaultHook(nil)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d flush calls, %d fsyncs", flushes.Load(), syncs.Load())
	if syncs.Load() >= flushes.Load() {
		t.Fatalf("no group commit: %d fsyncs for %d flushes", syncs.Load(), flushes.Load())
	}
	got := readAll(t, fsys, page.InvalidLSN, Options{SegmentSize: 64 << 10})
	if len(got) != workers*perWorker {
		t.Fatalf("read %d records, want %d", len(got), workers*perWorker)
	}
	next := make([]uint64, workers)
	for _, g := range got {
		w, i := g.rec.XID>>32, g.rec.XID&0xFFFFFFFF
		if g.rec.RM != uint8(w) || i != next[w] {
			t.Fatalf("worker %d: record %d out of order (want %d)", w, i, next[w])
		}
		next[w]++
	}
}

func TestFsyncFailureIsFatal(t *testing.T) {
	fsys := vfs.NewMem()
	l := mustOpen(t, fsys, smallOpts)
	w := mustInsert(t, l, &Record{Data: []byte("ok")})
	if err := l.Flush(w.end); err != nil {
		t.Fatal(err)
	}
	fsys.SetFaultHook(vfs.FailAfter(0, vfs.OpSync))
	w = mustInsert(t, l, &Record{Data: []byte("lost")})
	err := l.Flush(w.end)
	if !errors.Is(err, ErrFailed) || !errors.Is(err, vfs.ErrInjected) {
		t.Fatalf("Flush: %v", err)
	}
	fsys.SetFaultHook(nil) // even if the disk "recovers", the log stays failed
	if _, _, err := l.Insert(&Record{}); !errors.Is(err, ErrFailed) {
		t.Fatalf("Insert after failure: %v", err)
	}
	if err := l.Flush(w.end); !errors.Is(err, ErrFailed) {
		t.Fatalf("Flush after failure: %v", err)
	}
	if err := l.RemoveBefore(w.end); !errors.Is(err, ErrFailed) {
		t.Fatalf("RemoveBefore after failure: %v", err)
	}
	if l.FlushedLSN() >= w.end {
		t.Fatal("FlushedLSN advanced past failed fsync")
	}
	if err := l.Close(); !errors.Is(err, ErrFailed) {
		t.Fatalf("Close: %v", err)
	}
	if _, _, err := l.Insert(&Record{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Insert after Close: %v", err)
	}
}

func TestWriteFailureIsFatal(t *testing.T) {
	fsys := vfs.NewMem()
	l := mustOpen(t, fsys, Options{SegmentSize: 16 << 10, BufferSize: MinBufferSize})
	fsys.SetFaultHook(vfs.FailAfter(0, vfs.OpWrite))
	var err error
	for i := 0; i < 100 && err == nil; i++ {
		_, _, err = l.Insert(&Record{Data: make([]byte, 1000)}) // overflows the buffer
	}
	if !errors.Is(err, ErrFailed) {
		t.Fatalf("Insert with failing writes: %v", err)
	}
	if err := l.Flush(l.InsertLSN()); !errors.Is(err, ErrFailed) {
		t.Fatalf("Flush: %v", err)
	}
}

func TestRemoveBefore(t *testing.T) {
	fsys := vfs.NewMem()
	opts := Options{SegmentSize: MinSegmentSize, BufferSize: MinBufferSize}
	l := mustOpen(t, fsys, opts)
	rng := rand.New(rand.NewSource(5))
	var want []logged
	for i := range 300 {
		want = append(want, mustInsert(t, l, randRecord(rng, i)))
	}
	ckpt := want[200]
	// Nothing flushed yet: nothing may be removed.
	if err := l.RemoveBefore(ckpt.start); err != nil {
		t.Fatal(err)
	}
	if segs, _ := listSegments(fsys, dir); segs[0] != 0 {
		t.Fatal("removed unflushed segments")
	}
	if err := l.Flush(l.InsertLSN()); err != nil {
		t.Fatal(err)
	}
	if err := l.RemoveBefore(ckpt.start); err != nil {
		t.Fatal(err)
	}
	segs, _ := listSegments(fsys, dir)
	if want := uint64(int64(ckpt.start) / opts.SegmentSize); segs[0] != want {
		t.Fatalf("oldest segment %d, want %d", segs[0], want)
	}
	// Removal is durable, and both Open (from the oldest segment, which may
	// begin with a continuation) and a reader from the checkpoint work.
	crashed := fsys.Crash(vfs.CrashOptions{})
	if s2, _ := listSegments(crashed, dir); len(s2) != len(segs) {
		t.Fatal("removal not durable")
	}
	checkPrefix(t, readAll(t, crashed, ckpt.start, opts), want[200:], 100, "from checkpoint")
	got := readAll(t, crashed, page.InvalidLSN, opts)
	if len(got) == 0 || got[len(got)-1].end != want[len(want)-1].end || got[0].start > ckpt.start {
		t.Fatalf("read from oldest segment: %d records", len(got))
	}
	l2 := mustOpen(t, crashed, opts)
	if l2.InsertLSN() != want[len(want)-1].end {
		t.Fatalf("Open after RemoveBefore: end %d want %d", l2.InsertLSN(), want[len(want)-1].end)
	}
	l2.Close()

	// Removing everything keeps the segment holding the flushed end.
	if err := l.RemoveBefore(l.InsertLSN() + 10*page.LSN(opts.SegmentSize)); err != nil {
		t.Fatal(err)
	}
	segs, _ = listSegments(fsys, dir)
	if last := uint64((int64(l.FlushedLSN()) - 1) / opts.SegmentSize); len(segs) != 1 || segs[0] != last {
		t.Fatalf("segments %v, want [%d]", segs, last)
	}
	w := mustInsert(t, l, &Record{Data: []byte("tail")})
	l.Close()
	l = mustOpen(t, fsys, opts)
	if l.InsertLSN() != w.end {
		t.Fatalf("reopen end %d want %d", l.InsertLSN(), w.end)
	}
	l.Close()
}

// TestStaleSegmentIgnored: a leftover segment file from an older log (wrong
// segment number in its header) after the end is not read.
func TestStaleSegmentIgnored(t *testing.T) {
	fsys := vfs.NewMem()
	opts := Options{SegmentSize: MinSegmentSize, BufferSize: MinBufferSize}
	l := mustOpen(t, fsys, opts)
	var want []logged
	for want == nil || want[len(want)-1].end < 3*page.LSN(opts.SegmentSize) {
		want = append(want, mustInsert(t, l, &Record{Data: make([]byte, 700)}))
	}
	l.Close()
	// Rename segment 1 to 9 and segment 2 to 1: segment 1 now holds a
	// header claiming number 2.
	if err := fsys.Rename(dir+"/"+segName(1), dir+"/"+segName(9)); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Rename(dir+"/"+segName(2), dir+"/"+segName(1)); err != nil {
		t.Fatal(err)
	}
	got := readAll(t, fsys, page.InvalidLSN, opts)
	checkPrefix(t, got, want, 0, "stale")
	if len(got) == 0 || got[len(got)-1].end > page.LSN(opts.SegmentSize) {
		t.Fatalf("read into stale segment: %d records", len(got))
	}
	l = mustOpen(t, fsys, opts)
	defer l.Close()
	if l.InsertLSN() != got[len(got)-1].end {
		t.Fatal("Open end mismatch")
	}
	if segs, _ := listSegments(fsys, dir); len(segs) != 1 {
		t.Fatalf("stale segments not removed: %v", segs)
	}
}

func BenchmarkInsert(b *testing.B) {
	for _, size := range []int{100, page.Size + 200} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			l := mustOpen(b, vfs.NewMem(), Options{})
			defer l.Close()
			rec := &Record{RM: 1, Data: make([]byte, size)}
			var n atomic.Int64
			b.SetBytes(int64(size + RecordHeaderSize))
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, _, err := l.Insert(rec); err != nil {
						b.Error(err)
						return
					}
					// Bound the memory held by the in-memory FS.
					if n.Add(1)%8192 == 0 {
						if err := l.Flush(l.InsertLSN()); err != nil {
							b.Error(err)
							return
						}
						l.RemoveBefore(l.FlushedLSN())
					}
				}
			})
		})
	}
}

func BenchmarkInsertFlush(b *testing.B) {
	for _, par := range []int{1, 16} {
		b.Run(fmt.Sprintf("par%d", par), func(b *testing.B) {
			fsys := vfs.NewMem()
			l := mustOpen(b, fsys, Options{SegmentSize: 16 << 20})
			defer l.Close()
			var syncs atomic.Int64
			fsys.SetFaultHook(func(op vfs.Op, name string) error {
				if op == vfs.OpSync {
					syncs.Add(1)
					time.Sleep(50 * time.Microsecond) // simulated fsync latency
				}
				return nil
			})
			rec := &Record{RM: 1, Data: make([]byte, 100)}
			b.SetParallelism(par)
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					_, end, err := l.Insert(rec)
					if err == nil {
						err = l.Flush(end)
					}
					if err != nil {
						b.Error(err)
						return
					}
				}
			})
			b.ReportMetric(float64(syncs.Load())/float64(b.N), "fsyncs/op")
		})
	}
}
