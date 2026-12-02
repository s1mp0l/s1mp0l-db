package session

import (
	"context"
	"strconv"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/analyzer"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/expr"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// SQLSTATE codes of prepared statements.
const (
	CodeDuplicatePreparedStatement errs.Code = "42P05"
	CodeInvalidSQLStatementName    errs.Code = "26000"
	CodeAmbiguousParameter         errs.Code = "42P08"
)

// Prepared is a parsed and described statement (the wire protocol's
// Parse message; PostgreSQL's CachedPlanSource). It is immutable.
type Prepared struct {
	SQL  string
	Stmt ast.Stmt // nil for an empty query string
	// ParamTypes are the types of $1, $2, ...: the declared ones, with
	// unspecified (types.Invalid) entries inferred from the statement, or
	// text if the statement does not determine them.
	ParamTypes []types.ID
	// Columns describe the rows the statement returns; nil if it returns
	// none (the wire protocol's NoData).
	Columns []Column
}

// Prepare parses sql (a single statement) and describes it: parameter
// types and result columns. Statements with expressions are analyzed
// against the catalog in the current (or an implicit) transaction, as
// PostgreSQL's Parse message does; errors fail a transaction block like
// any statement error. In a failed transaction block only COMMIT and
// ROLLBACK can be prepared (25P02).
func (s *Session) Prepare(ctx context.Context, sql string, paramTypes []types.ID) (*Prepared, error) {
	stmt, err := parser.Parse(sql)
	if err != nil {
		s.failBlock(err)
		return nil, err
	}
	p := &Prepared{SQL: sql, Stmt: stmt, ParamTypes: append([]types.ID(nil), paramTypes...)}
	if stmt == nil {
		return p, nil
	}
	if n := maxParam(stmt); n > len(p.ParamTypes) {
		p.ParamTypes = append(p.ParamTypes, make([]types.ID, n-len(p.ParamTypes))...)
	}
	_, err = s.statement(ctx, stmt, func(ctx context.Context) (*Result, error) {
		if err := s.checkNotFailed(stmt); err != nil {
			return nil, err
		}
		return &Result{}, s.describe(ctx, p)
	})
	if err != nil {
		return nil, err
	}
	for i, t := range p.ParamTypes {
		if t == expr.Unknown {
			p.ParamTypes[i] = types.Text
		}
	}
	return p, nil
}

// checkNotFailed returns 25P02 in a failed block unless stmt ends it.
func (s *Session) checkNotFailed(stmt ast.Stmt) error {
	if s.block && s.failed {
		switch stmt.(type) {
		case *ast.CommitStmt, *ast.RollbackStmt:
		default:
			return &errs.Error{Code: errs.InFailedSQLTransaction, Message: txn.ErrInFailedTransaction.Error()}
		}
	}
	return nil
}

// describe fills in p.Columns and infers p.ParamTypes.
func (s *Session) describe(ctx context.Context, p *Prepared) error {
	switch st := p.Stmt.(type) {
	case ast.QueryStmt, *ast.InsertStmt, *ast.UpdateStmt, *ast.DeleteStmt:
		_, err := s.inTxn(ctx, func(tx *txn.Txn) (*Result, error) {
			a := analyzer.New(ctx, s.db.cat, tx)
			a.ParamTypes = p.ParamTypes
			n, err := a.Analyze(st)
			if err != nil {
				return nil, err
			}
			if err := inferParams(n, p.ParamTypes); err != nil {
				return nil, err
			}
			if !plan.IsModify(n) || hasReturning(st) {
				p.Columns = n.Columns()
				if p.Columns == nil {
					p.Columns = []Column{}
				}
			}
			return nil, nil
		})
		return err
	case *ast.ExplainStmt:
		p.Columns = []Column{textCol("QUERY PLAN")}
	case *ast.ShowStmt:
		if st.Name == "all" {
			p.Columns = []Column{textCol("name"), textCol("setting"), textCol("description")}
		} else if prm := lookupParam(st.Name); prm != nil {
			p.Columns = []Column{textCol(prm.name)}
		} else {
			p.Columns = []Column{textCol(st.Name)}
		}
	}
	return nil
}

// inferParams records in types the types the analyzer deduced for the
// parameters of unspecified type (PostgreSQL's variable parameters).
func inferParams(n plan.Node, ptypes []types.ID) error {
	inferred := make([]types.ID, len(ptypes))
	var err error
	plan.WalkExprs(n, func(e expr.Expr) {
		p, ok := e.(*expr.Param)
		if !ok || p.Typ == expr.Unknown || p.Number < 1 || p.Number > len(ptypes) || ptypes[p.Number-1] != expr.Unknown {
			return
		}
		prev := inferred[p.Number-1]
		if prev != expr.Unknown && prev != p.Typ && err == nil {
			err = &errs.Error{Code: CodeAmbiguousParameter,
				Message: "inconsistent types deduced for parameter $" + strconv.Itoa(p.Number),
				Detail:  prev.Name() + " versus " + p.Typ.Name()}
		}
		inferred[p.Number-1] = p.Typ
	})
	if err != nil {
		return err
	}
	for i, t := range inferred {
		if t != expr.Unknown {
			ptypes[i] = t
		}
	}
	return nil
}

type paramVisitor struct{ max int }

func (v *paramVisitor) Visit(n ast.Node) ast.Visitor {
	if p, ok := n.(*ast.ParamRef); ok && p.Number > v.max {
		v.max = p.Number
	}
	return v
}

// maxParam returns the highest parameter number used in stmt.
func maxParam(stmt ast.Stmt) int {
	v := &paramVisitor{}
	ast.Walk(v, stmt)
	return v.max
}

// ExecPrepared executes a prepared statement with parameter values (one
// per p.ParamTypes entry; NULL or of that type). Statements are analyzed
// again with the parameter types fixed, so catalog changes since Prepare
// are seen; if they change the result columns the statement fails with
// 0A000 ("cached plan must not change result type") as in PostgreSQL.
func (s *Session) ExecPrepared(ctx context.Context, p *Prepared, params []types.Datum) (*Result, error) {
	if p.Stmt == nil {
		return nil, errs.New(errs.InternalError, "cannot execute an empty query")
	}
	if len(params) != len(p.ParamTypes) {
		err := errs.New(errs.Code("08P01"), "bind message supplies %d parameters, but prepared statement requires %d", len(params), len(p.ParamTypes))
		s.failBlock(err)
		return nil, err
	}
	s.stmtParamTypes, s.stmtParams = p.ParamTypes, params
	defer func() { s.stmtParamTypes, s.stmtParams = nil, nil }()
	return s.statement(ctx, p.Stmt, func(ctx context.Context) (*Result, error) {
		res, err := s.exec(ctx, p.Stmt)
		if err != nil {
			return nil, err
		}
		if p.Columns != nil && res.Columns != nil && !sameColumnTypes(p.Columns, res.Columns) {
			return nil, s.fail(errs.New(errs.FeatureNotSupported, "cached plan must not change result type"))
		}
		return res, nil
	})
}

func sameColumnTypes(a, b []Column) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Type != b[i].Type || a[i].Typmod != b[i].Typmod {
			return false
		}
	}
	return true
}

