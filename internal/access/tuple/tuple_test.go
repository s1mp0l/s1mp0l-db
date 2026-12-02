package tuple

import (
	"errors"
	"math"
	"math/rand"
	"strings"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/storage/page"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

func allTypesDesc() *Desc {
	return NewDesc(
		Attribute{Name: "b", Type: types.Bool, Typmod: -1},
		Attribute{Name: "i4", Type: types.Int4, Typmod: -1, NotNull: true},
		Attribute{Name: "i8", Type: types.Int8, Typmod: -1},
		Attribute{Name: "f8", Type: types.Float8, Typmod: -1},
		Attribute{Name: "t", Type: types.Text, Typmod: -1},
		Attribute{Name: "vc", Type: types.Varchar, Typmod: 10},
		Attribute{Name: "ts", Type: types.Timestamp, Typmod: -1},
	)
}

// sameDatum compares datums bit-exactly (NaN == NaN, -0 != 0).
func sameDatum(a, b types.Datum) bool {
	if a.IsNull() || b.IsNull() {
		return a.IsNull() && b.IsNull() && a.Type() == b.Type()
	}
	if a.Type() == types.Float8 && b.Type() == types.Float8 {
		return math.Float64bits(a.Float8()) == math.Float64bits(b.Float8())
	}
	return a == b
}

func TestHeaderLayout(t *testing.T) {
	if HeaderSize != 35 {
		t.Fatalf("HeaderSize = %d", HeaderSize)
	}
	if MaxTupleSize != 8160 || MaxTupleSize%8 != 0 || MaxTupleSize > page.Size-28 {
		t.Fatalf("MaxTupleSize = %d", MaxTupleSize)
	}
	if headerLen(MaxAttrs, true) > 255 {
		t.Fatal("MaxAttrs bitmap does not fit Hoff")
	}
	cases := []struct {
		natts int
		nulls bool
		want  int
	}{{0, false, 40}, {1, true, 40}, {40, true, 40}, {41, true, 48}, {1600, true, 240}, {1600, false, 40}}
	for _, c := range cases {
		if got := headerLen(c.natts, c.nulls); got != c.want {
			t.Errorf("headerLen(%d,%v) = %d, want %d", c.natts, c.nulls, got, c.want)
		}
	}
}

func TestRoundTripAllTypes(t *testing.T) {
	desc := allTypesDesc()
	rows := [][]types.Datum{
		{types.NewBool(true), types.NewInt4(1), types.NewInt8(2), types.NewFloat8(3.5), types.NewText("four"), types.NewVarchar("five"), types.NewTimestamp(6)},
		{types.NewBool(false), types.NewInt4(math.MinInt32), types.NewInt8(math.MinInt64), types.NewFloat8(math.Inf(-1)), types.NewText(""), types.NewVarchar(""), types.NewTimestamp(types.TimestampNegInfinity)},
		{types.NewBool(true), types.NewInt4(math.MaxInt32), types.NewInt8(math.MaxInt64), types.NewFloat8(math.Inf(1)), types.NewText("日本語 🎉"), types.NewVarchar("héllo"), types.NewTimestamp(types.TimestampInfinity)},
		{types.NewBool(false), types.NewInt4(0), types.NewInt8(0), types.NewFloat8(math.NaN()), types.NewText("\x00binary\xff"), types.NewVarchar("x"), types.NewTimestamp(0)},
		{types.NewBool(false), types.NewInt4(-1), types.NewInt8(-1), types.NewFloat8(math.Copysign(0, -1)), types.NewText(strings.Repeat("z", 1000)), types.NewVarchar("y"), types.NewTimestamp(-1)},
		// NULL patterns.
		{types.Null(), types.NewInt4(1), types.Null(), types.NewFloat8(1), types.Null(), types.NewVarchar("v"), types.Null()},
		{types.NewBool(true), types.Null(), types.NewInt8(5), types.Null(), types.NewText("t"), types.Null(), types.NewTimestamp(5)},
		{types.Null(), types.Null(), types.Null(), types.Null(), types.Null(), types.Null(), types.Null()},
		{types.NullOf(types.Bool), types.NullOf(types.Int4), types.Null(), types.Null(), types.Null(), types.Null(), types.NewTimestamp(1)},
	}
	for ri, row := range rows {
		tup, err := Form(desc, row)
		if err != nil {
			t.Fatalf("row %d: Form: %v", ri, err)
		}
		hasNull, hasVar := false, false
		for i, v := range row {
			if v.IsNull() {
				hasNull = true
			} else if desc.Attrs[i].Type.IsVarWidth() {
				hasVar = true
			}
		}
		if tup.HasNulls() != hasNull || tup.HasInfomaskBits(InfomaskHasVarWidth) != hasVar {
			t.Errorf("row %d: infomask %#x", ri, tup.Infomask())
		}
		if tup.Natts() != 7 || tup.Hoff() != 40 || tup.Xmin() != 0 || tup.Xmax() != 0 || tup.Ctid() != (TID{}) {
			t.Errorf("row %d: unexpected header", ri)
		}
		got := make([]types.Datum, len(desc.Attrs))
		if err := Deform(desc, tup, got); err != nil {
			t.Fatalf("row %d: Deform: %v", ri, err)
		}
		for i := range row {
			want := row[i]
			if want.IsNull() {
				want = types.NullOf(desc.Attrs[i].Type)
			}
			if !sameDatum(got[i], want) {
				t.Errorf("row %d attr %d: got %v (%s), want %v", ri, i, got[i], got[i].Type(), want)
			}
			if tup.AttIsNull(i) != want.IsNull() {
				t.Errorf("row %d attr %d: AttIsNull mismatch", ri, i)
			}
			single, err := GetAttr(desc, tup, i)
			if err != nil || !sameDatum(single, want) {
				t.Errorf("row %d attr %d: GetAttr = %v, %v; want %v", ri, i, single, err, want)
			}
		}
	}
}

func TestFormSizes(t *testing.T) {
	desc := NewDesc(Attribute{Type: types.Int4}, Attribute{Type: types.Bool}, Attribute{Type: types.Text})
	tup, err := Form(desc, []types.Datum{types.NewInt4(1), types.NewBool(true), types.NewText("abc")})
	if err != nil {
		t.Fatal(err)
	}
	// 40 header + 4 + 1 + (4+3): attributes are packed without alignment.
	if len(tup) != 52 {
		t.Errorf("len = %d, want 52", len(tup))
	}
	empty, err := Form(NewDesc(), nil)
	if err != nil || len(empty) != 40 {
		t.Errorf("empty tuple: %d %v", len(empty), err)
	}
}

func TestAppendForm(t *testing.T) {
	desc := NewDesc(Attribute{Type: types.Int8})
	prefix := []byte("prefix")
	buf, err := AppendForm(append(make([]byte, 0, 100), prefix...), desc, []types.Datum{types.NewInt8(42)})
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:6]) != "prefix" {
		t.Fatal("prefix clobbered")
	}
	d, err := GetAttr(desc, Tuple(buf[6:]), 0)
	if err != nil || d.Int8() != 42 {
		t.Fatalf("GetAttr = %v, %v", d, err)
	}
	// Reusing a dirty buffer must still zero the header.
	dirty := make([]byte, 0, 128)
	dirty = append(dirty, make([]byte, 128)...)
	for i := range dirty {
		dirty[i] = 0xAA
	}
	out, err := AppendForm(dirty[:0], desc, []types.Datum{types.NewInt8(1)})
	if err != nil {
		t.Fatal(err)
	}
	tup := Tuple(out)
	if tup.Xmin() != 0 || tup.Xmax() != 0 || tup.Cmin() != 0 || tup.Cmax() != 0 || tup.Ctid() != (TID{}) || tup.Infomask() != 0 {
		t.Fatal("header not zeroed")
	}
}

