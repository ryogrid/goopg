# goopg planner/executor map for an FDW framework + postgres_fdw

Read-only research at HEAD 63f27f2eb. Everything below comes from reading code; **nothing was executed**, so
statements about current behaviour ("silently writes the local heap") are inferred from the code path.
Paths are relative to `<repo>`. `opt/` = `internal/optimizer/`, `exe/` = `internal/executor/`,
`pm/` = `internal/postmaster/`, `cat` = `internal/catalog/catalog.go`. "NEW" marks something that must be added.

---------------------------------------------------------------------------------------------------------------
## 0. What already exists for foreign objects

| Piece | Where | State |
|---|---|---|
| CREATE FDW / SERVER / USER MAPPING / FOREIGN TABLE, ALTER … OPTIONS, DROP | `internal/parser/ddl.go` 478-600, 2385, 6298, 9494, 9854, 10045; `exe/operators_ddl.go` 25960-26100, 5689-5773, 13436-13505 | done |
| pg_foreign_* heap rows | `exe/sys_pg_foreign.go`, reload `internal/initdb/catalog_heap_reload.go:4034` | done |
| Validator dispatch | `exe/fdw_validator.go`, `resolveFDWValidatorFunc` `exe/operators_ddl.go:3443` | only builtin `postgresql_fdw_validator` |
| Handler | `resolveFDWHandlerFunc` `exe/operators_ddl.go:3426` | only CREATE FUNCTION routines; no Go handler registry |
| Catalog structs | `cat` :20456 ForeignDataWrapper, :21388 ForeignServer, :23785 UserMapping, `Table.ForeignServerName` :860, `.ForeignOptions` :864, `Column.FDWOptions` :560 | done |
| SELECT on handler-less FDW → 55000 | `opt/planner.go:5221` / `:5769` | done; with a handler the table is planned as an ordinary heap SeqScan |
| Command tag, SQLSTATE HV0xx | `exe/cmdtag_table.go:175`, `internal/utils/errcodes/codes.go:343-` | done |
| `enable_async_append`, `enable_partitionwise_aggregate` | `internal/utils/misc/defaults.go:1453,1458` | declared, **no reader** outside `misc` |

Gaps found on the way:
1. **`CREATE FOREIGN TABLE … PARTITION OF` loses the server.** The parser fills `PartitionOf` and `ForeignServer`
   (`parser/ddl.go:2393-2416`, `:3813`), but `execCreateTable` returns into `execCreatePartitionChild`
   (`exe/operators_ddl.go:4067`, body 7308-) and that function never reads `ForeignServer`/`ForeignOptions`;
   it also calls `touchHeapMainForkFile`. Result: an ordinary heap partition.
2. **INSERT/UPDATE/DELETE/MERGE/COPY/TRUNCATE/ANALYZE have no foreign check at all** (the only check is in
   `planScanRangeVar`), so today they act on the table's local heap relfilenode.
3. `IMPORT FOREIGN SCHEMA`: only the keyword token exists; no grammar rule, AST node or executor.
4. `LookupUserMapping(user, server, dbOid)` (`cat:23844`) is an exact key lookup; PG's PUBLIC fallback
   (`GetUserMapping`) must be added. A server/mapping is referenced by NAME, not OID.
5. `parseCreateForeignTableTail` skips unknown trailing tokens to EOF instead of raising an error.
6. `CREATE EXTENSION` is a Go table (`knownExtensions`, `exe/operators_ddl.go:426`; members
   `exe/sys_pg_extension_members.go:38`), it does not run scripts. postgres_fdw needs: an entry, the C-function
   rows, *and* an FDW row with handler+validator (not supported by the member mechanism). `ALTER EXTENSION … ADD/DROP` as in
   the 1.0→1.1→1.2 scripts is not needed if the default version (1.2) is installed directly.

---------------------------------------------------------------------------------------------------------------
## 1. Planner

### 1.1 Shape of the pipeline
There is **no Query tree**. goopg plans straight from the parser AST: `planSelectWithSettings`
(`opt/planner.go:1323-3108`) resolves names/types with `resolveExpr` (:19883) while building logical *plan nodes*;
a PG-shaped search (RelOptInfo/Path/add_path) then runs over the leaf nodes; upper stages run afterwards over
finished nodes.

| PG step | goopg | line |
|---|---|---|
| FROM → RTEs | `planFromClause` / `planScanRangeVar` | planner.go:4217 / :5130 |
| quals | `resolveExpr` → `foldQualConstants` → `Filter` over the join tree | in planSelectWithSettings |
| pull-up sublinks | `ctx.jtPullup` | before tryJoinSearch |
| query_planner | `tryJoinSearch` → `tryPGShapedJoinSearch` | joinsearchseam.go:206 / :220 |
| make_one_rel | `planJoinlistSearch` → `searchOneProblem` | relfromjoinlist.go:249 / :601 |
| standard_join_search | `joinSearch`, `makeJoinRel` | joinsearchlevel.go:308 / :571 |
| create_plan | `createPlanNodeUnpriced` | createplan.go:54 |
| create_grouping_paths | `createGroupingPaths` | groupingpaths.go:50, called planner.go:2362 |
| window | `buildWindowStage` | planner.go:2478; windowsetoppaths.go:107 |
| ordered | `electOrderedGrouping` / `createOrderedPaths` | planner.go:2593 / :2598; upperordered.go:73 |
| limit | plain `&Limit{}` wrap, **no UPPERREL_FINAL paths** | planner.go:2714 (deferred: :3096) |
| target list | `&Project{}`, **above** Sort and Limit | planner.go:2797 |
| distinct | `createDistinctPaths` | planner.go:3077; distinctpaths.go:54 |
| rowmarks | `resolveLockedRels`, `wireRowMarkCtidColumns` | planner.go:3174, :3304 |

