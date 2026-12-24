# 05 — Planner integration

- Status: accepted
- Date: 2026-12-22

Oracle: `CONTRIB/postgres_fdw.c`, `postgres/src/include/foreign/fdwapi.h`,
`postgres/doc/src/sgml/fdwhandler.sgml`, `allpaths.c`, `joinpath.c`, `planner.c`, `createplan.c`.
Current state: [appendix a3](appendix/a3-current-planner-executor.md).

## 1. Interface

`internal/optimizer/fdwapi.go`:

```go
type FdwPlanRoutine interface {
    GetForeignRelSize(*FdwRelContext) error
    GetForeignPaths(*FdwRelContext) error
    GetForeignPlan(*FdwRelContext, *Path) (*ForeignPlan, error)
}
type FdwSession interface { // implemented by *executor.Context
    FdwSetting(name string) (string, bool)
    FdwUserOID(checkAsUser string, set bool) uint32
}
```

A callback joins the interface together with its caller: join and upper paths in P9 and P10, the modification callbacks in P8.
One object implements this interface and `FdwExecRoutine` (06 §1) and is registered in `internal/fdw` under the library and symbol of the handler function.

`FdwRelContext` is `PlannerInfo` and `RelOptInfo` as far as a base relation needs them: the restriction list before the leaf's columns are narrowed, the needed attributes, query pathkeys with the
relation's column offset, the range-table index, row mark, user, `relpages`/`reltuples`, and `FdwEnv` (catalog, settings, session). `ForeignPlan` returns the quals that stay local, expressions the
wrapper evaluates at run time (`FdwExprs`, rewritten by later passes like any other expression) and private data. The local quals are a leaf-local `Filter` node above the
scan, not a field of it, so every pass that knows filters works unchanged. For `use_remote_estimate` the wrapper asserts `FdwEnv.Session` to `*executor.Context` and uses its connection cache.
In a join search it also has `ParamInfos` (the clauses other relations supply values for, grouped as `ParamPathInfo`), `MergeKeys` and `NewParamPath`; `ForeignPlan.LocalJoinQuals` are the
clauses of such a path that stay local. goopg can plan a relation more than once in a statement, so `FdwEnv.Memo` keeps the answers of remote EXPLAINs until its end.

The needed attributes are computed from the statement as written (`foreignNeed`), since goopg has no `attr_needed`: references outside WHERE and ON, and conjuncts that are not restrictions of the relation. Where it cannot tell it asks for
all columns: parenthesised joins, NATURAL joins, column alias lists, locking clauses, and sources of UPDATE, DELETE and MERGE.

It travels with the catalog wrapper / `planState`, not in `PlannerSettings`: about 20 executor sites (PL/pgSQL, CTAS,
matviews, CALL, FK checks) call `optimizer.Plan(stmt, cat)` with default settings, and `PlannerSettings` is compared
with `==`. It has two modes:

- *full* — remote access allowed; requires a started transaction and live callbacks;
- *schema-only* — for Parse, Describe and view validation: no FDW callback that could connect is run, no handler
  is required, and the result is used for its row type only. The plan that Execute runs is made in full mode.

The extended protocol and standalone COPY plan before they have an execution context. The planner then answers `ErrFdwSessionRequired` for a statement that reads a foreign table, and the caller plans again once the context exists.
Statements without foreign tables are planned once, where they always were.

`ForeignScan`, `ForeignModify` and `PathForeign` are new; `RelOptInfo` and `Path` gain
`Foreign` fields that play the role of `fdw_private`, `serverid`, `userid`, `fdwroutine`.

## 2. Leaves

At the `SeqScan` construction sites of `planScanRangeVar` (plain, inheritance parent and child,
partition leaves) a foreign table produces a `ForeignScan` leaf. Every one of the 64 type switches on `*SeqScan` is
reviewed; the list in a3 §2.1 must handle the node explicitly. A guard test (`TestSeqScanUsersKnowForeignScan`) finds every switch and assertion on `*SeqScan`
without one on `*ForeignScan`; the exceptions are listed there with a reason.

A foreign scan is never parallel-safe (upstream sets no `IsForeignScanParallelSafe`), including inside goroutine-built hash tables: connections are not shareable.

`scanIdentityOf` must recognise the leaf, otherwise single-table queries skip path generation.

**Finalize pass.** The FDW callbacks normally run inside the join search, but the search declines FULL, LATERAL, nested-outer and
over-limit chains and then returns the tree as it was; leaves wrapped for `ctid`/`tableoid` and the `FromScans` of `UPDATE ... FROM` and MERGE
sources never enter it. After planning, a pass walks every finished plan, DML included, and for each foreign leaf that has not been planned
absorbs its leaf filter and runs RelSize, Paths and Plan with the cheapest path. Executing an unplanned `ForeignScan` is an internal error. The
FULL collapse of §4 runs after this pass, so its inputs always have relation info.

`ctid` is column N+1 of the `ForeignScan` layout (N = number of table columns), present only when requested; the wrapping `Project` above the
leaf used for local tables is not used.

## 3. Base relations

