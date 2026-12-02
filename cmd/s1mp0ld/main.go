// Command s1mp0ld is a small demonstration of the storage engine as of
// milestone M3: it opens (creating or crash-recovering) a database cluster
// in a data directory, creates a WAL-logged heap table on first use,
// inserts rows, makes them durable, prints the row count and shuts down
// cleanly. There is no SQL or network server yet.
//
// Usage:
//
//	go run ./cmd/s1mp0ld [-D datadir] [-rows n]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// demoRel is the relation file id of the demo table (the first OID
// available to user objects, as in PostgreSQL).
const demoRel = smgr.RelFileID(xlog.DefaultFirstOID)

var demoDesc = tuple.NewDesc(
	tuple.Attribute{Name: "id", Type: types.Int8, Typmod: -1},
	tuple.Attribute{Name: "note", Type: types.Text, Typmod: -1},
)

func main() {
	dir := flag.String("D", "s1mp0l-data", "data directory")
	rows := flag.Int("rows", 1000, "number of rows to insert")
	flag.Parse()
	if err := run(*dir, *rows); err != nil {
		fmt.Fprintln(os.Stderr, "s1mp0ld:", err)
		os.Exit(1)
	}
}

func run(dir string, rows int) (err error) {
	reg := xlog.NewRegistry()
	if err := heap.RegisterRM(reg); err != nil {
		return err
	}
	e, err := xlog.Open(vfs.NewOS(), dir, xlog.Options{Registry: reg})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, e.Close()) }()
	if e.Recovered() {
		fmt.Println("crash recovery performed")
	}

	exists, err := e.Smgr().Exists(demoRel, smgr.MainFork)
	if err != nil {
		return err
	}
	var r *heap.Relation
	if exists {
		r, err = heap.OpenLogged(e, demoRel, demoDesc)
	} else {
		fmt.Println("creating table")
		r, err = heap.CreateLogged(e, demoRel, demoDesc)
	}
	if err != nil {
		return err
	}

	before, err := count(r)
	if err != nil {
		return err
	}
	xid := e.RecoveredNextXID() // no transaction manager yet (M4)
	for i := 0; i < rows; i++ {
		id := int64(before + i)
		vals := []types.Datum{types.NewInt8(id), types.NewText(fmt.Sprintf("row %d", id))}
		if _, err := r.Insert(vals, xid, 0); err != nil {
			return err
		}
	}
	// Make the inserts durable ("commit").
	if err := e.Flush(e.Log().InsertLSN()); err != nil {
		return err
	}
	after, err := count(r)
	if err != nil {
		return err
	}
	fmt.Printf("inserted %d rows; table now has %d rows (data directory %s)\n", rows, after, dir)
	return nil
}

func count(r *heap.Relation) (int, error) {
	s, err := r.Scan(heap.SeeAll)
	if err != nil {
		return 0, err
	}
	n := 0
	for {
		_, _, err := s.Next()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
		n++
	}
}
