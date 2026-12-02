package types

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Parse converts the PostgreSQL text representation s of a value of type id
// into a Datum, mirroring PostgreSQL's type input functions:
//
//   - boolean: case-insensitive, surrounding whitespace ignored; accepts any
//     unique prefix of "true"/"false"/"yes"/"no", "on"/"off" (at least 2
//     characters) and "1"/"0".
//   - integer/bigint: optional surrounding whitespace and sign, decimal
//     digits with optional single underscores between digits, or 0x/0o/0b
//     prefixed hexadecimal/octal/binary (PostgreSQL 16 syntax).
//   - double precision: decimal or hexadecimal floating point, "NaN",
//     "Infinity"/"inf" with optional sign, case-insensitive. Overflow and
//     underflow to zero are errors.
//   - text/varchar: must be valid UTF-8 without NUL bytes. For varchar with
//     typmod n >= 0, a value longer than n characters is an error unless the
//     excess characters are all spaces, in which case it is truncated (SQL
//     standard, as in PostgreSQL).
//   - timestamp: see parseTimestamp.
//
// typmod is only meaningful for varchar; pass NoTypmod otherwise.
// Errors are *Error values with PostgreSQL messages and SQLSTATE codes.
func Parse(id ID, typmod int32, s string) (Datum, error) {
	switch id {
	case Bool:
		b, ok := parseBool(s)
		if !ok {
			return Datum{}, errSyntax(Bool, s)
		}
		return NewBool(b), nil
	case Int4:
		v, err := parseInt(Int4, s, math.MinInt32, math.MaxInt32)
		if err != nil {
			return Datum{}, err
		}
		return NewInt4(int32(v)), nil
	case Int8:
		v, err := parseInt(Int8, s, math.MinInt64, math.MaxInt64)
		if err != nil {
			return Datum{}, err
		}
		return NewInt8(v), nil
	case Float8:
		f, err := parseFloat(s)
		if err != nil {
			return Datum{}, err
		}
		return NewFloat8(f), nil
	case Text:
		if err := checkEncoding(s); err != nil {
			return Datum{}, err
		}
		return NewText(s), nil
	case Varchar:
		if err := checkEncoding(s); err != nil {
			return Datum{}, err
		}
		s, err := coerceVarchar(s, typmod, false)
		if err != nil {
			return Datum{}, err
		}
		return NewVarchar(s), nil
	case Timestamp:
		ts, err := parseTimestamp(s)
		if err != nil {
			return Datum{}, err
		}
		return NewTimestamp(ts), nil
	}
	return Datum{}, errorf(CodeCannotCoerce, "unsupported type %s", id.Name())
}

// Format returns the PostgreSQL text representation of d (DateStyle ISO,
// extra_float_digits = 1, i.e. shortest round-trip floats). Booleans render
// as "t"/"f". Format returns "" for NULL; callers must handle NULL
// separately (the wire protocol sends NULL as a length of -1).
func Format(d Datum) string {
	if d.IsNull() {
		return ""
	}
	return string(AppendFormat(nil, d))
}

// AppendFormat appends the text representation of d (see Format) to dst.
func AppendFormat(dst []byte, d Datum) []byte {
	if d.IsNull() {
		return dst
	}
	switch d.typ {
	case Bool:
		if d.Bool() {
			return append(dst, 't')
		}
		return append(dst, 'f')
	case Int4, Int8:
		return strconv.AppendInt(dst, d.Int(), 10)
	case Float8:
		return appendFloat8(dst, d.Float8())
	case Text, Varchar:
		return append(dst, d.s...)
	case Timestamp:
		return appendTimestamp(dst, d.Timestamp())
	}
	return dst
}