`GetForeignRelSize` runs in `buildInitialRels`; `GetForeignPaths` next to `addBaseRelIndexPaths`.

- Clauses are simplified before classification, as upstream deparses after `eval_const_expressions`: immutable calls folded (`upper('foo')` → `'FOO'`), equivalence-derived
  constants included (`f1.id=f2.id AND f1.id=7` ships `id = 7` to both). See 07 §2.
- Restriction clauses are the conjuncts of the leaf-local `Filter`; `classifyConditions` splits them
  into remote and local (07). Remote ones are removed from the local filter; EXPLAIN shows the rest as `Filter:`.
- Fetched attributes: output columns ∪ columns of local quals ∪ join/parameter clauses, plus `ctid` when needed.
- Sizes: with local statistics as for ordinary tables, but never from the heap fork; `reltuples < 0` uses the 10-page rule.
  With `use_remote_estimate` the rows, width and costs come from remote `EXPLAIN`.
- Costs: port of `estimate_path_cost_size` (:3111) with constants 100.0 / 0.2 / 1.2.
- Paths: unsorted, plus `add_paths_with_pathkeys_for_rel` for query pathkeys and, with remote estimates, for useful merge orders.
  Sort keys must have shippable, foreign-collation-safe expressions and *shippable* operator families — built-in or in a listed extension (`is_foreign_pathkey`).
- Parameterised paths only with `use_remote_estimate`, as upstream. They are executed by the existing
  `Join{NestedLoop, Lateral}` contract, since `nliInner` accepts index scans only (`createNestLoopForeignPlan`). There is no Memoize above them,
  and none is built for a relation whose own restrictions contain a subquery.
- A view is pulled up like a derived table (`viewAsDerivedItem`), its tables being read as the view's owner, so that conditions on it reach the server, the partitions and
  the indexes. Views with `security_barrier`, a subquery or grouping, or below an outer join stay apart, planned by themselves.

Rows and layout: base and join `ForeignScan`s return goopg's **full-width binding layout** with
unfetched columns NULL. Nothing above a pushed join has to be rewritten.
A column the FDW did not fetch must never be referenced above it; a debug assertion in tests checks this.

A row of NULLs and a null-extended side of a pushed outer join are different for whole-row references. The remote query carries upstream's
`CASE WHEN (rN.*)::text IS NOT NULL THEN ROW(...) END` (`deparse.c:2706`, `:2747`) and the scan sets a per-relation null-extended flag from it. `tableoid` is the local OID and
is never shipped; other system columns read as 0 / their upstream dummies; only `ctid` is fetched.

## 4. Joins

`GetForeignJoinPaths` is called at the end of `makeJoinRel` and for partitionwise children, once per joinrel.
`foreign_join_ok` (:5804) is ported in full: clause classification into join and other
clauses, INNER/LEFT/RIGHT/FULL/SEMI, sub-select wrapping via `make_*rel_subquery`, `hidden_subquery_rels`, PlaceHolderVar
restrictions (goopg analogue: non-column expressions evaluated below an outer join).

goopg's search declines chains with FULL joins, outer joins nested in a nullable side, LATERAL, or more than 16 relations.
For the first two a **syntactic pass** runs after planning: bottom-up over `Join` nodes whose two inputs are pushable foreign relations
of the same server, it builds the joinrel info from the node's own type and clauses and calls the same `foreign_join_ok` and costing;
the cheaper alternative is kept. LATERAL is not pushed (upstream does not push it either).

As built (`internal/optimizer/foreignjointree.go`): the pass runs right after the search, while the relations of the FROM list still have the coordinates in which they
were written. It also takes subqueries and views apart that only select columns of foreign tables, and makes new contexts from those of their planned scans. If a
FROM list has such a subquery under an outer join, the pass is tried before the search, because the search would take the subquery for a relation of its own; the
result is used only if the server can compute the whole FROM list. Views with `security_barrier`, subqueries with row marks, conditions on an outer query's row and,
under an outer join, queries that may read a subquery's row as a value are not pushed. The merged column of `FULL JOIN ... USING` is computed above the scan.

Core's precondition (`set_foreign_rel_properties`, `relnode.c:588-619`) is same server OID and same effective `checkAsUser` — the *user*, not the mapping: two users
sharing a PUBLIC mapping are not joined remotely. If the match relied on "no checkAsUser = current user", the plan depends on the role (§7).

As built (`internal/optimizer/foreignjoin.go`, `internal/contrib/postgresfdw/join.go`):

- A joined scan is a `ForeignScan` with `Rels` set and a synthetic table that describes its output. The output has every column of the inputs, in the order of
  the search's coordinates; columns that nobody reads above are NULL. `RelColumn` leads back to the base column.