### 1.2 RelOptInfo / Path
`opt/path.go`: `RelSet uint32`; `Cost`:39; `PathKind`:46-172; `Path`:177; `RelOptInfo`:604 (Relids, Rows, Width,
NeededCols, OutputCols, Pathlist, PartialPathlist, ConsiderParallel, Cheapest*; embedded rangeTblEntry with
baseLeaf, baseOffset, memberRels, publishedMembers); `newPrebuiltPath`:1069; `addPath`:1313; `comparePaths`:1213.
There is no fdwroutine/serverid/userid/fdw_private field.

NEW: `PathForeign`; `Path.Foreign *ForeignPathInfo` (fdw_private, fdw_outerpath); `RelOptInfo.Foreign *ForeignRelInfo`
(server, checkAsUser/user mapping, routine, fpinfo).

### 1.3 Base rel sizing
`estimateBaseRelInfo` (cardinality.go:1191) + `applyRelSizeFallback` (relsize.go:66) → `baseRelInfo`;
`buildInitialRels` (joinsearch.go:441) turns each into a level-1 RelOptInfo carrying a `PathPrebuilt` costed as a seqscan.
- clause selectivity: `clauseSelectivity(expr, child Node)` (selectivity.go:32); it takes the *child node* to find stats, so
  `columnStatsForChild` (:1386) must understand ForeignScan. `applyLocalFilterSelectivity` cardinality.go:1332.
- widths: `typeWidth` relsize.go:171, `tupleWidth` :269. No per-attribute `attr_widths`.
- relpages/reltuples: `liveRelSize` relsize.go:575 / `relSizeFallbackRows` :24 look at the **heap fork**; a foreign
  rel must bypass them (PG: reltuples<0 → 10 pages, width-derived).
- attr_needed: only a **name-based** set: `NeededCols`/`OutputCols`, consumed by `neededColumnsOfRel(rel, tbl)`
  (pathindexonly.go:145). It is conservative and does not tell local-qual-only columns from output columns. For the remote
  target list recompute from: OutputCols ∪ columns used by local quals ∪ join/param clauses.

### 1.4 Qual lists
- Split: `partitionConjunctsForJoinPlanningScoped`, called joinsearchseam.go:895 → `searchConjuncts` (join clauses) and
  `locals.byBinding[i]` (= baserestrictinfo).
- Locals are translated to leaf-local coordinates (`localizeExprToLeaf`) and **attached as a `Filter{LeafLocal:true}`
  over the leaf** (:959, :1036, :1079, :1157, :1175). So at base-path time the restriction list is
  `splitConjuncts(filter.Predicate)` on `rel.baseLeaf`, not a RestrictInfo slice.
- Join clauses: `restrictInfo` (joinrestrict.go:41): clause in binding coordinates, relids, left/rightKey, isEquijoin,
  ecID, ojHeld, pushedDown, normSelec. `buildJoinRelRestrictList` gives the per-joinrel list.
- ECs: `inferTransitiveEqualities`, `orientECJoinClauses`; `restrictInfoList.ecMembers` (:208). There are no
  EquivalenceClass objects with opfamilies; `ecID` + members is the closest thing.
- Special joins: `SpecialJoinInfo`, `s.joinInfoList`; join type per direction `jointypeForDirection` joinpaths.go:238.
- Not searched, hence no join pushdown (comment and declines at joinsearchseam.go:66-110): **a chain containing a FULL JOIN
  falls back to the syntactic shape** (`splitOuterSpine` still peels some links above it); an outer link nested in another outer link's
  nullable side, e.g. `(a LEFT JOIN b) RIGHT JOIN c`; LATERAL; more rels than the search limit (16).
  postgres_fdw pushes FULL and nested outer joins, and its regress file covers them (34 lines mention FULL). Either the
  search learns these shapes, or a separate post-pass collapses a syntactic `Join` of two foreign inputs.

### 1.5 Coordinates (the setrefs analog)
Three spaces, always as `ColumnRef.Index`:
1. *leaf-local* 0..ncols-1;
2. *binding coordinates*: concatenation of the full-width columns of all FROM items (`rangeBinding.offset`; `rel.baseOffset`);
3. *node output*: `outputLayout` maps output position → binding coordinate; `translateToLayout`, `outerParamKey`
   (createplannl.go:187), `createPlanAtSearchRootRange` (createplanroot.go:108) convert at build time.

There is no varno. `ColumnRef.SourceTableIdx` is a FROM-item id, not reliable as a rel identity after pull-up. The deparser
should map **binding coordinate → (level-1 rel, attnum)** by `[baseOffset, baseOffset+NCols)`; attnum = index into
`SeqScan.Table.Columns`. **Never use `ColumnRef.Name`**: column aliases rename the binding's table clone (:~5255).
Dropped columns: check `Column.Dropped` (`cat:502`).

