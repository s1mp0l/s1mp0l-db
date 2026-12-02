package btree

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

type xstatus int

const (
	inProgress xstatus = iota
	committed
	aborted
)

// fakeTxns models heap tuples and their inserting transactions for
// UniqueChecker: each TID belongs to a transaction that is in progress,
// committed or aborted.
type fakeTxns struct {
	mu     sync.Mutex
	owner  map[tuple.TID]uint64
	status map[uint64]xstatus
	done   map[uint64]chan struct{}
	waits  atomic.Int64
	checks atomic.Int64
}

func newFakeTxns() *fakeTxns {
	return &fakeTxns{owner: map[tuple.TID]uint64{}, status: map[uint64]xstatus{}, done: map[uint64]chan struct{}{}}
}

// begin registers transaction xid owning tid (its heap tuple).
func (f *fakeTxns) begin(xid uint64, tid tuple.TID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.owner[tid] = xid
	f.status[xid] = inProgress
	f.done[xid] = make(chan struct{})
}

func (f *fakeTxns) end(xid uint64, s xstatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[xid] = s
	close(f.done[xid])
}

func (f *fakeTxns) CheckConflict(existing tuple.TID) (ConflictResult, error) {
	f.checks.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	xid, ok := f.owner[existing]
	if !ok {
		return ConflictResult{}, fmt.Errorf("unknown TID %s", existing)
	}
	switch f.status[xid] {
	case inProgress:
		return ConflictResult{WaitXID: xid}, nil
	case committed:
		return ConflictResult{Conflict: true}, nil
	}
	return ConflictResult{Dead: true}, nil
}

