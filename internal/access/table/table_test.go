package table

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// The tests simulate sessions with goroutines and mirror the isolation
// behaviour PostgreSQL documents (chapter "Transaction Isolation").

const relID = smgr.RelFileID(16384)

var desc = tuple.NewDesc(
	tuple.Attribute{Name: "id", Type: types.Int8, Typmod: -1},
	tuple.Attribute{Name: "val", Type: types.Int8, Typmod: -1},
)

var ctx = context.Background()

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type env struct {
	m     *txn.Manager
	locks *lock.Manager
	tbl   *Table
}

func newEnv(t testing.TB) *env {
	t.Helper()
	locks := lock.NewManager(lock.Options{DeadlockTimeout: 20 * time.Millisecond})
	m, err := txn.Open(vfs.NewMem(), "/db", txn.Options{
		Engine: xlog.Options{NBuffers: 128, WAL: wal.Options{SegmentSize: 1 << 20}},
		Locks:  locks,
	})
	must(t, err)
	t.Cleanup(func() { _ = m.Close() })
	rel, err := heap.CreateLogged(m.Engine(), relID, desc)
	must(t, err)
	return &env{m: m, locks: locks, tbl: New(m, rel, 1, uint32(relID))}
}

func row(id, val int64) []types.Datum { return []types.Datum{types.NewInt8(id), types.NewInt8(val)} }

func idIs(id int64) Pred {
	return func(r Row) (bool, error) { return r.Values[0].Int8() == id, nil }
}

func addVal(d int64) func(Row) ([]types.Datum, error) {
	return func(r Row) ([]types.Datum, error) { return row(r.Values[0].Int8(), r.Values[1].Int8()+d), nil }
}

func setVal(v int64) func(Row) ([]types.Datum, error) {
	return func(r Row) ([]types.Datum, error) { return row(r.Values[0].Int8(), v), nil }
}

func (e *env) begin(t testing.TB, iso txn.IsolationLevel) *txn.Txn {
	t.Helper()
	tx, err := e.m.Begin(iso)
	must(t, err)
	return tx
}

// setup commits rows id -> val, inserted in ascending id order so the
// physical (scan) order is deterministic rather than Go's randomized map
// iteration order.
func (e *env) setup(t testing.TB, vals map[int64]int64) {
	t.Helper()
	tx := e.begin(t, txn.ReadCommitted)
	for _, id := range slices.Sorted(maps.Keys(vals)) {
		_, err := e.tbl.Insert(ctx, tx, row(id, vals[id]))
		must(t, err)
	}
	must(t, tx.Commit())
}

// read returns id -> val of the rows tx sees in a new statement.
func (e *env) read(t testing.TB, tx *txn.Txn) map[int64]int64 {
	t.Helper()
	rows, err := e.tbl.SelectWhere(ctx, tx, nil, false, WaitBlock)
	must(t, err)
	out := map[int64]int64{}
	for _, r := range rows {
		id := r.Values[0].Int8()
		if _, dup := out[id]; dup {
			t.Fatalf("row %d seen twice", id)
		}
		out[id] = r.Values[1].Int8()
	}
	return out
}

// committedRead reads with a fresh transaction.
func (e *env) committedRead(t testing.TB) map[int64]int64 {
	t.Helper()
	tx := e.begin(t, txn.ReadCommitted)
	defer tx.Commit()
	return e.read(t, tx)
}

// update runs UPDATE SET val = val + d WHERE id = id.
func (e *env) update(tx *txn.Txn, id, d int64) (int, error) {
	return e.tbl.UpdateWhere(ctx, tx, idIs(id), addVal(d))
}

// async runs f in a goroutine (another session).
func async[T any](f func() (T, error)) chan result[T] {
	ch := make(chan result[T], 1)
	go func() {
		v, err := f()
		ch <- result[T]{v, err}
	}()
	return ch
}

type result[T any] struct {
	v   T
	err error
}

// waitBlocked waits until tx is waiting for a lock.
func (e *env) waitBlocked(t testing.TB, tx *txn.Txn) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for len(e.locks.WaitsFor(tx.Owner())) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("transaction did not block")
		}
		time.Sleep(time.Millisecond)
	}
}

func get[T any](t testing.TB, ch chan result[T]) result[T] {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(30 * time.Second):
		t.Fatal("session did not finish")
	}
	panic("unreachable")
}

func notDone[T any](t testing.TB, ch chan result[T]) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("session finished while it should block: %v %v", r.v, r.err)
	case <-time.After(30 * time.Millisecond):
	}
}

