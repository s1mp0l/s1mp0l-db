package exec

import (
	"io"

	"github.com/s1mp0l/s1mp0l-db/internal/access/btree"
	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// tableScan is a scan operator over a table whose current row can be
// locked or modified (sequential or index scan).
type tableScan interface {
	Operator
	table() *table.Table
	current() table.Row
}

func (o *scanOp) table() *table.Table { return o.tbl }
func (o *scanOp) current() table.Row  { return o.cur }

// rowSource produces table rows (table.Scanner, table.IndexScanner).
type rowSource interface {
	Next() (table.Row, error)
}

// emptySource produces no rows.
type emptySource struct{}

func (emptySource) Next() (table.Row, error) { return table.Row{}, io.EOF }

// openSource opens the scan of an UPDATE/DELETE target: an index scan if
// the plan has one, else a sequential scan.
func openSource(ec *Context, t *table.Table, is *plan.IndexScan) (rowSource, error) {
	if is == nil {
		return t.Scan(ec.Ctx, ec.Tx, ec.Snapshot)
	}
	return openIndexScan(ec, t, is)
}

// openIndexScan starts the index scan described by n on table t.
func openIndexScan(ec *Context, t *table.Table, n *plan.IndexScan) (rowSource, error) {
	var ix *table.Index
	for _, x := range t.Indexes() {
		if x.OID == n.Index.OID {
			ix = x
		}
	}
	if ix == nil {
		return nil, errs.New(errs.InternalError, "exec: index %q of table %q is not open", n.Index.Name, n.Table.Name)
	}
	opts, empty, err := indexScanOptions(ec, n)
	if err != nil {
		return nil, err
	}
	if empty {
		// Still take the table lock and check the transaction, as a scan
		// returning rows would.
		if err := t.LockTable(ec.Ctx, ec.Tx, lock.AccessShare); err != nil {
			return nil, err
		}
		return emptySource{}, nil
	}
	return t.IndexScan(ec.Ctx, ec.Tx, ec.Snapshot, ix, opts)
}

// indexScanOptions evaluates the quals of n and returns the scan bounds,
// or empty if no row can satisfy them (a NULL comparison value,
// contradictory equalities, an empty range).
func indexScanOptions(ec *Context, n *plan.IndexScan) (opts btree.ScanOptions, empty bool, err error) {
	cmp := func(a, b types.Datum) (int, error) { return types.Compare(a, b) }
	eval := func(q plan.IndexQual) (types.Datum, bool, error) {
		d, err := q.Value.Eval(ec.Eval, nil)
		if err != nil {
			return types.Datum{}, false, err
		}
		return d, d.IsNull(), nil
	}
	prefix := make([]types.Datum, 0, len(n.Eq)+1)
	for i, quals := range n.Eq {
		var v types.Datum
		have := false
		for _, q := range quals {
			var d types.Datum
			if q.Op == plan.QualIsNull {
				d = types.NullOf(n.Table.Columns[n.Index.Columns[i]-1].Type)
			} else {
				var isNull bool
				if d, isNull, err = eval(q); err != nil || isNull {
					return opts, err == nil, err
				}
			}
			if have {
				if v.IsNull() != d.IsNull() {
					return opts, true, nil
				}
				if !d.IsNull() {
					c, err := cmp(v, d)
					if err != nil || c != 0 {
						return opts, err == nil, err
					}
				}
			}
			v, have = d, true
		}
		prefix = append(prefix, v)
	}
	// The range on column k, in value order.
	var lo, hi *btree.Bound
	for _, q := range n.Range {
		d, isNull, err := eval(q)
		if err != nil || isNull {
			return opts, err == nil, err
		}
		switch q.Op {
		case plan.QualGt, plan.QualGe:
			incl := q.Op == plan.QualGe
			if lo == nil {
				lo = &btree.Bound{Key: []types.Datum{d}, Inclusive: incl}
				break
			}
			c, err := cmp(d, lo.Key[0])
			if err != nil {
				return opts, false, err
			}
			if c > 0 || (c == 0 && !incl) {
				lo = &btree.Bound{Key: []types.Datum{d}, Inclusive: incl}
			}
		case plan.QualLt, plan.QualLe:
			incl := q.Op == plan.QualLe
			if hi == nil {
				hi = &btree.Bound{Key: []types.Datum{d}, Inclusive: incl}
				break
			}
			c, err := cmp(d, hi.Key[0])
			if err != nil {
				return opts, false, err
			}
			if c < 0 || (c == 0 && !incl) {
				hi = &btree.Bound{Key: []types.Datum{d}, Inclusive: incl}
			}
		default:
			return opts, false, errs.New(errs.InternalError, "exec: bad range qual %q", q.Op)
		}
	}
	if lo != nil && hi != nil {
		c, err := cmp(lo.Key[0], hi.Key[0])
		if err != nil {
			return opts, false, err
		}
		if c > 0 || (c == 0 && !(lo.Inclusive && hi.Inclusive)) {
			return opts, true, nil
		}
	}
	withPrefix := func(b *btree.Bound) *btree.Bound {
		if b == nil {
			if len(prefix) == 0 {
				return nil
			}
			return &btree.Bound{Key: prefix, Inclusive: true}
		}
		return &btree.Bound{Key: append(append([]types.Datum(nil), prefix...), b.Key...), Inclusive: b.Inclusive}
	}
	if len(n.Range) > 0 {
		k := len(n.Eq)
		// Index order: a DESC column reverses the value order.
		if n.Index.Desc[k] {
			lo, hi = hi, lo
		}
		// A range is never satisfied by NULL, but NULLs sort at one end
		// of the column: bound the open side that holds them.
		null := &btree.Bound{Key: []types.Datum{types.NullOf(n.Table.Columns[n.Index.Columns[k]-1].Type)}}
		if n.Index.NullsFirst[k] && lo == nil {
			lo = null
		}
		if !n.Index.NullsFirst[k] && hi == nil {
			hi = null
		}
	}
	opts.Lower, opts.Upper = withPrefix(lo), withPrefix(hi)
	opts.Backward = n.Backward
	return opts, false, nil
}

// indexScanOp runs an IndexScan.
type indexScanOp struct {
	n   *plan.IndexScan
	tbl *table.Table
	src rowSource
	cur table.Row
}

func (o *indexScanOp) table() *table.Table { return o.tbl }
func (o *indexScanOp) current() table.Row  { return o.cur }

func (o *indexScanOp) Open(ec *Context) error {
	t, err := ec.Cat.OpenTable(o.n.Table)
	if err != nil {
		return err
	}
	o.tbl = t
	o.src, err = openIndexScan(ec, t, o.n)
	return err
}

func (o *indexScanOp) Next() (Row, error) {
	r, err := o.src.Next()
	if err != nil {
		return nil, err
	}
	o.cur = r
	return r.Values, nil
}

func (o *indexScanOp) Close() error {
	if s, ok := o.src.(*table.IndexScanner); ok {
		s.Close()
	}
	return nil
}
