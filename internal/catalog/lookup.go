package catalog

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/parser"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// TableDesc describes a table as recorded in the catalogs (PostgreSQL's
// relcache entry). It is a private copy.
type TableDesc struct {
	OID         uint32
	Name        string
	Namespace   uint32 // pg_namespace OID
	Schema      string // namespace name
	RelFileNode smgr.RelFileID
	Kind        string // pg_class.relkind ("r")
	Columns     []Column
	// Checks are the CHECK constraints, ordered by name (the order in
	// which PostgreSQL evaluates them).
	Checks []Check
	// Constraints are all constraints (contype n, c, p, u), ordered by
	// name.
	Constraints []Constraint
	// Indexes are the table's indexes, ordered by OID (the order in which
	// PostgreSQL inserts into them and checks uniqueness).
	Indexes []IndexDesc
}

// Column is a column of a table (a pg_attribute row plus its default).
type Column struct {
	Name    string
	Num     int // attnum, 1-based
	Type    types.ID
	Typmod  int32
	NotNull bool
	// Default is the DEFAULT expression, parsed back from DefaultText;
	// nil if the column has no default.
	Default     ast.Expr
	DefaultText string // pg_attrdef.adbin (deparsed SQL); "" if none
}

// Check is a CHECK constraint.
type Check struct {
	Name string
	Expr ast.Expr
	Text string // pg_constraint.conbin
}

// Constraint is a pg_constraint row.
type Constraint struct {
	OID     uint32
	Name    string
	Type    ConstraintType
	Columns []int    // conkey: attnums (NOT NULL, PRIMARY KEY, UNIQUE)
	Expr    ast.Expr // CHECK
	Text    string   // conbin (CHECK)
	// IndexOID is conindid: the index enforcing a PRIMARY KEY or UNIQUE
	// constraint (0 for other constraints).
	IndexOID uint32
}

// ConstraintType is pg_constraint.contype.
type ConstraintType string

// Constraint types.
const (
	ConstraintCheck      ConstraintType = "c"
	ConstraintNotNull    ConstraintType = "n"
	ConstraintPrimaryKey ConstraintType = "p"
	ConstraintUnique     ConstraintType = "u"
)

// TupleDesc returns the tuple descriptor of the table's rows.
func (d *TableDesc) TupleDesc() *tuple.Desc {
	attrs := make([]tuple.Attribute, len(d.Columns))
	for i, c := range d.Columns {
		attrs[i] = tuple.Attribute{Name: c.Name, Type: c.Type, Typmod: c.Typmod, NotNull: c.NotNull}
	}
	return tuple.NewDesc(attrs...)
}

// Column returns the column named name, or nil.
func (d *TableDesc) Column(name string) *Column {
	for i := range d.Columns {
		if d.Columns[i].Name == name {
			return &d.Columns[i]
		}
	}
	return nil
}

// PrimaryKey returns the attnums of the primary key, or nil.
func (d *TableDesc) PrimaryKey() []int {
	for _, c := range d.Constraints {
		if c.Type == ConstraintPrimaryKey {
			return c.Columns
		}
	}
	return nil
}

// IsSystem reports whether the table is a system catalog.
func (d *TableDesc) IsSystem() bool { return d.Namespace == PgCatalogNamespace }

// Notice is an informational message for the client (PostgreSQL's
// NOTICE), e.g. for CREATE TABLE IF NOT EXISTS of an existing table.
type Notice struct {
	Code    errs.Code
	Message string
}

func (n *Notice) String() string { return n.Message }

// TableInfo is an entry of ListTables.
type TableInfo struct {
	OID    uint32
	Schema string
	Name   string
	Kind   string
}

// classRow is a decoded pg_class row.
type classRow struct {
	tid     tuple.TID
	oid     uint32
	name    string
	ns      uint32
	kind    string
	relfile uint32
}

func decodeClass(tid tuple.TID, v []types.Datum) classRow {
	return classRow{tid: tid, oid: datumOID(v[relOID]), name: v[relName].Text(), ns: datumOID(v[relNamespace]),
		kind: v[relKind].Text(), relfile: datumOID(v[relFileNode])}
}

// namespaces returns all namespaces visible to snap: OID -> name.
func (c *Catalog) namespaces(snap *txn.Snapshot) (map[uint32]string, error) {
	out := map[uint32]string{}
	err := c.scan(PgNamespaceOID, snap, func(_ tuple.TID, v []types.Datum) error {
		out[datumOID(v[nspOID])] = v[nspName].Text()
		return nil
	})
	return out, err
}

