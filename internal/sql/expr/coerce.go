package expr

import (
	"strings"

	"github.com/s1mp0l/s1mp0l-db/internal/errs"
	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
	"github.com/s1mp0l/s1mp0l-db/internal/types"
)

// Unknown is the pseudo-type of untyped string literals and NULL
// ("unknown" in PostgreSQL); it is types.Invalid.
const Unknown = types.Invalid

// CoercionContext is the context in which a cast is applied, as in
// PostgreSQL's pg_cast.castcontext. Each context allows the casts of the
// weaker ones.
type CoercionContext int

// Coercion contexts.
const (
	// CoerceImplicit: operator/function arguments, UNION/CASE branches.
	CoerceImplicit CoercionContext = iota
	// CoerceAssignment: INSERT/UPDATE target columns, DEFAULT.
	CoerceAssignment
	// CoerceExplicit: CAST(x AS t) and x::t.
	CoerceExplicit
)

func (c CoercionContext) String() string {
	switch c {
	case CoerceImplicit:
		return "implicit"
	case CoerceAssignment:
		return "assignment"
	}
	return "explicit"
}

// Type categories (pg_type.typcategory).
const (
	catUnknown  = 'X'
	catBool     = 'B'
	catNumeric  = 'N'
	catString   = 'S'
	catDatetime = 'D'
)

func category(id types.ID) byte {
	switch id {
	case types.Bool:
		return catBool
	case types.Int4, types.Int8, types.Float8:
		return catNumeric
	case types.Text, types.Varchar:
		return catString
	case types.Timestamp:
		return catDatetime
	}
	return catUnknown
}

// isPreferred reports pg_type.typispreferred. (PostgreSQL's preferred
// datetime type is timestamptz; timestamp is the only one here.)
func isPreferred(id types.ID) bool {
	switch id {
	case types.Bool, types.Float8, types.Text, types.Timestamp:
		return true
	}
	return false
}

// castContext returns the weakest context in which a value of type from
// can be cast to type to, following pg_cast:
//
//	int4 -> int8, int4 -> float8, int8 -> float8       implicit
//	text <-> varchar                                   implicit (binary)
//	int8 -> int4, float8 -> int4, float8 -> int8       assignment
//	any other type -> text / varchar                   assignment (I/O)
//	text / varchar -> any other type                   explicit (I/O)
//	int4 <-> bool                                      explicit
//	unknown -> any type                                implicit
func castContext(from, to types.ID) (CoercionContext, bool) {
	if from == to || from == Unknown {
		return CoerceImplicit, true
	}
	switch {
	case from.IsString() && to.IsString():
		return CoerceImplicit, true
	case to.IsString():
		return CoerceAssignment, true
	case from.IsString():
		return CoerceExplicit, true
	}
	switch from {
	case types.Int4:
		switch to {
		case types.Int8, types.Float8:
			return CoerceImplicit, true
		case types.Bool:
			return CoerceExplicit, true
		}
	case types.Int8:
		switch to {
		case types.Float8:
			return CoerceImplicit, true
		case types.Int4:
			return CoerceAssignment, true
		}
	case types.Float8:
		if to == types.Int4 || to == types.Int8 {
			return CoerceAssignment, true
		}
	case types.Bool:
		if to == types.Int4 {
			return CoerceExplicit, true
		}
	}
	return 0, false
}

// CanCoerce reports whether a value of type from can be converted to type
// to in context ctx.
func CanCoerce(from, to types.ID, ctx CoercionContext) bool {
	c, ok := castContext(from, to)
	return ok && c <= ctx
}

// castDatum converts a non-unknown datum to to/typmod. Explicit casts
// truncate varchar(n) values; other contexts raise 22001 unless the excess
// characters are spaces.
func castDatum(d types.Datum, to types.ID, typmod int32, ctx CoercionContext) (types.Datum, error) {
	if d.IsNull() {
		return types.NullOf(to), nil
	}
	if to == types.Varchar && typmod >= 0 && ctx != CoerceExplicit {
		s := d
		if !d.Type().IsString() {
			var err error
			if s, err = types.Cast(d, types.Text, types.NoTypmod); err != nil {
				return types.Datum{}, err
			}
		}
		return types.Parse(types.Varchar, typmod, s.Text())
	}
	return types.Cast(d, to, typmod)
}