func TestFormErrors(t *testing.T) {
	desc := allTypesDesc()
	_, err := Form(desc, []types.Datum{types.NewBool(true)})
	if !errors.Is(err, ErrMismatch) {
		t.Errorf("count mismatch: %v", err)
	}
	vals := []types.Datum{types.NewBool(true), types.NewInt8(1), types.Null(), types.Null(), types.Null(), types.Null(), types.Null()}
	if _, err := Form(desc, vals); !errors.Is(err, ErrMismatch) {
		t.Errorf("type mismatch: %v", err)
	}
	vals[1] = types.NewInt4(1)
	vals[5] = types.NewText("text into varchar")
	if _, err := Form(desc, vals); !errors.Is(err, ErrMismatch) {
		t.Errorf("text into varchar: %v", err)
	}
	bad := NewDesc(Attribute{Type: types.ID(9999)})
	if _, err := Form(bad, []types.Datum{types.NewInt4(1)}); !errors.Is(err, ErrMismatch) {
		t.Errorf("unknown type: %v", err)
	}
	// NULL into an unknown/NOT NULL attribute is accepted.
	if _, err := Form(bad, []types.Datum{types.Null()}); err != nil {
		t.Errorf("NULL into unknown type: %v", err)
	}
	many := &Desc{Attrs: make([]Attribute, MaxAttrs+1)}
	if _, err := Form(many, make([]types.Datum, MaxAttrs+1)); !errors.Is(err, ErrMismatch) {
		t.Errorf("too many attrs: %v", err)
	}
}