### 1.6 Expression representation
Exhaustive list (walker `exprChildSlots`, exprwalk.go:109): ArraySubqueryExpr, BinaryOp, BooleanConst, CTIDExpr, CaseExpr,
CastExpr, CollateExpr, ColumnRef, ExecParamRef, ExistsExpr, ExtractExpr, FuncCall, InExpr, IntegerConst, IntervalLit,
IsBoolExpr, IsDistinctFromExpr, IsNullExpr, LikeEscapePattern, MergeActionExpr, MergeWholeRowRef, MultiAssignSubqElem,
MultiAssignSubqRow, NullConst, NumericConst, OuterColumnRef, ParamRef, RowExpr, StringConst, SubqueryExpr, TableOidExpr,
TypedStringLit, UnaryOp. Aggregates are `AggregateCall` structs (plan.go:1709), windows `WindowFunc` (:2036) – not Exprs.
Rewriting helpers: `walkExprRefs`:322, `cloneExprRefs`:412, `exprIdentityKey`:498; exported in walk_export.go.

**Are quals at base-rel path time deparse-ready? Partly.**
| Property | State |
|---|---|
| column identity and column type | resolved |
| operator | `parser.OpCode` enum only. No OID, no schema. Array/bit/money/time/range operators become `FuncCall`s with synthetic names |
| function | name + args; no funcid, no schema |
| types | `catalog.Type{Name,Args,IsArray}` – a **name**, no OID/typmod |
| literals | untyped `StringConst`; implicit casts mostly **not** inserted |
| `$n` ParamRef | no type |
| collation | only explicit `CollateExpr`; no inputcollid/varcollid |
| user-defined operators | **rejected by the parser** (`binOp`, parser/support.go: "unsupported operator"); `OPERATOR(s.op)` drops the schema |

A resolution pass can recover most of it: `exprType` (planner.go:17912) and stricter `ExprResultType`
(expr_result_type.go) + `catalog.LookupOperatorForNode(name,l,r)` / `LookupProcForNode`
(`internal/catalog/pg_node_oid_lookup.go:44`). When either cannot resolve → treat as *not shippable* (safe: stays local).

---------------------------------------------------------------------------------------------------------------
## 2. Where each planning hook attaches

| PG hook | Attach point | Notes |
|---|---|---|
| GetFdwRoutine | planner.go:5221 | replace the no-handler check by "resolve routine"; registry lookup by handler proc name/OID |
| RTE → leaf | four `SeqScan` construction sites: :5559 plain, :5394 single leaf, :5463 partition leaves, :5519/:5534 inheritance parent/children | build `ForeignScan` when the table is foreign. UPDATE/DELETE targets build their own SeqScan at :16511, :16533, :16694, :16720 |
| GetForeignRelSize | `buildInitialRels` joinsearch.go:441, right after the level-1 rel exists (sets Rows/Width before joins are sized) | |
| GetForeignPaths | relfromjoinlist.go between :775 `addBaseRelIndexPaths` and :789 `narrowBaseRelCostWidths` | ordered paths use `s.queryPathkeys`; parameterised paths see 2.2 |
| one-table queries | `planJoinlistSearch` relfromjoinlist.go:281 re-searches a single rel only if `scanLeafFor` recognises it → teach `scanIdentityOf` (createplanindex.go:256) | **without this a single-table query never gets GetForeignPaths** |
| GetForeignJoinPaths | `makeJoinRel` joinsearchlevel.go:717, before/after `tryPartitionwiseJoin` :722 | joinrel, rel1, rel2, clauses, sjinfo in scope. `makeJoinRel` runs once per pair, so keep PG's "fdw_private already set → return". GEQO reaches the same function. Partitionwise children call `builder.addPaths` directly (partitionwisejoin.go:93-98) → add the hook there too |
| GetForeignUpperPaths GROUP_AGG | groupingpaths.go after :148, before `setCheapest` :149 | see 2.3 |
| … ORDERED | upperordered.go before setCheapest (~:151) | |
| … FINAL (LIMIT) | planner.go:2714 and :3096 | no upper rel here: use a direct rewrite |
| GetForeignPlan | new `case PathForeign` in createplan.go:54 | must return node + `outputLayout` |
| PlanDirectModify / PlanForeignModify | planUpdate/planDelete/planInsert | section 4 |

### 2.1 `ForeignScan` node (NEW, plan.go)
Embed `InitPlanCharge`, `PlanCost`, `searchedTree` (all other nodes do; `markSearchedTree` searchedtree.go:281 panics otherwise).
Fields: SeqScan's identity set (pos, Table, Alias, RTID, schema, SourceIdx, PrivilegeCheckRole/Set, LockParentOID,
SkipIfVanished, InheritParentOID, UniqueKeys, SmallDim=false), plus `Server`, `UserMapping identity`, `Routine`, `Relids`,
`FsTables` (rels covered, for locks/privileges/EXPLAIN), `Operation`, `FdwExprs []Expr` (parameters, walked like any
expression), `FdwPrivate any`, `LocalQuals Expr`, `RecheckQuals Expr`, `ResultRel`.

