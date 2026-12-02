package expr

import (
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Eval returns the constant.
func (e *Const) Eval(*EvalContext, []types.Datum) (types.Datum, error) { return e.Value, nil }

// Eval returns row[Index].
func (e *ColumnVar) Eval(_ *EvalContext, row []types.Datum) (types.Datum, error) {
	if e.Index < 0 || e.Index >= len(row) {
		return types.Datum{}, errorf(CodeInternalError, "column index %d out of range for row of %d columns", e.Index, len(row))
	}
	return row[e.Index], nil
}

// Eval returns the parameter value converted to the parameter's type.
func (e *Param) Eval(ctx *EvalContext, _ []types.Datum) (types.Datum, error) {
	if e.Number < 1 || e.Number > len(ctx.Params) {
		return types.Datum{}, errorf(CodeUndefinedParameter, "there is no parameter $%d", e.Number)
	}
	d := ctx.Params[e.Number-1]
	if d.IsNull() {
		return types.NullOf(e.Typ), nil
	}
	if e.Typ == Unknown || (d.Type() == e.Typ && e.Mod < 0) {
		return d, nil
	}
	return castDatum(d, e.Typ, e.Mod, CoerceAssignment)
}

// Eval returns the value of the enclosing simple CASE's operand.
func (e *CaseTestExpr) Eval(ctx *EvalContext, _ []types.Datum) (types.Datum, error) {
	return ctx.caseValue, nil
}

// Eval applies the operator; NULL inputs give NULL.
func (e *OpExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	var a, b types.Datum
	var err error
	if len(e.Args) == 1 {
		if b, err = e.Args[0].Eval(ctx, row); err != nil {
			return types.Datum{}, err
		}
	} else {
		if a, err = e.Args[0].Eval(ctx, row); err != nil {
			return types.Datum{}, err
		}
		if b, err = e.Args[1].Eval(ctx, row); err != nil {
			return types.Datum{}, err
		}
		if a.IsNull() {
			return types.NullOf(e.Op.Result), nil
		}
	}
	if b.IsNull() {
		return types.NullOf(e.Op.Result), nil
	}
	return e.Op.Fn(a, b)
}

// Eval calls the function; for strict functions NULL inputs give NULL.
func (e *FuncExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	var buf [4]types.Datum
	args := buf[:0]
	if len(e.Args) > len(buf) {
		args = make([]types.Datum, 0, len(e.Args))
	}
	hasNull := false
	for _, a := range e.Args {
		d, err := a.Eval(ctx, row)
		if err != nil {
			return types.Datum{}, err
		}
		hasNull = hasNull || d.IsNull()
		args = append(args, d)
	}
	if hasNull && e.Fn.Strict {
		return types.NullOf(e.Fn.Result), nil
	}
	return e.Fn.Fn(ctx, args)
}

// Eval implements SQL three-valued logic: AND is false if any argument is
// false, else NULL if any is NULL, else true (OR dually). Evaluation
// stops at the first deciding argument.
func (e *BoolExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	if e.Op == NotOp {
		d, err := e.Args[0].Eval(ctx, row)
		if err != nil || d.IsNull() {
			return types.NullOf(types.Bool), err
		}
		return types.NewBool(!d.Bool()), nil
	}
	decisive := e.Op == OrOp // OR stops at true, AND at false
	sawNull := false
	for _, a := range e.Args {
		d, err := a.Eval(ctx, row)
		if err != nil {
			return types.Datum{}, err
		}
		if d.IsNull() {
			sawNull = true
		} else if d.Bool() == decisive {
			return types.NewBool(decisive), nil
		}
	}
	if sawNull {
		return types.NullOf(types.Bool), nil
	}
	return types.NewBool(!decisive), nil
}

// Eval tests for NULL; it never returns NULL.
func (e *NullTest) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	d, err := e.Arg.Eval(ctx, row)
	if err != nil {
		return types.Datum{}, err
	}
	return types.NewBool(d.IsNull() != e.Not), nil
}

// Eval applies IS [NOT] TRUE/FALSE/UNKNOWN; it never returns NULL.
func (e *BooleanTest) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	d, err := e.Arg.Eval(ctx, row)
	if err != nil {
		return types.Datum{}, err
	}
	null, v := d.IsNull(), d.Bool()
	var r bool
	switch e.Test {
	case IsTrue:
		r = !null && v
	case IsNotTrue:
		r = null || !v
	case IsFalse:
		r = !null && !v
	case IsNotFalse:
		r = null || v
	case IsUnknown:
		r = null
	case IsNotUnknown:
		r = !null
	}
	return types.NewBool(r), nil
}