func wantCode(t testing.TB, err error, code errs.Code) {
	t.Helper()
	if errs.CodeOf(err) != code {
		t.Fatalf("got error %v (code %q), want SQLSTATE %s", err, errs.CodeOf(err), code)
	}
}

func eqMap(a, b map[int64]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

var levels = []txn.IsolationLevel{txn.ReadCommitted, txn.RepeatableRead, txn.Serializable}

// TestDirtyRead: uncommitted changes (insert, update, delete) are never
// visible to others, at any level (PostgreSQL has no READ UNCOMMITTED).
func TestDirtyRead(t *testing.T) {
	for _, iso := range levels {
		t.Run(iso.String(), func(t *testing.T) {
			e := newEnv(t)
			e.setup(t, map[int64]int64{1: 10, 2: 20})
			w := e.begin(t, txn.ReadCommitted)
			_, err := e.update(w, 1, 5)
			must(t, err)
			_, err = e.tbl.DeleteWhere(ctx, w, idIs(2))
			must(t, err)
			must(t, e.tbl.InsertRows(ctx, w, row(3, 30)))
			if got := e.read(t, w); !eqMap(got, map[int64]int64{1: 15, 3: 30}) {
				t.Fatalf("writer sees %v", got)
			}
			r := e.begin(t, iso)
			if got := e.read(t, r); !eqMap(got, map[int64]int64{1: 10, 2: 20}) {
				t.Fatalf("dirty read: %v", got)
			}
			must(t, w.Abort())
			if got := e.read(t, r); !eqMap(got, map[int64]int64{1: 10, 2: 20}) {
				t.Fatalf("after abort: %v", got)
			}
			must(t, r.Commit())
		})
	}
}

// TestNonRepeatableRead: Read Committed sees a concurrently committed
// update in its next statement; Repeatable Read does not.
func TestNonRepeatableRead(t *testing.T) {
	for _, iso := range levels {
		t.Run(iso.String(), func(t *testing.T) {
			e := newEnv(t)
			e.setup(t, map[int64]int64{1: 10})
			r := e.begin(t, iso)
			if got := e.read(t, r)[1]; got != 10 {
				t.Fatalf("first read %d", got)
			}
			w := e.begin(t, txn.ReadCommitted)
			_, err := e.update(w, 1, 1)
			must(t, err)
			must(t, w.Commit())
			want := int64(10)
			if iso == txn.ReadCommitted {
				want = 11
			}
			if got := e.read(t, r)[1]; got != want {
				t.Fatalf("second read %d, want %d", got, want)
			}
			must(t, r.Commit())
		})
	}
}

// TestPhantom: a concurrently committed insert (and delete) appears in Read
// Committed's next statement, not in Repeatable Read.
func TestPhantom(t *testing.T) {
	for _, iso := range levels {
		t.Run(iso.String(), func(t *testing.T) {
			e := newEnv(t)
			e.setup(t, map[int64]int64{1: 10, 2: 20})
			r := e.begin(t, iso)
			if n := len(e.read(t, r)); n != 2 {
				t.Fatalf("first count %d", n)
			}
			w := e.begin(t, txn.ReadCommitted)
			must(t, e.tbl.InsertRows(ctx, w, row(3, 30), row(4, 40)))
			_, err := e.tbl.DeleteWhere(ctx, w, idIs(1))
			must(t, err)
			must(t, w.Commit())
			want := map[int64]int64{1: 10, 2: 20}
			if iso == txn.ReadCommitted {
				want = map[int64]int64{2: 20, 3: 30, 4: 40}
			}
			if got := e.read(t, r); !eqMap(got, want) {
				t.Fatalf("second read %v, want %v", got, want)
			}
			must(t, r.Commit())
		})
	}
}

// TestLostUpdate: two concurrent UPDATE x = x + 1. The second updater
// blocks on the first. If the first commits, Read Committed applies the
// second increment on top of the new version (no lost update) and
// Repeatable Read fails with 40001; if the first aborts, the second
// proceeds on the original version at every level.
func TestLostUpdate(t *testing.T) {
	for _, iso := range levels {
		for _, commitFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/commit=%v", iso, commitFirst), func(t *testing.T) {
				e := newEnv(t)
				e.setup(t, map[int64]int64{1: 100})
				t1 := e.begin(t, iso)
				t2 := e.begin(t, iso)
				// Both read first (RR: snapshots taken before either write).
				if e.read(t, t1)[1] != 100 || e.read(t, t2)[1] != 100 {
					t.Fatal("initial read")
				}
				n, err := e.update(t1, 1, 1)
				must(t, err)
				if n != 1 {
					t.Fatalf("t1 updated %d rows", n)
				}
				ch := async(func() (int, error) { return e.update(t2, 1, 1) })
				e.waitBlocked(t, t2)
				notDone(t, ch)
				if commitFirst {
					must(t, t1.Commit())
				} else {
					must(t, t1.Abort())
				}
				res := get(t, ch)
				switch {
				case commitFirst && iso != txn.ReadCommitted:
					wantCode(t, res.err, errs.SerializationFailure)
					if t2.State() != txn.InError {
						t.Fatalf("t2 state %s", t2.State())
					}
					must(t, t2.Abort())
					if got := e.committedRead(t)[1]; got != 101 {
						t.Fatalf("final %d, want 101", got)
					}
				default:
					must(t, res.err)
					if res.v != 1 {
						t.Fatalf("t2 updated %d rows", res.v)
					}
					must(t, t2.Commit())
					want := int64(101)
					if commitFirst {
						want = 102
					}
					if got := e.committedRead(t)[1]; got != want {
						t.Fatalf("final %d, want %d", got, want)
					}
				}
			})
		}
	}
}

