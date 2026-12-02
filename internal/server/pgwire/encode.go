package pgwire

import (
	"encoding/binary"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/session"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// PostgreSQL type OIDs accepted in Parse messages besides the supported
// types (package types).
const (
	oidInt2    = 21
	oidFloat4  = 700
	oidUnknown = 705

	// Valid timestamp range (PostgreSQL MIN_TIMESTAMP, END_TIMESTAMP).
	minTimestamp int64 = -211813488000000000
	endTimestamp int64 = 9223371331200000000
)

// paramType maps a parameter type OID of a Parse message to a supported
// type: 0 and unknown leave the type to be inferred; smallint and real
// parameters are widened to integer and double precision (binary values
// of the narrower width are still accepted by decodeParam).
func paramType(oid uint32) (types.ID, error) {
	switch oid {
	case 0, oidUnknown:
		return types.Invalid, nil
	case oidInt2:
		return types.Int4, nil
	case oidFloat4:
		return types.Float8, nil
	}
	if id := types.ID(oid); id.Valid() {
		return id, nil
	}
	return 0, errs.New(errs.FeatureNotSupported, "parameter type with OID %d is not supported", oid)
}

// wireType returns the type OID sent in RowDescription.
func wireType(id types.ID) types.ID {
	if !id.Valid() {
		return types.Text // unresolved literals are text, as in PostgreSQL
	}
	return id
}

// wireTypmod converts a typmod to PostgreSQL's atttypmod: for varchar(n)
// it is n + VARHDRSZ (4).
func wireTypmod(id types.ID, typmod int32) int32 {
	if id == types.Varchar && typmod >= 0 {
		return typmod + 4
	}
	return -1
}

// writeRowDescription appends a RowDescription ('T') message. formats are
// the result format codes per column (nil: all text).
func writeRowDescription(w *msgWriter, cols []session.Column, formats []int16) {
	w.begin('T')
	w.int16(len(cols))
	for i, c := range cols {
		w.string(c.Name)
		w.int32(int32(c.TableOID))
		w.int16(c.ColumnNum)
		t := wireType(c.Type)
		w.int32(int32(t))
		w.int16(t.FixedLen())
		w.int32(wireTypmod(t, c.Typmod))
		f := int16(0)
		if formats != nil {
			f = formats[i]
		}
		w.int16(int(f))
	}
	w.finish()
}

// writeDataRow appends a DataRow ('D') message.
func writeDataRow(w *msgWriter, row []types.Datum, formats []int16) {
	w.begin('D')
	w.int16(len(row))
	for i, d := range row {
		if d.IsNull() {
			w.int32(-1)
			continue
		}
		lenAt := len(w.buf)
		w.int32(0)
		if formats != nil && formats[i] == 1 {
			w.buf = appendBinary(w.buf, d)
		} else {
			w.buf = types.AppendFormat(w.buf, d)
		}
		binary.BigEndian.PutUint32(w.buf[lenAt:], uint32(len(w.buf)-lenAt-4))
	}
	w.finish()
}

// appendBinary appends the binary representation (PostgreSQL's send
// functions) of a non-NULL datum.
func appendBinary(dst []byte, d types.Datum) []byte {
	switch d.Type() {
	case types.Bool:
		if d.Bool() {
			return append(dst, 1)
		}
		return append(dst, 0)
	case types.Int4:
		return binary.BigEndian.AppendUint32(dst, uint32(d.Int4()))
	case types.Int8:
		return binary.BigEndian.AppendUint64(dst, uint64(d.Int8()))
	case types.Float8:
		return binary.BigEndian.AppendUint64(dst, math.Float64bits(d.Float8()))
	case types.Timestamp:
		// Microseconds since 2000-01-01, like the internal representation.
		return binary.BigEndian.AppendUint64(dst, uint64(d.Timestamp()))
	}
	return types.AppendFormat(dst, d) // text, varchar
}

// decodeParam converts a Bind parameter value to a datum of type typ.
// format is 0 (text) or 1 (binary).
func decodeParam(n int, typ types.ID, format int16, v []byte) (types.Datum, error) {
	if v == nil {
		return types.NullOf(typ), nil
	}
	if format == 0 {
		return types.Parse(typ, types.NoTypmod, string(v))
	}
	bad := func() (types.Datum, error) {
		return types.Datum{}, errs.New(codeInvalidBinaryRep, "incorrect binary data format in bind parameter %d", n)
	}
	switch typ {
	case types.Bool:
		if len(v) != 1 {
			return bad()
		}
		return types.NewBool(v[0] != 0), nil
	case types.Int4, types.Int8:
		var x int64
		switch len(v) {
		case 2:
			x = int64(int16(binary.BigEndian.Uint16(v)))
		case 4:
			x = int64(int32(binary.BigEndian.Uint32(v)))
		case 8:
			x = int64(binary.BigEndian.Uint64(v))
		default:
			return bad()
		}
		if typ == types.Int8 {
			return types.NewInt8(x), nil
		}
		if x < math.MinInt32 || x > math.MaxInt32 {
			return types.Datum{}, errs.New("22003", "integer out of range")
		}
		return types.NewInt4(int32(x)), nil
	case types.Float8:
		switch len(v) {
		case 4:
			return types.NewFloat8(float64(math.Float32frombits(binary.BigEndian.Uint32(v)))), nil
		case 8:
			return types.NewFloat8(math.Float64frombits(binary.BigEndian.Uint64(v))), nil
		}
		return bad()
	case types.Timestamp:
		if len(v) != 8 {
			return bad()
		}
		ts := int64(binary.BigEndian.Uint64(v))
		if ts < minTimestamp || ts >= endTimestamp {
			return types.Datum{}, errs.New("22008", "timestamp out of range")
		}
		return types.NewTimestamp(ts), nil
	case types.Text, types.Varchar:
		if !utf8.Valid(v) {
			return types.Datum{}, errs.New("22021", "invalid byte sequence for encoding \"UTF8\"")
		}
		return types.Parse(typ, types.NoTypmod, string(v))
	}
	return types.Datum{}, errs.New(codeUndefinedFunction, "no binary input function available for type %s", strconv.Quote(typ.Name()))
}
