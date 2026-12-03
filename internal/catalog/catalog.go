package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/s1mp0l/s1mp0l-db/internal/access/btree"
	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/vfs"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
	"github.com/s1mp0l/s1mp0l-db/internal/xlog"
)

// Options configures Open.
type Options struct {
	// Txn configures the transaction manager and the xlog engine.
	Txn txn.Options
	// KeepOrphans disables the removal of orphaned relation files at
	// startup (see Open).
	KeepOrphans bool
}

// Catalog is an open database: the transaction manager plus the system
// catalogs. It is safe for concurrent use; each transaction is used by one
// goroutine at a time.
type Catalog struct {
	m *txn.Manager
	e *xlog.Engine

	cats map[uint32]*catRel // system catalogs by OID

	// nameMu makes "check that no other pg_class row has this name, then
	// insert ours" atomic (the role of the unique index on
	// pg_class(relname, relnamespace) in PostgreSQL). Nothing blocks
	// while it is held.
	nameMu sync.Mutex

	relMu sync.Mutex
	rels  map[smgr.RelFileID]*heap.Relation // relation cache
	idxs  map[smgr.RelFileID]*btree.Index   // index cache (also under relMu)
}

// catRel is an open system catalog.
type catRel struct {
	def *catDef
	rel *heap.Relation
	tbl *table.Table
}

// Open opens (creating or crash-recovering) the database cluster in dir
// and returns a ready catalog: it opens the transaction manager
// (txn.Open, which runs WAL recovery), bootstraps the system catalogs if
// the cluster has not been initialized yet ("initdb"; see bootstrap), and
// — unless opts.KeepOrphans — removes orphaned relation files: files with
// an id of at least FirstNormalOID that no committed pg_class row
// references, left by transactions that created a table and crashed
// before their abort record, or by a crash between a DROP's commit and its
// unlink. Close the catalog at shutdown.
func Open(fsys vfs.FS, dir string, opts Options) (*Catalog, error) {
	m, err := txn.Open(fsys, dir, opts.Txn)
	if err != nil {
		return nil, err
	}
	c := &Catalog{m: m, e: m.Engine(), cats: map[uint32]*catRel{}, rels: map[smgr.RelFileID]*heap.Relation{},
		idxs: map[smgr.RelFileID]*btree.Index{}}
	if err := c.open(opts); err != nil {
		m.Close()
		return nil, err
	}
	return c, nil
}

func (c *Catalog) open(opts Options) error {
	done, err := c.bootstrapped()
	if err != nil {
		return err
	}
	if !done {
		if err := c.bootstrap(); err != nil {
			return fmt.Errorf("catalog: bootstrap: %w", err)
		}
	}
	for _, d := range catDefs {
		rel, err := heap.OpenLogged(c.e, d.relFile(), d.tupleDesc())
		if err != nil {
			return fmt.Errorf("catalog: open %s: %w", d.name, err)
		}
		c.cats[d.oid] = &catRel{def: d, rel: rel, tbl: table.New(c.m, rel, DatabaseOID, d.oid)}
		c.rels[d.relFile()] = rel
	}
	if !opts.KeepOrphans {
		if err := c.removeOrphans(); err != nil {
			return fmt.Errorf("catalog: remove orphaned files: %w", err)
		}
	}
	return nil
}

// Close shuts the database down cleanly (see txn.Manager.Close). No
// transaction may be active.
func (c *Catalog) Close() error { return c.m.Close() }

// Manager returns the transaction manager.
func (c *Catalog) Manager() *txn.Manager { return c.m }

// Begin starts a transaction (txn.Manager.Begin).
func (c *Catalog) Begin(iso txn.IsolationLevel) (*txn.Txn, error) { return c.m.Begin(iso) }

func (c *Catalog) cat(oid uint32) *catRel { return c.cats[oid] }

// ---------------------------------------------------------------------------
// Bootstrap

// bootstrapped reports whether bootstrap completed: pg_database exists and
// holds its row. That row is inserted last, and WAL is replayed in order,
// so once it survives recovery every earlier bootstrap change does too.
func (c *Catalog) bootstrapped() (bool, error) {
	sm := c.e.Smgr()
	ok, err := sm.Exists(defPgDatabase.relFile(), smgr.MainFork)
	if err != nil || !ok {
		return false, err
	}
	rel, err := heap.Open(sm, c.e.Pool(), defPgDatabase.relFile(), defPgDatabase.tupleDesc())
	if err != nil {
		return false, err
	}
	sc, err := rel.Scan(heap.SeeAll)
	if err != nil {
		return false, err
	}
	_, _, err = sc.Next()
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	return err == nil, err
}