func (s *Session) analyzer(ctx context.Context, tx *txn.Txn) *analyzer.Analyzer {
	a := analyzer.New(ctx, s.db.cat, tx)
	a.ParamTypes = s.stmtParamTypes
	return a
}

// ---------------------------------------------------------------------------
// Named prepared statements

// PreparedStmt returns the prepared statement called name ("" is the
// unnamed statement).
func (s *Session) PreparedStmt(name string) (*Prepared, bool) {
	p, ok := s.prepared[name]
	return p, ok
}

// StorePrepared stores p under name. The unnamed statement ("") is
// replaced; a named one must not exist yet (42P05).
func (s *Session) StorePrepared(name string, p *Prepared) error {
	if s.prepared == nil {
		s.prepared = map[string]*Prepared{}
	}
	if _, ok := s.prepared[name]; ok && name != "" {
		return errs.New(CodeDuplicatePreparedStatement, "prepared statement \"%s\" already exists", name)
	}
	s.prepared[name] = p
	return nil
}

// ClosePrepared drops the prepared statement called name, if it exists.
func (s *Session) ClosePrepared(name string) { delete(s.prepared, name) }

func (s *Session) deallocate(st *ast.DeallocateStmt) (*Result, error) {
	if st.All {
		for k := range s.prepared {
			delete(s.prepared, k)
		}
		return tag("DEALLOCATE ALL"), nil
	}
	if _, ok := s.prepared[st.Name]; !ok || st.Name == "" {
		return nil, errs.New(CodeInvalidSQLStatementName, "prepared statement \"%s\" does not exist", st.Name)
	}
	delete(s.prepared, st.Name)
	return tag("DEALLOCATE"), nil
}

func (s *Session) discard(st *ast.DiscardStmt) (*Result, error) {
	t := "DISCARD " + strings.ToUpper(st.Target)
	if st.Target != "all" {
		return tag(t), nil
	}
	if s.inTxBlock() {
		return nil, errs.New(CodeActiveSQLTransaction, "DISCARD ALL cannot run inside a transaction block")
	}
	if _, err := s.reset(&ast.ResetStmt{Name: "all"}); err != nil {
		return nil, err
	}
	s.prepared = nil
	return tag(t), nil
}
