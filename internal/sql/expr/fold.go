package expr

import "github.com/s1mp0l/s1mp0l-db/internal/types"

// Fold returns e with every immutable subexpression whose inputs are all
// constants replaced by its value (PostgreSQL's eval_const_expressions,
// simplified). It also simplifies AND/OR with constant arguments, searched
// CASE arms with constant conditions, and COALESCE with constant
// arguments. Stable and volatile functions (now(), clock_timestamp()),
// parameters and column references are never folded. If evaluating a
// subexpression fails (e.g. 1/0) it is left unfolded so the error is
// raised only if the expression is actually evaluated. The input tree is
// not modified.
func Fold(e Expr) Expr {
	if e == nil {
		return nil
	}
	if children := e.Children(); len(children) > 0 {
		nc := make([]Expr, len(children))
		changed := false
		for i, c := range children {
			nc[i] = Fold(c)
			changed = changed || nc[i] != c
		}
		if changed {
			e = e.WithChildren(nc)
		}
	}
	switch x := e.(type) {
	case *BoolExpr:
		e = simplifyBool(x)
	case *CaseExpr:
		e = simplifyCase(x)
	case *CoalesceExpr:
		e = simplifyCoalesce(x)
	}
	if !foldable(e) {
		return e
	}
	for _, c := range e.Children() {
		if _, ok := c.(*Const); !ok {
			return e
		}
	}
	d, err := e.Eval(&EvalContext{}, nil)
	if err != nil {
		return e
	}
	return &Const{Value: d, Typ: e.Type(), Mod: e.Typmod()}
}

func foldable(e Expr) bool {
	switch x := e.(type) {
	case *OpExpr, *BoolExpr, *NullTest, *BooleanTest, *Cast, *CaseExpr, *CoalesceExpr,
		*NullIfExpr, *MinMaxExpr, *ScalarArrayOpExpr, *DistinctExpr, *LikeExpr:
		return true
	case *FuncExpr:
		return x.Fn.Volatility == Immutable
	case Volatiler:
		return x.Volatility() == Immutable
	}
	return false
}

func simplifyBool(x *BoolExpr) Expr {
	if x.Op == NotOp {
		return x
	}
	decisive := x.Op == OrOp
	var args []Expr
	sawNull := false
	for _, a := range x.Args {
		if c, ok := a.(*Const); ok {
			switch {
			case c.Value.IsNull():
				sawNull = true
			case c.Value.Bool() == decisive:
				return &Const{Value: types.NewBool(decisive), Typ: types.Bool, Mod: types.NoTypmod}
			}
			continue // neutral constant
		}
		args = append(args, a)
	}
	if sawNull {
		args = append(args, &Const{Value: types.NullOf(types.Bool), Typ: types.Bool, Mod: types.NoTypmod})
	}
	switch len(args) {
	case 0:
		return &Const{Value: types.NewBool(!decisive), Typ: types.Bool, Mod: types.NoTypmod}
	case 1:
		return args[0]
	}
	if len(args) == len(x.Args) {
		return x
	}
	return &BoolExpr{Op: x.Op, Args: args}
}

func simplifyCase(x *CaseExpr) Expr {
	if x.Arg != nil {
		return x
	}
	var whens []CaseWhen
	for _, w := range x.Whens {
		if c, ok := w.Cond.(*Const); ok {
			if c.Value.IsNull() || !c.Value.Bool() {
				continue // arm can never be taken
			}
			if len(whens) == 0 {
				return w.Result
			}
			n := *x
			n.Whens = whens
			n.Else = w.Result
			return &n
		}
		whens = append(whens, w)
	}
	if len(whens) == 0 {
		return x.Else
	}
	if len(whens) == len(x.Whens) {
		return x
	}
	n := *x
	n.Whens = whens
	return &n
}

func simplifyCoalesce(x *CoalesceExpr) Expr {
	var args []Expr
	for _, a := range x.Args {
		if c, ok := a.(*Const); ok {
			if c.Value.IsNull() {
				continue
			}
			if len(args) == 0 {
				return c
			}
			args = append(args, c)
			break // later arguments are unreachable
		}
		args = append(args, a)
	}
	switch len(args) {
	case 0:
		return &Const{Value: types.NullOf(x.Typ), Typ: x.Typ, Mod: x.Mod}
	case 1:
		return args[0]
	}
	if len(args) == len(x.Args) {
		return x
	}
	n := *x
	n.Args = args
	return &n
}