// bootstrap creates and fills the system catalogs (PostgreSQL's initdb in
// bootstrap mode). Every file creation and row insertion is WAL-logged,
// rows are stamped with txn.BootstrapXID (always committed, visible to
// every snapshot), and the pg_database row comes last, so a crash leaves
// either a complete catalog or one that bootstrapped reports incomplete.
// An incomplete one (crash during a previous bootstrap) is discarded: its
// files are dropped and a checkpoint moves the redo pointer past the old
// bootstrap records, so that a later recovery never replays them on top of
// the new catalog. The final checkpoint makes the catalog durable.
func (c *Catalog) bootstrap() error {
	sm := c.e.Smgr()
	var stale []smgr.RelFileID
	for _, d := range catDefs {
		ok, err := sm.Exists(d.relFile(), smgr.MainFork)
		if err != nil {
			return err
		}
		if ok {
			stale = append(stale, d.relFile())
		}
	}
	if len(stale) > 0 {
		if err := txn.DropRelFiles(c.e.Pool(), sm, stale); err != nil {
			return err
		}
		if err := c.e.Checkpoint(false); err != nil {
			return err
		}
	}
	rels := map[uint32]*heap.Relation{}
	for _, d := range catDefs {
		rel, err := heap.CreateLogged(c.e, d.relFile(), d.tupleDesc())
		if err != nil {
			return fmt.Errorf("create %s: %w", d.name, err)
		}
		rels[d.oid] = rel
	}
	insert := func(cat uint32, vals ...types.Datum) error {
		_, err := rels[cat].Insert(vals, txn.BootstrapXID, 0)
		return err
	}
	for _, ns := range []struct {
		oid  uint32
		name string
	}{{PgCatalogNamespace, PgCatalogSchema}, {PublicNamespace, PublicSchema}} {
		if err := insert(PgNamespaceOID, oidDatum(ns.oid), types.NewText(ns.name)); err != nil {
			return err
		}
	}
	for _, t := range builtinTypes {
		if err := insert(PgTypeOID, oidDatum(uint32(t.id)), types.NewText(t.name), oidDatum(PgCatalogNamespace),
			types.NewInt4(int32(t.id.FixedLen())), types.NewBool(t.byVal), types.NewText("b"), types.NewText(t.category)); err != nil {
			return err
		}
	}
	for _, d := range catDefs {
		if err := insert(PgClassOID, classValues(d.oid, d.name, PgCatalogNamespace, RelKindTable, d.oid, len(d.cols), 0)...); err != nil {
			return err
		}
		for i, col := range d.cols {
			a := Column{Name: col.name, Num: i + 1, Type: col.typ, Typmod: types.NoTypmod, NotNull: col.notNull}
			if err := insert(PgAttributeOID, attributeValues(d.oid, &a)...); err != nil {
				return err
			}
		}
	}
	if err := insert(PgDatabaseOID, oidDatum(DatabaseOID), types.NewText(DatabaseName)); err != nil {
		return err
	}
	return c.e.Checkpoint(false)
}

// removeOrphans unlinks relation files at or above FirstNormalOID that no
// committed pg_class row references. It runs at startup, when no
// transaction is active and the last checkpoint's redo pointer is at the
// end of the WAL (Open ends recovery with a checkpoint), so no record that
// could re-create such a file will be replayed.
func (c *Catalog) removeOrphans() error {
	tx, err := c.m.Begin(txn.ReadCommitted)
	if err != nil {
		return err
	}
	defer tx.Abort()
	snap, err := tx.CatalogSnapshot()
	if err != nil {
		return err
	}
	live := map[smgr.RelFileID]bool{}
	err = c.scan(PgClassOID, snap, func(_ tuple.TID, v []types.Datum) error {
		live[smgr.RelFileID(datumOID(v[relFileNode]))] = true
		return nil
	})
	if err != nil {
		return err
	}
	rels, err := c.e.Smgr().ListRels()
	if err != nil {
		return err
	}
	var orphans []smgr.RelFileID
	for _, r := range rels {
		if uint32(r) >= FirstNormalOID && !live[r] {
			orphans = append(orphans, r)
		}
	}
	return txn.DropRelFiles(c.e.Pool(), c.e.Smgr(), orphans)
}

// ---------------------------------------------------------------------------
// Relation cache