func (f *fakeTxns) Wait(ctx context.Context, xid uint64) error {
	f.waits.Add(1)
	f.mu.Lock()
	ch := f.done[xid]
	f.mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestUniqueBasic(t *testing.T) {
	ix, _ := newIndex(t, NewKeyDesc(Column{Type: types.Int8}, Column{Type: types.Text}), 32)
	f := newFakeTxns()
	ctx := context.Background()
	k := []types.Datum{types.NewInt8(1), types.NewText("a")}

	f.begin(1, tid(1))
	must(t, ix.InsertUnique(ctx, k, tid(1), f))
	f.end(1, committed)
	f.begin(2, tid(2))
	err := ix.InsertUnique(ctx, k, tid(2), f)
	var uv *UniqueViolation
	if !errors.As(err, &uv) || !errors.Is(err, ErrUniqueViolation) || uv.Existing != tid(1) {
		t.Fatalf("expected violation, got %v", err)
	}
	t.Log(err)
	f.end(2, aborted)

	// A different key, and NULL keys, never conflict.
	f.begin(3, tid(3))
	must(t, ix.InsertUnique(ctx, []types.Datum{types.NewInt8(1), types.NewText("b")}, tid(3), f))
	nk := []types.Datum{types.NewInt8(1), types.NullOf(types.Text)}
	for i := 10; i < 13; i++ {
		f.begin(uint64(i), tid(i))
		must(t, ix.InsertUnique(ctx, nk, tid(i), f))
		f.end(uint64(i), committed)
	}

	// An aborted holder of the key does not conflict and is marked dead.
	k2 := []types.Datum{types.NewInt8(2), types.NewText("z")}
	f.begin(20, tid(20))
	must(t, ix.InsertUnique(ctx, k2, tid(20), f))
	f.end(20, aborted)
	f.begin(21, tid(21))
	must(t, ix.InsertUnique(ctx, k2, tid(21), f))
	st := verify(t, ix)
	if st.DeadItems != 1 || st.LeafItems != 7 {
		t.Fatalf("stats %+v", st)
	}
	// Dead entries are skipped by scans and checks.
	b := &Bound{Key: k2, Inclusive: true}
	if got := collect(t, ix, ScanOptions{Lower: b, Upper: b}); len(got) != 1 || got[0].TID != tid(21) {
		t.Fatalf("scan %v", got)
	}
	f.end(21, committed)
	n := f.checks.Load()
	f.begin(22, tid(22))
	if err := ix.InsertUnique(ctx, k2, tid(22), f); !errors.Is(err, ErrUniqueViolation) {
		t.Fatalf("expected violation, got %v", err)
	}
	if f.checks.Load() != n+1 {
		t.Fatalf("dead entry was checked")
	}
}

// TestUniqueWait checks the wait-and-retry protocol: an insert of a key
// held by a running transaction waits for it, then succeeds if it aborted
// and fails if it committed.
func TestUniqueWait(t *testing.T) {
	for _, outcome := range []xstatus{aborted, committed} {
		t.Run(map[xstatus]string{aborted: "abort", committed: "commit"}[outcome], func(t *testing.T) {
			ix, _ := newIndex(t, int8Desc(), 32)
			f := newFakeTxns()
			ctx := context.Background()
			f.begin(1, tid(1))
			must(t, ix.InsertUnique(ctx, i8(5), tid(1), f))
			f.begin(2, tid(2))
			res := make(chan error, 1)
			go func() { res <- ix.InsertUnique(ctx, i8(5), tid(2), f) }()
			for f.waits.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			// While B waits, the index is not locked: other inserts and
			// scans proceed.
			f.begin(3, tid(3))
			must(t, ix.InsertUnique(ctx, i8(6), tid(3), f))
			select {
			case err := <-res:
				t.Fatalf("insert did not wait: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			f.end(1, outcome)
			err := <-res
			if outcome == aborted && err != nil {
				t.Fatalf("after abort: %v", err)
			}
			if outcome == committed && !errors.Is(err, ErrUniqueViolation) {
				t.Fatalf("after commit: %v", err)
			}
			verify(t, ix)
		})
	}
	t.Run("cancel", func(t *testing.T) {
		ix, _ := newIndex(t, int8Desc(), 32)
		f := newFakeTxns()
		f.begin(1, tid(1))
		must(t, ix.InsertUnique(context.Background(), i8(5), tid(1), f))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		f.begin(2, tid(2))
		if err := ix.InsertUnique(ctx, i8(5), tid(2), f); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err %v", err)
		}
	})
}

// TestUniqueAcrossPages checks equal keys spread over several leaf pages:
// many aborted (dead) holders of a key with large entries, then a live one
// at the far end, must be found.
func TestUniqueAcrossPages(t *testing.T) {
	kd := NewKeyDesc(Column{Type: types.Text})
	ix, _ := newIndex(t, kd, 64)
	f := newFakeTxns()
	ctx := context.Background()
	key := []types.Datum{types.NewText(string(make([]byte, 1500)))}
	for i := 0; i < 40; i++ {
		f.begin(uint64(i+1), tid(i))
		must(t, ix.Insert(key, tid(i))) // e.g. inserted before the constraint existed
		f.end(uint64(i+1), aborted)
	}
	f.begin(100, tid(1000))
	must(t, ix.Insert(key, tid(1000)))
	f.end(100, committed)
	st := verify(t, ix)
	if st.Pages[0] < 5 {
		t.Fatalf("stats %+v", st)
	}
	f.begin(101, tid(500))
	if err := ix.InsertUnique(ctx, key, tid(500), f); !errors.Is(err, ErrUniqueViolation) {
		t.Fatalf("err %v", err)
	}
	if c := f.checks.Load(); c != 41 {
		t.Fatalf("%d checks, want 41", c)
	}
}

// TestUniqueConcurrent races many transactions inserting the same keys.
// Each transaction holds its key "in progress" for a while after the
// insert and then commits or aborts. At no time may two committed entries
// with the same key exist; every key ends with at most one committed
// entry, and the tree stays valid.
func TestUniqueConcurrent(t *testing.T) {
	workers, perWorker, nkeys := 8, 300, 150
	if testing.Short() || raceEnabled {
		perWorker = 120
	}
	ix, _ := newIndex(t, NewKeyDesc(Column{Type: types.Int8}, Column{Type: types.Text}), 128)
	f := newFakeTxns()
	pad := string(make([]byte, 300))
	var xids atomic.Uint64
	var mu sync.Mutex
	committedBy := map[int64]tuple.TID{}
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	var ok, violations atomic.Int64
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for i := range perWorker {
				k := int64(rng.Intn(nkeys))
				xid := xids.Add(1)
				tid := tid(w*perWorker + i)
				f.begin(xid, tid)
				err := ix.InsertUnique(context.Background(), []types.Datum{types.NewInt8(k), types.NewText(pad)}, tid, f)
				switch {
				case errors.Is(err, ErrUniqueViolation):
					violations.Add(1)
					f.end(xid, aborted)
					continue
				case err != nil:
					errs <- err
					return
				}
				ok.Add(1)
				if rng.Intn(2) == 0 {
					time.Sleep(time.Duration(rng.Intn(200)) * time.Microsecond)
				}
				if rng.Intn(2) == 0 {
					f.end(xid, aborted)
					continue
				}
				mu.Lock()
				if prev, dup := committedBy[k]; dup {
					mu.Unlock()
					errs <- fmt.Errorf("key %d committed twice: %s and %s", k, prev, tid)
					return
				}
				committedBy[k] = tid
				mu.Unlock()
				f.end(xid, committed)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	st := verify(t, ix)
	t.Logf("%d inserted, %d violations, %d waits, %d checks; %+v", ok.Load(), violations.Load(), f.waits.Load(), f.checks.Load(), st)
	if f.waits.Load() == 0 || violations.Load() == 0 {
		t.Fatal("protocol paths not exercised")
	}
	// Scans see one live entry per committed key.
	live := 0
	for _, e := range collect(t, ix, ScanOptions{}) {
		f.mu.Lock()
		if f.status[f.owner[e.TID]] == committed {
			live++
		}
		f.mu.Unlock()
	}
	if live != len(committedBy) {
		t.Fatalf("%d live entries, %d committed keys", live, len(committedBy))
	}
}
