// Package lock implements the heavyweight lock manager: table-level locks
// with PostgreSQL's eight lock modes, transaction-id locks used to wait for
// another transaction to finish, and deadlock detection.
//
// API contract (fixed; other packages are written against it):
//
//   - Locks are held by an Owner (one per transaction, assigned by the
//     transaction manager; not the XID, which is assigned lazily).
//   - Acquire blocks until the lock is granted, the context is cancelled
//     (returns ctx.Err()), or the waiter is chosen as a deadlock victim
//     (returns an error wrapping ErrDeadlock). Locks are re-entrant: an
//     owner may acquire the same (tag, mode) several times and must release
//     it as many times; an owner's own locks never conflict with each other.
//   - ReleaseAll drops every lock of an owner (at commit/abort) and wakes
//     waiters.
package lock

import (
	"fmt"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
)

// Mode is a lock mode, ordered as in PostgreSQL.
type Mode uint8

const (
	NoLock Mode = iota
	AccessShare
	RowShare
	RowExclusive
	ShareUpdateExclusive
	Share
	ShareRowExclusive
	Exclusive
	AccessExclusive
	numModes
)

var modeNames = [...]string{"NoLock", "AccessShareLock", "RowShareLock", "RowExclusiveLock",
	"ShareUpdateExclusiveLock", "ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", "AccessExclusiveLock"}

func (m Mode) String() string {
	if m < numModes {
		return modeNames[m]
	}
	return fmt.Sprintf("Mode(%d)", m)
}

// TagKind distinguishes lockable object kinds.
type TagKind uint8

const (
	// TagRelation locks a relation (table/index) identified by DB and Rel.
	TagRelation TagKind = iota + 1
	// TagTransaction locks a transaction id (XID). A transaction holds
	// Exclusive on its own XID until it ends; others wait for it by
	// acquiring Share.
	TagTransaction
	// TagTuple locks a single tuple (DB, Rel, Block, Offset); used to
	// queue row-lock waiters fairly, as in PostgreSQL.
	TagTuple
)

// Tag identifies a lockable object. Unused fields must be zero.
type Tag struct {
	Kind   TagKind
	DB     uint32
	Rel    uint32
	Block  uint32
	Offset uint16
	XID    uint64
}

// RelationTag returns the tag of relation rel in database db.
func RelationTag(db, rel uint32) Tag { return Tag{Kind: TagRelation, DB: db, Rel: rel} }

// TransactionTag returns the tag of transaction id xid.
func TransactionTag(xid uint64) Tag { return Tag{Kind: TagTransaction, XID: xid} }

// TupleTag returns the tag of tuple (block, offset) of relation rel.
func TupleTag(db, rel, block uint32, offset uint16) Tag {
	return Tag{Kind: TagTuple, DB: db, Rel: rel, Block: block, Offset: offset}
}

// Owner identifies a lock holder (a transaction).
type Owner uint64

// ErrDeadlock is returned (wrapped) by Acquire when the waiter was chosen
// to break a deadlock. It is an *errs.Error with SQLSTATE 40P01
// (errs.DeadlockDetected).
var ErrDeadlock error = errs.New(errs.DeadlockDetected, "deadlock detected")

// Conflicts reports whether a lock in mode a conflicts with one in mode b
// held by a different owner (PostgreSQL's conflict table).
func Conflicts(a, b Mode) bool { return conflictTable[a]&(1<<b) != 0 }

var conflictTable = [numModes]uint16{
	NoLock:               0,
	AccessShare:          1 << AccessExclusive,
	RowShare:             1<<Exclusive | 1<<AccessExclusive,
	RowExclusive:         1<<Share | 1<<ShareRowExclusive | 1<<Exclusive | 1<<AccessExclusive,
	ShareUpdateExclusive: 1<<ShareUpdateExclusive | 1<<Share | 1<<ShareRowExclusive | 1<<Exclusive | 1<<AccessExclusive,
	Share:                1<<RowExclusive | 1<<ShareUpdateExclusive | 1<<ShareRowExclusive | 1<<Exclusive | 1<<AccessExclusive,
	ShareRowExclusive:    1<<RowExclusive | 1<<ShareUpdateExclusive | 1<<Share | 1<<ShareRowExclusive | 1<<Exclusive | 1<<AccessExclusive,
	Exclusive:            1<<RowShare | 1<<RowExclusive | 1<<ShareUpdateExclusive | 1<<Share | 1<<ShareRowExclusive | 1<<Exclusive | 1<<AccessExclusive,
	AccessExclusive:      1<<AccessShare | 1<<RowShare | 1<<RowExclusive | 1<<ShareUpdateExclusive | 1<<Share | 1<<ShareRowExclusive | 1<<Exclusive | 1<<AccessExclusive,
}

// Options configures a Manager.
type Options struct {
	// DeadlockTimeout is how long a waiter sleeps before running deadlock
	// detection (PostgreSQL's deadlock_timeout). Default 50ms.
	DeadlockTimeout time.Duration
}
