package tuple

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

const varlenaHdr = 4

// Form encodes values as a new tuple for desc. See AppendForm.
func Form(desc *Desc, values []types.Datum) (Tuple, error) {
	return AppendForm(nil, desc, values)
}

// AppendForm encodes values as a tuple for desc, appends it to dst and
// returns the extended slice (dst is unchanged on error). The new tuple is
// the appended part, dst[len(dst):].
//
// All header fields are zero except Natts, Hoff and the InfomaskHasNulls /
// InfomaskHasVarWidth bits; the heap fills in Xmin, Cmin, Ctid etc. on
// insert.
//
// len(values) must equal desc.Natts() and every non-NULL value must have
// exactly the attribute's type (no implicit casts; text and varchar are
// distinct). NULLs are accepted for every attribute: NOT NULL and varchar
// length (typmod) are checked by the executor, which coerces values with
// types.Cast/Parse before forming the tuple.
// Returns ErrMismatch or ErrTupleTooLarge (wrapped).
func AppendForm(dst []byte, desc *Desc, values []types.Datum) ([]byte, error) {
	natts := len(desc.Attrs)
	if len(values) != natts {
		return dst, fmt.Errorf("%w: %d values for %d attributes", ErrMismatch, len(values), natts)
	}
	if natts > MaxAttrs {
		return dst, fmt.Errorf("%w: %d attributes exceeds maximum %d", ErrMismatch, natts, MaxAttrs)
	}
	hasNulls, hasVar := false, false
	dataLen := 0
	for i := range values {
		v := &values[i]
		a := &desc.Attrs[i]
		if v.IsNull() {
			hasNulls = true
			continue
		}
		if v.Type() != a.Type {
			return dst, fmt.Errorf("%w: attribute %d (%q) has type %s, value has type %s",
				ErrMismatch, i+1, a.Name, a.Type.Name(), v.Type().Name())
		}
		if a.Type.IsVarWidth() {
			hasVar = true
			dataLen += varlenaHdr + len(v.Text())
		} else {
			n := a.Type.FixedLen()
			if n < 0 {
				return dst, fmt.Errorf("%w: attribute %d (%q) has unsupported type %s",
					ErrMismatch, i+1, a.Name, a.Type.Name())
			}
			dataLen += n
		}
		if dataLen > MaxTupleSize {
			break // avoid overflow on huge inputs; reported below
		}
	}
	hoff := headerLen(natts, hasNulls)
	size := hoff + dataLen
	if size > MaxTupleSize {
		return dst, fmt.Errorf("%w: size %d, maximum size %d", ErrTupleTooLarge, size, MaxTupleSize)
	}

	start := len(dst)
	if cap(dst)-start >= size {
		dst = dst[:start+size]
		clear(dst[start : start+hoff])
	} else {
		nb := make([]byte, start+size, start+size+(start+size)/4)
		copy(nb, dst)
		dst = nb
	}
	t := Tuple(dst[start:])
	binary.LittleEndian.PutUint16(t[offNatts:], uint16(natts))
	t[offHoff] = uint8(hoff)
	var mask Infomask
	if hasNulls {
		mask |= InfomaskHasNulls
	}
	if hasVar {
		mask |= InfomaskHasVarWidth
	}
	t.SetInfomask(mask)

	off := hoff
	for i := range values {
		v := &values[i]
		if v.IsNull() {
			continue
		}
		if hasNulls {
			t[offBitmap+i/8] |= 1 << (i % 8)
		}
		switch desc.Attrs[i].Type {
		case types.Bool:
			if v.Bool() {
				t[off] = 1
			} else {
				t[off] = 0
			}
			off++
		case types.Int4:
			binary.LittleEndian.PutUint32(t[off:], uint32(v.Int4()))
			off += 4
		case types.Int8:
			binary.LittleEndian.PutUint64(t[off:], uint64(v.Int8()))
			off += 8
		case types.Float8:
			binary.LittleEndian.PutUint64(t[off:], math.Float64bits(v.Float8()))
			off += 8
		case types.Timestamp:
			binary.LittleEndian.PutUint64(t[off:], uint64(v.Timestamp()))
			off += 8
		case types.Text, types.Varchar:
			s := v.Text()
			binary.LittleEndian.PutUint32(t[off:], uint32(len(s)))
			off += varlenaHdr
			off += copy(t[off:], s)
		}
	}
	return dst, nil
}

