// Command s1mp0ld will be the database server (PostgreSQL wire protocol,
// milestone M6). Until then it is a small durability demo through the SQL
// layer: it opens (creating or crash-recovering) the database in a data
// directory, creates a table on first use, inserts rows in one
// transaction, prints the row count and shuts down cleanly. Use the
// embedded shell cmd/s1mp0l on the same directory to query the data.
//
// Usage:
//
//	go run ./cmd/s1mp0ld [-D datadir] [-rows n]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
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
	db, err := session.Open(vfs.NewOS(), dir, catalog.Options{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	s := db.NewSession()
	defer s.Close()
	ctx := context.Background()
	res, err := s.Exec(ctx, "CREATE TABLE IF NOT EXISTS demo (id bigint PRIMARY KEY, note text NOT NULL)")
	if err != nil {
		return err
	}
	if len(res[0].Notices) == 0 {
		fmt.Println("created table demo")
	}
	before, err := countRows(ctx, s)
	if err != nil {
		return err
	}
	if rows > 0 {
		var b strings.Builder
		b.WriteString("INSERT INTO demo VALUES ")
		for i := 0; i < rows; i++ {
			if i > 0 {
				b.WriteString(", ")
			}
			id := before + i
			fmt.Fprintf(&b, "(%d, 'row %d')", id, id)
		}
		// One autocommit statement: durable once Exec returns.
		if _, err := s.Exec(ctx, b.String()); err != nil {
			return err
		}
	}
	after, err := countRows(ctx, s)
	if err != nil {
		return err
	}
	fmt.Printf("inserted %d rows; table demo now has %d rows (data directory %s)\n", rows, after, dir)
	return nil
}

// countRows counts the rows of demo (aggregates arrive in M8).
func countRows(ctx context.Context, s *session.Session) (int, error) {
	r, err := s.Query(ctx, "SELECT id FROM demo")
	if err != nil {
		return 0, err
	}
	return len(r.Rows), nil
}
