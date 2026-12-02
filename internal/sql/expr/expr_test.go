package expr

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// testScope has columns of every type (table x) plus a column "a" in two
// tables (x and y) for ambiguity tests, and parameters $1 int4, $2
// unknown.
func testScope() *TableScope {
	return &TableScope{
		Columns: []ScopeColumn{
			{Table: "x", Name: "i4", Type: types.Int4, Typmod: -1},
			{Table: "x", Name: "i8", Type: types.Int8, Typmod: -1},
			{Table: "x", Name: "f8", Type: types.Float8, Typmod: -1},
			{Table: "x", Name: "t", Type: types.Text, Typmod: -1},
			{Table: "x", Name: "v", Type: types.Varchar, Typmod: 5},
			{Table: "x", Name: "b", Type: types.Bool, Typmod: -1},
			{Table: "x", Name: "ts", Type: types.Timestamp, Typmod: -1},
			{Table: "x", Name: "n", Type: types.Int4, Typmod: -1},
			{Table: "x", Name: "a", Type: types.Int4, Typmod: -1},
			{Table: "y", Name: "a", Type: types.Int4, Typmod: -1},
		},
		Params: []types.ID{types.Int4, Unknown},
	}
}

func testRow() []types.Datum {
	return []types.Datum{
		types.NewInt4(5), types.NewInt8(7), types.NewFloat8(1.5), types.NewText("hello"),
		types.NewVarchar("ab"), types.NewBool(true), types.NewTimestamp(0), types.NullOf(types.Int4),
		types.NewInt4(1), types.NewInt4(2),
	}
}

var testNow = time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)

func testCtx() *EvalContext {
	return &EvalContext{Params: []types.Datum{types.NewInt4(41), types.NewText("5")}, TxnTimestamp: testNow}
}

// run parses, binds and evaluates src against the test scope and row.
func run(t *testing.T, src string) (Expr, types.Datum, error) {
	t.Helper()
	a, err := parser.ParseExpr(src)
	if err != nil {
		t.Fatalf("parse %q: %v", src, err)
	}
	e, err := Bind(a, testScope())
	if err != nil {
		return nil, types.Datum{}, err
	}
	d, err := e.Eval(testCtx(), testRow())
	return e, d, err
}

const null = "<NULL>"

func show(d types.Datum) string {
	if d.IsNull() {
		return null
	}
	return types.Format(d)
}

