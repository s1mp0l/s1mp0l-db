// Package session executes SQL for one client connection with
// PostgreSQL's transaction semantics (PostgreSQL's postgres.c / xact.c
// transaction-block state machine): the embedded REPL (cmd/s1mp0l), the
// sqllogictest runner and the wire-protocol server (M6) all go through it.
//
// A DB is an open database shared by sessions; a Session is used by one
// goroutine at a time.
//
// # Transactions
//
// Outside a transaction block every statement runs in its own transaction
// (autocommit): it commits if the statement succeeds and aborts — undoing
// everything the statement did — if it fails. BEGIN / START TRANSACTION
// opens a block whose transaction is started lazily by its first
// statement that needs one, so SET TRANSACTION ISOLATION LEVEL works until
// then (afterwards: 25001). COMMIT / END commits, ROLLBACK / ABORT aborts.
// After an error inside a block every statement fails with 25P02
// ("current transaction is aborted, commands ignored until end of
// transaction block") until ROLLBACK; COMMIT of such a block rolls back and
// reports the tag ROLLBACK. BEGIN inside a block and COMMIT / ROLLBACK
// outside one succeed with a WARNING (25001 / 25P01). There are no
// savepoints (0A000). Settings changed with SET inside a block are
// reverted if the block rolls back; SET LOCAL lasts until the block ends.
//
// # Results
//
// ExecStmt returns a Result: the PostgreSQL command tag ("INSERT 0 3",
// "UPDATE 2", "SELECT 5", "CREATE TABLE", ...), the column descriptions
// (name, type OID, typmod, source table OID / attnum) and rows of datums
// for statements returning rows, and the notices and warnings raised.
// types.Format renders datums in PostgreSQL's text output format. Errors
// carry SQLSTATEs (errs.CodeOf); *errs.Error may have a Detail, and
// *parser.Error a Position.
package session

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/analyzer"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/exec"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/expr"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// SQLSTATE codes used by the session.
const (
	CodeActiveSQLTransaction   errs.Code = "25001"
	CodeNoActiveSQLTransaction errs.Code = "25P01"
	CodeReadOnlySQLTransaction errs.Code = "25006"
	CodeUndefinedObject        errs.Code = "42704"
	CodeCantChangeRuntimeParam errs.Code = "55P02"
	CodeInvalidParameterValue  errs.Code = "22023"
)

// DB is an open database.
type DB struct {
	cat *catalog.Catalog
}

// Open opens (creating, or recovering after a crash) the database in dir;
// see catalog.Open.
func Open(fsys vfs.FS, dir string, opts catalog.Options) (*DB, error) {
	cat, err := catalog.Open(fsys, dir, opts)
	if err != nil {
		return nil, err
	}
	return &DB{cat: cat}, nil
}

// NewDB wraps an already open catalog.
func NewDB(cat *catalog.Catalog) *DB { return &DB{cat: cat} }

// Catalog returns the catalog.
func (db *DB) Catalog() *catalog.Catalog { return db.cat }

// Close shuts the database down. All sessions must be closed.
func (db *DB) Close() error { return db.cat.Close() }

// Notice is a NOTICE or WARNING message for the client.
type Notice struct {
	Severity string // "NOTICE" or "WARNING"
	Code     errs.Code
	Message  string
}

// Column describes a result column (see plan.Column).
type Column = plan.Column

// Result is the outcome of one statement.
type Result struct {
	// Tag is the command tag, e.g. "SELECT 2", "INSERT 0 1", "BEGIN".
	Tag string
	// Columns is non-nil for statements that return rows (queries, SHOW,
	// EXPLAIN, DML with RETURNING), even if no rows were returned.
	Columns []Column
	Rows    [][]types.Datum
	// Notices are the notices and warnings raised by the statement.
	Notices []Notice
}

// ReturnsRows reports whether the statement returns a row set.
func (r *Result) ReturnsRows() bool { return r.Columns != nil }

// TxStatus is the transaction status of a session (the ReadyForQuery
// indicator of the wire protocol).
type TxStatus byte

