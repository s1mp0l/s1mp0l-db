package clog

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// testRM replays the status records written by these tests: XID is the
// transaction, Info the status.
type testRM struct{}

const testRMID = xlog.RMCustomFirst

func (testRM) Name() string { return "clogtest" }

func (testRM) Redo(rc *xlog.RedoContext, rec *wal.Record, start, end page.LSN) error {
	return RedoSetStatus(rc, rec, rec.XID, Status(rec.Info))
}

func options(t *testing.T, nbuffers int) xlog.Options {
	t.Helper()
	reg := xlog.NewRegistry()
	if err := RegisterRM(reg); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(testRMID, testRM{}); err != nil {
		t.Fatal(err)
	}
	return xlog.Options{Registry: reg, NBuffers: nbuffers, WAL: wal.Options{SegmentSize: 256 << 10}}
}

func setStatus(t *testing.T, c *CLOG, xid uint64, s Status) page.LSN {
	t.Helper()
	end, err := c.SetStatus(xid, s, &wal.Record{RM: testRMID, Info: uint8(s), XID: xid})
	if err != nil {
		t.Fatalf("set %d %s: %v", xid, s, err)
	}
	return end
}

func check(t *testing.T, c *CLOG, want map[uint64]Status) {
	t.Helper()
	for xid, s := range want {
		got, err := c.Status(xid)
		if err != nil {
			t.Fatalf("status %d: %v", xid, err)
		}
		if got != s {
			t.Fatalf("xid %d: status %s, want %s", xid, got, s)
		}
	}
}

// testXIDs returns xids around page and byte boundaries of the first pages.
func testXIDs(npages int) []uint64 {
	var xids []uint64
	for p := 0; p < npages; p++ {
		base := uint64(p) * XidsPerPage
		for _, d := range []uint64{0, 1, 2, 3, 4, 5, 7, 8, 1000, XidsPerPage - 5, XidsPerPage - 2, XidsPerPage - 1} {
			if base+d >= 3 {
				xids = append(xids, base+d)
			}
		}
	}
	return xids
}

