package txn

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/access/btree"
	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn/clog"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// Batch sizes of the XID and OID limits logged ahead of allocation
// (PostgreSQL's VAR_OID_PREFETCH).
const (
	XIDBatch = 8192
	OIDBatch = 8192
)

// MaxOID is the largest OID AllocOID hands out.
const MaxOID = math.MaxUint32 - 1

var (
	// ErrFailed is returned (wrapped, together with the cause) once the
	// manager hit an error it cannot recover from (a failed WAL flush of
	// a commit record: the commit's fate is unknown). The process must be
	// restarted, which runs crash recovery (PostgreSQL PANICs here).
	ErrFailed = errors.New("txn: transaction manager failed, restart required")
	// ErrNotActive is returned by operations on a transaction that has
	// already committed or aborted.
	ErrNotActive = errors.New("txn: transaction is not active")
	// ErrOIDsExhausted is returned by AllocOID when no OIDs are left (OID
	// wraparound is not supported).
	ErrOIDsExhausted = errors.New("txn: OIDs exhausted")
	// ErrCIDOverflow is returned when a transaction runs out of command
	// ids.
	ErrCIDOverflow = errors.New("txn: cannot have more than 2^32-1 commands in a transaction")
	// ErrInFailedTransaction is wrapped (in an error coded
	// errs.InFailedSQLTransaction, 25P02) by operations on a transaction
	// in the InError state.
	ErrInFailedTransaction = errors.New("current transaction is aborted, commands ignored until end of transaction block")
	// ErrRolledBack is wrapped (in an error coded errs.TransactionRollback)
	// by Commit of a transaction in the InError state, which aborts it.
	ErrRolledBack = errors.New("transaction rolled back because a statement failed")
)

var _ xlog.IDSource = (*Manager)(nil)

// Locker is the part of the lock manager (package lock) used here;
// *lock.Manager implements it.
type Locker interface {
	Acquire(ctx context.Context, owner lock.Owner, tag lock.Tag, mode lock.Mode) error
	Release(owner lock.Owner, tag lock.Tag, mode lock.Mode) error
	ReleaseAll(owner lock.Owner)
}

// Manager is the transaction manager: it assigns transaction ids and OIDs,
// keeps the set of running transactions (PostgreSQL's procarray), takes
// snapshots, and commits and aborts transactions through the commit log.
// It is safe for concurrent use. See the package documentation.
type Manager struct {
	e     *xlog.Engine
	clog  *clog.CLOG
	locks Locker

	// xidGenMu serializes XID assignment (PostgreSQL's XidGenLock). The
	// XID limit log record, its flush and commit-log extension happen
	// under it, but never under procMu.
	xidGenMu sync.Mutex
	xidLimit uint64 // guarded by xidGenMu

	// procMu guards the running set (PostgreSQL's ProcArrayLock).
	// nextXID is written with both xidGenMu and procMu held, so holding
	// either is enough to read it.
	procMu  sync.Mutex
	nextXID uint64
	running map[uint64]*Txn   // XID -> transaction
	active  map[*Txn]struct{} // every active transaction

	oidMu    sync.Mutex
	nextOID  uint64 // guarded by oidMu
	oidLimit uint64 // guarded by oidMu

	nextOwner atomic.Uint64

	failMu  sync.Mutex
	failErr error
}

// NewManager returns a transaction manager for e, which must have been
// opened with the resource managers of this package registered (see
// RegisterRM and Open). It opens the commit log (creating it if needed),
// continues XID and OID assignment after e.RecoveredNextXID and
// e.RecoveredNextOID, and installs itself as e's IDSource. locks is the
// lock manager (usually a *lock.Manager).
func NewManager(e *xlog.Engine, locks Locker) (*Manager, error) {
	if locks == nil {
		return nil, errors.New("txn: nil lock manager")
	}
	c, err := clog.Open(e)
	if err != nil {
		return nil, err
	}
	next := max(e.RecoveredNextXID(), FirstNormalXID)
	oid := uint64(max(e.RecoveredNextOID(), xlog.DefaultFirstOID))
	m := &Manager{
		e:        e,
		clog:     c,
		locks:    locks,
		xidLimit: next, // the first assignment logs a limit
		nextXID:  next,
		running:  map[uint64]*Txn{},
		active:   map[*Txn]struct{}{},
		nextOID:  oid,
		oidLimit: oid,
	}
	e.SetIDSource(m)
	return m, nil
}

// Options configures Open.
type Options struct {
	// Engine configures the xlog engine. The heap and transaction
	// resource managers are added to Engine.Registry (a new registry if
	// nil) unless already registered.
	Engine xlog.Options
	// Locks is the lock manager; a new lock.Manager with default options
	// if nil.
	Locks Locker
}