// searchPath resolves schema to the namespaces to search, in order: the
// named one, or pg_catalog then public for an unqualified name (pg_catalog
// is implicitly first in PostgreSQL's search path). An unknown schema is
// error 3F000.
func (c *Catalog) searchPath(snap *txn.Snapshot, schema string) ([]uint32, error) {
	if schema == "" {
		return []uint32{PgCatalogNamespace, PublicNamespace}, nil
	}
	nss, err := c.namespaces(snap)
	if err != nil {
		return nil, err
	}
	for oid, name := range nss {
		if name == schema {
			return []uint32{oid}, nil
		}
	}
	return nil, errs.New(errs.InvalidSchemaName, "schema %q does not exist", schema)
}

// findClass returns the pg_class row of the table name in the first
// namespace of path containing it, as seen by snap.
func (c *Catalog) findClass(snap *txn.Snapshot, path []uint32, name string) (*classRow, error) {
	var found []classRow
	err := c.scan(PgClassOID, snap, func(tid tuple.TID, v []types.Datum) error {
		if v[relName].Text() == name && slices.Contains(path, datumOID(v[relNamespace])) {
			found = append(found, decodeClass(tid, v))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, ns := range path {
		for i := range found {
			if found[i].ns == ns {
				return &found[i], nil
			}
		}
	}
	return nil, nil
}

// lookupLocked finds the table, locks it in mode and returns its row read
// after the lock was granted (PostgreSQL's RangeVarGetRelidExtended): if a
// concurrent DROP or CREATE changed what the name refers to while we
// waited, the name is resolved again and the new table locked. It returns
// nil if the name does not exist. Locks of relations that turned out not
// to be the one are kept until the transaction ends.
func (c *Catalog) lookupLocked(ctx context.Context, tx *txn.Txn, schema, name string, mode lock.Mode) (*classRow, *txn.Snapshot, error) {
	var locked uint32
	haveLock := false
	for {
		snap, err := tx.CatalogSnapshot()
		if err != nil {
			return nil, nil, err
		}
		path, err := c.searchPath(snap, schema)
		if err != nil {
			return nil, nil, err
		}
		cls, err := c.findClass(snap, path, name)
		if err != nil || cls == nil {
			return nil, nil, err
		}
		if haveLock && cls.oid == locked {
			return cls, snap, nil
		}
		if err := tx.LockOnce(ctx, lock.RelationTag(DatabaseOID, cls.oid), mode); err != nil {
			return nil, nil, err
		}
		locked, haveLock = cls.oid, true
	}
}

func qualified(schema, name string) string {
	if schema == "" {
		return name
	}
	return schema + "." + name
}

// LookupTable resolves a table name (schema "" searches pg_catalog, then
// public), takes AccessShare on it (held until the transaction ends, as in
// PostgreSQL) and returns its descriptor read with a fresh catalog
// snapshot: committed DDL of others and the transaction's own DDL of
// earlier commands are visible. An unknown table is error 42P01.
func (c *Catalog) LookupTable(ctx context.Context, tx *txn.Txn, schema, name string) (*TableDesc, error) {
	return c.LookupTableLock(ctx, tx, schema, name, lock.AccessShare)
}

// LookupTableLock is LookupTable taking the given lock mode (e.g.
// RowExclusive for INSERT/UPDATE/DELETE, as PostgreSQL's parser does).
func (c *Catalog) LookupTableLock(ctx context.Context, tx *txn.Txn, schema, name string, mode lock.Mode) (*TableDesc, error) {
	if err := tx.Usable(); err != nil {
		return nil, err
	}
	d, err := c.lookupTable(ctx, tx, schema, name, mode)
	if err == nil && d == nil {
		err = errs.New(errs.UndefinedTable, "relation %q does not exist", qualified(schema, name))
	}
	if err != nil {
		tx.Fail(err)
		return nil, err
	}
	return d, nil
}

func (c *Catalog) lookupTable(ctx context.Context, tx *txn.Txn, schema, name string, mode lock.Mode) (*TableDesc, error) {
	cls, snap, err := c.lookupLocked(ctx, tx, schema, name, mode)
	if err != nil || cls == nil {
		return nil, err
	}
	if cls.kind == RelKindIndex {
		return nil, errs.New(CodeWrongObjectType, "\"%s\" is an index", cls.name)
	}
	return c.buildDesc(snap, cls)
}

// buildDesc reads the columns, defaults and constraints of a table.
func (c *Catalog) buildDesc(snap *txn.Snapshot, cls *classRow) (*TableDesc, error) {
	nss, err := c.namespaces(snap)
	if err != nil {
		return nil, err
	}
	d := &TableDesc{OID: cls.oid, Name: cls.name, Namespace: cls.ns, Schema: nss[cls.ns],
		RelFileNode: smgr.RelFileID(cls.relfile), Kind: cls.kind}
	err = c.scan(PgAttributeOID, snap, func(_ tuple.TID, v []types.Datum) error {
		if datumOID(v[attRelID]) != cls.oid || v[attIsDropped].Bool() {
			return nil
		}
		d.Columns = append(d.Columns, Column{Name: v[attName].Text(), Num: int(v[attNum].Int4()),
			Type: types.ID(datumOID(v[attTypID])), Typmod: v[attTypmod].Int4(), NotNull: v[attNotNull].Bool()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(d.Columns, func(a, b Column) int { return a.Num - b.Num })
	for i, col := range d.Columns {
		if col.Num != i+1 {
			return nil, errs.New(errs.InternalError, "catalog: relation %d has attnum %d at position %d", cls.oid, col.Num, i+1)
		}
	}
	err = c.scan(PgAttrdefOID, snap, func(_ tuple.TID, v []types.Datum) error {
		if datumOID(v[adRelID]) != cls.oid {
			return nil
		}
		n := int(v[adNum].Int4())
		if n < 1 || n > len(d.Columns) {
			return errs.New(errs.InternalError, "catalog: default for nonexistent column %d of relation %d", n, cls.oid)
		}
		e, err := parser.ParseExpr(v[adBin].Text())
		if err != nil {
			return errs.Wrap(errs.InternalError, err, "catalog: invalid default of column %d of relation %d", n, cls.oid)
		}
		d.Columns[n-1].Default, d.Columns[n-1].DefaultText = e, v[adBin].Text()
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = c.scan(PgConstraintOID, snap, func(_ tuple.TID, v []types.Datum) error {
		if datumOID(v[conRelID]) != cls.oid {
			return nil
		}
		con := Constraint{OID: datumOID(v[conOID]), Name: v[conName].Text(), Type: ConstraintType(v[conType].Text()), IndexOID: datumOID(v[conIndID])}
		if !v[conKey].IsNull() {
			keys, err := parseIntArray(v[conKey].Text())
			if err != nil {
				return errs.Wrap(errs.InternalError, err, "catalog: constraint %q", con.Name)
			}
			con.Columns = keys
		}
		if !v[conBin].IsNull() {
			con.Text = v[conBin].Text()
			e, err := parser.ParseExpr(con.Text)
			if err != nil {
				return errs.Wrap(errs.InternalError, err, "catalog: invalid expression of constraint %q", con.Name)
			}
			con.Expr = e
		}
		d.Constraints = append(d.Constraints, con)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(d.Constraints, func(a, b Constraint) int { return strings.Compare(a.Name, b.Name) })
	for _, con := range d.Constraints {
		if con.Type == ConstraintCheck {
			d.Checks = append(d.Checks, Check{Name: con.Name, Expr: con.Expr, Text: con.Text})
		}
	}
	if d.Indexes, err = c.tableIndexes(snap, cls.oid); err != nil {
		return nil, err
	}
	return d, nil
}

// ListTables returns the tables visible to a fresh catalog snapshot,
// ordered by schema and name (psql's \dt). System catalogs are included
// only if includeSystem. No locks are taken.
func (c *Catalog) ListTables(ctx context.Context, tx *txn.Txn, includeSystem bool) ([]TableInfo, error) {
	snap, err := tx.CatalogSnapshot()
	if err != nil {
		return nil, err
	}
	nss, err := c.namespaces(snap)
	if err != nil {
		tx.Fail(err)
		return nil, err
	}
	var out []TableInfo
	err = c.scan(PgClassOID, snap, func(tid tuple.TID, v []types.Datum) error {
		cls := decodeClass(tid, v)
		if cls.ns == PgCatalogNamespace && !includeSystem || cls.kind != RelKindTable {
			return nil
		}
		out = append(out, TableInfo{OID: cls.oid, Schema: nss[cls.ns], Name: cls.name, Kind: cls.kind})
		return nil
	})
	if err != nil {
		tx.Fail(err)
		return nil, err
	}
	slices.SortFunc(out, func(a, b TableInfo) int {
		if a.Schema != b.Schema {
			return strings.Compare(a.Schema, b.Schema)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// formatIntArray renders attnums as PostgreSQL's int2[] text form.
func formatIntArray(a []int) string {
	parts := make([]string, len(a))
	for i, v := range a {
		parts[i] = strconv.Itoa(v)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func parseIntArray(s string) ([]int, error) {
	inner, ok := strings.CutPrefix(s, "{")
	if ok {
		inner, ok = strings.CutSuffix(inner, "}")
	}
	if !ok {
		return nil, fmt.Errorf("malformed array %q", s)
	}
	if inner == "" {
		return []int{}, nil
	}
	var out []int
	for _, p := range strings.Split(inner, ",") {
		v, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("malformed array %q", s)
		}
		out = append(out, v)
	}
	return out, nil
}