func TestEvalMatchesPostgres(t *testing.T) {
	cases := []struct {
		src, typ, want string
	}{
		// Literals.
		{"1", "integer", "1"},
		{"2147483648", "bigint", "2147483648"},
		{"-2147483648", "integer", "-2147483648"},
		{"1.5e3", "double precision", "1500"},
		{"99999999999999999999", "double precision", "1e+20"},
		{"'abc'", "unknown", "abc"},
		{"NULL", "unknown", null},
		{"true", "boolean", "t"},
		// Integer arithmetic.
		{"1 + 2", "integer", "3"},
		{"2147483647::int8 + 1", "bigint", "2147483648"},
		{"i4 + i8", "bigint", "12"},
		{"7 / 2", "integer", "3"},
		{"-7 / 2", "integer", "-3"},
		{"-7 % 3", "integer", "-1"},
		{"7 % -3", "integer", "1"},
		{"-2147483648 % -1", "integer", "0"},
		{"5 * -3", "integer", "-15"},
		{"- i4", "integer", "-5"},
		{"+ i4", "integer", "5"},
		{"i8 % 4", "bigint", "3"},
		// Mixed / float.
		{"1 + 2.5", "double precision", "3.5"},
		{"i4 * f8", "double precision", "7.5"},
		{"1.0 / 4", "double precision", "0.25"},
		{"2 ^ 3", "double precision", "8"},
		{"2 ^ -1", "double precision", "0.5"},
		{"5.5 % 2", "double precision", "1.5"},
		{"'NaN'::float8 = 'NaN'::float8", "boolean", "t"},
		{"'NaN'::float8 > 'Infinity'::float8", "boolean", "t"},
		{"'NaN'::float8 / 0", "double precision", "NaN"},
		{"'Infinity'::float8 + 1", "double precision", "Infinity"},
		{"-0.0 = 0.0", "boolean", "t"},
		// Unknown literal resolution.
		{"i4 = '5'", "boolean", "t"},
		{"'5' = i4", "boolean", "t"},
		{"i4 + '1'", "integer", "6"},
		{"'a' = 'a'", "boolean", "t"},
		{"'a' < 'b'", "boolean", "t"},
		{"ts = '2000-01-01'", "boolean", "t"},
		{"b = 't'", "boolean", "t"},
		{"abs('-4.5')", "double precision", "4.5"},
		{"'1' + '2'", "double precision", "3"}, // PostgreSQL: operator is not unique
		{"v = 'ab'", "boolean", "t"},
		{"v || t", "text", "abhello"},
		{"$2 = i4", "boolean", "t"},
		{"$1 + 1", "integer", "42"},
		// Cross-type comparisons.
		{"i4 = 5.0", "boolean", "t"},
		{"i4 < i8", "boolean", "t"},
		{"i8 > 6.5", "boolean", "t"},
		{"t = v", "boolean", "f"},
		{"t > v", "boolean", "t"},
		// NULLs.
		{"NULL = NULL", "boolean", null},
		{"NULL + 1", "integer", null},
		{"n + 1", "integer", null},
		{"n = n", "boolean", null},
		{"NULL IS NULL", "boolean", "t"},
		{"n IS NOT NULL", "boolean", "f"},
		{"1 IS NULL", "boolean", "f"},
		// Concatenation.
		{"'abc' || 'def'", "text", "abcdef"},
		{"'a' || 1", "text", "a1"},
		{"1 || 'a'", "text", "1a"},
		{"'x' || true", "text", "xtrue"},
		{"t || 1.5", "text", "hello1.5"},
		{"'a' || NULL", "text", null},
		{"ts || '!'", "text", "2000-01-01 00:00:00!"},
		// Casts.
		{"CAST('12' AS int)", "integer", "12"},
		{"'12'::int8", "bigint", "12"},
		{"' 12 '::int", "integer", "12"},
		{"3.7::int", "integer", "4"},
		{"2.5::int", "integer", "2"},
		{"-2.5::int8", "bigint", "-2"},
		{"'abcdef'::varchar(3)", "character varying", "abc"},
		{"t::varchar(3)", "character varying", "hel"},
		{"true::int", "integer", "1"},
		{"0::bool", "boolean", "f"},
		{"true::text", "text", "true"},
		{"1.5::text", "text", "1.5"},
		{"i8::int4", "integer", "7"},
		{"timestamp '2024-01-02'", "timestamp without time zone", "2024-01-02 00:00:00"},
		{"'2024-01-02 03:04:05'::timestamp < timestamp '2024-01-03'", "boolean", "t"},
		{"NULL::int", "integer", null},
		// Functions.
		{"abs(-5)", "integer", "5"},
		{"abs(-5.5)", "double precision", "5.5"},
		{"abs(i8 - 10)", "bigint", "3"},
		{"round(2.5)", "double precision", "2"},
		{"round(3.5)", "double precision", "4"},
		{"round(2.567, 2)", "double precision", "2.57"},
		{"round(-2.5, 0)", "double precision", "-3"},
		{"round(1234.5, -2)", "double precision", "1200"},
		{"floor(-1.5)", "double precision", "-2"},
		{"ceil(1.2)", "double precision", "2"},
		{"ceiling(-1.2)", "double precision", "-1"},
		{"floor(5)", "double precision", "5"},
		{"trunc(-1.7)", "double precision", "-1"},
		{"mod(7, 3)", "integer", "1"},
		{"mod(-7, 3)", "integer", "-1"},
		{"mod(i8, 4)", "bigint", "3"},
		{"sqrt(16)", "double precision", "4"},
		{"power(2, 10)", "double precision", "1024"},
		{"lower('ABC')", "text", "abc"},
		{"upper(v)", "text", "AB"},
		{"lower('ÄÖ')", "text", "äö"},
		{"length('héllo')", "integer", "5"},
		{"char_length(v)", "integer", "2"},
		{"octet_length('é')", "integer", "2"},
		{"substr('hello', 2, 3)", "text", "ell"},
		{"substr('hello', 0, 2)", "text", "h"},
		{"substr('hello', -1)", "text", "hello"},
		{"substr('hello', 2)", "text", "ello"},
		{"substr('hello', 10)", "text", ""},
		{"substr('hello', 3, 100)", "text", "llo"},
		{"substr('héllo', 2, 1)", "text", "é"},
		{"\"substring\"('hello', 2, 2)", "text", "el"},
		{"btrim('  ab  ')", "text", "ab"},
		{"ltrim('xxabxx', 'x')", "text", "abxx"},
		{"rtrim('xxabxx', 'x')", "text", "xxab"},
		{"left('hello', 2)", "text", "he"},
		{"left('hello', -2)", "text", "hel"},
		{"right('hello', 2)", "text", "lo"},
		{"right('hello', -2)", "text", "llo"},
		{"replace('abcabc', 'b', 'X')", "text", "aXcaXc"},
		{"strpos('héllo', 'l')", "integer", "3"},
		{"repeat('ab', 3)", "text", "ababab"},
		{"concat('a', 1, NULL, true)", "text", "a1t"},
		{"concat_ws(',', 'a', NULL, 2)", "text", "a,2"},
		{"concat_ws(NULL, 'a')", "text", null},
		{"lower(NULL)", "text", null},
		{"now()", "timestamp without time zone", "2024-01-02 03:04:05"},
		{"current_timestamp = now()", "boolean", "t"},
		{"pg_catalog.lower('X')", "text", "x"},
		// COALESCE / NULLIF / GREATEST / LEAST.
		{"coalesce(NULL, 1, 2)", "integer", "1"},
		{"coalesce(n, i4)", "integer", "5"},
		{"coalesce(NULL, NULL)", "text", null},
		{"coalesce(1, 2.5)", "double precision", "1"},
		{"coalesce(1, i8)", "bigint", "1"},
		{"coalesce(v, 'zz')", "character varying", "ab"},
		{"nullif(1, 1)", "integer", null},
		{"nullif(1, 2)", "integer", "1"},
		{"nullif('a', 'b')", "text", "a"},
		{"nullif(NULL, 1)", "integer", null},
		{"greatest(1, 5, 3)", "integer", "5"},
		{"least(1, NULL, -3)", "integer", "-3"},
		{"greatest(1, 2.5)", "double precision", "2.5"},
		{"greatest(NULL, NULL)", "text", null},
		{"greatest('a', 'b')", "text", "b"},
		{"least(i4, i8)", "bigint", "5"},
		// CASE.
		{"CASE WHEN 1 > 2 THEN 'a' ELSE 'b' END", "text", "b"},
		{"CASE 1 WHEN 1 THEN 'one' WHEN 2 THEN 'two' END", "text", "one"},
		{"CASE 3 WHEN 1 THEN 'one' END", "text", null},
		{"CASE WHEN true THEN 1 ELSE 2.5 END", "double precision", "1"},
		{"CASE i4 WHEN 5.0 THEN 'five' ELSE 'other' END", "text", "five"},
		{"CASE WHEN n > 0 THEN 1 WHEN n IS NULL THEN 2 END", "integer", "2"},
		{"CASE 'a' WHEN 'a' THEN CASE 2 WHEN 2 THEN 'in' END END", "text", "in"},
		{"CASE WHEN false THEN 1/0 ELSE 0 END", "integer", "0"},
		// IN.
		{"1 IN (1, 2)", "boolean", "t"},
		{"3 IN (1, 2)", "boolean", "f"},
		{"3 IN (1, NULL)", "boolean", null},
		{"1 IN (1, NULL)", "boolean", "t"},
		{"3 NOT IN (1, 2)", "boolean", "t"},
		{"3 NOT IN (1, NULL)", "boolean", null},
		{"1 NOT IN (1, NULL)", "boolean", "f"},
		{"NULL IN (1)", "boolean", null},
		{"1 IN (1.5, 1)", "boolean", "t"},
		{"'a' IN ('a', 'b')", "boolean", "t"},
		{"i4 IN ('5', '6')", "boolean", "t"},
		{"i8 IN (i4, 7)", "boolean", "t"},
		{"v IN (t, 'ab')", "boolean", "t"},
		// BETWEEN.
		{"2 BETWEEN 1 AND 3", "boolean", "t"},
		{"2 NOT BETWEEN 1 AND 3", "boolean", "f"},
		{"2 BETWEEN 3 AND 1", "boolean", "f"},
		{"2 BETWEEN SYMMETRIC 3 AND 1", "boolean", "t"},
		{"2 NOT BETWEEN SYMMETRIC 3 AND 1", "boolean", "f"},
		{"5 NOT BETWEEN SYMMETRIC 3 AND 1", "boolean", "t"},
		{"NULL BETWEEN 1 AND 2", "boolean", null},
		{"5 BETWEEN NULL AND 2", "boolean", "f"},
		{"1.5 BETWEEN 1 AND 2", "boolean", "t"},
		// IS [NOT] DISTINCT FROM.
		{"1 IS DISTINCT FROM NULL", "boolean", "t"},
		{"NULL IS DISTINCT FROM NULL", "boolean", "f"},
		{"NULL IS NOT DISTINCT FROM NULL", "boolean", "t"},
		{"1 IS DISTINCT FROM 1.0", "boolean", "f"},
		{"n IS NOT DISTINCT FROM 1", "boolean", "f"},
		// Booleans with unknown literals.
		{"'t' AND true", "boolean", "t"},
		{"NOT 'f'", "boolean", "t"},
		{"NULL AND false", "boolean", "f"},
		{"NULL IS UNKNOWN", "boolean", "t"},
		// LIKE.
		{"'abc' LIKE 'a%'", "boolean", "t"},
		{"'abc' ILIKE 'A_C'", "boolean", "t"},
		{"'abc' NOT LIKE 'a%'", "boolean", "f"},
		{"t LIKE '%ll%'", "boolean", "t"},
		{"v LIKE 'a_'", "boolean", "t"},
		{"NULL LIKE 'a'", "boolean", null},
		{"'a%' LIKE 'a!%' ESCAPE '!'", "boolean", "t"},
		{"'ab' ~~ 'a_'", "boolean", "t"},
		{"'AB' ~~* 'a_'", "boolean", "t"},
	}
	for _, c := range cases {
		e, d, err := run(t, c.src)
		if err != nil {
			t.Errorf("%s: unexpected error %v (%s)", c.src, err, errs.CodeOf(err))
			continue
		}
		if got := typeName(e.Type()); got != c.typ {
			t.Errorf("%s: type %s, want %s", c.src, got, c.typ)
		}
		if got := show(d); got != c.want {
			t.Errorf("%s = %q, want %q", c.src, got, c.want)
		}
		if e.Type() != Unknown && d.Type() != e.Type() {
			t.Errorf("%s: datum type %s, expression type %s", c.src, d.Type(), e.Type())
		}
	}
}

