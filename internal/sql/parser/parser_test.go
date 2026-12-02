package parser

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/s1mp0l/s1mp0l-db/internal/sql/ast"
)

func mustParse(t *testing.T, src string) ast.Stmt {
	t.Helper()
	s, err := Parse(src)
	if err != nil {
		t.Fatalf("Parse(%q): %v", src, err)
	}
	if s == nil {
		t.Fatalf("Parse(%q): no statement", src)
	}
	return s
}

// clearLoc zeroes every ast.Loc in the tree so trees can be compared
// independently of source positions.
func clearLoc(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			clearLoc(v.Elem())
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(ast.Loc{}) {
			v.Set(reflect.Zero(v.Type()))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			clearLoc(v.Field(i))
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			clearLoc(v.Index(i))
		}
	}
}

func equalIgnoringPos(a, b ast.Node) bool {
	clearLoc(reflect.ValueOf(a))
	clearLoc(reflect.ValueOf(b))
	return reflect.DeepEqual(a, b)
}

// checkRoundTrip verifies that deparsing s and parsing the result yields an
// equal tree whose deparse is identical.
func checkRoundTrip(t *testing.T, s ast.Stmt) {
	t.Helper()
	out := ast.String(s)
	s2, err := Parse(out)
	if err != nil {
		t.Fatalf("reparse of %q: %v", out, err)
	}
	if out2 := ast.String(s2); out2 != out {
		t.Fatalf("deparse not stable:\n first: %s\nsecond: %s", out, out2)
	}
	if !equalIgnoringPos(s, s2) {
		t.Fatalf("round trip changed the tree for %q", out)
	}
}

