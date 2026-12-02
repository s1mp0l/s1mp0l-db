package lock

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var bg = context.Background()

func newM(t *testing.T, dt time.Duration) *Manager {
	t.Helper()
	m := NewManager(Options{DeadlockTimeout: dt})
	t.Cleanup(func() {
		if err := m.checkInvariants(); err != nil {
			t.Errorf("invariants: %v\n%s", err, m.Dump())
		}
	})
	return m
}

func async(ctx context.Context, m *Manager, o Owner, tag Tag, mode Mode) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- m.Acquire(ctx, o, tag, mode) }()
	return ch
}

func queueLen(m *Manager, tag Tag) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o := m.locks[tag]; o != nil {
		return len(o.queue)
	}
	return 0
}

func waitQueued(t *testing.T, m *Manager, tag Tag, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for queueLen(m, tag) != n {
		if time.Now().After(deadline) {
			t.Fatalf("queue of %v never reached %d:\n%s", tag, n, m.Dump())
		}
		time.Sleep(time.Millisecond)
	}
}

func recv(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for Acquire")
		return nil
	}
}

func notYet(t *testing.T, ch <-chan error) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("Acquire returned early: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestConflictMatrix(t *testing.T) {
	// PostgreSQL docs, "Conflicting Lock Modes" (13.3.1), rows/columns in
	// mode order AccessShare .. AccessExclusive.
	want := []string{
		".......X",
		"......XX",
		"....XXXX",
		"...XXXXX",
		"..XX.XXX",
		"..XXXXXX",
		".XXXXXXX",
		"XXXXXXXX",
	}
	for a := AccessShare; a < numModes; a++ {
		for b := AccessShare; b < numModes; b++ {
			w := want[a-1][b-1] == 'X'
			if Conflicts(a, b) != w {
				t.Errorf("Conflicts(%v,%v)=%v want %v", a, b, !w, w)
			}
			if Conflicts(a, b) != Conflicts(b, a) {
				t.Errorf("asymmetric %v %v", a, b)
			}
		}
		if Conflicts(NoLock, a) || Conflicts(a, NoLock) {
			t.Errorf("NoLock conflicts with %v", a)
		}
	}
	// And the manager obeys it.
	for a := AccessShare; a < numModes; a++ {
		for b := AccessShare; b < numModes; b++ {
			m := newM(t, time.Second)
			tag := RelationTag(1, 2)
			if !m.TryAcquire(1, tag, a) {
				t.Fatal("first TryAcquire failed")
			}
			if got := m.TryAcquire(2, tag, b); got == Conflicts(a, b) {
				t.Errorf("TryAcquire %v after %v = %v", b, a, got)
			}
			m.ReleaseAll(1)
			m.ReleaseAll(2)
		}
	}
}

func TestReentrancy(t *testing.T) {
	m := newM(t, time.Second)
	tag := RelationTag(1, 10)
	must(t, m.Acquire(bg, 1, tag, Share))
	must(t, m.Acquire(bg, 1, tag, Share))
	// Own locks never conflict.
	must(t, m.Acquire(bg, 1, tag, AccessExclusive))
	must(t, m.Acquire(bg, 1, tag, RowExclusive))
	if m.TryAcquire(2, tag, AccessShare) {
		t.Fatal("other owner got AccessShare under AccessExclusive")
	}
	must(t, m.Release(1, tag, AccessExclusive))
	must(t, m.Release(1, tag, RowExclusive))
	must(t, m.Release(1, tag, Share))
	if !m.Holds(1, tag, Share) {
		t.Fatal("Share released too early")
	}
	must(t, m.Release(1, tag, Share))
	if m.Holds(1, tag, Share) {
		t.Fatal("Share still held")
	}
	if err := m.Release(1, tag, Share); err == nil {
		t.Fatal("releasing unheld lock succeeded")
	}
	if err := m.Release(9, RelationTag(9, 9), Exclusive); err == nil {
		t.Fatal("releasing unknown lock succeeded")
	}
	if len(m.locks) != 0 || len(m.owners) != 0 {
		t.Fatalf("state not cleaned up:\n%s", m.Dump())
	}
}

func TestFIFOFairness(t *testing.T) {
	m := newM(t, time.Second)
	tag := RelationTag(1, 1)
	must(t, m.Acquire(bg, 1, tag, Share))
	b := async(bg, m, 2, tag, Exclusive)
	waitQueued(t, m, tag, 1)
	// Share is compatible with the granted Share but must not overtake B.
	if m.TryAcquire(3, tag, Share) {
		t.Fatal("TryAcquire overtook a conflicting waiter")
	}
	c := async(bg, m, 3, tag, Share)
	waitQueued(t, m, tag, 2)
	// AccessShare conflicts with neither granted Share nor queued Exclusive,
	// so it is granted right away.
	if !m.TryAcquire(4, tag, AccessShare) {
		t.Fatal("non-conflicting request blocked")
	}
	notYet(t, c)
	m.ReleaseAll(1)
	must(t, recv(t, b))
	notYet(t, c)
	m.ReleaseAll(2)
	must(t, recv(t, c))
	m.ReleaseAll(3)
	m.ReleaseAll(4)
}

