package vfs

import (
	"fmt"
	"slices"
	"sync"
)

// Op identifies a file system operation, for fault injection.
type Op int

// Operations that can be intercepted by a FaultHook.
const (
	OpOpen     Op = iota + 1 // FS.OpenFile
	OpRead                   // File.ReadAt
	OpWrite                  // File.WriteAt
	OpSync                   // File.Sync
	OpTruncate               // File.Truncate
	OpSize                   // File.Size
	OpRemove                 // FS.Remove
	OpRename                 // FS.Rename (name is the old name)
	OpMkdir                  // FS.MkdirAll
	OpExists                 // FS.Exists
	OpList                   // FS.List
	OpSyncDir                // FS.SyncDir
)

var opNames = map[Op]string{
	OpOpen:     "open",
	OpRead:     "read",
	OpWrite:    "write",
	OpSync:     "sync",
	OpTruncate: "truncate",
	OpSize:     "size",
	OpRemove:   "remove",
	OpRename:   "rename",
	OpMkdir:    "mkdir",
	OpExists:   "exists",
	OpList:     "list",
	OpSyncDir:  "syncdir",
}

// String returns the lower-case name of the operation.
func (o Op) String() string {
	if s, ok := opNames[o]; ok {
		return s
	}
	return fmt.Sprintf("Op(%d)", int(o))
}

// FaultHook is consulted before every intercepted operation of a MemFS.
// name is the path the operation applies to (for File operations, the name
// the file was opened with). If the hook returns a non-nil error, the
// operation fails with that error and has no effect.
type FaultHook func(op Op, name string) error

// FailAfter returns a FaultHook that lets the first n matching operations
// succeed and fails every subsequent matching operation with an error
// wrapping ErrInjected. If no ops are given, every operation matches.
// Non-matching operations always succeed. The hook is safe for concurrent use.
func FailAfter(n int, ops ...Op) FaultHook {
	var (
		mu    sync.Mutex
		count int
	)
	return func(op Op, name string) error {
		if len(ops) > 0 && !slices.Contains(ops, op) {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		if count < n {
			count++
			return nil
		}
		return fmt.Errorf("%w: %s %s", ErrInjected, op, name)
	}
}
