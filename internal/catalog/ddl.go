package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/access/heap"
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/lock"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/txn"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// TableSpec is the definition of a table to create.
type TableSpec struct {
	Schema      string // "" means public
	Name        string
	IfNotExists bool
	Columns     []ColumnSpec
	// Constraints are CHECK, PRIMARY KEY and UNIQUE constraints (column
	// constraints included, with Columns naming the column for PRIMARY
	// KEY / UNIQUE).
	Constraints []ConstraintSpec
}

// ColumnSpec is a column definition.
type ColumnSpec struct {
	Name    string
	Type    types.ID
	Typmod  int32 // types.NoTypmod if none; see ResolveType
	NotNull bool
	// NotNullName names the NOT NULL constraint ("" = generated
	// <table>_<column>_not_null).
	NotNullName string
	Default     ast.Expr // nil if none
}

// ConstraintSpec is a CHECK, PRIMARY KEY or UNIQUE constraint.
type ConstraintSpec struct {
	Name    string // "" = generated as PostgreSQL does
	Type    ConstraintType
	Columns []string // PRIMARY KEY, UNIQUE
	Expr    ast.Expr // CHECK
}

// SpecFromAST converts a parsed CREATE TABLE statement to a TableSpec,
// resolving the column types (ResolveType). Errors carry SQLSTATEs as
// PostgreSQL's (42601 for conflicting NULL/NOT NULL or several DEFAULTs,
// 0A000 for unsupported features).
func SpecFromAST(stmt *ast.CreateTableStmt) (*TableSpec, error) {
	if stmt.Table.Catalog != "" && stmt.Table.Catalog != DatabaseName {
		return nil, errs.New(errs.FeatureNotSupported, "cross-database references are not implemented: %s", ast.String(stmt.Table))
	}
	spec := &TableSpec{Schema: stmt.Table.Schema, Name: stmt.Table.Name, IfNotExists: stmt.IfNotExists}
	for _, cd := range stmt.Columns {
		typ, typmod, err := ResolveType(cd.Type)
		if err != nil {
			return nil, err
		}
		col := ColumnSpec{Name: cd.Name, Type: typ, Typmod: typmod}
		sawNull, sawNotNull, sawDefault := false, false, false
		for _, con := range cd.Constraints {
			switch con.Kind {
			case ast.ConstraintNotNull:
				if sawNull {
					return nil, errs.New(errs.SyntaxError, "conflicting NULL/NOT NULL declarations for column %q of table %q", cd.Name, spec.Name)
				}
				sawNotNull = true
				col.NotNull = true
				if con.Name != "" {
					col.NotNullName = con.Name
				}
			case ast.ConstraintNull:
				if sawNotNull {
					return nil, errs.New(errs.SyntaxError, "conflicting NULL/NOT NULL declarations for column %q of table %q", cd.Name, spec.Name)
				}
				sawNull = true
			case ast.ConstraintDefault:
				if sawDefault {
					return nil, errs.New(errs.SyntaxError, "multiple default values specified for column %q of table %q", cd.Name, spec.Name)
				}
				sawDefault = true
				col.Default = con.Expr
			case ast.ConstraintCheck:
				if con.NoInherit {
					return nil, errs.New(errs.FeatureNotSupported, "NO INHERIT is not supported")
				}
				spec.Constraints = append(spec.Constraints, ConstraintSpec{Name: con.Name, Type: ConstraintCheck, Expr: con.Expr})
			case ast.ConstraintPrimaryKey:
				spec.Constraints = append(spec.Constraints, ConstraintSpec{Name: con.Name, Type: ConstraintPrimaryKey, Columns: []string{cd.Name}})
			case ast.ConstraintUnique:
				spec.Constraints = append(spec.Constraints, ConstraintSpec{Name: con.Name, Type: ConstraintUnique, Columns: []string{cd.Name}})
			default:
				return nil, errs.New(errs.FeatureNotSupported, "unsupported column constraint")
			}
		}
		spec.Columns = append(spec.Columns, col)
	}
	for _, con := range stmt.Constraints {
		cs := ConstraintSpec{Name: con.Name, Expr: con.Expr}
		for _, id := range con.Columns {
			cs.Columns = append(cs.Columns, id.Name)
		}
		switch con.Kind {
		case ast.ConstraintCheck:
			if con.NoInherit {
				return nil, errs.New(errs.FeatureNotSupported, "NO INHERIT is not supported")
			}
			cs.Type = ConstraintCheck
		case ast.ConstraintPrimaryKey:
			cs.Type = ConstraintPrimaryKey
		case ast.ConstraintUnique:
			cs.Type = ConstraintUnique
		default:
			return nil, errs.New(errs.FeatureNotSupported, "unsupported table constraint")
		}
		spec.Constraints = append(spec.Constraints, cs)
	}
	return spec, nil
}