// CoerceToTarget converts e to type typ with modifier typmod in context
// ctx (PostgreSQL's coerce_to_target_type). Unknown-type constants are
// converted immediately with the type's input function, so invalid
// literals fail here (22P02 etc.), as in PostgreSQL. A typmod is enforced
// in the assignment and explicit contexts only. If no cast exists, the
// error is 42846 "cannot cast type X to Y" for explicit casts and 42804
// otherwise; use CoerceColumn or CoerceToBool for PostgreSQL's
// context-specific messages.
func CoerceToTarget(e Expr, typ types.ID, typmod int32, ctx CoercionContext) (Expr, error) {
	if out, ok, err := coerce(e, typ, typmod, ctx); err != nil || ok {
		return out, err
	}
	if ctx == CoerceExplicit {
		return nil, errorf(CodeCannotCoerce, "cannot cast type %s to %s", typeName(e.Type()), types.FormatType(typ, typmod))
	}
	return nil, errorf(CodeDatatypeMismatch, "cannot cast type %s to %s in %s context",
		typeName(e.Type()), types.FormatType(typ, typmod), ctx)
}

// Coerce is CoerceToTarget.
func Coerce(e Expr, typ types.ID, typmod int32, ctx CoercionContext) (Expr, error) {
	return CoerceToTarget(e, typ, typmod, ctx)
}

// coerce returns ok == false (and no error) when there is no cast.
func coerce(e Expr, typ types.ID, typmod int32, ctx CoercionContext) (Expr, bool, error) {
	if ctx == CoerceImplicit {
		typmod = types.NoTypmod
	}
	from := e.Type()
	if typ != types.Varchar {
		typmod = types.NoTypmod
	}
	if from == typ && (typmod < 0 || typmod == e.Typmod()) {
		return e, true, nil
	}
	if typ == Unknown {
		return nil, false, nil
	}
	if from == Unknown {
		switch x := e.(type) {
		case *Const:
			var d types.Datum
			var err error
			if x.Value.IsNull() {
				d = types.NullOf(typ)
			} else if d, err = castDatum(x.Value, typ, typmod, ctx); err != nil {
				return nil, false, err
			}
			return &Const{Value: d, Typ: typ, Mod: typmod}, true, nil
		case *Param:
			return &Param{Number: x.Number, Typ: typ, Mod: typmod}, true, nil
		}
	}
	if !CanCoerce(from, typ, ctx) {
		return nil, false, nil
	}
	if from == typ && typ == types.Varchar && e.Typmod() >= 0 && typmod >= e.Typmod() {
		// varchar(m) fits in varchar(n), n >= m: no check needed.
		return e, true, nil
	}
	return &Cast{Arg: e, Typ: typ, Mod: typmod, Context: ctx}, true, nil
}

// implicitTo coerces e to typ in the implicit context; the caller has
// checked that a cast exists.
func implicitTo(e Expr, typ types.ID) (Expr, error) {
	out, ok, err := coerce(e, typ, types.NoTypmod, CoerceImplicit)
	if err == nil && !ok {
		err = errorf(CodeCannotCoerce, "cannot cast type %s to %s", typeName(e.Type()), typeName(typ))
	}
	return out, err
}

// CoerceColumn coerces e for assignment to a column (INSERT, UPDATE SET),
// reporting PostgreSQL's 42804 error `column "c" is of type integer but
// expression is of type text` when no assignment cast exists.
func CoerceColumn(e Expr, column string, typ types.ID, typmod int32) (Expr, error) {
	return coerceColumn(e, column, typ, typmod, "expression")
}

// CoerceDefault is CoerceColumn for a column's DEFAULT expression
// ("... but default expression is of type ...").
func CoerceDefault(e Expr, column string, typ types.ID, typmod int32) (Expr, error) {
	return coerceColumn(e, column, typ, typmod, "default expression")
}

func coerceColumn(e Expr, column string, typ types.ID, typmod int32, what string) (Expr, error) {
	out, ok, err := coerce(e, typ, typmod, CoerceAssignment)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &errs.Error{Code: CodeDatatypeMismatch,
			Message: "column \"" + column + "\" is of type " + typeName(typ) + " but " + what + " is of type " + typeName(e.Type()),
			Detail:  "You will need to rewrite or cast the expression."}
	}
	return out, nil
}

// CoerceToBool coerces e to boolean for the construct named (e.g. "WHERE",
// "CHECK", "AND", "CASE/WHEN"), failing with 42804 "argument of WHERE must
// be type boolean, not type integer" (PostgreSQL's coerce_to_boolean).
// Unknown literals are parsed as boolean ('t' works, 'x' is 22P02).
func CoerceToBool(e Expr, construct string) (Expr, error) {
	if e.Type() == types.Bool {
		return e, nil
	}
	out, ok, err := coerce(e, types.Bool, types.NoTypmod, CoerceImplicit)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errorf(CodeDatatypeMismatch, "argument of %s must be type boolean, not type %s", construct, typeName(e.Type()))
	}
	return out, nil
}

