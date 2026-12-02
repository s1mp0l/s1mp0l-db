package exec

import (
	"io"
	"sort"

	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// ---------------------------------------------------------------------------
// Sort

type sortOp struct {
	in   Operator
	keys []plan.SortKey
	rows []Row
	i    int
}

func (o *sortOp) Open(ec *Context) error {
	rows, err := drain(ec, o.in)
	if err != nil {
		return err
	}
	var cmpErr error
	sort.SliceStable(rows, func(i, j int) bool {
		c, err := compareRows(rows[i], rows[j], o.keys)
		if err != nil && cmpErr == nil {
			cmpErr = err
		}
		return c < 0
	})
	o.rows, o.i = rows, 0
	return cmpErr
}

// compareRows orders two rows by keys (NULLs per NullsFirst).
func compareRows(a, b Row, keys []plan.SortKey) (int, error) {
	for _, k := range keys {
		x, y := a[k.Col], b[k.Col]
		var c int
		switch {
		case x.IsNull() && y.IsNull():
			c = 0
		case x.IsNull():
			c = 1
			if k.NullsFirst {
				c = -1
			}
		case y.IsNull():
			c = -1
			if k.NullsFirst {
				c = 1
			}
		default:
			var err error
			if c, err = types.Compare(x, y); err != nil {
				return 0, err
			}
			if k.Desc {
				c = -c
			}
		}
		if c != 0 {
			return c, nil
		}
	}
	return 0, nil
}

func (o *sortOp) Next() (Row, error) {
	if o.i >= len(o.rows) {
		return nil, io.EOF
	}
	o.i++
	return o.rows[o.i-1], nil
}

func (o *sortOp) Close() error { o.rows = nil; return nil }

// ---------------------------------------------------------------------------
// Distinct (hash-based, keeps the first row of each group, so it
// preserves the input order)

// rowSet is a hash set of rows (or of some of their columns).
type rowSet struct {
	cols    []int // nil: all columns
	buckets map[uint64][]Row
}

func newRowSet(cols []int) *rowSet { return &rowSet{cols: cols, buckets: map[uint64][]Row{}} }

func (s *rowSet) key(r Row) Row {
	if s.cols == nil {
		return r
	}
	k := make(Row, len(s.cols))
	for i, c := range s.cols {
		k[i] = r[c]
	}
	return k
}

func hashRow(r Row) uint64 {
	h := uint64(14695981039346656037)
	for _, d := range r {
		h ^= types.Hash(d)
		h *= 1099511628211
	}
	return h
}

func equalRows(a, b Row) bool {
	for i := range a {
		c, err := types.Compare(a[i], b[i])
		if err != nil || c != 0 {
			return false
		}
	}
	return true
}

// find returns the index of r's group in its bucket, or -1, plus its hash.
func (s *rowSet) find(r Row) (uint64, Row, int) {
	k := s.key(r)
	h := hashRow(k)
	for i, x := range s.buckets[h] {
		if equalRows(x, k) {
			return h, k, i
		}
	}
	return h, k, -1
}

// add inserts r and reports whether it was new.
func (s *rowSet) add(r Row) bool {
	h, k, i := s.find(r)
	if i >= 0 {
		return false
	}
	s.buckets[h] = append(s.buckets[h], append(Row(nil), k...))
	return true
}

type distinctOp struct {
	in  Operator
	on  []int
	set *rowSet
}

func (o *distinctOp) Open(ec *Context) error {
	o.set = newRowSet(o.on)
	return o.in.Open(ec)
}

func (o *distinctOp) Next() (Row, error) {
	for {
		r, err := o.in.Next()
		if err != nil {
			return nil, err
		}
		if o.set.add(r) {
			return r, nil
		}
	}
}

func (o *distinctOp) Close() error { o.set = nil; return o.in.Close() }

// ---------------------------------------------------------------------------
// UNION / INTERSECT / EXCEPT

type setOpOp struct {
	n           *plan.SetOp
	left, right Operator
	out         []Row
	i           int
}

func (o *setOpOp) Open(ec *Context) error {
	l, err := drain(ec, o.left)
	if err != nil {
		return err
	}
	r, err := drain(ec, o.right)
	if err != nil {
		return err
	}
	o.out, o.i = nil, 0
	switch o.n.Op {
	case plan.Union:
		if o.n.All {
			o.out = append(l, r...)
			return nil
		}
		set := newRowSet(nil)
		for _, x := range append(l, r...) {
			if set.add(x) {
				o.out = append(o.out, x)
			}
		}
	case plan.Intersect, plan.Except:
		// Count the right side's rows, then emit left rows: INTERSECT
		// ALL emits min(m, n) copies, EXCEPT ALL max(m - n, 0);
		// without ALL each distinct row at most once.
		counts := map[uint64][]counted{}
		for _, x := range r {
			h := hashRow(x)
			found := false
			for i := range counts[h] {
				if equalRows(counts[h][i].row, x) {
					counts[h][i].n++
					found = true
					break
				}
			}
			if !found {
				counts[h] = append(counts[h], counted{row: x, n: 1})
			}
		}
		seen := newRowSet(nil)
		for _, x := range l {
			h := hashRow(x)
			var c *counted
			for i := range counts[h] {
				if equalRows(counts[h][i].row, x) {
					c = &counts[h][i]
					break
				}
			}
			inRight := c != nil && c.n > 0
			if o.n.All {
				if o.n.Op == plan.Intersect && inRight {
					c.n--
					o.out = append(o.out, x)
				} else if o.n.Op == plan.Except {
					if inRight {
						c.n--
					} else {
						o.out = append(o.out, x)
					}
				}
				continue
			}
			if (o.n.Op == plan.Intersect) == (c != nil) && seen.add(x) {
				o.out = append(o.out, x)
			}
		}
	}
	return nil
}

type counted struct {
	row Row
	n   int
}

func (o *setOpOp) Next() (Row, error) {
	if o.i >= len(o.out) {
		return nil, io.EOF
	}
	o.i++
	return o.out[o.i-1], nil
}

func (o *setOpOp) Close() error { o.out = nil; return nil }
