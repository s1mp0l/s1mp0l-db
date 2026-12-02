package catalog

import (
	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// MaxVarcharLen is the largest n accepted in varchar(n) (PostgreSQL's
// MaxAttrSize / 1 MB in characters).
const MaxVarcharLen = 10485760

// ResolveType resolves a type name as written in SQL to its pg_type OID
// (a types.ID) and type modifier (PostgreSQL's typenameTypeIdAndMod).
//
// Type modifiers: varchar(n) has typmod n (the maximum length in
// characters; PostgreSQL stores n+4, VARHDRSZ included — this engine, like
// package types, stores n) and unbounded varchar has types.NoTypmod (-1),
// as every other type. Other types take no modifier.
//
// Errors: 42704 for an unknown type, 0A000 for arrays and unsupported
// precisions, 42601 for a modifier on a type that takes none, 22023 for a
// varchar length out of range.
func ResolveType(tn *ast.TypeName) (types.ID, int32, error) {
	if tn == nil {
		return types.Invalid, 0, errs.New(errs.InternalError, "catalog: nil type name")
	}
	if tn.Schema != "" && tn.Schema != PgCatalogSchema {
		return types.Invalid, 0, errs.New(errs.UndefinedObject, "type %q does not exist", tn.Schema+"."+tn.Name)
	}
	id, ok := types.LookupName(tn.Name)
	if !ok {
		return types.Invalid, 0, errs.New(errs.UndefinedObject, "type %q does not exist", tn.Name)
	}
	if tn.ArrayDims > 0 {
		return types.Invalid, 0, errs.New(errs.FeatureNotSupported, "array types are not supported")
	}
	typmod := types.NoTypmod
	switch {
	case len(tn.Mods) == 0:
	case id == types.Varchar:
		if len(tn.Mods) != 1 {
			return types.Invalid, 0, errs.New(errs.SyntaxError, "invalid type modifier")
		}
		n := tn.Mods[0]
		if n < 1 {
			return types.Invalid, 0, errs.New(errs.InvalidParameterValue, "length for type varchar must be at least 1")
		}
		if n > MaxVarcharLen {
			return types.Invalid, 0, errs.New(errs.InvalidParameterValue, "length for type varchar cannot exceed %d", MaxVarcharLen)
		}
		typmod = int32(n)
	case id == types.Timestamp:
		return types.Invalid, 0, errs.New(errs.FeatureNotSupported, "timestamp precision is not supported")
	default:
		return types.Invalid, 0, errs.New(errs.SyntaxError, "type modifier is not allowed for type %q", typeName(id))
	}
	return id, typmod, nil
}

// TypeName returns the pg_type.typname of a supported type ("int4",
// "varchar", ...), or "" if the type is unknown.
func TypeName(id types.ID) string { return typeName(id) }

func typeName(id types.ID) string {
	for _, t := range builtinTypes {
		if t.id == id {
			return t.name
		}
	}
	return ""
}

// checkType validates a column type and typmod given by OID.
func checkType(id types.ID, typmod int32) error {
	if !id.Valid() {
		return errs.New(errs.UndefinedObject, "type with OID %d does not exist", uint32(id))
	}
	if typmod == types.NoTypmod {
		return nil
	}
	if id != types.Varchar {
		return errs.New(errs.SyntaxError, "type modifier is not allowed for type %q", typeName(id))
	}
	if typmod < 1 || typmod > MaxVarcharLen {
		return errs.New(errs.InvalidParameterValue, "invalid length %d for type varchar", typmod)
	}
	return nil
}