Switches that must learn it (64 `case *SeqScan` sites in non-test code; the ones that change behaviour):
`leafBaseScan`/`isSubplanLeaf`/`initialRelRows` joinsearch.go:687/:740/:783; `scanIdentityOf`; `relConsiderParallel`
considerparallel.go:171 (return false unless the FDW says safe); `subtreeHasNoParallelHazard`:337; `EstimateRows`
cardinality.go:123, `columnStatsForChild`; `boundaryWalkChildren` createplanroot.go:434; `lowerNodeChildren`
subplan_lower.go:422 + subplan_lower_walk.go (or `FdwExprs` params are never lowered); `tagViewOwnerScans` view_privilege.go:20;
`wireRowMarkCtidColumns`; parallel.go (6 sites: must not be stamped parallel); unnest.go, pushdown.go,
scan_input_rewrite.go, inner_join_qual_pushdown.go, foldconst.go; `appendChildRel` partitionwisejoin.go:129
(only accepts SeqScan members). In exe/: `buildNode`, `classifySubPlan` subplan.go:172 (default = rebuild on every rescan:
correct but slow), scan_deform.go, findScanLeaf*, EXPLAIN helpers.

### 2.2 Parameterised foreign paths
`addParameterizedIndexPaths`/`indexableJoinClausesFor` (pathparamindex.go:223-420) are the model for choosing clauses.
But a parameterised inner is only buildable for index scans: `createNestLoopIndexJoinPlan` panics for other kinds
(createplannl.go:242-248), and the executor accepts IndexScan / IndexOnlyScan / BitmapHeapScan only (executor.go:250-281).
Two execution contracts exist: `NestedLoopIndexJoin` + `nliInner` (operators_nljoin.go:109: openPrep/BindOuter/Rescan), and
`Join{Lateral:true}` whose inner reads `OuterColumnRef{Level:1}`.
**Recommendation**: use the second. Add an arm next to `createNestLoopParamJoinPlan` (createplannl.go:133) that emits
`Join{Algo:NestedLoop, Lateral:true, Right: ForeignScan}` with `FdwExprs` rewritten by `outerParamKey`. The scan evaluates
`FdwExprs` at (re)Open. Memoize over a foreign inner can wait.

### 2.3 Upper pushdown – how to do it on finished nodes
`searchedRelOf(node)` / `searchedJoinInputRelOf(node)` (upperrel.go:172/:233) give the RelOptInfo below a finished node:
that is the bridge. If that rel is foreign and pushdown-safe with no local conditions:
- **Aggregate**: upper expressions index into `aggNode.Output()`, so a ForeignScan with *exactly that schema* is a drop-in.
  Obstacle: `node.(*Aggregate)` assertion at groupingpaths.go:156 and `*aggNode = *built` :171; the caller keeps the
  `*Aggregate` pointer. Change the return type to `Node` and handle the ForeignScan case at planner.go:2362.
  `electOrderedGrouping` (:2593) also assumes an Aggregate. HAVING is a Filter created above at :2341 → drop it when
  shipped. `Aggregate` grouping sets, ORDER BY in aggs, FILTER, DISTINCT, WITHIN GROUP are all in `AggregateCall`.
- **ORDER BY**: candidate path in createOrderedPaths with `Pathkeys = sort keys`.
- **LIMIT**: at :2714, if `node` is a ForeignScan (or a no-op Project over one) whose rel is final-safe → clone with
  has_limit and skip the `Limit` node. Cost comparison is not needed (postgres_fdw always wins there in PG in practice,
  since LIMIT only reduces cost), but the Rows/Cost shown by EXPLAIN must be recomputed.
- Since `Project` is applied after Limit, target-list expressions are evaluated locally unless they are group/agg
  expressions – same as PG for scan/join rels.
- DISTINCT and windows: postgres_fdw 18 does not push them. Nothing to do.

---------------------------------------------------------------------------------------------------------------
## 3. Executor

### 3.1 Operators
`Operator` (operator.go): `Open(ctx) / Next() (TupleSlot, error) / Close() / Schema()`, EOF sentinel, tuple at a time.
Construction: `buildNode` type switch (executor.go:41-554) – add `case *optimizer.ForeignScan`. `BuildFast` (:1127) falls back to
`OpAdapter` for unknown nodes, so no fast path is required. Filter-over-SeqScan fusion at :150-184 is SeqScan-only.
Slots: `SlotFromRow(schema,row)`, `MaterializedSlot` (slot.go:68) has ctidBlock/ctidOff/hasCTID → a foreign scan can
stamp the remote ctid, which makes `SELECT ctid` work through the TID side channel.

### 3.2 Rescan
No ReScan in `Operator`. Existing conventions: re-`Open` (rescanReOpen), Close+Open (rescanCloseOpen), rebuild
(subplan.go:172-262); `rescannable` (operators_material.go:47) and `rescanByReexec`:316; `nliInner.Rescan`.
A foreignScanOp should treat a second `Open` as ReScan (close/`MOVE BACKWARD ALL` the cursor, re-evaluate params) and be
added to `classifySubPlan` as `rescanReOpen`, or every correlated execution rebuilds the operator.

### 3.3 Parameters
- `$n`: `ParamRef` read from the context (extended protocol; see also PREPARE).
- correlated subqueries: `ctx.OuterRows` stack + `OuterColumnRef{Level}` (expr.go:468), or after lowering
  `ExecParamRef{ID}` → `ctx.ParamExec`/`ParamSet` (expr.go:486, context.go:169-181, `SetParamExec`:1304).
- uncorrelated sublinks (InitPlan) are `SubqueryExpr` evaluated lazily in the expression, not separate params.
All are evaluated by `evalExpr(e, slot, ctx)`, so `FdwExprs` need no new mechanism.

