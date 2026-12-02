package page

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

func newPage(t testing.TB, special int) Page {
	t.Helper()
	p := make(Page, Size)
	Init(p, special, 7)
	return p
}

func fill(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

func TestInit(t *testing.T) {
	tests := []struct {
		special     int
		wantSpecial int
	}{
		{0, Size},
		{1, Size - 8},
		{8, Size - 8},
		{17, Size - 24},
		{Size - 24, 24},
	}
	for _, tt := range tests {
		p := make(Page, Size)
		for i := range p {
			p[i] = 0xAB
		}
		Init(p, tt.special, 42)
		if p.Lower() != HeaderSize || p.Upper() != tt.wantSpecial || p.SpecialOffset() != tt.wantSpecial {
			t.Errorf("special=%d: lower=%d upper=%d special=%d", tt.special, p.Lower(), p.Upper(), p.SpecialOffset())
		}
		if len(p.Special()) != Size-tt.wantSpecial {
			t.Errorf("special=%d: len(Special())=%d", tt.special, len(p.Special()))
		}
		if p.Version() != LayoutVersion || p.Kind() != 42 || p.Flags() != 0 || p.LSN() != 0 || p.MaxOffset() != 0 {
			t.Errorf("special=%d: bad header fields", tt.special)
		}
		if err := p.Verify(); err != nil {
			t.Errorf("special=%d: Verify: %v", tt.special, err)
		}
		if got, want := p.ExactFreeSpace(), tt.wantSpecial-HeaderSize; got != want {
			t.Errorf("special=%d: ExactFreeSpace=%d want %d", tt.special, got, want)
		}
		if p.IsNew() {
			t.Errorf("initialized page reported as new")
		}
		for _, b := range p.Special() {
			if b != 0 {
				t.Fatalf("special space not zeroed")
			}
		}
	}
}

func TestInitPanics(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    func()
	}{
		{"short", func() { Init(make(Page, 100), 0, 0) }},
		{"negative special", func() { Init(make(Page, Size), -1, 0) }},
		{"huge special", func() { Init(make(Page, Size), Size, 0) }},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", tc.name)
				}
			}()
			tc.f()
		}()
	}
}

func TestHeaderAccessors(t *testing.T) {
	p := newPage(t, 16)
	p.SetLSN(0x0102030405060708)
	if p.LSN() != 0x0102030405060708 || p[0] != 0x08 {
		t.Fatalf("LSN not little-endian: %x", p[:8])
	}
	p.SetFlags(FlagAllVisible | FlagPageFull)
	if !p.HasFlag(FlagAllVisible) || p.HasFlag(FlagHasFreeLines) || !p.HasFlag(FlagAllVisible|FlagPageFull) {
		t.Fatal("HasFlag")
	}
	p.SetKind(9)
	if p.Kind() != 9 {
		t.Fatal("Kind")
	}
	copy(p.Special(), "abc")
	if string(p[Size-16:Size-13]) != "abc" {
		t.Fatal("Special does not alias page")
	}
}

func TestIsNew(t *testing.T) {
	p := make(Page, Size)
	if !p.IsNew() {
		t.Fatal("zero page not new")
	}
	if err := p.Verify(); err != nil {
		t.Fatal(err)
	}
	if !p.VerifyChecksum(5) {
		t.Fatal("zero page checksum")
	}
	p[Size-1] = 1
	if p.IsNew() {
		t.Fatal("non-zero page new")
	}
	if p.VerifyHeader() == nil {
		t.Fatal("page with zero header but garbage content verified")
	}
	if p.VerifyChecksum(5) {
		t.Fatal("page with zero header but garbage content passed checksum")
	}
}

func TestItemIDEncoding(t *testing.T) {
	for _, id := range []ItemID{
		{}, {Offset: 0x7FFF, Len: 0x7FFF, Flags: LPDead}, {Offset: 8184, Len: 3, Flags: LPNormal},
		{Offset: 5, Flags: LPRedirect},
	} {
		if got := decodeItemID(id.encode()); got != id {
			t.Errorf("roundtrip %+v -> %+v", id, got)
		}
	}
	// PG layout: lp_off bits 0..14, lp_flags 15..16, lp_len 17..31.
	if v := (ItemID{Offset: 1, Len: 1, Flags: LPNormal}).encode(); v != 1|1<<15|1<<17 {
		t.Fatalf("encoding %#x", v)
	}
}

