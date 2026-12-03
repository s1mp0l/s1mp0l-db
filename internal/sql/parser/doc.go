package parser

// Supported syntax
//
// Statements (Parse returns one; ParseScript returns all statements of a
// ';'-separated script, skipping empty ones):
//
//	CREATE TABLE [IF NOT EXISTS] name ( [column type [col_constraint ...] | table_constraint] [, ...] )
//	    col_constraint:   [CONSTRAINT name] { NOT NULL | NULL | DEFAULT b_expr | CHECK (expr) [NO INHERIT]
//	                                        | PRIMARY KEY | UNIQUE }
//	    table_constraint: [CONSTRAINT name] { CHECK (expr) [NO INHERIT] | PRIMARY KEY (cols) | UNIQUE (cols) }
//	DROP TABLE [IF EXISTS] name [, ...] [CASCADE | RESTRICT]
//	CREATE [UNIQUE] INDEX [CONCURRENTLY] [[IF NOT EXISTS] name] ON [ONLY] table [USING method]
//	    ( {column | (expr) | func(...)} [ASC | DESC] [NULLS {FIRST | LAST}] [, ...] )
//	DROP INDEX [CONCURRENTLY] [IF EXISTS] name [, ...] [CASCADE | RESTRICT]
//	INSERT INTO name [AS alias] [(cols)] { VALUES (...) [, ...] | query | DEFAULT VALUES } [RETURNING targets]
//	UPDATE name [[AS] alias] SET col = {expr | DEFAULT} [, ...] [FROM from_list] [WHERE expr] [RETURNING targets]
//	DELETE FROM name [[AS] alias] [USING from_list] [WHERE expr] [RETURNING targets]
//	query:
//	    SELECT [ALL | DISTINCT [ON (exprs)]] [targets] [FROM from_list] [WHERE expr]
//	           [GROUP BY exprs] [HAVING expr]
//	    VALUES (...) [, ...]
//	    query {UNION | INTERSECT | EXCEPT} [ALL | DISTINCT] query
//	    ( query )
//	  followed by [ORDER BY expr [ASC | DESC] [NULLS {FIRST | LAST}] [, ...]]
//	  [LIMIT {expr | ALL}] [OFFSET expr [ROW | ROWS]] [FETCH {FIRST | NEXT} [n] {ROW | ROWS} ONLY]
//	  [FOR {UPDATE | NO KEY UPDATE | SHARE | KEY SHARE} [OF tables] [NOWAIT | SKIP LOCKED]] ...
//	from item: name [[AS] alias [(cols)]] | [LATERAL] (query) [[AS] alias [(cols)]] | ( joined table )
//	           | item [NATURAL] [INNER | {LEFT | RIGHT | FULL} [OUTER]] JOIN item [ON expr | USING (cols)]
//	           | item CROSS JOIN item
//	BEGIN [WORK | TRANSACTION] [modes] | START TRANSACTION [modes]
//	    modes: ISOLATION LEVEL {SERIALIZABLE | REPEATABLE READ | READ COMMITTED | READ UNCOMMITTED}
//	           | READ WRITE | READ ONLY | [NOT] DEFERRABLE, separated by commas or spaces
//	COMMIT | END [WORK | TRANSACTION] [AND [NO] CHAIN]
//	ROLLBACK | ABORT [WORK | TRANSACTION] [AND [NO] CHAIN]
//	SAVEPOINT name | RELEASE [SAVEPOINT] name | ROLLBACK [WORK | TRANSACTION] TO [SAVEPOINT] name
//	SET TRANSACTION modes
//	SET [SESSION | LOCAL] name {TO | =} {value [, ...] | DEFAULT} | SET TIME ZONE {value | LOCAL | DEFAULT}
//	RESET {name | ALL | TIME ZONE}
//	SHOW {name | ALL | TIME ZONE | TRANSACTION ISOLATION LEVEL | SESSION AUTHORIZATION}
//	EXPLAIN [ANALYZE] [VERBOSE] stmt | EXPLAIN (option [value] [, ...]) stmt
//	    (stmt: a query, INSERT, UPDATE or DELETE)
//
// Expressions, by decreasing precedence (PostgreSQL's table):
//
//	::                                  cast (left)
//	+ -                                 unary (right); "- constant" is folded into the constant
//	^                                   (left)
//	* / %                               (left)
//	+ -                                 (left)
//	any other operator, e.g. ||         (left); also as prefix operators
//	BETWEEN [SYMMETRIC] IN LIKE ILIKE   (non-associative), all with NOT, LIKE ... ESCAPE
//	< > = <= >= <> (!= is <>)           (non-associative); op ANY/SOME/ALL (subquery)
//	IS [NOT] {NULL | TRUE | FALSE | UNKNOWN | DISTINCT FROM}, ISNULL, NOTNULL
//	NOT                                 (right)
//	AND                                 (left)
//	OR                                  (left)
//
// Primary expressions: integer constants (decimal, 0x/0o/0b, with
// underscores), decimal/exponent constants, 'strings' ('' escape, E'...'
// backslash escapes incl. \x, octal, \u and \U, $tag$ dollar quoting,
// newline-separated literals concatenated), TRUE, FALSE, NULL, $n,
// [schema.]table.column, t.*, function calls f(args), f(*),
// f(DISTINCT args), CASE (simple and searched), CAST(x AS type),
// typed literals (type 'string', e.g. timestamp '2024-01-01'), COALESCE,
// NULLIF, GREATEST, LEAST, EXISTS (query), (query), parentheses,
// CURRENT_DATE/TIME/TIMESTAMP, LOCALTIME[STAMP], CURRENT_USER and friends.
//
// Type names: int, integer, smallint, bigint, real, float[(p)], double
// precision, boolean, numeric/decimal/dec[(p[,s])], char/character
// [varying][(n)], varchar[(n)], national character [varying], bit
// [varying], timestamp/time [(p)] [with[out] time zone], interval, and
// any other (possibly schema-qualified) name with optional modifiers and
// [] array suffixes. The parser does not check that a type exists; the
// analyzer resolves TypeName.Name with types.LookupName.
//
// Lexical rules follow PostgreSQL: unquoted identifiers are folded to
// lower case (ASCII only) and truncated to 63 bytes; "quoted" identifiers
// keep their case ("" escapes a quote); -- and nested /* */ comments;
// operators are lexed greedily with PostgreSQL's trailing +/- rule.
//
// Keywords: all of PostgreSQL's reserved keywords are reserved here too
// (see ast.LookupKeyword for the full list of known keywords and their
// classes). Reserved keywords can be used as names only when quoted, or as
// column labels after AS. Column-name keywords (INT, TIMESTAMP, VALUES,
// COALESCE, ...) may name columns and tables but not functions;
// type/function-name keywords (LEFT, RIGHT, LIKE, JOIN, ...) may name
// functions but not columns. A bare column label (without AS) must be a
// non-keyword or unreserved keyword (PostgreSQL also allows most other
// keywords there).
//
// Not supported (syntax errors): WITH (CTEs), window functions (OVER),
// FILTER, WITHIN GROUP, aggregate ORDER BY, SIMILAR TO, COLLATE,
// AT TIME ZONE, array and row constructors, subscripts, op ANY (array),
// B'..'/X'..'/U&'..' literals, functions in FROM, ON CONFLICT, WHERE
// CURRENT OF, REFERENCES/FOREIGN KEY, EXCLUDE, GENERATED, TEMP/UNLOGGED
// tables, INCLUDE / WHERE / WITH / TABLESPACE / COLLATE / operator classes in
// CREATE INDEX, and all other statements (ALTER, TRUNCATE, ...).