// stmtTests maps input SQL to the expected canonical deparse.
var stmtTests = []struct{ in, out string }{
	// CREATE TABLE
	{"create table t (a int)", "CREATE TABLE t (a int)"},
	{"CREATE TABLE IF NOT EXISTS public.t (a integer NOT NULL, b text NULL DEFAULT 'x', c varchar(10) UNIQUE)",
		"CREATE TABLE IF NOT EXISTS public.t (a integer NOT NULL, b text NULL DEFAULT 'x', c varchar(10) UNIQUE)"},
	{"create table t (id bigint primary key, x double precision default -1.5 not null, ts timestamp without time zone, " +
		"cv character varying(5), cv2 char varying(3), b bool, f8 float8, i4 int4, i8 int8)",
		"CREATE TABLE t (id bigint PRIMARY KEY, x double precision DEFAULT -1.5 NOT NULL, ts timestamp without time zone, " +
			"cv character varying(5), cv2 character varying(3), b bool, f8 float8, i4 int4, i8 int8)"},
	{"create table t (a int constraint pos check (a > 0), b int, check (b < a) no inherit, constraint pk primary key (a, b), unique (b))",
		"CREATE TABLE t (a int CONSTRAINT pos CHECK ((a > 0)), b int, CHECK ((b < a)) NO INHERIT, CONSTRAINT pk PRIMARY KEY (a, b), UNIQUE (b))"},
	{"create table t (a int default 1 + 2 * 3 not null, b boolean default true, c timestamp default current_timestamp)",
		"CREATE TABLE t (a int DEFAULT (1 + (2 * 3)) NOT NULL, b boolean DEFAULT TRUE, c timestamp DEFAULT CURRENT_TIMESTAMP)"},
	{"create table t ()", "CREATE TABLE t ()"},
	{`create table "My Table" ("Col" text, "select" int)`, `CREATE TABLE "My Table" ("Col" text, "select" int)`},
	{"create table t (a timestamp(3), b timestamp(6) without time zone, c timestamp with time zone, d numeric(10, 2), e int[])",
		"CREATE TABLE t (a timestamp(3), b timestamp(6) without time zone, c timestamp with time zone, d numeric(10, 2), e int[])"},
	{"create table t (a smallint, b real, c float(53), d pg_catalog.int4)",
		"CREATE TABLE t (a smallint, b real, c float(53), d pg_catalog.int4)"},

	// DROP TABLE
	{"drop table t", "DROP TABLE t"},
	{"drop table if exists a, s.b cascade", "DROP TABLE IF EXISTS a, s.b CASCADE"},
	{"DROP TABLE a RESTRICT", "DROP TABLE a RESTRICT"},
	// CREATE INDEX / DROP INDEX
	{"create index on t (a)", "CREATE INDEX ON t (a)"},
	{"CREATE UNIQUE INDEX t_ab ON s.t USING BTREE (a DESC, b NULLS FIRST, c ASC NULLS LAST)",
		"CREATE UNIQUE INDEX t_ab ON s.t USING btree (a DESC, b NULLS FIRST, c ASC NULLS LAST)"},
	{"create index concurrently if not exists i on only t (lower(a), (a + b))",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS i ON t ((lower(a)), ((a + b)))"},
	{"create index index on t (\"Key\")", "CREATE INDEX index ON t (\"Key\")"},
	{"drop index i", "DROP INDEX i"},
	{"drop index concurrently if exists a, s.b cascade", "DROP INDEX CONCURRENTLY IF EXISTS a, s.b CASCADE"},

	// INSERT
	{"insert into t values (1, 'a'), (2, default)", "INSERT INTO t VALUES (1, 'a'), (2, DEFAULT)"},
	{"insert into t (a, b) values ($1, $2) returning *", "INSERT INTO t (a, b) VALUES ($1, $2) RETURNING *"},
	{"insert into t as x select * from u where u.a > 1 returning x.a, b as bb",
		"INSERT INTO t AS x SELECT * FROM u WHERE (u.a > 1) RETURNING x.a, b AS bb"},
	{"insert into t default values", "INSERT INTO t DEFAULT VALUES"},
	{"insert into t (select 1)", "INSERT INTO t SELECT 1"},
	{"insert into t (a) select 1 union select 2", "INSERT INTO t (a) SELECT 1 UNION SELECT 2"},

	// SELECT
	{"select 1", "SELECT 1"},
	{"select", "SELECT"},
	{"select * from t", "SELECT * FROM t"},
	{"select t.*, s.t.*, a from s.t", "SELECT t.*, s.t.*, a FROM s.t"},
	{"select distinct a, b from t", "SELECT DISTINCT a, b FROM t"},
	{"select all a from t", "SELECT a FROM t"},
	{"select distinct on (a) a, b from t order by a", "SELECT DISTINCT ON (a) a, b FROM t ORDER BY a"},
	{"select a as x, b y, c \"Z\", d as from from t t1", `SELECT a AS x, b AS y, c AS "Z", d AS "from" FROM t AS t1`},
	{"select a from t as x (c1, c2), u v", "SELECT a FROM t AS x (c1, c2), u AS v"},
	{"select a, count(*) from t where b = 1 group by a having count(*) > 1 order by a desc nulls last, 2 asc nulls first limit 10 offset 5",
		"SELECT a, count(*) FROM t WHERE (b = 1) GROUP BY a HAVING (count(*) > 1) ORDER BY a DESC NULLS LAST, 2 ASC NULLS FIRST LIMIT 10 OFFSET 5"},
	{"select a from t offset 5 rows limit all", "SELECT a FROM t OFFSET 5"},
	{"select a from t fetch first 3 rows only", "SELECT a FROM t LIMIT 3"},
	{"select a from t fetch next row only", "SELECT a FROM t LIMIT 1"},
	{"select a from t for update", "SELECT a FROM t FOR UPDATE"},
	{"select a from t for no key update of t skip locked for share nowait for key share",
		"SELECT a FROM t FOR NO KEY UPDATE OF t SKIP LOCKED FOR SHARE NOWAIT FOR KEY SHARE"},
	{"select * from a join b on a.x = b.x", "SELECT * FROM a JOIN b ON (a.x = b.x)"},
	{"select * from a inner join b using (x, y)", "SELECT * FROM a JOIN b USING (x, y)"},
	{"select * from a left outer join b on true right join c on false full join d on null",
		"SELECT * FROM a LEFT JOIN b ON TRUE RIGHT JOIN c ON FALSE FULL JOIN d ON NULL"},
	{"select * from a cross join b natural join c natural left join d",
		"SELECT * FROM a CROSS JOIN b NATURAL JOIN c NATURAL LEFT JOIN d"},
	{"select * from a join (b join c on b.x = c.x) on a.x = b.x", "SELECT * FROM a JOIN (b JOIN c ON (b.x = c.x)) ON (a.x = b.x)"},
	{"select * from a join b join c on x on y", "SELECT * FROM a JOIN (b JOIN c ON x) ON y"},
	{"select * from (a join b on x)", "SELECT * FROM a JOIN b ON x"},
	{"select * from (select 1) as s, (values (1, 2)) v (a, b), lateral (select s.x) l",
		"SELECT * FROM (SELECT 1) AS s, (VALUES (1, 2)) AS v (a, b), LATERAL (SELECT s.x) AS l"},
	{"select * from (select 1)", "SELECT * FROM (SELECT 1)"},
	{"select a from t where exists (select 1 from u where u.a = t.a) and b in (select b from v) and c not in (1, 2)",
		"SELECT a FROM t WHERE ((EXISTS (SELECT 1 FROM u WHERE (u.a = t.a)) AND (b IN (SELECT b FROM v))) AND (c NOT IN (1, 2)))"},
	{"select (select max(a) from t) + 1", "SELECT ((SELECT max(a) FROM t) + 1)"},
	{"select a from t where a > all (select b from u) or a = any (values (1)) or a < some (select 1)",
		"SELECT a FROM t WHERE (((a > ALL (SELECT b FROM u)) OR (a = ANY (VALUES (1)))) OR (a < ANY (SELECT 1)))"},
	{"select 1 union select 2 union all select 3", "(SELECT 1 UNION SELECT 2) UNION ALL SELECT 3"},
	{"select 1 union select 2 intersect select 3", "SELECT 1 UNION (SELECT 2 INTERSECT SELECT 3)"},
	{"select 1 except distinct select 2 order by 1 limit 1", "SELECT 1 EXCEPT SELECT 2 ORDER BY 1 LIMIT 1"},
	{"(select 1 order by 1) union (select 2 limit 3)", "(SELECT 1 ORDER BY 1) UNION (SELECT 2 LIMIT 3)"},
	{"(select 1)", "SELECT 1"},
	{"values (1, 'a'), (2, 'b') order by 1", "VALUES (1, 'a'), (2, 'b') ORDER BY 1"},
	{"select count(distinct a), count(all b), sum(x), now(), pg_catalog.lower('A') from t",
		"SELECT count(DISTINCT a), count(b), sum(x), now(), pg_catalog.lower('A') FROM t"},
	{"select left('abc', 2), \"left\"('abc', 1)", `SELECT "left"('abc', 2), "left"('abc', 1)`},
	{"select timestamp, int from t", `SELECT "timestamp", "int" FROM t`},

	// UPDATE / DELETE
	{"update t set a = 1, b = default where c = 2 returning *", "UPDATE t SET a = 1, b = DEFAULT WHERE (c = 2) RETURNING *"},
	{"update t x set a = x.a + 1 from u where u.id = x.id", "UPDATE t AS x SET a = (x.a + 1) FROM u WHERE (u.id = x.id)"},
	{"update t as x set a = 1", "UPDATE t AS x SET a = 1"},
	{"delete from t", "DELETE FROM t"},
	{"delete from t as x using u where x.a = u.a returning x.*", "DELETE FROM t AS x USING u WHERE (x.a = u.a) RETURNING x.*"},
	{"delete from t x where a", "DELETE FROM t AS x WHERE a"},

	// Transactions
	{"begin", "BEGIN"},
	{"begin work", "BEGIN"},
	{"begin transaction isolation level serializable", "BEGIN ISOLATION LEVEL SERIALIZABLE"},
	{"begin isolation level repeatable read read only", "BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY"},
	{"begin read write, isolation level read committed, not deferrable",
		"BEGIN ISOLATION LEVEL READ COMMITTED, READ WRITE, NOT DEFERRABLE"},
	{"start transaction isolation level read uncommitted, deferrable",
		"START TRANSACTION ISOLATION LEVEL READ UNCOMMITTED, DEFERRABLE"},
	{"start transaction", "START TRANSACTION"},
	{"commit", "COMMIT"},
	{"commit work", "COMMIT"},
	{"end transaction", "COMMIT"},
	{"commit and chain", "COMMIT AND CHAIN"},
	{"commit and no chain", "COMMIT"},
	{"rollback", "ROLLBACK"},
	{"abort", "ROLLBACK"},
	{"rollback transaction and chain", "ROLLBACK AND CHAIN"},
	{"savepoint s1", "SAVEPOINT s1"},
	{"release s1", "RELEASE SAVEPOINT s1"},
	{"release savepoint s1", "RELEASE SAVEPOINT s1"},
	{"rollback to s1", "ROLLBACK TO SAVEPOINT s1"},
	{"rollback work to savepoint s1", "ROLLBACK TO SAVEPOINT s1"},
	{"set transaction isolation level serializable", "SET TRANSACTION ISOLATION LEVEL SERIALIZABLE"},
	{"set transaction read only", "SET TRANSACTION READ ONLY"},

	// SET / SHOW / RESET / EXPLAIN
	{"set search_path = public, 'x y'", "SET search_path TO 'public', 'x y'"},
	{"set local work_mem to 1024", "SET LOCAL work_mem TO 1024"},
	{"set session enable_seqscan = off", "SET enable_seqscan TO 'off'"},
	{"set extra_float_digits = -3", "SET extra_float_digits TO -3"},
	{"set x = +0, - 1.5", "SET x TO 0, -1.5"},
	{"set x = on", "SET x TO 'on'"},
	{"set x to true", "SET x TO 'true'"},
	{"set x to default", "SET x TO DEFAULT"},
	{"set my.custom = 1.5", "SET my.custom TO 1.5"},
	{"set time zone 'UTC'", "SET timezone TO 'UTC'"},
	{"set time zone local", "SET timezone TO DEFAULT"},
	{"show search_path", "SHOW search_path"},
	{"show all", "SHOW ALL"},
	{"show time zone", "SHOW timezone"},
	{"show transaction isolation level", "SHOW transaction_isolation"},
	{"reset all", "RESET ALL"},
	{"deallocate prepare foo", "DEALLOCATE foo"},
	{"DEALLOCATE ALL", "DEALLOCATE ALL"},
	{"discard all", "DISCARD ALL"},
	{"discard temporary", "DISCARD TEMP"},
	{"reset work_mem", "RESET work_mem"},
	{"explain select 1", "EXPLAIN SELECT 1"},
	{"explain analyze verbose select 1", "EXPLAIN (ANALYZE, VERBOSE) SELECT 1"},
	{"explain analyse delete from t", "EXPLAIN (ANALYZE) DELETE FROM t"},
	{"explain (analyze, costs off, format json) update t set a = 1", "EXPLAIN (ANALYZE, COSTS off, FORMAT json) UPDATE t SET a = 1"},
	{"explain insert into t values (1)", "EXPLAIN INSERT INTO t VALUES (1)"},
}

func TestStatements(t *testing.T) {
	for _, tt := range stmtTests {
		if tt.out == "" {
			continue
		}
		t.Run(tt.in, func(t *testing.T) {
			s := mustParse(t, tt.in)
			if got := ast.String(s); got != tt.out {
				t.Fatalf("deparse\n got: %s\nwant: %s", got, tt.out)
			}
			checkRoundTrip(t, s)
		})
	}
}

// exprTests maps expressions to their fully parenthesised deparse, which
// shows how precedence and associativity were resolved.
var exprTests = []struct{ in, out string }{
	// Arithmetic precedence and associativity
	{"1 + 2 * 3", "(1 + (2 * 3))"},
	{"(1 + 2) * 3", "((1 + 2) * 3)"},
	{"1 - 2 - 3", "((1 - 2) - 3)"},
	{"8 / 2 / 2", "((8 / 2) / 2)"},
	{"a % b * c", "((a % b) * c)"},
	{"2 ^ 3 ^ 2", "((2 ^ 3) ^ 2)"},
	{"2 * 3 ^ 2", "(2 * (3 ^ 2))"},
	{"-a ^ 2", "((- a) ^ 2)"},
	{"-2 ^ 2", "(-2 ^ 2)"},
	{"- 5", "-5"},
	{"- - 5", "5"},
	{"-(5)", "-5"},
	{"+a", "(+ a)"},
	{"-a::int", "(- a::int)"},
	{"-1.5e3", "-1.5e3"},
	{"a - -1", "(a - -1)"},
	{"a<-1", "(a < -1)"},
	{"a*-1", "(a * -1)"},
	{"a !=b", "(a <> b)"},
	{"a<>b", "(a <> b)"},
	{"a <= b and c >= d", "((a <= b) AND (c >= d))"},
	// || is an "other" operator: looser than arithmetic, tighter than comparison
	{"a || b || c", "((a || b) || c)"},
	{"a || b + c", "(a || (b + c))"},
	{"a || b = c", "((a || b) = c)"},
	{"a ~ b || c", "((a ~ b) || c)"},
	{"~ a + b", "(~ (a + b))"},
	// Boolean operators
	{"a or b and c", "(a OR (b AND c))"},
	{"a and b or c", "((a AND b) OR c)"},
	{"not a and b", "((NOT a) AND b)"},
	{"not a = b", "(NOT (a = b))"},
	{"not not a", "(NOT (NOT a))"},
	{"a = not b", "(a = (NOT b))"},
	{"not a is null", "(NOT (a IS NULL))"},
	// IS
	{"a is null", "(a IS NULL)"},
	{"a is not null", "(a IS NOT NULL)"},
	{"a isnull", "(a IS NULL)"},
	{"a notnull", "(a IS NOT NULL)"},
	{"a is true and b is not false", "((a IS TRUE) AND (b IS NOT FALSE))"},
	{"a is unknown", "(a IS UNKNOWN)"},
	{"a = b is null", "((a = b) IS NULL)"},
	{"a is null = b", "((a IS NULL) = b)"},
	{"a is null is null", "((a IS NULL) IS NULL)"},
	{"a is distinct from b", "(a IS DISTINCT FROM b)"},
	{"a is not distinct from b + 1", "(a IS NOT DISTINCT FROM (b + 1))"},
	{"a is distinct from b = c", "(a IS DISTINCT FROM (b = c))"},
	// BETWEEN / IN / LIKE
	{"a between 1 and 2", "(a BETWEEN 1 AND 2)"},
	{"a not between symmetric 1 and 2 + 3", "(a NOT BETWEEN SYMMETRIC 1 AND (2 + 3))"},
	{"a between asymmetric 1 and 2", "(a BETWEEN 1 AND 2)"},
	{"a between 1 and 2 and b", "((a BETWEEN 1 AND 2) AND b)"},
	{"a between b and c = d", "((a BETWEEN b AND c) = d)"},
	{"a = b between c and d", "(a = (b BETWEEN c AND d))"},
	{"a in (1, 2, 3)", "(a IN (1, 2, 3))"},
	{"a not in (1)", "(a NOT IN (1))"},
	{"a + 1 in (b)", "((a + 1) IN (b))"},
	{"a in (1) in (true)", "((a IN (1)) IN (TRUE))"},
	{"a like 'x%'", "(a LIKE 'x%')"},
	{"a not ilike 'x' || '%' escape '!'", "(a NOT ILIKE ('x' || '%') ESCAPE '!')"},
	{"a like b = c", "((a LIKE b) = c)"},
	{"a = b like c", "(a = (b LIKE c))"},
	// Casts
	{"a::int", "a::int"},
	{"a::int::text", "a::int::text"},
	{"1 + a::float8", "(1 + a::float8)"},
	{"(1 + a)::bigint", "(1 + a)::bigint"},
	{"(-1)::int", "(-1)::int"},
	{"cast(a as varchar(10))", "CAST(a AS varchar(10))"},
	{"cast(a + 1 as double precision)", "CAST((a + 1) AS double precision)"},
	{"a::character varying(3)", "a::character varying(3)"},
	{"'1'::timestamp(3) with time zone", "'1'::timestamp(3) with time zone"},
	{"timestamp '2024-01-01 00:00:00'", "timestamp '2024-01-01 00:00:00'"},
	{"timestamp without time zone '2024-01-01'", "timestamp without time zone '2024-01-01'"},
	{"int '5'", "int '5'"},
	{"integer '5' + 1", "(integer '5' + 1)"},
	{"double precision '1.5'", "double precision '1.5'"},
	{"varchar(3) 'abc'", "varchar(3) 'abc'"},
	{"boolean 't'", "boolean 't'"},
	{"interval '1 day'", "interval '1 day'"},
	{"text 'abc'", "text 'abc'"},
	{"int4 '1'", "int4 '1'"},
	{"pg_catalog.int8 '1'", "pg_catalog.int8 '1'"},
	// CASE, COALESCE, NULLIF, GREATEST, LEAST
	{"case when a then 1 when b then 2 else 3 end", "CASE WHEN a THEN 1 WHEN b THEN 2 ELSE 3 END"},
	{"case a when 1 then 'x' end", "CASE a WHEN 1 THEN 'x' END"},
	{"case when a > 1 then b + 1 end * 2", "(CASE WHEN (a > 1) THEN (b + 1) END * 2)"},
	{"coalesce(a, b, 0)", "COALESCE(a, b, 0)"},
	{"nullif(a, '')", "NULLIF(a, '')"},
	{"greatest(1, 2) + least(3, 4)", "(GREATEST(1, 2) + LEAST(3, 4))"},
	// Functions
	{"count(*)", "count(*)"},
	{"count(distinct a + 1)", "count(DISTINCT (a + 1))"},
	{"f()", "f()"},
	{"s.f(1, 'a')", "s.f(1, 'a')"},
	{"upper(name) || '!'", "(upper(name) || '!')"},
	{"current_date", "CURRENT_DATE"},
	{"current_timestamp(3)", "CURRENT_TIMESTAMP(3)"},
	{"localtimestamp", "LOCALTIMESTAMP"},
	{"current_user", "CURRENT_USER"},
	{"current_schema", "CURRENT_SCHEMA"},
	{"current_schema()", `"current_schema"()`},
	// Literals and names
	{"true", "TRUE"},
	{"null", "NULL"},
	{"$1 + $12", "($1 + $12)"},
	{"'it''s'", "'it''s'"},
	{"E'a\\nb\\'c'", "'a\nb''c'"},
	{"e'\\x41\\101\\u00e9\\U0001F600'", "'AAé😀'"},
	{"'a\\nb'", "'a\\nb'"},
	{"'foo'\n'bar'", "'foobar'"},
	{"'foo' -- c\n  -- c2\n 'bar'", "'foobar'"},
	{"E'a\\\\'\n'\\n'", "'a\\\n'"},
	{"$$it's$$", "'it''s'"},
	{"$tag$a$$b$tag$", "'a$$b'"},
	{"a.b.c", "a.b.c"},
	{`"A"."B"`, `"A"."B"`},
	{`"a""b"`, `"a""b"`},
	{"FooBar", "foobar"},
	{"t.from", `t."from"`},
	{"1_000_000", "1000000"},
	{"0x1F + 0o17 + 0b101", "((31 + 15) + 5)"},
	{"1.5", "1.5"},
	{".5", ".5"},
	{"1.", "1."},
	{"1e10", "1e10"},
	{"1.5E-3", "1.5E-3"},
	{"99999999999999999999", "99999999999999999999"},
	{"-9223372036854775808", "-9223372036854775808"},
	{"9223372036854775807", "9223372036854775807"},
	{"a /* nested /* comment */ still */ + 1", "(a + 1)"},
	// Subqueries
	{"exists (select 1)", "EXISTS (SELECT 1)"},
	{"not exists (select 1)", "(NOT EXISTS (SELECT 1))"},
	{"(select 1) + 1", "((SELECT 1) + 1)"},
	{"a in (select b from t where c)", "(a IN (SELECT b FROM t WHERE c))"},
	{"a not in (values (1))", "(a NOT IN (VALUES (1)))"},
	{"a = any (select 1)", "(a = ANY (SELECT 1))"},
}

func TestExpressions(t *testing.T) {
	for _, tt := range exprTests {
		t.Run(tt.in, func(t *testing.T) {
			e, err := ParseExpr(tt.in)
			if err != nil {
				t.Fatalf("ParseExpr(%q): %v", tt.in, err)
			}
			got := ast.String(e)
			if got != tt.out {
				t.Fatalf("deparse\n got: %s\nwant: %s", got, tt.out)
			}
			e2, err := ParseExpr(got)
			if err != nil {
				t.Fatalf("reparse of %q: %v", got, err)
			}
			if !equalIgnoringPos(e, e2) {
				t.Fatalf("round trip changed the tree for %q", got)
			}
			// The expression must also work inside a statement.
			checkRoundTrip(t, mustParse(t, "SELECT "+tt.in))
		})
	}
}

func TestLiteralValues(t *testing.T) {
	tests := []struct {
		in   string
		want ast.Expr
	}{
		{"42", &ast.IntegerLit{Value: 42}},
		{"-2147483648", &ast.IntegerLit{Value: -2147483648}},
		{"2147483648", &ast.IntegerLit{Value: 2147483648}},
		{"-9223372036854775807", &ast.IntegerLit{Value: -9223372036854775807}},
		{"9223372036854775808", &ast.NumericLit{Text: "9223372036854775808"}},
		{"0xFFFFFFFFFFFFFFFFFF", &ast.NumericLit{Text: "0xFFFFFFFFFFFFFFFFFF"}},
		{"1.25", &ast.NumericLit{Text: "1.25"}},
		{"- 1.25", &ast.NumericLit{Text: "-1.25"}},
		{"'a''b'", &ast.StringLit{Value: "a'b"}},
		{`E'\t\\'`, &ast.StringLit{Value: "\t\\"}},
		{`E'\q'`, &ast.StringLit{Value: "q"}},
		{"E'\\xZ'", &ast.StringLit{Value: "xZ"}},
		{"E'\\uD83D\\uDE00'", &ast.StringLit{Value: "😀"}},
		{"$1", &ast.ParamRef{Number: 1}},
		{"false", &ast.BoolLit{Value: false}},
		{"null", &ast.NullLit{}},
	}
	for _, tt := range tests {
		e, err := ParseExpr(tt.in)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tt.in, err)
		}
		if !equalIgnoringPos(e, tt.want) {
			t.Errorf("ParseExpr(%q) = %#v, want %#v", tt.in, e, tt.want)
		}
	}
}

