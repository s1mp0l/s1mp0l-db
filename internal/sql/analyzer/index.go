package analyzer

import (
	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/expr"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Index scan selection (a rule-based stand-in for PostgreSQL's indxpath.c
// until the cost-based planner of M9).
//
// A single-table scan with a WHERE clause becomes an index scan when the
// clause has, among its top-level AND-ed conditions, a usable condition on
// the leading column of an index:
//
//   - "col op value" or "value op col" with op one of = < <= > >= (BETWEEN
//     arrives here as >= AND <=), or "col IS NULL";
//   - col is a column of the table (a varchar column may be wrapped in its
//     binary-compatible cast to text), compared with the index column's
//     type or a type comparable with it without conversion (int4/int8,
//     text/varchar);
//   - value contains no column reference and no volatile function: a
//     constant, a parameter, or a stable expression such as now(),
//     evaluated once when the scan starts.
//
// The index scan uses equality conditions on a prefix of the index columns
// and range conditions on the next column. Among the candidate indexes the
// one with the most equality columns wins, then a unique index whose
// columns all have equality conditions, then one with a range condition,
// then the index with fewer columns, then the oldest. The full WHERE
// clause stays above the scan as a filter (rechecked on each row).

// indexQual is a usable condition: table column col, operator op, value.
type indexQual struct {
	col   int
	op    plan.IndexQualOp
	value expr.Expr // nil for IS NULL
	cond  expr.Expr // the condition as written
}

// conjuncts splits e into its top-level AND-ed conditions.
func conjuncts(e expr.Expr) []expr.Expr {
	if b, ok := e.(*expr.BoolExpr); ok && b.Op == expr.AndOp {
		var out []expr.Expr
		for _, a := range b.Args {
			out = append(out, conjuncts(a)...)
		}
		return out
	}
	return []expr.Expr{e}
}

var commuted = map[string]plan.IndexQualOp{"=": plan.QualEq, "<": plan.QualGt, "<=": plan.QualGe, ">": plan.QualLt, ">=": plan.QualLe}

// matchQual recognizes a usable condition on a column of table d.
func matchQual(d *catalog.TableDesc, e expr.Expr) (indexQual, bool) {
	switch e := e.(type) {
	case *expr.OpExpr:
		if len(e.Args) != 2 {
			return indexQual{}, false
		}
		op, ok := commuted[e.Op.Name]
		if !ok {
			return indexQual{}, false
		}
		l, r := e.Args[0], e.Args[1]
		if col, ok := columnOf(d, l); ok && pseudoConstant(r) && comparable(d.Columns[col].Type, r.Type()) {
			return indexQual{col: col, op: plan.IndexQualOp(e.Op.Name), value: r, cond: e}, true
		}
		if col, ok := columnOf(d, r); ok && pseudoConstant(l) && comparable(d.Columns[col].Type, l.Type()) {
			return indexQual{col: col, op: op, value: l, cond: e}, true
		}
	case *expr.NullTest:
		if col, ok := columnOf(d, e.Arg); ok && !e.Not {
			return indexQual{col: col, op: plan.QualIsNull, cond: e}, true
		}
	}
	return indexQual{}, false
}

// columnOf returns the table column e reads, looking through binary
// compatible casts between string types.
func columnOf(d *catalog.TableDesc, e expr.Expr) (int, bool) {
	for {
		switch x := e.(type) {
		case *expr.ColumnVar:
			if x.Index < 0 || x.Index >= len(d.Columns) || x.Typ != d.Columns[x.Index].Type {
				return 0, false
			}
			return x.Index, true
		case *expr.Cast:
			if !x.Typ.IsString() || !x.Arg.Type().IsString() || x.Typmod() >= 0 {
				return 0, false
			}
			e = x.Arg
		default:
			return 0, false
		}
	}
}

// comparable reports whether values of type vt can bound an index column
// of type ct with the index's own comparison (types.Compare), which agrees
// with the SQL operators for these pairs.
func comparable(ct, vt types.ID) bool {
	isInt := func(t types.ID) bool { return t == types.Int4 || t == types.Int8 }
	return vt == ct || (ct.IsString() && vt.IsString()) || (isInt(ct) && isInt(vt))
}

// pseudoConstant reports whether e can be evaluated once per scan: it has
// no column references and no volatile functions, and consists only of
// expression nodes known to be safe.
func pseudoConstant(e expr.Expr) bool {
	ok := true
	expr.Walk(e, func(x expr.Expr) bool {
		switch x := x.(type) {
		case *expr.Const, *expr.Param, *expr.OpExpr, *expr.BoolExpr, *expr.NullTest, *expr.BooleanTest,
			*expr.Cast, *expr.CoalesceExpr, *expr.NullIfExpr, *expr.MinMaxExpr, *expr.DistinctExpr:
		case *expr.FuncExpr:
			if x.Fn.Volatility == expr.Volatile {
				ok = false
			}
		default:
			ok = false
		}
		return ok
	})
	return ok && e.Type() != types.Invalid
}

// chooseIndexScan returns an index scan of table d (scanned as alias with
// columns cols) for the WHERE clause where, or nil if no index is usable.
func chooseIndexScan(d *catalog.TableDesc, alias string, cols []plan.Column, where expr.Expr) *plan.IndexScan {
	if where == nil || len(d.Indexes) == 0 {
		return nil
	}
	var quals []indexQual
	for _, c := range conjuncts(where) {
		if q, ok := matchQual(d, c); ok {
			quals = append(quals, q)
		}
	}
	if len(quals) == 0 {
		return nil
	}
	type candidate struct {
		ix       *catalog.IndexDesc
		eq       [][]indexQual
		rng      []indexQual
		fullUniq bool
	}
	better := func(a, b *candidate) bool { // a better than b
		if len(a.eq) != len(b.eq) {
			return len(a.eq) > len(b.eq)
		}
		if a.fullUniq != b.fullUniq {
			return a.fullUniq
		}
		if (len(a.rng) > 0) != (len(b.rng) > 0) {
			return len(a.rng) > 0
		}
		if len(a.ix.Columns) != len(b.ix.Columns) {
			return len(a.ix.Columns) < len(b.ix.Columns)
		}
		return false
	}
	var best *candidate
	for i := range d.Indexes {
		ix := &d.Indexes[i]
		c := &candidate{ix: ix}
		for _, attnum := range ix.Columns {
			var eq, rng []indexQual
			for _, q := range quals {
				if q.col != attnum-1 {
					continue
				}
				if q.op == plan.QualEq || q.op == plan.QualIsNull {
					eq = append(eq, q)
				} else {
					rng = append(rng, q)
				}
			}
			if len(eq) > 0 {
				c.eq = append(c.eq, eq)
				continue
			}
			c.rng = rng
			break
		}
		if len(c.eq) == 0 && len(c.rng) == 0 {
			continue
		}
		c.fullUniq = ix.Unique && len(c.eq) == len(ix.Columns)
		if best == nil || better(c, best) {
			best = c
		}
	}
	if best == nil {
		return nil
	}
	n := &plan.IndexScan{Table: d, Alias: alias, Cols: cols, Index: best.ix}
	toPlan := func(qs []indexQual) []plan.IndexQual {
		out := make([]plan.IndexQual, len(qs))
		for i, q := range qs {
			out[i] = plan.IndexQual{Op: q.op, Value: q.value}
			n.Conds = append(n.Conds, q.cond)
		}
		return out
	}
	for _, qs := range best.eq {
		n.Eq = append(n.Eq, toPlan(qs))
	}
	n.Range = toPlan(best.rng)
	return n
}