// fail marks tx failed because of err (PostgreSQL aborts the transaction
// block on any error) and returns err.
func fail(tx *txn.Txn, err error) error {
	if err != nil {
		tx.Fail(err)
	}
	return err
}

// plannedConstraint is a constraint ready to be stored.
type plannedConstraint struct {
	name string
	typ  ConstraintType
	keys []int
	expr ast.Expr
	text string
}

// CreateTable creates a table (PostgreSQL's DefineRelation +
// heap_create_with_catalog) in transaction tx and returns its descriptor:
//
//   - the table gets a new OID (txn.Manager.AllocOID), which is also its
//     relation file id, and is locked AccessExclusive;
//   - its pg_class row is inserted after checking that no other row with
//     the same name and namespace exists, waiting for transactions that
//     are inserting or deleting such a row (like PostgreSQL's unique index
//     on pg_class): a concurrent CREATE of the same name fails with 42P07
//     once the other transaction commits and proceeds if it aborts;
//   - the relation file is created (WAL-logged) and scheduled for
//     unlinking if tx aborts (txn.Txn.DropRelOnAbort);
//   - pg_attribute, pg_attrdef and pg_constraint rows are inserted;
//     PRIMARY KEY implies NOT NULL; constraint names are generated as in
//     PostgreSQL (<table>_<col>_check, <table>_check, <table>_pkey,
//     <table>_<cols>_key, <table>_<col>_not_null), avoiding the names of
//     existing relations for PRIMARY KEY and UNIQUE, which get a unique
//     index of the same name (primary key first; conindid);
//   - the command counter is incremented, so the table is visible to the
//     transaction's next commands, and to others once tx commits.
//
// If the table exists and spec.IfNotExists, nothing is created and a
// notice is returned with a nil descriptor. Errors: 42P07 duplicate
// table, 3F000 unknown schema, 42501 creating in pg_catalog, 42701
// duplicate column, 42703 unknown column in a key or CHECK, 42P16 several
// primary keys, 42710 duplicate constraint name, 42704 unknown type,
// 54011 too many columns. Any error puts tx into the failed state.
//
// DEFAULT and CHECK expressions are stored as SQL text (ast.String) and
// are not type-checked here: the analyzer checks them when it uses them.
func (c *Catalog) CreateTable(ctx context.Context, tx *txn.Txn, spec *TableSpec) (*TableDesc, *Notice, error) {
	if err := tx.Usable(); err != nil {
		return nil, nil, err
	}
	d, notice, err := c.createTable(ctx, tx, spec)
	if err != nil {
		return nil, nil, fail(tx, err)
	}
	return d, notice, nil
}

