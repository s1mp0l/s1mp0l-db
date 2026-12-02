package lock

// Design notes
//
// All state lives behind a single mutex (correctness first; lock-manager
// traffic is one call per table per statement plus XID waits, so contention
// is modest). Each locked Tag has a lockObj holding per-mode granted totals,
// per-owner granted counts and a wait queue.
//
// Grant rule. A request (owner, mode) at queue position p is grantable iff
//
//  1. it does not conflict with any lock granted to a *different* owner, and
//  2. it does not conflict with any request of a different owner queued
//     ahead of position p.
//
// A brand-new request is placed at the end of the queue (p = len(queue)),
// so it never overtakes a conflicting earlier waiter: no starvation.
//
// Queue jumping (PostgreSQL's exception, simplified). If the requester
// already holds some lock on the tag it is inserted ahead of every waiter
// that does not itself hold a lock on the tag (holders stay FIFO among
// themselves). PostgreSQL only jumps ahead of waiters it would conflict
// with; jumping ahead of all non-holders is simpler and equivalent for
// deadlock purposes: such a waiter is already blocked by the requester's
// granted lock, so making the requester also wait behind it would create a
// trivial (unbreakable) cycle, e.g. A holds Share, B waits for Exclusive,
// A asks for Exclusive.
//
// A request for a (tag, mode) the owner already holds is granted at once
// (re-entrancy) without looking at the queue.
//
// Wakeups. Whenever the granted set or the queue of a tag changes (Release,
// ReleaseAll, cancellation, deadlock victim) the queue is scanned front to
// back and every grantable waiter is granted. Granting only adds granted
// locks, so a single forward pass suffices. Consequently no waiter is ever
// left waiting while grantable.
//
// Deadlock detection. A waiter sleeps DeadlockTimeout, then (under the
// mutex) searches the wait-for graph for a cycle through itself. Edges from
// a waiting owner W (for each of its waits) go to every other owner holding
// a conflicting granted lock on the tag and to every other owner with a
// conflicting request ahead of W in the queue -- exactly the conditions
// that keep the request from being granted, so a cycle is a real deadlock
// (no false positives). If a cycle is found the waiter fails itself with an
// error wrapping ErrDeadlock and leaves the queue; otherwise it re-runs the
// check every DeadlockTimeout while still waiting. Each check is atomic
// with respect to the lock table, so of the members of one cycle the first
// to check is the only victim; the cycle is gone before anyone else checks.
// Every member of a cycle checks periodically, so every deadlock is
// eventually broken. Note the victim keeps the locks it already holds; the
// caller is expected to abort its transaction (ReleaseAll).
//
// No goroutines are started: a waiter waits in the caller's goroutine.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrWaitAborted is returned by an Acquire whose wait was cancelled because
// ReleaseAll was called for the same owner.
var ErrWaitAborted = errors.New("lock: wait aborted by ReleaseAll")

// String renders the tag in a PostgreSQL-like way.
func (t Tag) String() string {
	switch t.Kind {
	case TagRelation:
		return fmt.Sprintf("relation %d of database %d", t.Rel, t.DB)
	case TagTransaction:
		return fmt.Sprintf("transaction %d", t.XID)
	case TagTuple:
		return fmt.Sprintf("tuple (%d,%d) of relation %d of database %d", t.Block, t.Offset, t.Rel, t.DB)
	}
	return fmt.Sprintf("tag(kind=%d db=%d rel=%d block=%d off=%d xid=%d)", t.Kind, t.DB, t.Rel, t.Block, t.Offset, t.XID)
}

type modeCounts [numModes]int

type waiter struct {
	owner  Owner
	mode   Mode
	obj    *lockObj
	holder bool // owner held a lock on the tag when it queued

	resolved bool          // set under Manager.mu before done is closed
	err      error         // result, valid once resolved
	done     chan struct{} // closed when resolved
}

type lockObj struct {
	tag     Tag
	total   modeCounts
	holders map[Owner]*modeCounts
	queue   []*waiter
}

type ownerState struct {
	held  map[Tag]*lockObj
	waits []*waiter
}

// Manager is the lock manager. It is safe for concurrent use.
type Manager struct {
	deadlockTimeout time.Duration

	mu     sync.Mutex
	locks  map[Tag]*lockObj
	owners map[Owner]*ownerState
}

// NewManager returns an empty lock manager.
func NewManager(opts Options) *Manager {
	if opts.DeadlockTimeout <= 0 {
		opts.DeadlockTimeout = 50 * time.Millisecond
	}
	return &Manager{
		deadlockTimeout: opts.DeadlockTimeout,
		locks:           make(map[Tag]*lockObj),
		owners:          make(map[Owner]*ownerState),
	}
}

