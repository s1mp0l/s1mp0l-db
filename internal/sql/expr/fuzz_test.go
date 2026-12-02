package expr

import (
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// exprGen generates random expression strings from a small grammar that
// covers every construct the binder supports, with a bias towards
// well-typed expressions but plenty of ill-typed ones too.
type exprGen struct{ r *rand.Rand }

var (
	genLiterals = []string{
		"0", "1", "-1", "2147483647", "-2147483648", "9223372036854775807", "2147483648",
		"1.5", "-0.0", "1e308", "1e-308", "'NaN'::float8", "'Infinity'::float8",
		"'abc'", "''", "'5'", "'t'", "'2000-01-01'", "'a%_\\'", "'héllo'",
		"true", "false", "NULL", "timestamp '2024-01-01 10:00'", "$1", "$2",
	}
	genColumns  = []string{"i4", "i8", "f8", "t", "v", "b", "ts", "n", "x.i4"}
	genBinOps   = []string{"+", "-", "*", "/", "%", "^", "||", "=", "<>", "<", ">", "<=", ">=", "AND", "OR", "~~"}
	genFuncs1   = []string{"lower", "upper", "length", "abs", "round", "floor", "ceil", "btrim", "sqrt", "trunc", "sign", "now"}
	genFuncs2   = []string{"substr", "mod", "round", "ltrim", "left", "right", "strpos", "repeat", "power", "nullif", "concat"}
	genTypes    = []string{"int", "int8", "float8", "text", "varchar(3)", "bool", "timestamp"}
	genUnaryOps = []string{"-", "+", "NOT "}
)

func (g *exprGen) expr(depth int) string {
	if depth <= 0 || g.r.Intn(4) == 0 {
		if g.r.Intn(2) == 0 {
			return genLiterals[g.r.Intn(len(genLiterals))]
		}
		return genColumns[g.r.Intn(len(genColumns))]
	}
	d := depth - 1
	switch g.r.Intn(16) {
	case 0, 1, 2:
		return "(" + g.expr(d) + " " + genBinOps[g.r.Intn(len(genBinOps))] + " " + g.expr(d) + ")"
	case 3:
		return "(" + genUnaryOps[g.r.Intn(len(genUnaryOps))] + g.expr(d) + ")"
	case 4:
		f := genFuncs1[g.r.Intn(len(genFuncs1))]
		if f == "now" {
			return "now()"
		}
		return f + "(" + g.expr(d) + ")"
	case 5:
		return genFuncs2[g.r.Intn(len(genFuncs2))] + "(" + g.expr(d) + ", " + g.expr(d) + ")"
	case 6:
		return "CAST(" + g.expr(d) + " AS " + genTypes[g.r.Intn(len(genTypes))] + ")"
	case 7:
		var b strings.Builder
		b.WriteString("CASE")
		simple := g.r.Intn(2) == 0
		if simple {
			b.WriteString(" " + g.expr(d))
		}
		for i := 0; i <= g.r.Intn(3); i++ {
			b.WriteString(" WHEN " + g.expr(d) + " THEN " + g.expr(d))
		}
		if g.r.Intn(2) == 0 {
			b.WriteString(" ELSE " + g.expr(d))
		}
		return b.String() + " END"
	case 8:
		return "(" + g.expr(d) + g.not() + " IN (" + g.list(d) + "))"
	case 9:
		sym := ""
		if g.r.Intn(3) == 0 {
			sym = " SYMMETRIC"
		}
		return "(" + g.expr(d) + g.not() + " BETWEEN" + sym + " " + g.expr(d) + " AND " + g.expr(d) + ")"
	case 10:
		op := " LIKE "
		if g.r.Intn(2) == 0 {
			op = " ILIKE "
		}
		s := "(" + g.expr(d) + g.not() + op + g.expr(d)
		if g.r.Intn(3) == 0 {
			s += " ESCAPE " + []string{"'!'", "''", "'ab'", "t", "NULL"}[g.r.Intn(5)]
		}
		return s + ")"
	case 11:
		return "(" + g.expr(d) + " IS" + g.not() + " " + []string{"NULL", "TRUE", "FALSE", "UNKNOWN"}[g.r.Intn(4)] + ")"
	case 12:
		return "(" + g.expr(d) + " IS" + g.not() + " DISTINCT FROM " + g.expr(d) + ")"
	case 13:
		return []string{"coalesce", "greatest", "least", "concat"}[g.r.Intn(4)] + "(" + g.list(d) + ")"
	case 14:
		return "nullif(" + g.expr(d) + ", " + g.expr(d) + ")"
	}
	return g.expr(d) + "::" + genTypes[g.r.Intn(len(genTypes))]
}

func (g *exprGen) not() string {
	if g.r.Intn(3) == 0 {
		return " NOT"
	}
	return ""
}

func (g *exprGen) list(d int) string {
	n := 1 + g.r.Intn(3)
	parts := make([]string, n)
	for i := range parts {
		parts[i] = g.expr(d)
	}
	return strings.Join(parts, ", ")
}

// randomRow returns a row for testScope with random (often extreme or
// NULL) values of the right types.
func randomRow(r *rand.Rand) []types.Datum {
	pick := func(nul types.ID, vals ...types.Datum) types.Datum {
		if r.Intn(5) == 0 {
			return types.NullOf(nul)
		}
		return vals[r.Intn(len(vals))]
	}
	return []types.Datum{
		pick(types.Int4, types.NewInt4(0), types.NewInt4(5), types.NewInt4(-1), types.NewInt4(math.MaxInt32), types.NewInt4(math.MinInt32)),
		pick(types.Int8, types.NewInt8(0), types.NewInt8(7), types.NewInt8(math.MaxInt64), types.NewInt8(math.MinInt64)),
		pick(types.Float8, types.NewFloat8(0), types.NewFloat8(1.5), types.NewFloat8(math.NaN()), types.NewFloat8(math.Inf(-1)), types.NewFloat8(-1e300)),
		pick(types.Text, types.NewText(""), types.NewText("hello"), types.NewText("5"), types.NewText("%\\")),
		pick(types.Varchar, types.NewVarchar("ab"), types.NewVarchar("")),
		pick(types.Bool, types.NewBool(true), types.NewBool(false)),
		pick(types.Timestamp, types.NewTimestamp(0), types.NewTimestamp(types.TimestampInfinity)),
		types.NullOf(types.Int4),
		types.NewInt4(1), types.NewInt4(2),
	}
}

// checkProperty parses, binds and evaluates src on several rows and checks
// invariants: no panics, every error has a specific SQLSTATE (never
// XX000), result datums have the expression's type, and Fold does not
// change results.
func checkProperty(t *testing.T, src string, r *rand.Rand) {
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("panic on %q: %v", src, p)
		}
	}()
	a, err := parser.ParseExpr(src)
	if err != nil {
		return
	}
	e, err := Bind(a, testScope())
	if err != nil {
		if errs.CodeOf(err) == errs.InternalError {
			t.Errorf("%s: bind error without SQLSTATE: %v", src, err)
		}
		return
	}
	_ = e.String()
	f := Fold(e)
	for i := 0; i < 4; i++ {
		row := randomRow(r)
		ctx := &EvalContext{Params: []types.Datum{types.NewInt4(3), types.NewText("7")}, TxnTimestamp: testNow}
		d, err := e.Eval(ctx, row)
		if err != nil {
			if errs.CodeOf(err) == errs.InternalError {
				t.Errorf("%s: eval error without SQLSTATE: %v", src, err)
			}
		} else if e.Type() != Unknown && d.Type() != e.Type() {
			t.Errorf("%s: datum type %s, expression type %s", src, d.Type(), e.Type())
		}
		fd, ferr := f.Eval(ctx, row)
		if (err == nil) != (ferr == nil) {
			// Folding may only remove errors in branches that cannot be
			// reached, never add or remove errors on evaluated paths.
			t.Errorf("%s: unfolded err %v, folded err %v (folded: %s)", src, err, ferr, f)
		} else if err == nil && (show(d) != show(fd) || d.Type() != fd.Type()) {
			t.Errorf("%s: unfolded %s %s, folded %s %s (folded: %s)", src, show(d), d.Type(), show(fd), fd.Type(), f)
		}
	}
}

