# 07 — Expression resolution, shippability and remote SQL

- Status: accepted
- Date: 2026-12-22

Oracle: `CONTRIB/deparse.c`, `CONTRIB/shippable.c`, `parse_oper.c`, `parse_func.c`, `parse_collate.c`, `parse_coerce.c`.

## 1. The problem

`optimizer.Expr` names operators by parser opcode, functions and types by name, keeps literals untyped and carries no collations. Whether an expression
means the same thing on the remote server depends on exactly those properties.

### Prerequisite: types must survive folding

`foldQualConstants` runs before the join search and drops types: `'ab' || ' '` becomes a bare `StringConst`, indistinguishable from an unknown literal, and
goopg itself already compares it wrongly with a `bpchar` column. `ParamRef` has no type either; the declared types stay in the postmaster, so every `c = $1` would remain local.
Therefore, before the resolver is written, `StringConst`, `NullConst` and `ParamRef` get a `Type`: a `catalog.Type`, as every other typed node of the
optimizer has. Its name is `unknown` for a query literal, a bare NULL and an undeclared parameter; the folder records the type of what it folds to
(`text` for `'ab' || ' '`), and an **empty** name says that nobody recorded a type, which is not shippable. Declared parameter types reach the planner through
`SearchPathCatalog.ParamTypes` (PREPARE's list, the Parse message's OIDs) and are part of the plan-cache key (`extendedPlanFingerprint`).
`InExpr` also keeps how it was written (`Quantified`, `SplicedArray`, `SplicedCasts`), because `x IN (a, b)` and `x = ANY (ARRAY[a, b])` type their items differently.

## 2. Resolved IR

`internal/rexpr`: `Var{rel, attno, type, typmod, collation}`, `Const`, `Param`, `FuncExpr`, `OpExpr`, `DistinctExpr`, `ScalarArrayOpExpr`,
`RelabelType`, `CoerceViaIO`, `BoolExpr`, `NullTest`, `CaseExpr`, `CaseTestExpr`, `ArrayExpr`, `SubscriptingRef`, `Aggref`. Every node has a type OID, typmod, collation
and, where applicable, an input collation.

`Scope.Resolve(expr) (Node, reason)`, `Scope.ResolveQual(expr) ([]Node, reason)` (the implicitly ANDed list, empty when always true) and `Scope.ResolveAggregate(call)`:

- **Columns** map by *binding coordinate* to (relation, attribute number); `ColumnRef.Name` is never used, since aliases rename it. Type, typmod and collation come from the catalog column.
- **Built-in types, functions, operators and casts** come from `syscat.tsv`, rows of a PostgreSQL 18.3 catalog written by `gen-syscat.sh`: goopg's own catalog lacks some of them. User objects
  come from goopg's catalog.
- **Operators and functions** resolve with PostgreSQL's rules: exact match, unknown-literal rule, then preferred-type/implicit-cast candidate selection.
  Inserted coercions become explicit IR nodes, as `make_op`/`coerce_type` would insert them.
- **Collations** are assigned bottom-up as in `assign_collations_walker`.
- **Special forms** (LIKE, BETWEEN, IN, EXTRACT, COALESCE, IS TRUE, AT TIME ZONE …) are mapped to what the PostgreSQL parser produces for them. A form whose upstream node type is not in the deparser's list
  (`CoalesceExpr`, `MinMaxExpr`, `BooleanTest`, `CoerceViaIO`, `ArrayCoerceExpr`, `NullIfExpr`, `RowExpr`, `SubLink` …) resolves but is not shippable.
- **Simplification** comes first, as in `eval_const_expressions`: fold immutable calls and strict calls on NULL, bind parameters of a custom plan as literals (a generic plan ships `$1::type`), inline simple SQL functions, `COLLATE` becomes `RelabelType`. Shippability is tested on the result.
- **Constants** hold the text of the type's output function. goopg's evaluator computes them only through the functions, casts and operators listed in `foldable.tsv`, whose results a test compared
  with PostgreSQL's (`testdata/consteval.*`); goopg prints some values differently (`sqrt(2::float8)`, `exp(numeric)`). Any other constant call leaves the condition local. So do literals of
  types without a checked output form (`money`, `reg*`, multidimensional arrays).
- An ambiguous or unknown case returns a reason → evaluated locally.

Expressions must be resolved before the planner narrows or reorders columns (the sort below a presorted aggregate renumbers them); otherwise `Rel.Offset` and `Rel.Columns` must describe the change.