// Transaction statuses.
const (
	TxIdle    TxStatus = 'I' // not in a transaction block
	TxInBlock TxStatus = 'T' // in a transaction block
	TxFailed  TxStatus = 'E' // in a failed transaction block
)

// Session is a client session. It is not safe for concurrent use.
type Session struct {
	db *DB

	// Transaction block state.
	block    bool // inside BEGIN ... COMMIT
	failed   bool // a statement of the block failed
	queried  bool // the block ran a statement that needed its transaction
	tx       *txn.Txn
	iso      txn.IsolationLevel // of the block
	readOnly bool               // of the block
	txStart  time.Time

	settings      map[string]string
	blockSettings map[string]string // settings at block start (restored on rollback)
	localSettings map[string]string // values before SET LOCAL (restored at block end)

	notices []Notice
}

// NewSession starts a session.
func (db *DB) NewSession() *Session {
	s := &Session{db: db, settings: map[string]string{}}
	for _, p := range params {
		s.settings[p.key] = p.def
	}
	return s
}

// Close ends the session, rolling back an open transaction.
func (s *Session) Close() error {
	var err error
	if s.tx != nil {
		err = s.tx.Abort()
		s.tx = nil
	}
	s.block, s.failed = false, false
	return err
}

// Status returns the transaction status.
func (s *Session) Status() TxStatus {
	switch {
	case !s.block:
		return TxIdle
	case s.failed:
		return TxFailed
	}
	return TxInBlock
}

// Exec parses a script of ';'-separated statements and executes them one
// by one (each in its own transaction unless inside a transaction block,
// as psql -f does). It stops at the first error and returns the results
// of the statements executed before it. A syntax error anywhere in the
// script executes nothing.
func (s *Session) Exec(ctx context.Context, sql string) ([]*Result, error) {
	stmts, err := parser.ParseScript(sql)
	if err != nil {
		return nil, err
	}
	var out []*Result
	for _, st := range stmts {
		r, err := s.ExecStmt(ctx, st)
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

// Query executes a single statement given as text (see ExecStmt).
func (s *Session) Query(ctx context.Context, sql string) (*Result, error) {
	st, err := parser.Parse(sql)
	if err != nil {
		return nil, err
	}
	return s.ExecStmt(ctx, st)
}

func (s *Session) notice(code errs.Code, format string, args ...any) {
	s.notices = append(s.notices, Notice{Severity: "NOTICE", Code: code, Message: fmt.Sprintf(format, args...)})
}

func (s *Session) warning(code errs.Code, format string, args ...any) {
	s.notices = append(s.notices, Notice{Severity: "WARNING", Code: code, Message: fmt.Sprintf(format, args...)})
}

// ExecStmt executes one parsed statement.
func (s *Session) ExecStmt(ctx context.Context, stmt ast.Stmt) (*Result, error) {
	s.notices = nil
	if ms := s.statementTimeout(); ms > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
		defer cancel()
	}
	res, err := s.exec(ctx, stmt)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && s.statementTimeout() > 0 {
			err = errs.Wrap(errs.QueryCanceled, err, "canceling statement due to statement timeout")
		}
		return nil, err
	}
	res.Notices = s.notices
	s.notices = nil
	return res, nil
}

func tag(t string) *Result { return &Result{Tag: t} }

func (s *Session) exec(ctx context.Context, stmt ast.Stmt) (*Result, error) {
	switch st := stmt.(type) {
	case *ast.BeginStmt:
		return s.begin(st)
	case *ast.CommitStmt:
		return s.commit(st.Chain)
	case *ast.RollbackStmt:
		return s.rollback(st.Chain)
	}
	if s.block && s.failed {
		return nil, &errs.Error{Code: errs.InFailedSQLTransaction, Message: txn.ErrInFailedTransaction.Error()}
	}
	switch st := stmt.(type) {
	case *ast.SavepointStmt, *ast.ReleaseSavepointStmt, *ast.RollbackToSavepointStmt:
		return nil, s.fail(errs.New(errs.FeatureNotSupported, "savepoints are not supported"))
	case *ast.SetTransactionStmt:
		return s.setTransaction(st.Modes)
	case *ast.SetStmt:
		return s.set(st)
	case *ast.ResetStmt:
		return s.reset(st)
	case *ast.ShowStmt:
		return s.show(st)
	}
	return s.inTxn(ctx, func(tx *txn.Txn) (*Result, error) { return s.execInTxn(ctx, tx, stmt) })
}

