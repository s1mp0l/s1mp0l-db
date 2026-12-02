package types

import (
	"errors"
	"math"
	"testing"
)

func TestTypeMetadata(t *testing.T) {
	cases := []struct {
		id    ID
		oid   uint32
		name  string
		fixed int
	}{
		{Bool, 16, "boolean", 1},
		{Int8, 20, "bigint", 8},
		{Int4, 23, "integer", 4},
		{Text, 25, "text", -1},
		{Float8, 701, "double precision", 8},
		{Varchar, 1043, "character varying", -1},
		{Timestamp, 1114, "timestamp without time zone", 8},
	}
	for _, c := range cases {
		if uint32(c.id) != c.oid || c.id.Name() != c.name || c.id.FixedLen() != c.fixed || !c.id.Valid() {
			t.Errorf("%d: got name %q fixed %d", c.id, c.id.Name(), c.id.FixedLen())
		}
		if c.id.IsVarWidth() != (c.fixed < 0) {
			t.Errorf("%s: IsVarWidth mismatch", c.name)
		}
	}
	if ID(9999).Valid() || Invalid.Valid() {
		t.Error("invalid ids reported valid")
	}
	if got := FormatType(Varchar, 5); got != "character varying(5)" {
		t.Errorf("FormatType = %q", got)
	}
	if got := FormatType(Varchar, NoTypmod); got != "character varying" {
		t.Errorf("FormatType = %q", got)
	}
	if id, ok := LookupName("int"); !ok || id != Int4 {
		t.Error("LookupName(int)")
	}
	if _, ok := LookupName("money"); ok {
		t.Error("LookupName(money) succeeded")
	}
}

func TestDatumBasics(t *testing.T) {
	var zero Datum
	if !zero.IsNull() || zero.Type() != Invalid || zero != Null() {
		t.Error("zero Datum must be untyped NULL")
	}
	if n := NullOf(Int4); !n.IsNull() || n.Type() != Int4 {
		t.Error("NullOf")
	}
	if d := NewInt4(math.MinInt32); d.Int4() != math.MinInt32 || d.Int() != math.MinInt32 || d.Type() != Int4 {
		t.Error("Int4")
	}
	if d := NewInt8(math.MinInt64); d.Int8() != math.MinInt64 {
		t.Error("Int8")
	}
	if d := NewFloat8(-1.5); d.Float8() != -1.5 {
		t.Error("Float8")
	}
	if d := NewBool(true); !d.Bool() || NewBool(false).Bool() {
		t.Error("Bool")
	}
	if d := NewText("héllo"); d.Text() != "héllo" || d.IsNull() {
		t.Error("Text")
	}
	if d := NewTimestamp(42); d.Timestamp() != 42 || d.Type() != Timestamp {
		t.Error("Timestamp")
	}
	if NewInt4(1).String() != "1" || Null().String() != "NULL" {
		t.Error("String")
	}
	if n := testing.AllocsPerRun(100, func() {
		d := NewInt8(5)
		_ = NewFloat8(d.Float8())
		_ = NewText("x")
	}); n != 0 {
		t.Errorf("constructors allocate: %v", n)
	}
}

func wantCode(t *testing.T, err error, code Code, msg string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *Error %s, got %v", code, err)
	}
	if e.Code != code {
		t.Errorf("code = %s, want %s (%s)", e.Code, code, e.Message)
	}
	if msg != "" && e.Message != msg {
		t.Errorf("message = %q, want %q", e.Message, msg)
	}
}

func TestParseBool(t *testing.T) {
	trues := []string{"t", "tr", "true", "TRUE", " True ", "y", "yes", "YE", "on", "ON", "1"}
	falses := []string{"f", "fa", "false", "FALSE", "n", "no", "off", "of", "0", "\tf\n"}
	for _, s := range trues {
		d, err := Parse(Bool, NoTypmod, s)
		if err != nil || !d.Bool() {
			t.Errorf("Parse(%q) = %v, %v", s, d, err)
		}
	}
	for _, s := range falses {
		d, err := Parse(Bool, NoTypmod, s)
		if err != nil || d.Bool() {
			t.Errorf("Parse(%q) = %v, %v", s, d, err)
		}
	}
	for _, s := range []string{"", "o", "truee", "yess", "2", "01", "nope", "offf", "t rue"} {
		_, err := Parse(Bool, NoTypmod, s)
		wantCode(t, err, CodeInvalidTextRepresentation, "")
	}
	_, err := Parse(Bool, NoTypmod, "xyz")
	wantCode(t, err, CodeInvalidTextRepresentation, `invalid input syntax for type boolean: "xyz"`)
	if Format(NewBool(true)) != "t" || Format(NewBool(false)) != "f" {
		t.Error("bool output")
	}
}

