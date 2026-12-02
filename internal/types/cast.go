package types

import "math"

// Cast converts d to type to with type modifier typmod, following
// PostgreSQL's explicit cast (CAST / ::) semantics:
//
//   - NULL casts to a NULL of the target type.
//   - int4 <-> int8, int4/int8 <-> float8: float to integer rounds to
//     nearest, ties to even (rint); NaN and out-of-range values fail with
//     "integer out of range" / "bigint out of range".
//   - bool <-> int4: true = 1, false = 0; any non-zero integer is true.
//   - boolean -> text/varchar yields "true"/"false" (PostgreSQL's booltext;
//     the output function used by Format yields "t"/"f");
//   - any other type -> text/varchar uses the output function (Format);
//     text/varchar -> any type uses the input function (Parse).
//   - varchar(n): explicit casts silently truncate to n characters, as in
//     PostgreSQL.
//
// Other combinations fail with CodeCannotCoerce. Assignment casts (INSERT
// into varchar(n), which must error rather than truncate) should use Parse
// or check the length separately.
func Cast(d Datum, to ID, typmod int32) (Datum, error) {
	if d.IsNull() {
		return NullOf(to), nil
	}
	from := d.typ
	if from == to && to != Varchar {
		return d, nil
	}
	switch to {
	case Text:
		if from == Varchar {
			return NewText(d.s), nil
		}
		return NewText(castToString(d)), nil
	case Varchar:
		s := d.s
		if !from.IsString() {
			s = castToString(d)
		}
		s, _ = coerceVarchar(s, typmod, true)
		return NewVarchar(s), nil
	}
	if from.IsString() {
		return Parse(to, typmod, d.s)
	}
	switch to {
	case Int4:
		switch from {
		case Int8:
			v := d.Int8()
			if v < math.MinInt32 || v > math.MaxInt32 {
				return Datum{}, errIntRange(Int4)
			}
			return NewInt4(int32(v)), nil
		case Float8:
			f := math.RoundToEven(d.Float8())
			// Same test as PostgreSQL's FLOAT8_FITS_IN_INT32.
			if math.IsNaN(f) || !(f >= math.MinInt32 && f < -float64(math.MinInt32)) {
				return Datum{}, errIntRange(Int4)
			}
			return NewInt4(int32(f)), nil
		case Bool:
			if d.Bool() {
				return NewInt4(1), nil
			}
			return NewInt4(0), nil
		}
	case Int8:
		switch from {
		case Int4:
			return NewInt8(d.Int()), nil
		case Float8:
			f := math.RoundToEven(d.Float8())
			if math.IsNaN(f) || !(f >= math.MinInt64 && f < -float64(math.MinInt64)) {
				return Datum{}, errIntRange(Int8)
			}
			return NewInt8(int64(f)), nil
		}
	case Float8:
		if from == Int4 || from == Int8 {
			return NewFloat8(float64(d.Int())), nil
		}
	case Bool:
		if from == Int4 {
			return NewBool(d.Int() != 0), nil
		}
	}
	return Datum{}, errorf(CodeCannotCoerce, "cannot cast type %s to %s", from.Name(), FormatType(to, typmod))
}

// castToString renders a non-string datum for a cast to text or varchar.
func castToString(d Datum) string {
	if d.typ == Bool {
		if d.Bool() {
			return "true"
		}
		return "false"
	}
	return Format(d)
}