### 3.4 Type text I/O (there is no typinput/typoutput dispatch table)
- **Input**: `copyTextToDatum(t, raw, timeZone, dateOrder…)` copy_text.go:560, row helper `datumsFromCopyFields`:152.
  Handles ints, bool, date/time family, money, numeric, interval; **default and arrays: returns the raw text as KindString**
  (arrays, float, bytea, json, enum, range, uuid … are kept in canonical text form). COPY then runs
  `coerceRowForConstraintChecks` (operators_storage.go:3018) for enum/range/reg*/typmod. Use the pair, i.e. the same two steps
  as `CopyFromExecutor.insertSourceRow` (copy.go:642-671). bytea and float4 rounding: verify when porting.
  `parsePgoutputText` (applyworker.go:1355) is a weaker sibling; do not use it. `evalCast` (expr.go:6236) is the
  general text→type conversion for anything the above misses.
- **Output**: `datumToCopyText(t, d, dateStyle, dateOrder, timeZone, byteaMode, cat, qualify, visible…)` copy_text.go:366.
  Pass ISO / postgres intervalstyle explicitly = PG's `set_transmission_modes`.
- Errors: PG adds CONTEXT "column \"x\" of foreign table \"y\"" (conversion_error_callback): wrap the error at the call.

### 3.5 System columns
`tableoid`: `resolveTableoidForBinding` planner.go:20749 → constant `TableOidExpr`, or a Project column for appendrels
(`wrapWithTableoid`:820). Works unchanged for foreign scans. `ctid`: single-scan statements use the TID side channel
(`CTIDExpr`), others a real column via `wrapWithCtid` (planner.go:5565); `bindingHasCtid` ctidcolumn.go:182.
Other system columns (xmin …) are heap-only: PG returns dummies for foreign rels.
Deparser: ctid is the only system column fetched, plus whole-row (`ROW(...)` with NULL check for outer joins).

### 3.6 FOR UPDATE / EvalPlanQual
`lockRowsOp` (operators_lockrows.go:71, Open :764, drainAndStamp :1195) finds the heap scan leaf and stamps heap xmax. For a foreign
rel it would act on a non-existent heap page. In PG foreign rels use ROW_MARK_COPY and the lock is taken by
`FOR UPDATE` in the remote SQL. So: in `resolveLockedRels` (planner.go:3174) **skip foreign bindings** and record the lock
strength on the ForeignScan (deparseLockingClause). If all locks are skipped no LockRows node is needed for heap purposes
(PG still prints LockRows; EXPLAIN parity needs a no-op node).
EPQ is not a plan re-execution: UPDATE/DELETE follow HOT/ctid chains per row (`epqFollowChain` operators_storage.go:693),
LockRows re-checks a filter (`epqRecheckFilter`:1854). Hence `RefetchForeignRow`, `RecheckForeignScan` and
`fdw_recheck_quals`/outer path for EPQ have **no consumer**; keep them as interface stubs. Behaviour difference: a local
row changed under a foreign join under READ COMMITTED will not re-check the pushed join.

---------------------------------------------------------------------------------------------------------------
## 4. DML

### 4.1 Key fact: UPDATE/DELETE are not "scan plan + ModifyTable"
Plan nodes: Insert plan.go:3054, Update :3298, Delete :3328, Merge :3385. For UPDATE/DELETE the target `Child` is not
executed: `extractScan` (operators_storage.go:4128) pulls table + predicate out of `Filter?/{SeqScan|IndexScan}` and rejects any
other child; the operator scans the heap itself (`scanMatching`:8782 / `updateViaIndex`:5598). With FROM/USING it reads every
other table into memory (`collectNodeRows`:7837) and runs a **cross product nested loop with the whole WHERE as filter**
(`updateWithFrom`:7874, `deleteWithUsing`:8421); no join search. MERGE is the same: source into memory, raw page loop
over the target (operators_merge.go:207-).
**There is no junk ctid column flowing from scan to modify**: identity is (rel, blk, slot) in the `scanMatching` callback.

So a foreign target cannot be a small branch inside updateOp. **Recommendation**: at the top of `planUpdate` (:16382), `planDelete`
(:16587) – after view expansion, when `tbl` is foreign – go to a separate path:
1. build an internal `SelectStmt`: target list = whole old row + `ctid` (AddForeignUpdateTargets) + SET expressions; FROM =
   target, FROM/USING items; WHERE = view quals AND WHERE; locking FOR UPDATE on the target;
2. plan it with `planSelectWithSettings` → join pushdown, param paths, everything for free;
3. wrap in NEW `ForeignModify{Operation, Table, Source, CtidPos, NewColPos, Returning, …}`;
4. direct modify = pattern-match `Source` is a bare ForeignScan with no local quals and all SET expressions shippable, no
   row triggers/stored generated cols/WCO → `ForeignScan{Operation: UPDATE/DELETE}`.
This leaves local updateOp/deleteOp untouched. The SET expressions must be coerced to column types as
`coerceRowForConstraintChecks` does.

### 4.2 INSERT / ON CONFLICT / RETURNING / COPY / routing
- insertOp.Next (operators_storage.go:3193-3540): per-row defaults → coercion → BEFORE ROW trigger → generated → NOT NULL/CHECK/domain
  → WCO → routing (`routeToPartition`:3649) → FK → unique/exclusion checks → heap write → index maintenance → AFTER queue →
  RETURNING buffered in `retRows` until all input is read.
  Foreign branch: (a) direct target: replace :3476-3515; (b) routed leaf: replace :3427-3466 when `routedPart` is foreign.
  Put it behind one helper `foreignInsertRow(ctx, tbl, cols, row) (row, ok, err)`; batch = collect slots, flush at
  batch_size and at the end (no batching with RETURNING / AFTER ROW triggers / WCO, as in PG `postgresGetForeignModifyBatchSize`).
  The RETURNING row must be the one the remote returned (remote defaults/triggers), so `appendInsertRetRow` gets the new row.