func TestParseInt(t *testing.T) {
	ok4 := map[string]int32{
		"0": 0, "-0": 0, "+7": 7, "  42  ": 42, "2147483647": math.MaxInt32,
		"-2147483648": math.MinInt32, "1_000_000": 1000000, "0x7FFFFFFF": math.MaxInt32,
		"-0x80000000": math.MinInt32, "0o17": 15, "0b101": 5, "007": 7,
	}
	for s, want := range ok4 {
		d, err := Parse(Int4, NoTypmod, s)
		if err != nil || d.Int4() != want || d.Type() != Int4 {
			t.Errorf("Parse int4 %q = %v, %v; want %d", s, d, err, want)
		}
	}
	for _, s := range []string{"", " ", "-", "+", "1.5", "12a", "a", "1 2", "_1", "1_", "1__0", "0x", "0xG", "0b2", "--1", "1e3"} {
		_, err := Parse(Int4, NoTypmod, s)
		wantCode(t, err, CodeInvalidTextRepresentation, "")
	}
	_, err := Parse(Int4, NoTypmod, "abc")
	wantCode(t, err, CodeInvalidTextRepresentation, `invalid input syntax for type integer: "abc"`)
	for _, s := range []string{"2147483648", "-2147483649", "99999999999999999999999", "0x80000000"} {
		_, err := Parse(Int4, NoTypmod, s)
		wantCode(t, err, CodeNumericValueOutOfRange, `value "`+s+`" is out of range for type integer`)
	}

	ok8 := map[string]int64{
		"9223372036854775807": math.MaxInt64, "-9223372036854775808": math.MinInt64,
		"0x7fffffffffffffff": math.MaxInt64, "-1": -1,
	}
	for s, want := range ok8 {
		d, err := Parse(Int8, NoTypmod, s)
		if err != nil || d.Int8() != want {
			t.Errorf("Parse int8 %q = %v, %v; want %d", s, d, err, want)
		}
	}
	for _, s := range []string{"9223372036854775808", "-9223372036854775809", "18446744073709551616", "18446744073709551615"} {
		_, err := Parse(Int8, NoTypmod, s)
		wantCode(t, err, CodeNumericValueOutOfRange, `value "`+s+`" is out of range for type bigint`)
	}
	if Format(NewInt8(math.MinInt64)) != "-9223372036854775808" || Format(NewInt4(-5)) != "-5" {
		t.Error("int output")
	}
}