func TestIdentifiers(t *testing.T) {
	long := strings.Repeat("x", 70)
	tests := []struct {
		in   string
		want ast.Expr
	}{
		{"Foo", &ast.ColumnRef{Column: "foo"}},
		{`"Foo"`, &ast.ColumnRef{Column: "Foo"}},
		{`"a""b"`, &ast.ColumnRef{Column: `a"b`}},
		{`s.T.c`, &ast.ColumnRef{Schema: "s", Table: "t", Column: "c"}},
		{`t.select`, &ast.ColumnRef{Table: "t", Column: "select"}},
		{"ÄbC", &ast.ColumnRef{Column: "Äbc"}},
		{"a$1", &ast.ColumnRef{Column: "a$1"}},
		{long, &ast.ColumnRef{Column: long[:63]}},
		{"values", &ast.ColumnRef{Column: "values"}},
		{"double", &ast.ColumnRef{Column: "double"}},
		{"first", &ast.ColumnRef{Column: "first"}},
	}
	for _, tt := range tests {
		e, err := ParseExpr(tt.in)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tt.in, err)
		}
		if !equalIgnoringPos(e, tt.want) {
			t.Errorf("ParseExpr(%q) = %#v, want %#v", tt.in, e, tt.want)
		}
	}
}

func TestTypeNames(t *testing.T) {
	tests := []struct {
		in   string
		want ast.TypeName
	}{
		{"int", ast.TypeName{Name: "int"}},
		{"INTEGER", ast.TypeName{Name: "integer"}},
		{"int4", ast.TypeName{Name: "int4"}},
		{"bigint", ast.TypeName{Name: "bigint"}},
		{"int8", ast.TypeName{Name: "int8"}},
		{"smallint", ast.TypeName{Name: "smallint"}},
		{"boolean", ast.TypeName{Name: "boolean"}},
		{"bool", ast.TypeName{Name: "bool"}},
		{"text", ast.TypeName{Name: "text"}},
		{"double  precision", ast.TypeName{Name: "double precision"}},
		{"float8", ast.TypeName{Name: "float8"}},
		{"float", ast.TypeName{Name: "float"}},
		{"float(24)", ast.TypeName{Name: "float", Mods: []int64{24}}},
		{"varchar", ast.TypeName{Name: "varchar"}},
		{"varchar(255)", ast.TypeName{Name: "varchar", Mods: []int64{255}}},
		{"character varying(10)", ast.TypeName{Name: "character varying", Mods: []int64{10}}},
		{"char varying(10)", ast.TypeName{Name: "character varying", Mods: []int64{10}}},
		{"char(3)", ast.TypeName{Name: "char", Mods: []int64{3}}},
		{"national character varying", ast.TypeName{Name: "national character varying"}},
		{"timestamp", ast.TypeName{Name: "timestamp"}},
		{"timestamp without time zone", ast.TypeName{Name: "timestamp without time zone"}},
		{"timestamp(3) without time zone", ast.TypeName{Name: "timestamp without time zone", Mods: []int64{3}}},
		{"timestamp with time zone", ast.TypeName{Name: "timestamp with time zone"}},
		{"timestamptz", ast.TypeName{Name: "timestamptz"}},
		{"numeric(10, -2)", ast.TypeName{Name: "numeric", Mods: []int64{10, -2}}},
		{"int[][3]", ast.TypeName{Name: "int", ArrayDims: 2}},
		{`"MyType"`, ast.TypeName{Name: "MyType"}},
		{"pg_catalog.varchar(5)", ast.TypeName{Schema: "pg_catalog", Name: "varchar", Mods: []int64{5}}},
	}
	for _, tt := range tests {
		got, err := ParseTypeName(tt.in)
		if err != nil {
			t.Fatalf("ParseTypeName(%q): %v", tt.in, err)
		}
		got.Loc = ast.Loc{}
		if !reflect.DeepEqual(*got, tt.want) {
			t.Errorf("ParseTypeName(%q) = %+v, want %+v", tt.in, *got, tt.want)
		}
		again, err := ParseTypeName(ast.String(got))
		if err != nil || !equalIgnoringPos(got, again) {
			t.Errorf("type %q does not round-trip via %q (%v)", tt.in, ast.String(got), err)
		}
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		in   string
		msg  string
		pos  int // byte offset
		code string
	}{
		{"SELECT * FROM", "syntax error at end of input", 13, CodeSyntaxError},
		{"SELECT * FROM t WHERE", "syntax error at end of input", 21, CodeSyntaxError},
		{"SELEC 1", `syntax error at or near "SELEC"`, 0, CodeSyntaxError},
		{"SELECT 1 FROM FROM t", `syntax error at or near "FROM"`, 14, CodeSyntaxError},
		{"SELECT a + FROM t", `syntax error at or near "FROM"`, 11, CodeSyntaxError},
		{"SELECT a = = 1 FROM", "syntax error at end of input", 19, CodeSyntaxError},
		{"SELECT a < b < c", `syntax error at or near "<"`, 13, CodeSyntaxError},
		{"SELECT a = b = c", `syntax error at or near "="`, 13, CodeSyntaxError},
		{"SELECT a LIKE b LIKE c", `syntax error at or near "LIKE"`, 16, CodeSyntaxError},
		{"SELECT a BETWEEN 1 AND 2 BETWEEN 3 AND 4", `syntax error at or near "BETWEEN"`, 25, CodeSyntaxError},
		{"SELECT a IS DISTINCT FROM b IS NULL", `syntax error at or near "IS"`, 28, CodeSyntaxError},
		{"SELECT 'abc", `unterminated quoted string at or near "'abc"`, 7, CodeSyntaxError},
		{"SELECT E'abc\\'", `unterminated quoted string at or near "E'abc\'"`, 7, CodeSyntaxError},
		{"SELECT \"abc", `unterminated quoted identifier at or near ""abc"`, 7, CodeSyntaxError},
		{`SELECT ""`, `zero-length delimited identifier at or near """"`, 7, CodeSyntaxError},
		{"SELECT 1 /* x /* y */", `unterminated /* comment at or near "/* x /* y */"`, 9, CodeSyntaxError},
		{"SELECT $$abc", `unterminated dollar-quoted string at or near "$$abc"`, 7, CodeSyntaxError},
		{"SELECT 123abc", `trailing junk after numeric literal at or near "123a"`, 7, CodeSyntaxError},
		{"SELECT 1.5e", `trailing junk after numeric literal at or near "1.5e"`, 7, CodeSyntaxError},
		{"SELECT 1e+", `trailing junk after numeric literal at or near "1e+"`, 7, CodeSyntaxError},
		{"SELECT 1_", `trailing junk after numeric literal at or near "1_"`, 7, CodeSyntaxError},
		{"SELECT 0x", `invalid hexadecimal integer at or near "0x"`, 7, CodeSyntaxError},
		{"SELECT $1x", `trailing junk after parameter at or near "$1x"`, 7, CodeSyntaxError},
		{"SELECT $0", `parameter number too large at or near "$0"`, 7, CodeSyntaxError},
		{"SELECT E'\\u12'", "invalid Unicode escape", 9, CodeInvalidEscapeSequence},
		{"SELECT E'\\uD800'", "invalid Unicode surrogate pair", 15, CodeInvalidEscapeSequence},
		{"SELECT E'\\xff'", `invalid byte sequence for encoding "UTF8": 0xff`, 7, CodeCharacterNotInRepertoire},
		{"SELECT 'a\xffb'", `invalid byte sequence for encoding "UTF8": 0xff`, 9, CodeCharacterNotInRepertoire},
		{"SELECT 'x' 'y'", `syntax error at or near "'y'"`, 11, CodeSyntaxError},
		{"SELECT x'1F'", `syntax error at or near "x'1F'"`, 7, CodeSyntaxError},
		{"SELECT a.b.c.d FROM t", "improper qualified name (too many dotted names): a.b.c.d", 7, CodeSyntaxError},
		{"SELECT 1; SELECT FROM", "syntax error at end of input", 21, CodeSyntaxError},
		{"SELECT 1 SELECT 2", `syntax error at or near "SELECT"`, 9, CodeSyntaxError},
		{"SELECT count(*) OVER () FROM t", `syntax error at or near "OVER"`, 16, CodeSyntaxError},
		{"SELECT a FROM t LIMIT 1, 2", "LIMIT #,# syntax is not supported", 16, CodeSyntaxError},
		{"SELECT 1 ORDER BY 1 LIMIT 1 LIMIT 2", "multiple LIMIT clauses not allowed", 28, CodeSyntaxError},
		{"(SELECT 1 ORDER BY 1) ORDER BY 1", "multiple ORDER BY clauses not allowed", 22, CodeSyntaxError},
		{"VALUES (1), (2, 3)", "VALUES lists must all be the same length", 12, CodeSyntaxError},
		{"VALUES (1) FOR UPDATE", "FOR UPDATE is not allowed with VALUES", 11, CodeFeatureNotSupported},
		{"CREATE TABLE t (a)", `syntax error at or near ")"`, 17, CodeSyntaxError},
		{"CREATE TABLE t (a int DEFAULT)", `syntax error at or near ")"`, 29, CodeSyntaxError},
		{"CREATE TABLE t (a int REFERENCES u)", `syntax error at or near "REFERENCES"`, 22, CodeSyntaxError},
		{"CREATE TABLE select (a int)", `syntax error at or near "select"`, 13, CodeSyntaxError},
		{"DROP TABLE", "syntax error at end of input", 10, CodeSyntaxError},
		{"INSERT INTO t VALUES (1", "syntax error at end of input", 23, CodeSyntaxError},
		{"UPDATE t SET a = 1 WHERE", "syntax error at end of input", 24, CodeSyntaxError},
		{"DELETE t", `syntax error at or near "t"`, 7, CodeSyntaxError},
		{"BEGIN ISOLATION LEVEL", "syntax error at end of input", 21, CodeSyntaxError},
		{"SET TRANSACTION", "syntax error at end of input", 15, CodeSyntaxError},
		{"SELECT CASE END", `syntax error at or near "END"`, 12, CodeSyntaxError},
		{"SELECT a FROM t WHERE b SIMILAR TO 'x'", `syntax error at or near "SIMILAR"`, 24, CodeSyntaxError},
		{"SELECT * FROM a JOIN b", "syntax error at end of input", 22, CodeSyntaxError},
		{"SELECT é FROM ü WHERE ", "syntax error at end of input", 24, CodeSyntaxError},
		{"SELECT a @@@", "syntax error at end of input", 12, CodeSyntaxError},
		{"SELECT left FROM t", `syntax error at or near "left"`, 7, CodeSyntaxError},
		{"EXPLAIN CREATE TABLE t ()", `syntax error at or near "CREATE"`, 8, CodeSyntaxError},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			_, err := ParseScript(tt.in)
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("ParseScript(%q) error = %v, want *Error", tt.in, err)
			}
			if pe.Message != tt.msg || pe.Pos != tt.pos || pe.Code != tt.code {
				t.Fatalf("ParseScript(%q) = %q at %d (%s), want %q at %d (%s)",
					tt.in, pe.Message, pe.Pos, pe.Code, tt.msg, tt.pos, tt.code)
			}
		})
	}
}