func TestTupleTooLarge(t *testing.T) {
	desc := NewDesc(Attribute{Type: types.Text})
	// 40 header + 4 length bytes.
	fits := strings.Repeat("a", MaxTupleSize-44)
	tup, err := Form(desc, []types.Datum{types.NewText(fits)})
	if err != nil || len(tup) != MaxTupleSize {
		t.Fatalf("max-size tuple: %d %v", len(tup), err)
	}
	_, err = Form(desc, []types.Datum{types.NewText(fits + "a")})
	if !errors.Is(err, ErrTupleTooLarge) {
		t.Fatalf("want ErrTupleTooLarge, got %v", err)
	}
	_, err = Form(desc, []types.Datum{types.NewText(strings.Repeat("a", 1<<20))})
	if !errors.Is(err, ErrTupleTooLarge) {
		t.Fatalf("want ErrTupleTooLarge, got %v", err)
	}
}

func TestMissingTrailingAttrs(t *testing.T) {
	old := NewDesc(Attribute{Name: "a", Type: types.Int4}, Attribute{Name: "b", Type: types.Text})
	tup, err := Form(old, []types.Datum{types.NewInt4(7), types.NewText("x")})
	if err != nil {
		t.Fatal(err)
	}
	// ALTER TABLE ADD COLUMN c int8, d varchar.
	cur := NewDesc(append(append([]Attribute(nil), old.Attrs...),
		Attribute{Name: "c", Type: types.Int8}, Attribute{Name: "d", Type: types.Varchar, Typmod: 3})...)
	got := make([]types.Datum, 4)
	if err := Deform(cur, tup, got); err != nil {
		t.Fatal(err)
	}
	if got[0].Int4() != 7 || got[1].Text() != "x" || !got[2].IsNull() || got[2].Type() != types.Int8 || !got[3].IsNull() {
		t.Errorf("got %v", got)
	}
	if d, err := GetAttr(cur, tup, 3); err != nil || !d.IsNull() || d.Type() != types.Varchar {
		t.Errorf("GetAttr missing = %v, %v", d, err)
	}
	// A tuple with more attributes than the descriptor is corrupt.
	short := NewDesc(old.Attrs[0])
	if err := Deform(short, tup, got); !errors.Is(err, ErrCorrupt) {
		t.Errorf("more stored attrs: %v", err)
	}
	if _, err := GetAttr(short, tup, 0); !errors.Is(err, ErrCorrupt) {
		t.Errorf("GetAttr more stored attrs: %v", err)
	}
	if _, err := GetAttr(cur, tup, 4); err == nil {
		t.Error("GetAttr index out of range")
	}
	if err := Deform(cur, tup, got[:2]); err == nil {
		t.Error("Deform with short dst")
	}
}