A wrong resolution could change results, so each mapping is tested by comparing goopg's `Remote SQL` with the oracle's over a generated corpus of expressions (09 §3).

Three things PostgreSQL's planner does before `postgres_fdw` sees a condition are the caller's: `order_qual_clauses`, removing duplicates, and rewriting equalities through equivalence classes (`a = a` becomes
`a IS NOT NULL`; `c_collated = default_collated` gets a relabeled member and then stays local). Without them the remote text differs, not the result.

The lexer builds operators as scan.l does, and one without a parser opcode becomes `parser.FuncCall{Operator}` by name. The planner resolves it through `optimizer.ResolveOperator`,
which `rexpr/operator.go` sets: `parse_oper.c`'s rules over the built-in and user-defined operators on `search_path`. The result is a call of the operator's function
(`optimizer.FuncCall.Op`), so clauses, costs and execution go the way of function calls; `oprrest` picks the estimator of a built-in operator. A symbol with an opcode takes this path only
if the database has a user-defined operator of that name, so built-in operators keep their plans and speed (`instructions:u` of scans and of short statements is unchanged).
Operators belong to a database, like the other rows of its catalogs.

Stored expressions are SQL text in goopg, not node trees with OIDs. Views, CHECK constraints, defaults, generated columns, keys of indexes and partitions, statistics, domain constraints, policies and trigger conditions are therefore planned when they are
created and every user-defined operator in them is stored with its OID in the place of the schema, `OPERATOR("\x01<oid>".op)` (`executor/operator_bind.go`), so that it follows ALTER OPERATOR ... SET SCHEMA and ALTER SCHEMA ... RENAME, and DROP OPERATOR finds what depends on it; `pg_get_viewdef` and the like leave out the schema when `search_path` finds the
operator. Where an operator's own precedence makes that text parse differently, the statement is refused with a hint to add parentheses.

Differences from PostgreSQL: `ORDER BY ... USING` accepts only the built-in ordering operators and refuses one from a user-defined operator class; built-in operators without an opcode (`@@`, `~~` by symbol)
stay unsupported; a name that built-in operators have too is always printed with its schema; `op ANY (SELECT ...)` works for operators with an opcode only; `BEGIN ATOMIC` bodies are resolved when they run.
The replies are recorded from PostgreSQL in `internal/postmaster/testdata/user_operators.txt`.

## 3. Shippability

- `foreign_expr_walker` (:310) with the collation state machine, ported arm by arm.
- `contain_mutable_functions` over the IR using `provolatile`, including functions behind operators and I/O conversions.
- `is_shippable` (:162): built-in (OID < `FirstGenbkiObjectId`), else member of an extension listed in the server's `extensions` option; needs the membership registry of 01 §4 (`ServerInfo.ExtensionOf`).
  No cache is needed: the lookup is a map access.
- `is_foreign_param`, `is_foreign_pathkey` as upstream.

goopg may contain functions with a built-in OID but different semantics from PostgreSQL; that is a goopg bug to fix, not a reason to decline shipping. (A *constant* is different: what goopg computes
is sent, see §2.)

## 4. Deparser

One Go function per C function in `deparse.c:1155-4205`, same names, same output byte for byte: `deparseSelectStmtForRel`, `deparseFromExprForRel`, `deparseTargetList`, `deparseColumnRef`,
`deparseLockingClause`, `deparseInsertSql`/`rebuildInsertSql`, `deparse[Direct]UpdateSql`, `deparse[Direct]DeleteSql`, `deparseReturningList`, `deparseAnalyze*Sql`, `deparseTruncateSql`,
`appendOrderByClause`, `appendLimitClause`, `deparseSortGroupClause`, `deparseAggref`, `printRemoteParam`, `printRemotePlaceholder` …

- Names: `schema_name`, `table_name`, `column_name` options, `quote_identifier` (shared `sqlkeywords`).
- Table aliases `rN` and sub-query aliases `sN`/`cN` use the relation's range-table index (`RTID`), as PostgreSQL does.
- Types through `format_type_extended` with `FORMAT_TYPE_FORCE_QUALIFY` for non-built-in ones.
- Constants through type output with transmission modes and `deparseStringLiteral` (`E''` when backslashes occur).
- Placeholders in remote EXPLAIN: `((SELECT null::type)::type)`.

The input is `RelInfo`, plain data modelled on `PgFdwRelationInfo` and `RelOptInfo`, for base, join and upper relations. The expected SQL of the tests is captured from the original `postgres_fdw` by
`testdata/capture.sh`.

`formatExprQual` in the EXPLAIN code is display-only and is not reused.