func TestAddItem(t *testing.T) {
	p := newPage(t, 0)
	items := [][]byte{fill(1, 1), fill(8, 2), fill(13, 3), fill(100, 4)}
	upper := Size
	for i, it := range items {
		free := p.FreeSpace()
		off, err := p.AddItem(it)
		if err != nil {
			t.Fatal(err)
		}
		if off != OffsetNumber(i+1) {
			t.Fatalf("off=%d want %d", off, i+1)
		}
		upper -= align(len(it))
		id := p.ItemID(off)
		if int(id.Offset) != upper || int(id.Len) != len(it) || !id.IsNormal() || !id.IsUsed() || id.IsDead() {
			t.Fatalf("item %d: %+v", off, id)
		}
		if id.Offset%MaxAlign != 0 {
			t.Fatal("misaligned item")
		}
		if got := free - p.FreeSpace(); got != align(len(it))+ItemIDSize {
			t.Fatalf("free space decreased by %d", got)
		}
	}
	if p.MaxOffset() != 4 || p.Lower() != HeaderSize+4*ItemIDSize {
		t.Fatal("lower")
	}
	for i, it := range items {
		if !bytes.Equal(p.Item(OffsetNumber(i+1)), it) {
			t.Fatalf("item %d mismatch", i+1)
		}
	}
	// Item aliases the page; capacity is clipped.
	b := p.Item(2)
	b[0] = 99
	if p.Item(2)[0] != 99 || cap(b) != len(b) {
		t.Fatal("Item does not alias page or capacity not clipped")
	}
	if err := p.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestAddItemErrors(t *testing.T) {
	p := newPage(t, 0)
	if _, err := p.AddItem(nil); !errors.Is(err, ErrEmptyItem) {
		t.Fatalf("empty: %v", err)
	}
	if _, err := p.AddItem(make([]byte, MaxItemSize+1)); !errors.Is(err, ErrItemTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	if off, err := p.AddItem(make([]byte, MaxItemSize)); err != nil || off != 1 {
		t.Fatalf("max item: %d %v", off, err)
	}
	if p.FreeSpace() != 0 {
		t.Fatalf("free space after max item: %d", p.FreeSpace())
	}
	if _, err := p.AddItem([]byte{1}); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("full: %v", err)
	}

	// Page with special space: a MaxItemSize item no longer fits.
	p = newPage(t, 16)
	if _, err := p.AddItem(make([]byte, MaxItemSize)); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("special: %v", err)
	}
	// Failed adds must not modify the page.
	before := bytes.Clone(p)
	_, _ = p.AddItem(make([]byte, MaxItemSize))
	if !bytes.Equal(before, p) {
		t.Fatal("failed AddItem modified page")
	}
}

