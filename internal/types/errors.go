package types

import (
	"fmt"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
)

// Code is a PostgreSQL SQLSTATE error code.
type Code string

// SQLSTATE codes produced by this package.
const (
	// CodeNumericValueOutOfRange is numeric_value_out_of_range.
	CodeNumericValueOutOfRange Code = "22003"
	// CodeStringDataRightTruncation is string_data_right_truncation.
	CodeStringDataRightTruncation Code = "22001"
	// CodeInvalidTextRepresentation is invalid_text_representation.
	CodeInvalidTextRepresentation Code = "22P02"
	// CodeInvalidDatetimeFormat is invalid_datetime_format.
	CodeInvalidDatetimeFormat Code = "22007"
	// CodeDatetimeFieldOverflow is datetime_field_overflow.
	CodeDatetimeFieldOverflow Code = "22008"
	// CodeCharacterNotInRepertoire is character_not_in_repertoire (used for
	// invalid UTF-8 input).
	CodeCharacterNotInRepertoire Code = "22021"
	// CodeCannotCoerce is cannot_coerce (no cast between two types).
	CodeCannotCoerce Code = "42846"
	// CodeUndefinedFunction is undefined_function (e.g. no comparison
	// operator between two types).
	CodeUndefinedFunction Code = "42883"
)

// Error is a data error carrying a PostgreSQL SQLSTATE code and a message
// worded like PostgreSQL's.
type Error struct {
	Code    Code
	Message string
}

// Error returns the message.
func (e *Error) Error() string { return e.Message }

// SQLState returns the code, so that errs.CodeOf recognises type errors.
func (e *Error) SQLState() errs.Code { return errs.Code(e.Code) }

func errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func errSyntax(id ID, s string) *Error {
	code := CodeInvalidTextRepresentation
	if id == Timestamp {
		code = CodeInvalidDatetimeFormat
	}
	return errorf(code, "invalid input syntax for type %s: \"%s\"", parseTypeName(id), s)
}

func errOutOfRangeInput(id ID, s string) *Error {
	return errorf(CodeNumericValueOutOfRange, "value \"%s\" is out of range for type %s", s, parseTypeName(id))
}

func errIntRange(id ID) *Error {
	if id == Int8 {
		return errorf(CodeNumericValueOutOfRange, "bigint out of range")
	}
	return errorf(CodeNumericValueOutOfRange, "integer out of range")
}

// parseTypeName is the name PostgreSQL uses in input-syntax error messages.
func parseTypeName(id ID) string {
	if id == Timestamp {
		return "timestamp"
	}
	return id.Name()
}
