package btree

import (
	"errors"
	"math"
	"math/rand"
	"slices"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

func TestEmptyIndex(t *testing.T) {
	ix, _ := newIndex(t, int8Desc(), 32)
	if got := collect(t, ix, ScanOptions{}); len(got) != 0 {
		t.Fatalf("empty index returned %v", got)
	}
	if got := collect(t, ix, ScanOptions{Backward: true}); len(got) != 0 {
		t.Fatalf("empty index returned %v", got)
	}
	st := verify(t, ix)
	if st.Levels != 1 || st.LeafItems != 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestKeyValidation(t *testing.T) {
	ix, _ := newIndex(t, NewKeyDesc(Column{Type: types.Int8}, Column{Type: types.Text}), 32)
	if err := ix.Insert(i8(1), tid(1)); !errors.Is(err, ErrKeyType) {
		t.Fatalf("short key: %v", err)
	}
	if err := ix.Insert([]types.Datum{types.NewText("x"), types.NewText("y")}, tid(1)); !errors.Is(err, ErrKeyType) {
		t.Fatalf("wrong type: %v", err)
	}
	// Int4 is accepted for an Int8 column, varchar for text.
	must(t, ix.Insert([]types.Datum{types.NewInt4(7), types.NewVarchar("v")}, tid(1)))
	big := string(make([]byte, MaxItemSize))
	if err := ix.Insert([]types.Datum{types.NewInt8(1), types.NewText(big)}, tid(2)); !errors.Is(err, ErrKeyTooLarge) {
		t.Fatalf("large key: %v", err)
	}
	if err := ix.Insert([]types.Datum{types.NewInt8(7), types.NewText("v")}, tid(1)); !errors.Is(err, ErrDuplicateEntry) {
		t.Fatalf("duplicate entry: %v", err)
	}
	if err := ix.Insert(i8(1)[:1:1], tuple.InvalidTID); err == nil {
		t.Fatal("invalid TID accepted")
	}
	if _, err := ix.Scan(ScanOptions{Lower: &Bound{Key: []types.Datum{types.NewText("x")}}}); !errors.Is(err, ErrKeyType) {
		t.Fatalf("bad bound: %v", err)
	}
	got := collect(t, ix, ScanOptions{})
	if len(got) != 1 || got[0].Key[0].Type() != types.Int8 || got[0].Key[0].Int8() != 7 || got[0].Key[1].Text() != "v" {
		t.Fatalf("got %v", got)
	}
}

// randomDatum returns a random value of type typ (NULL with probability
// 1/8), from a small domain so that duplicates are common.
func randomDatum(rng *rand.Rand, typ types.ID) types.Datum {
	if rng.Intn(8) == 0 {
		return types.NullOf(typ)
	}
	switch typ {
	case types.Bool:
		return types.NewBool(rng.Intn(2) == 0)
	case types.Int4:
		return types.NewInt4(int32(rng.Intn(200) - 100))
	case types.Int8:
		v := []int64{math.MinInt64, math.MaxInt64, 0, -1}
		if rng.Intn(10) == 0 {
			return types.NewInt8(v[rng.Intn(len(v))])
		}
		return types.NewInt8(int64(rng.Intn(200) - 100))
	case types.Float8:
		v := []float64{math.Inf(-1), math.Inf(1), math.NaN(), 0, -0.5, 1e300}
		if rng.Intn(10) == 0 {
			return types.NewFloat8(v[rng.Intn(len(v))])
		}
		return types.NewFloat8(float64(rng.Intn(200)-100) / 4)
	case types.Text:
		return types.NewText(randText(rng, rng.Intn(4)))
	case types.Varchar:
		return types.NewVarchar(randText(rng, rng.Intn(3)))
	case types.Timestamp:
		return types.NewTimestamp(int64(rng.Intn(100)) * 1e6)
	}
	panic("type")
}

var allTypes = []types.ID{types.Bool, types.Int4, types.Int8, types.Float8, types.Text, types.Varchar, types.Timestamp}

// TestOrderingAllTypes inserts random multi-column keys of every type,
// with random ASC/DESC and NULLS FIRST/LAST, and checks full scans in both
// directions against a sorted model, plus random range scans.
func TestOrderingAllTypes(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	n := 3000
	if testing.Short() {
		n = 1000
	}
	for round := 0; round < 8; round++ {
		ncols := 1 + rng.Intn(3)
		var cols []Column
		for range ncols {
			cols = append(cols, Column{Type: allTypes[rng.Intn(len(allTypes))], Desc: rng.Intn(2) == 0, NullsFirst: rng.Intn(2) == 0})
		}
		kd := NewKeyDesc(cols...)
		ix, _ := newIndex(t, kd, 64)
		var model []Entry
		for i := 0; i < n; i++ {
			key := make([]types.Datum, ncols)
			for c := range key {
				key[c] = randomDatum(rng, cols[c].Type)
			}
			tid := tid(rng.Intn(1 << 20))
			if err := ix.Insert(key, tid); err != nil {
				if errors.Is(err, ErrDuplicateEntry) {
					continue
				}
				t.Fatal(err)
			}
			model = append(model, Entry{Key: key, TID: tid})
		}
		sortEntries(kd, model)
		st := verify(t, ix)
		if st.LeafItems != len(model) {
			t.Fatalf("round %d: %d leaf items, model %d", round, st.LeafItems, len(model))
		}
		if err := entriesEqual(kd, collect(t, ix, ScanOptions{}), model); err != nil {
			t.Fatalf("round %d (%+v): forward: %v", round, cols, err)
		}
		rev := slices.Clone(model)
		slices.Reverse(rev)
		if err := entriesEqual(kd, collect(t, ix, ScanOptions{Backward: true}), rev); err != nil {
			t.Fatalf("round %d: backward: %v", round, err)
		}
		for q := 0; q < 60; q++ {
			checkRandomRange(t, rng, ix, model)
		}
	}
}

// boundCmp compares a model key with a bound prefix: -1/0/+1.
func boundCmp(kd *KeyDesc, key []types.Datum, b *Bound) int {
	sub := &KeyDesc{Columns: kd.Columns[:len(b.Key)]}
	return sub.compareDatums(key[:len(b.Key)], b.Key)
}

func checkRandomRange(t *testing.T, rng *rand.Rand, ix *Index, model []Entry) {
	t.Helper()
	kd := ix.kd
	mk := func() *Bound {
		if rng.Intn(5) == 0 || len(model) == 0 {
			return nil
		}
		src := model[rng.Intn(len(model))].Key
		n := 1 + rng.Intn(len(src))
		key := slices.Clone(src[:n])
		if rng.Intn(3) == 0 {
			key[n-1] = randomDatum(rng, kd.Columns[n-1].Type)
		}
		return &Bound{Key: key, Inclusive: rng.Intn(2) == 0}
	}
	opts := ScanOptions{Lower: mk(), Upper: mk(), Backward: rng.Intn(2) == 0}
	if rng.Intn(4) == 0 && opts.Lower != nil {
		// Equality on a prefix.
		opts.Upper = &Bound{Key: opts.Lower.Key, Inclusive: true}
		opts.Lower.Inclusive = true
	}
	var want []Entry
	for _, e := range model {
		if l := opts.Lower; l != nil {
			c := boundCmp(kd, e.Key, l)
			if c < 0 || (c == 0 && !l.Inclusive) {
				continue
			}
		}
		if u := opts.Upper; u != nil {
			c := boundCmp(kd, e.Key, u)
			if c > 0 || (c == 0 && !u.Inclusive) {
				continue
			}
		}
		want = append(want, e)
	}
	if opts.Backward {
		slices.Reverse(want)
	}
	if err := entriesEqual(kd, collect(t, ix, opts), want); err != nil {
		t.Fatalf("range %+v %+v backward=%v: %v", opts.Lower, opts.Upper, opts.Backward, err)
	}
}

// TestManyLevels uses large keys to build a tree with at least 3 levels,
// in random, ascending and descending insertion order.
func TestManyLevels(t *testing.T) {
	for _, order := range []string{"random", "asc", "desc"} {
		t.Run(order, func(t *testing.T) {
			kd := NewKeyDesc(Column{Type: types.Text}, Column{Type: types.Int4})
			ix, _ := newIndex(t, kd, 64)
			rng := rand.New(rand.NewSource(2))
			n := 2500
			perm := rng.Perm(n)
			if order != "random" {
				slices.Sort(perm)
				if order == "desc" {
					slices.Reverse(perm)
				}
			}
			pad := randText(rng, 1200)
			key := func(i int) []types.Datum {
				return []types.Datum{types.NewText(pad[:rng.Intn(1200)] + string(rune('a'+i%26))), types.NewInt4(int32(i))}
			}
			var model []Entry
			for _, i := range perm {
				k := key(i)
				must(t, ix.Insert(k, tid(i)))
				model = append(model, Entry{Key: k, TID: tid(i)})
			}
			st := verify(t, ix)
			if st.Levels < 3 {
				t.Fatalf("only %d levels: %+v", st.Levels, st)
			}
			t.Logf("%s: %+v", order, st)
			sortEntries(kd, model)
			if err := entriesEqual(kd, collect(t, ix, ScanOptions{}), model); err != nil {
				t.Fatal(err)
			}
			rev := slices.Clone(model)
			slices.Reverse(rev)
			if err := entriesEqual(kd, collect(t, ix, ScanOptions{Backward: true}), rev); err != nil {
				t.Fatal(err)
			}
			// Point lookups.
			for q := 0; q < 200; q++ {
				e := model[rng.Intn(len(model))]
				b := &Bound{Key: e.Key, Inclusive: true}
				got := collect(t, ix, ScanOptions{Lower: b, Upper: b})
				if len(got) != 1 || got[0].TID != e.TID {
					t.Fatalf("lookup %v: %v", e.Key[1], got)
				}
			}
			for q := 0; q < 50; q++ {
				checkRandomRange(t, rng, ix, model)
			}
		})
	}
}

// TestDuplicates inserts many entries with few distinct keys, so that runs
// of equal keys span several pages, and checks equality scans.
func TestDuplicates(t *testing.T) {
	kd := NewKeyDesc(Column{Type: types.Text})
	ix, _ := newIndex(t, kd, 64)
	rng := rand.New(rand.NewSource(3))
	keys := []string{"", "a", "b", randText(rng, 300), randText(rng, 300)}
	count := map[string]int{}
	n := 6000
	if testing.Short() {
		n = 3000
	}
	for i := 0; i < n; i++ {
		k := keys[rng.Intn(len(keys))]
		must(t, ix.Insert([]types.Datum{types.NewText(k)}, tid(i)))
		count[k]++
	}
	verify(t, ix)
	for _, k := range keys {
		for _, back := range []bool{false, true} {
			b := &Bound{Key: []types.Datum{types.NewText(k)}, Inclusive: true}
			got := collect(t, ix, ScanOptions{Lower: b, Upper: b, Backward: back})
			if len(got) != count[k] {
				t.Fatalf("key %.10q: %d entries, want %d", k, len(got), count[k])
			}
			for i := 1; i < len(got); i++ {
				c := got[i-1].TID.Compare(got[i].TID)
				if (c >= 0) != back || c == 0 {
					t.Fatalf("key %.10q: TIDs not in order", k)
				}
			}
		}
	}
}