func TestErrorPosition(t *testing.T) {
	src := "SELECT 'é',\n  ü FROM"
	_, err := Parse(src)
	pe := err.(*Error)
	if pe.Pos != len(src) || pe.Position != 21 {
		t.Fatalf("Pos=%d Position=%d", pe.Pos, pe.Position)
	}
	src = "SELECT 'é',\n  ü FROM FROM"
	_, err = Parse(src)
	pe = err.(*Error)
	if line, col := pe.LineCol(src); line != 2 || col != 10 {
		t.Fatalf("LineCol = %d:%d, want 2:10", line, col)
	}
	if pe.Position != 22 {
		t.Fatalf("Position = %d, want 22", pe.Position)
	}
}

func TestParseScript(t *testing.T) {
	stmts, err := ParseScript(";; BEGIN; INSERT INTO t VALUES (';'); -- c;\n /* ; */ COMMIT;;")
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 3 {
		t.Fatalf("got %d statements", len(stmts))
	}
	if _, ok := stmts[0].(*ast.BeginStmt); !ok {
		t.Errorf("stmt 0 is %T", stmts[0])
	}
	if _, ok := stmts[2].(*ast.CommitStmt); !ok {
		t.Errorf("stmt 2 is %T", stmts[2])
	}
	if stmts[1].Pos() != 10 || stmts[2].Pos() != 53 {
		t.Errorf("positions %d, %d", stmts[1].Pos(), stmts[2].Pos())
	}

	for _, src := range []string{"", "  ", ";", " ; ; -- x"} {
		s, err := Parse(src)
		if s != nil || err != nil {
			t.Errorf("Parse(%q) = %v, %v", src, s, err)
		}
	}
	if _, err := Parse("SELECT 1; SELECT 2"); err == nil ||
		err.Error() != "cannot insert multiple commands into a prepared statement" {
		t.Errorf("Parse of two statements: %v", err)
	}
	if s, err := Parse("SELECT 1;"); err != nil || s == nil {
		t.Errorf("Parse with trailing ';': %v, %v", s, err)
	}
}

