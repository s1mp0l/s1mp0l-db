package btree

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Column describes one key column of an index.
type Column struct {
	// Type is the column's type. Text and Varchar keys are encoded alike.
	Type types.ID
	// Desc sorts the column in descending order.
	Desc bool
	// NullsFirst sorts NULLs before all non-NULL values (PostgreSQL's
	// NULLS FIRST). The PostgreSQL default is NULLS LAST for ASC and NULLS
	// FIRST for DESC; callers wanting that default set NullsFirst = Desc.
	NullsFirst bool
}

// KeyDesc describes the key columns of an index. It is immutable once
// passed to the package.
type KeyDesc struct {
	Columns []Column
}

// NewKeyDesc returns a KeyDesc with the given columns.
func NewKeyDesc(cols ...Column) *KeyDesc { return &KeyDesc{Columns: cols} }

// NumColumns returns the number of key columns.
func (kd *KeyDesc) NumColumns() int { return len(kd.Columns) }

// Errors about keys (possibly wrapped).
var (
	// ErrKeyType is returned for keys with the wrong number of columns or
	// values of a type that cannot be stored in / compared with a column.
	ErrKeyType = errors.New("btree: key does not match index columns")
	// ErrKeyTooLarge is returned when an index entry exceeds MaxItemSize.
	ErrKeyTooLarge = errors.New("btree: index row size exceeds maximum")
)

func (kd *KeyDesc) validate() error {
	if len(kd.Columns) == 0 {
		return fmt.Errorf("%w: no key columns", ErrKeyType)
	}
	for i, c := range kd.Columns {
		if !c.Type.Valid() {
			return fmt.Errorf("%w: column %d has unsupported type %d", ErrKeyType, i, c.Type)
		}
	}
	return nil
}

// coerce checks that vals is a complete key for kd and returns it with
// values converted to the column types where a lossless conversion exists
// (Int4 into an Int8 column, Text/Varchar interchangeably).
func (kd *KeyDesc) coerce(vals []types.Datum) ([]types.Datum, error) {
	if len(vals) != len(kd.Columns) {
		return nil, fmt.Errorf("%w: %d values for %d columns", ErrKeyType, len(vals), len(kd.Columns))
	}
	out := vals
	copied := false
	for i, v := range vals {
		ct := kd.Columns[i].Type
		if v.IsNull() || v.Type() == ct || (v.Type().IsString() && ct.IsString()) {
			continue
		}
		var nv types.Datum
		switch {
		case ct == types.Int8 && v.Type() == types.Int4:
			nv = types.NewInt8(int64(v.Int4()))
		default:
			return nil, fmt.Errorf("%w: column %d is %s, got %s", ErrKeyType, i, ct, v.Type())
		}
		if !copied {
			out = append([]types.Datum(nil), vals...)
			copied = true
		}
		out[i] = nv
	}
	return out, nil
}

// zeroOf returns a non-NULL value of type t (used to check comparability).
func zeroOf(t types.ID) types.Datum {
	switch t {
	case types.Bool:
		return types.NewBool(false)
	case types.Int4:
		return types.NewInt4(0)
	case types.Int8:
		return types.NewInt8(0)
	case types.Float8:
		return types.NewFloat8(0)
	case types.Text:
		return types.NewText("")
	case types.Varchar:
		return types.NewVarchar("")
	case types.Timestamp:
		return types.NewTimestamp(0)
	}
	return types.Null()
}

// checkComparable checks that vals (a prefix of the key columns, as used in
// scan bounds) can be compared with the column values.
func (kd *KeyDesc) checkComparable(vals []types.Datum) error {
	if len(vals) > len(kd.Columns) {
		return fmt.Errorf("%w: %d values for %d columns", ErrKeyType, len(vals), len(kd.Columns))
	}
	for i, v := range vals {
		if v.IsNull() {
			continue
		}
		if _, err := types.Compare(v, zeroOf(kd.Columns[i].Type)); err != nil {
			return fmt.Errorf("%w: column %d: %v", ErrKeyType, i, err)
		}
	}
	return nil
}

// Key encoding (the key part of an index tuple):
//
//	null bitmap  ceil(ncols/8) bytes, bit i set = column i is NULL
//	values       for each non-NULL column in order:
//	               bool                  1 byte
//	               int4                  4 bytes LE
//	               int8, timestamp       8 bytes LE
//	               float8                8 bytes LE (IEEE bits)
//	               text, varchar         uvarint length + bytes

func (kd *KeyDesc) bitmapLen() int { return (len(kd.Columns) + 7) / 8 }

// appendKey appends the encoding of the (coerced) key vals to dst.
func (kd *KeyDesc) appendKey(dst []byte, vals []types.Datum) []byte {
	nb := kd.bitmapLen()
	start := len(dst)
	for range nb {
		dst = append(dst, 0)
	}
	for i, v := range vals {
		if v.IsNull() {
			dst[start+i/8] |= 1 << (i % 8)
			continue
		}
		switch kd.Columns[i].Type {
		case types.Bool:
			if v.Bool() {
				dst = append(dst, 1)
			} else {
				dst = append(dst, 0)
			}
		case types.Int4:
			dst = binary.LittleEndian.AppendUint32(dst, uint32(v.Int4()))
		case types.Int8, types.Timestamp:
			dst = binary.LittleEndian.AppendUint64(dst, uint64(v.Int()))
		case types.Float8:
			dst = binary.LittleEndian.AppendUint64(dst, math.Float64bits(v.Float8()))
		case types.Text, types.Varchar:
			dst = binary.AppendUvarint(dst, uint64(len(v.Text())))
			dst = append(dst, v.Text()...)
		}
	}
	return dst
}

