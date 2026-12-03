// Package analyzer performs semantic analysis of parsed SQL statements
// against the catalog (PostgreSQL's parse analysis plus the trivial parts
// of its planner) and produces plan trees (package plan) for the executor.
//
// It resolves table names (taking the table locks PostgreSQL's parser
// takes: AccessShare for queries, RowShare for SELECT ... FOR UPDATE,
// RowExclusive for INSERT/UPDATE/DELETE), column names with table aliases,
// expands "*" in column order, binds and type-checks expressions (package
// expr), names output columns as PostgreSQL does ("?column?" for unnamed
// expressions), fills in column defaults, applies assignment coercion to
// the target column types and binds CHECK constraints.
//
// Supported: SELECT [DISTINCT [ON]] targets [FROM items] [WHERE]
// [ORDER BY] [LIMIT/OFFSET] [FOR UPDATE] where FROM items are tables,
// (uncorrelated) subqueries, comma joins and [INNER|LEFT|RIGHT|CROSS] JOIN
// ... ON (nested loops); VALUES; UNION/INTERSECT/EXCEPT [ALL]; INSERT ...
// VALUES/SELECT/DEFAULT VALUES; UPDATE ... SET ... WHERE; DELETE ...
// WHERE; RETURNING. Not supported (0A000): GROUP BY, HAVING, aggregates,
// subquery expressions, LATERAL, FULL/NATURAL/USING joins, UPDATE ...
// FROM, DELETE ... USING, FOR SHARE.
//
// The only planning decision is the choice of index scans for single-table
// scans (SELECT, UPDATE, DELETE, FOR UPDATE) with usable WHERE conditions;
// see index.go.
package analyzer