func TestErrorsMatchPostgres(t *testing.T) {
	cases := []struct {
		src  string
		code errs.Code
		msg  string // exact message; "" to check only the code
	}{
		{"2147483647 + 1", "22003", "integer out of range"},
		{"-2147483648 - 1", "22003", "integer out of range"},
		{"65536 * 65536", "22003", "integer out of range"},
		{"9223372036854775807 + 1", "22003", "bigint out of range"},
		{"-9223372036854775807 - 2", "22003", "bigint out of range"},
		{"4611686018427387904 * 2", "22003", "bigint out of range"},
		{"-2147483648 / -1", "22003", "integer out of range"},
		{"abs(-2147483648)", "22003", "integer out of range"},
		{"1 / 0", "22012", "division by zero"},
		{"1.0 / 0", "22012", "division by zero"},
		{"5 % 0", "22012", "division by zero"},
		{"mod(5, 0)", "22012", "division by zero"},
		{"i8 / 0", "22012", "division by zero"},
		{"1e308 * 10", "22003", "value out of range: overflow"},
		{"1e-308 * 1e-308", "22003", "value out of range: underflow"},
		{"1e308 + 1e308", "22003", "value out of range: overflow"},
		{"0 ^ -1", "2201F", "zero raised to a negative power is undefined"},
		{"(-8) ^ 0.5", "2201F", "a negative number raised to a non-integer power yields a complex result"},
		{"sqrt(-1)", "2201F", "cannot take square root of a negative number"},
		{"1e400", "22003", `"1e400" is out of range for type double precision`},
		{"i4 + t", "42883", "operator does not exist: integer + text"},
		{"b = 1", "42883", "operator does not exist: boolean = integer"},
		{"1 || 2", "42883", "operator does not exist: integer || integer"},
		{"- t", "42883", "operator does not exist: - text"},
		{"1 ~ 2", "42883", "operator does not exist: integer ~ integer"},
		{"1 LIKE '1'", "42883", "operator does not exist: integer ~~ unknown"},
		{"i4 = ts", "42883", "operator does not exist: integer = timestamp without time zone"},
		{"ts = t", "42883", "operator does not exist: timestamp without time zone = text"},
		{"1 IS DISTINCT FROM true", "42883", "operator does not exist: integer = boolean"},
		{"1 IN (t)", "42883", "operator does not exist: integer = text"},
		{"1 + 'a'", "22P02", `invalid input syntax for type integer: "a"`},
		{"'abc'::int", "22P02", `invalid input syntax for type integer: "abc"`},
		{"i4 = '5.5'", "22P02", `invalid input syntax for type integer: "5.5"`},
		{"'x' AND true", "22P02", `invalid input syntax for type boolean: "x"`},
		{"1 IN ('x')", "22P02", `invalid input syntax for type integer: "x"`},
		{"coalesce(1, 'a')", "22P02", `invalid input syntax for type integer: "a"`},
		{"t::int", "22P02", `invalid input syntax for type integer: "hello"`},
		{"'2024-13-01'::timestamp", "22008", ""},
		{"length(1)", "42883", "function length(integer) does not exist"},
		{"foo(1)", "42883", "function foo(integer) does not exist"},
		{"foo()", "42883", "function foo() does not exist"},
		{"lower('a', 'b')", "42883", "function lower(unknown, unknown) does not exist"},
		{"mod(1, t)", "42883", "function mod(integer, text) does not exist"},
		{"other.lower('a')", "42883", "function other.lower does not exist"},
		{"substr('abc', 1, -1)", "22011", "negative substring length not allowed"},
		{"1 AND true", "42804", "argument of AND must be type boolean, not type integer"},
		{"true OR 1.5", "42804", "argument of OR must be type boolean, not type double precision"},
		{"NOT 1", "42804", "argument of NOT must be type boolean, not type integer"},
		{"1 IS TRUE", "42804", "argument of IS TRUE must be type boolean, not type integer"},
		{"t IS NOT UNKNOWN", "42804", "argument of IS NOT UNKNOWN must be type boolean, not type text"},
		{"CASE WHEN 1 THEN 2 END", "42804", "argument of CASE/WHEN must be type boolean, not type integer"},
		{"CASE WHEN true THEN 1 ELSE t END", "42804", "CASE types integer and text cannot be matched"},
		{"CASE WHEN true THEN 1 ELSE 'x' END", "22P02", `invalid input syntax for type integer: "x"`},
		{"coalesce(1, t)", "42804", "COALESCE types integer and text cannot be matched"},
		{"greatest(1, true)", "42804", "GREATEST types integer and boolean cannot be matched"},
		{"least(ts, 1)", "42804", "LEAST types timestamp without time zone and integer cannot be matched"},
		{"CASE i4 WHEN 'x' THEN 1 END", "22P02", `invalid input syntax for type integer: "x"`},
		{"CASE b WHEN 1 THEN 1 END", "42883", "operator does not exist: boolean = integer"},
		{"ts::int", "42846", "cannot cast type timestamp without time zone to integer"},
		{"true::float8", "42846", "cannot cast type boolean to double precision"},
		{"i8::bool", "42846", "cannot cast type bigint to boolean"},
		{"1::numeric", "0A000", "type numeric is not supported"},
		{"1::foo", "42704", `type "foo" does not exist`},
		{"'a'::varchar(0)", "22023", "length for type varchar must be at least 1"},
		{"nope", "42703", `column "nope" does not exist`},
		{"x.nope", "42703", "column x.nope does not exist"},
		{"z.i4", "42P01", `missing FROM-clause entry for table "z"`},
		{"a", "42702", `column reference "a" is ambiguous`},
		{"$3", "42P02", "there is no parameter $3"},
		{"count(*)", "0A000", "aggregate function count is not supported"},
		{"sum(i4)", "0A000", "aggregate function sum is not supported"},
		{"lower(*)", "42809", "lower(*) specified, but lower is not an aggregate function"},
		{"lower(DISTINCT 'a')", "42809", "DISTINCT specified, but lower is not an aggregate function"},
		{"(SELECT 1)", "0A000", "subqueries are not supported"},
		{"EXISTS (SELECT 1)", "0A000", "subqueries are not supported"},
		{"1 IN (SELECT 1)", "0A000", "subqueries are not supported"},
		{"1 = ANY (SELECT 1)", "0A000", "subqueries are not supported"},
		{"current_date", "0A000", "CURRENT_DATE is not supported"},
		{"'a' LIKE 'a\\'", "22025", "LIKE pattern must not end with escape character"},
		{"'a' LIKE 'a' ESCAPE 'xy'", "22025", "invalid escape string"},
		{"'a' LIKE 'a' ESCAPE 1", "42883", "function like_escape(text, integer) does not exist"},
		{"repeat('x', 2000000000)", "54000", "requested length too large"},
	}
	for _, c := range cases {
		_, d, err := run(t, c.src)
		if err == nil {
			t.Errorf("%s: no error, got %s", c.src, show(d))
			continue
		}
		if got := errs.CodeOf(err); got != c.code {
			t.Errorf("%s: code %s (%v), want %s", c.src, got, err, c.code)
		}
		if c.msg != "" && err.Error() != c.msg {
			t.Errorf("%s: message %q, want %q", c.src, err.Error(), c.msg)
		}
	}
}