// colReader walks the columns of an encoded key.
type colReader struct {
	kd  *KeyDesc
	b   []byte
	pos int
	col int
}

func (kd *KeyDesc) reader(b []byte) colReader {
	return colReader{kd: kd, b: b, pos: kd.bitmapLen()}
}

// next returns the raw bytes of the next column and whether it is NULL.
func (r *colReader) next() (raw []byte, null bool, err error) {
	i := r.col
	if i >= len(r.kd.Columns) {
		return nil, false, errCorruptKey
	}
	r.col++
	if r.pos > len(r.b) || i/8 >= len(r.b) {
		return nil, false, errCorruptKey
	}
	if r.b[i/8]&(1<<(i%8)) != 0 {
		return nil, true, nil
	}
	n := 0
	switch r.kd.Columns[i].Type {
	case types.Bool:
		n = 1
	case types.Int4:
		n = 4
	case types.Int8, types.Timestamp, types.Float8:
		n = 8
	case types.Text, types.Varchar:
		l, k := binary.Uvarint(r.b[r.pos:])
		if k <= 0 || l > uint64(len(r.b)) {
			return nil, false, errCorruptKey
		}
		r.pos += k
		n = int(l)
	}
	if r.pos+n > len(r.b) {
		return nil, false, errCorruptKey
	}
	raw = r.b[r.pos : r.pos+n]
	r.pos += n
	return raw, false, nil
}

var errCorruptKey = fmt.Errorf("%w: malformed index key", ErrCorrupt)

func datumOf(t types.ID, raw []byte) types.Datum {
	switch t {
	case types.Bool:
		return types.NewBool(raw[0] != 0)
	case types.Int4:
		return types.NewInt4(int32(binary.LittleEndian.Uint32(raw)))
	case types.Int8:
		return types.NewInt8(int64(binary.LittleEndian.Uint64(raw)))
	case types.Timestamp:
		return types.NewTimestamp(int64(binary.LittleEndian.Uint64(raw)))
	case types.Float8:
		return types.NewFloat8(math.Float64frombits(binary.LittleEndian.Uint64(raw)))
	case types.Text:
		return types.NewText(string(raw))
	case types.Varchar:
		return types.NewVarchar(string(raw))
	}
	return types.Null()
}

// decodeKey decodes an encoded key into dst (len(dst) == ncols).
func (kd *KeyDesc) decodeKey(b []byte, dst []types.Datum) error {
	r := kd.reader(b)
	for i, c := range kd.Columns {
		raw, null, err := r.next()
		if err != nil {
			return err
		}
		if null {
			dst[i] = types.NullOf(c.Type)
		} else {
			dst[i] = datumOf(c.Type, raw)
		}
	}
	if r.pos != len(b) {
		return errCorruptKey
	}
	return nil
}

// orderNulls applies a column's NULL placement and direction to the
// comparison of a (search value) and b (stored value).
func orderNulls(c *Column, aNull, bNull bool) (int, bool) {
	switch {
	case aNull && bNull:
		return 0, true
	case aNull:
		if c.NullsFirst {
			return -1, true
		}
		return 1, true
	case bNull:
		if c.NullsFirst {
			return 1, true
		}
		return -1, true
	}
	return 0, false
}

func cmpStr(a string, b []byte) int {
	// string(b) in comparisons does not allocate.
	switch {
	case a == string(b):
		return 0
	case a < string(b):
		return -1
	}
	return 1
}

// compareCol compares search value v with the raw stored value of column
// c, honouring the column's ordering. v must be comparable with the column
// type (checked at API entry).
func compareCol(c *Column, v types.Datum, raw []byte, null bool) int {
	if r, ok := orderNulls(c, v.IsNull(), null); ok {
		return r
	}
	var r int
	switch {
	case c.Type.IsString() && v.Type().IsString():
		r = cmpStr(v.Text(), raw)
	case c.Type == v.Type() && (c.Type == types.Int8 || c.Type == types.Timestamp):
		r = cmpInt64(v.Int(), int64(binary.LittleEndian.Uint64(raw)))
	case c.Type == v.Type() && c.Type == types.Int4:
		r = cmpInt64(int64(v.Int4()), int64(int32(binary.LittleEndian.Uint32(raw))))
	default:
		r, _ = types.Compare(v, datumOf(c.Type, raw))
	}
	if c.Desc {
		r = -r
	}
	return r
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// compareEncoded compares the search values vals (a prefix of the key
// columns, possibly all) with the corresponding columns of the encoded key
// b. Columns beyond len(vals) are ignored. A malformed key compares as
// equal (the verifier reports it).
func (kd *KeyDesc) compareEncoded(vals []types.Datum, b []byte) int {
	r := kd.reader(b)
	for i, v := range vals {
		raw, null, err := r.next()
		if err != nil {
			return 0
		}
		if c := compareCol(&kd.Columns[i], v, raw, null); c != 0 {
			return c
		}
	}
	return 0
}

// compareDatums compares two complete (coerced) keys.
func (kd *KeyDesc) compareDatums(a, b []types.Datum) int {
	for i := range kd.Columns {
		c := &kd.Columns[i]
		if r, ok := orderNulls(c, a[i].IsNull(), b[i].IsNull()); ok {
			if r != 0 {
				return r
			}
			continue
		}
		var r int
		if c.Type.IsString() {
			r = strings.Compare(a[i].Text(), b[i].Text())
		} else {
			r, _ = types.Compare(a[i], b[i])
		}
		if c.Desc {
			r = -r
		}
		if r != 0 {
			return r
		}
	}
	return 0
}

func hasNull(vals []types.Datum) bool {
	for _, v := range vals {
		if v.IsNull() {
			return true
		}
	}
	return false
}