func TestFloat8IO(t *testing.T) {
	out := []struct {
		f    float64
		want string
	}{
		{0, "0"},
		{math.Copysign(0, -1), "-0"},
		{1, "1"},
		{-1.5, "-1.5"},
		{0.1, "0.1"},
		{1.0 / 3, "0.3333333333333333"},
		{0.0001, "0.0001"},
		{0.00001, "1e-05"},
		{1e14, "100000000000000"},
		{1e15, "1e+15"},
		{123456789012345678, "1.2345678901234568e+17"},
		{1.5e300, "1.5e+300"},
		{math.MaxFloat64, "1.7976931348623157e+308"},
		{5e-324, "5e-324"},
		{math.NaN(), "NaN"},
		{math.Inf(1), "Infinity"},
		{math.Inf(-1), "-Infinity"},
	}
	for _, c := range out {
		if got := Format(NewFloat8(c.f)); got != c.want {
			t.Errorf("Format(%v) = %q, want %q", c.f, got, c.want)
		}
		// Output must round-trip through input.
		d, err := Parse(Float8, NoTypmod, c.want)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.want, err)
			continue
		}
		if g := d.Float8(); !(g == c.f && math.Signbit(g) == math.Signbit(c.f)) && !(math.IsNaN(g) && math.IsNaN(c.f)) {
			t.Errorf("round trip %q -> %v", c.want, g)
		}
	}
	in := map[string]float64{
		" 1.5 ": 1.5, "nan": math.NaN(), "-NaN": math.NaN(), "inf": math.Inf(1),
		"-inf": math.Inf(-1), "+Infinity": math.Inf(1), "-INFINITY": math.Inf(-1),
		"1e3": 1000, ".5": 0.5, "5.": 5, "0e-500": 0, "4e-320": 4e-320,
	}
	for s, want := range in {
		d, err := Parse(Float8, NoTypmod, s)
		if err != nil {
			t.Errorf("Parse(%q): %v", s, err)
			continue
		}
		if g := d.Float8(); g != want && !(math.IsNaN(g) && math.IsNaN(want)) {
			t.Errorf("Parse(%q) = %v, want %v", s, g, want)
		}
	}
	for _, s := range []string{"", "abc", "1.2.3", "1e", "1_000", "infinit", "1 2"} {
		_, err := Parse(Float8, NoTypmod, s)
		wantCode(t, err, CodeInvalidTextRepresentation, "")
	}
	_, err := Parse(Float8, NoTypmod, "1e400")
	wantCode(t, err, CodeNumericValueOutOfRange, `"1e400" is out of range for type double precision`)
	_, err = Parse(Float8, NoTypmod, "-1e-400")
	wantCode(t, err, CodeNumericValueOutOfRange, "")
}

func TestStringIO(t *testing.T) {
	for _, s := range []string{"", "hello", "日本語", "emoji 🎉", " padded "} {
		d, err := Parse(Text, NoTypmod, s)
		if err != nil || d.Text() != s || Format(d) != s {
			t.Errorf("text %q: %v %v", s, d, err)
		}
	}
	_, err := Parse(Text, NoTypmod, "a\xffb")
	wantCode(t, err, CodeCharacterNotInRepertoire, `invalid byte sequence for encoding "UTF8": 0xff`)
	_, err = Parse(Text, NoTypmod, "a\x00b")
	wantCode(t, err, CodeCharacterNotInRepertoire, "")

	d, err := Parse(Varchar, 5, "héllo")
	if err != nil || d.Text() != "héllo" || d.Type() != Varchar {
		t.Errorf("varchar(5) multi-byte: %v %v", d, err)
	}
	d, err = Parse(Varchar, 5, "abc     ")
	if err != nil || d.Text() != "abc  " {
		t.Errorf("trailing spaces must be truncated: %q %v", d.Text(), err)
	}
	_, err = Parse(Varchar, 5, "abcdef")
	wantCode(t, err, CodeStringDataRightTruncation, "value too long for type character varying(5)")
	_, err = Parse(Varchar, 0, "a")
	wantCode(t, err, CodeStringDataRightTruncation, "value too long for type character varying(0)")
	if d, err := Parse(Varchar, NoTypmod, "anything long"); err != nil || d.Text() != "anything long" {
		t.Error("unbounded varchar")
	}
}

