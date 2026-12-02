package page

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

func samplePage(t testing.TB, seed int64) Page {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	p := newPage(t, 16)
	p.SetLSN(LSN(rng.Uint64()))
	for {
		it := make([]byte, rng.Intn(200)+1)
		rng.Read(it)
		if _, err := p.AddItem(it); err != nil {
			break
		}
	}
	rng.Read(p.Special())
	return p
}

func TestChecksumRoundTrip(t *testing.T) {
	p := samplePage(t, 1)
	for _, blk := range []BlockNumber{0, 1, 12345, InvalidBlockNumber - 1} {
		p.SetChecksum(blk)
		if !p.VerifyChecksum(blk) {
			t.Fatalf("blk %d: verify failed", blk)
		}
		if p.Checksum() != p.ComputeChecksum(blk) {
			t.Fatal("ComputeChecksum mismatch")
		}
	}
	// The checksum field itself is excluded: recomputation is stable.
	c := p.ComputeChecksum(3)
	p.SetChecksum(3)
	if p.ComputeChecksum(3) != c {
		t.Fatal("checksum depends on checksum field")
	}
}

func TestChecksumDetectsBitFlips(t *testing.T) {
	p := samplePage(t, 2)
	const blk = 77
	p.SetChecksum(blk)
	for bit := 0; bit < Size*8; bit++ {
		p[bit/8] ^= 1 << (bit % 8)
		if p.VerifyChecksum(blk) {
			t.Fatalf("flip of bit %d not detected", bit)
		}
		p[bit/8] ^= 1 << (bit % 8)
	}
	if !p.VerifyChecksum(blk) {
		t.Fatal("page not restored")
	}
}

func TestChecksumWrongBlock(t *testing.T) {
	p := samplePage(t, 3)
	for blk := BlockNumber(0); blk < 1000; blk++ {
		p.SetChecksum(blk)
		for _, other := range []BlockNumber{blk + 1, blk ^ 1, blk + 1<<16, InvalidBlockNumber} {
			if other != blk && p.VerifyChecksum(other) {
				t.Fatalf("page for block %d verified as block %d", blk, other)
			}
		}
	}
}

func TestChecksumTornPage(t *testing.T) {
	const blk = 9
	oldP := samplePage(t, 4)
	oldP.SetChecksum(blk)
	newP := Page(bytes.Clone(oldP))
	// Modify the page as a later write would: new items, new LSN.
	newP.SetLSN(newP.LSN() + 100)
	newP.MarkUnused(1)
	_ = newP.RepairFragmentation()
	_, _ = newP.AddItem(fill(64, 0x5A))
	newP.SetChecksum(blk)

	// Torn writes at every 512-byte sector boundary, both directions.
	for cut := 512; cut < Size; cut += 512 {
		torn := make(Page, Size)
		copy(torn[:cut], newP[:cut])
		copy(torn[cut:], oldP[cut:])
		if !bytes.Equal(torn, newP) && !bytes.Equal(torn, oldP) && torn.VerifyChecksum(blk) {
			t.Fatalf("torn page (new head, cut %d) verified", cut)
		}
		copy(torn[:cut], oldP[:cut])
		copy(torn[cut:], newP[cut:])
		if !bytes.Equal(torn, newP) && !bytes.Equal(torn, oldP) && torn.VerifyChecksum(blk) {
			t.Fatalf("torn page (old head, cut %d) verified", cut)
		}
	}
	// Half-written page over zeros (torn extension).
	torn := make(Page, Size)
	copy(torn[:Size/2], newP[:Size/2])
	if torn.VerifyChecksum(blk) {
		t.Fatal("half-written page verified")
	}
}

func TestChecksumWrongLength(t *testing.T) {
	if make(Page, Size-1).VerifyChecksum(0) || Page(nil).VerifyChecksum(0) {
		t.Fatal("short page verified")
	}
}

