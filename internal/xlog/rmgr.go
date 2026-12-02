package xlog

import (
	"fmt"
	"sync"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/wal"
)

// Resource manager ids (wal.Record.RM). As in PostgreSQL's rmgrlist.h the
// infrastructure managers come first; the numbers are part of the on-disk
// WAL format and must never be reused or renumbered.
//
//	0        RMXLog   checkpoints and standalone full-page images (built in)
//	1        RMXact   transaction commit/abort
//	2        RMSmgr   relation file create/truncate/drop (built in)
//	3        RMClog   commit log pages
//	4        RMHeap   heap tuples
//	5        RMBtree  B+tree indexes
//	6..127   reserved for future built-in resource managers
//	128..255 RMCustomFirst..: free for tests and experiments
const (
	RMXLog  uint8 = 0
	RMXact  uint8 = 1
	RMSmgr  uint8 = 2
	RMClog  uint8 = 3
	RMHeap  uint8 = 4
	RMBtree uint8 = 5
	// RMCustomFirst is the first id not reserved for built-in resource
	// managers.
	RMCustomFirst uint8 = 128
)

// ResourceManager replays the WAL records of one resource manager id.
type ResourceManager interface {
	// Name returns a short name for messages ("heap", "btree", ...).
	Name() string
	// Redo applies rec, which starts at LSN start and ends at end, during
	// recovery. Page changes must go through rc.ReadBufferForRedo (and
	// rc.FinishRedo), which make redo idempotent and restore full-page
	// images. Redo is called by a single goroutine, in log order.
	Redo(rc *RedoContext, rec *wal.Record, start, end page.LSN) error
}

// Registry maps resource manager ids to their implementations. The zero
// value is not usable; create one with NewRegistry. It is safe for
// concurrent use.
type Registry struct {
	mu  sync.RWMutex
	rms [256]ResourceManager
}

// NewRegistry returns a registry containing only the built-in resource
// managers RMXLog and RMSmgr.
func NewRegistry() *Registry {
	r := &Registry{}
	r.rms[RMXLog] = xlogRM{}
	r.rms[RMSmgr] = smgrRM{}
	return r
}

// Register installs rm for id. It fails if id is already registered
// (including the built-in RMXLog and RMSmgr).
func (r *Registry) Register(id uint8, rm ResourceManager) error {
	if rm == nil {
		return fmt.Errorf("xlog: register rmgr %d: nil resource manager", id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if old := r.rms[id]; old != nil {
		return fmt.Errorf("xlog: rmgr id %d already registered (%s)", id, old.Name())
	}
	r.rms[id] = rm
	return nil
}

// Lookup returns the resource manager registered for id, or nil.
func (r *Registry) Lookup(id uint8) ResourceManager {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.rms[id]
}
