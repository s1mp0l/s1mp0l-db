package expr

import (
	"math"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Operator is a built-in operator. Left is types.Invalid for prefix
// operators. Fn receives non-NULL arguments of the declared input types
// (all built-in operators are strict: a NULL input yields NULL).
type Operator struct {
	Name        string
	Left, Right types.ID
	Result      types.ID
	Fn          func(a, b types.Datum) (types.Datum, error)
}

// Prefix reports whether o is a prefix (unary) operator.
func (o *Operator) Prefix() bool { return o.Left == types.Invalid }

func (o *Operator) argTypes() []types.ID {
	if o.Prefix() {
		return []types.ID{o.Right}
	}
	return []types.ID{o.Left, o.Right}
}

var (
	binaryOps = map[string][]*Operator{}
	prefixOps = map[string][]*Operator{}
)

func addOp(name string, l, r, res types.ID, fn func(a, b types.Datum) (types.Datum, error)) {
	op := &Operator{Name: name, Left: l, Right: r, Result: res, Fn: fn}
	if l == types.Invalid {
		prefixOps[name] = append(prefixOps[name], op)
	} else {
		binaryOps[name] = append(binaryOps[name], op)
	}
}

func init() {
	// Comparisons. int4/int8 have cross-type operators as in PostgreSQL;
	// int/float8 comparisons go through the implicit cast to float8.
	cmpTypes := [][2]types.ID{
		{types.Bool, types.Bool},
		{types.Int4, types.Int4}, {types.Int4, types.Int8}, {types.Int8, types.Int4}, {types.Int8, types.Int8},
		{types.Float8, types.Float8},
		{types.Text, types.Text},
		{types.Timestamp, types.Timestamp},
	}
	cmps := []struct {
		name string
		test func(c int) bool
	}{
		{"=", func(c int) bool { return c == 0 }},
		{"<>", func(c int) bool { return c != 0 }},
		{"<", func(c int) bool { return c < 0 }},
		{">", func(c int) bool { return c > 0 }},
		{"<=", func(c int) bool { return c <= 0 }},
		{">=", func(c int) bool { return c >= 0 }},
	}
	for _, c := range cmps {
		test := c.test
		fn := func(a, b types.Datum) (types.Datum, error) {
			r, err := types.Compare(a, b)
			if err != nil {
				return types.Datum{}, err
			}
			return types.NewBool(test(r)), nil
		}
		for _, t := range cmpTypes {
			addOp(c.name, t[0], t[1], types.Bool, fn)
		}
	}

	// Integer arithmetic.
	for _, t := range [][3]types.ID{
		{types.Int4, types.Int4, types.Int4},
		{types.Int4, types.Int8, types.Int8},
		{types.Int8, types.Int4, types.Int8},
		{types.Int8, types.Int8, types.Int8},
	} {
		res := t[2]
		addOp("+", t[0], t[1], res, func(a, b types.Datum) (types.Datum, error) {
			v, ok := addInt(a.Int(), b.Int())
			return intResult(res, v, ok)
		})
		addOp("-", t[0], t[1], res, func(a, b types.Datum) (types.Datum, error) {
			v, ok := subInt(a.Int(), b.Int())
			return intResult(res, v, ok)
		})
		addOp("*", t[0], t[1], res, func(a, b types.Datum) (types.Datum, error) {
			v, ok := mulInt(a.Int(), b.Int())
			return intResult(res, v, ok)
		})
		addOp("/", t[0], t[1], res, func(a, b types.Datum) (types.Datum, error) {
			x, y := a.Int(), b.Int()
			if y == 0 {
				return types.Datum{}, errDivByZero
			}
			if y == -1 {
				v, ok := subInt(0, x)
				return intResult(res, v, ok)
			}
			return intResult(res, x/y, true)
		})
	}
	for _, t := range []types.ID{types.Int4, types.Int8} {
		res := t
		addOp("%", t, t, t, func(a, b types.Datum) (types.Datum, error) { return modInt(res, a.Int(), b.Int()) })
		addOp("-", types.Invalid, t, t, func(_, b types.Datum) (types.Datum, error) { v, ok := subInt(0, b.Int()); return intResult(res, v, ok) })
		addOp("+", types.Invalid, t, t, func(_, b types.Datum) (types.Datum, error) { return b, nil })
	}

	// float8 arithmetic.
	f8 := types.Float8
	addOp("+", f8, f8, f8, func(a, b types.Datum) (types.Datum, error) {
		x, y := a.Float8(), b.Float8()
		return floatResult(x+y, x, y, false)
	})
	addOp("-", f8, f8, f8, func(a, b types.Datum) (types.Datum, error) {
		x, y := a.Float8(), b.Float8()
		return floatResult(x-y, x, y, false)
	})
	addOp("*", f8, f8, f8, func(a, b types.Datum) (types.Datum, error) {
		x, y := a.Float8(), b.Float8()
		return floatResult(x*y, x, y, x != 0 && y != 0)
	})
	addOp("/", f8, f8, f8, func(a, b types.Datum) (types.Datum, error) { return float8Div(a.Float8(), b.Float8()) })
	// float8 % float8 does not exist in PostgreSQL; it stands in for
	// numeric % numeric (decimal constants are float8 here).
	addOp("%", f8, f8, f8, func(a, b types.Datum) (types.Datum, error) { return float8Mod(a.Float8(), b.Float8()) })
	addOp("^", f8, f8, f8, func(a, b types.Datum) (types.Datum, error) { return float8Pow(a.Float8(), b.Float8()) })
	addOp("-", types.Invalid, f8, f8, func(_, b types.Datum) (types.Datum, error) { return types.NewFloat8(-b.Float8()), nil })
	addOp("+", types.Invalid, f8, f8, func(_, b types.Datum) (types.Datum, error) { return b, nil })

	// Text.
	tx := types.Text
	addOp("||", tx, tx, tx, func(a, b types.Datum) (types.Datum, error) { return types.NewText(a.Text() + b.Text()), nil })
	for _, l := range []struct {
		name   string
		ci, ne bool
	}{{"~~", false, false}, {"!~~", false, true}, {"~~*", true, false}, {"!~~*", true, true}} {
		addOp(l.name, tx, tx, types.Bool, func(a, b types.Datum) (types.Datum, error) {
			p, err := compileLike(b.Text(), '\\', true, l.ci)
			if err != nil {
				return types.Datum{}, err
			}
			return types.NewBool(p.match(a.Text()) != l.ne), nil
		})
	}
}

// intResult range-checks v for type res (int4 or int8). ok == false means
// the int64 computation itself overflowed.
func intResult(res types.ID, v int64, ok bool) (types.Datum, error) {
	if res == types.Int4 {
		if !ok || v < math.MinInt32 || v > math.MaxInt32 {
			return types.Datum{}, errInt4Range
		}
		return types.NewInt4(int32(v)), nil
	}
	if !ok {
		return types.Datum{}, errInt8Range
	}
	return types.NewInt8(v), nil
}

func addInt(a, b int64) (int64, bool) {
	r := a + b
	return r, (a >= 0) != (b >= 0) || (r >= 0) == (a >= 0)
}

func subInt(a, b int64) (int64, bool) {
	r := a - b
	return r, (a >= 0) == (b >= 0) || (r >= 0) == (a >= 0)
}

func mulInt(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	r := a * b
	if (a == -1 && b == math.MinInt64) || (b == -1 && a == math.MinInt64) || r/b != a {
		return r, false
	}
	return r, true
}

func modInt(res types.ID, a, b int64) (types.Datum, error) {
	if b == 0 {
		return types.Datum{}, errDivByZero
	}
	if b == -1 {
		// Avoids the MinInt % -1 trap; the result is always 0.
		return intResult(res, 0, true)
	}
	// Go's % truncates like C: the result has the sign of the dividend.
	return intResult(res, a%b, true)
}

// floatResult applies PostgreSQL's float overflow/underflow checks:
// an infinite result from finite inputs is an overflow; a zero result
// is an underflow when zeroCheck says the inputs could not produce zero.
func floatResult(r, x, y float64, zeroCheck bool) (types.Datum, error) {
	if math.IsInf(r, 0) && !math.IsInf(x, 0) && !math.IsInf(y, 0) {
		return types.Datum{}, errOverflow
	}
	if r == 0 && zeroCheck {
		return types.Datum{}, errUnderflow
	}
	return types.NewFloat8(r), nil
}

func float8Div(x, y float64) (types.Datum, error) {
	if y == 0 && !math.IsNaN(x) {
		return types.Datum{}, errDivByZero
	}
	return floatResult(x/y, x, y, x != 0 && !math.IsInf(y, 0))
}

func float8Mod(x, y float64) (types.Datum, error) {
	if y == 0 && !math.IsNaN(x) {
		return types.Datum{}, errDivByZero
	}
	return types.NewFloat8(math.Mod(x, y)), nil
}

// float8Pow is PostgreSQL's dpow.
func float8Pow(x, y float64) (types.Datum, error) {
	if math.IsNaN(x) {
		if math.IsNaN(y) || y != 0 {
			return types.NewFloat8(math.NaN()), nil
		}
		return types.NewFloat8(1), nil
	}
	if math.IsNaN(y) {
		if x != 1 {
			return types.NewFloat8(math.NaN()), nil
		}
		return types.NewFloat8(1), nil
	}
	if x == 0 && y < 0 {
		return types.Datum{}, errorf(CodeInvalidArgumentForPower, "zero raised to a negative power is undefined")
	}
	if x < 0 && math.Floor(y) != y {
		return types.Datum{}, errorf(CodeInvalidArgumentForPower, "a negative number raised to a non-integer power yields a complex result")
	}
	r := math.Pow(x, y)
	if math.IsInf(r, 0) && !math.IsInf(x, 0) && !math.IsInf(y, 0) {
		return types.Datum{}, errOverflow
	}
	if r == 0 && x != 0 && !math.IsInf(x, 0) && !math.IsInf(y, 0) {
		return types.Datum{}, errUnderflow
	}
	return types.NewFloat8(r), nil
}

// ---------------------------------------------------------------------------
// Resolution

// resolveOp chooses the operator name for the argument expressions (one
// for prefix operators, two for infix), following PostgreSQL's
// oper_select_candidate, and returns the OpExpr with coerced arguments.
func resolveOp(name string, args []Expr) (*OpExpr, error) {
	op, err := lookupOp(name, exprTypes(args))
	if err != nil {
		return nil, err
	}
	return makeOpExpr(op, args)
}

func makeOpExpr(op *Operator, args []Expr) (*OpExpr, error) {
	want := op.argTypes()
	out := make([]Expr, len(args))
	for i, a := range args {
		c, err := implicitTo(a, want[i])
		if err != nil {
			return nil, err
		}
		out[i] = c
	}
	return &OpExpr{Op: op, Args: out}, nil
}

func exprTypes(args []Expr) []types.ID {
	ts := make([]types.ID, len(args))
	for i, a := range args {
		ts[i] = a.Type()
	}
	return ts
}

// lookupOp resolves an operator by name and input types (one type for a
// prefix operator).
func lookupOp(name string, in []types.ID) (*Operator, error) {
	var cands []*Operator
	if len(in) == 1 {
		cands = prefixOps[name]
	} else {
		cands = binaryOps[name]
	}
	sigs := make([][]types.ID, len(cands))
	for i, c := range cands {
		sigs[i] = c.argTypes()
	}
	// binary_oper_exact: with one unknown input, try the other's type.
	if len(in) == 2 && (in[0] == Unknown) != (in[1] == Unknown) {
		t := in[0]
		if t == Unknown {
			t = in[1]
		}
		for i, s := range sigs {
			if s[0] == t && s[1] == t {
				return cands[i], nil
			}
		}
	}
	i, ambiguous := selectCandidate(in, sigs)
	if i >= 0 {
		return cands[i], nil
	}
	sig := opSignature(name, in)
	if ambiguous {
		return nil, errorf(CodeAmbiguousFunction, "operator is not unique: %s", sig)
	}
	return nil, errorf(CodeUndefinedFunction, "operator does not exist: %s", sig)
}

func opSignature(name string, in []types.ID) string {
	if len(in) == 1 {
		return name + " " + typeName(in[0])
	}
	return typeName(in[0]) + " " + name + " " + typeName(in[1])
}

func funcSignature(name string, in []types.ID) string {
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('(')
	for i, t := range in {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(typeName(t))
	}
	b.WriteByte(')')
	return b.String()
}

// selectCandidate implements PostgreSQL's function/operator candidate
// selection (func_match_argtypes + func_select_candidate) over candidate
// signatures of the same arity as in. It returns the index of the chosen
// candidate, or -1 and whether the failure was an ambiguity.
func selectCandidate(in []types.ID, cands [][]types.ID) (int, bool) {
	// Exact match.
	for i, c := range cands {
		if equalTypes(in, c) {
			return i, false
		}
	}
	// Candidates reachable by implicit coercion.
	var idx []int
	for i, c := range cands {
		if len(c) != len(in) {
			continue
		}
		ok := true
		for j := range in {
			if !CanCoerce(in[j], c[j], CoerceImplicit) {
				ok = false
				break
			}
		}
		if ok {
			idx = append(idx, i)
		}
	}
	switch len(idx) {
	case 0:
		return -1, false
	case 1:
		return idx[0], false
	}
	nunknown := 0
	for _, t := range in {
		if t == Unknown {
			nunknown++
		}
	}
	// Most exact matches on known input types.
	idx = keepMax(idx, func(c []types.ID) int {
		n := 0
		for j, t := range in {
			if t != Unknown && c[j] == t {
				n++
			}
		}
		return n
	}, cands)
	if len(idx) == 1 {
		return idx[0], false
	}
	// Most exact-or-preferred (same category) matches where coercion is
	// required.
	idx = keepMax(idx, func(c []types.ID) int {
		n := 0
		for j, t := range in {
			if t != Unknown && (c[j] == t || (isPreferred(c[j]) && category(c[j]) == category(t))) {
				n++
			}
		}
		return n
	}, cands)
	if len(idx) == 1 {
		return idx[0], false
	}
	if nunknown == 0 {
		return -1, true
	}
	// Resolve unknown inputs by category, preferring string.
	resolved := true
	slotCat := make([]byte, len(in))
	slotPref := make([]bool, len(in))
	for j, t := range in {
		if t != Unknown {
			continue
		}
		conflict := false
		for _, i := range idx {
			ct := cands[i][j]
			cc, cp := category(ct), isPreferred(ct)
			switch {
			case slotCat[j] == 0:
				slotCat[j], slotPref[j] = cc, cp
			case cc == slotCat[j]:
				slotPref[j] = slotPref[j] || cp
			case cc == catString:
				slotCat[j], slotPref[j] = cc, cp
			default:
				conflict = true
			}
		}
		if conflict && slotCat[j] != catString {
			resolved = false
			break
		}
	}
	if resolved {
		var keep []int
		for _, i := range idx {
			ok := true
			for j, t := range in {
				if t != Unknown {
					continue
				}
				ct := cands[i][j]
				if category(ct) != slotCat[j] || (slotPref[j] && !isPreferred(ct)) {
					ok = false
					break
				}
			}
			if ok {
				keep = append(keep, i)
			}
		}
		if len(keep) == 1 {
			return keep[0], false
		}
		if len(keep) > 0 {
			idx = keep
		}
	}
	// Last gasp: assume the unknowns have the (single) known input type.
	if nunknown < len(in) {
		known := Unknown
		for _, t := range in {
			if t == Unknown {
				continue
			}
			if known == Unknown {
				known = t
			} else if known != t {
				return -1, true
			}
		}
		found := -1
		for _, i := range idx {
			ok := true
			for j := range in {
				if !CanCoerce(known, cands[i][j], CoerceImplicit) {
					ok = false
					break
				}
			}
			if ok {
				if found >= 0 {
					return -1, true
				}
				found = i
			}
		}
		if found >= 0 {
			return found, false
		}
	}
	return -1, true
}

func keepMax(idx []int, score func([]types.ID) int, cands [][]types.ID) []int {
	best := -1
	var keep []int
	for _, i := range idx {
		s := score(cands[i])
		switch {
		case s > best:
			best = s
			keep = append(keep[:0], i)
		case s == best:
			keep = append(keep, i)
		}
	}
	return keep
}

func equalTypes(a, b []types.ID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