func validMode(mode Mode) error {
	if mode == NoLock || mode >= numModes {
		return fmt.Errorf("lock: invalid lock mode %v", mode)
	}
	return nil
}

// Acquire acquires tag in mode for owner, blocking as described in the
// package documentation. If the lock is granted concurrently with ctx being
// cancelled, Acquire returns nil (the lock is held).
func (m *Manager) Acquire(ctx context.Context, owner Owner, tag Tag, mode Mode) error {
	if err := validMode(mode); err != nil {
		return err
	}
	m.mu.Lock()
	obj := m.obj(tag)
	pos, ok := m.tryGrantLocked(obj, owner, mode)
	if ok {
		m.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		m.maybeFree(obj)
		m.mu.Unlock()
		return err
	}
	w := &waiter{owner: owner, mode: mode, obj: obj, holder: obj.holders[owner] != nil, done: make(chan struct{})}
	obj.queue = append(obj.queue, nil)
	copy(obj.queue[pos+1:], obj.queue[pos:])
	obj.queue[pos] = w
	os := m.owner(owner)
	os.waits = append(os.waits, w)
	m.mu.Unlock()

	timer := time.NewTimer(m.deadlockTimeout)
	defer timer.Stop()
	for {
		select {
		case <-w.done:
			return w.err
		case <-ctx.Done():
			m.mu.Lock()
			if w.resolved {
				m.mu.Unlock()
				return w.err
			}
			m.removeWaiter(w)
			m.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
			m.mu.Lock()
			if w.resolved {
				m.mu.Unlock()
				return w.err
			}
			if cycle := m.findCycle(w); cycle != nil {
				err := fmt.Errorf("%w\n%s", ErrDeadlock, formatCycle(cycle))
				m.removeWaiter(w)
				m.mu.Unlock()
				return err
			}
			m.mu.Unlock()
			timer.Reset(m.deadlockTimeout)
		}
	}
}

// TryAcquire acquires the lock only if it can be granted immediately
// (including not having to queue behind conflicting waiters).
func (m *Manager) TryAcquire(owner Owner, tag Tag, mode Mode) bool {
	if validMode(mode) != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	obj := m.obj(tag)
	_, ok := m.tryGrantLocked(obj, owner, mode)
	if !ok {
		m.maybeFree(obj)
	}
	return ok
}

// Release releases one acquisition of (tag, mode) by owner. Releasing a
// lock that is not held returns an error.
func (m *Manager) Release(owner Owner, tag Tag, mode Mode) error {
	if err := validMode(mode); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	obj := m.locks[tag]
	var h *modeCounts
	if obj != nil {
		h = obj.holders[owner]
	}
	if h == nil || h[mode] == 0 {
		return fmt.Errorf("lock: owner %d does not hold %v on %v", owner, mode, tag)
	}
	h[mode]--
	obj.total[mode]--
	if *h == (modeCounts{}) {
		delete(obj.holders, owner)
		os := m.owners[owner]
		delete(os.held, tag)
		m.maybeFreeOwner(owner, os)
	}
	if h[mode] == 0 {
		m.processQueue(obj)
	}
	m.maybeFree(obj)
	return nil
}

// ReleaseAll releases every lock held by owner and cancels any wait of
// owner (the waiting Acquire returns ErrWaitAborted).
func (m *Manager) ReleaseAll(owner Owner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	os := m.owners[owner]
	if os == nil {
		return
	}
	touched := make(map[*lockObj]struct{})
	for _, w := range append([]*waiter(nil), os.waits...) { // resolve edits os.waits
		w.obj.removeFromQueue(w)
		m.resolve(w, ErrWaitAborted)
		touched[w.obj] = struct{}{}
	}
	os.waits = nil
	for tag, obj := range os.held {
		h := obj.holders[owner]
		for md := range h {
			obj.total[md] -= h[md]
		}
		delete(obj.holders, owner)
		delete(os.held, tag)
		touched[obj] = struct{}{}
	}
	delete(m.owners, owner)
	for obj := range touched {
		m.processQueue(obj)
		m.maybeFree(obj)
	}
}

// Holds reports whether owner holds tag in mode.
func (m *Manager) Holds(owner Owner, tag Tag, mode Mode) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if obj := m.locks[tag]; obj != nil && mode < numModes {
		if h := obj.holders[owner]; h != nil {
			return h[mode] > 0
		}
	}
	return false
}