import (
	"context"
	"strconv"

	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/expr"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// SQLSTATE codes used by the analyzer that package errs does not define.
const (
	codeDuplicateAlias      errs.Code = "42712"
	codeAmbiguousColumn     errs.Code = "42702"
	codeDatatypeMismatch    errs.Code = "42804"
	codeCannotCoerce        errs.Code = "42846"
	codeInvalidRowCount     errs.Code = "2201W"
	codeInvalidOffset       errs.Code = "2201X"
	codeWrongObjectType     errs.Code = "42809"
	codeInvalidColumnRef    errs.Code = errs.InvalidColumnReference
	codeFeatureNotSupported errs.Code = errs.FeatureNotSupported
)

// Analyzer analyzes statements for one transaction.
type Analyzer struct {
	Ctx context.Context
	Cat *catalog.Catalog
	Tx  *txn.Txn
	// ParamTypes are the declared types of $1, $2, ...; types.Invalid
	// (unknown) entries are inferred from context.
	ParamTypes []types.ID

	// keepUnknown makes the next SELECT leave unknown-type targets
	// unresolved (INSERT ... SELECT).
	keepUnknown bool
}

// New returns an analyzer.
func New(ctx context.Context, cat *catalog.Catalog, tx *txn.Txn) *Analyzer {
	return &Analyzer{Ctx: ctx, Cat: cat, Tx: tx}
}

// Analyze analyzes a query (SELECT, VALUES, set operation) or an INSERT,
// UPDATE or DELETE and returns its plan.
func (a *Analyzer) Analyze(stmt ast.Stmt) (plan.Node, error) {
	switch s := stmt.(type) {
	case ast.QueryStmt:
		return a.query(s)
	case *ast.InsertStmt:
		return a.insert(s)
	case *ast.UpdateStmt:
		return a.update(s)
	case *ast.DeleteStmt:
		return a.delete(s)
	}
	return nil, errs.New(codeFeatureNotSupported, "statement %T cannot be planned", stmt)
}

func notSupported(format string, args ...any) error {
	return errs.New(codeFeatureNotSupported, format, args...)
}

// ---------------------------------------------------------------------------
// Scopes

// scope is the set of columns visible to expressions: the concatenation
// of the FROM items' columns.
type scope struct {
	ts   expr.TableScope
	cols []plan.Column // origin of each column (for RowDescription)
	// refnames lists the FROM item names, for duplicate detection.
	refnames []string
}

func (a *Analyzer) newScope() *scope {
	return &scope{ts: expr.TableScope{Params: a.ParamTypes}}
}

func (s *scope) add(o *scope) {
	s.ts.Columns = append(s.ts.Columns, o.ts.Columns...)
	s.cols = append(s.cols, o.cols...)
	s.refnames = append(s.refnames, o.refnames...)
}

func (a *Analyzer) bind(e ast.Expr, s *scope) (expr.Expr, error) {
	if s == nil {
		s = a.newScope()
	}
	x, err := expr.Bind(e, &s.ts)
	if err != nil {
		return nil, err
	}
	return x, nil
}

func (a *Analyzer) bindBool(e ast.Expr, s *scope, construct string) (expr.Expr, error) {
	x, err := a.bind(e, s)
	if err != nil {
		return nil, err
	}
	return expr.CoerceToBool(x, construct)
}

// outColumn describes the output column of bound expression e named name.
func outColumn(e expr.Expr, name string, s *scope) plan.Column {
	c := plan.Column{Name: name, Type: e.Type(), Typmod: e.Typmod()}
	if v, ok := e.(*expr.ColumnVar); ok && s != nil && v.Index < len(s.cols) {
		c.TableOID, c.ColumnNum = s.cols[v.Index].TableOID, s.cols[v.Index].ColumnNum
	}
	return c
}

// ---------------------------------------------------------------------------
// Tables

// lookupTable resolves and locks a table name.
func (a *Analyzer) lookupTable(name *ast.QualifiedName, mode lock.Mode) (*catalog.TableDesc, error) {
	if name.Catalog != "" && name.Catalog != catalog.DatabaseName {
		return nil, notSupported("cross-database references are not implemented: %s", ast.String(name))
	}
	return a.Cat.LookupTableLock(a.Ctx, a.Tx, name.Schema, name.Name, mode)
}

// tableScope returns the scope of a table's row, known as refname.
func tableScope(a *Analyzer, d *catalog.TableDesc, refname string, qualified bool) *scope {
	s := a.newScope()
	for _, c := range d.Columns {
		sc := expr.ScopeColumn{Table: refname, Name: c.Name, Type: c.Type, Typmod: c.Typmod}
		if qualified {
			sc.Schema = d.Schema
		}
		s.ts.Columns = append(s.ts.Columns, sc)
		s.cols = append(s.cols, plan.Column{Name: c.Name, Type: c.Type, Typmod: c.Typmod, TableOID: d.OID, ColumnNum: c.Num})
	}
	s.refnames = []string{refname}
	return s
}

func tableColumns(d *catalog.TableDesc) []plan.Column {
	cols := make([]plan.Column, len(d.Columns))
	for i, c := range d.Columns {
		cols[i] = plan.Column{Name: c.Name, Type: c.Type, Typmod: c.Typmod, TableOID: d.OID, ColumnNum: c.Num}
	}
	return cols
}

// checkWritable rejects modifications of system catalogs.
func checkWritable(d *catalog.TableDesc) error {
	if d.IsSystem() {
		return errs.New(errs.InsufficientPrivilege, "permission denied for table %s", d.Name)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Constraints and defaults

// defaultExpr returns the bound DEFAULT expression of column c (a NULL
// constant if it has none), coerced to the column type.
func (a *Analyzer) defaultExpr(c *catalog.Column) (expr.Expr, error) {
	if c.Default == nil {
		return &expr.Const{Value: types.NullOf(c.Type), Typ: c.Type, Mod: c.Typmod}, nil
	}
	e, err := expr.Bind(c.Default, nil)
	if err != nil {
		return nil, err
	}
	return expr.CoerceDefault(e, c.Name, c.Type, c.Typmod)
}

// BindDefault binds a DEFAULT expression for a column of type typ/typmod
// (used by CREATE TABLE to validate defaults as PostgreSQL does).
func BindDefault(e ast.Expr, column string, typ types.ID, typmod int32) (expr.Expr, error) {
	var err error
	ast.Inspect(e, func(n ast.Node) bool {
		if _, ok := n.(*ast.ColumnRef); ok && err == nil {
			err = errs.New(errs.InvalidColumnReference, "cannot use column reference in DEFAULT expression")
		}
		return err == nil
	})
	if err != nil {
		return nil, err
	}
	x, err := expr.Bind(e, nil)
	if err != nil {
		return nil, err
	}
	return expr.CoerceDefault(x, column, typ, typmod)
}

// BindCheck binds a CHECK expression over the columns of a table being
// created (used by CREATE TABLE to validate it).
func BindCheck(e ast.Expr, tableName string, cols []catalog.ColumnSpec) (expr.Expr, error) {
	ts := &expr.TableScope{}
	for _, c := range cols {
		ts.Columns = append(ts.Columns, expr.ScopeColumn{Table: tableName, Name: c.Name, Type: c.Type, Typmod: c.Typmod})
	}
	x, err := expr.Bind(e, ts)
	if err != nil {
		return nil, err
	}
	return expr.CoerceToBool(x, "CHECK")
}

// checks binds the table's CHECK constraints over its row.
func (a *Analyzer) checks(d *catalog.TableDesc) ([]plan.Check, error) {
	if len(d.Checks) == 0 {
		return nil, nil
	}
	s := tableScope(a, d, d.Name, false)
	out := make([]plan.Check, 0, len(d.Checks))
	for _, c := range d.Checks {
		e, err := a.bindBool(c.Expr, s, "CHECK")
		if err != nil {
			return nil, err
		}
		out = append(out, plan.Check{Name: c.Name, Expr: e})
	}
	return out, nil
}

// returning binds a RETURNING list over the table row.
func (a *Analyzer) returning(targets []*ast.ResultTarget, s *scope) ([]expr.Expr, []plan.Column, error) {
	if len(targets) == 0 {
		return nil, nil, nil
	}
	exprs, cols, err := a.targetList(targets, s, false)
	if err != nil {
		return nil, nil, err
	}
	if len(exprs) == 0 {
		// RETURNING with zero columns still returns rows.
		return []expr.Expr{}, []plan.Column{}, nil
	}
	return exprs, cols, nil
}

// ---------------------------------------------------------------------------
// INSERT

func (a *Analyzer) insert(s *ast.InsertStmt) (plan.Node, error) {
	d, err := a.lookupTable(s.Table, lock.RowExclusive)
	if err != nil {
		return nil, err
	}
	if err := checkWritable(d); err != nil {
		return nil, err
	}
	// Target columns.
	var targets []int // indexes into d.Columns
	if len(s.Columns) > 0 {
		seen := map[int]bool{}
		for _, id := range s.Columns {
			i := columnIndex(d, id.Name)
			if i < 0 {
				return nil, errs.New(errs.UndefinedColumn, "column \"%s\" of relation \"%s\" does not exist", id.Name, d.Name)
			}
			if seen[i] {
				return nil, errs.New(errs.DuplicateColumn, "column \"%s\" specified more than once", id.Name)
			}
			seen[i] = true
			targets = append(targets, i)
		}
	} else {
		for i := range d.Columns {
			targets = append(targets, i)
		}
	}
	explicit := len(s.Columns) > 0

	defaults := make([]expr.Expr, len(d.Columns))
	getDefault := func(i int) (expr.Expr, error) {
		if defaults[i] == nil {
			e, err := a.defaultExpr(&d.Columns[i])
			if err != nil {
				return nil, err
			}
			defaults[i] = e
		}
		return defaults[i], nil
	}
	// fullRow builds the table row from the expressions given for the
	// first n target columns.
	fullRow := func(given []expr.Expr) ([]expr.Expr, error) {
		row := make([]expr.Expr, len(d.Columns))
		for k, e := range given {
			row[targets[k]] = e
		}
		for i := range row {
			if row[i] == nil {
				e, err := getDefault(i)
				if err != nil {
					return nil, err
				}
				row[i] = e
			}
		}
		return row, nil
	}
	countCheck := func(n int) error {
		if n > len(targets) {
			return errs.New(errs.SyntaxError, "INSERT has more expressions than target columns")
		}
		if n < len(targets) && explicit {
			return errs.New(errs.SyntaxError, "INSERT has more target columns than expressions")
		}
		return nil
	}

	var source plan.Node
	values, isValues := s.Source.(*ast.ValuesStmt)
	if isValues && (len(values.OrderBy) > 0 || values.Limit != nil || values.QueryTail.Offset != nil) {
		isValues = false
	}
	switch {
	case s.Source == nil: // DEFAULT VALUES
		row, err := fullRow(nil)
		if err != nil {
			return nil, err
		}
		source = &plan.Values{Rows: [][]expr.Expr{row}, Cols: tableColumns(d)}
	case isValues:
		rows := make([][]expr.Expr, 0, len(values.Rows))
		for _, r := range values.Rows {
			if err := countCheck(len(r)); err != nil {
				return nil, err
			}
			given := make([]expr.Expr, len(r))
			for k, item := range r {
				col := &d.Columns[targets[k]]
				if _, ok := item.(*ast.DefaultExpr); ok {
					e, err := getDefault(targets[k])
					if err != nil {
						return nil, err
					}
					given[k] = e
					continue
				}
				e, err := a.bind(item, nil)
				if err != nil {
					return nil, err
				}
				if given[k], err = expr.CoerceColumn(e, col.Name, col.Type, col.Typmod); err != nil {
					return nil, err
				}
			}
			row, err := fullRow(given)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
		source = &plan.Values{Rows: rows, Cols: tableColumns(d)}
	default:
		// As PostgreSQL (p_resolve_unknowns = false for the source of
		// INSERT ... SELECT), untyped literals in the SELECT list stay
		// "unknown" so that they are coerced to the column types.
		a.keepUnknown = true
		q, err := a.query(s.Source)
		a.keepUnknown = false
		if err != nil {
			return nil, err
		}
		qcols := q.Columns()
		if err := countCheck(len(qcols)); err != nil {
			return nil, err
		}
		given := make([]expr.Expr, len(qcols))
		for k, qc := range qcols {
			col := &d.Columns[targets[k]]
			v := &expr.ColumnVar{Index: k, Typ: qc.Type, Mod: qc.Typmod, Name: qc.Name}
			if given[k], err = expr.CoerceColumn(v, col.Name, col.Type, col.Typmod); err != nil {
				return nil, err
			}
		}
		row, err := fullRow(given)
		if err != nil {
			return nil, err
		}
		source = &plan.Project{Input: q, Exprs: row, Cols: tableColumns(d)}
	}

	checks, err := a.checks(d)
	if err != nil {
		return nil, err
	}
	refname := d.Name
	if s.Alias != "" {
		refname = s.Alias
	}
	ret, retCols, err := a.returning(s.Returning, tableScope(a, d, refname, s.Alias == ""))
	if err != nil {
		return nil, err
	}
	return &plan.Insert{Table: d, Source: source, Checks: checks, Returning: ret, RetCols: retCols}, nil
}

func columnIndex(d *catalog.TableDesc, name string) int {
	for i := range d.Columns {
		if d.Columns[i].Name == name {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// UPDATE and DELETE

func (a *Analyzer) update(s *ast.UpdateStmt) (plan.Node, error) {
	if len(s.From) > 0 {
		return nil, notSupported("UPDATE ... FROM is not supported")
	}
	d, err := a.lookupTable(s.Table, lock.RowExclusive)
	if err != nil {
		return nil, err
	}
	if err := checkWritable(d); err != nil {
		return nil, err
	}
	refname := d.Name
	if s.Alias != "" {
		refname = s.Alias
	}
	sc := tableScope(a, d, refname, s.Alias == "")
	var where expr.Expr
	if s.Where != nil {
		if where, err = a.bindBool(s.Where, sc, "WHERE"); err != nil {
			return nil, err
		}
	}
	set := make([]expr.Expr, len(d.Columns))
	for i, c := range d.Columns {
		set[i] = &expr.ColumnVar{Index: i, Typ: c.Type, Mod: c.Typmod, Name: c.Name}
	}
	assigned := map[int]bool{}
	for _, sc2 := range s.Set {
		i := columnIndex(d, sc2.Column.Name)
		if i < 0 {
			return nil, errs.New(errs.UndefinedColumn, "column \"%s\" of relation \"%s\" does not exist", sc2.Column.Name, d.Name)
		}
		if assigned[i] {
			return nil, errs.New(errs.SyntaxError, "multiple assignments to same column \"%s\"", sc2.Column.Name)
		}
		assigned[i] = true
		col := &d.Columns[i]
		if _, ok := sc2.Value.(*ast.DefaultExpr); ok {
			if set[i], err = a.defaultExpr(col); err != nil {
				return nil, err
			}
			continue
		}
		e, err := a.bind(sc2.Value, sc)
		if err != nil {
			return nil, err
		}
		if set[i], err = expr.CoerceColumn(e, col.Name, col.Type, col.Typmod); err != nil {
			return nil, err
		}
	}
	checks, err := a.checks(d)
	if err != nil {
		return nil, err
	}
	ret, retCols, err := a.returning(s.Returning, sc)
	if err != nil {
		return nil, err
	}
	is := chooseIndexScan(d, refname, tableColumns(d), where)
	return &plan.Update{Table: d, Scan: is, Where: where, Set: set, Checks: checks, Returning: ret, RetCols: retCols}, nil
}

func (a *Analyzer) delete(s *ast.DeleteStmt) (plan.Node, error) {
	if len(s.Using) > 0 {
		return nil, notSupported("DELETE ... USING is not supported")
	}
	d, err := a.lookupTable(s.Table, lock.RowExclusive)
	if err != nil {
		return nil, err
	}
	if err := checkWritable(d); err != nil {
		return nil, err
	}
	refname := d.Name
	if s.Alias != "" {
		refname = s.Alias
	}
	sc := tableScope(a, d, refname, s.Alias == "")
	var where expr.Expr
	if s.Where != nil {
		if where, err = a.bindBool(s.Where, sc, "WHERE"); err != nil {
			return nil, err
		}
	}
	ret, retCols, err := a.returning(s.Returning, sc)
	if err != nil {
		return nil, err
	}
	is := chooseIndexScan(d, refname, tableColumns(d), where)
	return &plan.Delete{Table: d, Scan: is, Where: where, Returning: ret, RetCols: retCols}, nil
}

// ---------------------------------------------------------------------------
// Helpers

// constInt returns the value of an integer literal.
func constInt(e ast.Expr) (int64, bool) {
	if l, ok := e.(*ast.IntegerLit); ok {
		return l.Value, true
	}
	return 0, false
}

func itoa(i int) string { return strconv.Itoa(i) }
