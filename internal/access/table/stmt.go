package table

import (
	"context"
	"errors"
	"io"

	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// This file runs whole single-table statements for Go predicates, the way
// the executor (M5) will: statement snapshot, sequential scan, per-row
// modification with EvalPlanQual, end of command.

// Pred is a statement's WHERE clause; nil accepts every row.
type Pred func(Row) (bool, error)

func (p Pred) eval(r Row) (bool, error) {
	if p == nil {
		return true, nil
	}
	return p(r)
}

// scanWhere calls f for every row visible to the statement snapshot that
// satisfies where.
func (t *Table) scanWhere(ctx context.Context, tx *txn.Txn, where Pred, f func(Row) error) error {
	sc, err := t.Scan(ctx, tx, nil)
	if err != nil {
		return err
	}
	for {
		row, err := sc.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		ok, err := where.eval(row)
		if err != nil {
			return fail(tx, err)
		}
		if ok {
			if err := f(row); err != nil {
				return err
			}
		}
	}
}

// endCommand ends a writing statement.
func endCommand(tx *txn.Txn, err error) error {
	if err != nil {
		return err
	}
	return fail(tx, tx.CommandCounterIncrement())
}

// InsertRows runs INSERT of rows as one statement.
func (t *Table) InsertRows(ctx context.Context, tx *txn.Txn, rows ...[]types.Datum) error {
	for _, r := range rows {
		if _, err := t.Insert(ctx, tx, r); err != nil {
			return err
		}
	}
	return endCommand(tx, nil)
}

// SelectWhere runs SELECT * WHERE where as one statement and returns the
// rows. With forUpdate it is SELECT ... FOR UPDATE: every returned row is
// locked (see LockRow; in Read Committed rows changed concurrently are
// re-checked on their latest version), and wait applies.
func (t *Table) SelectWhere(ctx context.Context, tx *txn.Txn, where Pred, forUpdate bool, wait WaitPolicy) ([]Row, error) {
	var out []Row
	err := t.scanWhere(ctx, tx, where, func(row Row) error {
		if !forUpdate {
			out = append(out, row)
			return nil
		}
		locked, ok, err := t.LockRow(ctx, tx, row, wait, where)
		if ok {
			out = append(out, locked)
		}
		return err
	})
	if forUpdate {
		err = endCommand(tx, err)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateWhere runs UPDATE SET set(row) WHERE where as one statement (see
// UpdateRow) and returns the number of rows updated.
func (t *Table) UpdateWhere(ctx context.Context, tx *txn.Txn, where Pred, set func(Row) ([]types.Datum, error)) (int, error) {
	fn := func(r Row) ([]types.Datum, bool, error) {
		if ok, err := where.eval(r); err != nil || !ok {
			return nil, false, err
		}
		v, err := set(r)
		return v, err == nil, err
	}
	n := 0
	err := t.scanWhere(ctx, tx, where, func(row Row) error {
		_, ok, err := t.UpdateRow(ctx, tx, row, fn)
		if ok {
			n++
		}
		return err
	})
	return n, endCommand(tx, err)
}

// DeleteWhere runs DELETE WHERE where as one statement (see DeleteRow) and
// returns the number of rows deleted.
func (t *Table) DeleteWhere(ctx context.Context, tx *txn.Txn, where Pred) (int, error) {
	n := 0
	err := t.scanWhere(ctx, tx, where, func(row Row) error {
		ok, err := t.DeleteRow(ctx, tx, row, where)
		if ok {
			n++
		}
		return err
	})
	return n, endCommand(tx, err)
}