// TestConcurrentIncrements: many sessions increment one counter; Read
// Committed never loses an increment, Repeatable Read does not either when
// retrying on serialization failures.
func TestConcurrentIncrements(t *testing.T) {
	for _, iso := range levels {
		t.Run(iso.String(), func(t *testing.T) {
			e := newEnv(t)
			e.setup(t, map[int64]int64{1: 0})
			const sessions, each = 6, 25
			errc := make(chan error, sessions)
			var failures [sessions]int
			for s := 0; s < sessions; s++ {
				go func() {
					for i := 0; i < each; i++ {
						for {
							tx, err := e.m.Begin(iso)
							if err != nil {
								errc <- err
								return
							}
							_, err = e.update(tx, 1, 1)
							if err == nil {
								err = tx.Commit()
							}
							if err == nil {
								break
							}
							_ = tx.Abort()
							if !errs.IsRetryable(err) {
								errc <- err
								return
							}
							failures[s]++
						}
					}
					errc <- nil
				}()
			}
			for s := 0; s < sessions; s++ {
				must(t, <-errc)
			}
			if got := e.committedRead(t)[1]; got != sessions*each {
				t.Fatalf("counter %d, want %d", got, sessions*each)
			}
			total := 0
			for _, f := range failures {
				total += f
			}
			if iso == txn.ReadCommitted && total != 0 {
				t.Fatalf("%d retries in read committed", total)
			}
			t.Logf("%d serialization retries", total)
		})
	}
}

// TestWriteSkew: the classic on-call doctors anomaly. Each transaction
// checks that two doctors are on call and takes one of them off; both
// commit. PostgreSQL's Repeatable Read allows this; Serializable (SSI)
// would not, but SSI is not implemented yet (M10), so Serializable behaves
// like Repeatable Read here. The test documents that.
func TestWriteSkew(t *testing.T) {
	for _, iso := range []txn.IsolationLevel{txn.RepeatableRead, txn.Serializable} {
		t.Run(iso.String(), func(t *testing.T) {
			e := newEnv(t)
			e.setup(t, map[int64]int64{1: 1, 2: 1}) // both on call
			t1 := e.begin(t, iso)
			t2 := e.begin(t, iso)
			sum := func(tx *txn.Txn) int64 {
				var s int64
				for _, v := range e.read(t, tx) {
					s += v
				}
				return s
			}
			if sum(t1) != 2 || sum(t2) != 2 {
				t.Fatal("initial")
			}
			_, err := e.tbl.UpdateWhere(ctx, t1, idIs(1), setVal(0))
			must(t, err)
			_, err = e.tbl.UpdateWhere(ctx, t2, idIs(2), setVal(0))
			must(t, err)
			must(t, t1.Commit())
			must(t, t2.Commit()) // SSI would fail one of them with 40001
			if got := e.committedRead(t); got[1]+got[2] != 0 {
				t.Fatalf("expected the write-skew anomaly, got %v", got)
			}
		})
	}
}