// Open opens (creating or crash-recovering) the database cluster in dir:
// it registers the heap, btree, xact and clog resource managers, opens the
// xlog engine (which replays the WAL if needed) and returns a ready
// transaction manager. Close the manager (which closes the engine) at
// shutdown.
func Open(fsys vfs.FS, dir string, opts Options) (*Manager, error) {
	reg := opts.Engine.Registry
	if reg == nil {
		reg = xlog.NewRegistry()
		opts.Engine.Registry = reg
	}
	if reg.Lookup(xlog.RMHeap) == nil {
		if err := heap.RegisterRM(reg); err != nil {
			return nil, err
		}
	}
	if reg.Lookup(xlog.RMBtree) == nil {
		if err := btree.RegisterRM(reg); err != nil {
			return nil, err
		}
	}
	if reg.Lookup(xlog.RMXact) == nil {
		if err := reg.Register(xlog.RMXact, XactRM{}); err != nil {
			return nil, err
		}
	}
	if reg.Lookup(xlog.RMClog) == nil {
		if err := clog.RegisterRM(reg); err != nil {
			return nil, err
		}
	}
	e, err := xlog.Open(fsys, dir, opts.Engine)
	if err != nil {
		return nil, err
	}
	locks := opts.Locks
	if locks == nil {
		locks = lock.NewManager(lock.Options{})
	}
	m, err := NewManager(e, locks)
	if err != nil {
		e.Close()
		return nil, err
	}
	return m, nil
}

// Close shuts the engine down cleanly (shutdown checkpoint). No
// transaction may be active or start concurrently.
func (m *Manager) Close() error { return m.e.Close() }

// Engine returns the xlog engine.
func (m *Manager) Engine() *xlog.Engine { return m.e }

// CLOG returns the commit log.
func (m *Manager) CLOG() *clog.CLOG { return m.clog }

// Locks returns the lock manager.
func (m *Manager) Locks() Locker { return m.locks }

// Err returns the error that made the manager fail (wrapping ErrFailed),
// or nil.
func (m *Manager) Err() error {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	return m.failErr
}

func (m *Manager) fail(err error) error {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	if m.failErr == nil {
		m.failErr = fmt.Errorf("%w: %w", ErrFailed, err)
	}
	return m.failErr
}

// NextXID returns an XID limit no assigned XID reaches (xlog.IDSource; it
// is recorded in checkpoints). Like PostgreSQL's nextOid in checkpoints it
// is the logged limit, not the next XID, so that XIDs handed out after the
// checkpoint are covered even if their limit record precedes the
// checkpoint's redo pointer.
func (m *Manager) NextXID() uint64 {
	m.xidGenMu.Lock()
	defer m.xidGenMu.Unlock()
	return m.xidLimit
}

// NextOID returns the OID limit (xlog.IDSource; see NextXID).
func (m *Manager) NextOID() uint32 {
	m.oidMu.Lock()
	defer m.oidMu.Unlock()
	return uint32(min(m.oidLimit, math.MaxUint32))
}

// logLimit inserts and flushes an RMXact limit record.
func (m *Manager) logLimit(info uint8, limit uint64) error {
	end, err := m.e.Insert(&wal.Record{RM: xlog.RMXact, Info: info, Data: u64(limit)}, nil)
	if err == nil {
		err = m.e.Flush(end)
	}
	return err
}

// AllocOID returns a new OID (PostgreSQL's GetNewObjectId). OIDs are
// never reused, even after a crash: before OIDs are handed out, a limit
// record covering the next OIDBatch OIDs is WAL-logged and flushed.
// Uniqueness within a catalog is the caller's business (as in PostgreSQL).
func (m *Manager) AllocOID() (uint32, error) {
	if err := m.Err(); err != nil {
		return 0, err
	}
	m.oidMu.Lock()
	defer m.oidMu.Unlock()
	if m.nextOID > MaxOID {
		return 0, ErrOIDsExhausted
	}
	if m.nextOID >= m.oidLimit {
		limit := min(m.nextOID+OIDBatch, MaxOID+1)
		if err := m.logLimit(InfoNextOID, limit); err != nil {
			return 0, fmt.Errorf("txn: log OID limit: %w", err)
		}
		m.oidLimit = limit
	}
	oid := m.nextOID
	m.nextOID++
	return uint32(oid), nil
}

// assignXID assigns the next XID to t and adds it to the running set.
func (m *Manager) assignXID(t *Txn) (uint64, error) {
	m.xidGenMu.Lock()
	defer m.xidGenMu.Unlock()
	xid := m.nextXID
	if xid >= m.xidLimit {
		limit := xid + XIDBatch
		if err := m.logLimit(InfoNextXID, limit); err != nil {
			return 0, fmt.Errorf("txn: log XID limit: %w", err)
		}
		m.xidLimit = limit
	}
	// The commit-log page must exist (and its creation be logged)
	// before the XID appears in any record.
	if err := m.clog.Extend(xid); err != nil {
		return 0, err
	}
	m.procMu.Lock()
	m.nextXID = xid + 1
	m.running[xid] = t
	t.xid.Store(xid)
	m.procMu.Unlock()
	return xid, nil
}

// IsInProgress reports whether xid is running (PostgreSQL's
// TransactionIdIsInProgress). It takes only the procarray mutex.
func (m *Manager) IsInProgress(xid uint64) bool {
	m.procMu.Lock()
	_, ok := m.running[xid]
	m.procMu.Unlock()
	return ok
}