// Binding errors that PostgreSQL raises at parse analysis must come from
// Bind, not Eval.
func TestBindTimeErrors(t *testing.T) {
	for _, src := range []string{"1 + 'a'", "i4 = 'x'", "'abcd'::varchar(2) || 1::text || 'x'::bool::text"} {
		a, _ := parser.ParseExpr(src)
		if _, err := Bind(a, testScope()); err == nil {
			t.Errorf("%s: expected bind error", src)
		}
	}
}

func TestUnaryMinusMinInt(t *testing.T) {
	s := &TableScope{Columns: []ScopeColumn{
		{Name: "a", Type: types.Int4, Typmod: -1}, {Name: "b", Type: types.Int8, Typmod: -1}}}
	row := []types.Datum{types.NewInt4(math.MinInt32), types.NewInt8(math.MinInt64)}
	for src, msg := range map[string]string{
		"-a": "integer out of range", "-b": "bigint out of range", "abs(b)": "bigint out of range",
		"a / -1": "integer out of range", "b / -1": "bigint out of range", "b * -1": "bigint out of range",
	} {
		a, _ := parser.ParseExpr(src)
		e, err := Bind(a, s)
		if err != nil {
			t.Fatal(src, err)
		}
		_, err = e.Eval(&EvalContext{}, row)
		if err == nil || err.Error() != msg || errs.CodeOf(err) != "22003" {
			t.Errorf("%s: %v", src, err)
		}
	}
	for src, want := range map[string]string{"a % -1": "0", "b % -1": "0", "-(a + 1)": "2147483647"} {
		a, _ := parser.ParseExpr(src)
		e, _ := Bind(a, s)
		if d, err := e.Eval(&EvalContext{}, row); err != nil || show(d) != want {
			t.Errorf("%s = %v, %v; want %s", src, d, err, want)
		}
	}
}

