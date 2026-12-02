// Package errs defines errors carrying a PostgreSQL SQLSTATE code, shared by
// the storage, transaction, executor and wire-protocol layers. An *Error
// can wrap a cause; Code finds the SQLSTATE of any error chain.
package errs

import (
	"context"
	"errors"
	"fmt"
)

// Code is a five-character SQLSTATE code (PostgreSQL's errcodes.txt).
type Code string

// SQLSTATE codes used so far.
const (
	// Class 25: invalid transaction state.
	InvalidTransactionState Code = "25000"
	// InFailedSQLTransaction: a command was issued in a transaction that
	// already failed ("current transaction is aborted, commands ignored
	// until end of transaction block").
	InFailedSQLTransaction Code = "25P02"
	// TriggeredDataChangeViolation: a row was modified twice by one
	// command in a way PostgreSQL forbids.
	TriggeredDataChangeViolation Code = "27000"
	// Class 40: transaction rollback.
	TransactionRollback  Code = "40000"
	SerializationFailure Code = "40001"
	DeadlockDetected     Code = "40P01"
	// LockNotAvailable: NOWAIT lock request could not be granted.
	LockNotAvailable Code = "55P03"
	// QueryCanceled: the statement was cancelled (context done).
	QueryCanceled Code = "57014"
	// InternalError is the code of errors without a more specific one.
	InternalError Code = "XX000"

	// Class 00: successful completion (the code of most NOTICEs).
	SuccessfulCompletion Code = "00000"
	// Class 0A: feature not supported.
	FeatureNotSupported Code = "0A000"
	// Class 22: data exception.
	InvalidParameterValue Code = "22023"
	// Class 3F: invalid schema name.
	InvalidSchemaName Code = "3F000"
	// Class 42: syntax error or access rule violation.
	SyntaxError            Code = "42601"
	InsufficientPrivilege  Code = "42501"
	UndefinedColumn        Code = "42703"
	UndefinedTable         Code = "42P01"
	UndefinedObject        Code = "42704"
	DuplicateColumn        Code = "42701"
	DuplicateTable         Code = "42P07"
	DuplicateObject        Code = "42710"
	InvalidColumnReference Code = "42P10"
	InvalidTableDefinition Code = "42P16"
	// Class 54: program limit exceeded.
	TooManyColumns Code = "54011"
)

// Error is an error with a SQLSTATE code.
type Error struct {
	Code    Code
	Message string
	// Detail is optional additional information (PostgreSQL's DETAIL).
	Detail string
	// Hint is an optional suggestion (PostgreSQL's HINT).
	Hint string
	// Err is the optional underlying cause (returned by Unwrap).
	Err error
}

// New returns an error with code and a formatted message.
func New(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Wrap returns an error with code and a formatted message wrapping cause.
func Wrap(code Code, cause error, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), Err: cause}
}

// Error returns the message, followed by the cause if there is one.
func (e *Error) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// SQLState returns the code.
func (e *Error) SQLState() Code { return e.Code }

// Coder is implemented by errors that know their SQLSTATE.
type Coder interface {
	SQLState() Code
}

// CodeOf returns the SQLSTATE of err: the code of the first error in its
// chain implementing Coder, QueryCanceled for context cancellation or
// deadline, InternalError otherwise, and "" for a nil error.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var c Coder
	if errors.As(err, &c) {
		return c.SQLState()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return QueryCanceled
	}
	return InternalError
}

// Is reports whether CodeOf(err) is code.
func Is(err error, code Code) bool { return err != nil && CodeOf(err) == code }

// IsRetryable reports whether err is a serialization failure or a
// deadlock, after which the whole transaction may simply be retried.
func IsRetryable(err error) bool {
	c := CodeOf(err)
	return c == SerializationFailure || c == DeadlockDetected
}