func TestPositions(t *testing.T) {
	src := "SELECT a + b AS s FROM t x WHERE c IS NULL"
	sel := mustParse(t, src).(*ast.SelectStmt)
	plus := sel.Targets[0].Expr.(*ast.BinaryExpr)
	if plus.Pos() != strings.Index(src, "+") || plus.Left.Pos() != 7 || plus.Right.Pos() != 11 {
		t.Errorf("binary positions %d %d %d", plus.Pos(), plus.Left.Pos(), plus.Right.Pos())
	}
	if p := sel.From[0].Pos(); p != strings.Index(src, "t x") {
		t.Errorf("table pos %d", p)
	}
	is := sel.Where.(*ast.IsExpr)
	if is.Pos() != strings.Index(src, "IS") || is.Expr.Pos() != strings.Index(src, "c IS") {
		t.Errorf("IS positions %d %d", is.Pos(), is.Expr.Pos())
	}

	ct := mustParse(t, "CREATE TABLE t (a int NOT NULL, b text)").(*ast.CreateTableStmt)
	if ct.Columns[1].Pos() != 32 || ct.Columns[0].Type.Pos() != 18 || ct.Columns[0].Constraints[0].Pos() != 22 {
		t.Errorf("column positions %d %d %d", ct.Columns[1].Pos(), ct.Columns[0].Type.Pos(), ct.Columns[0].Constraints[0].Pos())
	}

	// Positions are byte offsets.
	e, _ := ParseExpr("'ü' || x")
	if e.(*ast.BinaryExpr).Right.Pos() != 8 {
		t.Errorf("byte offset %d", e.(*ast.BinaryExpr).Right.Pos())
	}
	// A folded negative constant starts at the minus sign.
	e, _ = ParseExpr("  - 5")
	if e.Pos() != 2 {
		t.Errorf("negative literal pos %d", e.Pos())
	}
}