func TestThreeValuedLogic(t *testing.T) {
	vals := []string{"true", "false", "NULL"}
	// Truth tables (rows: left operand, columns: right operand).
	and := [3][3]string{{"t", "f", null}, {"f", "f", "f"}, {null, "f", null}}
	or := [3][3]string{{"t", "t", "t"}, {"t", "f", null}, {"t", null, null}}
	for i, l := range vals {
		for j, r := range vals {
			for _, c := range []struct {
				op   string
				want string
			}{{"AND", and[i][j]}, {"OR", or[i][j]}} {
				src := l + " " + c.op + " " + r + "::bool"
				_, d, err := run(t, src)
				if err != nil || show(d) != c.want {
					t.Errorf("%s = %s, %v; want %s", src, show(d), err, c.want)
				}
			}
		}
	}
	not := map[string]string{"true": "f", "false": "t", "NULL": null}
	tests := map[string][6]string{ // IS TRUE, IS NOT TRUE, IS FALSE, IS NOT FALSE, IS UNKNOWN, IS NOT UNKNOWN
		"true":  {"t", "f", "f", "t", "f", "t"},
		"false": {"f", "t", "t", "f", "f", "t"},
		"NULL":  {"f", "t", "f", "t", "t", "f"},
	}
	preds := []string{"IS TRUE", "IS NOT TRUE", "IS FALSE", "IS NOT FALSE", "IS UNKNOWN", "IS NOT UNKNOWN"}
	for _, v := range vals {
		if _, d, err := run(t, "NOT "+v+"::bool"); err != nil || show(d) != not[v] {
			t.Errorf("NOT %s = %s, %v", v, show(d), err)
		}
		for k, p := range preds {
			src := v + "::bool " + p
			if _, d, err := run(t, src); err != nil || show(d) != tests[v][k] {
				t.Errorf("%s = %s, %v; want %s", src, show(d), err, tests[v][k])
			}
		}
	}
	// Short-circuit: the deciding operand stops evaluation.
	for _, src := range []string{"false AND 1/0 = 1", "true OR 1/0 = 1", "NULL AND false AND 1/0 = 1"} {
		if _, d, err := run(t, src); err != nil {
			t.Errorf("%s: %v", src, err)
		} else if show(d) == null {
			t.Errorf("%s: NULL", src)
		}
	}
	// n-ary: AND of (true, NULL, true) is NULL; OR of (false, NULL) is NULL.
	for src, want := range map[string]string{
		"true AND NULL AND true": null, "false OR NULL OR false": null, "NULL OR true OR NULL": "t",
	} {
		if _, d, err := run(t, src); err != nil || show(d) != want {
			t.Errorf("%s = %s, %v; want %s", src, show(d), err, want)
		}
	}
}

