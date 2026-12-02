package types

import "math"

// Datum is a single SQL value of one of the supported types, or NULL.
//
// Datum is a small value type (32 bytes) that is passed and stored by value;
// constructing and copying one never allocates. Numeric payloads share one
// 64-bit word (bool as 0/1, int4/int8/timestamp as int64, float8 as its IEEE
// bits); string payloads live in s.
//
// The zero Datum is an untyped NULL.
type Datum struct {
	s     string
	v     uint64
	typ   ID
	valid bool // false means NULL
}

// Timestamp sentinels, as in PostgreSQL (DT_NOBEGIN / DT_NOEND).
const (
	// TimestampNegInfinity is the timestamp '-infinity'.
	TimestampNegInfinity int64 = math.MinInt64
	// TimestampInfinity is the timestamp 'infinity'.
	TimestampInfinity int64 = math.MaxInt64
)

// Null returns an untyped NULL (Type() == Invalid). It is equal to Datum{}.
func Null() Datum { return Datum{} }

// NullOf returns a NULL of the given type.
func NullOf(id ID) Datum { return Datum{typ: id} }

// NewBool returns a boolean datum.
func NewBool(b bool) Datum {
	var v uint64
	if b {
		v = 1
	}
	return Datum{typ: Bool, valid: true, v: v}
}

// NewInt4 returns an integer datum.
func NewInt4(i int32) Datum { return Datum{typ: Int4, valid: true, v: uint64(int64(i))} }

// NewInt8 returns a bigint datum.
func NewInt8(i int64) Datum { return Datum{typ: Int8, valid: true, v: uint64(i)} }

// NewFloat8 returns a double precision datum.
func NewFloat8(f float64) Datum { return Datum{typ: Float8, valid: true, v: math.Float64bits(f)} }

// NewText returns a text datum. The string is not validated; use Parse to
// validate untrusted input.
func NewText(s string) Datum { return Datum{typ: Text, valid: true, s: s} }

// NewVarchar returns a character varying datum. No length (typmod) check is
// performed; use Parse or Cast to enforce a maximum length.
func NewVarchar(s string) Datum { return Datum{typ: Varchar, valid: true, s: s} }

// NewTimestamp returns a timestamp datum from microseconds since
// 2000-01-01 00:00:00 (PostgreSQL's internal representation).
// TimestampInfinity and TimestampNegInfinity represent ±infinity.
func NewTimestamp(usec int64) Datum { return Datum{typ: Timestamp, valid: true, v: uint64(usec)} }

// IsNull reports whether d is NULL (typed or untyped).
func (d Datum) IsNull() bool { return !d.valid }

// Type returns the type of d. An untyped NULL has type Invalid.
func (d Datum) Type() ID { return d.typ }

// The accessors below do not check the type: calling one on a datum of a
// different type (or on NULL) returns a meaningless value. Check Type() and
// IsNull() first.

// Bool returns the value of a boolean datum.
func (d Datum) Bool() bool { return d.v != 0 }

// Int4 returns the value of an integer datum.
func (d Datum) Int4() int32 { return int32(int64(d.v)) }

// Int8 returns the value of a bigint datum.
func (d Datum) Int8() int64 { return int64(d.v) }

// Int returns the value of an integer or bigint datum widened to int64.
func (d Datum) Int() int64 { return int64(d.v) }

// Float8 returns the value of a double precision datum.
func (d Datum) Float8() float64 { return math.Float64frombits(d.v) }

// Text returns the value of a text or varchar datum.
func (d Datum) Text() string { return d.s }

// Timestamp returns the value of a timestamp datum in microseconds since
// 2000-01-01 00:00:00.
func (d Datum) Timestamp() int64 { return int64(d.v) }

// String renders d for debugging: "NULL" for NULL, otherwise Format(d).
func (d Datum) String() string {
	if d.IsNull() {
		return "NULL"
	}
	return Format(d)
}