// Eval converts the argument.
func (e *Cast) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	d, err := e.Arg.Eval(ctx, row)
	if err != nil {
		return types.Datum{}, err
	}
	return castDatum(d, e.Typ, e.Mod, e.Context)
}

// Eval returns the result of the first arm whose condition is true.
func (e *CaseExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	if e.Arg != nil {
		v, err := e.Arg.Eval(ctx, row)
		if err != nil {
			return types.Datum{}, err
		}
		saved := ctx.caseValue
		ctx.caseValue = v
		defer func() { ctx.caseValue = saved }()
	}
	for _, w := range e.Whens {
		c, err := w.Cond.Eval(ctx, row)
		if err != nil {
			return types.Datum{}, err
		}
		if !c.IsNull() && c.Bool() {
			return w.Result.Eval(ctx, row)
		}
	}
	return e.Else.Eval(ctx, row)
}

// Eval returns the first non-NULL argument; later arguments are not
// evaluated.
func (e *CoalesceExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	for _, a := range e.Args {
		d, err := a.Eval(ctx, row)
		if err != nil || !d.IsNull() {
			return d, err
		}
	}
	return types.NullOf(e.Typ), nil
}

// Eval returns NULL if the arguments are equal, else the first one.
func (e *NullIfExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	a, err := e.Args[0].Eval(ctx, row)
	if err != nil || a.IsNull() {
		return a, err
	}
	b, err := e.Args[1].Eval(ctx, row)
	if err != nil || b.IsNull() {
		return a, err
	}
	eq, err := e.Op.Fn(a, b)
	if err != nil {
		return types.Datum{}, err
	}
	if eq.Bool() {
		return types.NullOf(e.Type()), nil
	}
	return a, nil
}

// Eval returns the greatest/least non-NULL argument.
func (e *MinMaxExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	best := types.NullOf(e.Typ)
	for _, a := range e.Args {
		d, err := a.Eval(ctx, row)
		if err != nil {
			return types.Datum{}, err
		}
		if d.IsNull() {
			continue
		}
		if best.IsNull() {
			best = d
			continue
		}
		c, err := types.Compare(d, best)
		if err != nil {
			return types.Datum{}, err
		}
		if (e.Greatest && c > 0) || (!e.Greatest && c < 0) {
			best = d
		}
	}
	return best, nil
}

// Eval computes Left op ANY/ALL (List) with three-valued logic: ANY is
// true if some comparison is true, else NULL if the left value or some
// comparison is NULL, else false (ALL dually).
func (e *ScalarArrayOpExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	l, err := e.Left.Eval(ctx, row)
	if err != nil {
		return types.Datum{}, err
	}
	if len(e.List) == 0 {
		return types.NewBool(!e.UseOr), nil
	}
	if l.IsNull() {
		return types.NullOf(types.Bool), nil
	}
	sawNull := false
	for _, x := range e.List {
		d, err := x.Eval(ctx, row)
		if err != nil {
			return types.Datum{}, err
		}
		if d.IsNull() {
			sawNull = true
			continue
		}
		r, err := e.Op.Fn(l, d)
		if err != nil {
			return types.Datum{}, err
		}
		if r.Bool() == e.UseOr {
			return types.NewBool(e.UseOr), nil
		}
	}
	if sawNull {
		return types.NullOf(types.Bool), nil
	}
	return types.NewBool(!e.UseOr), nil
}

// Eval compares treating NULLs as ordinary values; it never returns NULL.
func (e *DistinctExpr) Eval(ctx *EvalContext, row []types.Datum) (types.Datum, error) {
	a, err := e.Args[0].Eval(ctx, row)
	if err != nil {
		return types.Datum{}, err
	}
	b, err := e.Args[1].Eval(ctx, row)
	if err != nil {
		return types.Datum{}, err
	}
	var distinct bool
	switch {
	case a.IsNull() || b.IsNull():
		distinct = a.IsNull() != b.IsNull()
	default:
		eq, err := e.Op.Fn(a, b)
		if err != nil {
			return types.Datum{}, err
		}
		distinct = !eq.Bool()
	}
	return types.NewBool(distinct != e.Not), nil
}
