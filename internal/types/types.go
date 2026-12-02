// Package types implements the SQL data types supported by S1MP0L DB and
// their runtime representation (Datum), PostgreSQL-compatible text I/O,
// comparison, hashing and casts.
//
// Type identifiers use the same numeric values as PostgreSQL's pg_type OIDs
// so that they can be sent unchanged over the wire protocol.
package types

import "strconv"

// ID identifies a SQL data type. The values are PostgreSQL pg_type OIDs.
type ID uint32

// Supported type identifiers (PostgreSQL OIDs).
const (
	// Invalid is the zero ID; it is the type of an untyped NULL.
	Invalid ID = 0
	// Bool is "boolean".
	Bool ID = 16
	// Int8 is "bigint" (64-bit signed integer).
	Int8 ID = 20
	// Int4 is "integer" (32-bit signed integer).
	Int4 ID = 23
	// Text is "text" (variable-length string, unbounded).
	Text ID = 25
	// Float8 is "double precision" (IEEE 754 binary64).
	Float8 ID = 701
	// Varchar is "character varying"; its typmod is the maximum length in
	// characters, or -1 for unbounded.
	Varchar ID = 1043
	// Timestamp is "timestamp without time zone", stored as int64
	// microseconds since 2000-01-01 00:00:00.
	Timestamp ID = 1114
)

// NoTypmod is the typmod value meaning "no type modifier" (e.g. an
// unbounded varchar).
const NoTypmod int32 = -1

// Valid reports whether id is one of the supported types.
func (id ID) Valid() bool {
	switch id {
	case Bool, Int8, Int4, Text, Float8, Varchar, Timestamp:
		return true
	}
	return false
}

// Name returns the canonical SQL name of the type as printed by PostgreSQL's
// format_type (without type modifier), e.g. "integer", "character varying".
// Unknown types are rendered as "type <oid>".
func (id ID) Name() string {
	switch id {
	case Bool:
		return "boolean"
	case Int8:
		return "bigint"
	case Int4:
		return "integer"
	case Text:
		return "text"
	case Float8:
		return "double precision"
	case Varchar:
		return "character varying"
	case Timestamp:
		return "timestamp without time zone"
	case Invalid:
		return "unknown"
	}
	return "type " + strconv.FormatUint(uint64(id), 10)
}

// String returns Name().
func (id ID) String() string { return id.Name() }

// FixedLen returns the on-disk size in bytes of a fixed-width type, or -1
// for variable-width types (text, varchar) and unknown types.
func (id ID) FixedLen() int {
	switch id {
	case Bool:
		return 1
	case Int4:
		return 4
	case Int8, Float8, Timestamp:
		return 8
	}
	return -1
}

// IsVarWidth reports whether values of the type have variable length.
func (id ID) IsVarWidth() bool { return id == Text || id == Varchar }

// IsNumeric reports whether the type is int4, int8 or float8.
func (id ID) IsNumeric() bool { return id == Int4 || id == Int8 || id == Float8 }

// IsString reports whether the type is text or varchar.
func (id ID) IsString() bool { return id == Text || id == Varchar }

// FormatType renders the type with its modifier like PostgreSQL's
// format_type, e.g. "character varying(5)". typmod is ignored for types that
// do not take one.
func FormatType(id ID, typmod int32) string {
	if id == Varchar && typmod >= 0 {
		return "character varying(" + strconv.FormatInt(int64(typmod), 10) + ")"
	}
	return id.Name()
}

// LookupName maps a SQL type name (as accepted by PostgreSQL, lower-case)
// to a type ID. It recognises the common aliases, e.g. "int", "int4",
// "integer", "bigint", "float8", "double precision", "varchar", "bool".
func LookupName(name string) (ID, bool) {
	switch name {
	case "bool", "boolean":
		return Bool, true
	case "int8", "bigint":
		return Int8, true
	case "int", "int4", "integer":
		return Int4, true
	case "text":
		return Text, true
	case "float8", "double precision", "float":
		return Float8, true
	case "varchar", "character varying":
		return Varchar, true
	case "timestamp", "timestamp without time zone":
		return Timestamp, true
	}
	return Invalid, false
}
