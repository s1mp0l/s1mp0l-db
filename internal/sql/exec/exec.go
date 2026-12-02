// Package exec is the Volcano-style executor (PostgreSQL's executor/):
// it turns a plan tree (package plan) into a tree of Operators that
// produce rows on demand with Open / Next / Close.
//
// All scans of a statement use one snapshot, taken by Run (a new one per
// statement in Read Committed, the transaction snapshot otherwise; see
// txn.Txn.Snapshot), so rows written by the statement itself are
// invisible to it. Modifications go through package access/table, which
// handles write-write conflicts: UPDATE and DELETE use EvalPlanQual in
// Read Committed (after waiting for a concurrent updater, the WHERE clause
// is re-checked on the newest row version and the change is applied to
// it) and fail with 40001 in Repeatable Read. NOT NULL and CHECK
// constraints are checked on every new row (23502, 23514). Writing
// statements end with a command counter increment.
//
// Index scans (plan.IndexScan, also as the target scan of UPDATE, DELETE
// and FOR UPDATE) evaluate their quals once to compute the B+tree bounds
// and fetch each entry's heap tuple with the statement snapshot; the WHERE
// clause above re-checks every row (and EvalPlanQual re-checks newer
// versions). Index entries of new row versions and uniqueness checks
// (23505) are handled by package access/table.
package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/catalog"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/expr"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/plan"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// SQLSTATEs of constraint violations.
const (
	CodeNotNullViolation errs.Code = "23502"
	CodeCheckViolation   errs.Code = "23514"
)

// Row is a row of datums.
type Row = []types.Datum

// Context is the execution state of one statement.
type Context struct {
	Ctx  context.Context
	Cat  *catalog.Catalog
	Tx   *txn.Txn
	Eval *expr.EvalContext
	// Snapshot is the statement snapshot used by every scan.
	Snapshot *txn.Snapshot
}

// Operator is an executor node.
type Operator interface {
	// Open prepares the node (and its inputs) for producing rows.
	Open(ec *Context) error
	// Next returns the next row, or io.EOF when there are no more. The
	// returned slice may be reused by the next call.
	Next() (Row, error)
	// Close releases resources; it may be called after a failed Open.
	Close() error
}

// Build returns the operator tree for a plan.
func Build(p plan.Node) (Operator, error) {
	switch n := p.(type) {
	case *plan.Result:
		return &resultOp{}, nil
	case *plan.Values:
		return &valuesOp{n: n}, nil
	case *plan.Scan:
		return &scanOp{n: n}, nil
	case *plan.IndexScan:
		return &indexScanOp{n: n}, nil
	case *plan.Filter:
		in, err := Build(n.Input)
		return &filterOp{in: in, pred: n.Pred}, err
	case *plan.Project:
		in, err := Build(n.Input)
		return &projectOp{in: in, exprs: n.Exprs}, err
	case *plan.NestLoop:
		l, err := Build(n.Left)
		if err != nil {
			return nil, err
		}
		r, err := Build(n.Right)
		return &nestLoopOp{n: n, left: l, right: r, rwidth: len(n.Right.Columns())}, err
	case *plan.Sort:
		in, err := Build(n.Input)
		return &sortOp{in: in, keys: n.Keys}, err
	case *plan.Distinct:
		in, err := Build(n.Input)
		return &distinctOp{in: in, on: n.OnCols}, err
	case *plan.Limit:
		in, err := Build(n.Input)
		return &limitOp{in: in, n: n}, err
	case *plan.SetOp:
		l, err := Build(n.Left)
		if err != nil {
			return nil, err
		}
		r, err := Build(n.Right)
		return &setOpOp{n: n, left: l, right: r}, err
	case *plan.LockRows:
		in, err := Build(n.Input)
		if err != nil {
			return nil, err
		}
		scan := findScan(in)
		if scan == nil {
			return nil, errs.New(errs.InternalError, "LockRows without a scan")
		}
		return &lockRowsOp{n: n, in: in, scan: scan}, nil
	case *plan.Insert:
		src, err := Build(n.Source)
		return &insertOp{n: n, src: src}, err
	case *plan.Update:
		return &updateOp{n: n}, nil
	case *plan.Delete:
		return &deleteOp{n: n}, nil
	}
	return nil, errs.New(errs.InternalError, "exec: unknown plan node %T", p)
}