func TestWalk(t *testing.T) {
	s := mustParse(t, `SELECT a, f(b + 1) FROM t JOIN u ON t.x = u.x
		WHERE c IN (SELECT d FROM v WHERE e > 0) ORDER BY g`)
	var cols []string
	ast.Inspect(s, func(n ast.Node) bool {
		if c, ok := n.(*ast.ColumnRef); ok {
			cols = append(cols, ast.String(c))
		}
		return true
	})
	want := "a b t.x u.x c d e g"
	if got := strings.Join(cols, " "); got != want {
		t.Errorf("columns %q, want %q", got, want)
	}

	// Pruning: don't descend into subqueries.
	cols = nil
	ast.Inspect(s, func(n ast.Node) bool {
		if _, ok := n.(*ast.InExpr); ok {
			return false
		}
		if c, ok := n.(*ast.ColumnRef); ok {
			cols = append(cols, c.Column)
		}
		return true
	})
	if got := strings.Join(cols, " "); got != "a b x x g" {
		t.Errorf("pruned columns %q", got)
	}

	// Every statement in the table tests can be walked.
	for _, tt := range stmtTests {
		if tt.out == "" {
			continue
		}
		n := 0
		ast.Inspect(mustParse(t, tt.in), func(ast.Node) bool { n++; return true })
		if n == 0 {
			t.Errorf("no nodes visited for %q", tt.in)
		}
	}
}

