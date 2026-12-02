// Package plan defines the plan trees produced by the analyzer
// (internal/sql/analyzer) and run by the executor (internal/sql/exec).
//
// A plan is a tree of Nodes. Every node produces rows (slices of
// types.Datum) whose shape Columns describes; expressions (package expr)
// inside a node are bound against the rows of its input: ColumnVar.Index
// is a position in the input row. The tree is close to PostgreSQL's
// executor plan nodes (Result, ValuesScan, SeqScan, NestLoop, Sort,
// Unique, Limit, LockRows, ModifyTable), with filters and projections as
// separate nodes for simplicity.
//
// ModifyTable nodes (Insert, Update, Delete) produce one row per affected
// row: the RETURNING values, or an empty row if there is no RETURNING
// list.
package plan

import (
	"fmt"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/expr"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Column describes an output column of a node.
type Column struct {
	Name   string
	Type   types.ID
	Typmod int32
	// TableOID and ColumnNum identify the table column the value comes
	// from directly (PostgreSQL's RowDescription fields); 0 otherwise.
	TableOID  uint32
	ColumnNum int
}

// Node is a plan node.
type Node interface {
	// Columns describes the rows the node produces.
	Columns() []Column
	// Children returns the input nodes.
	Children() []Node
	// Explain returns a one-line description of the node (EXPLAIN).
	Explain() string
}

// Result produces a single row without columns (SELECT without FROM).
type Result struct{}

// Values produces the rows of a VALUES list (or INSERT ... VALUES). The
// expressions are evaluated per row without input columns.
type Values struct {
	Rows [][]expr.Expr
	Cols []Column
}

// Scan is a sequential scan of a table with the statement snapshot. It
// produces the table's columns in attnum order.
type Scan struct {
	Table *catalog.TableDesc
	Alias string // name the table is known by in the query
	Cols  []Column
}

// Filter passes the rows of Input for which Pred is true.
type Filter struct {
	Input Node
	Pred  expr.Expr
}

// Project computes Exprs over each row of Input.
type Project struct {
	Input Node
	Exprs []expr.Expr
	Cols  []Column
}

// JoinType is the kind of a nested-loop join.
type JoinType int

// Join types.
const (
	JoinInner JoinType = iota
	JoinLeft
)

// NestLoop joins Left and Right: the output row is the left row followed
// by the right row. On is evaluated on the combined row (nil: always
// true). For JoinLeft a left row without matches is emitted once with
// NULLs for the right columns. The right input is materialized once.
type NestLoop struct {
	Type        JoinType
	Left, Right Node
	On          expr.Expr
}

// SortKey is an ORDER BY key: a column of the input.
type SortKey struct {
	Col        int
	Desc       bool
	NullsFirst bool
}

// Sort sorts the rows of Input (stable).
type Sort struct {
	Input Node
	Keys  []SortKey
}

// Distinct removes duplicate rows (all columns compared; NULLs are equal).
// With OnCols set (DISTINCT ON), only those columns are compared and the
// first row of each group is kept.
type Distinct struct {
	Input  Node
	OnCols []int
}

// Limit skips Offset rows and passes at most Limit rows. Both are int8
// expressions without input columns, evaluated when the node starts; nil
// or NULL means no limit / no offset.
type Limit struct {
	Input         Node
	Limit, Offset expr.Expr
}

// SetOpKind is UNION, INTERSECT or EXCEPT.
type SetOpKind int

// Set operations.
const (
	Union SetOpKind = iota
	Intersect
	Except
)

// SetOp combines the rows of Left and Right (same column count, already
// coerced to Cols' types).
type SetOp struct {
	Op          SetOpKind
	All         bool
	Left, Right Node
	Cols        []Column
}

// LockRows locks the rows of Input FOR UPDATE (SELECT ... FOR UPDATE).
// Input must be a Scan or IndexScan of Table, possibly below a Filter whose predicate
// is Where: rows changed concurrently are re-checked on their latest
// version in Read Committed (EvalPlanQual).
type LockRows struct {
	Input Node
	Table *catalog.TableDesc
	Where expr.Expr // nil: no recheck
	Wait  table.WaitPolicy
}

// Check is a CHECK constraint bound over the table's row.
type Check struct {
	Name string
	Expr expr.Expr
}

// Insert inserts the rows of Source, which produces full table rows
// (already coerced to the column types, defaults filled in).
type Insert struct {
	Table     *catalog.TableDesc
	Source    Node
	Checks    []Check
	Returning []expr.Expr // bound over the new row; nil if none
	RetCols   []Column
}

// Update updates the rows of Table satisfying Where (nil: all); Set
// computes the new row from the old one (one expression per column).
// Scan, if not nil, is the IndexScan finding the rows (else the table is
// scanned sequentially); Where is still checked on every row.
type Update struct {
	Table     *catalog.TableDesc
	Scan      *IndexScan
	Where     expr.Expr
	Set       []expr.Expr
	Checks    []Check
	Returning []expr.Expr // bound over the new row
	RetCols   []Column
}

// Delete deletes the rows of Table satisfying Where (nil: all).
type Delete struct {
	Table     *catalog.TableDesc
	Scan      *IndexScan // as in Update
	Where     expr.Expr
	Returning []expr.Expr // bound over the deleted row
	RetCols   []Column
}

// ---------------------------------------------------------------------------
// Columns

func (*Result) Columns() []Column     { return nil }
func (n *Values) Columns() []Column   { return n.Cols }
func (n *Scan) Columns() []Column     { return n.Cols }
func (n *Filter) Columns() []Column   { return n.Input.Columns() }
func (n *Project) Columns() []Column  { return n.Cols }
func (n *Sort) Columns() []Column     { return n.Input.Columns() }
func (n *Distinct) Columns() []Column { return n.Input.Columns() }
func (n *Limit) Columns() []Column    { return n.Input.Columns() }
func (n *SetOp) Columns() []Column    { return n.Cols }
func (n *LockRows) Columns() []Column { return n.Input.Columns() }
func (n *Insert) Columns() []Column   { return n.RetCols }
func (n *Update) Columns() []Column   { return n.RetCols }
func (n *Delete) Columns() []Column   { return n.RetCols }

// Columns returns the left columns followed by the right ones.
func (n *NestLoop) Columns() []Column {
	return append(append([]Column(nil), n.Left.Columns()...), n.Right.Columns()...)
}

// ---------------------------------------------------------------------------
// Children

func (*Result) Children() []Node     { return nil }
func (*Values) Children() []Node     { return nil }
func (*Scan) Children() []Node       { return nil }
func (n *Filter) Children() []Node   { return []Node{n.Input} }
func (n *Project) Children() []Node  { return []Node{n.Input} }
func (n *NestLoop) Children() []Node { return []Node{n.Left, n.Right} }
func (n *Sort) Children() []Node     { return []Node{n.Input} }
func (n *Distinct) Children() []Node { return []Node{n.Input} }
func (n *Limit) Children() []Node    { return []Node{n.Input} }
func (n *SetOp) Children() []Node    { return []Node{n.Left, n.Right} }
func (n *LockRows) Children() []Node { return []Node{n.Input} }
func (n *Insert) Children() []Node   { return []Node{n.Source} }
func (n *Update) Children() []Node   { return scanChild(n.Scan) }
func (n *Delete) Children() []Node   { return scanChild(n.Scan) }

func scanChild(s *IndexScan) []Node {
	if s == nil {
		return nil
	}
	return []Node{s}
}

// ---------------------------------------------------------------------------
// Explain

func exprList(es []expr.Expr) string {
	parts := make([]string, len(es))
	for i, e := range es {
		parts[i] = e.String()
	}
	return strings.Join(parts, ", ")
}

func (*Result) Explain() string { return "Result" }
func (n *Values) Explain() string {
	return fmt.Sprintf("Values Scan (%d rows)", len(n.Rows))
}
func (n *Scan) Explain() string {
	s := "Seq Scan on " + n.Table.Name
	if n.Alias != "" && n.Alias != n.Table.Name {
		s += " " + n.Alias
	}
	return s
}
func (n *Filter) Explain() string  { return "Filter: " + n.Pred.String() }
func (n *Project) Explain() string { return "Project: " + exprList(n.Exprs) }
func (n *NestLoop) Explain() string {
	s := "Nested Loop"
	if n.Type == JoinLeft {
		s += " Left Join"
	}
	if n.On != nil {
		s += " (Join Filter: " + n.On.String() + ")"
	}
	return s
}
func (n *Sort) Explain() string {
	parts := make([]string, len(n.Keys))
	cols := n.Input.Columns()
	for i, k := range n.Keys {
		parts[i] = cols[k.Col].Name
		if k.Desc {
			parts[i] += " DESC"
		}
		if k.NullsFirst != k.Desc {
			if k.NullsFirst {
				parts[i] += " NULLS FIRST"
			} else {
				parts[i] += " NULLS LAST"
			}
		}
	}
	return "Sort (Key: " + strings.Join(parts, ", ") + ")"
}
func (n *Distinct) Explain() string { return "Unique" }
func (n *Limit) Explain() string    { return "Limit" }
func (n *SetOp) Explain() string {
	s := [...]string{"Union", "Intersect", "Except"}[n.Op]
	if n.All {
		s += " All"
	}
	return s
}
func (n *LockRows) Explain() string { return "LockRows" }
func (n *Insert) Explain() string   { return "Insert on " + n.Table.Name }
func (n *Update) Explain() string {
	s := "Update on " + n.Table.Name
	if n.Where != nil {
		s += " (Filter: " + n.Where.String() + ")"
	}
	return s
}
func (n *Delete) Explain() string {
	s := "Delete on " + n.Table.Name
	if n.Where != nil {
		s += " (Filter: " + n.Where.String() + ")"
	}
	return s
}

// Explain renders the plan tree as indented lines, PostgreSQL style.
func Explain(n Node) []string {
	var out []string
	var walk func(n Node, depth int)
	walk = func(n Node, depth int) {
		line := n.Explain()
		if depth > 0 {
			line = strings.Repeat("      ", depth-1) + "  ->  " + line
		}
		out = append(out, line)
		if dn, ok := n.(detailer); ok {
			pad := strings.Repeat(" ", 6*depth+2)
			for _, d := range dn.Details() {
				out = append(out, pad+d)
			}
		}
		for _, c := range n.Children() {
			walk(c, depth+1)
		}
	}
	walk(n, 0)
	return out
}

// IsModify reports whether n is a ModifyTable node (Insert, Update,
// Delete).
func IsModify(n Node) bool {
	switch n.(type) {
	case *Insert, *Update, *Delete:
		return true
	}
	return false
}

// WalkExprs calls fn for every expression of the plan tree rooted at n,
// including all sub-expressions, in no particular order.
func WalkExprs(n Node, fn func(expr.Expr)) {
	var walk func(e expr.Expr)
	walk = func(e expr.Expr) {
		if e == nil {
			return
		}
		fn(e)
		for _, c := range e.Children() {
			walk(c)
		}
	}
	walkAll := func(es []expr.Expr) {
		for _, e := range es {
			walk(e)
		}
	}
	walkChecks := func(cs []Check) {
		for _, c := range cs {
			walk(c.Expr)
		}
	}
	switch n := n.(type) {
	case *Values:
		for _, r := range n.Rows {
			walkAll(r)
		}
	case *Filter:
		walk(n.Pred)
	case *Project:
		walkAll(n.Exprs)
	case *NestLoop:
		walk(n.On)
	case *Limit:
		walk(n.Limit)
		walk(n.Offset)
	case *LockRows:
		walk(n.Where)
	case *IndexScan:
		walkAll(n.Conds)
	case *Insert:
		walkChecks(n.Checks)
		walkAll(n.Returning)
	case *Update:
		walk(n.Where)
		walkAll(n.Set)
		walkChecks(n.Checks)
		walkAll(n.Returning)
	case *Delete:
		walk(n.Where)
		walkAll(n.Returning)
	}
	for _, c := range n.Children() {
		WalkExprs(c, fn)
	}
}

// ---------------------------------------------------------------------------
// Index scans

// IndexQualOp is the operator of an index qualification.
type IndexQualOp string

// Index qualification operators.
const (
	QualEq     IndexQualOp = "="
	QualLt     IndexQualOp = "<"
	QualLe     IndexQualOp = "<="
	QualGt     IndexQualOp = ">"
	QualGe     IndexQualOp = ">="
	QualIsNull IndexQualOp = "IS NULL"
)

// IndexQual is "indexed column Op Value": Value is an expression without
// column references (constants, parameters, stable functions), evaluated
// once when the scan starts; nil for QualIsNull.
type IndexQual struct {
	Op    IndexQualOp
	Value expr.Expr
}

// IndexScan is an index scan of a table (PostgreSQL's IndexScan): it walks
// Index in key order within the bounds given by the quals and returns the
// heap rows visible to the statement snapshot, with the table's columns
// in attnum order (like Scan). The quals only narrow the scan: the plan
// re-checks the whole WHERE clause above it (and on the newest row version
// for UPDATE/DELETE/FOR UPDATE in Read Committed).
type IndexScan struct {
	Table *catalog.TableDesc
	Alias string
	Cols  []Column
	Index *catalog.IndexDesc
	// Eq holds, for each of the first len(Eq) index columns, the
	// equality (or IS NULL) quals on it; all of them must hold.
	Eq [][]IndexQual
	// Range holds the <, <=, >, >= quals on index column len(Eq).
	Range []IndexQual
	// Backward scans in descending index order.
	Backward bool
	// Conds are the quals as written (for EXPLAIN's Index Cond).
	Conds []expr.Expr
}

func (n *IndexScan) Columns() []Column { return n.Cols }
func (*IndexScan) Children() []Node    { return nil }
func (n *IndexScan) Explain() string {
	s := "Index Scan"
	if n.Backward {
		s += " Backward"
	}
	s += " using " + n.Index.Name + " on " + n.Table.Name
	if n.Alias != "" && n.Alias != n.Table.Name {
		s += " " + n.Alias
	}
	return s
}

// Details returns the extra EXPLAIN lines of the node.
func (n *IndexScan) Details() []string {
	if len(n.Conds) == 0 {
		return nil
	}
	if len(n.Conds) == 1 {
		return []string{"Index Cond: " + n.Conds[0].String()}
	}
	parts := make([]string, len(n.Conds))
	for i, c := range n.Conds {
		parts[i] = c.String()
	}
	return []string{"Index Cond: (" + strings.Join(parts, " AND ") + ")"}
}

// detailer is implemented by nodes with extra EXPLAIN lines.
type detailer interface{ Details() []string }
