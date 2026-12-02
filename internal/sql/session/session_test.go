package session

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

func openDB(t testing.TB) *DB {
	t.Helper()
	db, err := Open(vfs.NewMem(), "/db", catalog.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func mustExec(t testing.TB, s *Session, sql string) *Result {
	t.Helper()
	res, err := s.Exec(context.Background(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	if len(res) == 0 {
		return nil
	}
	return res[len(res)-1]
}

func TestTagsAndColumns(t *testing.T) {
	db := openDB(t)
	s := db.NewSession()
	defer s.Close()
	cases := []struct{ sql, tag string }{
		{"CREATE TABLE t (a int, b varchar(5), c float8)", "CREATE TABLE"},
		{"INSERT INTO t VALUES (1, 'x', 1.5), (2, 'y', NULL), (3, NULL, 0)", "INSERT 0 3"},
		{"UPDATE t SET c = 2 WHERE a > 1", "UPDATE 2"},
		{"DELETE FROM t WHERE a = 3", "DELETE 1"},
		{"SELECT * FROM t", "SELECT 2"},
		{"VALUES (1), (2), (3)", "SELECT 3"},
		{"BEGIN", "BEGIN"},
		{"COMMIT", "COMMIT"},
		{"START TRANSACTION", "START TRANSACTION"},
		{"ROLLBACK", "ROLLBACK"},
		{"SET application_name = 'x'", "SET"},
		{"SHOW application_name", "SHOW"},
		{"EXPLAIN SELECT 1", "EXPLAIN"},
		{"DROP TABLE t", "DROP TABLE"},
	}
	for _, c := range cases {
		r := mustExec(t, s, c.sql)
		if r.Tag != c.tag {
			t.Errorf("%s: tag %q, want %q", c.sql, r.Tag, c.tag)
		}
	}
	mustExec(t, s, "CREATE TABLE t (a int, b varchar(5))")
	r := mustExec(t, s, "SELECT a, b, a + 1 AS c, 'x' FROM t")
	want := []Column{
		{Name: "a", Type: types.Int4, Typmod: -1, ColumnNum: 1},
		{Name: "b", Type: types.Varchar, Typmod: 5, ColumnNum: 2},
		{Name: "c", Type: types.Int4, Typmod: -1},
		{Name: "?column?", Type: types.Text, Typmod: -1},
	}
	if len(r.Columns) != len(want) || r.Rows == nil {
		t.Fatalf("columns %+v rows %v", r.Columns, r.Rows)
	}
	for i, c := range r.Columns {
		w := want[i]
		if c.Name != w.Name || c.Type != w.Type || c.Typmod != w.Typmod || c.ColumnNum != w.ColumnNum || (w.ColumnNum != 0) != (c.TableOID != 0) {
			t.Errorf("column %d: %+v, want %+v", i, c, w)
		}
	}
	// DML without RETURNING returns no row set; with RETURNING it does.
	if r := mustExec(t, s, "INSERT INTO t VALUES (1)"); r.ReturnsRows() {
		t.Error("INSERT without RETURNING returns rows")
	}
	if r := mustExec(t, s, "DELETE FROM t WHERE false RETURNING a"); !r.ReturnsRows() || len(r.Rows) != 0 || r.Tag != "DELETE 0" {
		t.Errorf("DELETE RETURNING: %+v", r)
	}
}

func TestTransactionStatus(t *testing.T) {
	db := openDB(t)
	s := db.NewSession()
	defer s.Close()
	ctx := context.Background()
	if s.Status() != TxIdle {
		t.Fatal("status")
	}
	mustExec(t, s, "BEGIN")
	if s.Status() != TxInBlock {
		t.Fatal("status in block")
	}
	if _, err := s.Exec(ctx, "SELECT 1/0"); errs.CodeOf(err) != "22012" {
		t.Fatalf("err %v", err)
	}
	if s.Status() != TxFailed {
		t.Fatal("status failed")
	}
	_, err := s.Exec(ctx, "SELECT 1")
	if errs.CodeOf(err) != errs.InFailedSQLTransaction {
		t.Fatalf("err %v", err)
	}
	if r := mustExec(t, s, "COMMIT"); r.Tag != "ROLLBACK" {
		t.Fatalf("COMMIT of a failed block: tag %q", r.Tag)
	}
	if s.Status() != TxIdle {
		t.Fatal("status after commit")
	}
	r := mustExec(t, s, "COMMIT")
	if len(r.Notices) != 1 || r.Notices[0].Severity != "WARNING" || r.Notices[0].Code != "25P01" {
		t.Fatalf("notices %+v", r.Notices)
	}
	mustExec(t, s, "BEGIN")
	r = mustExec(t, s, "BEGIN")
	if len(r.Notices) != 1 || r.Notices[0].Code != "25001" {
		t.Fatalf("notices %+v", r.Notices)
	}
	// Close rolls back an open block.
	mustExec(t, s, "CREATE TABLE gone (a int)")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := db.NewSession()
	defer s2.Close()
	if _, err := s2.Exec(ctx, "SELECT * FROM gone"); errs.CodeOf(err) != errs.UndefinedTable {
		t.Fatalf("err %v", err)
	}
}

// TestDeadlock runs two transactions that lock rows in opposite order:
// exactly one fails with 40P01, the other completes.
func TestDeadlock(t *testing.T) {
	db := openDB(t)
	setup := db.NewSession()
	mustExec(t, setup, "CREATE TABLE d (id int, v int); INSERT INTO d VALUES (1, 0), (2, 0)")
	setup.Close()
	a, b := db.NewSession(), db.NewSession()
	defer a.Close()
	defer b.Close()
	mustExec(t, a, "BEGIN; UPDATE d SET v = 1 WHERE id = 1")
	mustExec(t, b, "BEGIN; UPDATE d SET v = 2 WHERE id = 2")
	errc := make(chan error, 2)
	run := func(s *Session, id int) {
		_, err := s.Exec(context.Background(), fmt.Sprintf("UPDATE d SET v = 3 WHERE id = %d", id))
		if err != nil {
			// The victim's block is failed; ROLLBACK releases its locks
			// so that the other can finish.
			if _, rerr := s.Exec(context.Background(), "ROLLBACK"); rerr != nil {
				t.Error(rerr)
			}
		} else if _, cerr := s.Exec(context.Background(), "COMMIT"); cerr != nil {
			t.Error(cerr)
		}
		errc <- err
	}
	go run(a, 2)
	go run(b, 1)
	e1, e2 := <-errc, <-errc
	if (e1 == nil) == (e2 == nil) {
		t.Fatalf("want exactly one failure: %v / %v", e1, e2)
	}
	victim := e1
	if victim == nil {
		victim = e2
	}
	if errs.CodeOf(victim) != errs.DeadlockDetected {
		t.Fatalf("err %v", victim)
	}
}

// TestConcurrentIncrements runs concurrent read-modify-write updates in
// Read Committed: EvalPlanQual makes every increment count.
func TestConcurrentIncrements(t *testing.T) {
	db := openDB(t)
	setup := db.NewSession()
	defer setup.Close()
	mustExec(t, setup, "CREATE TABLE c (id int, n int); INSERT INTO c VALUES (1, 0), (2, 0)")
	const workers, iters = 4, 25
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := db.NewSession()
			defer s.Close()
			for i := 0; i < iters; i++ {
				// A transfer between the two rows plus a counter bump,
				// in one transaction; retry on deadlock.
				for {
					_, err := s.Exec(context.Background(),
						"BEGIN; UPDATE c SET n = n + 1 WHERE id = 1; UPDATE c SET n = n - 1 WHERE id = 2; COMMIT")
					if err == nil {
						break
					}
					if !errs.IsRetryable(err) {
						t.Error(err)
						return
					}
					s.Exec(context.Background(), "ROLLBACK")
				}
			}
		}()
	}
	wg.Wait()
	r := mustExec(t, setup, "SELECT n FROM c ORDER BY id")
	if got := fmt.Sprint(r.Rows[0][0].Int4(), r.Rows[1][0].Int4()); got != fmt.Sprint(workers*iters, -workers*iters) {
		t.Fatalf("counters %s", got)
	}
}

func TestExecScriptStopsAtError(t *testing.T) {
	db := openDB(t)
	s := db.NewSession()
	defer s.Close()
	res, err := s.Exec(context.Background(), "SELECT 1; SELECT x; SELECT 3")
	if len(res) != 1 || errs.CodeOf(err) != errs.UndefinedColumn {
		t.Fatalf("%d results, %v", len(res), err)
	}
	// A syntax error executes nothing.
	res, err = s.Exec(context.Background(), "CREATE TABLE z (a int); SELEC")
	if len(res) != 0 || errs.CodeOf(err) != errs.SyntaxError {
		t.Fatalf("%d results, %v", len(res), err)
	}
	if _, err := s.Exec(context.Background(), "SELECT * FROM z"); errs.CodeOf(err) != errs.UndefinedTable {
		t.Fatal(err)
	}
}

func TestConstraintErrorDetail(t *testing.T) {
	db := openDB(t)
	s := db.NewSession()
	defer s.Close()
	mustExec(t, s, "CREATE TABLE t (a int NOT NULL, b text CHECK (b <> 'x'))")
	_, err := s.Exec(context.Background(), "INSERT INTO t VALUES (1, 'x')")
	e, ok := err.(*errs.Error)
	if !ok || e.Code != "23514" || e.Detail != "Failing row contains (1, x)." {
		t.Fatalf("%#v", err)
	}
	if !strings.Contains(e.Message, `violates check constraint "t_b_check"`) {
		t.Fatal(e.Message)
	}
}
