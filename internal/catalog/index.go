package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/access/btree"
	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/table"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// SQLSTATEs of index DDL.
const (
	CodeWrongObjectType            errs.Code = "42809"
	CodeDependentObjectsStillExist errs.Code = "2BP01"
	CodeIndexCorrupted             errs.Code = "XX002"
	codeProgramLimitExceeded       errs.Code = "54000"
)

// MaxIndexKeys is the maximum number of key columns of an index
// (PostgreSQL's INDEX_MAX_KEYS).
const MaxIndexKeys = 32

// pg_index.indoption bits (PostgreSQL's INDOPTION_DESC / _NULLS_FIRST).
const (
	indOptionDesc       = 1
	indOptionNullsFirst = 2
)

// IndexDesc describes a B+tree index (a pg_class row with relkind 'i' plus
// its pg_index row).
type IndexDesc struct {
	OID         uint32
	Name        string
	RelFileNode smgr.RelFileID
	TableOID    uint32
	// Columns are the attnums of the key columns (pg_index.indkey).
	Columns []int
	// Desc and NullsFirst are the per-column orderings (indoption).
	Desc, NullsFirst []bool
	Unique, Primary  bool
}

// KeyDesc returns the B+tree key descriptor of index ix of table d.
func (d *TableDesc) KeyDesc(ix *IndexDesc) *btree.KeyDesc {
	cols := make([]btree.Column, len(ix.Columns))
	for i, a := range ix.Columns {
		cols[i] = btree.Column{Type: d.Columns[a-1].Type, Desc: ix.Desc[i], NullsFirst: ix.NullsFirst[i]}
	}
	return btree.NewKeyDesc(cols...)
}

// IndexColumnNames returns the names of the key columns of index ix.
func (d *TableDesc) IndexColumnNames(ix *IndexDesc) []string {
	names := make([]string, len(ix.Columns))
	for i, a := range ix.Columns {
		names[i] = d.Columns[a-1].Name
	}
	return names
}

// Index returns the index named name, or nil.
func (d *TableDesc) Index(name string) *IndexDesc {
	for i := range d.Indexes {
		if d.Indexes[i].Name == name {
			return &d.Indexes[i]
		}
	}
	return nil
}

// tableIndex opens the B+tree of index ix of table d (cached per relation
// file) and returns it as a table.Index.
func (c *Catalog) tableIndex(d *TableDesc, ix *IndexDesc) (*table.Index, error) {
	tree, err := c.openIndex(d, ix)
	if err != nil {
		return nil, err
	}
	cols := make([]int, len(ix.Columns))
	for i, a := range ix.Columns {
		cols[i] = a - 1
	}
	return &table.Index{OID: ix.OID, Name: ix.Name, Tree: tree, Cols: cols, ColNames: d.IndexColumnNames(ix), Unique: ix.Unique}, nil
}

func (c *Catalog) openIndex(d *TableDesc, ix *IndexDesc) (*btree.Index, error) {
	c.relMu.Lock()
	defer c.relMu.Unlock()
	if t, ok := c.idxs[ix.RelFileNode]; ok {
		return t, nil
	}
	t, err := btree.Open(c.e, ix.RelFileNode, d.KeyDesc(ix))
	if err != nil {
		return nil, errs.Wrap(errs.InternalError, err, "could not open index %q", ix.Name)
	}
	c.idxs[ix.RelFileNode] = t
	return t, nil
}

// formatInt2Vector renders values as PostgreSQL's int2vector text form
// ("1 3").
func formatInt2Vector(a []int) string {
	parts := make([]string, len(a))
	for i, v := range a {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, " ")
}

func parseInt2Vector(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Fields(s) {
		v, err := strconv.Atoi(f)
		if err != nil {
			return nil, fmt.Errorf("malformed int2vector %q", s)
		}
		out = append(out, v)
	}
	return out, nil
}

// indexRow is a decoded pg_index row.
type indexRow struct {
	tid      tuple.TID
	indexOID uint32
	tableOID uint32
	desc     IndexDesc
}