func TestHeaderAccessors(t *testing.T) {
	desc := NewDesc(Attribute{Type: types.Int4}, Attribute{Type: types.Text})
	tup, err := Form(desc, []types.Datum{types.NewInt4(99), types.NewText("payload")})
	if err != nil {
		t.Fatal(err)
	}
	tup.SetXmin(math.MaxUint64)
	tup.SetXmax(0x0102030405060708)
	tup.SetCmin(7)
	tup.SetCmax(math.MaxUint32)
	tid := TID{Block: 0xDEADBEEF, Offset: 0xFFFE}
	tup.SetCtid(tid)
	tup.SetInfomaskBits(InfomaskXminCommitted | InfomaskXmaxInvalid)
	if tup.Xmin() != math.MaxUint64 || tup.Xmax() != 0x0102030405060708 || tup.Cmin() != 7 || tup.Cmax() != math.MaxUint32 || tup.Ctid() != tid {
		t.Fatal("getter mismatch")
	}
	if !tup.HasInfomaskBits(InfomaskXminCommitted|InfomaskXmaxInvalid|InfomaskHasVarWidth) || tup.HasNulls() {
		t.Fatalf("infomask %#x", tup.Infomask())
	}
	tup.ClearInfomaskBits(InfomaskXmaxInvalid)
	tup.SetInfomaskBits(InfomaskXmaxCommitted | InfomaskUpdated | InfomaskXmaxLockOnly | InfomaskXminInvalid)
	want := InfomaskHasVarWidth | InfomaskXminCommitted | InfomaskXminInvalid | InfomaskXmaxCommitted | InfomaskUpdated | InfomaskXmaxLockOnly
	if tup.Infomask() != want {
		t.Fatalf("infomask %#x, want %#x", tup.Infomask(), want)
	}
	// Byte layout per the documented offsets (little-endian).
	if tup[0] != 0xFF || tup[7] != 0xFF || tup[8] != 0x08 || tup[15] != 0x01 || tup[16] != 7 ||
		tup[24] != 0xEF || tup[27] != 0xDE || tup[28] != 0xFE || tup[29] != 0xFF || tup[32] != 2 || tup[34] != 40 {
		t.Fatalf("unexpected header bytes % x", []byte(tup[:40]))
	}
	// Header updates must not disturb the data.
	got := make([]types.Datum, 2)
	if err := Deform(desc, tup, got); err != nil || got[0].Int4() != 99 || got[1].Text() != "payload" {
		t.Fatalf("Deform after header updates: %v %v", got, err)
	}
	if string(tup.Data()[8:]) != "payload" {
		t.Fatalf("Data = %q", tup.Data())
	}
	tup.SetInfomask(0)
	if tup.Infomask() != 0 {
		t.Fatal("SetInfomask")
	}
}

func TestTID(t *testing.T) {
	tid := TID{Block: 12, Offset: 3}
	if tid.String() != "(12,3)" || !tid.IsValid() {
		t.Error("String/IsValid")
	}
	if (TID{}).IsValid() || InvalidTID.IsValid() || (TID{Block: page.InvalidBlockNumber, Offset: 1}).IsValid() {
		t.Error("invalid TIDs reported valid")
	}
	var buf [TIDSize]byte
	for _, x := range []TID{{}, tid, InvalidTID, {Block: math.MaxUint32 - 1, Offset: math.MaxUint16}} {
		x.Encode(buf[:])
		y, err := DecodeTID(buf[:])
		if err != nil || y != x {
			t.Errorf("round trip %v -> %v %v", x, y, err)
		}
	}
	if _, err := DecodeTID(buf[:5]); err == nil {
		t.Error("DecodeTID short buffer")
	}
	if tid.Compare(TID{Block: 12, Offset: 4}) != -1 || tid.Compare(TID{Block: 11, Offset: 9}) != 1 || tid.Compare(tid) != 0 {
		t.Error("Compare")
	}
}