func TestRandomExpressions(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	g := &exprGen{r: r}
	n := 20000
	if testing.Short() {
		n = 2000
	}
	bound := 0
	for i := 0; i < n; i++ {
		src := g.expr(4)
		checkProperty(t, src, r)
		if a, err := parser.ParseExpr(src); err == nil {
			if _, err := Bind(a, testScope()); err == nil {
				bound++
			}
		}
		if t.Failed() {
			break
		}
	}
	// The generator should produce a healthy share of valid expressions.
	if bound < n/10 {
		t.Errorf("only %d of %d random expressions bound", bound, n)
	}
	t.Logf("%d of %d random expressions bound", bound, n)
}

func FuzzBindEval(f *testing.F) {
	g := &exprGen{r: rand.New(rand.NewSource(2))}
	for i := 0; i < 50; i++ {
		f.Add(g.expr(3))
	}
	f.Add("CASE 1 WHEN 1 THEN 'a' END || 1")
	f.Fuzz(func(t *testing.T, src string) {
		checkProperty(t, src, rand.New(rand.NewSource(int64(len(src)))))
	})
}

func ExampleBind() {
	scope := &TableScope{Columns: []ScopeColumn{{Table: "t", Name: "qty", Type: types.Int4, Typmod: -1}}}
	a, _ := parser.ParseExpr("qty * 2 + '1' > 10.5")
	e, _ := Bind(a, scope)
	d, _ := e.Eval(&EvalContext{}, []types.Datum{types.NewInt4(5)})
	fmt.Println(e, e.Type(), d)
	// Output: (((qty * 2) + 1)::double precision > '10.5'::double precision) boolean t
}