func TestFillPage(t *testing.T) {
	for _, n := range []int{1, 8, 9, 64, 1000} {
		p := newPage(t, 0)
		count := 0
		for {
			fs := p.FreeSpace()
			_, err := p.AddItem(fill(n, byte(count)))
			if errors.Is(err, ErrNoSpace) {
				if fs >= align(n) {
					t.Fatalf("n=%d: ErrNoSpace with FreeSpace=%d", n, fs)
				}
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			count++
		}
		if want := (Size - HeaderSize) / (align(n) + ItemIDSize); count != want {
			t.Errorf("n=%d: %d items, want %d", n, count, want)
		}
		if err := p.Verify(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLinePointerStates(t *testing.T) {
	p := newPage(t, 0)
	for i := 0; i < 4; i++ {
		if _, err := p.AddItem(fill(10, byte(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	p.MarkDead(1)
	if id := p.ItemID(1); !id.IsDead() || !id.HasStorage() || !bytes.Equal(p.Item(1), fill(10, 1)) {
		t.Fatalf("MarkDead: %+v", id)
	}
	p.SetDead(2)
	if id := p.ItemID(2); !id.IsDead() || id.HasStorage() || p.Item(2) != nil {
		t.Fatalf("SetDead: %+v", id)
	}
	p.SetRedirect(3, 4)
	if id := p.ItemID(3); !id.IsRedirect() || id.RedirectTarget() != 4 || p.Item(3) != nil {
		t.Fatalf("SetRedirect: %+v", id)
	}
	if p.HasFlag(FlagHasFreeLines) {
		t.Fatal("free lines flag set early")
	}
	p.MarkUnused(4)
	if id := p.ItemID(4); id.IsUsed() || p.Item(4) != nil || !p.HasFlag(FlagHasFreeLines) {
		t.Fatalf("MarkUnused: %+v", id)
	}
	if err := p.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestOutOfRangePanics(t *testing.T) {
	p := newPage(t, 0)
	_, _ = p.AddItem([]byte{1})
	for _, off := range []OffsetNumber{0, 2, 1000} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("ItemID(%d) did not panic", off)
				}
			}()
			p.ItemID(off)
		}()
	}
	defer func() {
		if recover() == nil {
			t.Error("SetItemID with oversize field did not panic")
		}
	}()
	p.SetItemID(1, ItemID{Offset: 1 << 15})
}

func TestReuseUnused(t *testing.T) {
	p := newPage(t, 0)
	for i := 0; i < 5; i++ {
		_, _ = p.AddItem(fill(16, byte(i)))
	}
	p.MarkUnused(2)
	p.MarkUnused(4)
	off, err := p.AddItem(fill(16, 0xEE))
	if err != nil || off != 2 {
		t.Fatalf("reuse: off=%d err=%v", off, err)
	}
	off, _ = p.AddItem(fill(16, 0xEF))
	if off != 4 {
		t.Fatalf("reuse second: off=%d", off)
	}
	if !p.HasFlag(FlagHasFreeLines) {
		t.Fatal("hint cleared too early (it is only cleared on a failed scan)")
	}
	off, _ = p.AddItem(fill(16, 0xF0))
	if off != 6 || p.HasFlag(FlagHasFreeLines) {
		t.Fatalf("append after scan: off=%d flags=%v", off, p.Flags())
	}
	// Without the hint, unused slots are not reused.
	p.MarkUnused(1)
	p.SetFlags(p.Flags() &^ FlagHasFreeLines)
	off, _ = p.AddItem(fill(16, 1))
	if off != 7 {
		t.Fatalf("off=%d want 7", off)
	}
}

func TestAddItemAt(t *testing.T) {
	setup := func() Page {
		p := newPage(t, 0)
		for i := 0; i < 3; i++ {
			_, _ = p.AddItem(fill(10, byte(i+1)))
		}
		p.MarkUnused(2)
		return p
	}
	tests := []struct {
		name      string
		off       OffsetNumber
		overwrite bool
		item      []byte
		wantErr   error
	}{
		{"append", 4, false, fill(5, 9), nil},
		{"unused slot", 2, false, fill(5, 9), nil},
		{"unused slot overwrite", 2, true, fill(5, 9), nil},
		{"used no overwrite", 1, false, fill(5, 9), ErrSlotInUse},
		{"used overwrite", 3, true, fill(5, 9), nil},
		{"zero offset", 0, false, fill(5, 9), ErrInvalidOffset},
		{"gap", 5, false, fill(5, 9), ErrInvalidOffset},
		{"empty", 4, false, nil, ErrEmptyItem},
		{"too large", 4, false, make([]byte, MaxItemSize+1), ErrItemTooLarge},
		{"no space", 4, false, make([]byte, MaxItemSize), ErrNoSpace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := setup()
			before := bytes.Clone(p)
			err := p.AddItemAt(tt.item, tt.off, tt.overwrite)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err=%v want %v", err, tt.wantErr)
			}
			if err != nil {
				if !bytes.Equal(before, p) {
					t.Fatal("failed AddItemAt modified page")
				}
				return
			}
			if !bytes.Equal(p.Item(tt.off), tt.item) {
				t.Fatal("item mismatch")
			}
			if err := p.Verify(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestRedoDeterminism checks that replaying placements with AddItemAt
// reproduces a byte-identical page.
func TestRedoDeterminism(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	orig := newPage(t, 16)
	replay := newPage(t, 16)
	for i := 0; i < 200; i++ {
		if orig.MaxOffset() > 0 && rng.Intn(3) == 0 {
			off := OffsetNumber(rng.Intn(int(orig.MaxOffset())) + 1)
			orig.MarkUnused(off)
			replay.MarkUnused(off)
			continue
		}
		item := fill(rng.Intn(60)+1, byte(i))
		off, err := orig.AddItem(item)
		if err != nil {
			break
		}
		if err := replay.AddItemAt(item, off, false); err != nil {
			t.Fatal(err)
		}
		if i%50 == 0 {
			_ = orig.RepairFragmentation()
			_ = replay.RepairFragmentation()
		}
	}
	if !bytes.Equal(orig, replay) {
		t.Fatal("replayed page differs")
	}
}

func TestRepairFragmentation(t *testing.T) {
	p := newPage(t, 32)
	var items [][]byte
	for i := 0; i < 10; i++ {
		it := fill(i*7+3, byte(i+1))
		items = append(items, it)
		_, _ = p.AddItem(it)
	}
	p.MarkUnused(2)
	p.SetDead(4)
	p.MarkDead(5) // keeps storage
	p.SetRedirect(6, 7)
	p.MarkUnused(10)
	_ = p.AddItemAt(fill(20, 0xAA), 8, true) // orphans old storage of 8
	items[7] = fill(20, 0xAA)
	freeBefore := p.ExactFreeSpace()
	if err := p.RepairFragmentation(); err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, o := range []int{1, 3, 5, 7, 8, 9} {
		want += align(len(items[o-1]))
		if !bytes.Equal(p.Item(OffsetNumber(o)), items[o-1]) {
			t.Fatalf("item %d changed", o)
		}
	}
	if p.Upper() != p.SpecialOffset()-want {
		t.Fatalf("upper=%d want %d", p.Upper(), p.SpecialOffset()-want)
	}
	if p.ExactFreeSpace() <= freeBefore {
		t.Fatal("no space reclaimed")
	}
	if p.MaxOffset() != 10 {
		t.Fatal("line pointers truncated")
	}
	if !p.HasFlag(FlagHasFreeLines) {
		t.Fatal("FlagHasFreeLines not set")
	}
	if !p.ItemID(5).IsDead() || !p.ItemID(6).IsRedirect() || p.ItemID(6).RedirectTarget() != 7 {
		t.Fatal("line pointer states changed")
	}
	for _, b := range p[p.Lower():p.Upper()] {
		if b != 0 {
			t.Fatal("free space not zeroed")
		}
	}
	if err := p.Verify(); err != nil {
		t.Fatal(err)
	}
	// Idempotent.
	snap := bytes.Clone(p)
	_ = p.RepairFragmentation()
	if !bytes.Equal(snap, p) {
		t.Fatal("repair not idempotent")
	}
	// Flag is cleared when no unused slots remain.
	_ = p.AddItemAt([]byte{1}, 2, false)
	_ = p.AddItemAt([]byte{1}, 10, false)
	_ = p.RepairFragmentation()
	if p.HasFlag(FlagHasFreeLines) {
		t.Fatal("FlagHasFreeLines not cleared")
	}
}

func TestRepairFragmentationCorrupt(t *testing.T) {
	p := newPage(t, 0)
	_, _ = p.AddItem(fill(16, 1))
	_, _ = p.AddItem(fill(16, 2))
	id := p.ItemID(2)
	id.Offset += 8 // overlaps item 1
	p.SetItemID(2, id)
	before := bytes.Clone(p)
	if err := p.RepairFragmentation(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("overlap: %v", err)
	}
	if !bytes.Equal(before, p) {
		t.Fatal("page modified on error")
	}
	p.SetItemID(2, ItemID{Offset: Size - 8, Len: 16, Flags: LPNormal})
	if err := p.RepairFragmentation(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("out of bounds: %v", err)
	}
	if err := make(Page, Size).RepairFragmentation(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("new page: %v", err)
	}
}

// TestRandomized runs random operation sequences against a model.
func TestRandomized(t *testing.T) {
	seeds := 50
	if testing.Short() {
		seeds = 5
	}
	for seed := 0; seed < seeds; seed++ {
		rng := rand.New(rand.NewSource(int64(seed)))
		p := newPage(t, rng.Intn(3)*16)
		model := map[OffsetNumber][]byte{}
		dead := map[OffsetNumber][]byte{}
		check := func(step int) {
			t.Helper()
			if err := p.Verify(); err != nil {
				t.Fatalf("seed %d step %d: %v", seed, step, err)
			}
			for o := FirstOffsetNumber; o <= p.MaxOffset(); o++ {
				id := p.ItemID(o)
				if want, ok := model[o]; ok {
					if !id.IsNormal() || !bytes.Equal(p.Item(o), want) {
						t.Fatalf("seed %d step %d: item %d mismatch", seed, step, o)
					}
				} else if want, ok := dead[o]; ok {
					if !id.IsDead() || !bytes.Equal(p.Item(o), want) {
						t.Fatalf("seed %d step %d: dead item %d mismatch", seed, step, o)
					}
				} else if id.IsUsed() {
					t.Fatalf("seed %d step %d: item %d unexpectedly used", seed, step, o)
				}
			}
			// Live storage must never overlap.
			used := make([]bool, Size)
			for o := FirstOffsetNumber; o <= p.MaxOffset(); o++ {
				id := p.ItemID(o)
				if !id.HasStorage() {
					continue
				}
				for i := int(id.Offset); i < int(id.Offset)+int(id.Len); i++ {
					if used[i] {
						t.Fatalf("seed %d step %d: overlapping storage", seed, step)
					}
					used[i] = true
				}
			}
		}
		pick := func() (OffsetNumber, bool) {
			if p.MaxOffset() == 0 {
				return 0, false
			}
			return OffsetNumber(rng.Intn(int(p.MaxOffset())) + 1), true
		}
		for step := 0; step < 2000; step++ {
			switch r := rng.Intn(100); {
			case r < 45:
				n := rng.Intn(300) + 1
				if rng.Intn(20) == 0 {
					n = rng.Intn(MaxItemSize) + 1
				}
				it := make([]byte, n)
				rng.Read(it)
				fs := p.FreeSpace()
				off, err := p.AddItem(it)
				if errors.Is(err, ErrNoSpace) {
					if fs >= align(n) {
						t.Fatalf("seed %d: ErrNoSpace with FreeSpace %d for %d", seed, fs, n)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := model[off]; ok {
					t.Fatalf("seed %d: AddItem reused live offset %d", seed, off)
				}
				if _, ok := dead[off]; ok {
					t.Fatalf("seed %d: AddItem reused dead offset %d", seed, off)
				}
				model[off] = it
			case r < 60:
				if off, ok := pick(); ok {
					p.MarkUnused(off)
					delete(model, off)
					delete(dead, off)
				}
			case r < 68:
				if off, ok := pick(); ok {
					if it, live := model[off]; live {
						p.MarkDead(off)
						delete(model, off)
						dead[off] = it
					}
				}
			case r < 75:
				if off, ok := pick(); ok {
					if _, live := model[off]; live {
						p.SetDead(off)
						delete(model, off)
						dead[off] = nil
					}
				}
			case r < 85:
				off, ok := pick()
				if !ok || rng.Intn(4) == 0 {
					off = p.MaxOffset() + 1
				}
				it := make([]byte, rng.Intn(200)+1)
				rng.Read(it)
				_, live := model[off]
				_, isDead := dead[off]
				err := p.AddItemAt(it, off, true)
				if errors.Is(err, ErrNoSpace) {
					continue
				}
				if err != nil {
					t.Fatalf("seed %d: AddItemAt(%d): %v (live=%v dead=%v)", seed, off, err, live, isDead)
				}
				delete(dead, off)
				model[off] = it
			default:
				if err := p.RepairFragmentation(); err != nil {
					t.Fatal(err)
				}
				hasFree := false
				for o := FirstOffsetNumber; o <= p.MaxOffset(); o++ {
					if !p.ItemID(o).IsUsed() {
						hasFree = true
					}
				}
				if hasFree != p.HasFlag(FlagHasFreeLines) {
					t.Fatalf("seed %d: FlagHasFreeLines=%v want %v", seed, !hasFree, hasFree)
				}
				// After repair storage is contiguous: upper equals the sum
				// of aligned item sizes below special.
				sum := 0
				for o := FirstOffsetNumber; o <= p.MaxOffset(); o++ {
					if id := p.ItemID(o); id.HasStorage() {
						sum += align(int(id.Len))
					}
				}
				if p.Upper() != p.SpecialOffset()-sum {
					t.Fatalf("seed %d: not compact", seed)
				}
			}
			if step%10 == 0 {
				check(step)
			}
		}
		check(-1)
	}
}

func TestNoAllocs(t *testing.T) {
	p := newPage(t, 0)
	item := fill(40, 1)
	allocs := testing.AllocsPerRun(100, func() {
		Init(p, 0, 0)
		for i := 0; i < 50; i++ {
			_, _ = p.AddItem(item)
		}
		p.MarkUnused(3)
		_ = p.AddItemAt(item, 3, false)
		_ = p.Item(5)
		_ = p.RepairFragmentation()
		p.SetChecksum(1)
		_ = p.VerifyChecksum(1)
		_ = p.VerifyHeader()
		_ = p.Verify()
	})
	if allocs != 0 {
		t.Fatalf("%v allocations", allocs)
	}
}

func BenchmarkAddItem(b *testing.B) {
	p := newPage(b, 0)
	item := fill(100, 1)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := p.AddItem(item); err != nil {
			Init(p, 0, 0)
		}
	}
}

func BenchmarkRepairFragmentation(b *testing.B) {
	p := newPage(b, 0)
	for i := 0; ; i++ {
		if _, err := p.AddItem(fill(50, byte(i))); err != nil {
			break
		}
	}
	for o := FirstOffsetNumber; o <= p.MaxOffset(); o += 2 {
		p.MarkUnused(o)
	}
	snap := bytes.Clone(p)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		copy(p, snap)
		_ = p.RepairFragmentation()
	}
}