func (c *Catalog) createTable(ctx context.Context, tx *txn.Txn, spec *TableSpec) (*TableDesc, *Notice, error) {
	if spec.Name == "" {
		return nil, nil, errs.New(errs.SyntaxError, "zero-length table name")
	}
	snap, err := tx.CatalogSnapshot()
	if err != nil {
		return nil, nil, err
	}
	nsOID := PublicNamespace
	schema := PublicSchema
	if spec.Schema != "" {
		path, err := c.searchPath(snap, spec.Schema)
		if err != nil {
			return nil, nil, err
		}
		nsOID, schema = path[0], spec.Schema
	}
	if nsOID == PgCatalogNamespace {
		return nil, nil, &errs.Error{Code: errs.InsufficientPrivilege,
			Message: fmt.Sprintf("permission denied to create %q", schema+"."+spec.Name),
			Detail:  "System catalog modifications are currently disallowed."}
	}
	d, cons, err := c.planTable(spec, nsOID, schema)
	if err != nil {
		return nil, nil, err
	}
	if err := c.chooseConstraintNames(snap, d, cons); err != nil {
		return nil, nil, err
	}

	// Take the catalog locks before nameMu (nothing may block under it).
	for _, cat := range []uint32{PgClassOID, PgAttributeOID, PgAttrdefOID, PgConstraintOID, PgIndexOID} {
		if err := c.cat(cat).tbl.LockTable(ctx, tx, lock.RowExclusive); err != nil {
			return nil, nil, err
		}
	}
	if _, err := tx.AssignXID(); err != nil {
		return nil, nil, err
	}
	oid, err := c.m.AllocOID()
	if err != nil {
		return nil, nil, err
	}
	d.OID, d.RelFileNode = oid, smgr.RelFileID(oid)
	if err := tx.LockOnce(ctx, lock.RelationTag(DatabaseOID, oid), lock.AccessExclusive); err != nil {
		return nil, nil, err
	}
	checks := 0
	for _, pc := range cons {
		if pc.typ == ConstraintCheck {
			checks++
		}
	}
	exists, err := c.insertClassUnique(ctx, tx, nsOID, spec.Name, classValues(oid, spec.Name, nsOID, RelKindTable, oid, len(d.Columns), checks))
	if err != nil {
		return nil, nil, err
	}
	if exists {
		if spec.IfNotExists {
			return nil, &Notice{Code: errs.DuplicateTable, Message: fmt.Sprintf("relation %q already exists, skipping", spec.Name)}, nil
		}
		return nil, nil, errs.New(errs.DuplicateTable, "relation %q already exists", spec.Name)
	}

	// The file: scheduled for unlinking at abort before it exists, so
	// that no failure path can leak it.
	rf := d.RelFileNode
	tx.DropRelOnAbort(rf)
	tx.OnEnd(func(committed bool) {
		if !committed {
			c.evict(rf)
		}
	})
	rel, err := heap.CreateLogged(c.e, rf, d.TupleDesc())
	if err != nil {
		return nil, nil, errs.Wrap(errs.InternalError, err, "could not create relation file for %q", spec.Name)
	}
	c.relMu.Lock()
	c.rels[rf] = rel
	c.relMu.Unlock()

	for i := range d.Columns {
		col := &d.Columns[i]
		if err := c.insertRow(ctx, tx, PgAttributeOID, attributeValues(oid, col)); err != nil {
			return nil, nil, err
		}
		if col.DefaultText == "" {
			continue
		}
		adOID, err := c.m.AllocOID()
		if err != nil {
			return nil, nil, err
		}
		if err := c.insertRow(ctx, tx, PgAttrdefOID, []types.Datum{oidDatum(adOID), oidDatum(oid),
			types.NewInt4(int32(col.Num)), types.NewText(col.DefaultText)}); err != nil {
			return nil, nil, err
		}
	}
	// The indexes of PRIMARY KEY and UNIQUE constraints, primary key first
	// (as PostgreSQL creates them), named after their constraints.
	indexOf := map[*plannedConstraint]uint32{}
	for _, pass := range []ConstraintType{ConstraintPrimaryKey, ConstraintUnique} {
		for _, pc := range cons {
			if pc.typ != pass {
				continue
			}
			n := len(pc.keys)
			ip := &indexPlan{name: pc.name, cols: pc.keys, desc: make([]bool, n), nullsFirst: make([]bool, n),
				unique: true, primary: pc.typ == ConstraintPrimaryKey}
			ix, _, err := c.buildIndex(ctx, tx, d, ip, false)
			if err != nil {
				return nil, nil, err
			}
			indexOf[pc] = ix.OID
			d.Indexes = append(d.Indexes, *ix)
		}
	}
	for _, pc := range cons {
		conOID, err := c.m.AllocOID()
		if err != nil {
			return nil, nil, err
		}
		con := Constraint{OID: conOID, Name: pc.name, Type: pc.typ, Columns: pc.keys, Expr: pc.expr, Text: pc.text, IndexOID: indexOf[pc]}
		vals := []types.Datum{oidDatum(conOID), types.NewText(pc.name), oidDatum(nsOID), types.NewText(string(pc.typ)),
			oidDatum(oid), oidDatum(con.IndexOID), textOrNull(formatIntArray(pc.keys), pc.keys != nil), textOrNull(pc.text, pc.expr != nil)}
		if err := c.insertRow(ctx, tx, PgConstraintOID, vals); err != nil {
			return nil, nil, err
		}
		d.Constraints = append(d.Constraints, con)
	}
	slices.SortFunc(d.Constraints, func(a, b Constraint) int { return strings.Compare(a.Name, b.Name) })
	for _, con := range d.Constraints {
		if con.Type == ConstraintCheck {
			d.Checks = append(d.Checks, Check{Name: con.Name, Expr: con.Expr, Text: con.Text})
		}
	}
	if err := tx.CommandCounterIncrement(); err != nil {
		return nil, nil, err
	}
	return d, nil, nil
}