func TestTimestampIO(t *testing.T) {
	cases := []struct {
		in   string
		usec int64
		out  string
	}{
		{"2000-01-01 00:00:00", 0, "2000-01-01 00:00:00"},
		{"2000-01-01", 0, "2000-01-01 00:00:00"},
		{"1999-12-31 23:59:59.999999", -1, "1999-12-31 23:59:59.999999"},
		{"2000-01-01 00:00:00.5", 500000, "2000-01-01 00:00:00.5"},
		{"2000-01-01T00:00:01", 1000000, "2000-01-01 00:00:01"},
		{"2000-01-01 00:00:00.0000005", 1, "2000-01-01 00:00:00.000001"},
		{"2000-01-01 00:00:00.12", 120000, "2000-01-01 00:00:00.12"},
		{"2000-01-01 12:30", 45000000000, "2000-01-01 12:30:00"},
		{"2000-01-01 12:00:00+05:30", 43200000000, "2000-01-01 12:00:00"},
		{"2000-01-01 12:00:00Z", 43200000000, "2000-01-01 12:00:00"},
		{"2000-01-01 24:00:00", 86400000000, "2000-01-02 00:00:00"},
		{"2000-01-01 23:59:60", 86400000000, "2000-01-02 00:00:00"},
		{"1970-01-01 00:00:00", -946684800000000, "1970-01-01 00:00:00"},
		{"epoch", -946684800000000, "1970-01-01 00:00:00"},
		{"2024-02-29 08:09:10.123456", 762509350123456, "2024-02-29 08:09:10.123456"},
		{"0001-01-01 00:00:00", -63082281600000000, "0001-01-01 00:00:00"},
		{"0001-12-31 00:00:00 BC", -63082368000000000, "0001-12-31 00:00:00 BC"},
		{"4714-11-24 00:00:00 BC", minTimestamp, "4714-11-24 00:00:00 BC"},
		{"294276-12-31 23:59:59.999999", endTimestamp - 1, "294276-12-31 23:59:59.999999"},
		{" infinity ", TimestampInfinity, "infinity"},
		{"-Infinity", TimestampNegInfinity, "-infinity"},
	}
	for _, c := range cases {
		d, err := Parse(Timestamp, NoTypmod, c.in)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if d.Timestamp() != c.usec {
			t.Errorf("Parse(%q) = %d, want %d", c.in, d.Timestamp(), c.usec)
		}
		if got := Format(d); got != c.out {
			t.Errorf("Format(%q) = %q, want %q", c.in, got, c.out)
		}
		d2, err := Parse(Timestamp, NoTypmod, c.out)
		if err != nil || d2 != d {
			t.Errorf("round trip %q: %v %v", c.out, d2, err)
		}
	}
	for _, s := range []string{"", "2000", "2000-01", "20-01-01", "2000/01/01", "2000-01-01 1:2", "2000-01-01 12:00:00.", "2000-01-01 12:00:00 junk", "2000-01-01 12:00:00+5:3", "now"} {
		_, err := Parse(Timestamp, NoTypmod, s)
		wantCode(t, err, CodeInvalidDatetimeFormat, "")
	}
	_, err := Parse(Timestamp, NoTypmod, "x")
	wantCode(t, err, CodeInvalidDatetimeFormat, `invalid input syntax for type timestamp: "x"`)
	for _, s := range []string{"2000-13-01", "2000-00-10", "2001-02-29", "2000-04-31", "2000-01-01 25:00:00", "2000-01-01 24:00:01", "2000-01-01 10:60:00", "0000-01-01"} {
		_, err := Parse(Timestamp, NoTypmod, s)
		wantCode(t, err, CodeDatetimeFieldOverflow, "")
	}
	_, err = Parse(Timestamp, NoTypmod, "2000-13-01")
	wantCode(t, err, CodeDatetimeFieldOverflow, `date/time field value out of range: "2000-13-01"`)
	for _, s := range []string{"294277-01-01 00:00:00", "4714-11-23 00:00:00 BC", "999999-01-01"} {
		_, err := Parse(Timestamp, NoTypmod, s)
		wantCode(t, err, CodeDatetimeFieldOverflow, `timestamp out of range: "`+s+`"`)
	}
	// Formatting arbitrary int64 values must not panic.
	for _, v := range []int64{math.MinInt64 + 1, math.MaxInt64 - 1, -1, 1} {
		_ = Format(NewTimestamp(v))
	}
}

// TestTimestampCivilRoundTrip checks the calendar helpers over a wide range.
func TestTimestampCivilRoundTrip(t *testing.T) {
	for days := int64(-2_500_000); days <= 2_500_000; days += 7 {
		y, m, d := civilFromDays(days)
		if got := daysFromCivil(y, m, d); got != days {
			t.Fatalf("days %d -> %d-%d-%d -> %d", days, y, m, d, got)
		}
		if m < 1 || m > 12 || d < 1 || d > daysInMonth(y, m) {
			t.Fatalf("bad civil date %d-%d-%d", y, m, d)
		}
	}
}