func decodeIndex(tid tuple.TID, v []types.Datum) (indexRow, error) {
	r := indexRow{tid: tid, indexOID: datumOID(v[indIndexRelID]), tableOID: datumOID(v[indRelID])}
	keys, err := parseInt2Vector(v[indKey].Text())
	if err != nil {
		return r, err
	}
	opts, err := parseInt2Vector(v[indOption].Text())
	if err != nil {
		return r, err
	}
	if len(keys) != int(v[indNatts].Int4()) || len(opts) != len(keys) {
		return r, fmt.Errorf("pg_index row of %d: %d keys, %d options, indnatts %d", r.indexOID, len(keys), len(opts), v[indNatts].Int4())
	}
	r.desc = IndexDesc{OID: r.indexOID, TableOID: r.tableOID, Columns: keys,
		Unique: v[indIsUnique].Bool(), Primary: v[indIsPrimary].Bool()}
	for _, o := range opts {
		r.desc.Desc = append(r.desc.Desc, o&indOptionDesc != 0)
		r.desc.NullsFirst = append(r.desc.NullsFirst, o&indOptionNullsFirst != 0)
	}
	return r, nil
}

func indexValues(ix *IndexDesc) []types.Datum {
	opts := make([]int, len(ix.Columns))
	for i := range opts {
		if ix.Desc[i] {
			opts[i] |= indOptionDesc
		}
		if ix.NullsFirst[i] {
			opts[i] |= indOptionNullsFirst
		}
	}
	return []types.Datum{oidDatum(ix.OID), oidDatum(ix.TableOID), types.NewInt4(int32(len(ix.Columns))),
		types.NewBool(ix.Unique), types.NewBool(ix.Primary), types.NewText(formatInt2Vector(ix.Columns)),
		types.NewText(formatInt2Vector(opts))}
}

// indexRows returns the pg_index rows visible to snap for which keep is
// true.
func (c *Catalog) indexRows(snap *txn.Snapshot, keep func(indexRow) bool) ([]indexRow, error) {
	var out []indexRow
	err := c.scan(PgIndexOID, snap, func(tid tuple.TID, v []types.Datum) error {
		r, err := decodeIndex(tid, v)
		if err != nil {
			return errs.Wrap(errs.InternalError, err, "catalog: invalid pg_index row")
		}
		if keep(r) {
			out = append(out, r)
		}
		return nil
	})
	return out, err
}