// TestDeleteVsUpdate covers the races between DELETE and UPDATE of the
// same row.
func TestDeleteVsUpdate(t *testing.T) {
	for _, iso := range levels {
		for _, commitFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("delete-then-update/%s/commit=%v", iso, commitFirst), func(t *testing.T) {
				e := newEnv(t)
				e.setup(t, map[int64]int64{1: 10})
				t1 := e.begin(t, txn.ReadCommitted)
				t2 := e.begin(t, iso)
				e.read(t, t2) // RR: take the snapshot now
				n, err := e.tbl.DeleteWhere(ctx, t1, idIs(1))
				must(t, err)
				if n != 1 {
					t.Fatal("delete")
				}
				ch := async(func() (int, error) { return e.update(t2, 1, 1) })
				e.waitBlocked(t, t2)
				if commitFirst {
					must(t, t1.Commit())
				} else {
					must(t, t1.Abort())
				}
				res := get(t, ch)
				switch {
				case !commitFirst:
					must(t, res.err)
					if res.v != 1 {
						t.Fatalf("updated %d rows after the delete aborted", res.v)
					}
					must(t, t2.Commit())
					if got := e.committedRead(t); !eqMap(got, map[int64]int64{1: 11}) {
						t.Fatalf("final %v", got)
					}
				case iso == txn.ReadCommitted:
					// The row is gone: UPDATE 0.
					must(t, res.err)
					if res.v != 0 {
						t.Fatalf("updated %d rows of a deleted row", res.v)
					}
					must(t, t2.Commit())
					if got := e.committedRead(t); len(got) != 0 {
						t.Fatalf("final %v", got)
					}
				default:
					wantCode(t, res.err, errs.SerializationFailure)
					must(t, t2.Abort())
				}
			})
			t.Run(fmt.Sprintf("update-then-delete/%s/commit=%v", iso, commitFirst), func(t *testing.T) {
				e := newEnv(t)
				e.setup(t, map[int64]int64{1: 10, 2: 20})
				t1 := e.begin(t, txn.ReadCommitted)
				t2 := e.begin(t, iso)
				e.read(t, t2)
				_, err := e.update(t1, 1, 5)
				must(t, err)
				// DELETE WHERE val < 100: still true for the new version.
				ch := async(func() (int, error) {
					return e.tbl.DeleteWhere(ctx, t2, func(r Row) (bool, error) { return r.Values[1].Int8() < 100, nil })
				})
				e.waitBlocked(t, t2)
				if commitFirst {
					must(t, t1.Commit())
				} else {
					must(t, t1.Abort())
				}
				res := get(t, ch)
				if commitFirst && iso != txn.ReadCommitted {
					wantCode(t, res.err, errs.SerializationFailure)
					must(t, t2.Abort())
					return
				}
				must(t, res.err)
				if res.v != 2 {
					t.Fatalf("deleted %d rows, want 2", res.v)
				}
				must(t, t2.Commit())
				if got := e.committedRead(t); len(got) != 0 {
					t.Fatalf("final %v", got)
				}
			})
		}
	}
}