// relation returns the cached heap relation of file id rf, opening it with
// desc if needed.
func (c *Catalog) relation(rf smgr.RelFileID, desc *tuple.Desc) (*heap.Relation, error) {
	c.relMu.Lock()
	defer c.relMu.Unlock()
	if r, ok := c.rels[rf]; ok {
		return r, nil
	}
	r, err := heap.OpenLogged(c.e, rf, desc)
	if err != nil {
		return nil, err
	}
	c.rels[rf] = r
	return r, nil
}

// evict removes a dropped relation from the cache.
func (c *Catalog) evict(rf smgr.RelFileID) {
	c.relMu.Lock()
	delete(c.rels, rf)
	delete(c.idxs, rf)
	c.relMu.Unlock()
}

// OpenTable returns the transactional table for a descriptor obtained in
// the current transaction (LookupTable, CreateTable). The heap relation is
// cached per relation file. The table maintains the descriptor's indexes
// (whose B+trees are cached per relation file as well).
func (c *Catalog) OpenTable(d *TableDesc) (*table.Table, error) {
	rel, err := c.relation(d.RelFileNode, d.TupleDesc())
	if err != nil {
		return nil, errs.Wrap(errs.InternalError, err, "could not open relation %q", d.Name)
	}
	t := table.New(c.m, rel, DatabaseOID, d.OID)
	if len(d.Indexes) == 0 {
		return t, nil
	}
	ixs := make([]*table.Index, len(d.Indexes))
	for i := range d.Indexes {
		if ixs[i], err = c.tableIndex(d, &d.Indexes[i]); err != nil {
			return nil, err
		}
	}
	return t.WithIndexes(ixs), nil
}

// ---------------------------------------------------------------------------
// Catalog scans and rows

// scan calls f for every row of a catalog visible to snap.
func (c *Catalog) scan(cat uint32, snap *txn.Snapshot, f func(tuple.TID, []types.Datum) error) error {
	cr := c.cat(cat)
	vis := c.m.HeapVisibility(cr.rel, snap)
	sc, err := cr.rel.Scan(vis)
	if err != nil {
		return err
	}
	for {
		tid, tup, err := sc.Next()
		if herr := vis.ApplyHints(); herr != nil && err == nil {
			err = herr
		}
		if verr := vis.Err(); verr != nil {
			err = verr
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("catalog: scan %s: %w", cr.def.name, err)
		}
		vals := make([]types.Datum, len(cr.def.cols))
		if err := cr.rel.Deform(tup, vals); err != nil {
			return fmt.Errorf("catalog: %s tuple %s: %w", cr.def.name, tid, err)
		}
		if err := f(tid, vals); err != nil {
			return err
		}
	}
}

// insertRow inserts a catalog row on behalf of tx.
func (c *Catalog) insertRow(ctx context.Context, tx *txn.Txn, cat uint32, vals []types.Datum) error {
	_, err := c.cat(cat).tbl.Insert(ctx, tx, vals)
	return err
}

// deleteRow deletes a catalog row found with a catalog snapshot.
func (c *Catalog) deleteRow(ctx context.Context, tx *txn.Txn, cat uint32, tid tuple.TID) error {
	res, err := c.cat(cat).tbl.Delete(ctx, tx, tid)
	if err != nil {
		return err
	}
	if res.Status != txn.TMOk {
		return errs.New(errs.SerializationFailure, "could not serialize access due to concurrent update of %s", c.cat(cat).def.name)
	}
	return nil
}

func oidDatum(oid uint32) types.Datum { return types.NewInt8(int64(oid)) }

func datumOID(d types.Datum) uint32 { return uint32(d.Int8()) }

func textOrNull(s string, ok bool) types.Datum {
	if !ok {
		return types.NullOf(types.Text)
	}
	return types.NewText(s)
}

func classValues(oid uint32, name string, ns uint32, kind string, relfile uint32, natts, nchecks int) []types.Datum {
	return []types.Datum{oidDatum(oid), types.NewText(name), oidDatum(ns), types.NewText(kind),
		oidDatum(relfile), types.NewInt4(int32(natts)), types.NewInt4(int32(nchecks))}
}

func attributeValues(rel uint32, a *Column) []types.Datum {
	return []types.Datum{oidDatum(rel), types.NewText(a.Name), oidDatum(uint32(a.Type)),
		types.NewInt4(int32(a.Type.FixedLen())), types.NewInt4(int32(a.Num)), types.NewInt4(a.Typmod),
		types.NewBool(a.NotNull), types.NewBool(a.DefaultText != ""), types.NewBool(false)}
}