func TestLike(t *testing.T) {
	cases := []struct {
		s, pat string
		esc    string // "" means default (backslash); "none" means ESCAPE ''
		ci     bool
		want   bool
	}{
		{"", "", "", false, true},
		{"", "%", "", false, true},
		{"", "_", "", false, false},
		{"a", "", "", false, false},
		{"abc", "abc", "", false, true},
		{"abc", "ab", "", false, false},
		{"abc", "%", "", false, true},
		{"abc", "%%%", "", false, true},
		{"abc", "a%", "", false, true},
		{"abc", "%c", "", false, true},
		{"abc", "%b%", "", false, true},
		{"abc", "%d%", "", false, false},
		{"abc", "___", "", false, true},
		{"abc", "__", "", false, false},
		{"abc", "____", "", false, false},
		{"abc", "_%_", "", false, true},
		{"ab", "_%_%_", "", false, false},
		{"abcbc", "%bc", "", false, true},
		{"aXbXc", "a%b%c", "", false, true},
		{"aaa", "%a%a%a%", "", false, true},
		{"aa", "%a%a%a%", "", false, false},
		{"mississippi", "%issip%", "", false, true},
		{"mississippi", "m%iss%ppi", "", false, true},
		{"héllo", "h_llo", "", false, true},
		{"héllo", "h__llo", "", false, false},
		{"a%c", "a\\%c", "", false, true},
		{"abc", "a\\%c", "", false, false},
		{"a_c", "a\\_c", "", false, true},
		{"abc", "a\\_c", "", false, false},
		{"a\\c", "a\\\\c", "", false, true},
		{"abc", "a\\bc", "", false, true}, // escaped ordinary char is itself
		{"a%c", "a!%c", "!", false, true},
		{"abc", "a!%c", "!", false, false},
		{"a!c", "a!!c", "!", false, true},
		{"a\\c", "a\\c", "!", false, true}, // backslash is ordinary with another escape
		{"a\\c", "a\\c", "none", false, true},
		{"a%c", "a%c", "none", false, true},
		{"axc", "a%c", "none", false, true},
		{"ABC", "abc", "", true, true},
		{"ÄBC", "ä%", "", true, true},
		{"ABC", "abc", "", false, false},
		{"AbC", "a_c", "", true, true},
	}
	for _, c := range cases {
		esc, hasEsc := '\\', true
		switch c.esc {
		case "none":
			hasEsc = false
		case "":
		default:
			esc = []rune(c.esc)[0]
		}
		p, err := compileLike(c.pat, esc, hasEsc, c.ci)
		if err != nil {
			t.Errorf("%q LIKE %q: %v", c.s, c.pat, err)
			continue
		}
		if got := p.match(c.s); got != c.want {
			t.Errorf("%q LIKE %q (esc %q, ci %v) = %v", c.s, c.pat, c.esc, c.ci, got)
		}
	}
	// Through SQL, with non-constant patterns and escapes too.
	for src, want := range map[string]string{
		"'a_c' LIKE 'a#_c' ESCAPE '#'": "t",
		"'abc' LIKE 'a#_c' ESCAPE '#'": "f",
		"'a#c' LIKE 'a#c' ESCAPE ''":   "t",
		"'abc' LIKE t":                 "f",
		"t LIKE t":                     "t",
		"t LIKE 'h' || '%'":            "t",
		"'abc' LIKE 'a%' ESCAPE NULL":  null,
		"'abc' LIKE NULL":              null,
		"'abc' NOT ILIKE 'A%'":         "f",
	} {
		if _, d, err := run(t, src); err != nil || show(d) != want {
			t.Errorf("%s = %s, %v; want %s", src, show(d), err, want)
		}
	}
	// Pathological pattern stays fast (no exponential backtracking).
	p, _ := compileLike(strings.Repeat("%a", 30)+"b", '\\', true, false)
	start := time.Now()
	if p.match(strings.Repeat("a", 5000)) {
		t.Error("pathological match")
	}
	if time.Since(start) > 2*time.Second {
		t.Error("LIKE matching too slow")
	}
}

func TestCastMatrix(t *testing.T) {
	order := []types.ID{types.Bool, types.Int4, types.Int8, types.Float8, types.Text, types.Varchar, types.Timestamp}
	// i = implicit, a = assignment, e = explicit, - = no cast (pg_cast).
	matrix := []string{
		/* bool      */ "ie--aa-",
		/* int4      */ "eiiiaa-",
		/* int8      */ "-aiiaa-",
		/* float8    */ "-aaiaa-",
		/* text      */ "eeeeiie",
		/* varchar   */ "eeeeiie",
		/* timestamp */ "----aai",
	}
	samples := map[types.ID]types.Datum{
		types.Bool: types.NewBool(true), types.Int4: types.NewInt4(1), types.Int8: types.NewInt8(1),
		types.Float8: types.NewFloat8(1), types.Timestamp: types.NewTimestamp(0),
	}
	ctxs := []CoercionContext{CoerceImplicit, CoerceAssignment, CoerceExplicit}
	for i, from := range order {
		for j, to := range order {
			want := matrix[i][j]
			for _, ctx := range ctxs {
				allowed := want != '-' && strings.IndexByte("iae", want) <= int(ctx)
				if got := CanCoerce(from, to, ctx); got != allowed {
					t.Errorf("CanCoerce(%s, %s, %s) = %v, want %v", from, to, ctx, got, allowed)
				}
				col := &ColumnVar{Index: 0, Typ: from, Mod: -1, Name: "c"}
				e, err := CoerceToTarget(col, to, -1, ctx)
				if (err == nil) != allowed {
					t.Errorf("CoerceToTarget(%s -> %s, %s): %v", from, to, ctx, err)
					continue
				}
				if err != nil {
					want := CodeDatatypeMismatch
					if ctx == CoerceExplicit {
						want = CodeCannotCoerce
					}
					if errs.CodeOf(err) != want {
						t.Errorf("CoerceToTarget(%s -> %s, %s): code %s", from, to, ctx, errs.CodeOf(err))
					}
					continue
				}
				if d, ok := samples[from]; ok {
					got, err := e.Eval(&EvalContext{}, []types.Datum{d})
					if err != nil || got.Type() != to {
						t.Errorf("cast %v %s -> %s: %v %s, %v", d, from, to, got, got.Type(), err)
					}
				}
			}
		}
	}
	// Unknown converts to anything in any context.
	for _, to := range order {
		if !CanCoerce(Unknown, to, CoerceImplicit) {
			t.Errorf("unknown -> %s", to)
		}
	}
}

