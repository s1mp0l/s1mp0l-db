package session

import (
	"context"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

func execSimple(s *Session, sql string) ([]*Result, error) {
	var out []*Result
	_, err := s.ExecSimple(context.Background(), sql, func(r *Result) error {
		out = append(out, r)
		return nil
	})
	return out, err
}

func countRows(t *testing.T, s *Session, sql string) int {
	t.Helper()
	r, err := s.Query(context.Background(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return len(r.Rows)
}

func TestExecSimpleImplicitTransaction(t *testing.T) {
	db := openDB(t)
	s := db.NewSession()
	defer s.Close()
	ctx := context.Background()

	// An error rolls back the whole string, including DDL.
	if _, err := execSimple(s, "CREATE TABLE t (a int); INSERT INTO t VALUES (1); SELECT 1/0"); !errs.Is(err, "22012") {
		t.Fatalf("err = %v", err)
	}
	if s.Status() != TxIdle {
		t.Fatalf("status %c", s.Status())
	}
	if _, err := s.Query(ctx, "SELECT * FROM t"); !errs.Is(err, errs.UndefinedTable) {
		t.Fatalf("table exists after rollback: %v", err)
	}

	// All statements succeed: committed together.
	res, err := execSimple(s, "CREATE TABLE t (a int, b text); INSERT INTO t VALUES (1, 'x'); SELECT * FROM t")
	if err != nil || len(res) != 3 || res[2].Tag != "SELECT 1" {
		t.Fatalf("res %v err %v", res, err)
	}

	// BEGIN converts the implicit transaction into a block that includes
	// the statements before it.
	if _, err := execSimple(s, "INSERT INTO t VALUES (2, 'y'); BEGIN; INSERT INTO t VALUES (3, 'z')"); err != nil {
		t.Fatal(err)
	}
	if s.Status() != TxInBlock {
		t.Fatalf("status %c", s.Status())
	}
	if _, err := execSimple(s, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, "SELECT * FROM t"); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}

	// COMMIT inside the string commits what came before (with a warning);
	// a later error only rolls back the statements after it.
	res, err = execSimple(s, "INSERT INTO t VALUES (2, 'y'); COMMIT; INSERT INTO t VALUES (3, 'z'); SELECT 1/0")
	if !errs.Is(err, "22012") || len(res) != 3 || len(res[1].Notices) != 1 || res[1].Notices[0].Code != CodeNoActiveSQLTransaction {
		t.Fatalf("res %v err %v", res, err)
	}
	if n := countRows(t, s, "SELECT * FROM t"); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}

	// An error inside an explicit block leaves it failed.
	if _, err := execSimple(s, "BEGIN; INSERT INTO t VALUES (9, 'q'); SELECT 1/0; SELECT 1"); !errs.Is(err, "22012") {
		t.Fatal(err)
	}
	if s.Status() != TxFailed {
		t.Fatalf("status %c", s.Status())
	}
	if res, err := execSimple(s, "COMMIT"); err != nil || res[0].Tag != "ROLLBACK" {
		t.Fatalf("res %v err %v", res, err)
	}

	// A syntax error executes nothing and fails an open block.
	if _, err := execSimple(s, "INSERT INTO t VALUES (5, 'a'); SELEC 1"); !errs.Is(err, errs.SyntaxError) {
		t.Fatal(err)
	}
	if n := countRows(t, s, "SELECT * FROM t"); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
	if _, err := execSimple(s, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	if _, err := execSimple(s, "SELEC 1"); !errs.Is(err, errs.SyntaxError) {
		t.Fatal(err)
	}
	if s.Status() != TxFailed {
		t.Fatalf("status %c after syntax error in block", s.Status())
	}
	if _, err := execSimple(s, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	// SET LOCAL takes effect in a multi-statement string (an implicit
	// block) but warns as a single statement.
	res, err = execSimple(s, "SET LOCAL statement_timeout = 5000; SHOW statement_timeout")
	if err != nil || len(res[0].Notices) != 0 || types.Format(res[1].Rows[0][0]) != "5000" {
		t.Fatalf("res %v err %v", res, err)
	}
	res, err = execSimple(s, "SET LOCAL statement_timeout = 5000")
	if err != nil || len(res[0].Notices) != 1 {
		t.Fatalf("res %v err %v", res, err)
	}
	res, _ = execSimple(s, "SHOW statement_timeout")
	if types.Format(res[0].Rows[0][0]) != "0" {
		t.Fatalf("statement_timeout = %v", res[0].Rows[0][0])
	}

	// Empty string.
	if n, err := s.ExecSimple(ctx, " ; ", func(*Result) error { return nil }); n != 0 || err != nil {
		t.Fatalf("n %d err %v", n, err)
	}
}

func TestPrepare(t *testing.T) {
	db := openDB(t)
	s := db.NewSession()
	defer s.Close()
	ctx := context.Background()
	mustExec(t, s, "CREATE TABLE t (a int, b varchar(10), c bigint)")

	p, err := s.Prepare(ctx, "INSERT INTO t VALUES ($1, $2, $3 + 1)", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []types.ID{types.Int4, types.Varchar, types.Int4}; len(p.ParamTypes) != 3 || p.ParamTypes[0] != want[0] || p.ParamTypes[1] != want[1] || p.ParamTypes[2] != want[2] {
		t.Fatalf("param types %v", p.ParamTypes)
	}
	if p.Columns != nil {
		t.Fatalf("columns %v", p.Columns)
	}
	for i := 1; i <= 3; i++ {
		r, err := s.ExecPrepared(ctx, p, []types.Datum{types.NewInt4(int32(i)), types.NewVarchar("v"), types.NewInt4(int32(i))})
		if err != nil || r.Tag != "INSERT 0 1" {
			t.Fatalf("r %v err %v", r, err)
		}
	}
	if _, err := s.ExecPrepared(ctx, p, []types.Datum{types.NewInt4(1), types.NewVarchar("much too long"), types.NullOf(types.Int4)}); !errs.Is(err, "22001") {
		t.Fatalf("err %v", err)
	}

	p, err = s.Prepare(ctx, "SELECT a, b, c, $2::text FROM t WHERE a > $1 ORDER BY a", []types.ID{types.Int8})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.ParamTypes) != 2 || p.ParamTypes[0] != types.Int8 || p.ParamTypes[1] != types.Text {
		t.Fatalf("param types %v", p.ParamTypes)
	}
	if len(p.Columns) != 4 || p.Columns[0].Name != "a" || p.Columns[0].TableOID == 0 || p.Columns[0].ColumnNum != 1 || p.Columns[1].Typmod != 10 {
		t.Fatalf("columns %+v", p.Columns)
	}
	r, err := s.ExecPrepared(ctx, p, []types.Datum{types.NewInt8(1), types.NewText("x")})
	if err != nil || len(r.Rows) != 2 || r.Rows[0][0].Int4() != 2 {
		t.Fatalf("r %v err %v", r, err)
	}

	if _, err := s.Prepare(ctx, "SELECT * FROM t WHERE a = $1 OR b = $1", nil); !errs.Is(err, CodeAmbiguousParameter) {
		t.Fatalf("err %v", err)
	}
	if _, err := s.Prepare(ctx, "SELECT 1; SELECT 2", nil); !errs.Is(err, errs.SyntaxError) {
		t.Fatalf("err %v", err)
	}
	if p, err := s.Prepare(ctx, "", nil); err != nil || p.Stmt != nil {
		t.Fatalf("p %v err %v", p, err)
	}

	// The result type changed since Prepare.
	p, err = s.Prepare(ctx, "SELECT * FROM t", nil)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, "DROP TABLE t")
	mustExec(t, s, "CREATE TABLE t (a text)")
	if _, err := s.ExecPrepared(ctx, p, nil); !errs.Is(err, errs.FeatureNotSupported) {
		t.Fatalf("err %v", err)
	}

	// Named statements and DEALLOCATE / DISCARD ALL.
	if err := s.StorePrepared("p1", p); err != nil {
		t.Fatal(err)
	}
	if err := s.StorePrepared("p1", p); !errs.Is(err, CodeDuplicatePreparedStatement) {
		t.Fatalf("err %v", err)
	}
	mustExec(t, s, "DEALLOCATE p1")
	if _, err := s.Exec(ctx, "DEALLOCATE p1"); !errs.Is(err, CodeInvalidSQLStatementName) {
		t.Fatalf("err %v", err)
	}
	_ = s.StorePrepared("p1", p)
	mustExec(t, s, "SET application_name = 'x'")
	if r := mustExec(t, s, "DISCARD ALL"); r.Tag != "DISCARD ALL" {
		t.Fatal(r.Tag)
	}
	if _, ok := s.PreparedStmt("p1"); ok {
		t.Fatal("p1 survived DISCARD ALL")
	}
	mustExec(t, s, "BEGIN")
	if _, err := s.Exec(ctx, "DISCARD ALL"); !errs.Is(err, CodeActiveSQLTransaction) {
		t.Fatalf("err %v", err)
	}
	// Only COMMIT / ROLLBACK can be prepared in a failed block.
	if _, err := s.Prepare(ctx, "SELECT 1", nil); !errs.Is(err, errs.InFailedSQLTransaction) {
		t.Fatalf("err %v", err)
	}
	p, err = s.Prepare(ctx, "ROLLBACK", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := s.ExecPrepared(ctx, p, nil); err != nil || r.Tag != "ROLLBACK" || s.Status() != TxIdle {
		t.Fatalf("r %v err %v", r, err)
	}
}