func isSpace(c byte) bool {
	// PostgreSQL's scanner_isspace / isspace in the C locale.
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func trimSpace(s string) string {
	i, j := 0, len(s)
	for i < j && isSpace(s[i]) {
		i++
	}
	for j > i && isSpace(s[j-1]) {
		j--
	}
	return s[i:j]
}

// hasPrefixFold reports whether s is a non-empty prefix of word (ASCII
// case-insensitive) and at least minLen bytes long.
func hasPrefixFold(word, s string, minLen int) bool {
	return len(s) >= minLen && len(s) <= len(word) && strings.EqualFold(word[:len(s)], s)
}

func parseBool(in string) (bool, bool) {
	s := trimSpace(in)
	if s == "" {
		return false, false
	}
	switch s[0] {
	case 't', 'T':
		return true, hasPrefixFold("true", s, 1)
	case 'f', 'F':
		return false, hasPrefixFold("false", s, 1)
	case 'y', 'Y':
		return true, hasPrefixFold("yes", s, 1)
	case 'n', 'N':
		return false, hasPrefixFold("no", s, 1)
	case 'o', 'O':
		if hasPrefixFold("on", s, 2) {
			return true, true
		}
		return false, hasPrefixFold("off", s, 2)
	case '1':
		return true, len(s) == 1
	case '0':
		return false, len(s) == 1
	}
	return false, false
}

func parseInt(id ID, in string, minV, maxV int64) (int64, error) {
	s := trimSpace(in)
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	base := uint64(10)
	if len(s) > 2 && s[0] == '0' {
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 10 {
			s = s[2:]
		}
	}
	if s == "" {
		return 0, errSyntax(id, in)
	}
	var mag uint64
	overflow := false
	prevDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			// Underscore must separate two digits.
			if !prevDigit || i+1 >= len(s) || s[i+1] == '_' {
				return 0, errSyntax(id, in)
			}
			prevDigit = false
			continue
		}
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			return 0, errSyntax(id, in)
		}
		if d >= base {
			return 0, errSyntax(id, in)
		}
		prevDigit = true
		if mag > (math.MaxUint64-d)/base {
			overflow = true // keep scanning: syntax errors take precedence
			continue
		}
		mag = mag*base + d
	}
	if overflow {
		return 0, errOutOfRangeInput(id, in)
	}
	if neg {
		if mag > uint64(-(minV+1))+1 {
			return 0, errOutOfRangeInput(id, in)
		}
		return -int64(mag-1) - 1, nil
	}
	if mag > uint64(maxV) {
		return 0, errOutOfRangeInput(id, in)
	}
	return int64(mag), nil
}

func parseFloat(in string) (float64, error) {
	s := trimSpace(in)
	if s == "" || strings.ContainsRune(s, '_') {
		return 0, errSyntax(Float8, in)
	}
	body := s
	if body[0] == '+' || body[0] == '-' {
		body = body[1:]
	}
	if strings.EqualFold(body, "nan") {
		return math.NaN(), nil // PostgreSQL accepts "-NaN" too
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return 0, errorf(CodeNumericValueOutOfRange, "\"%s\" is out of range for type double precision", in)
		}
		return 0, errSyntax(Float8, in)
	}
	if f == 0 && mantissaNonZero(body) {
		// Underflow: PostgreSQL reports this as out of range too.
		return 0, errorf(CodeNumericValueOutOfRange, "\"%s\" is out of range for type double precision", in)
	}
	return f, nil
}

// mantissaNonZero reports whether a syntactically valid unsigned float
// literal has a non-zero digit in its mantissa.
func mantissaNonZero(s string) bool {
	hex := len(s) > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X')
	if hex {
		s = s[2:]
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if hex {
			if c == 'p' || c == 'P' {
				return false
			}
			if c != '0' && c != '.' {
				return true
			}
			continue
		}
		if c == 'e' || c == 'E' {
			return false
		}
		if c >= '1' && c <= '9' {
			return true
		}
	}
	return false
}

// appendFloat8 formats like PostgreSQL's float8out with extra_float_digits
// > 0: shortest round-trip digits, fixed notation when the decimal exponent
// is in [-4, 15), otherwise scientific notation with at least two exponent
// digits ("1e+15", "1.5e-05").
func appendFloat8(dst []byte, f float64) []byte {
	switch {
	case math.IsNaN(f):
		return append(dst, "NaN"...)
	case math.IsInf(f, 1):
		return append(dst, "Infinity"...)
	case math.IsInf(f, -1):
		return append(dst, "-Infinity"...)
	case f == 0:
		if math.Signbit(f) {
			return append(dst, "-0"...)
		}
		return append(dst, '0')
	}
	var buf [32]byte
	e := strconv.AppendFloat(buf[:0], f, 'e', -1, 64)
	// Decimal exponent is after the 'e'.
	idx := len(e) - 1
	for e[idx] != 'e' {
		idx--
	}
	exp, _ := strconv.Atoi(string(e[idx+1:]))
	if exp >= -4 && exp < 15 {
		return strconv.AppendFloat(dst, f, 'f', -1, 64)
	}
	return append(dst, e...)
}

func checkEncoding(s string) error {
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c == 0 {
				return errorf(CodeCharacterNotInRepertoire, "invalid byte sequence for encoding \"UTF8\": 0x00")
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return errorf(CodeCharacterNotInRepertoire, "invalid byte sequence for encoding \"UTF8\": 0x%02x", c)
		}
		i += size
	}
	return nil
}

// coerceVarchar applies a varchar(n) typmod. With explicit = true (explicit
// cast) excess characters are silently dropped; otherwise excess characters
// must all be spaces.
func coerceVarchar(s string, typmod int32, explicit bool) (string, error) {
	if typmod < 0 || len(s) <= int(typmod) {
		// Byte length bounds rune count, so the fast path is exact.
		return s, nil
	}
	n := 0
	for i := range s {
		if n == int(typmod) {
			if !explicit {
				for j := i; j < len(s); j++ {
					if s[j] != ' ' {
						return "", errorf(CodeStringDataRightTruncation,
							"value too long for type character varying(%d)", typmod)
					}
				}
			}
			return s[:i], nil
		}
		n++
	}
	return s, nil
}