func TestCorruptTuples(t *testing.T) {
	desc := allTypesDesc()
	good, err := Form(desc, []types.Datum{types.NewBool(true), types.NewInt4(1), types.Null(), types.NewFloat8(2), types.NewText("abc"), types.NewVarchar("d"), types.NewTimestamp(3)})
	if err != nil {
		t.Fatal(err)
	}
	dst := make([]types.Datum, len(desc.Attrs))
	mut := func(f func(Tuple) Tuple) Tuple {
		c := append(Tuple(nil), good...)
		return f(c)
	}
	cases := map[string]Tuple{
		"empty":          {},
		"short header":   good[:20],
		"no data":        good[:40],
		"truncated":      good[:len(good)-1],
		"trailing bytes": append(append(Tuple(nil), good...), 0),
		"bad hoff":       mut(func(c Tuple) Tuple { c[offHoff] = 48; return c }),
		"hoff past end":  mut(func(c Tuple) Tuple { c[offNatts], c[offNatts+1] = 0x40, 0x06; c[offHoff] = 240; return c }),
		"natts too big":  mut(func(c Tuple) Tuple { c[offNatts] = 0xFF; c[offNatts+1] = 0xFF; return c }),
		"natts > desc":   mut(func(c Tuple) Tuple { c[offNatts] = 8; return c }),
		"bad bool":       mut(func(c Tuple) Tuple { c[40] = 2; return c }),
		"huge varlena":   mut(func(c Tuple) Tuple { c[40+1+4+8] = 0xFF; c[40+1+4+8+3] = 0xFF; return c }),
		"nulls flag off": mut(func(c Tuple) Tuple { c.ClearInfomaskBits(InfomaskHasNulls); return c }),
	}
	for name, c := range cases {
		err := Deform(desc, c, dst)
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: Deform error = %v, want ErrCorrupt", name, err)
		}
	}
	// GetAttr detects truncation affecting the requested attribute.
	if _, err := GetAttr(desc, good[:len(good)-1], 6); !errors.Is(err, ErrCorrupt) {
		t.Errorf("GetAttr truncated: %v", err)
	}
}

// checkNoPanic exercises every decoding entry point on arbitrary bytes.
func checkNoPanic(desc *Desc, data []byte, dst []types.Datum) {
	tup := Tuple(data)
	_ = Deform(desc, tup, dst)
	for i := range desc.Attrs {
		_, _ = GetAttr(desc, tup, i)
	}
	if tup.CheckHeader() == nil {
		_ = tup.Xmin() + tup.Xmax() + uint64(tup.Cmin()) + uint64(tup.Cmax())
		_ = tup.Ctid()
		_ = tup.Data()
		for i := -1; i <= tup.Natts(); i++ {
			_ = tup.AttIsNull(i)
		}
	}
	_, _ = DecodeTID(data)
}

func randomRow(rng *rand.Rand, desc *Desc) []types.Datum {
	vals := make([]types.Datum, len(desc.Attrs))
	for i, a := range desc.Attrs {
		if rng.Intn(4) == 0 {
			continue
		}
		switch a.Type {
		case types.Bool:
			vals[i] = types.NewBool(rng.Intn(2) == 0)
		case types.Int4:
			vals[i] = types.NewInt4(int32(rng.Uint32()))
		case types.Int8:
			vals[i] = types.NewInt8(int64(rng.Uint64()))
		case types.Float8:
			vals[i] = types.NewFloat8(math.Float64frombits(rng.Uint64()))
		case types.Text:
			vals[i] = types.NewText(strings.Repeat("ü", rng.Intn(20)))
		case types.Varchar:
			vals[i] = types.NewVarchar(strings.Repeat("v", rng.Intn(20)))
		case types.Timestamp:
			vals[i] = types.NewTimestamp(int64(rng.Uint64()))
		}
	}
	return vals
}