// TestEvalPlanQualRecheck: in Read Committed the WHERE clause is
// re-evaluated on the updated row version: a row that no longer matches is
// skipped, one that still matches is updated on top of the new values.
func TestEvalPlanQualRecheck(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 1, 2: 1})
	t1 := e.begin(t, txn.ReadCommitted)
	_, err := e.tbl.UpdateWhere(ctx, t1, nil, setVal(2)) // both rows -> 2
	must(t, err)
	t2 := e.begin(t, txn.ReadCommitted)
	valIs1 := func(r Row) (bool, error) { return r.Values[1].Int8() == 1, nil }
	ch := async(func() (int, error) { return e.tbl.UpdateWhere(ctx, t2, valIs1, setVal(100)) })
	e.waitBlocked(t, t2)
	t3 := e.begin(t, txn.ReadCommitted)
	ch3 := async(func() (int, error) {
		return e.tbl.UpdateWhere(ctx, t3, func(r Row) (bool, error) { return r.Values[1].Int8() >= 1, nil }, addVal(10))
	})
	e.waitBlocked(t, t3)
	must(t, t1.Commit())
	// t2 waited on the old version of row 1 (holding its tuple lock, t3
	// queued behind it). When t1 commits, both find the row updated and
	// follow the update chain to the new version, which is no longer
	// protected by that tuple lock: they race for it (as in PostgreSQL,
	// where EvalPlanQual locks the latest version). Either t2 locks it
	// first, rechecks, skips both rows and finishes while t3 waits for t2;
	// or t3 updates it first and t2 waits for t3. Wait until one of the
	// two happened (not for a fixed order, which would hang in the second
	// case: t2 would wait for t3 and t3 is only committed later).
	checkR2 := func(r2 result[int]) {
		t.Helper()
		must(t, r2.err)
		if r2.v != 0 {
			t.Fatalf("WHERE val=1 updated %d rows after they became 2", r2.v)
		}
	}
	checkR3 := func(r3 result[int]) {
		t.Helper()
		must(t, r3.err)
		if r3.v != 2 {
			t.Fatalf("WHERE val>=1 updated %d rows", r3.v)
		}
	}
	waitsForT3 := func() bool {
		for _, o := range e.locks.WaitsFor(t2.Owner()) {
			if o == t3.Owner() {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(30 * time.Second)
	var r2 result[int]
	t2First := false
	for !t2First {
		select {
		case r2 = <-ch:
			t2First = true
			continue
		default:
		}
		if waitsForT3() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("t2 neither finished nor waits for t3:\n%s", e.locks.Dump())
		}
		time.Sleep(time.Millisecond)
	}
	if t2First {
		checkR2(r2)
		must(t, t2.Commit())
		checkR3(get(t, ch3))
		must(t, t3.Commit())
	} else {
		checkR3(get(t, ch3))
		must(t, t3.Commit())
		checkR2(get(t, ch))
		must(t, t2.Commit())
	}
	if got := e.committedRead(t); !eqMap(got, map[int64]int64{1: 12, 2: 12}) {
		t.Fatalf("final %v", got)
	}
}

// TestSelectForUpdate: FOR UPDATE blocks writers and other lockers but not
// readers; NOWAIT fails with 55P03 and SKIP LOCKED skips; after the locker
// commits without changing the row, the waiter proceeds normally.
func TestSelectForUpdate(t *testing.T) {
	for _, iso := range levels {
		t.Run(iso.String(), func(t *testing.T) {
			e := newEnv(t)
			e.setup(t, map[int64]int64{1: 10, 2: 20})
			t1 := e.begin(t, txn.ReadCommitted)
			rows, err := e.tbl.SelectWhere(ctx, t1, idIs(1), true, WaitBlock)
			must(t, err)
			if len(rows) != 1 || rows[0].Values[1].Int8() != 10 {
				t.Fatalf("locked %v", rows)
			}
			// Locking again is a no-op.
			if _, err := e.tbl.SelectWhere(ctx, t1, idIs(1), true, WaitBlock); err != nil {
				t.Fatal(err)
			}

			// Readers are not blocked.
			r := e.begin(t, iso)
			if got := e.read(t, r); !eqMap(got, map[int64]int64{1: 10, 2: 20}) {
				t.Fatalf("reader sees %v", got)
			}
			// NOWAIT and SKIP LOCKED.
			nw := e.begin(t, iso)
			_, err = e.tbl.SelectWhere(ctx, nw, idIs(1), true, WaitError)
			wantCode(t, err, errs.LockNotAvailable)
			must(t, nw.Abort())
			sk := e.begin(t, iso)
			rows, err = e.tbl.SelectWhere(ctx, sk, nil, true, WaitSkip)
			must(t, err)
			if len(rows) != 1 || rows[0].Values[0].Int8() != 2 {
				t.Fatalf("SKIP LOCKED returned %v", rows)
			}
			must(t, sk.Commit())

			// A writer and another locker block.
			w := e.begin(t, iso)
			e.read(t, w)
			ch := async(func() (int, error) { return e.update(w, 1, 1) })
			e.waitBlocked(t, w)
			l := e.begin(t, iso)
			e.read(t, l)
			chl := async(func() ([]Row, error) { return e.tbl.SelectWhere(ctx, l, idIs(1), true, WaitBlock) })
			e.waitBlocked(t, l)
			notDone(t, ch)
			must(t, t1.Commit()) // the lock goes away; the row is unchanged
			res := get(t, ch)
			must(t, res.err)
			if res.v != 1 {
				t.Fatalf("writer updated %d rows", res.v)
			}
			// The locker now waits for the writer.
			notDone(t, chl)
			must(t, w.Commit())
			lr := get(t, chl)
			if iso != txn.ReadCommitted {
				wantCode(t, lr.err, errs.SerializationFailure)
				must(t, l.Abort())
			} else {
				must(t, lr.err)
				if len(lr.v) != 1 || lr.v[0].Values[1].Int8() != 11 {
					t.Fatalf("FOR UPDATE after concurrent update returned %v", lr.v)
				}
				must(t, l.Commit())
			}
			must(t, r.Commit())
		})
	}
}

// TestFairQueue: row lock waiters are served in arrival order (the
// heavyweight tuple lock queues them).
func TestFairQueue(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 1})
	t1 := e.begin(t, txn.ReadCommitted)
	_, err := e.tbl.SelectWhere(ctx, t1, idIs(1), true, WaitBlock)
	must(t, err)
	t2 := e.begin(t, txn.ReadCommitted)
	ch2 := async(func() (int, error) {
		return e.tbl.UpdateWhere(ctx, t2, idIs(1), func(r Row) ([]types.Datum, error) { return row(1, r.Values[1].Int8()*10), nil })
	})
	e.waitBlocked(t, t2)
	t3 := e.begin(t, txn.ReadCommitted)
	ch3 := async(func() (int, error) { return e.update(t3, 1, 1) })
	e.waitBlocked(t, t3)
	must(t, t1.Commit())
	must(t, get(t, ch2).err)
	notDone(t, ch3)
	must(t, t2.Commit())
	must(t, get(t, ch3).err)
	must(t, t3.Commit())
	if got := e.committedRead(t)[1]; got != 11 {
		t.Fatalf("final %d, want 11 (t2's *10 before t3's +1)", got)
	}
}