// tableIndexes reads the indexes of table tableOID, ordered by OID.
func (c *Catalog) tableIndexes(snap *txn.Snapshot, tableOID uint32) ([]IndexDesc, error) {
	rows, err := c.indexRows(snap, func(r indexRow) bool { return r.tableOID == tableOID })
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	byOID := map[uint32]*IndexDesc{}
	out := make([]IndexDesc, len(rows))
	for i := range rows {
		out[i] = rows[i].desc
		byOID[out[i].OID] = &out[i]
	}
	err = c.scan(PgClassOID, snap, func(_ tuple.TID, v []types.Datum) error {
		if ix := byOID[datumOID(v[relOID])]; ix != nil {
			ix.Name, ix.RelFileNode = v[relName].Text(), smgr.RelFileID(datumOID(v[relFileNode]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, ix := range out {
		if ix.Name == "" {
			return nil, errs.New(errs.InternalError, "catalog: index %d of relation %d has no pg_class row", ix.OID, tableOID)
		}
	}
	slices.SortFunc(out, func(a, b IndexDesc) int { return int(a.OID) - int(b.OID) })
	return out, nil
}

// ---------------------------------------------------------------------------
// CREATE INDEX

// IndexSpec is the definition of an index to create (CREATE INDEX).
type IndexSpec struct {
	// Name is the index name; "" generates one as PostgreSQL does
	// (<table>_<cols>_idx, with a number appended if taken).
	Name        string
	IfNotExists bool
	// Schema and Table name the table ("" schema: search path).
	Schema, Table string
	Unique        bool
	Columns       []IndexColumnSpec
}

// IndexColumnSpec is a key column of an index.
type IndexColumnSpec struct {
	Name string
	Desc bool
	// NullsFirst is the NULL placement; PostgreSQL's default is NULLS
	// LAST for ASC and NULLS FIRST for DESC.
	NullsFirst bool
}

// indexPlan is an index ready to be built.
type indexPlan struct {
	name             string
	cols             []int // attnums
	desc, nullsFirst []bool
	unique, primary  bool
}

// CreateIndex creates a B+tree index (PostgreSQL's DefineIndex +
// index_create + index_build, non-concurrent) in transaction tx:
//
//   - the table is locked in Share mode, which waits for every
//     transaction writing it and blocks writers until tx ends (readers
//     proceed); system catalogs cannot be indexed (42501);
//   - the index gets a new OID (also its relation file id), its pg_class
//     row (relkind 'i', in the table's namespace) is inserted after the
//     same name check as CREATE TABLE (42P07; a notice with IfNotExists);
//   - the file is scheduled for unlinking at abort, and the index is built
//     bottom-up (btree.Build) from the table's tuples: every tuple whose
//     inserter did not abort is indexed (live ones, deleted ones that older
//     snapshots may still see, and the transaction's own), so that every
//     snapshot finds through the index exactly what a sequential scan
//     shows. For a unique index, equal non-NULL keys among the tuples live
//     to a dirty snapshot fail with 23505 "could not create unique index"
//     (no other transaction can have the table's rows in flux while the
//     Share lock is held);
//   - the pg_index row is inserted and the command counter incremented.
//
// Errors: 42P01 unknown table, 42809 not a table, 42703 unknown column,
// 54011 too many columns. Any error puts tx into the failed state.
func (c *Catalog) CreateIndex(ctx context.Context, tx *txn.Txn, spec *IndexSpec) (*IndexDesc, *Notice, error) {
	if err := tx.Usable(); err != nil {
		return nil, nil, err
	}
	ix, n, err := c.createIndex(ctx, tx, spec)
	if err != nil {
		return nil, nil, fail(tx, err)
	}
	return ix, n, nil
}

func (c *Catalog) createIndex(ctx context.Context, tx *txn.Txn, spec *IndexSpec) (*IndexDesc, *Notice, error) {
	cls, snap, err := c.lookupLocked(ctx, tx, spec.Schema, spec.Table, lock.Share)
	if err != nil {
		return nil, nil, err
	}
	if cls == nil {
		return nil, nil, errs.New(errs.UndefinedTable, "relation %q does not exist", qualified(spec.Schema, spec.Table))
	}
	if cls.kind != RelKindTable {
		return nil, nil, errs.New(CodeWrongObjectType, "cannot create index on relation %q", cls.name)
	}
	if cls.ns == PgCatalogNamespace {
		return nil, nil, errs.New(errs.InsufficientPrivilege, "permission denied: %q is a system catalog", cls.name)
	}
	d, err := c.buildDesc(snap, cls)
	if err != nil {
		return nil, nil, err
	}
	if len(spec.Columns) > MaxIndexKeys {
		return nil, nil, errs.New(errs.TooManyColumns, "cannot use more than %d columns in an index", MaxIndexKeys)
	}
	ip := &indexPlan{name: spec.Name, unique: spec.Unique}
	var names []string
	for _, cs := range spec.Columns {
		col := d.Column(cs.Name)
		if col == nil {
			return nil, nil, errs.New(errs.UndefinedColumn, "column %q does not exist", cs.Name)
		}
		ip.cols = append(ip.cols, col.Num)
		ip.desc = append(ip.desc, cs.Desc)
		ip.nullsFirst = append(ip.nullsFirst, cs.NullsFirst)
		names = append(names, cs.Name)
	}
	if ip.name == "" {
		taken, err := c.relationNames(snap, d.Namespace)
		if err != nil {
			return nil, nil, err
		}
		ip.name = chooseName(d.Name, strings.Join(names, "_"), "idx", taken)
	}
	for _, cat := range []uint32{PgClassOID, PgIndexOID} {
		if err := c.cat(cat).tbl.LockTable(ctx, tx, lock.RowExclusive); err != nil {
			return nil, nil, err
		}
	}
	ix, n, err := c.buildIndex(ctx, tx, d, ip, spec.IfNotExists)
	if err != nil || n != nil {
		return nil, n, err
	}
	return ix, nil, tx.CommandCounterIncrement()
}

// relationNames returns the names of the relations in namespace ns.
func (c *Catalog) relationNames(snap *txn.Snapshot, ns uint32) (map[string]bool, error) {
	out := map[string]bool{}
	err := c.scan(PgClassOID, snap, func(_ tuple.TID, v []types.Datum) error {
		if datumOID(v[relNamespace]) == ns {
			out[v[relName].Text()] = true
		}
		return nil
	})
	return out, err
}

// chooseName returns name1_name2_label (see makeObjectName), with 1, 2,
// ... appended to the label until it is not in taken (PostgreSQL's
// ChooseRelationName).
func chooseName(name1, name2, label string, taken map[string]bool) string {
	name := makeObjectName(name1, name2, label)
	for pass := 1; taken[name]; pass++ {
		name = makeObjectName(name1, name2, label+strconv.Itoa(pass))
	}
	return name
}

// buildIndex creates and fills index ip of table d. The caller holds a
// lock on the table that excludes concurrent writers and RowExclusive on
// pg_class and pg_index. A name conflict returns a notice (ifNotExists)
// or 42P07. The command counter is not incremented.
func (c *Catalog) buildIndex(ctx context.Context, tx *txn.Txn, d *TableDesc, ip *indexPlan, ifNotExists bool) (*IndexDesc, *Notice, error) {
	if _, err := tx.AssignXID(); err != nil {
		return nil, nil, err
	}
	oid, err := c.m.AllocOID()
	if err != nil {
		return nil, nil, err
	}
	if err := tx.LockOnce(ctx, lock.RelationTag(DatabaseOID, oid), lock.AccessExclusive); err != nil {
		return nil, nil, err
	}
	exists, err := c.insertClassUnique(ctx, tx, d.Namespace, ip.name,
		classValues(oid, ip.name, d.Namespace, RelKindIndex, oid, len(ip.cols), 0))
	if err != nil {
		return nil, nil, err
	}
	if exists {
		if ifNotExists {
			return nil, &Notice{Code: errs.DuplicateTable, Message: fmt.Sprintf("relation %q already exists, skipping", ip.name)}, nil
		}
		return nil, nil, errs.New(errs.DuplicateTable, "relation %q already exists", ip.name)
	}
	ix := &IndexDesc{OID: oid, Name: ip.name, RelFileNode: smgr.RelFileID(oid), TableOID: d.OID, Columns: ip.cols,
		Desc: ip.desc, NullsFirst: ip.nullsFirst, Unique: ip.unique, Primary: ip.primary}
	rf := ix.RelFileNode
	tx.DropRelOnAbort(rf)
	tx.OnEnd(func(committed bool) {
		if !committed {
			c.evict(rf)
		}
	})
	entries, live, err := c.indexEntries(tx, d, ix)
	if err != nil {
		return nil, nil, err
	}
	var opts *btree.BuildOptions
	if ix.Unique {
		opts = &btree.BuildOptions{OnDuplicate: func(key []types.Datum, tids []tuple.TID) error {
			n := 0
			for _, t := range tids {
				if live[t] {
					n++
				}
			}
			if n < 2 {
				return nil
			}
			return &errs.Error{Code: table.CodeUniqueViolation,
				Message: fmt.Sprintf("could not create unique index %q", ix.Name),
				Detail:  fmt.Sprintf("Key (%s)=(%s) is duplicated.", strings.Join(d.IndexColumnNames(ix), ", "), table.FormatKey(key))}
		}}
	}
	tree, err := btree.Build(c.e, rf, d.KeyDesc(ix), entries, opts)
	if err != nil {
		switch {
		case errs.CodeOf(err) == table.CodeUniqueViolation:
		case errors.Is(err, btree.ErrKeyTooLarge):
			err = errs.Wrap(codeProgramLimitExceeded, err, "index row size exceeds btree maximum (%d) for index %q", btree.MaxItemSize, ix.Name)
		default:
			err = errs.Wrap(errs.InternalError, err, "could not build index %q", ix.Name)
		}
		return nil, nil, err
	}
	c.relMu.Lock()
	c.idxs[rf] = tree
	c.relMu.Unlock()
	if err := c.insertRow(ctx, tx, PgIndexOID, indexValues(ix)); err != nil {
		return nil, nil, err
	}
	return ix, nil, nil
}

// indexEntries returns the entries of index ix for the tuples of table d
// that are not dead to every transaction (their inserter did not abort),
// and which of them are live to a dirty snapshot (for uniqueness).
func (c *Catalog) indexEntries(tx *txn.Txn, d *TableDesc, ix *IndexDesc) ([]btree.Entry, map[tuple.TID]bool, error) {
	rel, err := c.relation(d.RelFileNode, d.TupleDesc())
	if err != nil {
		return nil, nil, err
	}
	sc, err := rel.Scan(heap.SeeAll)
	if err != nil {
		return nil, nil, err
	}
	var entries []btree.Entry
	live := map[tuple.TID]bool{}
	vals := make([]types.Datum, len(d.Columns))
	for {
		tid, tup, err := sc.Next()
		if errors.Is(err, io.EOF) {
			return entries, live, nil
		}
		if err != nil {
			return nil, nil, err
		}
		h := txn.HeaderOf(tup)
		r, err := txn.SatisfiesDirty(h, tx.XID(), c.m)
		if err != nil {
			return nil, nil, err
		}
		if table.XminAborted(h, r) {
			continue
		}
		if err := rel.Deform(tup, vals); err != nil {
			return nil, nil, err
		}
		key := make([]types.Datum, len(ix.Columns))
		for i, a := range ix.Columns {
			key[i] = vals[a-1]
		}
		entries = append(entries, btree.Entry{Key: key, TID: tid})
		if r.Visible {
			live[tid] = true
		}
	}
}

// ---------------------------------------------------------------------------
// DROP INDEX

// DropIndex drops an index (PostgreSQL's RemoveRelations for indexes,
// non-concurrent) in transaction tx: it takes AccessExclusive on the
// index's table (waiting for every transaction using the table, as
// PostgreSQL does) and on the index, deletes its pg_class and pg_index
// rows and schedules its file to be unlinked at commit. The command
// counter is incremented.
//
// A missing index is error 42704, or a notice if ifExists; a relation that
// is not an index is 42809; an index enforcing a PRIMARY KEY or UNIQUE
// constraint cannot be dropped (2BP01). Any error puts tx into the failed
// state.
func (c *Catalog) DropIndex(ctx context.Context, tx *txn.Txn, schema, name string, ifExists bool) (*Notice, error) {
	if err := tx.Usable(); err != nil {
		return nil, err
	}
	n, err := c.dropIndex(ctx, tx, schema, name, ifExists)
	return n, fail(tx, err)
}

func (c *Catalog) dropIndex(ctx context.Context, tx *txn.Txn, schema, name string, ifExists bool) (*Notice, error) {
	locked := map[uint32]bool{}
	for {
		snap, err := tx.CatalogSnapshot()
		if err != nil {
			return nil, err
		}
		path, err := c.searchPath(snap, schema)
		if err != nil {
			return nil, err
		}
		cls, err := c.findClass(snap, path, name)
		if err != nil {
			return nil, err
		}
		if cls == nil {
			if ifExists {
				return &Notice{Code: errs.SuccessfulCompletion, Message: fmt.Sprintf("index %q does not exist, skipping", qualified(schema, name))}, nil
			}
			return nil, errs.New(errs.UndefinedObject, "index %q does not exist", qualified(schema, name))
		}
		if cls.kind != RelKindIndex {
			return nil, &errs.Error{Code: CodeWrongObjectType, Message: fmt.Sprintf("%q is not an index", cls.name),
				Hint: "Use DROP TABLE to remove a table."}
		}
		rows, err := c.indexRows(snap, func(r indexRow) bool { return r.indexOID == cls.oid })
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, errs.New(errs.InternalError, "catalog: index %q has %d pg_index rows", cls.name, len(rows))
		}
		tableOID := rows[0].tableOID
		if !locked[tableOID] || !locked[cls.oid] {
			// Lock the table first, then the index (PostgreSQL's order),
			// and resolve the name again: a concurrent DROP or CREATE may
			// have changed what it denotes while we waited.
			for _, oid := range []uint32{tableOID, cls.oid} {
				if err := tx.LockOnce(ctx, lock.RelationTag(DatabaseOID, oid), lock.AccessExclusive); err != nil {
					return nil, err
				}
				locked[oid] = true
			}
			continue
		}
		var owner *Constraint
		err = c.scan(PgConstraintOID, snap, func(_ tuple.TID, v []types.Datum) error {
			if datumOID(v[conIndID]) == cls.oid && owner == nil {
				owner = &Constraint{Name: v[conName].Text(), OID: datumOID(v[conRelID])}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if owner != nil {
			tname := ""
			if tc, err := c.classByOID(snap, owner.OID); err == nil && tc != nil {
				tname = tc.name
			}
			return nil, &errs.Error{Code: CodeDependentObjectsStillExist,
				Message: fmt.Sprintf("cannot drop index %s because constraint %s on table %s requires it", cls.name, owner.Name, tname),
				Hint:    fmt.Sprintf("You can drop constraint %s on table %s instead.", owner.Name, tname)}
		}
		if err := c.dropIndexRows(ctx, tx, cls, rows[0].tid); err != nil {
			return nil, err
		}
		return nil, tx.CommandCounterIncrement()
	}
}

// classByOID returns the pg_class row with the given OID, or nil.
func (c *Catalog) classByOID(snap *txn.Snapshot, oid uint32) (*classRow, error) {
	var out *classRow
	err := c.scan(PgClassOID, snap, func(tid tuple.TID, v []types.Datum) error {
		if datumOID(v[relOID]) == oid {
			r := decodeClass(tid, v)
			out = &r
		}
		return nil
	})
	return out, err
}

// dropIndexRows deletes the pg_class row cls and the pg_index row at
// indexTID of an index and schedules its file for unlinking at commit.
func (c *Catalog) dropIndexRows(ctx context.Context, tx *txn.Txn, cls *classRow, indexTID tuple.TID) error {
	if err := c.deleteRow(ctx, tx, PgClassOID, cls.tid); err != nil {
		return err
	}
	if err := c.deleteRow(ctx, tx, PgIndexOID, indexTID); err != nil {
		return err
	}
	rf := smgr.RelFileID(cls.relfile)
	tx.DropRelOnCommit(rf)
	tx.OnEnd(func(committed bool) {
		if committed {
			c.evict(rf)
		}
	})
	return nil
}

// dropTableIndexes drops the indexes of table tableOID (DROP TABLE). The
// caller holds AccessExclusive on the table.
func (c *Catalog) dropTableIndexes(ctx context.Context, tx *txn.Txn, snap *txn.Snapshot, tableOID uint32) error {
	rows, err := c.indexRows(snap, func(r indexRow) bool { return r.tableOID == tableOID })
	if err != nil {
		return err
	}
	for _, r := range rows {
		cls, err := c.classByOID(snap, r.indexOID)
		if err != nil {
			return err
		}
		if cls == nil {
			return errs.New(errs.InternalError, "catalog: index %d has no pg_class row", r.indexOID)
		}
		if err := c.dropIndexRows(ctx, tx, cls, r.tid); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Verification (amcheck)

// IndexCheck is the result of verifying one index.
type IndexCheck struct {
	Table, Index string
	// Entries is the number of index entries, Tuples the number of heap
	// tuples not dead to everyone, Live the number of those live to a
	// dirty snapshot.
	Entries, Tuples, Live int
	Stats                 *btree.Stats
}

// VerifyIndexes checks every index of every user table (see
// VerifyTableIndexes), in transaction tx.
func (c *Catalog) VerifyIndexes(ctx context.Context, tx *txn.Txn) ([]IndexCheck, error) {
	list, err := c.ListTables(ctx, tx, false)
	if err != nil {
		return nil, err
	}
	var out []IndexCheck
	for _, ti := range list {
		r, err := c.VerifyTableIndexes(ctx, tx, ti.Schema, ti.Name)
		if err != nil {
			return out, err
		}
		out = append(out, r...)
	}
	return out, nil
}

// VerifyTableIndexes checks the indexes of a table, like PostgreSQL's
// amcheck (bt_index_parent_check with heapallindexed) plus a reverse
// check, taking a Share lock on the table so that no other transaction
// writes it meanwhile:
//
//   - the B+tree structure (btree.Index.Verify);
//   - every heap tuple whose inserter did not abort has exactly one index
//     entry, with the key computed from the tuple;
//   - every index entry points to an existing heap tuple whose key matches
//     (entries of aborted inserts are allowed: indexes are not cleaned
//     before VACUUM);
//   - for unique indexes: no two tuples live to a dirty snapshot have equal
//     keys without NULLs.
//
// A violation is error XX002 (index_corrupted). Run it in a transaction
// that has not written the table.
func (c *Catalog) VerifyTableIndexes(ctx context.Context, tx *txn.Txn, schema, name string) ([]IndexCheck, error) {
	if err := tx.Usable(); err != nil {
		return nil, err
	}
	d, err := c.LookupTableLock(ctx, tx, schema, name, lock.Share)
	if err != nil {
		return nil, err
	}
	rel, err := c.relation(d.RelFileNode, d.TupleDesc())
	if err != nil {
		return nil, err
	}
	var out []IndexCheck
	for i := range d.Indexes {
		r, err := c.verifyIndex(tx, d, rel, &d.Indexes[i])
		if err != nil {
			return out, fail(tx, err)
		}
		out = append(out, *r)
	}
	return out, nil
}

func (c *Catalog) verifyIndex(tx *txn.Txn, d *TableDesc, rel *heap.Relation, ixd *IndexDesc) (*IndexCheck, error) {
	corrupt := func(format string, args ...any) error {
		return errs.New(CodeIndexCorrupted, "index %q of table %q: %s", ixd.Name, d.Name, fmt.Sprintf(format, args...))
	}
	ti, err := c.tableIndex(d, ixd)
	if err != nil {
		return nil, err
	}
	res := &IndexCheck{Table: d.Name, Index: ixd.Name}
	if res.Stats, err = ti.Tree.Verify(); err != nil {
		return nil, corrupt("%v", err)
	}
	sc, err := ti.Tree.Scan(btree.ScanOptions{})
	if err != nil {
		return nil, err
	}
	var entries []btree.Entry
	byTID := map[tuple.TID]int{}
	for {
		e, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, corrupt("scan: %v", err)
		}
		if _, dup := byTID[e.TID]; dup {
			return nil, corrupt("heap TID %s has several entries", e.TID)
		}
		byTID[e.TID] = len(entries)
		entries = append(entries, e)
	}
	res.Entries = len(entries)
	if res.Stats.LeafItems-res.Stats.DeadItems != len(entries) {
		return nil, corrupt("scan returned %d entries, tree has %d leaf items", len(entries), res.Stats.LeafItems)
	}
	keyEqual := func(a, b []types.Datum) bool {
		for i := range a {
			if a[i].IsNull() != b[i].IsNull() {
				return false
			}
			if a[i].IsNull() {
				continue
			}
			if r, err := types.Compare(a[i], b[i]); err != nil || r != 0 {
				return false
			}
		}
		return true
	}
	hsc, err := rel.Scan(heap.SeeAll)
	if err != nil {
		return nil, err
	}
	live := map[tuple.TID]bool{}
	seen := make([]bool, len(entries))
	vals := make([]types.Datum, len(d.Columns))
	for {
		tid, tup, err := hsc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if err := rel.Deform(tup, vals); err != nil {
			return nil, err
		}
		key := ti.Key(vals)
		h := txn.HeaderOf(tup)
		r, err := txn.SatisfiesDirty(h, tx.XID(), c.m)
		if err != nil {
			return nil, err
		}
		i, has := byTID[tid]
		if has {
			seen[i] = true
			if !keyEqual(entries[i].Key, key) {
				return nil, corrupt("entry (%s) for heap TID %s does not match the tuple's key (%s)",
					table.FormatKey(entries[i].Key), tid, table.FormatKey(key))
			}
		}
		if table.XminAborted(h, r) {
			continue
		}
		res.Tuples++
		if !has {
			return nil, corrupt("heap tuple %s (key %s, xmin %d) has no index entry", tid, table.FormatKey(key), h.Xmin)
		}
		if r.Visible {
			res.Live++
			live[tid] = true
		}
	}
	for i, ok := range seen {
		if !ok {
			return nil, corrupt("entry (%s) points to nonexistent heap tuple %s", table.FormatKey(entries[i].Key), entries[i].TID)
		}
	}
	if ixd.Unique {
		for i := 0; i < len(entries); {
			j := i + 1
			for j < len(entries) && keyEqual(entries[i].Key, entries[j].Key) {
				j++
			}
			n := 0
			for k := i; k < j; k++ {
				if live[entries[k].TID] {
					n++
				}
			}
			if n > 1 && !hasNullKey(entries[i].Key) {
				return nil, corrupt("unique key (%s) has %d live tuples", table.FormatKey(entries[i].Key), n)
			}
			i = j
		}
	}
	return res, nil
}

func hasNullKey(k []types.Datum) bool {
	for _, d := range k {
		if d.IsNull() {
			return true
		}
	}
	return false
}
