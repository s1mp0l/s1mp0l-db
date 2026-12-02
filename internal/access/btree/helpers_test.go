package btree

import (
	"fmt"
	"io"
	"math/rand"
	"slices"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

const (
	testDir = "/db"
	testRel = smgr.RelFileID(20000)
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func engineOptions(t testing.TB, nbuf int) xlog.Options {
	t.Helper()
	reg := xlog.NewRegistry()
	must(t, RegisterRM(reg))
	return xlog.Options{
		Registry: reg,
		NBuffers: nbuf,
		WAL:      wal.Options{SegmentSize: 256 << 10, BufferSize: 64 << 10},
	}
}

func openEngine(t testing.TB, fsys vfs.FS, nbuf int) *xlog.Engine {
	t.Helper()
	e, err := xlog.Open(fsys, testDir, engineOptions(t, nbuf))
	must(t, err)
	return e
}

// newIndex creates an index on a fresh MemFS engine.
func newIndex(t testing.TB, kd *KeyDesc, nbuf int) (*Index, *xlog.Engine) {
	t.Helper()
	e := openEngine(t, vfs.NewMem(), nbuf)
	t.Cleanup(func() { _ = e.Close() })
	ix, err := Create(e, testRel, kd)
	must(t, err)
	return ix, e
}

func tid(n int) tuple.TID {
	return tuple.TID{Block: page.BlockNumber(n / 100), Offset: page.OffsetNumber(n%100 + 1)}
}

func int8Desc() *KeyDesc { return NewKeyDesc(Column{Type: types.Int8}) }

func i8(v int64) []types.Datum { return []types.Datum{types.NewInt8(v)} }

// collect runs a scan to the end.
func collect(t testing.TB, ix *Index, opts ScanOptions) []Entry {
	t.Helper()
	s, err := ix.Scan(opts)
	must(t, err)
	defer s.Close()
	var out []Entry
	for {
		e, err := s.Next()
		if err == io.EOF {
			return out
		}
		must(t, err)
		out = append(out, e)
	}
}

func verify(t testing.TB, ix *Index) *Stats {
	t.Helper()
	st, err := ix.Verify()
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	return st
}

// sortEntries sorts model entries in index order.
func sortEntries(kd *KeyDesc, es []Entry) {
	slices.SortFunc(es, func(a, b Entry) int {
		if c := kd.compareDatums(a.Key, b.Key); c != 0 {
			return c
		}
		return a.TID.Compare(b.TID)
	})
}

func entriesEqual(kd *KeyDesc, a, b []Entry) error {
	if len(a) != len(b) {
		return fmt.Errorf("got %d entries, want %d", len(a), len(b))
	}
	for i := range a {
		if a[i].TID != b[i].TID || kd.compareDatums(a[i].Key, b[i].Key) != 0 {
			return fmt.Errorf("entry %d: got %v %s, want %v %s", i, a[i].Key, a[i].TID, b[i].Key, b[i].TID)
		}
	}
	return nil
}

func randText(rng *rand.Rand, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a' + byte(rng.Intn(26))
	}
	return string(b)
}
