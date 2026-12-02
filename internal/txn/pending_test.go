package txn

import (
	"slices"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
)

func TestXactDataRoundTrip(t *testing.T) {
	for _, rels := range [][]smgr.RelFileID{nil, {16384}, {1, 2, 99999}} {
		ts, got, err := DecodeXactData(EncodeXactData(42, rels))
		must(t, err)
		if ts != 42 || !slices.Equal(got, rels) {
			t.Fatalf("%v: got %d %v", rels, ts, got)
		}
	}
	for _, bad := range [][]byte{nil, make([]byte, 7), make([]byte, 10), append(EncodeXactData(1, []smgr.RelFileID{5}), 0)} {
		if _, _, err := DecodeXactData(bad); err == nil {
			t.Fatalf("%x: no error", bad)
		}
	}
}

func relExists(t testing.TB, m *Manager, rel smgr.RelFileID) bool {
	t.Helper()
	ok, err := m.Engine().Smgr().Exists(rel, smgr.MainFork)
	must(t, err)
	return ok
}

// TestPendingDropsAtRuntime: DropRelOnCommit unlinks at commit only,
// DropRelOnAbort at abort only; OnEnd callbacks see the outcome.
func TestPendingDropsAtRuntime(t *testing.T) {
	m := openMem(t, vfs.NewMem(), 16)
	defer m.Close()
	a, b := relID, relID+1
	_, err := heap.CreateLogged(m.Engine(), a, desc)
	must(t, err)
	_, err = heap.CreateLogged(m.Engine(), b, desc)
	must(t, err)

	var outcomes []bool
	tx := begin(t, m, ReadCommitted)
	tx.DropRelOnCommit(a)
	tx.DropRelOnAbort(b)
	tx.OnEnd(func(c bool) { outcomes = append(outcomes, c) })
	must(t, tx.Abort())
	if !relExists(t, m, a) || relExists(t, m, b) {
		t.Fatal("abort dropped the wrong relation")
	}
	tx = begin(t, m, ReadCommitted) // no XID: Commit assigns one to log the drop
	tx.DropRelOnCommit(a)
	tx.OnEnd(func(c bool) { outcomes = append(outcomes, c) })
	must(t, tx.Commit())
	if tx.XID() == InvalidXID || relExists(t, m, a) {
		t.Fatal("commit did not drop the relation")
	}
	if !slices.Equal(outcomes, []bool{false, true}) {
		t.Fatalf("outcomes %v", outcomes)
	}
}

// TestPendingDropsRedo: the relation lists of commit and abort records
// are replayed — a file whose runtime unlink failed (or never happened) is
// unlinked by recovery, and WAL records touching it before the drop
// replay without "missing page" errors.
func TestPendingDropsRedo(t *testing.T) {
	fsys := vfs.NewMem()
	m := openMem(t, fsys, 16)
	committedDrop, abortedCreate := relID, relID+1
	r1, err := heap.CreateLogged(m.Engine(), committedDrop, desc)
	must(t, err)
	must(t, m.Engine().Checkpoint(false))

	tx := begin(t, m, ReadCommitted)
	xid, err := tx.AssignXID()
	must(t, err)
	for i := range 200 {
		_, err := r1.Insert(row(int64(i), 0), xid, 0)
		must(t, err)
	}
	r2, err := heap.CreateLogged(m.Engine(), abortedCreate, desc)
	must(t, err)
	tx.DropRelOnAbort(abortedCreate)
	_, err = r2.Insert(row(1, 1), xid, 0)
	must(t, err)
	tx2 := begin(t, m, ReadCommitted)
	tx2.DropRelOnCommit(committedDrop)

	// Runtime unlinks fail; the records still carry the relations.
	fsys.SetFaultHook(vfs.FailAfter(0, vfs.OpRemove))
	must(t, tx.Abort())
	must(t, tx2.Commit()) // flushes the abort record too
	fsys.SetFaultHook(nil)
	if !relExists(t, m, committedDrop) || !relExists(t, m, abortedCreate) {
		t.Fatal("files vanished although unlink failed")
	}

	m2 := openMem(t, fsys.Crash(vfs.CrashOptions{Seed: 7, TornWrites: true}), 16)
	defer m2.Close()
	if relExists(t, m2, committedDrop) || relExists(t, m2, abortedCreate) {
		t.Fatal("recovery did not drop the relations of the commit/abort records")
	}
}