- PG checks NOT NULL/CHECK locally for foreign inserts too (ExecConstraints) – existing code order is fine.
- `planInsert` (:15489) fills defaults for omitted columns; same as PG (foreign table's local defaults are sent). The remote column
  list should contain all non-dropped, non-generated columns (postgresPlanForeignModify).
- ON CONFLICT: `upsertOp` (operators_upsert.go) needs an arbiter index. PG allows only `DO NOTHING` without target on foreign tables
  → handled in planOnConflict (:15759): DO NOTHING goes to Insert + `doNothing`, anything else is
  "there is no unique or exclusion constraint matching…". Routing into a foreign leaf with DO UPDATE must raise PG's error.
- COPY FROM: `CopyFromExecutor` (copy.go:219); branches needed in `storeCopyRow` before :784/:792, in `storeRoutedRow` before :864, and
  `copyUsesMultiInsert` (bulk_insert.go:258) must return false. COPY TO on a foreign table: `buildCopySource` :1053 builds a raw
  SeqScan; PG raises 42809 "cannot copy from foreign table" (hint: COPY (SELECT…)).
- UPDATE of a partitioned parent with foreign leaves: loops per leaf at :6395 / :7486 / :7952 (`scanMatching` over each leaf).
  Needs a per-leaf foreign branch: run a ForeignModify sub-plan per foreign leaf with remapped expressions. Cross-partition row
  movement into a foreign leaf = remote INSERT; out of a foreign leaf is rejected/handled as in PG. **Largest single DML item;
  do it last.**
- MERGE on a foreign target: PG 18 rejects ("cannot execute MERGE on relation"); goopg needs that check in `planMerge`:16763. Foreign
  table as *source* works via planScanRangeVar.
- Triggers: `fireTriggers`/`queueAfterRowTriggers` take rows, not TIDs (operators_trigger.go:35, after_trigger.go:161), so BEFORE/AFTER
  ROW triggers on foreign tables work without the tuplestore PG uses. Transition tables are not implemented (:137-143, the
  trigger is skipped); PG forbids them on foreign tables anyway.
- WCO: `checkViewCheckOption` works on rows; a WCO blocks direct modify and batching.
- Generated: `computeGeneratedColumns` operators_generated.go:34 → send DEFAULT remotely.
- TRUNCATE: `execTruncate` operators_ddl.go:19126, per-table storage work `truncateTableAndPartitions`:19653 (partition/inheritance recursion there).
  Collect foreign rels per server and call ExecForeignTruncate once each after the local ones; skip :19694-.
- `WHERE CURRENT OF` on foreign tables: PG errors; must not reach the heap implementation.

### 4.3 ANALYZE / VACUUM / IMPORT
ANALYZE: `analyzeTableStats` operators_analyze.go:153 → `analyzeRelationWith`:887 (block sampler + heap decode, then `computeColumnStats(sample []Row, …)`:1352).
Attach AnalyzeForeignTable in `analyzeTableStats`: acquire `sample []Row, totalrows, relpages`, then call the existing column-statistics half (needs
splitting :887 after the reservoir). Skip `snapshotRelAllVisible`. PG's bare ANALYZE/VACUUM skips foreign tables (`get_all_vacuum_rels`), analyzing them only when
named or as inheritance/partition children; goopg's lists come from `UserTableHandles` (`cat:24771`), which excludes only `Virtual` tables, so relkind 'f' must be filtered at
operators_analyze.go:324 and operators_vacuum.go:544/:716. Autovacuum's own list was not inspected.
IMPORT FOREIGN SCHEMA: new grammar rule in `grammar/pg_grammar.y`, AST node, then run the returned CREATE FOREIGN TABLE strings through
the parser and `execCreateTable`.

---------------------------------------------------------------------------------------------------------------
## 5. EXPLAIN (exe/operators_explain.go)

| Need | Place |
|---|---|
| label "Foreign Scan on public.ft1" / "Foreign Scan" for joins / "Foreign Update on" | `describePlanVerbose`:8402, `describePlanMode`:8531 |
| "Relations: (ft1) INNER JOIN (ft2)", "Remote SQL:" (VERBOSE only), "Batch Size" | `emitNodeDetailLines`:2871 – new arm that calls `routine.ExplainForeignScan(node, emitter)` |
| children | `planChildren`:9236 (none) |
| alias/refname registry | `explainRelBaseName` explain_names.go:620, `explainSingleSourceIdx`:683, `explainNodeRTID`:719, `explainIsScanNode`:891 |
| Output: | `explainOutputNames`:7182 → `explainScanProjectionOutput`:9694 (hard-coded list of scan nodes :9696) |
| ANALYZE | `walkPlanAnalyzeFiltered`:7399; plain text `walkPlanFiltered`:500 |
| JSON/YAML/XML | `planToJSONNamed`:8098, `planToJSONWithStatsNamed`:7952 → operators_explain_format.go:45 |
| modify nodes | `Insert/Update/Delete on …` :8769-8774; children :9273-9284 (Update shows Child + FromScans as siblings, not a join) |

- JSON output is thin: "Node Type" holds the whole label; no "Relation Name"/"Operation" keys. The hook's emitter should have text and
  structured implementations.
- Projects are hidden in EXPLAIN (:504), so Output of the top scan is derived by looking at the parent Project.
- postgres_fdw.sql is almost entirely `EXPLAIN (VERBOSE, COSTS OFF)`; Output/Remote SQL text parity decides the regress result. For pushed joins
  PG prints `Output: ft1.c1, ft2.c1` from fdw_scan_tlist; the names registry resolves by RTID/SourceTableIdx, so a multi-rel ForeignScan
  needs `FsTables` registered in `collect` (explain_names.go:393) although their scan nodes no longer exist. PG also numbers remote
  aliases r1, r2 by range-table index = goopg `RTID`; "Relations: (public.ft1 t1) INNER JOIN …" is built from the same.
- Guard tests: explain_node_coverage_test.go, explain_walker_agreement_test.go.

**Reuse for the remote deparser? No.** `formatExprQual` (:5437-~5960) resolves names through the explain tree, may print `<type>` placeholders, and does
not schema-qualify. `viewdef_deparse.go:63` works on parser AST. Write a separate `deparse.go` over `optimizer.Expr` following
contrib/postgres_fdw/deparse.c. Helpers worth copying: `quoteLiteral`:6966, `castTypeName`:6901, `formatCoercedLiteralOperands`:6272.
The same helpers are needed for conditions shown as local `Filter:`; unchanged.

---------------------------------------------------------------------------------------------------------------
## 6. Partitions, Append, async, parallel

- Append = left-deep `SetOp{Union, All}` tree built at plan time (planner.go:5400-5493, inheritance :5505-5556); each member is
  `Project(+tableoid){[remap Project]{scan}}`. Plan-time expansion only; the operator is a binary tree of `setOp`.
- Execution: `setOp.Open` opens **both** children (operators_setop.go:105-119), so every foreign member is opened at start: do not send the query
  in Open, send on the first Next. `nextStreaming`:253 drains left then right.
- Async infrastructure: **none** for Append. Goroutine precedent: `gatherOp` (operators_gather.go:72, `rowBatch` channel :43, workers :423).
  A Go-native async append is easy to add: a NEW `asyncAppendOp` over flattened `unionAllMembers`, one prefetch goroutine per *connection*,
  selecting on channels. Constraint: scans sharing one connection must serialise (PG's `pendingAreq` logic). Off by default (`async_capable=false`), so
  it can be the last step. Order of rows in the regress tests depends on it only where async is enabled.
- Ordered append / MergeAppend: orderedpartitionappend.go, `addMergeAppendRelChildPaths` partitionwisejoin.go:798. Children come from `appendChildRel`:128 which returns
  nil for non-SeqScan members → a partitioned table with one foreign leaf loses these paths until extended.
- Partitionwise join: `tryPartitionwiseJoin`:39 – base rels only, INNER only (`sjinfo != nil` → return), needs `enable_partitionwise_join`. **Partitionwise aggregate does not exist**, so
  the "partitionwise aggregates" part of postgres_fdw.sql cannot match.
- Parallel: `relConsiderParallel` considerparallel.go:171 decides per leaf; ForeignScan → false (postgres_fdw has no IsForeignScanParallelSafe).
  `rel.ConsiderParallel=false` propagates via `joinrelConsiderParallel`:455. Also `Join` hash builds on worker goroutines (parallel_hash_build.go) must not
  contain a foreign scan, since connections are not goroutine-safe.

---------------------------------------------------------------------------------------------------------------
## 7. Connections and transactions

- Wire pieces: `internal/libpq` FrameReader/Writer, `WriteStartupMessage`, `WriteQuery`; `queryRowsOn` (internal/replication/logicalreceiver.go:499), handshake :707,
  `decodeDataRow` walreceiver.go:386, error fields `errorResponseFields` replication_util.go:97. **Missing for a client**: any authentication (handshake ignores
  Authentication* messages other than waiting for ReadyForQuery, so password/SCRAM hangs or fails), Parse/Bind/Execute/Sync writers, cancel requests,
  TLS (`checkSSLMode` walreceiver.go:197 rejects require+), non-blocking use.
  `lib/pq` is in go.mod but imported only by tests/cmd tools; its API hides libpq details (raw text cells, error fields partly).
  Recommendation: a small in-tree client `internal/fdwconn` on `internal/libpq`, adding client-side SCRAM/MD5/cleartext and the extended protocol.
- **Session object lifetime**: `BasicSession` is per explicit transaction (`connTx.Begin`), autocommit uses a fresh `NewAutocommitUndoSession` per message
  (dispatch.go:305). A connection cache must therefore live on `connTxState` (per client connection; created server.go:2198), with a pointer on `executor.Context`.
  `DetachPrepared` (conn_tx.go:697) must not copy it.
- **No RegisterXactCallback analog.** Commit sites that need PRE_COMMIT (remote COMMIT *before* the local one, error aborts) and ABORT:
  simple autocommit dispatch.go:1286 (rollback defer :218-244, mid-message :611-629, :1180), explicit block txn_verb.go:366-531
  (pre-commit next to deferred checks ~:476-516) and `abortExplicitBlock`:130, extended dispatch_extended.go:613/:229, COPY copy.go:417-508 and
  :123/:783/:868, `transactionOp.execCommit/execRollback` operators_tx.go:125/:263, disconnect server.go:2140, plpgsql COMMIT if any via transactionOp.
  Do not hook `Context.CommitTransaction` (context.go:1409) alone: ABORT does not go through it and COPY's `commitCopyTx` bypasses it. Best: a small `XactCallbacks` list on the
  connection state with `PreCommit/Commit/Abort/SubCommit/SubAbort`, invoked by one helper from each site.
- Subtransactions: `PushSavepoint` session.go:819, `ReleaseSavepoint`:827, `RollbackToSavepoint`:858 (executor side operators_tx.go:562, :573-). plpgsql EXCEPTION blocks: not inspected.
- PREPARE TRANSACTION: `execPrepareTransaction` twophase.go:177 must raise "cannot PREPARE a transaction that has operated on postgres_fdw foreign tables".
- Remote session set-up as PG `configure_remote_session`: search_path=pg_catalog, timezone GMT, datestyle ISO, intervalstyle postgres, extra_float_digits 3.
- `use_remote_estimate` and `GetForeignRelSize` need a connection **at plan time**. The planner receives only `catalog.Catalog` + `PlannerSettings` (plannersettings.go:28); no
  session. Pass a `FdwPlanContext` interface in PlannerSettings (user, connection provider, option lookups). It must not be part of the plan-cache key by pointer identity.
- Plan cache: pm/plancache.go keeps plans; ALTER SERVER/USER MAPPING/FDW OPTIONS must invalidate (`ctx.OnCommitDDL`, context.go:792-801, is the existing signal).
- User identity: scans carry `PrivilegeCheckRole` for views (view_privilege.go:20). That is checkAsUser → user mapping owner; otherwise `ctx.ActingRole()` (context.go:1288; "" = bootstrap superuser).

---------------------------------------------------------------------------------------------------------------
## 8. Recommended architecture (least invasive)

Packages (import direction catalog → optimizer → executor):
- `optimizer`: `FdwPlanRoutine` interface (RelSize, Paths, JoinPaths, UpperPaths, Plan, PlanModify, PlanDirectModify), `ForeignScan`, `ForeignModify`, `PathForeign`.
- `executor`: `FdwExecRoutine` interface (Begin/Iterate/ReScan/End, modify, truncate, analyze, import, explain), `foreignScanOp`, `foreignModifyOp`, registry
  `RegisterFdwHandler(name, plan, exec)`.
- `internal/contrib/postgres_fdw` (NEW): implements both, imports both, registered from cmd/goopg by blank import. optimizer cannot import executor, hence the split interface
  and `FdwPrivate any`.

Row format rule: base and join ForeignScans return **full-width rows in the goopg layout** (unfetched columns NULL, exactly as PG does for base rels); the FDW keeps
`retrieved_attrs`. Then `outputLayout` for a pushed join is the concatenation of members' windows (SEMI/ANTI: outer only) and nothing above changes. Upper ForeignScans use the
Aggregate's own output schema.

Suggested order, each step independently testable:
1. Registry, `CREATE EXTENSION postgres_fdw`, PUBLIC mapping lookup, foreign partitions keep their server; raise clean errors at every DML/ANALYZE/TRUNCATE site (stops local heap writes).
2. Client connection + XactCallbacks + connection cache.
3. ForeignScan leaf with `SELECT <needed cols> FROM t`, all quals local; EXPLAIN arms.
4. Expression resolution/shippability + deparser → WHERE pushdown, sort pushdown (base paths), estimates.
5. ForeignModify: INSERT (batch), UPDATE/DELETE via internal SELECT, RETURNING; then direct modify; COPY; TRUNCATE.
6. Join pushdown; parameterised paths through the Lateral join arm.
7. Aggregates, ORDER BY, LIMIT.
8. ANALYZE, IMPORT FOREIGN SCHEMA, partition routing/UPDATE over mixed leaves, async append.

## 9. Obstacles ranked
1. UPDATE/DELETE/MERGE executor is heap-bound with no child plan and no junk ctid (4.1).
2. Expr lacks operator/function OIDs, literal types and collations; user operators do not parse (1.6). postgres_fdw.sql uses `===` (from line 401) and `ORDER BY … USING OPERATOR(public.<^)` (from :1015).
3. No transaction callbacks, ~8 commit/abort sites (7).
4. No client authentication/extended protocol client (7).
5. Upper rels work on finished nodes; Aggregate type assertion; no FINAL rel (2.3).
6. Chains with FULL, nested-outer or LATERAL joins are not searched → no pushdown (1.4).
7. Parameterised inner limited to index scans (2.2).
8. Many type switches treat an unknown leaf as a subplan: wrong estimates rather than errors (2.1).
9. EXPLAIN VERBOSE text parity for multi-rel scans; thin JSON (5).
10. Missing features the regress file touches: partitionwise aggregate, transition tables, async append, IMPORT FOREIGN SCHEMA.

## 10. Not inspected / open
- plpgsql EXCEPTION subtransaction hooks; cursor portals (`cursor_portal.go`) keeping foreign scans open across statements; logical replication apply into foreign tables.
- Correctness of `copyTextToDatum`+`coerceRowForConstraintChecks` for bytea, float4, bit, composite, domain-over-array: needs a test per type.
- LIMIT claim "always wins" (2.3) is a judgement, not verified against PG's cost code.
- No test, build or server was run.