func TestStatementFields(t *testing.T) {
	b := mustParse(t, "BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY").(*ast.BeginStmt)
	if b.Modes.Isolation != ast.RepeatableRead || b.Modes.Access != ast.AccessReadOnly {
		t.Errorf("modes %+v", b.Modes)
	}
	ins := mustParse(t, "INSERT INTO t (a, b) VALUES (1, DEFAULT)").(*ast.InsertStmt)
	if v := ins.Source.(*ast.ValuesStmt); len(v.Rows) != 1 {
		t.Errorf("rows %d", len(v.Rows))
	} else if _, ok := v.Rows[0][1].(*ast.DefaultExpr); !ok {
		t.Errorf("DEFAULT is %T", v.Rows[0][1])
	}
	ex := mustParse(t, "EXPLAIN (ANALYZE false, FORMAT 'json') SELECT 1").(*ast.ExplainStmt)
	if v, ok := ex.Option("analyze"); !ok || v != "false" {
		t.Errorf("analyze option %q %v", v, ok)
	}
	if v, _ := ex.Option("format"); v != "json" {
		t.Errorf("format option %q", v)
	}
	ct := mustParse(t, "CREATE TABLE t (a varchar(10) NOT NULL DEFAULT 'x' CHECK (a <> ''))").(*ast.CreateTableStmt)
	col := ct.Columns[0]
	if col.Type.Name != "varchar" || col.Type.Mods[0] != 10 || len(col.Constraints) != 3 ||
		col.Constraints[1].Kind != ast.ConstraintDefault || col.Constraints[2].Kind != ast.ConstraintCheck {
		t.Errorf("column %+v", col)
	}
	// Stored DEFAULT/CHECK expressions survive a String/ParseExpr cycle.
	chk := col.Constraints[2].Expr
	again, err := ParseExpr(ast.String(chk))
	if err != nil || !equalIgnoringPos(chk, again) {
		t.Errorf("check expression round trip: %v", err)
	}
}