// TestDeadlock: two transactions update two rows in opposite order; one
// fails with 40P01, the other commits.
func TestDeadlock(t *testing.T) {
	for _, iso := range levels {
		t.Run(iso.String(), func(t *testing.T) {
			e := newEnv(t)
			e.setup(t, map[int64]int64{1: 10, 2: 20})
			t1 := e.begin(t, iso)
			t2 := e.begin(t, iso)
			_, err := e.update(t1, 1, 1)
			must(t, err)
			_, err = e.update(t2, 2, 1)
			must(t, err)
			ch1 := async(func() (int, error) { return e.update(t1, 2, 1) })
			e.waitBlocked(t, t1)
			ch2 := async(func() (int, error) { return e.update(t2, 1, 1) })
			var winner *txn.Txn
			var winCh chan result[int]
			select {
			case r := <-ch1:
				wantCode(t, r.err, errs.DeadlockDetected)
				if !errors.Is(r.err, lock.ErrDeadlock) || t1.State() != txn.InError {
					t.Fatal("victim")
				}
				must(t, t1.Abort())
				winner, winCh = t2, ch2
			case r := <-ch2:
				wantCode(t, r.err, errs.DeadlockDetected)
				must(t, t2.Abort())
				winner, winCh = t1, ch1
			case <-time.After(10 * time.Second):
				t.Fatal("deadlock not detected")
			}
			r := get(t, winCh)
			must(t, r.err)
			if r.v != 1 {
				t.Fatalf("winner updated %d rows", r.v)
			}
			must(t, winner.Commit())
			if got := e.committedRead(t); !eqMap(got, map[int64]int64{1: 11, 2: 21}) {
				t.Fatalf("final %v", got)
			}
		})
	}
}

// TestAbortReverts: after abort, inserts are invisible and deletes and
// updates are void (by the commit log alone).
func TestAbortReverts(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 10, 2: 20, 3: 30})
	tx := e.begin(t, txn.ReadCommitted)
	must(t, e.tbl.InsertRows(ctx, tx, row(4, 40)))
	_, err := e.update(tx, 1, 1)
	must(t, err)
	_, err = e.update(tx, 1, 1) // second version in the same transaction
	must(t, err)
	_, err = e.tbl.DeleteWhere(ctx, tx, idIs(2))
	must(t, err)
	_, err = e.tbl.SelectWhere(ctx, tx, idIs(3), true, WaitBlock)
	must(t, err)
	if got := e.read(t, tx); !eqMap(got, map[int64]int64{1: 12, 3: 30, 4: 40}) {
		t.Fatalf("own view %v", got)
	}
	must(t, tx.Abort())
	want := map[int64]int64{1: 10, 2: 20, 3: 30}
	if got := e.committedRead(t); !eqMap(got, want) {
		t.Fatalf("after abort %v", got)
	}
	// The aborted changes do not block anybody.
	tx = e.begin(t, txn.RepeatableRead)
	n, err := e.tbl.UpdateWhere(ctx, tx, nil, addVal(1))
	must(t, err)
	if n != 3 {
		t.Fatalf("updated %d", n)
	}
	must(t, tx.Commit())
}

