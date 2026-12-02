package expr

import (
	"math"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// ColumnInfo describes a resolved column reference.
type ColumnInfo struct {
	Index  int // position in the input row
	Type   types.ID
	Typmod int32
	Name   string // display name for String, e.g. "t.a"
}

// Scope resolves names for the binder; the analyzer implements it for
// each query level. TableScope is a ready-made implementation.
type Scope interface {
	// ResolveColumn resolves a (possibly qualified) column reference. It
	// should fail with 42703 (ErrUndefinedColumn), 42702
	// (ErrAmbiguousColumn) or 42P01 (missing FROM-clause entry).
	ResolveColumn(ref *ast.ColumnRef) (ColumnInfo, error)
	// ParamType returns the declared type of $n, or Unknown (with no
	// error) if the type is to be inferred from context. It fails with
	// 42P02 if $n does not exist.
	ParamType(n int) (types.ID, int32, error)
}

// AggregateBinder may be implemented by a Scope to bind aggregate calls
// (count(*), sum(x), f(DISTINCT x), ...). Without it the binder reports
// 0A000. The hook can bind arguments with b.Bind and return any Expr
// (e.g. a reference to the aggregate's output column).
type AggregateBinder interface {
	BindAggregate(b *Binder, call *ast.FuncCall) (Expr, error)
}

// SubqueryBinder may be implemented by a Scope to bind subquery
// expressions: *ast.SubqueryExpr, *ast.ExistsExpr, *ast.QuantifiedExpr
// and *ast.InExpr with a Query. Without it the binder reports 0A000.
type SubqueryBinder interface {
	BindSubquery(b *Binder, e ast.Expr) (Expr, error)
}

// Binder binds AST expressions against a Scope.
type Binder struct {
	Scope Scope
}

// Bind binds e against scope s (nil means no columns and no parameters).
func Bind(e ast.Expr, s Scope) (Expr, error) {
	return (&Binder{Scope: s}).Bind(e)
}

// BindBool binds e and coerces it to boolean for construct (e.g. "WHERE"),
// see CoerceToBool.
func BindBool(e ast.Expr, s Scope, construct string) (Expr, error) {
	x, err := Bind(e, s)
	if err != nil {
		return nil, err
	}
	return CoerceToBool(x, construct)
}

// Bind binds e. The result may have type Unknown (a bare string literal or
// NULL); use ResolveUnknown or a Coerce function to fix it.
func (b *Binder) Bind(e ast.Expr) (Expr, error) {
	switch e := e.(type) {
	case *ast.IntegerLit:
		if e.Value >= math.MinInt32 && e.Value <= math.MaxInt32 {
			return NewConst(types.NewInt4(int32(e.Value))), nil
		}
		return NewConst(types.NewInt8(e.Value)), nil
	case *ast.NumericLit:
		// No numeric type: decimal constants and huge integers are float8.
		d, err := types.Parse(types.Float8, types.NoTypmod, e.Text)
		if err != nil {
			return nil, err
		}
		return NewConst(d), nil
	case *ast.StringLit:
		return &Const{Value: types.NewText(e.Value), Typ: Unknown, Mod: types.NoTypmod}, nil
	case *ast.BoolLit:
		return NewConst(types.NewBool(e.Value)), nil
	case *ast.NullLit:
		return &Const{Typ: Unknown, Mod: types.NoTypmod}, nil
	case *ast.ParamRef:
		return b.bindParam(e)
	case *ast.ColumnRef:
		if b.Scope == nil {
			return nil, ErrUndefinedColumn(e)
		}
		c, err := b.Scope.ResolveColumn(e)
		if err != nil {
			return nil, err
		}
		return &ColumnVar{Index: c.Index, Typ: c.Type, Mod: c.Typmod, Name: c.Name}, nil
	case *ast.UnaryExpr:
		arg, err := b.Bind(e.Operand)
		if err != nil {
			return nil, err
		}
		return resolveOp(e.Op, []Expr{arg})
	case *ast.BinaryExpr:
		l, r, err := b.bind2(e.Left, e.Right)
		if err != nil {
			return nil, err
		}
		if e.Op == "||" {
			return concatOp(l, r)
		}
		return resolveOp(e.Op, []Expr{l, r})
	case *ast.BoolExpr:
		return b.bindAndOr(e)
	case *ast.NotExpr:
		arg, err := b.bindBool(e.Operand, "NOT")
		if err != nil {
			return nil, err
		}
		return &BoolExpr{Op: NotOp, Args: []Expr{arg}}, nil
	case *ast.IsExpr:
		return b.bindIs(e)
	case *ast.DistinctFromExpr:
		l, r, err := b.bind2(e.Left, e.Right)
		if err != nil {
			return nil, err
		}
		op, err := resolveOp("=", []Expr{l, r})
		if err != nil {
			return nil, err
		}
		if op.Op.Result != types.Bool {
			return nil, errorf(CodeDatatypeMismatch, "IS DISTINCT FROM requires = operator to yield boolean")
		}
		return &DistinctExpr{Op: op.Op, Args: op.Args, Not: e.Not}, nil
	case *ast.BetweenExpr:
		return b.bindBetween(e)
	case *ast.InExpr:
		if e.Query != nil {
			return b.bindSubquery(e)
		}
		return b.bindIn(e)
	case *ast.LikeExpr:
		return b.bindLike(e)
	case *ast.CaseExpr:
		return b.bindCase(e)
	case *ast.CastExpr:
		arg, err := b.Bind(e.Expr)
		if err != nil {
			return nil, err
		}
		typ, typmod, err := LookupType(e.Type)
		if err != nil {
			return nil, err
		}
		return CoerceToTarget(arg, typ, typmod, CoerceExplicit)
	case *ast.FuncCall:
		return b.bindFunc(e)
	case *ast.CoalesceExpr:
		args, err := b.bindList(e.Args)
		if err != nil {
			return nil, err
		}
		typ, mod, err := unify(args, "COALESCE")
		if err != nil {
			return nil, err
		}
		return &CoalesceExpr{Args: args, Typ: typ, Mod: mod}, nil
	case *ast.NullIfExpr:
		l, r, err := b.bind2(e.Left, e.Right)
		if err != nil {
			return nil, err
		}
		op, err := resolveOp("=", []Expr{l, r})
		if err != nil {
			return nil, err
		}
		if op.Op.Result != types.Bool {
			return nil, errorf(CodeDatatypeMismatch, "NULLIF requires = operator to yield boolean")
		}
		return &NullIfExpr{Op: op.Op, Args: op.Args}, nil
	case *ast.MinMaxExpr:
		args, err := b.bindList(e.Args)
		if err != nil {
			return nil, err
		}
		name := "GREATEST"
		if e.Op == ast.Least {
			name = "LEAST"
		}
		typ, mod, err := unify(args, name)
		if err != nil {
			return nil, err
		}
		return &MinMaxExpr{Greatest: e.Op == ast.Greatest, Args: args, Typ: typ, Mod: mod}, nil
	case *ast.SQLValueFunc:
		switch e.Name {
		case "current_timestamp", "localtimestamp":
			// timestamptz does not exist: both are timestamp (UTC).
			return lookupFunc("now", nil)
		}
		return nil, errorf(CodeFeatureNotSupported, "%s is not supported", strings.ToUpper(e.Name))
	case *ast.SubqueryExpr, *ast.ExistsExpr, *ast.QuantifiedExpr:
		return b.bindSubquery(e)
	case *ast.DefaultExpr:
		return nil, errorf(CodeSyntaxError, "DEFAULT is not allowed in this context")
	case *ast.Star:
		return nil, errorf(CodeFeatureNotSupported, "row expansion via \"*\" is not supported here")
	case nil:
		return nil, errorf(CodeInternalError, "nil expression")
	}
	return nil, errorf(CodeFeatureNotSupported, "unsupported expression %T", e)
}

func (b *Binder) bind2(l, r ast.Expr) (Expr, Expr, error) {
	x, err := b.Bind(l)
	if err != nil {
		return nil, nil, err
	}
	y, err := b.Bind(r)
	if err != nil {
		return nil, nil, err
	}
	return x, y, nil
}

func (b *Binder) bindList(list []ast.Expr) ([]Expr, error) {
	out := make([]Expr, len(list))
	for i, a := range list {
		x, err := b.Bind(a)
		if err != nil {
			return nil, err
		}
		out[i] = x
	}
	return out, nil
}

func (b *Binder) bindBool(e ast.Expr, construct string) (Expr, error) {
	x, err := b.Bind(e)
	if err != nil {
		return nil, err
	}
	return CoerceToBool(x, construct)
}

func (b *Binder) bindParam(e *ast.ParamRef) (Expr, error) {
	if b.Scope == nil {
		return nil, errorf(CodeUndefinedParameter, "there is no parameter $%d", e.Number)
	}
	typ, mod, err := b.Scope.ParamType(e.Number)
	if err != nil {
		return nil, err
	}
	return &Param{Number: e.Number, Typ: typ, Mod: mod}, nil
}

// bindAndOr flattens nested ANDs (ORs) into one n-ary BoolExpr.
func (b *Binder) bindAndOr(e *ast.BoolExpr) (Expr, error) {
	op, name := AndOp, "AND"
	if e.Op == ast.Or {
		op, name = OrOp, "OR"
	}
	var args []Expr
	var collect func(x ast.Expr) error
	collect = func(x ast.Expr) error {
		if be, ok := x.(*ast.BoolExpr); ok && be.Op == e.Op {
			if err := collect(be.Left); err != nil {
				return err
			}
			return collect(be.Right)
		}
		a, err := b.bindBool(x, name)
		if err != nil {
			return err
		}
		args = append(args, a)
		return nil
	}
	if err := collect(e); err != nil {
		return nil, err
	}
	return &BoolExpr{Op: op, Args: args}, nil
}

func (b *Binder) bindIs(e *ast.IsExpr) (Expr, error) {
	arg, err := b.Bind(e.Expr)
	if err != nil {
		return nil, err
	}
	if e.Test == ast.IsNull {
		return &NullTest{Arg: arg, Not: e.Not}, nil
	}
	var test BoolTestKind
	var name string
	switch e.Test {
	case ast.IsTrue:
		test, name = IsTrue, "TRUE"
	case ast.IsFalse:
		test, name = IsFalse, "FALSE"
	default:
		test, name = IsUnknown, "UNKNOWN"
	}
	construct := "IS " + name
	if e.Not {
		test++ // IsNotTrue follows IsTrue etc.
		construct = "IS NOT " + name
	}
	if arg, err = CoerceToBool(arg, construct); err != nil {
		return nil, err
	}
	return &BooleanTest{Arg: arg, Test: test}, nil
}

// bindBetween expands BETWEEN like PostgreSQL:
//
//	a BETWEEN x AND y            a >= x AND a <= y
//	a NOT BETWEEN x AND y        a < x OR a > y
//	a BETWEEN SYMMETRIC x AND y  (a >= x AND a <= y) OR (a >= y AND a <= x)
//
// a is evaluated once per comparison, as in PostgreSQL.
func (b *Binder) bindBetween(e *ast.BetweenExpr) (Expr, error) {
	a, err := b.Bind(e.Expr)
	if err != nil {
		return nil, err
	}
	lo, hi, err := b.bind2(e.Low, e.High)
	if err != nil {
		return nil, err
	}
	pair := func(x, y Expr) (Expr, error) {
		op1, op2, bo := ">=", "<=", AndOp
		if e.Not {
			op1, op2, bo = "<", ">", OrOp
		}
		c1, err := resolveOp(op1, []Expr{a, x})
		if err != nil {
			return nil, err
		}
		c2, err := resolveOp(op2, []Expr{a, y})
		if err != nil {
			return nil, err
		}
		return &BoolExpr{Op: bo, Args: []Expr{c1, c2}}, nil
	}
	r1, err := pair(lo, hi)
	if err != nil || !e.Symmetric {
		return r1, err
	}
	r2, err := pair(hi, lo)
	if err != nil {
		return nil, err
	}
	if e.Not {
		return &BoolExpr{Op: AndOp, Args: []Expr{r1, r2}}, nil
	}
	return &BoolExpr{Op: OrOp, Args: []Expr{r1, r2}}, nil
}

// bindIn binds a [NOT] IN (list) like PostgreSQL's transformAExprIn: if
// the operand and the list items have a common type, the result is
// a = ANY (list) (a <> ALL (list) for NOT IN) with the items coerced to
// it; otherwise an OR (AND) of individual comparisons.
func (b *Binder) bindIn(e *ast.InExpr) (Expr, error) {
	left, err := b.Bind(e.Expr)
	if err != nil {
		return nil, err
	}
	list, err := b.bindList(e.List)
	if err != nil {
		return nil, err
	}
	opName := "="
	if e.Not {
		opName = "<>"
	}
	all := append([]Expr{left}, list...)
	if typ, _, ok, _ := commonType(all, ""); ok {
		items := append([]Expr(nil), list...)
		if err := coerceAll(items, typ); err == nil {
			op, err := lookupOp(opName, []types.ID{left.Type(), typ})
			if err == nil && op.Result == types.Bool {
				l, err := implicitTo(left, op.Left)
				if err != nil {
					return nil, err
				}
				if err := coerceAll(items, op.Right); err != nil {
					return nil, err
				}
				return &ScalarArrayOpExpr{Op: op, UseOr: !e.Not, Left: l, List: items}, nil
			}
		}
	}
	args := make([]Expr, len(list))
	for i, x := range list {
		c, err := resolveOp(opName, []Expr{left, x})
		if err != nil {
			return nil, err
		}
		if c.Op.Result != types.Bool {
			return nil, errorf(CodeDatatypeMismatch, "argument of IN must be type boolean, not type %s", typeName(c.Op.Result))
		}
		args[i] = c
	}
	if len(args) == 1 {
		return args[0], nil
	}
	if e.Not {
		return &BoolExpr{Op: AndOp, Args: args}, nil
	}
	return &BoolExpr{Op: OrOp, Args: args}, nil
}

func (b *Binder) bindLike(e *ast.LikeExpr) (Expr, error) {
	arg, pat, err := b.bind2(e.Expr, e.Pattern)
	if err != nil {
		return nil, err
	}
	name := "~~"
	if e.CaseInsensitive {
		name = "~~*"
	}
	if e.Not {
		name = "!" + name
	}
	op, err := resolveOp(name, []Expr{arg, pat})
	if err != nil {
		return nil, err
	}
	l := &LikeExpr{Arg: op.Args[0], Pattern: op.Args[1], CaseInsensitive: e.CaseInsensitive, Not: e.Not}
	if e.Escape != nil {
		esc, err := b.Bind(e.Escape)
		if err != nil {
			return nil, err
		}
		if !CanCoerce(esc.Type(), types.Text, CoerceImplicit) {
			return nil, errorf(CodeUndefinedFunction, "function like_escape(text, %s) does not exist", typeName(esc.Type()))
		}
		if l.Escape, err = implicitTo(esc, types.Text); err != nil {
			return nil, err
		}
	}
	l.precompile()
	return l, nil
}

func (b *Binder) bindCase(e *ast.CaseExpr) (Expr, error) {
	c := &CaseExpr{}
	var test *CaseTestExpr
	if e.Operand != nil {
		arg, err := b.Bind(e.Operand)
		if err != nil {
			return nil, err
		}
		if arg.Type() == Unknown {
			arg = ResolveUnknown(arg)
		}
		c.Arg = arg
		test = &CaseTestExpr{Typ: arg.Type(), Mod: arg.Typmod()}
	}
	results := make([]Expr, 0, len(e.Whens)+1)
	for _, w := range e.Whens {
		var cond Expr
		var err error
		if test != nil {
			v, err := b.Bind(w.Cond)
			if err != nil {
				return nil, err
			}
			op, err := resolveOp("=", []Expr{test, v})
			if err != nil {
				return nil, err
			}
			if cond, err = CoerceToBool(op, "CASE/WHEN"); err != nil {
				return nil, err
			}
		} else if cond, err = b.bindBool(w.Cond, "CASE/WHEN"); err != nil {
			return nil, err
		}
		r, err := b.Bind(w.Result)
		if err != nil {
			return nil, err
		}
		c.Whens = append(c.Whens, CaseWhen{Cond: cond})
		results = append(results, r)
	}
	if e.Else != nil {
		r, err := b.Bind(e.Else)
		if err != nil {
			return nil, err
		}
		results = append(results, r)
	} else {
		results = append(results, &Const{Typ: Unknown, Mod: types.NoTypmod})
	}
	typ, mod, err := unify(results, "CASE")
	if err != nil {
		return nil, err
	}
	for i := range c.Whens {
		c.Whens[i].Result = results[i]
	}
	c.Else = results[len(results)-1]
	c.Typ, c.Mod = typ, mod
	return c, nil
}

// unify coerces exprs in place to their common type (select_common_type)
// and returns it.
func unify(exprs []Expr, construct string) (types.ID, int32, error) {
	typ, mod, _, err := commonType(exprs, construct)
	if err != nil {
		return 0, 0, err
	}
	if err := coerceAll(exprs, typ); err != nil {
		return 0, 0, err
	}
	return typ, mod, nil
}

func (b *Binder) bindFunc(e *ast.FuncCall) (Expr, error) {
	if e.Schema != "" && e.Schema != "pg_catalog" {
		return nil, errorf(CodeUndefinedFunction, "function %s.%s does not exist", e.Schema, e.Name)
	}
	if isAggregate(e.Name) || e.Star || e.Distinct {
		if h, ok := b.Scope.(AggregateBinder); ok {
			return h.BindAggregate(b, e)
		}
		if !isAggregate(e.Name) {
			what := "*"
			if e.Distinct {
				what = "DISTINCT"
			}
			if what == "*" {
				return nil, errorf(CodeWrongObjectType, "%s(*) specified, but %s is not an aggregate function", e.Name, e.Name)
			}
			return nil, errorf(CodeWrongObjectType, "DISTINCT specified, but %s is not an aggregate function", e.Name)
		}
		return nil, errorf(CodeFeatureNotSupported, "aggregate function %s is not supported", e.Name)
	}
	args, err := b.bindList(e.Args)
	if err != nil {
		return nil, err
	}
	return lookupFunc(e.Name, args)
}

func (b *Binder) bindSubquery(e ast.Expr) (Expr, error) {
	if h, ok := b.Scope.(SubqueryBinder); ok {
		return h.BindSubquery(b, e)
	}
	return nil, errorf(CodeFeatureNotSupported, "subqueries are not supported")
}

// concatOp resolves || like PostgreSQL's textcat / textanycat /
// anytextcat: string (or unknown) || string is text concatenation; if
// only one side is a string (or unknown), the other side is cast to text
// (booleans become 'true'/'false'); otherwise the operator does not
// exist.
func concatOp(l, r Expr) (Expr, error) {
	isStr := func(t types.ID) bool { return t == Unknown || t.IsString() }
	lt, rt := l.Type(), r.Type()
	if !isStr(lt) && !isStr(rt) {
		return nil, errorf(CodeUndefinedFunction, "operator does not exist: %s || %s", typeName(lt), typeName(rt))
	}
	op := binaryOps["||"][0]
	args := []Expr{l, r}
	for i, a := range args {
		ctx := CoerceImplicit
		if !isStr(a.Type()) {
			ctx = CoerceExplicit // anytextcat applies $n::text
		}
		c, ok, err := coerce(a, types.Text, types.NoTypmod, ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errorf(CodeUndefinedFunction, "operator does not exist: %s || %s", typeName(lt), typeName(rt))
		}
		args[i] = c
	}
	return &OpExpr{Op: op, Args: args}, nil
}