// planTable validates spec and builds the descriptor (without OIDs) and
// the constraints (without generated names).
func (c *Catalog) planTable(spec *TableSpec, nsOID uint32, schema string) (*TableDesc, []*plannedConstraint, error) {
	if len(spec.Columns) > MaxColumns {
		return nil, nil, errs.New(errs.TooManyColumns, "tables can have at most %d columns", MaxColumns)
	}
	d := &TableDesc{Name: spec.Name, Namespace: nsOID, Schema: schema, Kind: RelKindTable}
	attnum := map[string]int{}
	for i, cs := range spec.Columns {
		if cs.Name == "" {
			return nil, nil, errs.New(errs.SyntaxError, "zero-length column name")
		}
		if _, dup := attnum[cs.Name]; dup {
			return nil, nil, errs.New(errs.DuplicateColumn, "column %q specified more than once", cs.Name)
		}
		if err := checkType(cs.Type, cs.Typmod); err != nil {
			return nil, nil, err
		}
		attnum[cs.Name] = i + 1
		col := Column{Name: cs.Name, Num: i + 1, Type: cs.Type, Typmod: cs.Typmod, NotNull: cs.NotNull}
		if cs.Default != nil {
			if err := checkDefaultExpr(cs.Default); err != nil {
				return nil, nil, err
			}
			col.Default, col.DefaultText = cs.Default, ast.String(cs.Default)
		}
		d.Columns = append(d.Columns, col)
	}
	var cons []*plannedConstraint
	notNullName := map[int]string{}
	havePK := false
	for _, cs := range spec.Constraints {
		pc := &plannedConstraint{name: cs.Name, typ: cs.Type}
		switch cs.Type {
		case ConstraintCheck:
			if cs.Expr == nil {
				return nil, nil, errs.New(errs.InternalError, "catalog: CHECK constraint without expression")
			}
			cols, err := checkCheckExpr(cs.Expr, spec.Name, attnum)
			if err != nil {
				return nil, nil, err
			}
			pc.expr, pc.text = cs.Expr, ast.String(cs.Expr)
			pc.keys = cols // used for naming only; CHECKs store no conkey
		case ConstraintPrimaryKey, ConstraintUnique:
			what := "primary key"
			if cs.Type == ConstraintPrimaryKey {
				if havePK {
					return nil, nil, errs.New(errs.InvalidTableDefinition, "multiple primary keys for table %q are not allowed", spec.Name)
				}
				havePK = true
			} else {
				what = "unique"
			}
			if len(cs.Columns) == 0 {
				return nil, nil, errs.New(errs.SyntaxError, "%s constraint without columns", what)
			}
			for _, name := range cs.Columns {
				n, ok := attnum[name]
				if !ok {
					return nil, nil, errs.New(errs.UndefinedColumn, "column %q named in key does not exist", name)
				}
				if slices.Contains(pc.keys, n) {
					return nil, nil, errs.New(errs.DuplicateColumn, "column %q appears twice in %s constraint", name, what)
				}
				pc.keys = append(pc.keys, n)
				if cs.Type == ConstraintPrimaryKey {
					d.Columns[n-1].NotNull = true
				}
			}
		default:
			return nil, nil, errs.New(errs.InternalError, "catalog: unsupported constraint type %q", cs.Type)
		}
		cons = append(cons, pc)
	}
	for i, cs := range spec.Columns {
		if cs.NotNullName != "" {
			notNullName[i+1] = cs.NotNullName
		}
	}
	for i := range d.Columns {
		if d.Columns[i].NotNull {
			cons = append(cons, &plannedConstraint{name: notNullName[i+1], typ: ConstraintNotNull, keys: []int{i + 1}})
		}
	}
	return d, cons, nil
}