- A relation has two numbers: `RTID` (goopg's own) and `RTIndex`, PostgreSQL's range table index with entries for joins and subqueries
  (`foreignrtable.go`). The remote aliases `rN` and subquery aliases use the second, so that the SQL is upstream's.
- `foreignJoinNeed` is the reltarget: what the statement reads, less the conditions that the join checked. A condition is recognised by its position,
  or by the positions of all column references in it.
- For a whole-row reference to the nullable side the scan also fetches upstream's `CASE WHEN (rN.*)::text IS NOT NULL` value, and marks
  the columns as null-extended if it is NULL.
- Conditions that WHERE puts above an outer join are taken along (`tookPushed`); the filter for them is then not built.
- `foreignclause.go` corrects three errors of the join search, for statements with foreign tables only so that other plans stay as they are:
  a condition of an outer join on its preserved side could be applied at a later join, conditions of an inner join were checked again
  at the outer join above it, and `a RIGHT JOIN b` at the head of a chain got relids with the sides exchanged. The first and the last
  give wrong results for local tables too.
- Partitions (`partitionedforeign.go`): the scan of a foreign member keeps the columns of its own table, so a join of two members on one server is a relation of
  its own (`joinForeignMembers`), with the clauses moved to those columns. Its paths are paths of the child join that translate the rows
  (`PathAppendMember`), and it is the input of the next join level. What is computed above such a join is not null for a missing row: if the statement reads
  the `tableoid` of a nullable side, the join is done here.

In a statement with a locking clause a foreign join carries copies of its relations' rows and a local plan of the same join (06 §7). The latter is `GetExistingLocalJoinPath`: the first
local path without parameters (`localJoinPath`, `epqplan.go`); without one the join is not pushed down. The same holds below an UPDATE or DELETE. Locking is handled remotely (§6).

`constantClasses` treats an equivalence class with a constant as `generate_base_implied_equalities_const` does: every member is compared with the
constant and the join clause goes away. A column of an outer query is such a constant.

## 5. Upper relations

Port of `postgresGetForeignUpperPaths` for the stages `GROUP_AGG`, `ORDERED`, `FINAL`. goopg plans these stages on finished nodes,
so the pass finds the input's relation below them (`foreignInputOf`).

- GROUP_AGG: `foreign_grouping_ok` (:6513); no local conditions below; HAVING split into remote and local; grouping sets are refused.
- ORDERED: `add_foreign_ordered_paths` (:6902).
- FINAL: `add_foreign_final_paths` (:7040). LIMIT/OFFSET must be shippable; never with `WITH TIES`, nor with set-returning functions in the target list; not when a local condition remains.

As built (`foreignupper.go`): not one hook per stage while goopg stacks the nodes, but one pass (`pushForeignUpper`) over the finished
stack `Project / Limit / Sort / HAVING Filter / Aggregate`. By then the names are resolved, the aggregate's columns are final and
`electOrderedGrouping` has run, so nothing has to be frozen or re-pointed. The pass offers these paths, in upstream's order and through `addPath`:
the local plan, the foreign grouping with a local Sort and LIMIT, and the foreign grouping with ORDER BY and LIMIT.
`FdwUpperRoutine` has `GetForeignGroupingPaths` and `GetForeignFinalPath` for that; the final target list goes to the server where it can, as upstream's does.
Below DISTINCT, window functions and set-returning functions only the `Aggregate` is replaced, by a scan with the same columns
(`pushForeignGroupingBelow`). A Sort is added where the node above relied on the order that the local grouping had.

The value of an aggregate must have the type that goopg gives it; else the grouping stays here.

DISTINCT, window functions and set operations are not pushed by upstream 18 and stay local; the sort a DISTINCT needs is pushed.

## 6. Row locks

Foreign relations are excluded from the local lock set. As in `deparseLockingClause` (:1479), the remote query gets
`FOR UPDATE`/`FOR SHARE` when the relation is the target of UPDATE/DELETE or has a row mark: KEY SHARE and SHARE → `FOR SHARE`, NO KEY UPDATE and UPDATE → `FOR UPDATE`; NOWAIT and SKIP LOCKED are not transmitted; in pushed joins `OF rN`.
As in `transformLockingClause`, a clause covers the relations inside a subquery or view it names; `lockScope` in the planner state carries it down, so that the wrapper knows the lock (`ForeignScan.RowMark`) when it plans.
If one foreign scan answers the whole query there is no `LockRows` node (`foreignScanIsAll`, for a wrapper with `FdwUpperRoutine`); otherwise the node remains and passes foreign rows through.

## 7. Plan caching

DDL on servers, mappings, wrappers or foreign-table options invalidates cached plans through `OnCommitDDL`.
The plan cache is shared between sessions and its key has no role. So plans with a foreign scan are not cached at all: which of them depend on the role or on a remote estimate is known to the wrapper only (upstream marks role dependence with `PlannedStmt.dependsOnRole`).
A statement with parameters is therefore planned for their values each time, like a custom plan: the values are constants in the remote query, a NULL and `plan_cache_mode = force_generic_plan` excepted.
There is no switch to a generic plan after five executions.
Within one statement a plan can run more than once (subplans, PL/pgSQL loops); `FdwPrivate` is immutable after planning.

## 8. Acceptance

For each supported construct `EXPLAIN (VERBOSE, COSTS OFF)` equals the oracle's on the same tables and statistics, including `Remote SQL`, except the EPQ subtrees that the README names.
TPC-H / TPC-DS plans do not change: queries without foreign tables take no new branch other than a nil check.
