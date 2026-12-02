package xlog

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/buffer"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
)

func TestSmgrCreateRecord(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 8)
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	end, err := e.CreateRelFork(7, smgr.MainFork)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateRelFork(7, smgr.MainFork); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second create: %v", err)
	}
	if err := e.Flush(end); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range readWAL(t, fsys, opts.WAL) {
		if r.rec.RM == RMSmgr {
			rel, fork, err := DecodeSmgrCreate(r.rec)
			if err != nil || rel != 7 || fork != smgr.MainFork {
				t.Fatalf("decoded rel %d fork %s: %v", rel, fork, err)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("no smgr create record")
	}
	// The file is lost: redo of the create record recreates it.
	crashed := fsys.Crash(vfs.CrashOptions{})
	if err := crashed.Remove(dataDir + "/" + BaseDir + "/7"); err != nil {
		t.Fatal(err)
	}
	e = mustOpen(t, crashed, opts)
	defer e.Close()
	if ok, err := e.Smgr().Exists(7, smgr.MainFork); err != nil || !ok {
		t.Fatalf("relation not recreated by redo: %v %v", ok, err)
	}
	if _, _, err := DecodeSmgrCreate(&wal.Record{RM: RMSmgr, Info: InfoSmgrCreate, Data: []byte{1}}); err == nil {
		t.Fatal("malformed record decoded")
	}
	if _, _, err := DecodeSmgrCreate(&wal.Record{RM: RMSmgr, Info: InfoSmgrCreate, Data: []byte{1, 0, 0, 0, 9}}); err == nil {
		t.Fatal("invalid fork decoded")
	}
	if err := NewRegistry().Register(RMSmgr, rm); err == nil {
		t.Fatal("RMSmgr registered twice")
	}
}

// initRM replays counter records whose page is (re)initialized by the
// record: counterSet on a fresh page, via InitBufferForRedo.
type initRM struct{}

const rmInit = rmCounter + 1

func (initRM) Name() string { return "init" }

func (initRM) Redo(rc *RedoContext, rec *wal.Record, start, end page.LSN) error {
	buf, action, err := rc.InitBufferForRedo(rec, 0)
	if err != nil {
		return err
	}
	if action == BlockNeedsRedo {
		if !buf.Page().IsNew() {
			buf.UnlockRelease()
			return errors.New("InitBufferForRedo returned a non-zero page")
		}
		slot, v := decodeCounter(rec.Blocks[0].Data)
		if err := applyCounter(buf.Page(), counterSet, slot, v); err != nil {
			buf.UnlockRelease()
			return err
		}
		rc.FinishRedo(buf, end)
		return nil
	}
	buf.UnlockRelease()
	return nil
}

// TestWillInit checks that WillInit blocks carry no image and that
// InitBufferForRedo rebuilds them even when the relation file is gone.
func TestWillInit(t *testing.T) {
	rm := &counterRM{}
	opts := testOptions(rm, 8)
	if err := opts.Registry.Register(rmInit, initRM{}); err != nil {
		t.Fatal(err)
	}
	fsys := vfs.NewMem()
	e := mustOpen(t, fsys, opts)
	if _, err := e.CreateRelFork(9, smgr.MainFork); err != nil {
		t.Fatal(err)
	}
	var end page.LSN
	for blk := 0; blk < 3; blk++ {
		buf, err := e.Pool().ExtendRel(9, smgr.MainFork)
		if err != nil {
			t.Fatal(err)
		}
		if err := applyCounter(buf.Page(), counterSet, 1, uint64(100+blk)); err != nil {
			t.Fatal(err)
		}
		rec := &wal.Record{RM: rmInit, Blocks: []wal.BlockRef{{Rel: 9, Fork: smgr.MainFork,
			Block: buf.Block(), Data: encodeCounter(1, uint64(100+blk)), Image: make([]byte, page.Size)}}}
		if _, err := e.Insert(rec, []*buffer.Buffer{buf}, WillInit(1)); err == nil {
			t.Fatal("WillInit with a bad index accepted")
		}
		end, err = e.Insert(rec, []*buffer.Buffer{buf}, WillInit(0), ForceFPI())
		if err != nil {
			t.Fatal(err)
		}
		MarkModified(end, buf)
		buf.UnlockRelease()
	}
	if err := e.Flush(end); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range readWAL(t, fsys, opts.WAL) {
		if r.rec.RM == rmInit {
			n++
			if len(r.rec.Blocks[0].Image) != 0 {
				t.Fatal("WillInit block carries an image")
			}
		}
	}
	if n != 3 {
		t.Fatalf("%d init records", n)
	}
	crashed := fsys.Crash(vfs.CrashOptions{TornWrites: true, Seed: 3})
	if err := crashed.Remove(dataDir + "/" + BaseDir + "/9"); err != nil {
		t.Fatal(err)
	}
	e = mustOpen(t, crashed, opts)
	defer e.Close()
	got, err := diskState(e.Smgr(), 9)
	if err != nil {
		t.Fatal(err)
	}
	if !got.equal(state{{9, 0, 1}: 100, {9, 1, 1}: 101, {9, 2, 1}: 102}) {
		t.Fatalf("got %v", got)
	}
}