// checkCheckExpr checks the column references of a CHECK expression and
// returns the attnums it references (distinct, in order of appearance).
func checkCheckExpr(e ast.Expr, table string, attnum map[string]int) ([]int, error) {
	var refs []int
	var err error
	ast.Inspect(e, func(n ast.Node) bool {
		if err != nil {
			return false
		}
		switch n := n.(type) {
		case *ast.ColumnRef:
			if n.Table != "" && n.Table != table {
				err = errs.New(errs.UndefinedTable, "missing FROM-clause entry for table %q", n.Table)
				return false
			}
			num, ok := attnum[n.Column]
			if !ok {
				err = errs.New(errs.UndefinedColumn, "column %q does not exist", n.Column)
				return false
			}
			if !slices.Contains(refs, num) {
				refs = append(refs, num)
			}
		case *ast.SubqueryExpr, *ast.ExistsExpr, *ast.QuantifiedExpr:
			err = errs.New(errs.FeatureNotSupported, "cannot use subquery in check constraint")
		case *ast.InExpr:
			if n.Query != nil {
				err = errs.New(errs.FeatureNotSupported, "cannot use subquery in check constraint")
			}
		case *ast.ParamRef:
			err = errs.New(errs.FeatureNotSupported, "cannot use parameter in check constraint")
		}
		return err == nil
	})
	return refs, err
}

// checkDefaultExpr rejects column references and subqueries in a DEFAULT
// expression, as PostgreSQL does.
func checkDefaultExpr(e ast.Expr) error {
	var err error
	ast.Inspect(e, func(n ast.Node) bool {
		if err != nil {
			return false
		}
		switch n := n.(type) {
		case *ast.ColumnRef:
			err = errs.New(errs.InvalidColumnReference, "cannot use column reference in DEFAULT expression")
		case *ast.SubqueryExpr, *ast.ExistsExpr, *ast.QuantifiedExpr:
			err = errs.New(errs.FeatureNotSupported, "cannot use subquery in DEFAULT expression")
		case *ast.InExpr:
			if n.Query != nil {
				err = errs.New(errs.FeatureNotSupported, "cannot use subquery in DEFAULT expression")
			}
		case *ast.ParamRef:
			err = errs.New(errs.FeatureNotSupported, "cannot use parameter in DEFAULT expression")
		}
		return err == nil
	})
	return err
}

