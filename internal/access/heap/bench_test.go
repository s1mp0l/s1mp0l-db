package heap

import (
	"fmt"
	"io"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

func BenchmarkInsert(b *testing.B) {
	e := setup(b, 64)
	vals := row(0, "")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		vals[0] = types.NewInt8(int64(i))
		vals[1] = types.NewText("benchmark-row-payload")
		if _, err := e.r.Insert(vals, 1, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInsertParallel(b *testing.B) {
	e := setup(b, 64)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		vals := row(0, "benchmark-row-payload")
		for pb.Next() {
			if _, err := e.r.Insert(vals, 1, 0); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkScan(b *testing.B) {
	for _, nbuf := range []int{64, 4096} {
		b.Run(fmt.Sprintf("buffers=%d", nbuf), func(b *testing.B) {
			const rows = 100_000
			e := setup(b, nbuf)
			for i := 0; i < rows; i++ {
				if _, err := e.r.Insert(row(int64(i), "benchmark-row-payload"), 1, 0); err != nil {
					b.Fatal(err)
				}
			}
			vals := make([]types.Datum, 2)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s, err := e.r.Scan(SeeAll)
				if err != nil {
					b.Fatal(err)
				}
				n := 0
				for {
					_, tup, err := s.Next()
					if err == io.EOF {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
					if err := s.Deform(tup, vals); err != nil {
						b.Fatal(err)
					}
					n++
				}
				if n != rows {
					b.Fatalf("scanned %d rows", n)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*rows), "ns/row")
		})
	}
}