// fail marks the current block failed (if any) and returns err.
func (s *Session) fail(err error) error {
	if s.block {
		s.failed = true
		if s.tx != nil {
			s.tx.Fail(err)
		}
	}
	return err
}

// ---------------------------------------------------------------------------
// Transaction blocks

func isoLevel(l ast.IsolationLevel, def txn.IsolationLevel) txn.IsolationLevel {
	switch l {
	case ast.ReadUncommitted, ast.ReadCommitted:
		return txn.ReadCommitted
	case ast.RepeatableRead:
		return txn.RepeatableRead
	case ast.Serializable:
		return txn.Serializable
	}
	return def
}

func (s *Session) begin(st *ast.BeginStmt) (*Result, error) {
	t := "BEGIN"
	if st.Start {
		t = "START TRANSACTION"
	}
	if s.block {
		s.warning(CodeActiveSQLTransaction, "there is already a transaction in progress")
		return tag(t), nil
	}
	s.startBlock()
	s.applyModes(st.Modes)
	return tag(t), nil
}

func (s *Session) startBlock() {
	s.block, s.failed, s.queried = true, false, false
	s.iso = s.defaultIsolation()
	s.readOnly = s.settings["default_transaction_read_only"] == "on"
	s.blockSettings = copyMap(s.settings)
	s.localSettings = nil
}

func (s *Session) applyModes(m ast.TransactionModes) {
	s.iso = isoLevel(m.Isolation, s.iso)
	switch m.Access {
	case ast.AccessReadOnly:
		s.readOnly = true
	case ast.AccessReadWrite:
		s.readOnly = false
	}
}

// endBlock finishes the block's transaction and restores settings.
func (s *Session) endBlock(commit bool) error {
	var err error
	if s.tx != nil {
		if commit {
			err = s.tx.Commit()
		} else {
			err = s.tx.Abort()
		}
	}
	if !commit && s.blockSettings != nil {
		s.settings = s.blockSettings
	} else {
		for k, v := range s.localSettings {
			s.settings[k] = v
		}
	}
	s.tx, s.block, s.failed, s.queried = nil, false, false, false
	s.blockSettings, s.localSettings = nil, nil
	return err
}

func (s *Session) commit(chain bool) (*Result, error) {
	if !s.block {
		s.warning(CodeNoActiveSQLTransaction, "there is no transaction in progress")
		if chain {
			return nil, errs.New(CodeNoActiveSQLTransaction, "COMMIT AND CHAIN can only be used in transaction blocks")
		}
		return tag("COMMIT"), nil
	}
	iso, ro := s.iso, s.readOnly
	t := "COMMIT"
	failed := s.failed
	if failed {
		t = "ROLLBACK"
	}
	err := s.endBlock(!failed)
	if chain {
		s.startBlock()
		s.iso, s.readOnly = iso, ro
	}
	if err != nil {
		return nil, err
	}
	return tag(t), nil
}

func (s *Session) rollback(chain bool) (*Result, error) {
	if !s.block {
		s.warning(CodeNoActiveSQLTransaction, "there is no transaction in progress")
		if chain {
			return nil, errs.New(CodeNoActiveSQLTransaction, "ROLLBACK AND CHAIN can only be used in transaction blocks")
		}
		return tag("ROLLBACK"), nil
	}
	iso, ro := s.iso, s.readOnly
	err := s.endBlock(false)
	if chain {
		s.startBlock()
		s.iso, s.readOnly = iso, ro
	}
	if err != nil {
		return nil, err
	}
	return tag("ROLLBACK"), nil
}