func findScan(op Operator) tableScan {
	switch o := op.(type) {
	case *scanOp:
		return o
	case *indexScanOp:
		return o
	case *filterOp:
		return findScan(o.in)
	}
	return nil
}

// Result is the outcome of Run.
type Result struct {
	Columns []plan.Column
	Rows    []Row
	// Count is the number of rows produced (SELECT) or affected
	// (INSERT/UPDATE/DELETE).
	Count int64
}

// Run executes a plan as one statement of ec.Tx: it takes the statement
// snapshot (if ec.Snapshot is nil), runs the operator tree to completion,
// and increments the command counter after a writing statement. Rows are
// collected unless discard (a ModifyTable without RETURNING never
// returns rows). Errors put the transaction into the failed state.
func Run(ec *Context, p plan.Node) (res *Result, err error) {
	defer func() {
		if err != nil {
			ec.Tx.Fail(err)
		}
	}()
	if ec.Eval == nil {
		ec.Eval = &expr.EvalContext{}
	}
	if ec.Snapshot == nil {
		if ec.Snapshot, err = ec.Tx.Snapshot(); err != nil {
			return nil, err
		}
	}
	op, err := Build(p)
	if err != nil {
		return nil, err
	}
	res = &Result{Columns: p.Columns()}
	keep := true
	switch n := p.(type) {
	case *plan.Insert:
		keep = n.Returning != nil
	case *plan.Update:
		keep = n.Returning != nil
	case *plan.Delete:
		keep = n.Returning != nil
	}
	err = op.Open(ec)
	for err == nil {
		var row Row
		row, err = op.Next()
		if err != nil {
			break
		}
		res.Count++
		if keep {
			res.Rows = append(res.Rows, append(Row(nil), row...))
		}
		if cerr := ec.Ctx.Err(); cerr != nil {
			err = errs.Wrap(errs.QueryCanceled, cerr, "canceling statement due to user request")
		}
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if cerr := op.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if writes(p) {
		if err := ec.Tx.CommandCounterIncrement(); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// writes reports whether the plan modifies rows (or locks them).
func writes(p plan.Node) bool {
	switch p.(type) {
	case *plan.Insert, *plan.Update, *plan.Delete, *plan.LockRows:
		return true
	}
	for _, c := range p.Children() {
		if writes(c) {
			return true
		}
	}
	return false
}

func evalBool(ec *Context, e expr.Expr, row Row) (bool, error) {
	d, err := e.Eval(ec.Eval, row)
	if err != nil {
		return false, err
	}
	return !d.IsNull() && d.Bool(), nil
}

// ---------------------------------------------------------------------------
// Leaves

type resultOp struct{ done bool }

func (o *resultOp) Open(*Context) error { o.done = false; return nil }
func (o *resultOp) Next() (Row, error) {
	if o.done {
		return nil, io.EOF
	}
	o.done = true
	return Row{}, nil
}
func (o *resultOp) Close() error { return nil }

type valuesOp struct {
	n   *plan.Values
	ec  *Context
	i   int
	row Row
}

func (o *valuesOp) Open(ec *Context) error { o.ec, o.i = ec, 0; return nil }
func (o *valuesOp) Next() (Row, error) {
	if o.i >= len(o.n.Rows) {
		return nil, io.EOF
	}
	exprs := o.n.Rows[o.i]
	o.i++
	o.row = o.row[:0]
	for _, e := range exprs {
		d, err := e.Eval(o.ec.Eval, nil)
		if err != nil {
			return nil, err
		}
		o.row = append(o.row, d)
	}
	return o.row, nil
}
func (o *valuesOp) Close() error { return nil }

type scanOp struct {
	n   *plan.Scan
	tbl *table.Table
	sc  rowSource
	cur table.Row
}

func (o *scanOp) Open(ec *Context) error {
	t, err := ec.Cat.OpenTable(o.n.Table)
	if err != nil {
		return err
	}
	o.tbl = t
	o.sc, err = t.Scan(ec.Ctx, ec.Tx, ec.Snapshot)
	return err
}

func (o *scanOp) Next() (Row, error) {
	r, err := o.sc.Next()
	if err != nil {
		return nil, err
	}
	o.cur = r
	return r.Values, nil
}

func (o *scanOp) Close() error { return nil }

// ---------------------------------------------------------------------------
// Filter, Project

type filterOp struct {
	in   Operator
	pred expr.Expr
	ec   *Context
}

func (o *filterOp) Open(ec *Context) error { o.ec = ec; return o.in.Open(ec) }
func (o *filterOp) Next() (Row, error) {
	for {
		row, err := o.in.Next()
		if err != nil {
			return nil, err
		}
		ok, err := evalBool(o.ec, o.pred, row)
		if err != nil {
			return nil, err
		}
		if ok {
			return row, nil
		}
	}
}
func (o *filterOp) Close() error { return o.in.Close() }

type projectOp struct {
	in    Operator
	exprs []expr.Expr
	ec    *Context
	row   Row
}

func (o *projectOp) Open(ec *Context) error { o.ec = ec; return o.in.Open(ec) }
func (o *projectOp) Next() (Row, error) {
	in, err := o.in.Next()
	if err != nil {
		return nil, err
	}
	o.row = o.row[:0]
	for _, e := range o.exprs {
		d, err := e.Eval(o.ec.Eval, in)
		if err != nil {
			return nil, err
		}
		o.row = append(o.row, d)
	}
	return o.row, nil
}
func (o *projectOp) Close() error { return o.in.Close() }

// ---------------------------------------------------------------------------
// Joins

type nestLoopOp struct {
	n           *plan.NestLoop
	left, right Operator
	rwidth      int
	ec          *Context

	inner   []Row
	outer   Row
	j       int
	matched bool
	row     Row
}

func (o *nestLoopOp) Open(ec *Context) error {
	o.ec, o.outer, o.inner = ec, nil, nil
	rows, err := drain(ec, o.right)
	if err != nil {
		return err
	}
	o.inner = rows
	return o.left.Open(ec)
}

// drain opens, reads and closes op, returning copies of all its rows.
func drain(ec *Context, op Operator) ([]Row, error) {
	var rows []Row
	err := op.Open(ec)
	for err == nil {
		var r Row
		if r, err = op.Next(); err == nil {
			rows = append(rows, append(Row(nil), r...))
		}
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if cerr := op.Close(); err == nil {
		err = cerr
	}
	return rows, err
}

func (o *nestLoopOp) Next() (Row, error) {
	for {
		if o.outer == nil {
			l, err := o.left.Next()
			if err != nil {
				return nil, err
			}
			o.outer = append(o.outer[:0:0], l...)
			o.j, o.matched = 0, false
		}
		for o.j < len(o.inner) {
			r := o.inner[o.j]
			o.j++
			o.row = append(append(o.row[:0], o.outer...), r...)
			if o.n.On != nil {
				ok, err := evalBool(o.ec, o.n.On, o.row)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
			}
			o.matched = true
			return o.row, nil
		}
		outer, matched := o.outer, o.matched
		o.outer = nil
		if o.n.Type == plan.JoinLeft && !matched {
			o.row = append(o.row[:0], outer...)
			for _, c := range o.n.Right.Columns() {
				o.row = append(o.row, types.NullOf(c.Type))
			}
			return o.row, nil
		}
	}
}

func (o *nestLoopOp) Close() error { return o.left.Close() }

// ---------------------------------------------------------------------------
// Limit

type limitOp struct {
	in  Operator
	n   *plan.Limit
	ec  *Context
	off int64
	lim int64 // -1: no limit
	cnt int64
}

func evalCount(ec *Context, e expr.Expr, what string) (int64, bool, error) {
	if e == nil {
		return 0, false, nil
	}
	d, err := e.Eval(ec.Eval, nil)
	if err != nil || d.IsNull() {
		return 0, false, err
	}
	if d.Int8() < 0 {
		if what == "LIMIT" {
			return 0, false, errs.New("2201W", "LIMIT must not be negative")
		}
		return 0, false, errs.New("2201X", "OFFSET must not be negative")
	}
	return d.Int8(), true, nil
}

func (o *limitOp) Open(ec *Context) error {
	o.ec, o.cnt = ec, 0
	lim, ok, err := evalCount(ec, o.n.Limit, "LIMIT")
	if err != nil {
		return err
	}
	o.lim = -1
	if ok {
		o.lim = lim
	}
	if o.off, _, err = evalCount(ec, o.n.Offset, "OFFSET"); err != nil {
		return err
	}
	return o.in.Open(ec)
}

func (o *limitOp) Next() (Row, error) {
	for o.off > 0 {
		if _, err := o.in.Next(); err != nil {
			return nil, err
		}
		o.off--
	}
	if o.lim >= 0 && o.cnt >= o.lim {
		return nil, io.EOF
	}
	row, err := o.in.Next()
	if err != nil {
		return nil, err
	}
	o.cnt++
	return row, nil
}

func (o *limitOp) Close() error { return o.in.Close() }

// ---------------------------------------------------------------------------
// LockRows (SELECT ... FOR UPDATE)

type lockRowsOp struct {
	n    *plan.LockRows
	in   Operator
	scan tableScan
	ec   *Context
}

func (o *lockRowsOp) Open(ec *Context) error { o.ec = ec; return o.in.Open(ec) }

func (o *lockRowsOp) Next() (Row, error) {
	var where func(table.Row) (bool, error)
	if o.n.Where != nil {
		where = func(r table.Row) (bool, error) { return evalBool(o.ec, o.n.Where, r.Values) }
	}
	for {
		if _, err := o.in.Next(); err != nil {
			return nil, err
		}
		locked, ok, err := o.scan.table().LockRow(o.ec.Ctx, o.ec.Tx, o.scan.current(), o.n.Wait, where)
		if err != nil {
			return nil, err
		}
		if ok {
			return locked.Values, nil
		}
	}
}

func (o *lockRowsOp) Close() error { return o.in.Close() }

// ---------------------------------------------------------------------------
// Constraints

// checkRow enforces NOT NULL and CHECK constraints on a new row of d
// (PostgreSQL's ExecConstraints: NOT NULL in column order, then CHECKs in
// name order; a NULL CHECK result passes).
func checkRow(ec *Context, d *catalog.TableDesc, checks []plan.Check, row Row) error {
	for i, c := range d.Columns {
		if c.NotNull && row[i].IsNull() {
			return &errs.Error{Code: CodeNotNullViolation,
				Message: fmt.Sprintf("null value in column \"%s\" of relation \"%s\" violates not-null constraint", c.Name, d.Name),
				Detail:  failingRow(row)}
		}
	}
	for _, c := range checks {
		v, err := c.Expr.Eval(ec.Eval, row)
		if err != nil {
			return err
		}
		if !v.IsNull() && !v.Bool() {
			return &errs.Error{Code: CodeCheckViolation,
				Message: fmt.Sprintf("new row for relation \"%s\" violates check constraint \"%s\"", d.Name, c.Name),
				Detail:  failingRow(row)}
		}
	}
	return nil
}

func failingRow(row Row) string {
	parts := make([]string, len(row))
	for i, d := range row {
		if d.IsNull() {
			parts[i] = "null"
		} else {
			parts[i] = types.Format(d)
		}
	}
	return "Failing row contains (" + strings.Join(parts, ", ") + ")."
}

func evalList(ec *Context, es []expr.Expr, row Row, out Row) (Row, error) {
	out = out[:0]
	for _, e := range es {
		d, err := e.Eval(ec.Eval, row)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// INSERT

type insertOp struct {
	n   *plan.Insert
	src Operator
	ec  *Context
	tbl *table.Table
	ret Row
}

func (o *insertOp) Open(ec *Context) error {
	o.ec = ec
	t, err := ec.Cat.OpenTable(o.n.Table)
	if err != nil {
		return err
	}
	o.tbl = t
	return o.src.Open(ec)
}

func (o *insertOp) Next() (Row, error) {
	row, err := o.src.Next()
	if err != nil {
		return nil, err
	}
	if err := checkRow(o.ec, o.n.Table, o.n.Checks, row); err != nil {
		return nil, err
	}
	if _, err := o.tbl.Insert(o.ec.Ctx, o.ec.Tx, row); err != nil {
		return nil, err
	}
	return evalList(o.ec, o.n.Returning, row, o.ret)
}

func (o *insertOp) Close() error { return o.src.Close() }

// ---------------------------------------------------------------------------
// UPDATE

type updateOp struct {
	n   *plan.Update
	ec  *Context
	tbl *table.Table
	sc  rowSource
	ret Row
}

func (o *updateOp) Open(ec *Context) error {
	o.ec = ec
	t, err := ec.Cat.OpenTable(o.n.Table)
	if err != nil {
		return err
	}
	o.tbl = t
	o.sc, err = openSource(ec, t, o.n.Scan)
	return err
}

func (o *updateOp) Next() (Row, error) {
	for {
		row, err := o.sc.Next()
		if err != nil {
			return nil, err
		}
		if o.n.Where != nil {
			ok, err := evalBool(o.ec, o.n.Where, row.Values)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		first := true
		// fn computes the new row; on a newer version (EvalPlanQual in
		// Read Committed) the WHERE clause is re-checked first.
		fn := func(r table.Row) ([]types.Datum, bool, error) {
			if !first && o.n.Where != nil {
				ok, err := evalBool(o.ec, o.n.Where, r.Values)
				if err != nil || !ok {
					return nil, false, err
				}
			}
			first = false
			vals, err := evalList(o.ec, o.n.Set, r.Values, nil)
			if err != nil {
				return nil, false, err
			}
			if err := checkRow(o.ec, o.n.Table, o.n.Checks, vals); err != nil {
				return nil, false, err
			}
			return vals, true, nil
		}
		newRow, ok, err := o.tbl.UpdateRow(o.ec.Ctx, o.ec.Tx, row, fn)
		if err != nil {
			return nil, err
		}
		if ok {
			return evalList(o.ec, o.n.Returning, newRow.Values, o.ret)
		}
	}
}

func (o *updateOp) Close() error { return nil }

// ---------------------------------------------------------------------------
// DELETE

type deleteOp struct {
	n   *plan.Delete
	ec  *Context
	tbl *table.Table
	sc  rowSource
	ret Row
}

func (o *deleteOp) Open(ec *Context) error {
	o.ec = ec
	t, err := ec.Cat.OpenTable(o.n.Table)
	if err != nil {
		return err
	}
	o.tbl = t
	o.sc, err = openSource(ec, t, o.n.Scan)
	return err
}

func (o *deleteOp) Next() (Row, error) {
	for {
		row, err := o.sc.Next()
		if err != nil {
			return nil, err
		}
		if o.n.Where != nil {
			ok, err := evalBool(o.ec, o.n.Where, row.Values)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		deleted, ok, err := o.deleteRow(row)
		if err != nil {
			return nil, err
		}
		if ok {
			return evalList(o.ec, o.n.Returning, deleted.Values, o.ret)
		}
	}
}

// deleteRow deletes row like table.DeleteRow (EvalPlanQual in Read
// Committed) and returns the version actually deleted, for RETURNING.
func (o *deleteOp) deleteRow(row table.Row) (table.Row, bool, error) {
	cur := row
	for {
		res, err := o.tbl.Delete(o.ec.Ctx, o.ec.Tx, cur.TID)
		if err != nil {
			return table.Row{}, false, err
		}
		switch res.Status {
		case txn.TMOk:
			return cur, true, nil
		case txn.TMUpdated:
			latest, found, err := o.tbl.LockLatest(o.ec.Ctx, o.ec.Tx, cur.TID)
			if err != nil || !found {
				return table.Row{}, false, err
			}
			if o.n.Where != nil {
				ok, err := evalBool(o.ec, o.n.Where, latest.Values)
				if err != nil || !ok {
					return table.Row{}, false, err
				}
			}
			cur = latest
		default: // deleted concurrently, or already by this command
			return table.Row{}, false, nil
		}
	}
}

func (o *deleteOp) Close() error { return nil }