func TestSetGetAcrossPagesAndEviction(t *testing.T) {
	fsys := vfs.NewMem()
	// 16 buffers, 40 commit-log pages: pages are evicted and read back.
	e, err := xlog.Open(fsys, "/db", options(t, 16))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Open(e)
	if err != nil {
		t.Fatal(err)
	}
	const npages = 40
	rng := rand.New(rand.NewSource(1))
	want := map[uint64]Status{}
	xids := testXIDs(npages)
	for _, xid := range xids {
		if err := c.Extend(xid); err != nil {
			t.Fatal(err)
		}
		if s, err := c.Status(xid); err != nil || s != InProgress {
			t.Fatalf("fresh xid %d: %s %v", xid, s, err)
		}
		switch rng.Intn(3) {
		case 0:
			want[xid] = InProgress
		case 1:
			setStatus(t, c, xid, Committed)
			want[xid] = Committed
		case 2:
			setStatus(t, c, xid, Aborted)
			want[xid] = Aborted
		}
	}
	// Bypass the cache: a fresh CLOG reads everything through the pool.
	c2, err := Open(e)
	if err != nil {
		t.Fatal(err)
	}
	check(t, c2, want)
	if e.Pool().Stats().Reads == 0 {
		t.Fatal("expected pages to be read back after eviction")
	}
	// Neighbours were not disturbed; a status cannot flip.
	if _, err := c.SetStatus(xids[0], Committed, &wal.Record{RM: testRMID, Info: uint8(Committed), XID: xids[0]}); err == nil && want[xids[0]] == Aborted {
		t.Fatal("aborted xid could be committed")
	}
	// Statuses of never-extended pages read as in progress.
	if s, err := c.Status(uint64(npages+10) * XidsPerPage); err != nil || s != InProgress {
		t.Fatalf("beyond end: %s %v", s, err)
	}

	// Clean restart.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e, err = xlog.Open(fsys, "/db", options(t, 16))
	if err != nil {
		t.Fatal(err)
	}
	c, err = Open(e)
	if err != nil {
		t.Fatal(err)
	}
	check(t, c, want)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestRedo: statuses set after the last checkpoint and never written to
// disk are recovered by redo; unflushed ones are lost.
func TestRedo(t *testing.T) {
	for seed := int64(0); seed < 8; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			fsys := vfs.NewMem()
			e, err := xlog.Open(fsys, "/db", options(t, 8))
			if err != nil {
				t.Fatal(err)
			}
			c, err := Open(e)
			if err != nil {
				t.Fatal(err)
			}
			want := map[uint64]Status{}
			xids := testXIDs(6)
			var last page.LSN
			for i, xid := range xids {
				if err := c.Extend(xid); err != nil {
					t.Fatal(err)
				}
				s := Status(1 + rng.Intn(2))
				last = setStatus(t, c, xid, s)
				want[xid] = s
				if i == len(xids)/2 {
					if err := e.Checkpoint(false); err != nil {
						t.Fatal(err)
					}
				}
				if rng.Intn(10) == 0 {
					// Write (unsynced) some pages so that torn writes
					// hit commit-log pages.
					if err := e.Pool().FlushRel(RelFileID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := e.Flush(last); err != nil {
				t.Fatal(err)
			}
			if err := e.Pool().FlushRel(RelFileID); err != nil {
				t.Fatal(err)
			}
			// One more, not flushed: must be lost (or present only if
			// the WAL happened to reach disk, which MemFS does not do
			// without a sync).
			extra := xids[len(xids)-1] + 1
			setStatus(t, c, extra, Committed)

			crashed := fsys.Crash(vfs.CrashOptions{Seed: seed, TornWrites: true})
			e2, err := xlog.Open(crashed, "/db", options(t, 8))
			if err != nil {
				t.Fatal(err)
			}
			c2, err := Open(e2)
			if err != nil {
				t.Fatal(err)
			}
			check(t, c2, want)
			if s, err := c2.Status(extra); err != nil || s != InProgress {
				t.Fatalf("unflushed status: %s %v", s, err)
			}
			// The commit log is fully usable again.
			setStatus(t, c2, extra, Aborted)
			if err := e2.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestTornPageRepairedByFPI writes a commit-log page after a checkpoint
// without syncing it, so that the crash tears it; replay must restore the
// page from the full-page image of the first change after the checkpoint.
func TestTornPageRepairedByFPI(t *testing.T) {
	torn := 0
	for seed := int64(0); seed < 20; seed++ {
		fsys := vfs.NewMem()
		e, err := xlog.Open(fsys, "/db", options(t, 8))
		if err != nil {
			t.Fatal(err)
		}
		c, err := Open(e)
		if err != nil {
			t.Fatal(err)
		}
		want := map[uint64]Status{}
		// Fill page 0 with statuses all over the page, make it durable.
		for xid := uint64(3); xid < XidsPerPage; xid += 97 {
			if err := c.Extend(xid); err != nil {
				t.Fatal(err)
			}
			setStatus(t, c, xid, Committed)
			want[xid] = Committed
		}
		if err := e.Checkpoint(false); err != nil {
			t.Fatal(err)
		}
		// Change every sector of the page after the checkpoint.
		var last page.LSN
		for xid := uint64(4); xid < XidsPerPage; xid += 97 {
			last = setStatus(t, c, xid, Aborted)
			want[xid] = Aborted
		}
		if err := e.Flush(last); err != nil {
			t.Fatal(err)
		}
		// Unsynced write of the page: torn by the crash.
		if err := e.Pool().FlushRel(RelFileID); err != nil {
			t.Fatal(err)
		}
		crashed := fsys.Crash(vfs.CrashOptions{Seed: seed, TornWrites: true})

		// Was the on-disk page actually torn? (checksum failure)
		f, err := crashed.OpenFile("/db/base/1", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		pg := make(page.Page, page.Size)
		if _, err := f.ReadAt(pg, 0); err != nil {
			t.Fatal(err)
		}
		f.Close()
		if !pg.VerifyChecksum(0) {
			torn++
		}

		e2, err := xlog.Open(crashed, "/db", options(t, 8))
		if err != nil {
			t.Fatalf("seed %d: recovery: %v", seed, err)
		}
		c2, err := Open(e2)
		if err != nil {
			t.Fatal(err)
		}
		check(t, c2, want)
		if err := e2.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if torn == 0 {
		t.Fatal("no torn commit-log page was produced; the test does not test anything")
	}
	t.Logf("%d of 20 crashes tore the commit-log page", torn)
}