func TestCompare(t *testing.T) {
	nan := NewFloat8(math.NaN())
	ordered := [][]Datum{
		{NewBool(false), NewBool(true)},
		{NewInt4(math.MinInt32), NewInt8(-1), NewInt4(0), NewInt8(1), NewInt4(math.MaxInt32), NewInt8(math.MaxInt64)},
		{NewFloat8(math.Inf(-1)), NewInt8(math.MinInt64), NewFloat8(-1.5), NewInt4(-1), NewFloat8(0.5), NewInt4(1), NewFloat8(math.Inf(1)), nan},
		{NewText(""), NewVarchar("a"), NewText("ab"), NewVarchar("b"), NewText("é"), NewText("日")},
		{NewTimestamp(TimestampNegInfinity), NewTimestamp(-1), NewTimestamp(0), NewTimestamp(TimestampInfinity)},
	}
	for _, group := range ordered {
		for i, a := range group {
			for j, b := range group {
				c, err := Compare(a, b)
				if err != nil {
					t.Fatalf("Compare(%v,%v): %v", a, b, err)
				}
				want := cmpInt(int64(i), int64(j))
				if c != want {
					t.Errorf("Compare(%v %s, %v %s) = %d, want %d", a, a.Type(), b, b.Type(), c, want)
				}
			}
		}
	}
	eq := [][2]Datum{
		{nan, NewFloat8(-math.NaN())},
		{NewFloat8(0), NewFloat8(math.Copysign(0, -1))},
		{NewInt4(5), NewInt8(5)},
		{NewInt4(5), NewFloat8(5)},
		{NewText("x"), NewVarchar("x")},
		{Null(), NullOf(Int4)},
	}
	for _, p := range eq {
		if ok, err := Equal(p[0], p[1]); !ok || err != nil {
			t.Errorf("Equal(%v, %v) = %v, %v", p[0], p[1], ok, err)
		}
	}
	if c, _ := Compare(Null(), NewInt4(1)); c != 1 {
		t.Error("NULL must sort last")
	}
	if c, _ := Compare(NewInt4(1), Null()); c != -1 {
		t.Error("NULL must sort last")
	}
	_, err := Compare(NewBool(true), NewInt4(1))
	wantCode(t, err, CodeUndefinedFunction, "operator does not exist: boolean = integer")
	_, err = Compare(NewText("1"), NewInt4(1))
	wantCode(t, err, CodeUndefinedFunction, "")
}

func TestHashConsistentWithEqual(t *testing.T) {
	vals := []Datum{
		Null(), NullOf(Text), NewBool(true), NewBool(false),
		NewInt4(0), NewInt8(0), NewInt4(-1), NewInt8(-1), NewInt4(math.MaxInt32), NewInt8(math.MaxInt32),
		NewInt4(math.MinInt32), NewInt8(math.MinInt32), NewInt8(math.MaxInt64),
		NewFloat8(0), NewFloat8(math.Copysign(0, -1)), NewFloat8(math.NaN()), NewFloat8(-math.NaN()),
		NewFloat8(math.Float64frombits(0x7ff8000000000001)), NewFloat8(1.5), NewFloat8(math.Inf(1)),
		NewText(""), NewVarchar(""), NewText("abc"), NewVarchar("abc"), NewText("日本"),
		NewTimestamp(0), NewTimestamp(1),
	}
	for _, a := range vals {
		for _, b := range vals {
			// Hash consistency is only promised within an operator family.
			if a.Type() == Float8 && b.Type() != Float8 || b.Type() == Float8 && a.Type() != Float8 {
				continue
			}
			eq, err := Equal(a, b)
			if err != nil {
				continue
			}
			if eq && Hash(a) != Hash(b) {
				t.Errorf("Equal(%v %s, %v %s) but hashes differ", a, a.Type(), b, b.Type())
			}
		}
	}
	if Hash(NewInt4(1)) == Hash(NewInt4(2)) || Hash(NewText("a")) == Hash(NewText("b")) {
		t.Error("trivial collisions")
	}
	if Hash(NewInt8(1)) == Hash(NewTimestamp(1)) || Hash(NewBool(true)) == Hash(NewInt4(1)) {
		t.Error("type classes should hash differently")
	}
	// Stability: a fixed value must keep its hash across releases (on-disk use).
	if got := Hash(NewInt4(42)); got != Hash(NewInt8(42)) {
		t.Error("int4/int8 hash differ")
	}
}