// Deform decodes all attributes of t into dst[:desc.Natts()]. dst must have
// at least desc.Natts() elements. Attributes beyond the tuple's stored
// Natts (columns added after the tuple was written) are returned as NULL.
//
// Text values share a single string allocation per tuple holding the
// tuple's data area, so decoded strings stay valid after the underlying
// page buffer is reused (at the cost of keeping that copy alive while any
// of them is referenced).
//
// Deform never panics on malformed input: it returns an error wrapping
// ErrCorrupt if the header is invalid, the tuple stores more attributes
// than desc has, data is truncated, a boolean byte is not 0/1, or there
// are trailing bytes after the last attribute.
func Deform(desc *Desc, t Tuple, dst []types.Datum) error {
	natts := len(desc.Attrs)
	if len(dst) < natts {
		return fmt.Errorf("tuple: Deform needs %d destination slots, got %d", natts, len(dst))
	}
	if err := t.CheckHeader(); err != nil {
		return err
	}
	stored := t.Natts()
	if stored > natts {
		return fmt.Errorf("%w: tuple has %d attributes, descriptor %d", ErrCorrupt, stored, natts)
	}
	hasNulls := t.HasNulls()
	data := t[t.Hoff():]
	var sdata string // lazily allocated copy of data for text values
	off := 0
	for i := 0; i < stored; i++ {
		typ := desc.Attrs[i].Type
		if hasNulls && t[offBitmap+i/8]&(1<<(i%8)) == 0 {
			dst[i] = types.NullOf(typ)
			continue
		}
		if typ.IsVarWidth() {
			start, end, err := varlenaBounds(data, off, i)
			if err != nil {
				return err
			}
			if sdata == "" {
				sdata = string(data)
			}
			if typ == types.Text {
				dst[i] = types.NewText(sdata[start:end])
			} else {
				dst[i] = types.NewVarchar(sdata[start:end])
			}
			off = end
			continue
		}
		d, n, err := decodeFixed(typ, data, off, i)
		if err != nil {
			return err
		}
		dst[i] = d
		off += n
	}
	if off != len(data) {
		return fmt.Errorf("%w: %d trailing bytes after last attribute", ErrCorrupt, len(data)-off)
	}
	for i := stored; i < natts; i++ {
		dst[i] = types.NullOf(desc.Attrs[i].Type)
	}
	return nil
}

// GetAttr decodes the single attribute i (0-based) of t. It has to walk
// the preceding attributes because they are not aligned to fixed offsets.
// Like Deform it returns NULL for attributes beyond the stored Natts and an
// error wrapping ErrCorrupt for malformed tuples; unlike Deform it does not
// look at the bytes after attribute i.
func GetAttr(desc *Desc, t Tuple, i int) (types.Datum, error) {
	natts := len(desc.Attrs)
	if i < 0 || i >= natts {
		return types.Datum{}, fmt.Errorf("tuple: attribute index %d out of range [0,%d)", i, natts)
	}
	if err := t.CheckHeader(); err != nil {
		return types.Datum{}, err
	}
	stored := t.Natts()
	if stored > natts {
		return types.Datum{}, fmt.Errorf("%w: tuple has %d attributes, descriptor %d", ErrCorrupt, stored, natts)
	}
	typ := desc.Attrs[i].Type
	if i >= stored || t.AttIsNull(i) {
		return types.NullOf(typ), nil
	}
	hasNulls := t.HasNulls()
	data := t[t.Hoff():]
	off := 0
	for j := 0; j < i; j++ {
		if hasNulls && t[offBitmap+j/8]&(1<<(j%8)) == 0 {
			continue
		}
		jt := desc.Attrs[j].Type
		if jt.IsVarWidth() {
			_, end, err := varlenaBounds(data, off, j)
			if err != nil {
				return types.Datum{}, err
			}
			off = end
			continue
		}
		n := jt.FixedLen()
		if n < 0 {
			return types.Datum{}, errUnsupported(jt, j)
		}
		off += n
	}
	if typ.IsVarWidth() {
		start, end, err := varlenaBounds(data, off, i)
		if err != nil {
			return types.Datum{}, err
		}
		if typ == types.Text {
			return types.NewText(string(data[start:end])), nil
		}
		return types.NewVarchar(string(data[start:end])), nil
	}
	d, _, err := decodeFixed(typ, data, off, i)
	return d, err
}

func errUnsupported(typ types.ID, i int) error {
	return fmt.Errorf("%w: attribute %d has unsupported type %s", ErrCorrupt, i+1, typ.Name())
}

func errTruncated(i int) error {
	return fmt.Errorf("%w: attribute %d truncated", ErrCorrupt, i+1)
}

// varlenaBounds returns the payload bounds of the varlena at data[off:].
func varlenaBounds(data []byte, off, i int) (int, int, error) {
	if off > len(data) || len(data)-off < varlenaHdr {
		return 0, 0, errTruncated(i)
	}
	n := binary.LittleEndian.Uint32(data[off:])
	start := off + varlenaHdr
	if uint64(n) > uint64(len(data)-start) {
		return 0, 0, errTruncated(i)
	}
	return start, start + int(n), nil
}

// decodeFixed decodes a fixed-width value at data[off:] and returns it with
// its width.
func decodeFixed(typ types.ID, data []byte, off, i int) (types.Datum, int, error) {
	n := typ.FixedLen()
	if n < 0 {
		return types.Datum{}, 0, errUnsupported(typ, i)
	}
	if off > len(data) || len(data)-off < n {
		return types.Datum{}, 0, errTruncated(i)
	}
	b := data[off:]
	switch typ {
	case types.Bool:
		switch b[0] {
		case 0:
			return types.NewBool(false), 1, nil
		case 1:
			return types.NewBool(true), 1, nil
		}
		return types.Datum{}, 0, fmt.Errorf("%w: attribute %d: invalid boolean byte 0x%02x", ErrCorrupt, i+1, b[0])
	case types.Int4:
		return types.NewInt4(int32(binary.LittleEndian.Uint32(b))), 4, nil
	case types.Int8:
		return types.NewInt8(int64(binary.LittleEndian.Uint64(b))), 8, nil
	case types.Float8:
		return types.NewFloat8(math.Float64frombits(binary.LittleEndian.Uint64(b))), 8, nil
	case types.Timestamp:
		return types.NewTimestamp(int64(binary.LittleEndian.Uint64(b))), 8, nil
	}
	return types.Datum{}, 0, errUnsupported(typ, i)
}
