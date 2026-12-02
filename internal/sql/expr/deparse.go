package expr

import (
	"strconv"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// The String methods render bound expressions roughly the way
// PostgreSQL's EXPLAIN does: operator expressions are parenthesised,
// non-trivial constants and casts are shown as 'literal'::type.

func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func (e *Const) String() string {
	d := e.Value
	if d.IsNull() {
		if e.Typ == Unknown {
			return "NULL"
		}
		return "NULL::" + types.FormatType(e.Typ, e.Mod)
	}
	switch e.Typ {
	case Unknown:
		return quoteLiteral(d.Text())
	case types.Bool:
		if d.Bool() {
			return "true"
		}
		return "false"
	case types.Int4:
		if d.Int() < 0 {
			return "(" + types.Format(d) + ")"
		}
		return types.Format(d)
	}
	return quoteLiteral(types.Format(d)) + "::" + types.FormatType(e.Typ, e.Mod)
}

func (e *ColumnVar) String() string {
	if e.Name != "" {
		return e.Name
	}
	return "$col" + strconv.Itoa(e.Index)
}

func (e *Param) String() string { return "$" + strconv.Itoa(e.Number) }

func (e *CaseTestExpr) String() string { return "CASE_TEST" }

func (e *OpExpr) String() string {
	if len(e.Args) == 1 {
		return "(" + e.Op.Name + " " + e.Args[0].String() + ")"
	}
	return "(" + e.Args[0].String() + " " + e.Op.Name + " " + e.Args[1].String() + ")"
}

func (e *FuncExpr) String() string { return e.Fn.Name + "(" + joinExprs(e.Args) + ")" }

func joinExprs(list []Expr) string {
	parts := make([]string, len(list))
	for i, a := range list {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func (e *BoolExpr) String() string {
	if e.Op == NotOp {
		return "(NOT " + e.Args[0].String() + ")"
	}
	sep := " AND "
	if e.Op == OrOp {
		sep = " OR "
	}
	parts := make([]string, len(e.Args))
	for i, a := range e.Args {
		parts[i] = a.String()
	}
	return "(" + strings.Join(parts, sep) + ")"
}

func (e *NullTest) String() string {
	if e.Not {
		return "(" + e.Arg.String() + " IS NOT NULL)"
	}
	return "(" + e.Arg.String() + " IS NULL)"
}

var boolTestNames = [...]string{"IS TRUE", "IS NOT TRUE", "IS FALSE", "IS NOT FALSE", "IS UNKNOWN", "IS NOT UNKNOWN"}

func (e *BooleanTest) String() string {
	return "(" + e.Arg.String() + " " + boolTestNames[e.Test] + ")"
}

func (e *Cast) String() string {
	arg := e.Arg.String()
	switch e.Arg.(type) {
	case *ColumnVar, *Param, *Const:
	default:
		if !strings.HasPrefix(arg, "(") || !strings.HasSuffix(arg, ")") {
			arg = "(" + arg + ")"
		}
	}
	return arg + "::" + types.FormatType(e.Typ, e.Mod)
}

func (e *CaseExpr) String() string {
	var b strings.Builder
	b.WriteString("CASE")
	if e.Arg != nil {
		b.WriteString(" " + e.Arg.String())
	}
	for _, w := range e.Whens {
		cond := w.Cond.String()
		if op, ok := w.Cond.(*OpExpr); ok && e.Arg != nil && len(op.Args) == 2 {
			cond = op.Args[1].String()
		}
		b.WriteString(" WHEN " + cond + " THEN " + w.Result.String())
	}
	b.WriteString(" ELSE " + e.Else.String() + " END")
	return b.String()
}

func (e *CoalesceExpr) String() string { return "COALESCE(" + joinExprs(e.Args) + ")" }

func (e *NullIfExpr) String() string { return "NULLIF(" + joinExprs(e.Args) + ")" }

func (e *MinMaxExpr) String() string {
	if e.Greatest {
		return "GREATEST(" + joinExprs(e.Args) + ")"
	}
	return "LEAST(" + joinExprs(e.Args) + ")"
}

func (e *ScalarArrayOpExpr) String() string {
	q := "ANY"
	if !e.UseOr {
		q = "ALL"
	}
	return "(" + e.Left.String() + " " + e.Op.Name + " " + q + " (" + joinExprs(e.List) + "))"
}

func (e *DistinctExpr) String() string {
	op := " IS DISTINCT FROM "
	if e.Not {
		op = " IS NOT DISTINCT FROM "
	}
	return "(" + e.Args[0].String() + op + e.Args[1].String() + ")"
}

func (e *LikeExpr) String() string {
	op := "LIKE"
	if e.CaseInsensitive {
		op = "ILIKE"
	}
	if e.Not {
		op = "NOT " + op
	}
	s := "(" + e.Arg.String() + " " + op + " " + e.Pattern.String()
	if e.Escape != nil {
		s += " ESCAPE " + e.Escape.String()
	}
	return s + ")"
}
