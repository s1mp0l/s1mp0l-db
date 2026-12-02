package buffer

import (
	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
)

// LockMode is a buffer content lock mode.
type LockMode int

const (
	// LockShared allows reading the page (and setting hint bits with
	// MarkDirtyHint). Multiple holders are allowed.
	LockShared LockMode = iota + 1
	// LockExclusive allows modifying the page.
	LockExclusive
)

// Buffer is a handle representing one pin on a buffer of the pool. It is
// returned by ReadBuffer, ExtendRel and Clone, and must be released exactly
// once with Release (or UnlockRelease). A handle also tracks the content
// lock taken through it. A handle must not be used by several goroutines
// concurrently; use Clone to give another goroutine its own pin.
type Buffer struct {
	pool     *Pool
	d        *desc
	mode     LockMode // content lock held through this handle, 0 if none
	released bool
}

func (b *Buffer) checkPinned() {
	if b.released {
		panic("buffer: use of released buffer")
	}
}

// Tag returns the page held by the buffer.
func (b *Buffer) Tag() Tag {
	b.checkPinned()
	// The tag cannot change while the buffer is pinned.
	return b.d.tag
}

// Block returns the block number of the page held by the buffer.
func (b *Buffer) Block() page.BlockNumber { return b.Tag().Block }

// Page returns the page contents. The slice aliases the shared buffer: it
// is valid only while the buffer is pinned, may be read only under a
// content lock and modified only under an exclusive content lock (or, for
// hint bits, a share lock; see MarkDirtyHint).
func (b *Buffer) Page() page.Page {
	b.checkPinned()
	return b.d.data
}

// Lock acquires the buffer's content lock in the given mode. It panics if
// this handle already holds the lock.
func (b *Buffer) Lock(mode LockMode) {
	b.checkPinned()
	if b.mode != 0 {
		panic("buffer: content lock already held by this handle")
	}
	switch mode {
	case LockShared:
		b.d.content.RLock()
	case LockExclusive:
		b.d.content.Lock()
	default:
		panic("buffer: invalid lock mode")
	}
	b.mode = mode
}

// Unlock releases the content lock held through this handle.
func (b *Buffer) Unlock() {
	b.checkPinned()
	switch b.mode {
	case LockShared:
		b.d.content.RUnlock()
	case LockExclusive:
		b.d.content.Unlock()
	default:
		panic("buffer: Unlock of buffer not locked by this handle")
	}
	b.mode = 0
}

// LockMode returns the content lock mode held through this handle, or 0.
func (b *Buffer) LockMode() LockMode { return b.mode }

// MarkDirty marks the buffer as modified, so that it is written before
// being evicted and by the next checkpoint. The caller must hold the
// content lock in exclusive mode (it panics otherwise) and, once the WAL
// exists, must have set the page LSN to that of the WAL record describing
// the change.
func (b *Buffer) MarkDirty() {
	b.checkPinned()
	if b.mode != LockExclusive {
		panic("buffer: MarkDirty without exclusive content lock")
	}
	b.markDirty()
}

// MarkDirtyHint marks the buffer as modified by a change that need not be
// WAL-logged and may be lost without harm, such as MVCC hint bits. Only a
// share content lock is required (it panics if none is held). Since other
// share-lock holders and concurrent writes may read the page meanwhile,
// such changes must be made with atomic operations or be otherwise
// race-free in Go's memory model, and must never change the page LSN.
//
// If the pool has an Options.HintWAL hook (torn-page protection for
// hint-only changes, PostgreSQL's wal_log_hints), MarkDirtyHint delegates
// to it; the hook may WAL-log a full-page image (changing the page LSN,
// which requires the exclusive lock) or decline to mark the buffer dirty.
// An error from the hook is returned and the buffer is not marked dirty;
// the hint change then stays in memory only and may be lost, which is
// harmless.
func (b *Buffer) MarkDirtyHint() error {
	b.checkPinned()
	if b.mode == 0 {
		panic("buffer: MarkDirtyHint without content lock")
	}
	if h := b.pool.hintWAL; h != nil {
		return h(b, b.markDirty)
	}
	b.markDirty()
	return nil
}

func (b *Buffer) markDirty() {
	d := b.d
	d.mu.Lock()
	d.dirty = true
	d.justDirtied = true
	d.mu.Unlock()
}

// IsDirty reports whether the buffer has changes not yet written to disk.
func (b *Buffer) IsDirty() bool {
	b.checkPinned()
	b.d.mu.Lock()
	defer b.d.mu.Unlock()
	return b.d.dirty
}

// Clone returns a new handle with its own pin on the same buffer (and no
// content lock). Both handles must be released.
func (b *Buffer) Clone() *Buffer {
	b.checkPinned()
	b.d.mu.Lock()
	pinLocked(b.d)
	b.d.mu.Unlock()
	return b.pool.handle(b.d)
}

// Release unpins the buffer; the handle must not be used afterwards. It
// panics if the handle was already released or still holds the content
// lock.
func (b *Buffer) Release() {
	if b.released {
		panic("buffer: double release")
	}
	if b.mode != 0 {
		panic("buffer: Release while holding content lock")
	}
	b.released = true
	b.pool.unpin(b.d)
}

// UnlockRelease releases the content lock and then the pin.
func (b *Buffer) UnlockRelease() {
	b.Unlock()
	b.Release()
}
