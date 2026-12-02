package types

import (
	"math"
	"strings"
)

// Compare returns -1, 0 or +1 when a is less than, equal to or greater than
// b, following PostgreSQL's btree comparison semantics:
//
//   - Values of the same type compare naturally; false < true.
//   - text and varchar compare with each other byte-wise (equivalent to the
//     "C" collation; UTF-8 byte order equals code point order).
//   - int4, int8 and float8 compare across types. int4/int8 comparisons are
//     exact; when a float8 is involved the integer is converted to float8,
//     as PostgreSQL does for implicit casts.
//   - float8 follows float8_cmp_internal: NaN equals NaN and is greater than
//     every other value, including +Infinity; -0 equals 0.
//
// NULL handling is the caller's job: SQL comparison with NULL yields NULL
// (unknown), which Compare cannot express. For callers that need a total
// order (sorting, btree keys) Compare treats NULL as greater than every
// non-NULL value and equal to another NULL, matching PostgreSQL's default
// NULLS LAST for ascending order.
//
// Comparing incompatible types (e.g. boolean with integer) returns an
// *Error with code CodeUndefinedFunction.
func Compare(a, b Datum) (int, error) {
	if a.IsNull() || b.IsNull() {
		switch {
		case a.IsNull() && b.IsNull():
			return 0, nil
		case a.IsNull():
			return 1, nil
		default:
			return -1, nil
		}
	}
	ta, tb := a.typ, b.typ
	switch {
	case ta == tb:
		switch ta {
		case Bool:
			return cmpInt(int64(a.v), int64(b.v)), nil
		case Int4, Int8, Timestamp:
			return cmpInt(int64(a.v), int64(b.v)), nil
		case Float8:
			return cmpFloat(a.Float8(), b.Float8()), nil
		case Text, Varchar:
			return strings.Compare(a.s, b.s), nil
		}
	case ta.IsString() && tb.IsString():
		return strings.Compare(a.s, b.s), nil
	case ta.IsNumeric() && tb.IsNumeric():
		if ta == Float8 || tb == Float8 {
			return cmpFloat(toFloat(a), toFloat(b)), nil
		}
		return cmpInt(a.Int(), b.Int()), nil
	}
	return 0, errorf(CodeUndefinedFunction, "operator does not exist: %s = %s", ta.Name(), tb.Name())
}

// Equal reports whether Compare(a, b) == 0. Note that, like Compare, it
// treats two NULLs as equal; SQL "=" semantics are the caller's job.
func Equal(a, b Datum) (bool, error) {
	c, err := Compare(a, b)
	return c == 0, err
}

func toFloat(d Datum) float64 {
	if d.typ == Float8 {
		return d.Float8()
	}
	return float64(d.Int())
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cmpFloat(a, b float64) int {
	an, bn := math.IsNaN(a), math.IsNaN(b)
	switch {
	case an && bn:
		return 0
	case an:
		return 1
	case bn:
		return -1
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Hash class tags keep values of incomparable types apart.
const (
	hashNull uint64 = 0x9e3779b97f4a7c15
	tagBool  uint64 = 1
	tagInt   uint64 = 2
	tagFloat uint64 = 3
	tagStr   uint64 = 4
	tagTs    uint64 = 5
)

// Hash returns a 64-bit hash of d that is stable across processes and
// platforms (suitable for on-disk hash structures) and consistent with
// Equal within each group of mutually comparable types:
//
//   - int4 and int8 values that are equal hash equally;
//   - text and varchar values that are equal hash equally;
//   - float8: all NaNs hash equally, and -0 hashes like 0.
//
// Equality between float8 and integers is not hash-consistent (PostgreSQL
// does not put them in one hash operator family either); hash joins and
// hash aggregation must cast both sides to a common type first.
// All NULLs hash to the same value.
func Hash(d Datum) uint64 {
	if d.IsNull() {
		return hashNull
	}
	switch d.typ {
	case Bool:
		return mix64(tagBool<<56 ^ d.v)
	case Int4, Int8:
		return mix64(d.v ^ mix64(tagInt))
	case Float8:
		f := d.Float8()
		switch {
		case math.IsNaN(f):
			return mix64(math.Float64bits(math.NaN()) ^ mix64(tagFloat))
		case f == 0:
			return mix64(mix64(tagFloat))
		}
		return mix64(d.v ^ mix64(tagFloat))
	case Text, Varchar:
		// FNV-1a, then a finaliser for better avalanche on short strings.
		h := uint64(14695981039346656037)
		for i := 0; i < len(d.s); i++ {
			h ^= uint64(d.s[i])
			h *= 1099511628211
		}
		return mix64(h ^ tagStr)
	case Timestamp:
		return mix64(d.v ^ mix64(tagTs))
	}
	return mix64(uint64(d.typ))
}

// mix64 is the SplitMix64 finaliser.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}