// TestFailedTransaction: after a statement error the transaction rejects
// commands with 25P02 until it ends; COMMIT rolls back.
func TestFailedTransaction(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 10})
	t1 := e.begin(t, txn.RepeatableRead)
	e.read(t, t1)
	must(t, e.tbl.InsertRows(ctx, t1, row(5, 50)))
	w := e.begin(t, txn.ReadCommitted)
	_, err := e.update(w, 1, 1)
	must(t, err)
	must(t, w.Commit())
	_, err = e.update(t1, 1, 1)
	wantCode(t, err, errs.SerializationFailure)
	if t1.State() != txn.InError || !errs.Is(t1.FailCause(), errs.SerializationFailure) {
		t.Fatalf("state %s cause %v", t1.State(), t1.FailCause())
	}
	_, err = e.tbl.SelectWhere(ctx, t1, nil, false, WaitBlock)
	wantCode(t, err, errs.InFailedSQLTransaction)
	_, err = e.tbl.Insert(ctx, t1, row(6, 60))
	wantCode(t, err, errs.InFailedSQLTransaction)
	_, err = t1.Snapshot()
	wantCode(t, err, errs.InFailedSQLTransaction)
	err = t1.Commit()
	wantCode(t, err, errs.TransactionRollback)
	if t1.State() != txn.Aborted {
		t.Fatalf("state after commit of failed txn: %s", t1.State())
	}
	if got := e.committedRead(t); !eqMap(got, map[int64]int64{1: 11}) {
		t.Fatalf("final %v", got)
	}
}

// TestSelfModified: a row is changed at most once per command (Halloween
// protection, TMSelfModified skips), and later commands see the change.
func TestSelfModified(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 10, 2: 20})
	tx := e.begin(t, txn.ReadCommitted)
	sc, err := e.tbl.Scan(ctx, tx, nil)
	must(t, err)
	r1, err := sc.Next()
	must(t, err)
	// Keep the scanned row's own id: rewriting it to a fixed id would
	// create a second logical row with that id if the scan order differs.
	id1, val1 := r1.Values[0].Int8(), r1.Values[1].Int8()
	_, res, err := e.tbl.Update(ctx, tx, r1.TID, row(id1, val1+1))
	must(t, err)
	if res.Status != txn.TMOk {
		t.Fatal(res)
	}
	_, res, err = e.tbl.Update(ctx, tx, r1.TID, row(id1, val1+2))
	must(t, err)
	if res.Status != txn.TMSelfModified {
		t.Fatalf("second update in one command: %v", res.Status)
	}
	res, err = e.tbl.Delete(ctx, tx, r1.TID)
	must(t, err)
	if res.Status != txn.TMSelfModified {
		t.Fatalf("delete after update in one command: %v", res.Status)
	}
	must(t, tx.CommandCounterIncrement())
	// A whole-table update visits every row once even though it creates
	// new versions while scanning.
	n, err := e.tbl.UpdateWhere(ctx, tx, nil, addVal(100))
	must(t, err)
	if n != 2 {
		t.Fatalf("updated %d", n)
	}
	must(t, tx.Commit())
	want := map[int64]int64{1: 110, 2: 120}
	want[id1]++ // the first command's single effective update
	if got := e.committedRead(t); !eqMap(got, want) {
		t.Fatalf("final %v, want %v", got, want)
	}
}

// TestSetupScanOrder pins the deterministic physical order setup produces
// (ascending id); tests that take "the first scanned row" rely on it.
func TestSetupScanOrder(t *testing.T) {
	for range 20 {
		e := newEnv(t)
		e.setup(t, map[int64]int64{1: 10, 2: 20, 3: 30, 4: 40, 5: 50})
		tx := e.begin(t, txn.ReadCommitted)
		sc, err := e.tbl.Scan(ctx, tx, nil)
		must(t, err)
		for want := int64(1); want <= 5; want++ {
			r, err := sc.Next()
			must(t, err)
			if got := r.Values[0].Int8(); got != want {
				t.Fatalf("scan position %d: id %d", want, got)
			}
		}
		must(t, tx.Commit())
	}
}

