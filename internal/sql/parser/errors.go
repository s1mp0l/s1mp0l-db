package parser

import (
	"fmt"
	"unicode/utf8"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
)

// SQLSTATE codes reported by the parser.
const (
	// CodeSyntaxError is syntax_error (42601), used for all lexical and
	// grammatical errors, as in PostgreSQL.
	CodeSyntaxError = "42601"
	// CodeCharacterNotInRepertoire is character_not_in_repertoire (22021),
	// used for invalid UTF-8 and NUL bytes.
	CodeCharacterNotInRepertoire = "22021"
	// CodeInvalidEscapeSequence is invalid_escape_sequence (22025).
	CodeInvalidEscapeSequence = "22025"
	// CodeFeatureNotSupported is feature_not_supported (0A000).
	CodeFeatureNotSupported = "0A000"
)

// Error is a parse error. Message is worded like PostgreSQL's, e.g.
// `syntax error at or near "FROM"` or `syntax error at end of input`.
type Error struct {
	Code    string // SQLSTATE, normally CodeSyntaxError
	Message string
	// Pos is the 0-based byte offset of the error in the source text.
	Pos int
	// Position is the 1-based character (not byte) position, as reported
	// in PostgreSQL's error position field.
	Position int

	lexical bool
}

// Error returns the message.
func (e *Error) Error() string { return e.Message }

// SQLState returns the SQLSTATE (errs.Coder), so that errs.CodeOf works on
// parse errors.
func (e *Error) SQLState() errs.Code { return errs.Code(e.Code) }

// LineCol returns the 1-based line and column (in characters) of the error
// in src, which must be the text that was parsed.
func (e *Error) LineCol(src string) (line, col int) {
	line, col = 1, 1
	for i, r := range src {
		if i >= e.Pos {
			break
		}
		if r == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

func newError(src string, pos int, code, format string, args ...any) *Error {
	if pos > len(src) {
		pos = len(src)
	}
	return &Error{
		Code:     code,
		Message:  fmt.Sprintf(format, args...),
		Pos:      pos,
		Position: utf8.RuneCountInString(src[:pos]) + 1,
	}
}