func bindExpr(t *testing.T, src string) Expr {
	t.Helper()
	a, err := parser.ParseExpr(src)
	if err != nil {
		t.Fatal(err)
	}
	e, err := Bind(a, testScope())
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return e
}

func TestCoerceColumn(t *testing.T) {
	cases := []struct {
		src    string
		typ    types.ID
		typmod int32
		want   string // value, or "ERR <code> <message>"
	}{
		{"2.5", types.Int4, -1, "2"},
		{"3.5", types.Int4, -1, "4"},
		{"f8", types.Int8, -1, "2"},
		{"i8", types.Int4, -1, "7"},
		{"2::int8 ^ 40", types.Int4, -1, "ERR 22003 integer out of range"},
		{"'12'", types.Int4, -1, "12"},
		{"NULL", types.Int4, -1, null},
		{"5", types.Text, -1, "5"},
		{"true", types.Text, -1, "true"},
		{"ts", types.Varchar, 30, "2000-01-01 00:00:00"},
		{"'abc   '", types.Varchar, 3, "abc"},
		{"'abcd'", types.Varchar, 3, "ERR 22001 value too long for type character varying(3)"},
		{"t", types.Varchar, 3, "ERR 22001 value too long for type character varying(3)"},
		{"t", types.Varchar, 5, "hello"},
		{"v", types.Varchar, 2, "ab"},
		{"12345", types.Varchar, 3, "ERR 22001 value too long for type character varying(3)"},
		{"t", types.Int4, -1, `ERR 42804 column "c" is of type integer but expression is of type text`},
		{"1", types.Bool, -1, `ERR 42804 column "c" is of type boolean but expression is of type integer`},
		{"ts", types.Float8, -1, `ERR 42804 column "c" is of type double precision but expression is of type timestamp without time zone`},
		{"'x'", types.Bool, -1, `ERR 22P02 invalid input syntax for type boolean: "x"`},
	}
	for _, c := range cases {
		e := bindExpr(t, c.src)
		var got string
		ce, err := CoerceColumn(e, "c", c.typ, c.typmod)
		var d types.Datum
		if err == nil {
			d, err = ce.Eval(testCtx(), testRow())
		}
		if err != nil {
			got = "ERR " + string(errs.CodeOf(err)) + " " + err.Error()
		} else {
			got = show(d)
			if d.Type() != c.typ || ce.Type() != c.typ {
				t.Errorf("%s: types %s/%s, want %s", c.src, d.Type(), ce.Type(), c.typ)
			}
		}
		if got != c.want {
			t.Errorf("%s -> %s: %s, want %s", c.src, types.FormatType(c.typ, c.typmod), got, c.want)
		}
	}
	_, err := CoerceDefault(bindExpr(t, "t"), "c", types.Int4, -1)
	if err == nil || err.Error() != `column "c" is of type integer but default expression is of type text` {
		t.Error(err)
	}
	for src, want := range map[string]string{
		"1":     "argument of WHERE must be type boolean, not type integer",
		"t":     "argument of WHERE must be type boolean, not type text",
		"'yes'": "",
		"NULL":  "",
		"i4>1":  "",
	} {
		_, err := CoerceToBool(bindExpr(t, src), "WHERE")
		if (err == nil) != (want == "") || (err != nil && (err.Error() != want || errs.CodeOf(err) != "42804")) {
			t.Errorf("WHERE %s: %v", src, err)
		}
	}
	// ResolveUnknown makes bare literals text.
	for _, src := range []string{"'abc'", "NULL"} {
		e := ResolveUnknown(bindExpr(t, src))
		if e.Type() != types.Text {
			t.Errorf("%s: %s", src, e.Type())
		}
		if d, _ := e.Eval(testCtx(), nil); d.Type() != types.Text {
			t.Errorf("%s: datum %s", src, d.Type())
		}
	}
}

func TestParams(t *testing.T) {
	// $2 has no declared type: it takes the type from context, and the
	// client's text value is parsed with that type's input function.
	e := bindExpr(t, "$2 = i4")
	var p *Param
	Walk(e, func(x Expr) bool {
		if q, ok := x.(*Param); ok {
			p = q
		}
		return true
	})
	if p == nil || p.Typ != types.Int4 {
		t.Fatalf("param not inferred: %#v", p)
	}
	ctx := &EvalContext{Params: []types.Datum{types.NullOf(types.Int4), types.NewText("x")}}
	if _, err := e.Eval(ctx, testRow()); errs.CodeOf(err) != "22P02" {
		t.Errorf("bad param text: %v", err)
	}
	ctx.Params[1] = types.NullOf(Unknown)
	if d, err := e.Eval(ctx, testRow()); err != nil || !d.IsNull() {
		t.Errorf("NULL param: %v %v", d, err)
	}
	// A bare unknown parameter resolves to text.
	e = ResolveUnknown(bindExpr(t, "$2"))
	if e.Type() != types.Text {
		t.Error(e.Type())
	}
	if _, err := bindExpr(t, "$1").Eval(&EvalContext{}, nil); errs.CodeOf(err) != "42P02" {
		t.Error(err)
	}
}