// TestHintBits: scans and conflict checks set hint bits (deferred, after
// the buffer locks are released).
func TestHintBits(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 10})
	ab := e.begin(t, txn.ReadCommitted)
	abTID, err := e.tbl.Insert(ctx, ab, row(2, 20))
	must(t, err)
	must(t, ab.Abort())
	raw := func(tid tuple.TID) tuple.Tuple {
		tup, ok, err := e.tbl.Relation().Fetch(tid, heap.SeeAll)
		must(t, err)
		if !ok {
			t.Fatal("no tuple")
		}
		return tup
	}
	tx := e.begin(t, txn.ReadCommitted)
	rows, err := e.tbl.SelectWhere(ctx, tx, nil, false, WaitBlock)
	must(t, err)
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	if !raw(rows[0].TID).HasInfomaskBits(tuple.InfomaskXminCommitted) {
		t.Fatal("no XminCommitted after scan")
	}
	if !raw(abTID).HasInfomaskBits(tuple.InfomaskXminInvalid) {
		t.Fatal("no XminInvalid on aborted insert after scan")
	}
	// An aborted deleter's Xmax gets XmaxInvalid from the update check.
	d := e.begin(t, txn.ReadCommitted)
	_, err = e.tbl.Delete(ctx, d, rows[0].TID)
	must(t, err)
	must(t, d.Abort())
	l := e.begin(t, txn.ReadCommitted)
	res, err := e.tbl.LockTuple(ctx, l, rows[0].TID, WaitBlock)
	must(t, err)
	if res.Status != txn.TMOk {
		t.Fatal(res.Status)
	}
	must(t, l.Commit())
	// The lock overwrote Xmax; the update check's XmaxInvalid hint for
	// the aborted deleter was dropped since Xmax changed. Fetch it with a
	// snapshot: the committed locker's Xmax gets XmaxInvalid.
	tx2 := e.begin(t, txn.ReadCommitted)
	_, ok, err := e.tbl.Fetch(ctx, tx2, nil, rows[0].TID)
	must(t, err)
	if !ok {
		t.Fatal("row invisible")
	}
	must(t, tx2.Commit())
	_ = tx.Commit()
	// SatisfiesUpdate's hints: a fresh row with a committed inserter gets
	// XminCommitted from an update conflict check without any scan.
	ins := e.begin(t, txn.ReadCommitted)
	tid, err := e.tbl.Insert(ctx, ins, row(3, 30))
	must(t, err)
	must(t, ins.Commit())
	if raw(tid).HasInfomaskBits(tuple.InfomaskXminCommitted) {
		t.Fatal("hint before any check")
	}
	u := e.begin(t, txn.ReadCommitted)
	res, err = e.tbl.LockTuple(ctx, u, tid, WaitBlock)
	must(t, err)
	if res.Status != txn.TMOk {
		t.Fatal(res.Status)
	}
	if !raw(tid).HasInfomaskBits(tuple.InfomaskXminCommitted) {
		t.Fatal("no XminCommitted from the update check")
	}
	must(t, u.Commit())
}

// TestLockTable: table-level locks are taken by operations and conflict
// with explicit DDL-style locks.
func TestLockTable(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 10})
	r := e.begin(t, txn.ReadCommitted)
	e.read(t, r)
	if !e.locks.Holds(r.Owner(), e.tbl.LockTag(), lock.AccessShare) {
		t.Fatal("no AccessShare after scan")
	}
	w := e.begin(t, txn.ReadCommitted)
	_, err := e.update(w, 1, 1)
	must(t, err)
	if !e.locks.Holds(w.Owner(), e.tbl.LockTag(), lock.RowExclusive) {
		t.Fatal("no RowExclusive after update")
	}
	ddl := e.begin(t, txn.ReadCommitted)
	ch := async(func() (struct{}, error) { return struct{}{}, e.tbl.LockTable(ctx, ddl, lock.AccessExclusive) })
	e.waitBlocked(t, ddl)
	// Waiting behind the exclusive request: a new reader queues too.
	must(t, r.Commit())
	notDone(t, ch)
	must(t, w.Commit())
	must(t, get(t, ch).err)
	r2 := e.begin(t, txn.ReadCommitted)
	ch2 := async(func() (map[int64]int64, error) {
		rows, err := e.tbl.SelectWhere(ctx, r2, nil, false, WaitBlock)
		return map[int64]int64{int64(len(rows)): 0}, err
	})
	e.waitBlocked(t, r2)
	must(t, ddl.Commit())
	must(t, get(t, ch2).err)
	must(t, r2.Commit())
	if e.locks.Holds(w.Owner(), e.tbl.LockTag(), lock.RowExclusive) {
		t.Fatal("lock not released at commit")
	}
}

// TestCancel: a blocked operation returns the context's error (57014) and
// fails the transaction.
func TestCancel(t *testing.T) {
	e := newEnv(t)
	e.setup(t, map[int64]int64{1: 10})
	t1 := e.begin(t, txn.ReadCommitted)
	_, err := e.update(t1, 1, 1)
	must(t, err)
	t2 := e.begin(t, txn.ReadCommitted)
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	_, err = e.tbl.UpdateWhere(cctx, t2, idIs(1), addVal(1))
	wantCode(t, err, errs.QueryCanceled)
	if t2.State() != txn.InError {
		t.Fatal(t2.State())
	}
	must(t, t2.Abort())
	must(t, t1.Commit())
}
