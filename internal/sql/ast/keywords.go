package ast

// KeywordCategory classifies SQL keywords the way PostgreSQL's grammar does
// (src/include/parser/kwlist.h). The category decides where a keyword may
// be used as an identifier without quoting:
//
//   - UnreservedKeyword: anywhere an identifier is allowed.
//   - ColNameKeyword: as a column/table name, but not as a function or type
//     name (they are type names and special function-like constructs such
//     as INTEGER, VARCHAR, COALESCE, EXISTS).
//   - TypeFuncNameKeyword: as a function or type name, but not as a column
//     or table name (JOIN, LEFT, LIKE, IS, ...).
//   - ReservedKeyword: only as a column label after AS (SELECT 1 AS from)
//     or when quoted.
//
// Only the keywords this parser knows about are listed; every other word is
// an ordinary identifier. All of PostgreSQL's reserved keywords are listed
// so that queries which are invalid in PostgreSQL are also rejected here.
type KeywordCategory int

// Keyword categories.
const (
	NotKeyword KeywordCategory = iota
	UnreservedKeyword
	ColNameKeyword
	TypeFuncNameKeyword
	ReservedKeyword
)

var keywords = map[string]KeywordCategory{}

func init() {
	for _, w := range []string{
		"all", "analyse", "analyze", "and", "any", "array", "as", "asc",
		"asymmetric", "both", "case", "cast", "check", "collate", "column",
		"constraint", "create", "current_catalog", "current_date",
		"current_role", "current_time", "current_timestamp", "current_user",
		"default", "deferrable", "desc", "distinct", "do", "else", "end",
		"except", "false", "fetch", "for", "foreign", "from", "grant",
		"group", "having", "in", "initially", "intersect", "into", "lateral",
		"leading", "limit", "localtime", "localtimestamp", "not", "null",
		"offset", "on", "only", "or", "order", "placing", "primary",
		"references", "returning", "select", "session_user", "some",
		"symmetric", "system_user", "table", "then", "to", "trailing", "true",
		"union", "unique", "user", "using", "variadic", "when", "where",
		"window", "with",
	} {
		keywords[w] = ReservedKeyword
	}
	for _, w := range []string{
		"authorization", "binary", "collation", "concurrently", "cross",
		"current_schema", "freeze", "full", "ilike", "inner", "is", "isnull",
		"join", "left", "like", "natural", "notnull", "outer", "overlaps",
		"right", "similar", "tablesample", "verbose",
	} {
		keywords[w] = TypeFuncNameKeyword
	}
	for _, w := range []string{
		"between", "bigint", "bit", "boolean", "char", "character",
		"coalesce", "dec", "decimal", "exists", "extract", "float",
		"greatest", "grouping", "inout", "int", "integer", "interval",
		"least", "national", "nchar", "none", "normalize", "nullif",
		"numeric", "out", "overlay", "position", "precision", "real", "row",
		"setof", "smallint", "substring", "time", "timestamp", "treat",
		"trim", "values", "varchar",
	} {
		keywords[w] = ColNameKeyword
	}
	for _, w := range []string{
		"abort", "begin", "by", "cascade", "chain",
		"characteristics", "commit", "committed", "deallocate", "delete",
		"discard", "double", "drop", "plans", "prepare", "sequences", "temp",
		"temporary",
		"escape", "explain", "filter", "first", "if", "index", "inherit", "insert",
		"isolation", "key", "last", "level", "local", "locked", "next", "no",
		"nowait", "nulls", "of", "over", "read", "release", "repeatable",
		"reset", "restrict", "rollback", "rows", "savepoint", "serializable",
		"session", "set", "share", "show", "skip", "start", "transaction",
		"uncommitted", "unknown", "update", "varying", "within", "without",
		"work", "write", "zone",
	} {
		if _, ok := keywords[w]; !ok {
			keywords[w] = UnreservedKeyword
		}
	}
}

// LookupKeyword returns the category of word, which must already be folded
// to lower case. Non-keywords return NotKeyword.
func LookupKeyword(word string) KeywordCategory {
	return keywords[word]
}

// QuoteIdent returns name quoted as a SQL identifier if necessary, like
// PostgreSQL's quote_identifier: names consisting only of lower-case ASCII
// letters, digits and underscores, not starting with a digit, and not a
// keyword (other than an unreserved one) are returned unchanged; all other
// names are enclosed in double quotes with embedded quotes doubled.
func QuoteIdent(name string) string {
	safe := name != ""
	for i := 0; i < len(name) && safe; i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c == '_':
		case c >= '0' && c <= '9':
			safe = i > 0
		default:
			safe = false
		}
	}
	if safe {
		if cat := LookupKeyword(name); cat != NotKeyword && cat != UnreservedKeyword {
			safe = false
		}
	}
	if safe {
		return name
	}
	b := make([]byte, 0, len(name)+2)
	b = append(b, '"')
	for i := 0; i < len(name); i++ {
		if name[i] == '"' {
			b = append(b, '"')
		}
		b = append(b, name[i])
	}
	return string(append(b, '"'))
}