func TestUpgrade(t *testing.T) {
	m := newM(t, time.Second)
	tag := RelationTag(1, 1)
	must(t, m.Acquire(bg, 1, tag, Share))
	must(t, m.Acquire(bg, 2, tag, Share))
	up := async(bg, m, 1, tag, Exclusive)
	waitQueued(t, m, tag, 1)
	notYet(t, up)
	must(t, m.Release(2, tag, Share))
	must(t, recv(t, up))
	if !m.Holds(1, tag, Share) || !m.Holds(1, tag, Exclusive) {
		t.Fatal("upgrade lost a lock")
	}
	m.ReleaseAll(1)
}

func TestUpgradeSkipsQueue(t *testing.T) {
	// A holds Share, B queues for Exclusive (blocked by A); A asking for
	// Exclusive must not queue behind B (that would self-deadlock).
	m := newM(t, time.Hour) // no deadlock detection needed
	tag := RelationTag(1, 1)
	must(t, m.Acquire(bg, 1, tag, Share))
	b := async(bg, m, 2, tag, Exclusive)
	waitQueued(t, m, tag, 1)
	must(t, recv(t, async(bg, m, 1, tag, Exclusive)))
	notYet(t, b)
	m.ReleaseAll(1)
	must(t, recv(t, b))
	m.ReleaseAll(2)
}

func TestTransactionTagWait(t *testing.T) {
	m := newM(t, 10*time.Millisecond)
	x := TransactionTag(100)
	must(t, m.Acquire(bg, 1, x, Exclusive))
	b := async(bg, m, 2, x, Share)
	c := async(bg, m, 3, x, Share)
	waitQueued(t, m, x, 2)
	notYet(t, b)
	m.ReleaseAll(1)
	must(t, recv(t, b))
	must(t, recv(t, c))
	m.Release(2, x, Share)
	m.Release(3, x, Share)
	if len(m.locks) != 0 || len(m.owners) != 0 {
		t.Fatalf("state not cleaned up:\n%s", m.Dump())
	}
}