// chooseConstraintNames assigns PostgreSQL-style names to unnamed
// constraints (ChooseConstraintName: <table>[_<cols>]_<label>, made unique
// among the namespace's constraints by appending 1, 2, ...) and rejects
// duplicate explicit names within the table (42710).
func (c *Catalog) chooseConstraintNames(snap *txn.Snapshot, d *TableDesc, cons []*plannedConstraint) error {
	used := map[string]bool{}
	for _, pc := range cons {
		if pc.name == "" {
			continue
		}
		if used[pc.name] {
			return errs.New(errs.DuplicateObject, "constraint %q for relation %q already exists", pc.name, d.Name)
		}
		used[pc.name] = true
	}
	taken := map[string]bool{}
	err := c.scan(PgConstraintOID, snap, func(_ tuple.TID, v []types.Datum) error {
		if datumOID(v[conNamespace]) == d.Namespace {
			taken[v[conName].Text()] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	for k := range used {
		taken[k] = true
	}
	rels, err := c.relationNames(snap, d.Namespace)
	if err != nil {
		return err
	}
	rels[d.Name] = true
	for _, pc := range cons {
		if pc.name != "" {
			continue
		}
		var cols, label string
		switch pc.typ {
		case ConstraintCheck:
			label = "check"
			if len(pc.keys) == 1 {
				cols = d.Columns[pc.keys[0]-1].Name
			}
		case ConstraintNotNull:
			label, cols = "not_null", d.Columns[pc.keys[0]-1].Name
		case ConstraintPrimaryKey:
			label = "pkey"
		case ConstraintUnique:
			label = "key"
			names := make([]string, len(pc.keys))
			for i, k := range pc.keys {
				names[i] = d.Columns[k-1].Name
			}
			cols = strings.Join(names, "_")
		}
		// Constraints with an index also need a free relation name.
		isIndex := pc.typ == ConstraintPrimaryKey || pc.typ == ConstraintUnique
		name := makeObjectName(d.Name, cols, label)
		for pass := 1; taken[name] || (isIndex && rels[name]); pass++ {
			name = makeObjectName(d.Name, cols, fmt.Sprintf("%s%d", label, pass))
		}
		taken[name] = true
		pc.name = name
	}
	for _, pc := range cons {
		if pc.typ == ConstraintCheck {
			pc.keys = nil
		}
	}
	return nil
}

// makeObjectName builds name1[_name2]_label truncated to NameMaxLen bytes
// by shortening the longer of name1 and name2 first (PostgreSQL's
// makeObjectName, without multibyte awareness).
func makeObjectName(name1, name2, label string) string {
	overhead := len(label) + 1
	if name2 != "" {
		overhead++
	}
	avail := NameMaxLen - overhead
	n1, n2 := len(name1), len(name2)
	for n1+n2 > avail {
		if n1 > n2 {
			n1--
		} else {
			n2--
		}
	}
	name := name1[:n1]
	if name2 != "" {
		name += "_" + name2[:n2]
	}
	return name + "_" + label
}

// insertClassUnique inserts a pg_class row for (ns, name) unless another
// one exists. Rows of running transactions (being inserted or deleted) are
// waited for, then the check is repeated, as PostgreSQL's unique index
// check does with a dirty snapshot (so the outcome does not depend on the
// transaction's snapshot: a committed table of that name always counts,
// even in Repeatable Read). nameMu makes check and insert atomic.
func (c *Catalog) insertClassUnique(ctx context.Context, tx *txn.Txn, ns uint32, name string, vals []types.Datum) (exists bool, err error) {
	for {
		c.nameMu.Lock()
		wait, exists, err := c.dirtyFindClass(tx, ns, name)
		if err == nil && !exists && wait == txn.InvalidXID {
			err = c.insertRow(ctx, tx, PgClassOID, vals)
		}
		c.nameMu.Unlock()
		if err != nil || exists || wait == txn.InvalidXID {
			return exists, err
		}
		if err := c.m.WaitForXact(ctx, tx, wait); err != nil {
			return false, err
		}
	}
}

// dirtyFindClass looks for live pg_class rows named (ns, name): exists if
// one is committed (or the transaction's own), wait is the XID of a
// running transaction inserting or deleting one.
func (c *Catalog) dirtyFindClass(tx *txn.Txn, ns uint32, name string) (wait uint64, exists bool, err error) {
	cr := c.cat(PgClassOID)
	sc, err := cr.rel.Scan(heap.SeeAll)
	if err != nil {
		return 0, false, err
	}
	vals := make([]types.Datum, len(cr.def.cols))
	for {
		_, tup, err := sc.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return wait, false, nil
			}
			return 0, false, err
		}
		if err := cr.rel.Deform(tup, vals); err != nil {
			return 0, false, err
		}
		if vals[relName].Text() != name || datumOID(vals[relNamespace]) != ns {
			continue
		}
		r, err := txn.SatisfiesDirty(txn.HeaderOf(tup), tx.XID(), c.m)
		if err != nil {
			return 0, false, err
		}
		switch {
		case !r.Visible:
		case r.XminInProgress != txn.InvalidXID:
			wait = r.XminInProgress
		case r.XmaxInProgress != txn.InvalidXID:
			wait = r.XmaxInProgress
		default:
			return 0, true, nil
		}
	}
}

// DropTable drops a table (PostgreSQL's RemoveRelations + heap_drop_with_catalog)
// in transaction tx: it takes AccessExclusive on the table (waiting for
// every transaction using it), deletes its pg_class, pg_attribute,
// pg_attrdef and pg_constraint rows (MVCC deletes: ROLLBACK restores the
// table) and schedules its file to be unlinked once tx commits
// (txn.Txn.DropRelOnCommit, WAL-logged in the commit record). The command
// counter is incremented.
//
// A missing table is error 42P01, or a notice if ifExists. System
// catalogs cannot be dropped (42501). Any error puts tx into the failed
// state.
func (c *Catalog) DropTable(ctx context.Context, tx *txn.Txn, schema, name string, ifExists bool) (*Notice, error) {
	if err := tx.Usable(); err != nil {
		return nil, err
	}
	n, err := c.dropTable(ctx, tx, schema, name, ifExists)
	return n, fail(tx, err)
}

func (c *Catalog) dropTable(ctx context.Context, tx *txn.Txn, schema, name string, ifExists bool) (*Notice, error) {
	cls, snap, err := c.lookupLocked(ctx, tx, schema, name, lock.AccessExclusive)
	if err != nil {
		return nil, err
	}
	if cls == nil {
		if ifExists {
			return &Notice{Code: errs.SuccessfulCompletion, Message: fmt.Sprintf("table %q does not exist, skipping", qualified(schema, name))}, nil
		}
		return nil, errs.New(errs.UndefinedTable, "table %q does not exist", qualified(schema, name))
	}
	if cls.kind != RelKindTable {
		return nil, &errs.Error{Code: CodeWrongObjectType, Message: fmt.Sprintf("%q is not a table", cls.name),
			Hint: "Use DROP INDEX to remove an index."}
	}
	if cls.ns == PgCatalogNamespace {
		return nil, errs.New(errs.InsufficientPrivilege, "permission denied: %q is a system catalog", cls.name)
	}
	if err := c.deleteRow(ctx, tx, PgClassOID, cls.tid); err != nil {
		return nil, err
	}
	if err := c.dropTableIndexes(ctx, tx, snap, cls.oid); err != nil {
		return nil, err
	}
	for _, x := range []struct {
		cat uint32
		col int
	}{{PgAttributeOID, attRelID}, {PgAttrdefOID, adRelID}, {PgConstraintOID, conRelID}} {
		var tids []tuple.TID
		err := c.scan(x.cat, snap, func(tid tuple.TID, v []types.Datum) error {
			if datumOID(v[x.col]) == cls.oid {
				tids = append(tids, tid)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		for _, tid := range tids {
			if err := c.deleteRow(ctx, tx, x.cat, tid); err != nil {
				return nil, err
			}
		}
	}
	rf := smgr.RelFileID(cls.relfile)
	tx.DropRelOnCommit(rf)
	tx.OnEnd(func(committed bool) {
		if committed {
			c.evict(rf)
		}
	})
	return nil, tx.CommandCounterIncrement()
}
