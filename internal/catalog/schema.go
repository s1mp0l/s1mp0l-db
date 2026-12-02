package catalog

import (
	"github.com/s1mp0l/s1mp0l-db/internal/access/tuple"
	"github.com/s1mp0l/s1mp0l-db/internal/storage/smgr"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Bootstrap OIDs (PostgreSQL's values). The relation file id of every
// system catalog equals its OID.
const (
	// Catalog relations.
	PgTypeOID       uint32 = 1247
	PgAttributeOID  uint32 = 1249
	PgClassOID      uint32 = 1259
	PgDatabaseOID   uint32 = 1262
	PgAttrdefOID    uint32 = 2604
	PgConstraintOID uint32 = 2606
	PgIndexOID      uint32 = 2610
	PgNamespaceOID  uint32 = 2615

	// Namespaces (schemas).
	PgCatalogNamespace uint32 = 11
	PublicNamespace    uint32 = 2200

	// DatabaseOID is the OID of the only database ("postgres"); it is the
	// database of every heavyweight lock tag (lock.RelationTag).
	DatabaseOID uint32 = 5
	// DatabaseName is the name of the only database.
	DatabaseName = "postgres"

	// FirstNormalOID is the first OID handed out after bootstrap
	// (PostgreSQL's FirstNormalObjectId; xlog.DefaultFirstOID). Relation
	// files below it belong to the system (commit log, catalogs).
	FirstNormalOID uint32 = 16384
)

// Relation kinds (pg_class.relkind).
const (
	RelKindTable = "r"
	RelKindIndex = "i"
)

// Schema names.
const (
	PgCatalogSchema = "pg_catalog"
	PublicSchema    = "public"
)

// NameMaxLen is the maximum length in bytes of generated names
// (PostgreSQL's NAMEDATALEN-1).
const NameMaxLen = 63

// MaxColumns is the maximum number of columns of a table (PostgreSQL's
// MaxHeapAttributeNumber).
const MaxColumns = 1600

// OIDs are stored in int8 columns (there is no unsigned oid type), relkind
// and other "char" columns as text, int2 as int4, name as text and the
// int2[] conkey as its text form "{1,2}".

// colDef is a column of a system catalog.
type colDef struct {
	name    string
	typ     types.ID
	notNull bool
}

// catDef describes a system catalog.
type catDef struct {
	oid  uint32
	name string
	cols []colDef
}

func (d *catDef) tupleDesc() *tuple.Desc {
	attrs := make([]tuple.Attribute, len(d.cols))
	for i, c := range d.cols {
		attrs[i] = tuple.Attribute{Name: c.name, Type: c.typ, Typmod: types.NoTypmod, NotNull: c.notNull}
	}
	return tuple.NewDesc(attrs...)
}

func (d *catDef) relFile() smgr.RelFileID { return smgr.RelFileID(d.oid) }

func nn(name string, typ types.ID) colDef { return colDef{name: name, typ: typ, notNull: true} }

var (
	defPgNamespace = &catDef{oid: PgNamespaceOID, name: "pg_namespace", cols: []colDef{
		nn("oid", types.Int8),
		nn("nspname", types.Text),
	}}
	defPgClass = &catDef{oid: PgClassOID, name: "pg_class", cols: []colDef{
		nn("oid", types.Int8),
		nn("relname", types.Text),
		nn("relnamespace", types.Int8),
		nn("relkind", types.Text),
		nn("relfilenode", types.Int8),
		nn("relnatts", types.Int4),
		nn("relchecks", types.Int4),
	}}
	defPgAttribute = &catDef{oid: PgAttributeOID, name: "pg_attribute", cols: []colDef{
		nn("attrelid", types.Int8),
		nn("attname", types.Text),
		nn("atttypid", types.Int8),
		nn("attlen", types.Int4),
		nn("attnum", types.Int4),
		nn("atttypmod", types.Int4),
		nn("attnotnull", types.Bool),
		nn("atthasdef", types.Bool),
		nn("attisdropped", types.Bool),
	}}
	defPgType = &catDef{oid: PgTypeOID, name: "pg_type", cols: []colDef{
		nn("oid", types.Int8),
		nn("typname", types.Text),
		nn("typnamespace", types.Int8),
		nn("typlen", types.Int4),
		nn("typbyval", types.Bool),
		nn("typtype", types.Text),
		nn("typcategory", types.Text),
	}}
	defPgAttrdef = &catDef{oid: PgAttrdefOID, name: "pg_attrdef", cols: []colDef{
		nn("oid", types.Int8),
		nn("adrelid", types.Int8),
		nn("adnum", types.Int4),
		nn("adbin", types.Text),
	}}
	defPgConstraint = &catDef{oid: PgConstraintOID, name: "pg_constraint", cols: []colDef{
		nn("oid", types.Int8),
		nn("conname", types.Text),
		nn("connamespace", types.Int8),
		nn("contype", types.Text),
		nn("conrelid", types.Int8),
		nn("conindid", types.Int8),
		{name: "conkey", typ: types.Text},
		{name: "conbin", typ: types.Text},
	}}
	defPgIndex = &catDef{oid: PgIndexOID, name: "pg_index", cols: []colDef{
		nn("indexrelid", types.Int8),
		nn("indrelid", types.Int8),
		nn("indnatts", types.Int4),
		nn("indisunique", types.Bool),
		nn("indisprimary", types.Bool),
		nn("indkey", types.Text),
		nn("indoption", types.Text),
	}}
	defPgDatabase = &catDef{oid: PgDatabaseOID, name: "pg_database", cols: []colDef{
		nn("oid", types.Int8),
		nn("datname", types.Text),
	}}

	// catDefs lists the system catalogs in bootstrap order. pg_database
	// must be last: its row, inserted last, marks a complete bootstrap.
	catDefs = []*catDef{defPgNamespace, defPgType, defPgClass, defPgAttribute, defPgAttrdef, defPgConstraint, defPgIndex, defPgDatabase}
)

// Column numbers (0-based) of the catalogs.
const (
	indIndexRelID = iota
	indRelID
	indNatts
	indIsUnique
	indIsPrimary
	indKey
	indOption
)

const (
	nspOID = iota
	nspName
)

const (
	relOID = iota
	relName
	relNamespace
	relKind
	relFileNode
	relNatts
	relChecks
)

const (
	attRelID = iota
	attName
	attTypID
	attLen
	attNum
	attTypmod
	attNotNull
	attHasDef
	attIsDropped
)

const (
	adOID = iota
	adRelID
	adNum
	adBin
)

const (
	conOID = iota
	conName
	conNamespace
	conType
	conRelID
	conIndID
	conKey
	conBin
)

// pgTypeRow is a row of pg_type.
type pgTypeRow struct {
	id       types.ID
	name     string
	byVal    bool
	category string
}

// builtinTypes are the rows of pg_type (PostgreSQL's OIDs, names and
// categories).
var builtinTypes = []pgTypeRow{
	{types.Bool, "bool", true, "B"},
	{types.Int8, "int8", true, "N"},
	{types.Int4, "int4", true, "N"},
	{types.Text, "text", false, "S"},
	{types.Float8, "float8", true, "N"},
	{types.Varchar, "varchar", false, "S"},
	{types.Timestamp, "timestamp", true, "D"},
}
