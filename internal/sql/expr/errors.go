package expr

import (
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// SQLSTATE codes produced by this package (PostgreSQL's errcodes.txt).
const (
	CodeFeatureNotSupported       errs.Code = "0A000"
	CodeStringDataRightTruncation errs.Code = "22001"
	CodeNumericValueOutOfRange    errs.Code = "22003"
	CodeDivisionByZero            errs.Code = "22012"
	CodeInvalidArgumentForPower   errs.Code = "2201F"
	CodeSubstringError            errs.Code = "22011"
	CodeInvalidParameterValue     errs.Code = "22023"
	CodeInvalidEscapeSequence     errs.Code = "22025"
	CodeInvalidTextRepresentation errs.Code = "22P02"
	CodeSyntaxError               errs.Code = "42601"
	CodeAmbiguousColumn           errs.Code = "42702"
	CodeUndefinedColumn           errs.Code = "42703"
	CodeUndefinedObject           errs.Code = "42704"
	CodeAmbiguousFunction         errs.Code = "42725"
	CodeDatatypeMismatch          errs.Code = "42804"
	CodeWrongObjectType           errs.Code = "42809"
	CodeCannotCoerce              errs.Code = "42846"
	CodeUndefinedFunction         errs.Code = "42883"
	CodeUndefinedTable            errs.Code = "42P01"
	CodeUndefinedParameter        errs.Code = "42P02"
	CodeProgramLimitExceeded      errs.Code = "54000"
	CodeInternalError             errs.Code = "XX000"
)

func errorf(code errs.Code, format string, args ...any) error {
	return errs.New(code, format, args...)
}

var (
	errDivByZero = errs.New(CodeDivisionByZero, "division by zero")
	errInt4Range = errs.New(CodeNumericValueOutOfRange, "integer out of range")
	errInt8Range = errs.New(CodeNumericValueOutOfRange, "bigint out of range")
	errOverflow  = errs.New(CodeNumericValueOutOfRange, "value out of range: overflow")
	errUnderflow = errs.New(CodeNumericValueOutOfRange, "value out of range: underflow")
)

// typeName renders a type for error messages (format_type_be: no typmod).
func typeName(id types.ID) string { return id.Name() }