func FuzzParse(f *testing.F) {
	for _, tt := range stmtTests {
		f.Add(tt.in)
	}
	for _, tt := range exprTests {
		f.Add("SELECT " + tt.in)
	}
	f.Add("SELECT 'a\n'\n'b' /* /* */ */ -- x\n FROM t; BEGIN; COMMIT")
	f.Fuzz(func(t *testing.T, src string) {
		stmts, err := ParseScript(src)
		if err != nil {
			if _, ok := err.(*Error); !ok {
				t.Fatalf("non-parser error %T", err)
			}
			return
		}
		// Whatever parses must deparse to SQL that parses back to the
		// same tree.
		for _, s := range stmts {
			// Every node reports a position within the source.
			ast.Inspect(s, func(n ast.Node) bool {
				if p := n.Pos(); p < 0 || p >= len(src) {
					t.Fatalf("%T has position %d outside source of length %d", n, p, len(src))
				}
				return true
			})
			out := ast.String(s)
			s2, err := Parse(out)
			if err != nil {
				t.Fatalf("deparse of %q is %q which fails to parse: %v", src, out, err)
			}
			if out2 := ast.String(s2); out2 != out {
				t.Fatalf("deparse of %q not stable:\n first: %s\nsecond: %s", src, out, out2)
			}
			if !equalIgnoringPos(s, s2) {
				t.Fatalf("round trip of %q via %q changed the tree", src, out)
			}
		}
	})
}

func TestParenthesizedQueries(t *testing.T) {
	tests := []struct{ in, out string }{
		{"SELECT * FROM ((SELECT 1) UNION (SELECT 2)) AS s", "SELECT * FROM (SELECT 1 UNION SELECT 2) AS s"},
		{"SELECT * FROM ((SELECT 1 LIMIT 1) UNION SELECT 2) s", "SELECT * FROM ((SELECT 1 LIMIT 1) UNION SELECT 2) AS s"},
		{"SELECT * FROM ((SELECT 1)) AS s", "SELECT * FROM (SELECT 1) AS s"},
		{"SELECT * FROM ((SELECT 1) s JOIN t ON true)", "SELECT * FROM (SELECT 1) AS s JOIN t ON TRUE"},
		{"SELECT * FROM ((a JOIN b ON x))", "SELECT * FROM a JOIN b ON x"},
		{"SELECT ((SELECT 1) UNION (SELECT 2))", "SELECT (SELECT 1 UNION SELECT 2)"},
		{"SELECT ((SELECT 1) + 1)", "SELECT ((SELECT 1) + 1)"},
		{"SELECT ((SELECT 1))", "SELECT (SELECT 1)"},
		{"SELECT a IN ((SELECT 1) UNION (SELECT 2))", "SELECT (a IN (SELECT 1 UNION SELECT 2))"},
		{"SELECT a IN ((SELECT 1), 2)", "SELECT (a IN ((SELECT 1), 2))"},
		{"SELECT a IN ((SELECT 1))", "SELECT (a IN (SELECT 1))"},
		{"SELECT EXISTS ((SELECT 1) ORDER BY 1)", "SELECT EXISTS (SELECT 1 ORDER BY 1)"},
		{"EXPLAIN (SELECT 1)", "EXPLAIN SELECT 1"},
		{"EXPLAIN (VERBOSE) (SELECT 1)", "EXPLAIN (VERBOSE) SELECT 1"},
		{"((SELECT 1)) UNION ((SELECT 2) ORDER BY 1)", "SELECT 1 UNION (SELECT 2 ORDER BY 1)"},
	}
	for _, tt := range tests {
		s := mustParse(t, tt.in)
		if got := ast.String(s); got != tt.out {
			t.Errorf("%s\n got: %s\nwant: %s", tt.in, got, tt.out)
			continue
		}
		checkRoundTrip(t, s)
	}
}