// ResolveUnknown converts an expression of unknown type to text (as
// PostgreSQL 10+ does for SELECT 'abc' and SELECT NULL output columns);
// other expressions are returned unchanged.
func ResolveUnknown(e Expr) Expr {
	if e.Type() != Unknown {
		return e
	}
	out, _, err := coerce(e, types.Text, types.NoTypmod, CoerceImplicit)
	if err != nil {
		// Unreachable: any string is valid text.
		return &Cast{Arg: e, Typ: types.Text, Mod: types.NoTypmod}
	}
	return out
}

// LookupType resolves a type name from the AST to a supported type and
// typmod. varchar(n) requires 1 <= n <= 10485760; type modifiers of other
// types (e.g. timestamp(3)) are accepted and ignored. Types PostgreSQL has
// but this engine doesn't (numeric, smallint, date, ...) give 0A000.
func LookupType(tn *ast.TypeName) (types.ID, int32, error) {
	full := tn.Name
	if tn.Schema != "" && tn.Schema != "pg_catalog" {
		full = tn.Schema + "." + tn.Name
		return 0, 0, errorf(CodeUndefinedObject, "type \"%s\" does not exist", full)
	}
	if tn.ArrayDims > 0 {
		return 0, 0, errorf(CodeFeatureNotSupported, "array types are not supported")
	}
	id, ok := types.LookupName(tn.Name)
	if !ok {
		switch tn.Name {
		case "smallint", "int2", "real", "float4", "numeric", "decimal", "char", "character", "bpchar",
			"date", "time", "time without time zone", "time with time zone", "timetz",
			"timestamp with time zone", "timestamptz", "interval", "bytea", "json", "jsonb", "uuid",
			"bit", "bit varying", "varbit", "oid", "name":
			return 0, 0, errorf(CodeFeatureNotSupported, "type %s is not supported", tn.Name)
		}
		return 0, 0, errorf(CodeUndefinedObject, "type \"%s\" does not exist", strings.TrimSpace(full))
	}
	typmod := types.NoTypmod
	if id == types.Varchar && len(tn.Mods) > 0 {
		if len(tn.Mods) > 1 {
			return 0, 0, errorf(CodeSyntaxError, "invalid type modifier")
		}
		n := tn.Mods[0]
		if n < 1 {
			return 0, 0, errorf(CodeInvalidParameterValue, "length for type varchar must be at least 1")
		}
		if n > 10485760 {
			return 0, 0, errorf(CodeInvalidParameterValue, "length for type varchar cannot exceed 10485760")
		}
		typmod = int32(n)
	}
	return id, typmod, nil
}

// commonType implements PostgreSQL's select_common_type for exprs (UNION,
// CASE, COALESCE, GREATEST/LEAST, IN). construct names the construct in
// the "X types a and b cannot be matched" error; with construct == "" a
// mismatch returns ok == false instead of an error.
func commonType(exprs []Expr, construct string) (typ types.ID, typmod int32, ok bool, err error) {
	ptype := Unknown
	pmod := types.NoTypmod
	sameMod := true
	for _, e := range exprs {
		t := e.Type()
		if t == Unknown {
			continue
		}
		if ptype == Unknown {
			ptype, pmod = t, e.Typmod()
			continue
		}
		if t == ptype {
			if e.Typmod() != pmod {
				sameMod = false
			}
			continue
		}
		sameMod = false
		if category(t) != category(ptype) {
			if construct == "" {
				return 0, 0, false, nil
			}
			return 0, 0, false, errorf(CodeDatatypeMismatch, "%s types %s and %s cannot be matched", construct, typeName(ptype), typeName(t))
		}
		if !isPreferred(ptype) && CanCoerce(ptype, t, CoerceImplicit) && !CanCoerce(t, ptype, CoerceImplicit) {
			ptype = t
		}
	}
	if ptype == Unknown {
		return types.Text, types.NoTypmod, true, nil
	}
	for _, e := range exprs {
		if !CanCoerce(e.Type(), ptype, CoerceImplicit) {
			if construct == "" {
				return 0, 0, false, nil
			}
			return 0, 0, false, errorf(CodeCannotCoerce, "%s could not convert type %s to %s", construct, typeName(e.Type()), typeName(ptype))
		}
		if e.Type() == Unknown {
			sameMod = false
		}
	}
	if !sameMod {
		pmod = types.NoTypmod
	}
	return ptype, pmod, true, nil
}

// coerceAll coerces exprs (in place) to typ in the implicit context and
// keeps typmod as the result's typmod where it is set.
func coerceAll(exprs []Expr, typ types.ID) error {
	for i, e := range exprs {
		out, err := implicitTo(e, typ)
		if err != nil {
			return err
		}
		exprs[i] = out
	}
	return nil
}