// WaitsFor returns the owners that owner is currently waiting for (the
// out-edges of owner in the wait-for graph), sorted and de-duplicated.
func (m *Manager) WaitsFor(owner Owner) []Owner {
	m.mu.Lock()
	defer m.mu.Unlock()
	set := make(map[Owner]struct{})
	if os := m.owners[owner]; os != nil {
		for _, w := range os.waits {
			for _, e := range waiterEdges(w) {
				set[e.to] = struct{}{}
			}
		}
	}
	out := make([]Owner, 0, len(set))
	for o := range set {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Dump returns a human-readable description of the lock table (for
// debugging): every tag with its granted locks and wait queue.
func (m *Manager) Dump() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	objs := make([]*lockObj, 0, len(m.locks))
	for _, o := range m.locks {
		objs = append(objs, o)
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].tag.String() < objs[j].tag.String() })
	var b strings.Builder
	for _, o := range objs {
		fmt.Fprintf(&b, "%v:\n", o.tag)
		owners := make([]Owner, 0, len(o.holders))
		for ow := range o.holders {
			owners = append(owners, ow)
		}
		sort.Slice(owners, func(i, j int) bool { return owners[i] < owners[j] })
		for _, ow := range owners {
			h := o.holders[ow]
			for md := Mode(1); md < numModes; md++ {
				if h[md] > 0 {
					fmt.Fprintf(&b, "  granted owner %d %v x%d\n", ow, md, h[md])
				}
			}
		}
		for i, w := range o.queue {
			fmt.Fprintf(&b, "  waiting[%d] owner %d %v\n", i, w.owner, w.mode)
		}
	}
	return b.String()
}

// --- internals (all require m.mu) ---

func (m *Manager) obj(tag Tag) *lockObj {
	o := m.locks[tag]
	if o == nil {
		o = &lockObj{tag: tag, holders: make(map[Owner]*modeCounts)}
		m.locks[tag] = o
	}
	return o
}

func (m *Manager) owner(owner Owner) *ownerState {
	os := m.owners[owner]
	if os == nil {
		os = &ownerState{held: make(map[Tag]*lockObj)}
		m.owners[owner] = os
	}
	return os
}

func (m *Manager) maybeFree(o *lockObj) {
	if len(o.holders) == 0 && len(o.queue) == 0 && m.locks[o.tag] == o {
		delete(m.locks, o.tag)
	}
}

func (m *Manager) maybeFreeOwner(owner Owner, os *ownerState) {
	if len(os.held) == 0 && len(os.waits) == 0 {
		delete(m.owners, owner)
	}
}

// tryGrantLocked grants (owner, mode) on o if possible without waiting.
// Otherwise it returns the queue position the request would wait at.
func (m *Manager) tryGrantLocked(o *lockObj, owner Owner, mode Mode) (pos int, granted bool) {
	h := o.holders[owner]
	if h != nil && h[mode] > 0 {
		m.grant(o, owner, mode)
		return 0, true
	}
	pos = len(o.queue)
	if h != nil {
		pos = 0
		for pos < len(o.queue) && o.queue[pos].holder {
			pos++
		}
	}
	if !o.conflictsGranted(owner, mode) && !o.conflictsQueue(owner, mode, pos) {
		m.grant(o, owner, mode)
		return 0, true
	}
	return pos, false
}

func (m *Manager) grant(o *lockObj, owner Owner, mode Mode) {
	h := o.holders[owner]
	if h == nil {
		h = new(modeCounts)
		o.holders[owner] = h
	}
	h[mode]++
	o.total[mode]++
	m.owner(owner).held[o.tag] = o
}

func (m *Manager) resolve(w *waiter, err error) {
	w.resolved = true
	w.err = err
	close(w.done)
	os := m.owners[w.owner]
	if os == nil {
		return
	}
	for i, x := range os.waits {
		if x == w {
			os.waits = append(os.waits[:i], os.waits[i+1:]...)
			break
		}
	}
}

// removeWaiter takes an unresolved waiter out of its queue (cancellation or
// deadlock victim) and wakes whoever became grantable.
func (m *Manager) removeWaiter(w *waiter) {
	w.obj.removeFromQueue(w)
	m.resolve(w, nil) // the caller returns its own error
	if os := m.owners[w.owner]; os != nil {
		m.maybeFreeOwner(w.owner, os)
	}
	m.processQueue(w.obj)
	m.maybeFree(w.obj)
}

// processQueue grants every waiter of o that has become grantable.
func (m *Manager) processQueue(o *lockObj) {
	for i := 0; i < len(o.queue); {
		w := o.queue[i]
		if o.conflictsGranted(w.owner, w.mode) || o.conflictsQueue(w.owner, w.mode, i) {
			i++
			continue
		}
		o.queue = append(o.queue[:i], o.queue[i+1:]...)
		m.grant(o, w.owner, w.mode)
		m.resolve(w, nil)
	}
}

func (o *lockObj) removeFromQueue(w *waiter) {
	for i, x := range o.queue {
		if x == w {
			o.queue = append(o.queue[:i], o.queue[i+1:]...)
			return
		}
	}
}

