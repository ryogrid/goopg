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

`internal/contrib/postgresfdw/rexpr`: `Var{rel, attno, type, typmod, collation}`, `Const`, `Param`, `FuncExpr`, `OpExpr`, `DistinctExpr`, `ScalarArrayOpExpr`,
`RelabelType`, `CoerceViaIO`, `BoolExpr`, `NullTest`, `CaseExpr`, `CaseTestExpr`, `ArrayExpr`, `SubscriptingRef`, `Aggref`. Every node has a type OID, typmod, collation
and, where applicable, an input collation.

`Resolve(expr, scope) (Node, bool)`:

- **Columns** map by *binding coordinate* to (relation, attribute number); `ColumnRef.Name` is never used, since aliases rename it. Type, typmod and collation come from the catalog column.
- **Operators and functions** resolve through goopg's catalog with PostgreSQL's rules: exact match, unknown-literal rule, then preferred-type/implicit-cast candidate selection.
  Inserted coercions become explicit IR nodes, as `make_op`/`coerce_type` would insert them.
- **Collations** are assigned bottom-up as in `assign_collations_walker`.
- **Special forms** (LIKE, BETWEEN, IN, EXTRACT, COALESCE, IS TRUE, AT TIME ZONE …) are mapped to what the PostgreSQL parser produces for them. A form whose upstream node type is not in the deparser's list
  (`CoalesceExpr`, `MinMaxExpr`, `BooleanTest`, `CoerceViaIO`, `ArrayCoerceExpr`, `NullIfExpr`, `RowExpr`, `SubLink` …) resolves but is not shippable.
- **Simplification** comes first, as in `eval_const_expressions`: fold immutable calls and strict calls on NULL, bind parameters of a custom plan as literals (a generic plan ships `$1::type`), inline simple SQL functions, `COLLATE` becomes `RelabelType`. Shippability is tested on the result.
- An ambiguous or unknown case returns `false` → evaluated locally.

A wrong resolution could change results, so each mapping is tested by comparing goopg's `Remote SQL` with the oracle's over a generated corpus of expressions (09 §3).

User-defined operators do not parse in goopg at all. The parser gets a generic operator token path (`Op`, `OPERATOR(schema.op)`, `USING`) with resolution against `pg_operator`,
as its own task: upstream's regression file depends on it, `postgres_fdw` itself does not.

## 3. Shippability

- `foreign_expr_walker` (:310) with the collation state machine, ported arm by arm.
- `contain_mutable_functions` over the IR using `provolatile`, including functions behind operators and I/O conversions.
- `is_shippable` (:162): built-in (OID < `FirstGenbkiObjectId`), else member of an extension listed in the server's `extensions` option; needs the membership registry of 01 §4. Cached per server, dropped
  when the server changes.
- `is_foreign_param`, `is_foreign_pathkey` as upstream.

goopg may contain functions with a built-in OID but different semantics from PostgreSQL; that is a goopg bug to fix, not a reason to decline shipping.

## 4. Deparser

One Go function per C function in `deparse.c:1155-4205`, same names, same output byte for byte: `deparseSelectStmtForRel`, `deparseFromExprForRel`, `deparseTargetList`, `deparseColumnRef`,
`deparseLockingClause`, `deparseInsertSql`/`rebuildInsertSql`, `deparse[Direct]UpdateSql`, `deparse[Direct]DeleteSql`, `deparseReturningList`, `deparseAnalyze*Sql`, `deparseTruncateSql`,
`appendOrderByClause`, `appendLimitClause`, `deparseSortGroupClause`, `deparseAggref`, `printRemoteParam`, `printRemotePlaceholder` …

- Names: `schema_name`, `table_name`, `column_name` options, `quote_identifier` (shared `sqlkeywords`).
- Table aliases `rN` and sub-query aliases `sN`/`cN` use the relation's range-table index (`RTID`), as PostgreSQL does.
- Types through `format_type_extended` with `FORMAT_TYPE_FORCE_QUALIFY` for non-built-in ones.
- Constants through type output with transmission modes and `deparseStringLiteral` (`E''` when backslashes occur).
- Placeholders in remote EXPLAIN: `((SELECT null::type)::type)`.

`formatExprQual` in the EXPLAIN code is display-only and is not reused.