// DidCommit reports whether xid committed (PostgreSQL's
// TransactionIdDidCommit). Callers that are not using a snapshot must
// check IsInProgress first: the commit-log bit is set shortly before the
// commit record is flushed and the transaction leaves the running set.
func (m *Manager) DidCommit(xid uint64) (bool, error) {
	switch xid {
	case InvalidXID:
		return false, nil
	case BootstrapXID, FrozenXID:
		return true, nil
	}
	s, err := m.clog.Status(xid)
	return s == clog.Committed, err
}

// DidAbort reports whether xid aborted: it finished without committing
// (explicit abort or crash). False for running transactions.
func (m *Manager) DidAbort(xid uint64) (bool, error) {
	if xid < FirstNormalXID {
		return xid == InvalidXID, nil
	}
	if m.IsInProgress(xid) {
		return false, nil
	}
	ok, err := m.DidCommit(xid)
	return !ok && err == nil, err
}

// XidStatus is the combined status of a transaction id.
type XidStatus int

const (
	// XidInProgress: the transaction is running.
	XidInProgress XidStatus = iota
	// XidCommitted: the transaction committed.
	XidCommitted
	// XidAborted: the transaction aborted or crashed.
	XidAborted
)

// String returns the status name.
func (s XidStatus) String() string {
	switch s {
	case XidInProgress:
		return "in progress"
	case XidCommitted:
		return "committed"
	case XidAborted:
		return "aborted"
	}
	return fmt.Sprintf("XidStatus(%d)", int(s))
}

// Status returns the status of xid, checking the running set before the
// commit log.
func (m *Manager) Status(xid uint64) (XidStatus, error) {
	if xid >= FirstNormalXID && m.IsInProgress(xid) {
		return XidInProgress, nil
	}
	ok, err := m.DidCommit(xid)
	if err != nil {
		return XidAborted, err
	}
	if ok {
		return XidCommitted, nil
	}
	return XidAborted, nil
}

// takeSnapshot builds a snapshot of the running set and records its xmin
// as t's xmin if setXmin.
func (m *Manager) takeSnapshot(t *Txn, setXmin bool) *Snapshot {
	m.procMu.Lock()
	xmax := m.nextXID
	xip := make([]uint64, 0, len(m.running))
	xmin := xmax
	for x := range m.running {
		xip = append(xip, x)
		xmin = min(xmin, x)
	}
	if setXmin && t != nil {
		t.xmin = xmin
	}
	m.procMu.Unlock()
	slices.Sort(xip)
	s := &Snapshot{Xmin: xmin, Xmax: xmax, Xip: xip, txn: t}
	if t != nil {
		s.CurXID = t.XID()
	}
	return s
}

// OldestXmin returns an XID below which every transaction has finished and
// no active snapshot considers any of them running (PostgreSQL's
// GetOldestNonRemovableTransactionId; for VACUUM).
func (m *Manager) OldestXmin() uint64 {
	m.procMu.Lock()
	defer m.procMu.Unlock()
	oldest := m.nextXID
	for x := range m.running {
		oldest = min(oldest, x)
	}
	for t := range m.active {
		if t.xmin != 0 {
			oldest = min(oldest, t.xmin)
		}
	}
	return oldest
}

// NextXIDToAssign returns the XID the next assignment will hand out.
func (m *Manager) NextXIDToAssign() uint64 {
	m.procMu.Lock()
	defer m.procMu.Unlock()
	return m.nextXID
}

// WaitForXact waits until transaction xid has finished (PostgreSQL's
// XactLockTableWait): it acquires and immediately releases a Share lock on
// lock.TransactionTag(xid) on behalf of t, so the lock manager detects
// deadlocks among waiters (returning an error wrapping lock.ErrDeadlock).
// It returns ctx.Err() if ctx is done first. Waiting for t's own XID is an
// error.
func (m *Manager) WaitForXact(ctx context.Context, t *Txn, xid uint64) error {
	if t == nil {
		return errors.New("txn: WaitForXact without a transaction")
	}
	if xid == t.XID() && xid != InvalidXID {
		return errors.New("txn: transaction cannot wait for itself")
	}
	tag := lock.TransactionTag(xid)
	for xid >= FirstNormalXID && m.IsInProgress(xid) {
		if err := m.locks.Acquire(ctx, t.owner, tag, lock.Share); err != nil {
			return err
		}
		if err := m.locks.Release(t.owner, tag, lock.Share); err != nil {
			return err
		}
		if !m.IsInProgress(xid) {
			return nil
		}
		// The XID was assigned but its owner has not taken its lock
		// yet: retry shortly.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	return nil
}

// HeapVisibility returns a heap.Visibility for scans of rel with snapshot
// s; see the type.
func (m *Manager) HeapVisibility(rel *heap.Relation, s *Snapshot) *HeapVisibility {
	return NewHeapVisibility(rel, s, m)
}
