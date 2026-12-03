package sqllogic

import (
	"path/filepath"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
)

// TestSQLLogic runs every testdata/*.slt file against a fresh in-memory
// database.
func TestSQLLogic(t *testing.T) {
	files, err := filepath.Glob("testdata/*.slt")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no test files")
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			t.Parallel()
			// The lock tracker lets the runner see lock waits (see Runner).
			opts := catalog.Options{Txn: txn.Options{Locks: NewLockTracker(lock.Options{})}}
			db, err := session.Open(vfs.NewMem(), "/db", opts)
			if err != nil {
				t.Fatal(err)
			}
			r := NewRunner(db)
			for _, err := range r.RunFile(f) {
				t.Error(err)
			}
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}