func (o *lockObj) conflictsGranted(owner Owner, mode Mode) bool {
	h := o.holders[owner]
	for b := Mode(1); b < numModes; b++ {
		if !Conflicts(mode, b) {
			continue
		}
		n := o.total[b]
		if h != nil {
			n -= h[b]
		}
		if n > 0 {
			return true
		}
	}
	return false
}

func (o *lockObj) conflictsQueue(owner Owner, mode Mode, upto int) bool {
	for _, w := range o.queue[:upto] {
		if w.owner != owner && Conflicts(mode, w.mode) {
			return true
		}
	}
	return false
}

// --- deadlock detection ---

type edge struct {
	w  *waiter
	to Owner
}

// waiterEdges returns the wait-for edges of a single waiting request.
func waiterEdges(w *waiter) []edge {
	o := w.obj
	var out []edge
	seen := make(map[Owner]bool)
	for ow, h := range o.holders {
		if ow == w.owner {
			continue
		}
		for b := Mode(1); b < numModes; b++ {
			if h[b] > 0 && Conflicts(w.mode, b) {
				out = append(out, edge{w, ow})
				seen[ow] = true
				break
			}
		}
	}
	for _, x := range o.queue {
		if x == w {
			break
		}
		if x.owner != w.owner && !seen[x.owner] && Conflicts(w.mode, x.mode) {
			out = append(out, edge{w, x.owner})
			seen[x.owner] = true
		}
	}
	return out
}

// findCycle looks for a wait-for cycle that starts with waiter w and leads
// back to w's owner. It returns the edges of the cycle, or nil.
func (m *Manager) findCycle(w *waiter) []edge {
	start := w.owner
	visited := map[Owner]bool{start: true}
	var path []edge
	var dfs func(es []edge) bool
	dfs = func(es []edge) bool {
		for _, e := range es {
			if e.to == start {
				path = append(path, e)
				return true
			}
			if visited[e.to] {
				continue
			}
			visited[e.to] = true
			path = append(path, e)
			var next []edge
			if os := m.owners[e.to]; os != nil {
				for _, x := range os.waits {
					next = append(next, waiterEdges(x)...)
				}
			}
			if dfs(next) {
				return true
			}
			path = path[:len(path)-1]
		}
		return false
	}
	if dfs(waiterEdges(w)) {
		return path
	}
	return nil
}

func formatCycle(cycle []edge) string {
	var b strings.Builder
	for i, e := range cycle {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "Owner %d waits for %v on %v; blocked by owner %d.", e.w.owner, e.w.mode, e.w.obj.tag, e.to)
	}
	return b.String()
}

// checkInvariants verifies internal consistency; used by tests.
func (m *Manager) checkInvariants() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for tag, o := range m.locks {
		if o.tag != tag {
			return fmt.Errorf("tag mismatch %v vs %v", o.tag, tag)
		}
		var sum modeCounts
		for ow, h := range o.holders {
			if *h == (modeCounts{}) {
				return fmt.Errorf("%v: empty holder entry for owner %d", tag, ow)
			}
			for md := range h {
				sum[md] += h[md]
			}
			if os := m.owners[ow]; os == nil || os.held[tag] != o {
				return fmt.Errorf("%v: owner %d missing held entry", tag, ow)
			}
			for ow2, h2 := range o.holders {
				if ow2 == ow {
					continue
				}
				for a := Mode(1); a < numModes; a++ {
					for b := Mode(1); b < numModes; b++ {
						if h[a] > 0 && h2[b] > 0 && Conflicts(a, b) {
							return fmt.Errorf("%v: owner %d holds %v and owner %d holds %v", tag, ow, a, ow2, b)
						}
					}
				}
			}
		}
		if sum != o.total {
			return fmt.Errorf("%v: totals %v != sum %v", tag, o.total, sum)
		}
		for i, w := range o.queue {
			if w.resolved {
				return fmt.Errorf("%v: resolved waiter in queue", tag)
			}
			if !o.conflictsGranted(w.owner, w.mode) && !o.conflictsQueue(w.owner, w.mode, i) {
				return fmt.Errorf("%v: grantable waiter owner %d %v left waiting", tag, w.owner, w.mode)
			}
		}
		if len(o.holders) == 0 && len(o.queue) == 0 {
			return fmt.Errorf("%v: empty lock object not freed", tag)
		}
	}
	for ow, os := range m.owners {
		if len(os.held) == 0 && len(os.waits) == 0 {
			return fmt.Errorf("owner %d: empty state not freed", ow)
		}
		for tag, o := range os.held {
			if m.locks[tag] != o || o.holders[ow] == nil {
				return fmt.Errorf("owner %d: stale held entry %v", ow, tag)
			}
		}
	}
	return nil
}