func TestFold(t *testing.T) {
	cases := []struct {
		src, want string
	}{
		{"1 + 2 * 3", "7"},
		{"i4 + (1 + 2)", "(i4 + 3)"},
		{"lower('ABC') || 'x'", "'abcx'::text"},
		{"true AND i4 > 1", "(i4 > 1)"},
		{"false AND i4 > 1", "false"},
		{"i4 > 1 OR true", "true"},
		{"NULL AND i4 > 1", "(NULL::boolean AND (i4 > 1))"},
		{"CASE WHEN false THEN i4 WHEN true THEN 2 ELSE 3 END", "2"},
		{"CASE WHEN i4 > 0 THEN 1 WHEN true THEN 2 ELSE 3 END", "CASE WHEN (i4 > 0) THEN 1 ELSE 2 END"},
		{"coalesce(NULL, i4, 1, i8)", "COALESCE(i4::bigint, '1'::bigint)"},
		{"coalesce(NULL, 2, i4)", "2"},
		{"now() > ts", "(now() > ts)"},
		{"1 / 0", "(1 / 0)"},
		{"CASE WHEN false THEN 1/0 ELSE 0 END", "0"},
		{"'abc' LIKE 'a%'", "true"},
		{"2 BETWEEN 1 AND 3", "true"},
		{"t LIKE 'a' || '%'", "(t LIKE 'a%'::text)"},
		{"$1 + 1", "($1 + 1)"},
		{"CAST('5' AS int8) + 1", "'6'::bigint"},
	}
	for _, c := range cases {
		e := bindExpr(t, c.src)
		before := e.String()
		f := Fold(e)
		if got := f.String(); got != c.want {
			t.Errorf("Fold(%s) = %s, want %s", c.src, got, c.want)
		}
		if e.String() != before {
			t.Errorf("Fold modified its input: %s", c.src)
		}
		d1, err1 := e.Eval(testCtx(), testRow())
		d2, err2 := f.Eval(testCtx(), testRow())
		if (err1 == nil) != (err2 == nil) || show(d1) != show(d2) || d1.Type() != d2.Type() {
			t.Errorf("%s: unfolded %v %v, folded %v %v", c.src, d1, err1, d2, err2)
		}
	}
}

func TestString(t *testing.T) {
	for src, want := range map[string]string{
		"i4 + 1 > i8":                   "((i4 + 1) > i8)",
		"x.i4 = 1.5":                    "(x.i4::double precision = '1.5'::double precision)",
		"t || 1":                        "(t || 1::text)",
		"v = 'a'":                       "(v::text = 'a'::text)",
		"NOT b AND n IS NULL":           "((NOT b) AND (n IS NULL))",
		"i4 IN (1, 2)":                  "(i4 = ANY (1, 2))",
		"i4 NOT IN (1, 2)":              "(i4 <> ALL (1, 2))",
		"CASE i4 WHEN 1 THEN 'a' END":   "CASE i4 WHEN 1 THEN 'a'::text ELSE NULL::text END",
		"t ILIKE 'a%' ESCAPE '!'":       "(t ILIKE 'a%'::text ESCAPE '!'::text)",
		"b IS NOT TRUE":                 "(b IS NOT TRUE)",
		"i4 IS DISTINCT FROM -1":        "(i4 IS DISTINCT FROM (-1))",
		"greatest(i4, i8)":              "GREATEST(i4::bigint, i8)",
		"nullif(t, 'a')":                "NULLIF(t, 'a'::text)",
		"lower(v)":                      "lower(v::text)",
		"(i4 + 1)::text":                "(i4 + 1)::text",
		"'ab'::varchar(1)":              "'a'::character varying(1)",
		"-i4":                           "(- i4)",
		"$1":                            "$1",
		"coalesce(n, 0)":                "COALESCE(n, 0)",
		"ts > timestamp '2000-01-01'":   "(ts > '2000-01-01 00:00:00'::timestamp without time zone)",
		"b = true OR (f8 < 1 AND true)": "((b = true) OR ((f8 < 1::double precision) AND true))",
	} {
		if got := bindExpr(t, src).String(); got != want {
			t.Errorf("%s: %s, want %s", src, got, want)
		}
	}
}

// aggScope demonstrates the M8 extension hook.
type aggScope struct{ *TableScope }

func (aggScope) BindAggregate(b *Binder, call *ast.FuncCall) (Expr, error) {
	return NewConst(types.NewInt8(42)), nil
}

func TestAggregateHook(t *testing.T) {
	a, _ := parser.ParseExpr("count(*) + 1")
	e, err := Bind(a, aggScope{testScope()})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := e.Eval(testCtx(), nil); err != nil || show(d) != "43" || e.Type() != types.Int8 {
		t.Errorf("%v %v %s", d, err, e.Type())
	}
}

func TestNowIsStable(t *testing.T) {
	e := bindExpr(t, "now()")
	ctx := &EvalContext{}
	d1, _ := e.Eval(ctx, nil)
	time.Sleep(2 * time.Millisecond)
	d2, _ := e.Eval(ctx, nil)
	if d1 != d2 || d1.IsNull() {
		t.Errorf("now() changed within a transaction: %v %v", d1, d2)
	}
	if Fold(e) != e {
		t.Error("now() was folded")
	}
	ctx = &EvalContext{TxnTimestamp: testNow, StmtTimestamp: testNow.Add(time.Second)}
	if d, _ := bindExpr(t, "statement_timestamp()").Eval(ctx, nil); show(d) != "2024-01-02 03:04:06" {
		t.Error(d)
	}
}