func TestVerifyHeader(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(p Page)
		wantErr bool
	}{
		{"valid", func(p Page) {}, false},
		{"valid flags", func(p Page) { p.SetFlags(FlagAllVisible | FlagPageFull | FlagHasFreeLines) }, false},
		{"bad version", func(p Page) { p.setU16(offVersion, 2) }, true},
		{"zero version", func(p Page) { p.setU16(offVersion, 0) }, true},
		{"unknown flag", func(p Page) { p.setU16(offFlags, 1<<10) }, true},
		{"lower below header", func(p Page) { p.setU16(offLower, 20) }, true},
		{"lower misaligned", func(p Page) { p.setU16(offLower, uint16(p.Lower()+2)) }, true},
		{"lower above upper", func(p Page) { p.setU16(offLower, uint16(p.Upper()+4)) }, true},
		{"upper above special", func(p Page) { p.setU16(offUpper, uint16(p.SpecialOffset()+8)) }, true},
		{"upper misaligned", func(p Page) { p.setU16(offUpper, uint16(p.Upper()-4)) }, true},
		{"special beyond size", func(p Page) { p.setU16(offSpecial, Size+8) }, true},
		{"special misaligned", func(p Page) { p.setU16(offSpecial, Size-4) }, true},
		{"all ones header", func(p Page) {
			for i := 0; i < HeaderSize; i++ {
				p[i] = 0xFF
			}
		}, true},
		{"zero header", func(p Page) { clear(p[:HeaderSize]) }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := samplePage(t, 5)
			tt.mutate(p)
			err := p.VerifyHeader()
			if tt.wantErr != (err != nil) {
				t.Fatalf("err=%v wantErr=%v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrCorrupt) {
				t.Fatalf("error %v does not wrap ErrCorrupt", err)
			}
		})
	}
	if err := Page(make([]byte, 100)).VerifyHeader(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("short page: %v", err)
	}
}

func TestVerifyItems(t *testing.T) {
	tests := []struct {
		name string
		id   ItemID
	}{
		{"unused with storage", ItemID{Offset: 8000, Len: 0}},
		{"normal without storage", ItemID{Flags: LPNormal}},
		{"item past special", ItemID{Offset: Size - 16, Len: 32, Flags: LPNormal}},
		{"item below upper", ItemID{Offset: 32, Len: 8, Flags: LPNormal}},
		{"item misaligned", ItemID{Offset: Size - 30, Len: 4, Flags: LPDead}},
		{"redirect to nowhere", ItemID{Offset: 500, Flags: LPRedirect}},
		{"redirect zero", ItemID{Flags: LPRedirect}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := samplePage(t, 6)
			if err := p.Verify(); err != nil {
				t.Fatal(err)
			}
			p.SetItemID(1, tt.id)
			if err := p.Verify(); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Verify: %v", err)
			}
		})
	}
}

// TestVerifyNeverPanics feeds random garbage to the verification functions.
func TestVerifyNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	p := make(Page, Size)
	for i := 0; i < 2000; i++ {
		if i%2 == 0 {
			rng.Read(p)
		} else {
			// Plausible header with garbage line pointers.
			copy(p, samplePage(t, int64(i)))
			rng.Read(p[HeaderSize : HeaderSize+rng.Intn(200)])
		}
		_ = p.VerifyHeader()
		_ = p.VerifyChecksum(BlockNumber(i))
		if p.Verify() == nil {
			// A page that passes Verify must be safe to read and repair.
			for o := FirstOffsetNumber; o <= p.MaxOffset(); o++ {
				_ = p.Item(o)
			}
			_ = p.RepairFragmentation()
		}
	}
}

func FuzzVerify(f *testing.F) {
	f.Add([]byte(samplePage(f, 1)))
	f.Add(make([]byte, Size))
	f.Fuzz(func(t *testing.T, data []byte) {
		p := make(Page, Size)
		copy(p, data)
		_ = p.VerifyChecksum(1)
		if p.Verify() == nil && !p.IsNew() {
			for o := FirstOffsetNumber; o <= p.MaxOffset(); o++ {
				_ = p.Item(o)
			}
			_ = p.RepairFragmentation()
		}
	})
}

func BenchmarkSetChecksum(b *testing.B) {
	p := samplePage(b, 1)
	b.SetBytes(Size)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		p.SetChecksum(BlockNumber(i))
	}
}

func BenchmarkVerifyChecksum(b *testing.B) {
	p := samplePage(b, 1)
	p.SetChecksum(1)
	b.SetBytes(Size)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if !p.VerifyChecksum(1) {
			b.Fatal("verify failed")
		}
	}
}