// TestRandomBytesNeverPanic is a short deterministic counterpart of
// FuzzDeform: random byte strings, and valid tuples with random mutations,
// must produce errors or values but never panic.
func TestRandomBytesNeverPanic(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	desc := allTypesDesc()
	dst := make([]types.Datum, len(desc.Attrs))
	for iter := 0; iter < 20000; iter++ {
		var data []byte
		if iter%2 == 0 {
			data = make([]byte, rng.Intn(120))
			rng.Read(data)
			if len(data) > offHoff && rng.Intn(2) == 0 {
				// Make the header plausible so decoding gets past CheckHeader.
				data[offNatts], data[offNatts+1] = byte(rng.Intn(8)), 0
				data[offHoff] = 40
			}
		} else {
			tup, err := Form(desc, randomRow(rng, desc))
			if err != nil {
				t.Fatal(err)
			}
			data = tup
			for k := rng.Intn(4); k >= 0; k-- {
				data[rng.Intn(len(data))] = byte(rng.Intn(256))
			}
			data = data[:rng.Intn(len(data)+1)]
		}
		checkNoPanic(desc, data, dst)
	}
}

// TestRandomRoundTrip forms and deforms random rows.
func TestRandomRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	desc := allTypesDesc()
	got := make([]types.Datum, len(desc.Attrs))
	for iter := 0; iter < 2000; iter++ {
		row := randomRow(rng, desc)
		tup, err := Form(desc, row)
		if err != nil {
			t.Fatal(err)
		}
		if err := Deform(desc, tup, got); err != nil {
			t.Fatal(err)
		}
		for i := range row {
			want := row[i]
			if want.IsNull() {
				want = types.NullOf(desc.Attrs[i].Type)
			}
			if !sameDatum(got[i], want) {
				t.Fatalf("iter %d attr %d: got %v want %v", iter, i, got[i], want)
			}
		}
	}
}

func FuzzDeform(f *testing.F) {
	desc := allTypesDesc()
	rng := rand.New(rand.NewSource(3))
	for i := 0; i < 8; i++ {
		tup, err := Form(desc, randomRow(rng, desc))
		if err != nil {
			f.Fatal(err)
		}
		f.Add([]byte(tup))
	}
	f.Add([]byte{})
	f.Add(make([]byte, 40))
	dst := make([]types.Datum, len(desc.Attrs))
	f.Fuzz(func(t *testing.T, data []byte) {
		checkNoPanic(desc, data, dst)
		// Anything that decodes must re-encode to the same data area.
		if err := Deform(desc, Tuple(data), dst); err == nil {
			again, err := Form(desc, dst)
			if err != nil {
				t.Fatalf("re-Form of decoded tuple: %v", err)
			}
			if string(again.Data()) != string(Tuple(data).Data()) {
				t.Fatalf("re-encoded data differs")
			}
		}
	})
}

func benchRow() (*Desc, []types.Datum) {
	desc := allTypesDesc()
	return desc, []types.Datum{
		types.NewBool(true), types.NewInt4(123456), types.NewInt8(1 << 40), types.NewFloat8(3.14159),
		types.NewText("a moderately long text value"), types.NewVarchar("short"), types.NewTimestamp(762509350123456),
	}
}

func BenchmarkForm(b *testing.B) {
	desc, row := benchRow()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Form(desc, row); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAppendFormReuse(b *testing.B) {
	desc, row := benchRow()
	buf := make([]byte, 0, 256)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var err error
		if buf, err = AppendForm(buf[:0], desc, row); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeform(b *testing.B) {
	desc, row := benchRow()
	tup, _ := Form(desc, row)
	dst := make([]types.Datum, len(desc.Attrs))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := Deform(desc, tup, dst); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeformFixedOnly(b *testing.B) {
	desc := NewDesc(Attribute{Type: types.Int4}, Attribute{Type: types.Int8}, Attribute{Type: types.Float8}, Attribute{Type: types.Bool})
	tup, _ := Form(desc, []types.Datum{types.NewInt4(1), types.NewInt8(2), types.NewFloat8(3), types.NewBool(true)})
	dst := make([]types.Datum, 4)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := Deform(desc, tup, dst); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGetAttrLast(b *testing.B) {
	desc, row := benchRow()
	tup, _ := Form(desc, row)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := GetAttr(desc, tup, len(row)-1); err != nil {
			b.Fatal(err)
		}
	}
}