func (s *Session) setTransaction(m ast.TransactionModes) (*Result, error) {
	if !s.block {
		s.warning(CodeNoActiveSQLTransaction, "SET TRANSACTION can only be used in transaction blocks")
		return tag("SET"), nil
	}
	if s.queried {
		if m.Isolation != ast.IsolationDefault && isoLevel(m.Isolation, s.iso) != s.iso {
			return nil, s.fail(errs.New(CodeActiveSQLTransaction, "SET TRANSACTION ISOLATION LEVEL must be called before any query"))
		}
		if m.Access == ast.AccessReadWrite && s.readOnly {
			return nil, s.fail(errs.New(CodeActiveSQLTransaction, "transaction read-write mode must be set before any query"))
		}
	}
	s.applyModes(m)
	return tag("SET"), nil
}

// inTxn runs fn in the block's transaction (started on first use), or in
// a new transaction committed on success and aborted on failure.
func (s *Session) inTxn(ctx context.Context, fn func(tx *txn.Txn) (*Result, error)) (*Result, error) {
	if s.block {
		if s.tx == nil {
			tx, err := s.db.cat.Begin(s.iso)
			if err != nil {
				return nil, s.fail(err)
			}
			s.tx, s.txStart = tx, time.Now()
		}
		s.queried = true
		res, err := fn(s.tx)
		if err != nil {
			return nil, s.fail(err)
		}
		return res, nil
	}
	tx, err := s.db.cat.Begin(s.defaultIsolation())
	if err != nil {
		return nil, err
	}
	s.txStart = time.Now()
	res, err := fn(tx)
	if err != nil {
		tx.Fail(err)
		if aerr := tx.Abort(); aerr != nil {
			err = errors.Join(err, aerr)
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Session) isReadOnly() bool {
	if s.block {
		return s.readOnly
	}
	return s.settings["default_transaction_read_only"] == "on"
}

func (s *Session) checkWritable(what string) error {
	if s.isReadOnly() {
		return errs.New(CodeReadOnlySQLTransaction, "cannot execute %s in a read-only transaction", what)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Statements needing a transaction

func (s *Session) evalContext() *expr.EvalContext {
	return &expr.EvalContext{TxnTimestamp: s.txStart, StmtTimestamp: time.Now()}
}

func (s *Session) execInTxn(ctx context.Context, tx *txn.Txn, stmt ast.Stmt) (*Result, error) {
	switch st := stmt.(type) {
	case *ast.CreateTableStmt:
		if err := s.checkWritable("CREATE TABLE"); err != nil {
			return nil, err
		}
		return s.createTable(ctx, tx, st)
	case *ast.DropTableStmt:
		if err := s.checkWritable("DROP TABLE"); err != nil {
			return nil, err
		}
		for _, name := range st.Tables {
			if name.Catalog != "" && name.Catalog != catalog.DatabaseName {
				return nil, errs.New(errs.FeatureNotSupported, "cross-database references are not implemented: %s", ast.String(name))
			}
			n, err := s.db.cat.DropTable(ctx, tx, name.Schema, name.Name, st.IfExists)
			if err != nil {
				return nil, err
			}
			if n != nil {
				s.notice(n.Code, "%s", n.Message)
			}
		}
		return tag("DROP TABLE"), nil
	case *ast.ExplainStmt:
		return s.explain(ctx, tx, st)
	case ast.QueryStmt, *ast.InsertStmt, *ast.UpdateStmt, *ast.DeleteStmt:
		return s.dml(ctx, tx, stmt)
	}
	return nil, errs.New(errs.FeatureNotSupported, "statement not supported: %s", firstWord(ast.String(stmt)))
}

func firstWord(s string) string {
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	return s
}

func (s *Session) dml(ctx context.Context, tx *txn.Txn, stmt ast.Stmt) (*Result, error) {
	switch st := stmt.(type) {
	case *ast.InsertStmt:
		if err := s.checkWritable("INSERT"); err != nil {
			return nil, err
		}
	case *ast.UpdateStmt:
		if err := s.checkWritable("UPDATE"); err != nil {
			return nil, err
		}
	case *ast.DeleteStmt:
		if err := s.checkWritable("DELETE"); err != nil {
			return nil, err
		}
	case *ast.SelectStmt:
		if len(st.Locking) > 0 {
			if err := s.checkWritable("SELECT FOR UPDATE"); err != nil {
				return nil, err
			}
		}
	}
	p, err := analyzer.New(ctx, s.db.cat, tx).Analyze(stmt)
	if err != nil {
		return nil, err
	}
	r, err := exec.Run(&exec.Context{Ctx: ctx, Cat: s.db.cat, Tx: tx, Eval: s.evalContext()}, p)
	if err != nil {
		return nil, err
	}
	res := &Result{Rows: r.Rows}
	switch stmt.(type) {
	case *ast.InsertStmt:
		res.Tag = "INSERT 0 " + strconv.FormatInt(r.Count, 10)
	case *ast.UpdateStmt:
		res.Tag = "UPDATE " + strconv.FormatInt(r.Count, 10)
	case *ast.DeleteStmt:
		res.Tag = "DELETE " + strconv.FormatInt(r.Count, 10)
	default:
		res.Tag = "SELECT " + strconv.FormatInt(r.Count, 10)
	}
	if !plan.IsModify(p) || hasReturning(stmt) {
		res.Columns = r.Columns
		if res.Columns == nil {
			res.Columns = []Column{}
		}
		if res.Rows == nil {
			res.Rows = [][]types.Datum{}
		}
	}
	return res, nil
}

func hasReturning(stmt ast.Stmt) bool {
	switch st := stmt.(type) {
	case *ast.InsertStmt:
		return len(st.Returning) > 0
	case *ast.UpdateStmt:
		return len(st.Returning) > 0
	case *ast.DeleteStmt:
		return len(st.Returning) > 0
	}
	return false
}

func (s *Session) explain(ctx context.Context, tx *txn.Txn, st *ast.ExplainStmt) (*Result, error) {
	for _, o := range st.Options {
		switch o.Name {
		case "verbose", "costs", "format":
			if o.Name == "format" && o.Value != "" && strings.ToLower(o.Value) != "text" {
				return nil, errs.New(errs.FeatureNotSupported, "EXPLAIN format %s is not supported", o.Value)
			}
		default:
			return nil, errs.New(errs.FeatureNotSupported, "EXPLAIN option %s is not supported", strings.ToUpper(o.Name))
		}
	}
	switch st.Stmt.(type) {
	case ast.QueryStmt, *ast.InsertStmt, *ast.UpdateStmt, *ast.DeleteStmt:
	default:
		return nil, errs.New(errs.FeatureNotSupported, "EXPLAIN of this statement is not supported")
	}
	p, err := analyzer.New(ctx, s.db.cat, tx).Analyze(st.Stmt)
	if err != nil {
		return nil, err
	}
	res := &Result{Tag: "EXPLAIN", Columns: []Column{{Name: "QUERY PLAN", Type: types.Text, Typmod: types.NoTypmod}}}
	for _, line := range plan.Explain(p) {
		res.Rows = append(res.Rows, []types.Datum{types.NewText(line)})
	}
	return res, nil
}

func (s *Session) createTable(ctx context.Context, tx *txn.Txn, st *ast.CreateTableStmt) (*Result, error) {
	spec, err := catalog.SpecFromAST(st)
	if err != nil {
		return nil, err
	}
	// Type-check DEFAULT and CHECK expressions now, as PostgreSQL does
	// (the catalog only checks their column references).
	for _, c := range spec.Columns {
		if c.Default != nil {
			// Data errors (e.g. a literal too long for varchar(n)) are
			// raised when the default is used, as in PostgreSQL, which
			// does not evaluate the default at CREATE time.
			if _, err := analyzer.BindDefault(c.Default, c.Name, c.Type, c.Typmod); err != nil && !strings.HasPrefix(string(errs.CodeOf(err)), "22") {
				return nil, err
			}
		}
	}
	for _, c := range spec.Constraints {
		if c.Type == catalog.ConstraintCheck {
			if _, err := analyzer.BindCheck(c.Expr, spec.Name, spec.Columns); err != nil {
				return nil, err
			}
		}
	}
	_, n, err := s.db.cat.CreateTable(ctx, tx, spec)
	if err != nil {
		return nil, err
	}
	if n != nil {
		s.notice(n.Code, "%s", n.Message)
	}
	return tag("CREATE TABLE"), nil
}
