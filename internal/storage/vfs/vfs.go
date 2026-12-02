// Package vfs abstracts the file system so that storage code can run against
// the real OS or against an in-memory, fault-injecting implementation used by
// crash tests.
package vfs

import (
	"errors"
	"io"
	"os"
)

// ErrInjected is returned by fault-injecting implementations when a
// configured fault fires.
var ErrInjected = errors.New("vfs: injected fault")

// File is an open file. All I/O is positional (ReadAt/WriteAt) so a File is
// safe for concurrent use by multiple goroutines.
type File interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	// Sync makes all previously written data durable.
	Sync() error
	// Truncate changes the size of the file.
	Truncate(size int64) error
	// Size returns the current size of the file in bytes.
	Size() (int64, error)
	// Name returns the path the file was opened with.
	Name() string
}

// FS is a file system.
type FS interface {
	// OpenFile opens a file; flag and perm have os.OpenFile semantics
	// (os.O_RDWR, os.O_CREATE, os.O_EXCL, os.O_TRUNC are supported).
	OpenFile(name string, flag int, perm os.FileMode) (File, error)
	// Remove deletes a file or an empty directory.
	Remove(name string) error
	// Rename atomically renames a file (durable after SyncDir of the parent).
	Rename(oldName, newName string) error
	// MkdirAll creates a directory and all missing parents.
	MkdirAll(path string, perm os.FileMode) error
	// Exists reports whether a file or directory exists.
	Exists(name string) (bool, error)
	// List returns the names (not paths) of the entries in a directory, sorted.
	List(dir string) ([]string, error)
	// SyncDir makes directory entries (create/rename/remove) durable.
	SyncDir(dir string) error
}
