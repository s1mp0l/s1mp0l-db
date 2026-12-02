package expr

import (
	"math"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Function is a built-in scalar function.
type Function struct {
	Name string
	// Args are the parameter types. If AnyArgs is set, the parameters
	// after the first len(Args) accept any number of values of any type
	// (PostgreSQL's VARIADIC "any"); unknown arguments become text.
	Args    []types.ID
	AnyArgs bool
	Result  types.ID
	// Strict functions return NULL without being called when any argument
	// is NULL.
	Strict     bool
	Volatility Volatility
	Fn         func(ctx *EvalContext, args []types.Datum) (types.Datum, error)
}

var funcs = map[string][]*Function{}

func addFunc(f *Function) { funcs[f.Name] = append(funcs[f.Name], f) }

// strictFn registers an immutable strict function.
func strictFn(name string, args []types.ID, res types.ID, fn func(args []types.Datum) (types.Datum, error)) {
	addFunc(&Function{Name: name, Args: args, Result: res, Strict: true, Volatility: Immutable,
		Fn: func(_ *EvalContext, a []types.Datum) (types.Datum, error) { return fn(a) }})
}

func ids(ts ...types.ID) []types.ID { return ts }

const maxStringLen = 1<<30 - 1 // PostgreSQL's MaxAllocSize-ish limit on text values

func init() {
	tx, i4, i8, f8, ts := types.Text, types.Int4, types.Int8, types.Float8, types.Timestamp

	// Strings.
	strictFn("lower", ids(tx), tx, func(a []types.Datum) (types.Datum, error) { return types.NewText(strings.ToLower(a[0].Text())), nil })
	strictFn("upper", ids(tx), tx, func(a []types.Datum) (types.Datum, error) { return types.NewText(strings.ToUpper(a[0].Text())), nil })
	for _, name := range []string{"length", "char_length", "character_length"} {
		strictFn(name, ids(tx), i4, func(a []types.Datum) (types.Datum, error) {
			return types.NewInt4(int32(utf8.RuneCountInString(a[0].Text()))), nil
		})
	}
	strictFn("octet_length", ids(tx), i4, func(a []types.Datum) (types.Datum, error) { return types.NewInt4(int32(len(a[0].Text()))), nil })
	for _, name := range []string{"substr", "substring"} {
		strictFn(name, ids(tx, i4), tx, func(a []types.Datum) (types.Datum, error) {
			return substr(a[0].Text(), int64(a[1].Int4()), 0, false)
		})
		strictFn(name, ids(tx, i4, i4), tx, func(a []types.Datum) (types.Datum, error) {
			return substr(a[0].Text(), int64(a[1].Int4()), int64(a[2].Int4()), true)
		})
	}
	trims := []struct {
		name        string
		left, right bool
	}{{"btrim", true, true}, {"trim", true, true}, {"ltrim", true, false}, {"rtrim", false, true}}
	for _, t := range trims {
		strictFn(t.name, ids(tx), tx, func(a []types.Datum) (types.Datum, error) {
			return types.NewText(trimChars(a[0].Text(), " ", t.left, t.right)), nil
		})
		strictFn(t.name, ids(tx, tx), tx, func(a []types.Datum) (types.Datum, error) {
			return types.NewText(trimChars(a[0].Text(), a[1].Text(), t.left, t.right)), nil
		})
	}
	strictFn("left", ids(tx, i4), tx, func(a []types.Datum) (types.Datum, error) {
		r := []rune(a[0].Text())
		n := int(a[1].Int4())
		if n < 0 {
			n = max(len(r)+n, 0)
		}
		return types.NewText(string(r[:min(n, len(r))])), nil
	})
	strictFn("right", ids(tx, i4), tx, func(a []types.Datum) (types.Datum, error) {
		r := []rune(a[0].Text())
		n := int(a[1].Int4())
		if n < 0 {
			n = max(len(r)+n, 0)
		}
		return types.NewText(string(r[len(r)-min(n, len(r)):])), nil
	})
	strictFn("replace", ids(tx, tx, tx), tx, func(a []types.Datum) (types.Datum, error) {
		if a[1].Text() == "" {
			return a[0], nil
		}
		s := strings.ReplaceAll(a[0].Text(), a[1].Text(), a[2].Text())
		if len(s) > maxStringLen {
			return types.Datum{}, errorf(CodeProgramLimitExceeded, "requested length too large")
		}
		return types.NewText(s), nil
	})
	strictFn("strpos", ids(tx, tx), i4, func(a []types.Datum) (types.Datum, error) {
		i := strings.Index(a[0].Text(), a[1].Text())
		if i < 0 {
			return types.NewInt4(0), nil
		}
		return types.NewInt4(int32(utf8.RuneCountInString(a[0].Text()[:i]) + 1)), nil
	})
	strictFn("repeat", ids(tx, i4), tx, func(a []types.Datum) (types.Datum, error) {
		n := int64(a[1].Int4())
		if n <= 0 {
			return types.NewText(""), nil
		}
		if int64(len(a[0].Text()))*n > maxStringLen {
			return types.Datum{}, errorf(CodeProgramLimitExceeded, "requested length too large")
		}
		return types.NewText(strings.Repeat(a[0].Text(), int(n))), nil
	})
	addFunc(&Function{Name: "concat", AnyArgs: true, Result: tx, Volatility: Immutable,
		Fn: func(_ *EvalContext, a []types.Datum) (types.Datum, error) { return concatWS("", a) }})
	addFunc(&Function{Name: "concat_ws", Args: ids(tx), AnyArgs: true, Result: tx, Volatility: Immutable,
		Fn: func(_ *EvalContext, a []types.Datum) (types.Datum, error) {
			if a[0].IsNull() {
				return types.NullOf(types.Text), nil
			}
			return concatWS(a[0].Text(), a[1:])
		}})

	// Numbers.
	strictFn("abs", ids(i4), i4, func(a []types.Datum) (types.Datum, error) {
		v := a[0].Int()
		if v < 0 {
			v = -v
		}
		return intResult(i4, v, true)
	})
	strictFn("abs", ids(i8), i8, func(a []types.Datum) (types.Datum, error) {
		v := a[0].Int()
		if v == math.MinInt64 {
			return types.Datum{}, errInt8Range
		}
		if v < 0 {
			v = -v
		}
		return types.NewInt8(v), nil
	})
	float1 := func(name string, fn func(float64) float64) {
		strictFn(name, ids(f8), f8, func(a []types.Datum) (types.Datum, error) { return types.NewFloat8(fn(a[0].Float8())), nil })
	}
	float1("abs", math.Abs)
	float1("round", math.RoundToEven) // float8 round is rint (half to even)
	float1("trunc", math.Trunc)
	float1("floor", math.Floor)
	float1("ceil", math.Ceil)
	float1("ceiling", math.Ceil)
	strictFn("sign", ids(f8), f8, func(a []types.Datum) (types.Datum, error) {
		v := a[0].Float8()
		switch {
		case v > 0:
			return types.NewFloat8(1), nil
		case v < 0:
			return types.NewFloat8(-1), nil
		}
		return types.NewFloat8(v), nil // 0 or NaN
	})
	strictFn("sqrt", ids(f8), f8, func(a []types.Datum) (types.Datum, error) {
		v := a[0].Float8()
		if v < 0 {
			return types.Datum{}, errorf(CodeInvalidArgumentForPower, "cannot take square root of a negative number")
		}
		return types.NewFloat8(math.Sqrt(v)), nil
	})
	for _, name := range []string{"power", "pow"} {
		strictFn(name, ids(f8, f8), f8, func(a []types.Datum) (types.Datum, error) { return float8Pow(a[0].Float8(), a[1].Float8()) })
	}
	// round(float8, int) stands in for round(numeric, int): half away
	// from zero at the given number of decimal places.
	strictFn("round", ids(f8, i4), f8, func(a []types.Datum) (types.Datum, error) {
		v, s := a[0].Float8(), int(a[1].Int4())
		if math.IsNaN(v) || math.IsInf(v, 0) || s > 300 {
			return a[0], nil
		}
		if s < -300 {
			return types.NewFloat8(0), nil
		}
		m := math.Pow10(s)
		r := math.Round(v*m) / m
		if math.IsInf(v*m, 0) {
			r = v
		}
		return types.NewFloat8(r), nil
	})
	strictFn("mod", ids(i4, i4), i4, func(a []types.Datum) (types.Datum, error) { return modInt(i4, a[0].Int(), a[1].Int()) })
	strictFn("mod", ids(i8, i8), i8, func(a []types.Datum) (types.Datum, error) { return modInt(i8, a[0].Int(), a[1].Int()) })
	strictFn("mod", ids(f8, f8), f8, func(a []types.Datum) (types.Datum, error) { return float8Mod(a[0].Float8(), a[1].Float8()) })

	// Time.
	for _, name := range []string{"now", "transaction_timestamp"} {
		addFunc(&Function{Name: name, Result: ts, Strict: true, Volatility: Stable,
			Fn: func(ctx *EvalContext, _ []types.Datum) (types.Datum, error) {
				return types.NewTimestamp(ctx.txnTime()), nil
			}})
	}
	addFunc(&Function{Name: "statement_timestamp", Result: ts, Strict: true, Volatility: Stable,
		Fn: func(ctx *EvalContext, _ []types.Datum) (types.Datum, error) {
			if !ctx.StmtTimestamp.IsZero() {
				return types.NewTimestamp(TimestampFromTime(ctx.StmtTimestamp)), nil
			}
			return types.NewTimestamp(ctx.txnTime()), nil
		}})
	// System information.
	addFunc(&Function{Name: "version", Result: types.Text, Strict: true, Volatility: Stable,
		Fn: func(_ *EvalContext, _ []types.Datum) (types.Datum, error) {
			return types.NewText(VersionString), nil
		}})
	addFunc(&Function{Name: "clock_timestamp", Result: ts, Strict: true, Volatility: Volatile,
		Fn: func(_ *EvalContext, _ []types.Datum) (types.Datum, error) {
			return types.NewTimestamp(TimestampFromTime(time.Now())), nil
		}})
}

// VersionString is the result of version(), worded like PostgreSQL's.
var VersionString = "PostgreSQL 16.0 (s1mp0l) on " + runtime.GOARCH + "-" + runtime.GOOS +
	", compiled by " + runtime.Version() + ", 64-bit"

// pgEpochUnixMicro is 2000-01-01 00:00:00 UTC in Unix microseconds.
const pgEpochUnixMicro = 946684800 * 1000000

// TimestampFromTime converts t to a timestamp value (microseconds since
// 2000-01-01 00:00:00), using t's UTC wall-clock time.
func TimestampFromTime(t time.Time) int64 { return t.UnixMicro() - pgEpochUnixMicro }

func (ctx *EvalContext) txnTime() int64 {
	if ctx.TxnTimestamp.IsZero() {
		ctx.TxnTimestamp = time.Now()
	}
	return TimestampFromTime(ctx.TxnTimestamp)
}

// substr is PostgreSQL's text_substring: characters from position start
// (1-based; positions before 1 shorten the result) for count characters.
func substr(s string, start, count int64, hasCount bool) (types.Datum, error) {
	if hasCount && count < 0 {
		return types.Datum{}, errorf(CodeSubstringError, "negative substring length not allowed")
	}
	from := max(start, 1)
	end := int64(math.MaxInt64)
	if hasCount {
		end = start + count // no overflow: both are int32 range
		if end <= from {
			return types.NewText(""), nil
		}
	}
	// Walk runes to byte offsets.
	pos := int64(1)
	bfrom, bend := len(s), len(s)
	for i := range s {
		if pos == from {
			bfrom = i
		}
		if pos == end {
			bend = i
			break
		}
		pos++
	}
	if bfrom > bend {
		bfrom = bend
	}
	return types.NewText(s[bfrom:bend]), nil
}

func trimChars(s, chars string, left, right bool) string {
	in := func(r rune) bool { return strings.ContainsRune(chars, r) }
	if left {
		s = strings.TrimLeftFunc(s, in)
	}
	if right {
		s = strings.TrimRightFunc(s, in)
	}
	return s
}

// concatWS joins the non-NULL arguments rendered with their output
// functions (so booleans are "t"/"f", as in PostgreSQL's concat).
func concatWS(sep string, args []types.Datum) (types.Datum, error) {
	var b []byte
	first := true
	for _, a := range args {
		if a.IsNull() {
			continue
		}
		if !first {
			b = append(b, sep...)
		}
		first = false
		b = types.AppendFormat(b, a)
		if len(b) > maxStringLen {
			return types.Datum{}, errorf(CodeProgramLimitExceeded, "requested length too large")
		}
	}
	return types.NewText(string(b)), nil
}

// isAggregate reports whether name is a (PostgreSQL) aggregate function,
// which needs the M8 aggregate machinery.
func isAggregate(name string) bool {
	switch name {
	case "count", "sum", "avg", "min", "max", "bool_and", "bool_or", "every", "string_agg", "array_agg",
		"stddev", "stddev_pop", "stddev_samp", "variance", "var_pop", "var_samp", "bit_and", "bit_or",
		"json_agg", "jsonb_agg", "json_object_agg", "jsonb_object_agg", "xmlagg",
		"corr", "covar_pop", "covar_samp", "regr_count", "percentile_cont", "percentile_disc", "mode":
		return true
	}
	return false
}

// lookupFunc resolves a function by name and argument expressions and
// returns the call with coerced arguments.
func lookupFunc(name string, args []Expr) (*FuncExpr, error) {
	in := exprTypes(args)
	var cands []*Function
	var sigs [][]types.ID
	for _, f := range funcs[name] {
		switch {
		case f.AnyArgs && len(in) > len(f.Args):
			sig := append([]types.ID(nil), f.Args...)
			for _, t := range in[len(f.Args):] {
				if t == Unknown {
					t = types.Text
				}
				sig = append(sig, t)
			}
			cands, sigs = append(cands, f), append(sigs, sig)
		case !f.AnyArgs && len(in) == len(f.Args):
			cands, sigs = append(cands, f), append(sigs, f.Args)
		}
	}
	i, ambiguous := selectCandidate(in, sigs)
	if i < 0 {
		if ambiguous {
			return nil, errorf(CodeAmbiguousFunction, "function %s is not unique", funcSignature(name, in))
		}
		return nil, errorf(CodeUndefinedFunction, "function %s does not exist", funcSignature(name, in))
	}
	out := make([]Expr, len(args))
	for j, a := range args {
		c, err := implicitTo(a, sigs[i][j])
		if err != nil {
			return nil, err
		}
		out[j] = c
	}
	return &FuncExpr{Fn: cands[i], Args: out}, nil
}