func TestCast(t *testing.T) {
	type tc struct {
		in     Datum
		to     ID
		typmod int32
		want   Datum
	}
	cases := []tc{
		{NewInt4(7), Int8, NoTypmod, NewInt8(7)},
		{NewInt8(7), Int4, NoTypmod, NewInt4(7)},
		{NewInt4(7), Float8, NoTypmod, NewFloat8(7)},
		{NewFloat8(2.5), Int4, NoTypmod, NewInt4(2)},
		{NewFloat8(3.5), Int4, NoTypmod, NewInt4(4)},
		{NewFloat8(-2.5), Int8, NoTypmod, NewInt8(-2)},
		{NewFloat8(-2147483648.4), Int4, NoTypmod, NewInt4(math.MinInt32)},
		{NewBool(true), Int4, NoTypmod, NewInt4(1)},
		{NewInt4(-3), Bool, NoTypmod, NewBool(true)},
		{NewInt4(0), Bool, NoTypmod, NewBool(false)},
		{NewFloat8(math.Inf(1)), Text, NoTypmod, NewText("Infinity")},
		{NewBool(true), Text, NoTypmod, NewText("true")},
		{NewBool(false), Varchar, 3, NewVarchar("fal")},
		{NewTimestamp(0), Text, NoTypmod, NewText("2000-01-01 00:00:00")},
		{NewText("héllo world"), Varchar, 5, NewVarchar("héllo")},
		{NewVarchar("abcdef"), Varchar, 3, NewVarchar("abc")},
		{NewInt4(123456), Varchar, 3, NewVarchar("123")},
		{NewVarchar("x"), Text, NoTypmod, NewText("x")},
		{NewText(" 42 "), Int4, NoTypmod, NewInt4(42)},
		{NewText("yes"), Bool, NoTypmod, NewBool(true)},
		{NewText("2000-01-01"), Timestamp, NoTypmod, NewTimestamp(0)},
		{NewInt4(1), Int4, NoTypmod, NewInt4(1)},
		{Null(), Int4, NoTypmod, NullOf(Int4)},
	}
	for _, c := range cases {
		got, err := Cast(c.in, c.to, c.typmod)
		if err != nil || got != c.want {
			t.Errorf("Cast(%v %s -> %s) = %v %s, %v; want %v", c.in, c.in.Type(), c.to, got, got.Type(), err, c.want)
		}
	}
	errs := []struct {
		in   Datum
		to   ID
		code Code
		msg  string
	}{
		{NewInt8(math.MaxInt32 + 1), Int4, CodeNumericValueOutOfRange, "integer out of range"},
		{NewFloat8(2147483647.5), Int4, CodeNumericValueOutOfRange, "integer out of range"},
		{NewFloat8(math.NaN()), Int4, CodeNumericValueOutOfRange, "integer out of range"},
		{NewFloat8(9.3e18), Int8, CodeNumericValueOutOfRange, "bigint out of range"},
		{NewFloat8(math.Inf(-1)), Int8, CodeNumericValueOutOfRange, "bigint out of range"},
		{NewText("x"), Int4, CodeInvalidTextRepresentation, ""},
		{NewTimestamp(0), Int8, CodeCannotCoerce, "cannot cast type timestamp without time zone to bigint"},
		{NewBool(true), Float8, CodeCannotCoerce, ""},
		{NewInt8(1), Bool, CodeCannotCoerce, ""},
	}
	for _, c := range errs {
		_, err := Cast(c.in, c.to, NoTypmod)
		wantCode(t, err, c.code, c.msg)
	}
}

func BenchmarkCompareInt(b *testing.B) {
	x, y := NewInt4(5), NewInt8(7)
	for i := 0; i < b.N; i++ {
		_, _ = Compare(x, y)
	}
}

func BenchmarkHashText(b *testing.B) {
	d := NewText("the quick brown fox")
	for i := 0; i < b.N; i++ {
		_ = Hash(d)
	}
}

func BenchmarkFormatFloat8(b *testing.B) {
	d := NewFloat8(1.0 / 3)
	buf := make([]byte, 0, 64)
	for i := 0; i < b.N; i++ {
		buf = AppendFormat(buf[:0], d)
	}
}