// expectOneVictim collects the results of deadlocked Acquire calls: exactly
// one must fail with ErrDeadlock (it is then aborted with ReleaseAll) and
// all others must eventually succeed. Survivors may return before the
// victim's result is observed (the victim leaving the queue can already
// unblock them), but nobody can succeed while the deadlock persists.
func expectOneVictim(t *testing.T, m *Manager, chans map[Owner]<-chan error) Owner {
	t.Helper()
	type res struct {
		o   Owner
		err error
	}
	all := make(chan res, len(chans))
	for o, ch := range chans {
		go func(o Owner, ch <-chan error) { all <- res{o, <-ch} }(o, ch)
	}
	victim := Owner(0)
	for range chans {
		select {
		case r := <-all:
			switch {
			case r.err == nil:
				m.ReleaseAll(r.o) // survivor commits
			case errors.Is(r.err, ErrDeadlock):
				if victim != 0 {
					t.Fatalf("second victim %d (first %d): %v", r.o, victim, r.err)
				}
				if !strings.Contains(r.err.Error(), "waits for") {
					t.Errorf("deadlock message lacks cycle: %v", r.err)
				}
				t.Logf("victim %d: %v", r.o, r.err)
				victim = r.o
				m.ReleaseAll(r.o)
			default:
				t.Fatalf("owner %d: unexpected %v", r.o, r.err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("stuck (victim=%d):\n%s", victim, m.Dump())
		}
	}
	if victim == 0 {
		t.Fatal("no deadlock victim")
	}
	return victim
}

func TestDeadlock2(t *testing.T) {
	m := newM(t, 5*time.Millisecond)
	t1, t2 := RelationTag(1, 1), RelationTag(1, 2)
	must(t, m.Acquire(bg, 1, t1, Exclusive))
	must(t, m.Acquire(bg, 2, t2, Exclusive))
	a := async(bg, m, 1, t2, Exclusive)
	b := async(bg, m, 2, t1, Share)
	expectOneVictim(t, m, map[Owner]<-chan error{1: a, 2: b})
}

func TestDeadlock3(t *testing.T) {
	m := newM(t, 5*time.Millisecond)
	tags := []Tag{TransactionTag(1), TransactionTag(2), TransactionTag(3)}
	for i := range tags {
		must(t, m.Acquire(bg, Owner(i+1), tags[i], Exclusive))
	}
	chans := map[Owner]<-chan error{}
	for i := range tags {
		chans[Owner(i+1)] = async(bg, m, Owner(i+1), tags[(i+1)%3], Share)
	}
	expectOneVictim(t, m, chans)
}

func TestUpgradeDeadlock(t *testing.T) {
	m := newM(t, 5*time.Millisecond)
	tag := RelationTag(1, 1)
	must(t, m.Acquire(bg, 1, tag, Share))
	must(t, m.Acquire(bg, 2, tag, Share))
	a := async(bg, m, 1, tag, Exclusive)
	b := async(bg, m, 2, tag, Exclusive)
	expectOneVictim(t, m, map[Owner]<-chan error{1: a, 2: b})
}

func TestQueueEdgeDeadlock(t *testing.T) {
	// Cycle through a queue (soft) edge: A holds t1 Share; B waits t1
	// Exclusive (blocked by A); C holds t2, waits t1 Share (behind B, which
	// conflicts); A waits t2 (held by C). A -> C -> B -> A.
	m := newM(t, 5*time.Millisecond)
	t1, t2 := RelationTag(1, 1), RelationTag(1, 2)
	must(t, m.Acquire(bg, 1, t1, Share))
	must(t, m.Acquire(bg, 3, t2, Exclusive))
	b := async(bg, m, 2, t1, Exclusive)
	waitQueued(t, m, t1, 1)
	c := async(bg, m, 3, t1, Share)
	waitQueued(t, m, t1, 2)
	a := async(bg, m, 1, t2, Exclusive)
	expectOneVictim(t, m, map[Owner]<-chan error{1: a, 2: b, 3: c})
}

func TestNoFalseDeadlock(t *testing.T) {
	m := newM(t, time.Millisecond)
	t1, t2 := RelationTag(1, 1), RelationTag(1, 2)
	must(t, m.Acquire(bg, 1, t1, Exclusive))
	must(t, m.Acquire(bg, 3, t2, Exclusive))
	b := async(bg, m, 2, t1, Exclusive) // 2 -> 1
	a := async(bg, m, 1, t2, Share)     // 1 -> 3
	waitQueued(t, m, t1, 1)
	waitQueued(t, m, t2, 1)
	if got := m.WaitsFor(2); len(got) != 1 || got[0] != 1 {
		t.Fatalf("WaitsFor(2) = %v", got)
	}
	time.Sleep(50 * time.Millisecond) // many detection rounds
	notYet(t, a)
	notYet(t, b)
	m.ReleaseAll(3)
	must(t, recv(t, a))
	m.ReleaseAll(1)
	must(t, recv(t, b))
	m.ReleaseAll(2)
}

func TestCancel(t *testing.T) {
	m := newM(t, time.Hour)
	tag := RelationTag(1, 1)
	must(t, m.Acquire(bg, 1, tag, Share))
	ctx, cancel := context.WithCancel(bg)
	b := async(ctx, m, 2, tag, Exclusive)
	waitQueued(t, m, tag, 1)
	c := async(bg, m, 3, tag, Share) // blocked only by B's queued request
	waitQueued(t, m, tag, 2)
	notYet(t, c)
	cancel()
	if err := recv(t, b); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v want Canceled", err)
	}
	must(t, recv(t, c))
	if m.Holds(2, tag, Exclusive) {
		t.Fatal("cancelled waiter holds lock")
	}
	// Already-cancelled context fails fast when it would have to wait.
	if err := m.Acquire(ctx, 2, tag, Exclusive); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	// ...but succeeds when the lock is free.
	must(t, m.Acquire(ctx, 2, tag, AccessShare))
	m.ReleaseAll(1)
	m.ReleaseAll(2)
	m.ReleaseAll(3)
	if len(m.locks) != 0 || len(m.owners) != 0 {
		t.Fatalf("state not cleaned up:\n%s", m.Dump())
	}
}

func TestReleaseAllAbortsWait(t *testing.T) {
	m := newM(t, time.Hour)
	tag := RelationTag(1, 1)
	must(t, m.Acquire(bg, 1, tag, Exclusive))
	must(t, m.Acquire(bg, 2, RelationTag(1, 2), Exclusive))
	b := async(bg, m, 2, tag, Exclusive)
	waitQueued(t, m, tag, 1)
	m.ReleaseAll(2)
	if err := recv(t, b); !errors.Is(err, ErrWaitAborted) {
		t.Fatalf("got %v", err)
	}
	m.ReleaseAll(1)
	if len(m.locks) != 0 || len(m.owners) != 0 {
		t.Fatalf("state not cleaned up:\n%s", m.Dump())
	}
}

func TestInvalidMode(t *testing.T) {
	m := newM(t, time.Second)
	if m.Acquire(bg, 1, RelationTag(1, 1), NoLock) == nil || m.TryAcquire(1, RelationTag(1, 1), numModes) {
		t.Fatal("invalid mode accepted")
	}
}

func TestStress(t *testing.T) {
	const workers = 16
	txs := 300
	if testing.Short() {
		txs = 80
	}
	m := NewManager(Options{DeadlockTimeout: 2 * time.Millisecond})
	tags := []Tag{RelationTag(1, 1), RelationTag(1, 2), RelationTag(1, 3), TransactionTag(7)}
	modes := []Mode{AccessShare, RowShare, RowExclusive, ShareUpdateExclusive, Share, ShareRowExclusive, Exclusive, AccessExclusive, Share, Exclusive, RowExclusive}

	// Model of granted locks: entries are added after Acquire returns and
	// removed before the real release, so two conflicting entries at the
	// same time prove two conflicting locks were really held concurrently.
	var mu sync.Mutex
	model := map[Tag]map[Owner][]Mode{}
	var failed atomic.Bool
	add := func(o Owner, tag Tag, md Mode) {
		mu.Lock()
		defer mu.Unlock()
		if model[tag] == nil {
			model[tag] = map[Owner][]Mode{}
		}
		for o2, ms := range model[tag] {
			if o2 == o {
				continue
			}
			for _, m2 := range ms {
				if Conflicts(md, m2) {
					failed.Store(true)
					t.Errorf("owner %d got %v on %v while owner %d holds %v", o, md, tag, o2, m2)
				}
			}
		}
		model[tag][o] = append(model[tag][o], md)
	}
	drop := func(o Owner, tag Tag, md Mode) { // md == NoLock: drop all
		mu.Lock()
		defer mu.Unlock()
		for tg, mp := range model {
			if tag != (Tag{}) && tg != tag {
				continue
			}
			if md == NoLock {
				delete(mp, o)
				continue
			}
			ms := mp[o]
			for i, x := range ms {
				if x == md {
					mp[o] = append(ms[:i], ms[i+1:]...)
					break
				}
			}
		}
	}

	stop := make(chan struct{})
	checkerDone := make(chan struct{})
	go func() {
		defer close(checkerDone)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				if err := m.checkInvariants(); err != nil {
					failed.Store(true)
					t.Errorf("invariant: %v", err)
					return
				}
			}
		}
	}()

	var nextOwner atomic.Uint64
	var deadlocks, cancels, commits atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			for i := 0; i < txs && !failed.Load(); i++ {
				o := Owner(nextOwner.Add(1))
				ok := true
				n := 1 + rng.Intn(4)
				for k := 0; k < n && ok; k++ {
					tag := tags[rng.Intn(len(tags))]
					md := modes[rng.Intn(len(modes))]
					switch r := rng.Intn(20); {
					case r == 0:
						if m.TryAcquire(o, tag, md) {
							add(o, tag, md)
						}
						continue
					case r == 1:
						ctx, cancel := context.WithTimeout(bg, time.Duration(rng.Intn(3000))*time.Microsecond)
						err := m.Acquire(ctx, o, tag, md)
						cancel()
						if err == nil {
							add(o, tag, md)
						} else if errors.Is(err, context.DeadlineExceeded) {
							cancels.Add(1)
						} else if errors.Is(err, ErrDeadlock) {
							deadlocks.Add(1)
							ok = false
						} else {
							t.Errorf("unexpected error %v", err)
							ok = false
						}
						continue
					}
					err := m.Acquire(bg, o, tag, md)
					switch {
					case err == nil:
						add(o, tag, md)
						if rng.Intn(5) == 0 {
							drop(o, tag, md)
							if err := m.Release(o, tag, md); err != nil {
								t.Error(err)
							}
						}
					case errors.Is(err, ErrDeadlock):
						deadlocks.Add(1)
						ok = false
					default:
						t.Errorf("unexpected error %v", err)
						ok = false
					}
					if rng.Intn(3) == 0 {
						time.Sleep(time.Duration(rng.Intn(200)) * time.Microsecond)
					}
				}
				if ok {
					commits.Add(1)
				}
				drop(o, Tag{}, NoLock)
				m.ReleaseAll(o)
			}
		}(int64(g + 1))
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		t.Fatalf("stress test hung (unresolved deadlock?):\n%s", m.Dump())
	}
	close(stop)
	<-checkerDone
	if err := m.checkInvariants(); err != nil {
		t.Fatal(err)
	}
	if len(m.locks) != 0 || len(m.owners) != 0 {
		t.Fatalf("state not cleaned up:\n%s", m.Dump())
	}
	t.Logf("commits=%d deadlocks=%d cancels=%d", commits.Load(), deadlocks.Load(), cancels.Load())
}
