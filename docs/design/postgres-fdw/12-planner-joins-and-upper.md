# 12 — Joins, subqueries and grouping in the planner

- Status: draft
- Date: 2026-12-23

Scope: wrong results and plan differences of joins, sublinks, aggregates of outer levels, the joins of UPDATE and DELETE, and what is
pushed to a foreign server above a scan. Partitions and appends are in document 13, target lists and column order in document 14.
goopg paths are relative to `internal/`, PostgreSQL files are those of 18.3. "Trial" means: tried in a copy, not in the tree, and
checked only with the queries here and the comparison of §1; no goopg test suite was run on the trials.

Almost everything here is a defect of the core that local tables show too. Four corrections exist already, but only for statements with foreign
tables (§9). They become general; most of the difference lists follow from that.

## 1. How the defects were found

A generator makes random queries over five tables of 5 to 7 rows with NULLs: inner, LEFT, RIGHT and FULL joins, nested in parentheses, EXISTS / IN /
ANY / ALL / scalar sublinks in WHERE, ON and the select list, derived tables, LATERAL, UNION, GROUP BY. It runs each on goopg and PostgreSQL 18.3 for a minute
(18,000 to 34,000 queries), compares the sorted rows and the SQLSTATE, and shrinks what differs. One run of the present state, by symptom:

| symptom | queries | causes (§) |
|---|---|---|
| other rows | 55 | 2.1–2.7, 3, 4 |
| `column ref ... out of VirtualSlot range` (XX000) | 30 | 2.8 |
| the connection ends (panic while planning) | 6 (13 with another seed) | 2.9 |
| `outer column ref out of range (depth=0/width=0)` | 6 | 2.2 |
| `outer column ref n out of range (width=n)`, `column ref n out of range` | 3 | 2.1 |
| no error where PostgreSQL has 21000 | 2 | 5 |
| `SubPlan parameter $-1 read before assignment` | 2 | 2.2 |

With the trials of §2 a run finds 11 or 18, all from a sublink that reads two sides of a join (2.1) or a join in parentheses (§3).

**No longer seen.** These were reported earlier. Each was compared with PostgreSQL in at least one form and gave the same rows. The queries go into the test of P16-1:

| reported | query |
|---|---|
| two NULL groups above a merge LEFT JOIN | `SELECT r2.b, count(*) FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a GROUP BY r2.b` (the test must also force the merge join) |
| the same table name at two levels | `SELECT a FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.a=t1.a AND EXISTS (SELECT 1 FROM t1 WHERE t1.b=t2.b))` |
| ON condition at the wrong join | `... t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a LEFT JOIN t3 r3 ON r1.b=r3.a AND r2.b=1` |
| rows lost by RIGHT JOIN on `<>` | `t1 r1 RIGHT JOIN t2 r2 ON r1.a<>r2.a`, also with a second `<>` |
| empty whole rows above a hash join | `SELECT r2, r2 IS NULL, r1 FROM t1 r1 LEFT JOIN t2 r2 ON r1.a=r2.a`; the same with FULL |
| names inside a parenthesised join | with ON they work; with USING they do not (§3) |
| IS NULL antijoins | 12 forms: on the join column, another column, two conditions, OR, IS NOT DISTINCT FROM, chains, RIGHT, FULL, a derived table with a constant. All equal, and none in the random runs |
| `oid::regclass` outside `postgres` | in a second database: `'zz'::regclass::oid::regclass`, a subquery on `pg_class` with `::regclass`, `tableoid::regclass` |

"An aggregate of outer columns only" is **not** gone: §5.

These runs could not find §2.0 and §2.10: with small tables the search hardly takes an index on the inner side, no join key mixed two levels, and every scalar sublink ended in an aggregate or LIMIT. §10 adds all three.

## 2. Wrong rows from joins and sublinks

### 2.0 The parameter of a nested loop and a column of the outer query are the same thing

`l1(a,b)` has the rows (1,1), (2,2), (3,3); `st(id primary key, v)` has 5000 rows with `v = id*10`. Default settings, local tables:

    SELECT o.a, (SELECT sum(s.v) FROM l1 i JOIN st s ON s.id=i.a+o.a WHERE i.b<=o.b) FROM l1 o        -- 20, 60, 120; PostgreSQL 20, 70, 150
      Index Cond: (id = (i.a + i.a))                                                                  -- PostgreSQL: (i.a + o.a)
    SELECT o.a FROM l1 o WHERE EXISTS (SELECT 1 FROM l1 i JOIN st s ON s.id=i.a+o.a WHERE s.v=(i.a+o.a)*10 AND i.b<>o.b)      -- other rows
      Index Cond: (id = (o.a + o.a))   Filter: (v = ((o.a + o.a) * 10))

Also wrong: the same with LEFT JOIN, with LATERAL, and with the outer column two levels up. With nested loops forced, a filter alone is enough: `ON s.id=i.a AND s.v>o.b*10`.
A subquery whose only outer reference is such a key can also become an InitPlan, computed once.

Cause: a nested loop with an inner index scan is a `Join{Lateral}`. The executor pushes the left row on `ctx.OuterRows` (`join_lateral_stream.go`, `bindOuter`), and `outerParamKey` (`optimizer/createplannl.go:190`)
turns the columns of the left side into `OuterColumnRef{Level: 1}`. An `OuterColumnRef` that was in the expression already, a column of the enclosing query, keeps its level although one more row now lies on the stack. So it reads the
left row. The same holds for the leaf conditions that the probe absorbs (`absorbableLeafCond`, `nliProbeWithCond`): they are not translated at all.
`planEscapesBy` (`planner.go:19990`) counts the lateral join as a binder, so it takes the unshifted reference as bound; this gives the InitPlan.

| place | state |
|---|---|
| `createplannl.go:336` index keys, and the absorbed `leafCond` | wrong rows |
| `paramjoin.go:389` `bindParamProbe` (index keys, bitmap keys, recheck), also from `paramappend.go:392`; `createplanjoin.go:706` parameterised join filter | same function, so same defect by reading; no query of its own yet |
| `createNestLoopBitmapJoinPlan` and the Memoize form (fused `NestedLoopIndexJoin`) | rows are right, since the outer side is not pushed as a level; only the bitmap form's EXPLAIN prints `i.a` for `o.a` |

PostgreSQL has two different things here: correlation is a Param since `SS_replace_correlation_vars`, before the body is planned, and `replace_nestloop_params` (createplan.c) makes other Params for the left side.

Change: whatever is moved below a `Join{Lateral}` gets the levels of its existing outer references raised by one: in `outerParamKey`, for `leafCond`, and for conditions inside a probe that is itself a join or an append. References in the plan of a sublink inside the
expression count from their own depth; the trial ignored them (`scopeIgnore`), so test a sublink in an absorbed filter. EXPLAIN must name the columns by the same levels: with the trial it still printed `r1.a` for `r3.a` in one plan. The EXPLAIN of the fused bitmap join needs the same view of levels.
After §2.1 correlation is a parameter with its own slot, and the shift finds nothing more to do; it must not wait for that.

**Done.** `moveBelowParamLoop` (`optimizer/paramlevels.go`) numbers the whole inner side once, when the join is made: `outerParamKey` marks the loop's own parameters with level 0, which become 1, and every reference that leaves the
inner side goes one level out, also from the plan of a sublink. All four builders of `Join{Lateral}` use it (`bindOuterRow` the same code for expressions). `planEscapesBy` no longer counts the fused join as a binder: a reference in its probe is the enclosing query's, and
a sublink with no other one was an InitPlan. EXPLAIN keeps the levels as a chain (`outerScope`, `atOuterLevel` in `operators_explain.go`).

Trial: the shift in `outerParamKey` and for `leafCond`, 15 lines, corrects all queries above under the default settings and with hash and merge joins off, except the one of two levels, which also has the defect of §2.10; with both corrected it is right too.
3600 random queries with the large table: exactly two differ from the unpatched binary, both now equal to PostgreSQL. In 3000 more, with the correction of §2.10, one query became wrong that was right before: its WHERE
condition is used as `Join Filter` (§2.1), and its reduced forms are wrong without the trial too.

### 2.1 The outer references of a sublink are not columns of the clause

    SELECT r1.*, r2.* FROM t1 r1 LEFT JOIN t2 r2 ON r1.b=r2.a AND (SELECT count(*) FROM t2 r3 WHERE r3.d<r2.d) <> r1.b   -- other rows
    SELECT ... ON r1.b=r2.a AND (SELECT r2.d) + r1.b = 3                                                               -- column ref d/5 out of range
    SELECT 3 FROM t3 r1 LEFT JOIN t1 r3 ON r1.a<>r3.a WHERE r1.e=(SELECT count(*) FROM t4 r5 WHERE 1<>r3.c)             -- WHERE used as ON

Cause: a sublink keeps `OuterColumnRef{Level, Index}` in its plan until `lowerSubPlanParams` runs after planning. Two things go wrong before that.
(a) `relidsOfExpr` (`optimizer/joinrestrict.go:887`) does not count these references, so the delay test in `joinsearchseam.go` believes that the
clause does not read the nullable side. (b) `translateToLayout` (`optimizer/createplanjoin.go:228`) renumbers the clause for the join row but
steps over the inner plan. Its comment says the reference is bound through the scope chain; for a join clause that is not so. When the join
exchanges its sides, the sublink reads another column. Hash Right Join does that, so whether the result is right depends on costs.
`preLowerSpanningScalarSublinks` (`sublinkjoinclause.go`) already solves it, but only for scalar sublinks, inner clauses, and statements without a pulled-up subquery.

PostgreSQL: `SS_replace_correlation_vars` and `SS_process_sublinks` (subselect.c) run in `preprocess_expression`, before `deconstruct_jointree`: correlation is replaced in the body before the body is planned.
The references are then `args` of the SubPlan, ordinary Vars that `pull_varnos` and setrefs.c handle.

Change: `lowerSublinks(e, ctx)` for **every** sublink that pull-up leaves, of every kind and in every clause (WHERE, ON of outer links, HAVING, targets),
after `pullUpSublinksIntoJointree` and before the quals are partitioned. It gives the node `Args` and `ParParam` as `rebaseQualKeptSubplans` does. Inside the body
the outer references become `ExecParamRef`s **before the body is planned**, so that no nested loop in it can take them for its own (§2.0). Then
`relidsOfExpr`, `translateToLayout`, narrowing and the executor need no special case. The restrictions in `preLowerSpanningScalarSublinks`
(pulled-up subqueries, `sublinkArgsNameBaseRelations`) go once Args are resolved through `ctx.pulledDerived` like any other column.
What still looks for `OuterColumnRef` after planning, the EXISTS→ANY conversion, must come first (2.8).

**Done**, with one deviation: the body is still planned with `OuterColumnRef`s. Replacing them earlier needs the pull-up decision before the body is planned. Instead one function, `lowerSublink`, makes the references of a finished
sublink its Args, for every kind (scalar, EXISTS, IN also of rows, `ARRAY(SELECT)`) and every node in the body (set operations, windows, lateral joins); §2.0 has its own correction. `lowerClauseSublinks` calls it in the search for each condition of WHERE and of inner and outer ON clauses
before the conditions are placed, also with pulled-up subqueries and references to a query further out. Such a condition is then evaluated at its join, or in the scan if it reads one relation. One kind waits: a condition
on a single relation that is placed already as it is. If a sublink cannot be lowered (it reads a correlated CTE of an outer query, or a row of UPDATE's SET list), WHERE is evaluated above the tree and an ON clause of an outer join makes the search decline.
Found on the way: a correlated CTE read from a nested sublink took its outer columns from the wrong level (`plannedCTE.declLevel`).

Trial: counting the references at the delay tests corrected the WHERE cases. Declining the search when the ON of an outer join has such a sublink corrected the first
query. Counting them *without* lowering makes things worse (11 and 14 `out of range` errors per run), so the two belong into one commit.

### 2.2 `walkExprTree` does not see all children

`walkExprTree` (`optimizer/planwalk.go`, 129 mentions) has its own list of node kinds. IS DISTINCT FROM, IS TRUE, COLLATE, IN and the escape of LIKE are
missing. A correlated sublink below them counts as uncorrelated and becomes an InitPlan, or its parameter is never set.
Change: build it on `exprChildSlots` (`exprwalk.go`), which knows all kinds and fails for an unknown one, and drop the
second visit of the operand in `deepVisitSublinkChildren` (:693). Trial: the classes `depth=0` and `$-1` disappear.
**Done.** All callers were read. Those that rewrite (`rebaseLateralRefs`, `renumberPulledBlock`, `stripSublinkBodies`, `rewriteExistsToAnyQual`, `fillJoinHashKeys`) do nothing on a second visit; the others only look for something.

### 2.3 ANY and ALL ignore NULL elements

Over (2, NULL), as an array or as a subquery: `1 <> ALL` and `1 < ALL` are true instead of NULL, so rows appear; `3 < ANY` is false instead of NULL, which matters below NOT. `= ANY` and NOT IN are right. `executor/expr.go:10541-10590`
and `NotEqualAny` skip NULLs, as a documented simplification. PostgreSQL: `ExecScanSubPlan` (nodeSubplan.c) and
`ExecEvalScalarArrayOp` (execExprInterp.c): remember `resnull`, end early only on a deciding value.

**Done**, also for rows: `(a, b) op ANY|ALL (SELECT ...)` was evaluated as `= ANY` for every operator, so `(1,2) <> ALL` kept rows that it must remove. `compareRowValues` compares a pair of rows for this and for `(a, b) op (SELECT ...)`.

### 2.4 Clauses at the wrong side of an outer join

| repro | cause | PostgreSQL | change |
|---|---|---|---|
| `t1 r1 LEFT JOIN t4 r2 ON (1=r1.b OR (1<>r1.c AND r2.a=1))` loses rows | `extractRestrictionOrClauses` (`orclauses.go:32`) also derives a condition for the preserved side | `join_clause_is_movable_to` (restrictinfo.c), called in `extract_restriction_or_clauses` | carry `outerRelids` in the clause and apply that test |
| `t1 r1 LEFT JOIN t1 r2 ON r1.a=r2.b WHERE r2.a = ANY (SELECT 2 FROM t3 r3 WHERE r3.e=r1.b)`: 3 rows, not 1 | `classifyPulledQuals` (`jointreepullup.go:751`) puts what a pulled body says about outer relations among the leaf conditions, without the delay test that WHERE gets | `distribute_qual_to_rels` treats both the same | send `pu.outerQuals` and the spanning quals through the delay test; a delayed one becomes a condition above the outer join |
| `t4 r1 LEFT JOIN t3 r2 ON r1.b<>1 WHERE EXISTS (SELECT 1 FROM t3 r13 WHERE r13.a=r1.f AND r13.e=r2.a)` | the semijoin's right side is made unique and joined first; its condition on the nullable side becomes an ON condition. `semiAcrossOuterJoin` (`foreignclause.go:70`) prevents it for foreign tables only | `make_outerjoininfo` (initsplan.c): the lower outer join belongs to `min_lefthand` of the semijoin | compute `MinLefthand` like that in `specialjoin.go`; delete `semiAcrossOuterJoin` |
| `t1 r1 JOIN t3 r2 ON false RIGHT JOIN t3 r6 ON r2.a=r6.a`: 0 rows, not 4 | an inner ON condition without columns has no relids, passes the test for `belowNullable` (`joinsearchseam.go`, loop over `onQuals`) and ends up above the outer join, where `gatePseudoconstantQuals` (`pseudoconstant_gate.go:42`) makes the whole result empty | `distribute_qual_to_rels` (initsplan.c), see below | the same four cases |

**Row 1 done** (`immovableRels`). It also held for `NOT EXISTS` with an OR over both queries: the anti join's left side got the derived condition and lost rows.

A clause without columns is placed by `distribute_qual_to_rels` in this order; only the last two become a gate (`pseudoconstant`, `One-Time Filter`):

1. ON condition of an outer join: the relids of that join (`ojscope`). It stays a join condition and is no gate; as one it would remove preserved rows.
2. volatile (`random()<0.5`): its original syntactic level, tested for each row there, no gate.
3. in the top join domain (no outer join above it that could add rows): all relations of the domain, a gate at the top of the plan.
4. otherwise, below the nullable side of an outer join: its syntactic level, a gate there. This is the query of row 4.

**Rows 2 to 4 done (P16-5).** `pu.outerQuals` go through the delay test and are held above the outer join like a WHERE condition. `pulledSemiJoinInfo` adds the lower outer joins to `MinLefthand`. PostgreSQL may still make the right side unique, or
reduce the semijoin to an inner join, and join it first; its condition is then a filter at the outer join (`RINFO_IS_PUSHED_DOWN`). The search has no filter at a join below the top, so it does neither when the condition reads a nullable side
(`readsNullableSide`): right rows, sometimes a worse plan. An inner ON condition without columns below a nullable side makes the search decline, and the written tree keeps it at its join; it is a `Join Filter` there and not yet PostgreSQL's gate.
`foreignClausePlaces` and `semiAcrossOuterJoin` are gone: held conditions get their relids for every statement (`placeHeldClauses`), and a condition on the nullable side is no longer checked a second time at the outer join (`nullableSideFilters` deleted).

The last three rows of the table also explain wrong rows with `EXISTS` conditions that read only outer columns. Trial: declining the search in these cases corrects all repros. Declining
is a possible first commit; it costs plans, so it is only a step.

Outer joins that a semijoin's condition makes inner (PostgreSQL shows `Hash Join` for the second and third row) come from `reduce_outer_joins` running after `pull_up_sublinks`. goopg's
runs before. The nonnullable relations of pulled conditions must be added there; this affects only plans.

### 2.5 Self-join removal

`t3 r1 JOIN t3 r2 ON r1.a=r2.a FULL JOIN t4 r3 ON r1.e=r3.a`: 5 rows, not 7. `remove_self_joins.go:255-294` puts the derived `a IS NOT NULL` into WHERE, above the FULL
join. PostgreSQL's `remove_self_join_rel` (analyzejoins.c) adds it to the kept relation. Change: put it into the ON condition of the join that is removed, or of the next link of the same
inner group; if only an outer link remains, do not remove the join until §3 allows a condition at a base relation.

**Done**, for RIGHT joins too; a condition on the removed relation (`r1.e=2`) had the same defect. Below LEFT joins only, WHERE stays the place.

### 2.6 RIGHT JOIN first in a chain

    SELECT id FROM f1 RIGHT JOIN f2 USING (id) LEFT JOIN f3 USING (id) WHERE id=3      -- no row instead of one
    ... FROM t4 r1 RIGHT JOIN t1 r2 ON true LEFT JOIN t0 r3 ON r1.a<r3.b WHERE r1.a<>1

`applyDemotion` (`reduce_outer_joins.go:187`) exchanges `Base` and the right side to make the join LEFT, and what refers to the written sides (merged columns, the
sides of later links) is not adjusted. `keepWrittenSides` (:219) corrects it, behind `hasForeignTable`. Trial: without that gate the second query is right.
Change: remove the gate now; with §3 the exchange is a swap of `Left` and `Right` in the tree and `keepWrittenSides` goes away.

**Done**, with two corrections that it needed. The merged column of a RIGHT JOIN was the left side's, NULL for a row without a match; it is the right side's now (`buildMergedJoinVar`), and the exchange had hidden that. And the
test whether a WHERE condition may go below an outer join did not see what a correlated sublink in it reads (`relidsWithSublinks`, a part of §2.1); a RIGHT JOIN had avoided this only because it was planned outside the search.
A RIGHT JOIN that is first in its chain now takes part in the search and gets PostgreSQL's plan (`Hash Left Join`, further joins below it) where it was a `Merge Right Join` without a sort node.

### 2.7 Volatile hash keys

`t1 r1 JOIN t2 r2 ON r1.a = random()*r2.b` is planned with the condition as `Hash Cond` **and** as `Join Filter`: it is computed twice with two values, and a pair must pass
both. `joinrestrict.go:309` sets `isEquijoin` without looking at volatility, and its comment names the rule. PostgreSQL: `check_mergejoinable` and `check_hashjoinable`
(initsplan.c) refuse clauses with volatile functions; the plan is a nested loop. Upstream line 1067 (`join`) is this.

**Done** in all places that make keys: the clauses of the search (`dropVolatileKeys`), joins planned without it and the late list of keys (`forEachEqualityForHash`). The conversions of sublinks
refuse a volatile left side of IN and a volatile condition of EXISTS, as `convert_ANY_sublink_to_join` and `convert_EXISTS_sublink_to_join` do. Upstream 1067 has PostgreSQL's shape now; its entry stays for `output,names`.

### 2.8 EXISTS and ANY sublinks: one conversion

- `1 IN (SELECT ... WHERE <correlated>)`: XX000. `convert_ANY_sublink_to_join` (subselect.c:1333) requires that the test expression contains Vars of the upper query. Add the
  test to `anyPullupConjunct`.
- `unnestInExpr` (`unnest.go`, gone) kept the body as one opaque input with one output column, though the correlated conditions left over read other
  columns of it: XX000, a panic, or silently `r3.a < r3.a`. Decline when the body is not flattened and conditions are left over.

**Done** (`readsOwnLevel`, for the uncorrelated form too). `1 IN (SELECT ...)` is a SubPlan now, as in PostgreSQL.
There were two conversions: the pull-up into the join tree, and `unnest.go` (4425 lines), which rewrote finished plans whatever the pull-up had declined. They decided differently about the same query,
so a sublink's fate depended on the shape of its FROM. **Done (P16-8)**: only `pullUpSublinksIntoJointree` (`jointreepullup.go`) is left, and it follows prepjointree.c and subselect.c:

- EXISTS: `simplifyExistsQuery` is `simplify_EXISTS_query` (no aggregate, HAVING, set operation, window, OFFSET, locking clause or WITH; a constant LIMIT > 0, ORDER BY, GROUP BY, DISTINCT and the target list are dropped).
  The condition must read the upper query and be free of volatile functions, the rest of the body must not read it. A FROM of plain relations and joins becomes leaves of the search; any other FROM is planned as one leaf that emits the columns that the condition reads.
- ANY, with every operator and for rows: the body becomes leaves if it is a simple query, otherwise one subquery leaf. A body that reads the upper query is a **lateral** leaf: `bms_union` of `convert_ANY_sublink_to_join`, here
  `RelOptInfo.lateral`, and its paths are parameterised by the relations that it reads, so that only a nested loop with these outside is possible.
- The body's own sublinks are pulled up in the body, also when they read the grandparent. An `x IN` or EXISTS in the ON clause of an inner join is one in WHERE (`takeInnerOnSublinks`), as in `pull_up_sublinks_jointree_recurse`.
- A sublink that is not converted is a SubPlan. Nothing else makes a join of it later, scalar sublinks included.

Wrong results that went with the second conversion: 11 of 725 forms of a sublink (a body with a FULL or LEFT JOIN, a function of an outer column in FROM, a row in IN, a keyless semi join); `from v, unnest(j.a) x where x = v.p` inside a body
compared text with int. Below NOT EXISTS a nested sublink was joined to the query outside, which removed rows that the anti join must keep. Two semijoins on the same column gave XX000, because a clause between their two inner sides was derived (`semiecderive.go`).
`testdata/selectitems/pulled_sublinks.sql` and `lateral_functions.sql` hold all of them.

What is different from PostgreSQL: a sublink in the ON clause of an outer join stays a SubPlan (PostgreSQL pulls it into the nullable side if it reads nothing else); a derived body inside a pulled body that reads the grandparent stays one; `NOT (NOT EXISTS ...)` is pulled up here and
not in PostgreSQL; a lateral FROM item written by the user stays outside the search, a semi join is then made above FROM; a lateral leaf is never part of a parallel plan; a semi join to a body that is unique per row is shown as `Nested Loop Semi Join` where PostgreSQL shows a plain Nested Loop.

### 2.9 The server ends the connection

    SELECT 1, k FROM (SELECT 3 AS p, 1 AS q, 1 AS k FROM (SELECT 1 AS p, r10.b AS k FROM t4 r9 JOIN t4 r10 ON r9.f<>r10.a) r8) r7
     WHERE EXISTS (SELECT 1 FROM t1 r14 WHERE r14.a=r7.k)

Two panics. `assertSearchedTreeNeedsNoReconcile` (`searchedtree.go:379`) resolves columns by *name* and compares; derived tables may repeat names, so the assertion is wrong and not
the plan. Delete it and the pass behind it for searched trees. The second, `createPlan: join clause references binding column n`, comes from the set of needed
columns: `addPulledBodyColumnNames` (`derivedpullup.go`) collects names of the pulled body, but the names inside a second, nested derived table are not in it, and an index-only or narrowed
input drops the column. In the trial, treating the set as unknown for nested bodies left 1 of 8 and 0 of 10; the one left has the nested table inside a
sublink. P18-4 of document 14 replaces names by resolved columns and removes the cause; until then use "unknown" for both.
A panic in planning should be an XX000 error of the statement and not the end of the session, whatever its cause.

**Done.** The assertion is deleted, and with it the whole by-name pass (`reconcileNLILayout`, `reresolve*ByName`), which had no other caller. The set of needed columns is not "unknown" for nested bodies but complete:
`collectPulledColumnNames` follows the bodies pulled up into a body, and `collectSublinkBodyNames` the derived tables in the FROM list of a sublink ("unknown" would have cost index-only scans).
`planPanicAsError` in `Plan` and `PlanSchemaOnly` makes a panic an XX000 error and logs the stack; it sits in the planner and not in the postmaster because PL/pgSQL, foreign keys and DDL plan from inside the executor.
With views in the generator (P16-13) the set was still incomplete for a whole row two derived tables down, the row of a subquery in a sublink, the names in a view used in a sublink, a UNION ALL with an alias list, and a
sublink in the condition of a pulled-up subquery. All are added. `fill` in `relfromjoinlist.go` also refused a column that nobody reads because another relation has a column of that name that is read.

### 2.11 The query of a view and the names of the statement

    WITH t1 AS (SELECT 1 AS a) DELETE FROM v                      -- v AS SELECT a FROM t2 WHERE a IN (SELECT a FROM t1): read the CTE
    SELECT (SELECT max(w) FROM v) FROM (SELECT 1 AS x) r          -- v AS SELECT length(x::text) AS w FROM t4 x: read r.x

The body of a view was planned with the CTEs and columns of the statement in sight. **Done** (`hideStatementScope`): in FROM, in a pulled-up view, and for the conditions and columns of an updatable view. The sublinks in the condition of
an updatable view stay subplans (`keepSublinks`), because the pull-up resolves their queries again, in the statement; PostgreSQL makes joins of them. A pulled-up view also reads no temporary table of the same name (`ViewCatalog`).
Names without a schema still follow the `search_path` of the session (P14-47).

### 2.10 The value map of a scalar sublink

    SELECT o.a, (SELECT o.b FROM l1 m WHERE m.a=o.a) FROM l1 o                          -- 1, 1, 1; PostgreSQL 1, 2, 3
    SELECT o.a, (SELECT m.y FROM dd m WHERE m.x=o.a) FROM l1 o                          -- x has duplicates: the last y; PostgreSQL 21000
    SELECT o.a, (SELECT 10/m.x FROM zz m WHERE m.x=o.a) FROM l1 o                       -- zz has a row 0: division by zero; PostgreSQL rows

Cause: for `Project(Filter(SeqScan, col = outer value))` `subqueryImpl` (`executor/expr.go:11419`) scans the inner table once into a map from key to value (`extractCorrSubqHashInfo` :11572, `buildCorrSubqHashMap` :11639). The target is
computed once per inner row, so a second outer reference keeps the value of the first outer row, and errors come from rows that no outer row asks for. A duplicate key overwrites the first. It concerns every size of table.
PostgreSQL has no such map for a scalar sublink. Change: admit only a plain column of the scan as target, and keep a mark for a duplicate key, so that the lookup raises 21000 "more than one row returned by a subquery used as an expression".
**Done** (`corrSubqValue`). A sublink with any other target runs once for each outer row, as in PostgreSQL. The generator still finds single queries with 21000 on one side only: the error then depends on which condition or join is evaluated first.
With the error, a sublink in an output that nobody reads must not run (`with.sql`: `SELECT q1 FROM (... (SELECT q2 FROM t_cte WHERE ...) AS t_sub ...) ss`). `removeUnusedOutputs` is the part of `remove_unused_subquery_outputs` for it: a subquery, view or
once-referenced CTE in FROM gets NULL for an output with a sublink whose name is nowhere else in the statement. A star or a use inside another subquery that is itself unread counts as read; section 4 of document 14 replaces it.

## 3. A join on the right side is planned as a subquery

    SELECT b.x FROM a LEFT JOIN (b JOIN c USING (x)) ON a.x=b.x                       -- 42P01; also c.x, b.*, c.*
    SELECT r2.b FROM t2 r1 JOIN (t2 r2 JOIN t3 r3 ON true) ON true WHERE r2.b<3       -- wrong rows: index condition on r1
    SELECT r1.a FROM t4 r1 WHERE EXISTS (SELECT 1 FROM t4 r2 RIGHT JOIN (t3 r3 JOIN t3 r4 ON r3.e=r4.e AND r3.a<r1.b) ON r2.a<r4.e)   -- r1.b is read as r2.b

Cause: `FromExpr{Base, Joins}` is a left-deep chain. The parser turns a join in parentheses on the right into `SELECT *` (`RangeVar.GroupedJoinUnaliased`,
`parser/support.go:176`). Consequences: a query level that does not exist (third query: the level of an outer reference is off by one); merged columns that hide
`b.x` (`groupedJoinBindings`, `planner.go:5272`, gives up for USING); the rule-based index choice `rewriteScanInputsWithSingleTablePredicates`
(`scan_input_rewrite.go`) that finds its scan by column name; no reduction of a RIGHT or FULL join deeper than the first link; "subqueries under an
outer join keep their parentheses" in the join test.

PostgreSQL: `JoinExpr{larg, rarg, quals, usingClause, alias, join_using_alias}` in the grammar, `transformFromClauseItem` (parse_clause.c) makes a namespace
item for each side; everything after recurses over it.

Change:

- `parser.JoinTree`: `FromItem` is a `RangeVar` or a `*JoinExpr{Left, Right FromItem, Type, On, Using, Natural, Alias, UsingAlias}`. `FromExprs` becomes `[]FromItem`. An
  accessor `chain()` gives Base and Joins for left-deep trees, so consumers can move one by one. About 100 places read `.Joins`; the main ones are `reduce_outer_joins.go`, `remove_self_joins.go`, `subquerypushqual_ast.go`, `derivedpullup.go`.
- `planFromItem` (`planner.go:4935`) recurses for the right side with the same `resolveContext`. An unaliased join adds no level and no binding of its own. The bindings of both sides are
  visible with their names; USING adds the merged names (`COALESCE` for FULL: done for the chain in `optimizer/joinusing.go`; before, the left column was overwritten). An aliased join hides the names inside.
- `extractSearchLeaves` walks both sides. `outerChainLink` already has `preserved` and `nullable` as sets, so nested links need no new data.
- `reduce_outer_joins`: port of `reduce_outer_joins_pass1/2` (prepjointree.c) over the tree. This gives FULL to LEFT to INNER at every depth.
- `rewriteScanInputsWithSingleTablePredicates`: the search chooses index paths; delete the pass, or run it only where no search ran, by relation and not by name. (Done: `findSeqScanOfColumn` follows the position of the column and stops at a nullable side.)
- Errors by `errorMissingRTE` (parse_relation.c:3739): `invalid reference to FROM-clause entry for table "b"` with the DETAIL for a name hidden by an alias. Today it is "missing FROM-clause entry".
- `JOIN ... USING (x) AS u` (`opt_alias_clause_for_join_using`) names only the merged columns (`scopeRel.usingAs`, `rangeBinding.usingAs`). `y.a` is ambiguous (42702) when `y` has two columns `a`: `(b JOIN c ON ...) y(a)`, a subquery.

**Done so far**: the output columns of a join. `analyzer.JoinColumns` lists them as `transformFromClauseItem` does, for the analyzer and the planner: `*` over several FROM items, the order of `NATURAL JOIN`, and the
three errors of USING. A view is stored as text with its `*`, so a view from before would have changed the meaning of its column names: `parser.StoreViewQuery` marks new texts, and a text without the mark keeps the old order.

**Then**: the parser keeps `FromExpr` and the synthetic `SELECT *`, unlike the `JoinTree` above: views store the text and about 100 readers of `.Joins` need no change. `RangeVar.GroupedJoin()` returns
the join behind parentheses without an alias, and everything that works on the tree of joins recurses into it: `planFromItem` with the bindings of both sides in one context, the special joins (`innerRels` for the
`inner_join_rels` part of `min_righthand`), the leaves of the search, `reduceOuterJoins` (now `reduce_outer_joins_pass2`, from the top down; RIGHT keeps its written sides), `checkLockedNullable` and the analyzer.
A FULL join, at any depth, still keeps the whole item out of the search. Outer joins under IS NULL are anti joins (section 8).

The analyzer has what a `ParseNamespaceItem` has (`analyzer/lateral.go`): entries that exist and are hidden, and entries that a LATERAL item sees and must not read (42P10, to the left of RIGHT and FULL). It checks
the names in ON; the types there are left to the planner. `(a JOIN b ...) j` is part of the query level like a join without alias.

Size L, about 1500 lines changed; views store the parse tree, so their deparse and stored form must be checked. Doing less (a list of names for USING) corrects only the first query. The risk is
in plans that change where FULL and RIGHT are now reduced: run the TPC plan captures.

## 4. tableoid and system columns of a missing row

`SELECT b.tableoid FROM a LEFT JOIN b ON false` gives the table, PostgreSQL NULL; also with FULL, `IS NULL` and `count(b.tableoid)`. `resolveTableoidForBinding`
(`planner.go:21321`) returns the constant `TableOidExpr`. In PostgreSQL it is a Var that the scan fills and the join sets to NULL.
Change: `rangeBinding.tableOidColIdx` exists for partitioned tables (`wrapWithTableoid`, :857). Use it for each relation on the nullable side of an outer join when the level reads its `tableoid`;
the constant stays for all others, so that ordinary plans do not get wider. `optimizer/foreignsearch.go` gives the same slot to a foreign scan, which knows its table. Document 14 (P18-4) later decides from resolved columns which level needs it; this task does not wait for that.
`b.xmin`, `cmin`, `xmax` in a join fail with 42703; the same slot mechanism as for `ctid` (`ctidColIdx`) serves them. Low priority, in the same task if cheap.

**Done**, without `xmin`, `cmin`, `xmax` (a scan has no side channel for them as it has for `ctid`, so they are not cheap). `addTableoidColumn` wraps the scan of a nullable relation if the statement names its `tableoid`. A foreign scan has the column itself
(`ForeignScan.TableoidColumn`), so that a remote join stays possible: postgres_fdw sends `CASE WHEN (r2.*)::text IS NOT NULL THEN oid END` as PostgreSQL does. The tables of a join in parentheses hand the column out of their subquery as they do `ctid`.
A wrapped local scan has no index paths, like one with `ctid`. `UPDATE ... FROM` and `DELETE ... USING` did not count the column that a partitioned table has always had: the columns of the tables after it were shifted, and `tableoid` was the parent's.

## 5. The level of an aggregate

| query (a has 3 rows) | goopg | PostgreSQL |
|---|---|---|
| `SELECT (SELECT sum(a.x) FROM b) FROM a`, b has several rows | 6 | 21000 |
| the same `FROM b WHERE false` | 6 | NULL |
| `SELECT (SELECT (SELECT count(a.x))) FROM a` | one row for each of a | one row |
| `SELECT (SELECT (SELECT count(b.x) FROM c) FROM b LIMIT 1) FROM a`, c has several rows | no error | 21000 |
| `SELECT x, (SELECT max(a.y) FROM b WHERE b.x=a.x) FROM a GROUP BY x` | `column ref y/1 out of range` | rows |

Cause: whether an aggregate belongs to an outer query is decided on the syntax: `exprAllAggregatesAreOuterRef` (`planner.go:12420`) compares aliases and takes unqualified names as local;
:10938 and `collectHavingSubqueryAggCalls` (:12092) look only one level down. An outer aggregate then replaces the whole subquery, FROM included.

PostgreSQL: `check_agglevels_and_constraints` and `check_agg_arguments` (parse_agg.c:307, :645): the level is the smallest of the Vars and aggregates in the arguments and FILTER, or 0
without any; direct arguments are only checked. The outer level then computes the aggregate, and the subquery reads it like an outer column (`Aggref` in `SS_replace_correlation_vars`).

Done (P16-9), in `optimizer/agglevel.go`:

- `aggLevel` is `check_agg_arguments`. The columns are resolved by name: first in the FROM lists of the SELECTs between, taken from the syntax tree (`analyzer.OuterScope.Enter`), then in the contexts of the levels that are planned already.
- `checkAggLevels` runs once for a statement, after the analyzer, and reports the errors, all 42803 (a nested CTE 0A000): nested calls; "outer-level aggregate cannot contain a lower-level variable in its direct arguments"; and per clause of the
  *owning* level ("aggregate functions are not allowed in WHERE", ...). GROUPING follows the same rule ("grouping operations").
- `ownAggCalls` collects the calls of a level from itself and from all subqueries below; they get a slot of its `Aggregate`. In the subquery `resolveOuterAgg` makes the call an `OuterColumnRef` to that slot, and the subquery keeps its FROM, WHERE and
  row count. The syntactic tests are deleted.
- A column of a grouped level that a sublink of its target list, HAVING or ORDER BY reads becomes the grouped column (`groupedOuterRef`), or "subquery uses ungrouped column "a.y" from outer query".

Deviation: the level is not stored in `parser.FuncCall`. The syntax tree is shared by the sessions of a prepared statement and by views; the level is computed again where it is needed, which costs a walk of the target list.
A sublink in FILTER (925) works like any expression, and EXPLAIN shows it below the aggregate. Entries 914 and 925 have the plan of PostgreSQL; the names in Output still differ.

## 6. UPDATE and DELETE

**Done** for UPDATE and DELETE (P16-11, P16-64): every target that a scan identifies has a `ModifyTree` (06 §6), a tree of one member for a plain table, and `changeTree.change` takes `ctid` and `tableoid`
from the plan's rows. There is no separate node `ModifyTable`: the nodes `Update` and `Delete` keep their names and carry the tree. A query with FOR UPDATE semantics is planned, and the LockRows is taken away from its top.
Only system catalogs and views with triggers still have the old loops. MERGE is P16-12. What follows is the state before, and the plan.

Local `UPDATE ... FROM`, `DELETE ... USING` and `MERGE` do not go through the join search. `planUpdate` (`planner.go:16787`) gives the executor a list of scans and one predicate;
`updateWithFrom` (`executor/operators_storage.go:8199`) and `deleteWithUsing` (:8829) test every combination. Without FROM, sublinks in WHERE stay SubPlans. Consequences:

- 3000 × 3000 rows, one equality: 1637 ms against 7 ms. It is quadratic. `WHERE EXISTS` with 3000 rows: 830 ms against 6 ms.
- `UPDATE d1 ... FROM d2, LATERAL (... d2.b ...)` fails with 42P01, as does a joined `USING` in parentheses or with a merged column (`DELETE ... USING d2 z JOIN t1 USING (a) ... RETURNING z.*`).
- EXPLAIN shows no join; conditions are evaluated for pairs that a join would not build, and errors in them are dropped (document 13 §2).
- Foreign targets have a second planner path, `planForeignChange` (`foreignmodify.go:287`), and `targetJoinsSafe` (now deleted) stopped pushdown below outer joins and pulled-up subqueries because of the
  wrong rows of §2. That is the whole reason of `dmljoin`.

PostgreSQL: `preprocess_targetlist` (preptlist.c) adds the row identity to the target list; the statement is planned as a query; `ModifyTable` changes what the subplan returns.

Change, as document 13 §6 describes it, with a division between the two documents:

- **Here (P16-11)**: the node `ModifyTable{Op, Targets, Child, Set, Returning, TableOIDCol, IdentCols}` for one local target without children, and the row functions `updateRow` / `deleteRow` cut out of the loops. P14-14 is merged into this task
  (document 15 §2): **document 10 §13 is the specification of the recheck** and of `planChange(target, setExprs, from, where)` in `optimizer/planchange.go`, which generalises what `planForeignChange` builds and serves both kinds of target. Its list entries and tests move along.
- `Set` is the projection of the new row and stays in the node. After a recheck NEW is computed **again** from the newest version of the target and the marked rows of the others; a finished new row from the child would write back old values.
- Needed before: P14-1, P14-7b (junk `tableoid` and `ctid`), P14-7c, P16-5, P16-7, P17-1. Afterwards: P14-15, P16-12 (MERGE) and P17-10 build on the node.
- **Document 13 (P17-10)**: trees of tables: Append below, `tableoid` as junk column, foreign members, `ModifyTree` removed.
- A row that is matched twice is changed once: the first row of the child wins, the others see their own command's change (`TM_SelfModified` in `ExecUpdate`, nodeModifyTable.c). Then the order of the plan decides *which* partner
  is used. This is unspecified in SQL, but tests of goopg may depend on the present nested order.
- READ COMMITTED: after waiting for a concurrent change, `EvalPlanQual` runs the child again with the new version of the target and the rows of the others fixed. goopg has it for LockRows (`rowRecheck`, `executor/epq.go`; `epqplan.go`); the loops have
  their own version (:8619). Use the former, as document 10 §13 says. This is the riskiest part: run the isolation tests `eval-plan-qual`, `eval-plan-qual-trigger`, `merge-*`, `update-locked-tuple`, `partition-key-update-*`.
- The subplan must not see changes of its own command (snapshot and command id). Keep collecting the target rows first where the present code does; remove this when a test for the Halloween case passes without it.
- MERGE: `transform_MERGE_to_join` (prepjointree.c) makes a LEFT, RIGHT or FULL join. Same node, third step; most of `operators_merge.go` (1253 lines) remains for the actions.

Size: L, about 1200 lines for UPDATE and DELETE, 500 for MERGE. The factor in time and three failing statements justify it.

**`targetJoinsSafe` is deleted** (P16-7): the server joins the target with subqueries, views and outer joins of FROM. What remains different is the number that a pulled-up subquery takes, and a condition of WHERE on the
nullable side (`s.d IS NULL`), which stays above all joins and keeps such a statement from being sent whole.

## 7. Plans: conditions and constants

| difference | cause in goopg | PostgreSQL | change |
|---|---|---|---|
| conditions on the outer row are tested for each row of the subquery instead of above it: `WHERE l.a+x.id<0 AND l.b>5` | `isPseudoconstantConjunct` (`pseudoconstant_gate.go:127`) refuses outer references on purpose, because goopg's Result evaluates its condition only at Open | `create_gating_plan` (createplan.c:1022); nodeResult.c tests again after a rescan with changed parameters | after §2.1 these are parameters: admit them; `resultOp.Rescan` resets the test |
| HAVING with an InitPlan only stays above the grouping | `havingClauseMovable` (`havingtowhere.go:95`) works on syntax and refuses every sublink | planner.c:1159: `contain_subplans` is false, an uncorrelated EXISTS is a Param by then; without an empty grouping set it moves to WHERE | admit uncorrelated EXISTS and scalar sublinks; the gate above then makes `One-Time Filter` |
| `x.a=y.a AND x.a=$1\|4`: y gets `a = x.a` | only written equalities take part in `inferTransitiveEqualities`; `foreignConstantClasses` (`foreignclause.go:87`) is right but only for foreign tables | `generate_base_implied_equalities_const` (equivclass.c): every member against the constant, no pair | make it the general rule |
| `l LEFT JOIN y ON l.a=y.id+100 WHERE l.a=1`: y is not restricted | the constant is carried only for columns | `reconsider_outer_join_clauses` (equivclass.c:2135), any expression | extend `deriveOuterLinkConstants` to expressions |
| `a=1 AND a=2` is executed | no check of contradicting constants | `generate_base_implied_equalities_const` makes `2=1`, which folds to false | P17-6 of document 13 |
| `EXECUTE j(2)` keeps `$1\|4` | expressions over parameters of a custom plan are not folded | `eval_const_expressions` with `boundParams` | fold after parameters are substituted; with document 11 |

**Done (P16-13)**, the first four rows.
- Gate: a conjunct that reads only outer rows is a `One-Time Filter`. goopg opens a subplan again for each outer row, and the Result tests its condition at each Open.
- HAVING: a conjunct with an uncorrelated EXISTS or scalar sublink moves to WHERE. The sublink is planned on its own to see that it reads nothing of the query (`standsAlone`), and a second time in its new place.
- `constantClasses` is the rule for all statements, with expressions as members and with the columns of outer queries as constants. `semiConstantClasses` runs it again with the conditions of semijoins.
  A semijoin whose condition is gone this way is not reduced to an inner join, because `innerrel_is_unique` has no clause to look at.
- `deriveOuterLinkConstants` takes expressions and removes the ON condition also when no other is left. A condition of ON without relations is held at the join; one that is constant FALSE makes the nullable side empty (`dummyRelResult`).
- In the body of an EXISTS the column of an outer query is no constant. `existsToAny` can hash a body with one outer reference only, and copies of the reference would leave a subquery that runs for each row (TPC-DS Q10 and Q35 when their
  outer reference went below the join). PostgreSQL plans both forms and takes the cheaper one (`AlternativeSubPlan`).

Left: the last two rows; a sublink that reads only outer rows is a SubPlan, in PostgreSQL an InitPlan of the subquery.

**Virtual generated columns (P16-46, done).** goopg stores them for local tables, and a condition read the stored value: it was estimated by statistics that PostgreSQL does not have, and a constant column was not folded. `expandVirtual` (`virtualcolumns.go`) puts the expression into WHERE and ON conditions when they are resolved, as `expand_virtual_generated_columns` does.
- Where an outer join can replace the row by NULLs, the column stays unless its expression is strict for a column it reads; PostgreSQL has a PlaceHolderVar there, and the stored column is one. A condition with the whole row keeps the column too, since a NULL row is known by its columns.
- Targets, GROUP BY, ORDER BY and RETURNING still read the column, so EXPLAIN shows its name there.
- An index on an expression serves no condition in goopg yet, neither `a * 2 = 20` nor the virtual column that stands for it.

A `security_barrier` view is flattened, but its own condition is still tested first: with a cheap leaking function goopg showed no hidden row, in WHERE, in ON or below a join.
The difference is the missing `Subquery Scan` and the condition order by `security_level`. PostgreSQL does not flatten such a view (`is_simple_subquery`, prepjointree.c) and pushes only leakproof conditions (`qual_is_pushdown_safe`, allpaths.c). Do that:
the view flag exists (`planState.viewBarrier`), the pull-up in `derivedpullup.go` tests it, and `subquerypushqual_ast.go` needs `contain_leaked_vars`. The present order is luck of the cost sort and must not be relied on.

## 8. Plans: joins, sorts, upper relations

**Query order and merge joins (P16-18, first part done).** The keys that the query wants lose those that repeat an equivalence class (`pathkeyUsefulness.dropRedundant`, make_canonical_pathkey). A foreign relation or join gets them in its own columns (`searchCtx.queryPathkeysIn`, find_em_for_rel); a member that an outer join separates from the key does not count, and if the search does not know all keys (`queryPathkeysCut`) no sorted foreign path is offered. Semi and anti joins have merge paths, except the null aware anti join of NOT IN, and merge keys follow the query's order and direction (`selectOuterPathkeys`). Left: the merge join returns NULL keys last, so an order with NULLS FIRST above an outer or anti join sorts; no Merge Right Anti Join; an IN list that returns an expression is not made unique (`createUniquePath` takes columns only).

**Subqueries and views below an outer join (P16-78, two parts done).** An operand of a join chain is pulled up (`derivedpullup_chain.go`) if its outputs are plain columns: these are NULL where the relation is, so that no PlaceHolderVar is needed. The joins of the body take the place of the operand in the parse tree, each relation under a name that nobody can write, and ON clauses are rewritten to these names; RTIDs, sizes, joinlist and special joins come from the chain as usual. PostgreSQL has a FromExpr with the body's WHERE clause below the join. Here the clause goes to the lowest join where it means the same (`operandAt`): an inner join of the body or above it, the outer join that makes the operand NULL (`a LEFT JOIN (b WHERE q) ON c` is `a LEFT JOIN b ON q AND c`), or the statement's WHERE; below a FULL JOIN it is a filter of the scan. Outer joins are reduced before, over the item as written.

**EXISTS and IN on the nullable side (P16-78, second part done).** A sublink that a pulled body has in its WHERE clause goes with the clause, so below an outer join it is in an ON clause then. `a LEFT JOIN b ON p AND EXISTS (c)`, where the sublink reads b only, is `a LEFT JOIN (b SEMI JOIN c) ON p` (pull_up_sublinks_jointree_recurse); so are such clauses as written, and those of the inner joins below an outer join (`onsublinks.go`). The leaves of the sublink go into the part of the joinlist that has that side, and become part of the hands of the outer joins that have it (`growSides`); a condition of the sublink is held back by outer joins inside that side only. The plan as written keeps the clause as a SubPlan, for the case that the search gives up; the search leaves out what `jtPullup.onPulled` names.
Differences from PostgreSQL: the leaves join their part without counting for join_collapse_limit; since the leaves of one part have to follow each other in the numbering and those of sublinks come last, only the last part of a joinlist can have some, so a body with a sublink is not pulled up below a FULL JOIN or into a query with more relations than join_collapse_limit, and stays a subquery with its own semi join.
A view with a sublink in its WHERE clause is not pulled up, neither below an outer join nor from a plain FROM list: a sublink is planned after the owner of the view is forgotten.

Not pulled up: the whole row of a subquery that can be NULL, a sublink outside the WHERE clause of the body, USING and NATURAL, statements that lock rows, a WHERE clause over several relations without an inner join below a FULL JOIN. For the rest `pushForeignSubqueries` still makes up if one server can do the whole FROM list.

**Expressions as outputs of a subquery below an outer join (P16-78, third part).** `a LEFT JOIN (SELECT k, coalesce(w, 0) AS w0, true AS linked FROM b) s ON a.k = s.k`: `s.w0` and `s.linked` are NULL in a row of `a` without a partner, but `coalesce(b.w, 0)` and `true` are not. PostgreSQL wraps such an output in a PlaceHolderVar when it pulls the subquery up (`pullup_replace_vars_callback`): the expression is computed at the lowest join or scan that has its relations (`ph_eval_at`), and goes up as a column that outer joins replace by NULL (`phnullingrels`).

No PlaceHolderVar is needed, here as there, if
- no outer join around the subquery can replace it by NULLs; the expression takes the place of the reference;
- the expression reads a column of the subquery and has only strict functions and operators: with the column it becomes NULL itself. A cast to a domain does not count as strict here, since the domain can refuse NULL (PostgreSQL raises that error for rows without a partner);
- the query never reads the output.

*Representation.* A value of the plan is a column of a scan or an expression over columns. A scan with computed columns would need a change in every scan node, in their indexes, partitions and remote queries. Instead the expression is computed where it is read, and NULL comes from a *marker*: `CASE WHEN m.tableoid IS NOT NULL THEN e END`, a `CaseExpr` with the flag `PlaceHolder`. `m` is a table of the subquery's body that no outer join of the body itself can replace by NULLs, if possible one that `e` reads. `tableoid` is never NULL in a row of a table, whatever its columns have, so the marker also holds for `ON true`, below a FULL JOIN and for keys that are rows. (A column that the ON condition needs to be not NULL is no marker: `ROW(1, NULL) = ROW(1, NULL)` is true, but the row is not `IS NOT NULL`; and an operator of a user can accept NULL.) The type, typmod and collation of the CASE are those of `e`.

*Why this is the same value.* Let `L` be the lowest join that can replace the subquery by NULLs. If a row above `L` has a row of the subquery, `m.tableoid` is not NULL, and `e` over the same columns has the value that it has at the scan; `e` is not volatile. If it has none, `m.tableoid` is NULL and so is the CASE, whatever joins are above. That does not depend on the order of the joins, nor on the type that `L` has in the end.

*Where which form is used.* In the ON condition of `L` and of joins below it the reference is `e` itself (`varnullingrels` is empty there), above `L` it is the CASE. The condition of a FULL JOIN has to compare the two sides, so an output that is not strict or reads no column has the CASE there too (`REPLACE_WRAP_VARFREE`). Each level of nested subqueries does this for its own chain: `chain` returns the outputs of a body as they are above its joins, and whether an output of the next level needs a CASE is decided by what it stands for, not by its text: `NOT s1.flag` with `flag` a constant needs one, `s1.x + 1` with `x` a column does not.

*Foreign joins.* postgres_fdw does not send a join if a PlaceHolderVar is evaluated strictly inside it (`foreign_join_ok`): of `a LEFT JOIN s` two scans are sent, and the shards are joined one by one if both sides are partitioned. goopg could send the join and compute the CASE from the fetched columns, but keeps the rule for equal remote SQL (`searchCtx.holders`). A place holder counts if something above `L` reads it, with the relations of `e`, or of the whole subquery if `e` reads none; PostgreSQL's `ph_eval_at` also has the outer joins of the body that can make these columns NULL. An expression with a place holder is never sent. The marker of a table that the server joins is not fetched: it is known here (`ForeignScan.Known`).

*LATERAL.* A LATERAL operand of an inner or a left join is pulled up like the others. While its names are replaced it sees, from the inside out, the operands on its left (`outerNames`), those of a pulled subquery through its outputs, with the CASE if a join between can replace them by NULLs. A condition of its WHERE clause, or of an inner join in it, that reads such an operand goes to the ON clause of the join with it (`placeLateral`, the `postponed_oj_qual_list` of `deconstruct_recurse`), over several levels only if no outer join is between. An output that only reads operands outside is not NULL by itself, so it gets the CASE below a LEFT JOIN. PostgreSQL makes such a value inside the subquery's scan and is thus bound to a nested loop; here it is computed above, and a hash join stays possible.
Not pulled up: the subquery if the ON clause of an outer join inside it reads an operand outside. If one operand of a chain fails, the FROM clause is planned without pulled-up operands (`planFromClause`).
*What the text above relies on.* FOR UPDATE and the targets of UPDATE and DELETE are not pulled up into a chain (`simpleDerivedPullupBody`, `admitsChainPullup`), so EvalPlanQual never computes a CASE of a relation that it replaces.

*Differences that remain*, in plans only:
- If a condition above already makes an inner join of `L`, no CASE is needed. PostgreSQL wraps before it reduces outer joins and keeps the PlaceHolderVar, so that it does not send such a join; goopg can send it.
- `ON a.k = s.k AND s.linked WHERE s.linked IS NULL` becomes an anti join; in PostgreSQL only a column can do that.
- The list `Output` of the scan shows the columns, not the expression.
- An expression that raises an error, for a row without a partner, raises it in PostgreSQL's scan and not here. That is also so for a cast to a domain that refuses NULL, which PostgreSQL computes above the join.

*Not done.* A body without such a table (only subqueries, functions, VALUES, or both sides of a FULL JOIN), and a row of a subquery that can be NULL: the subquery is kept if the query names the output.

**Anti joins of outer joins (P16-80).** `reduceOuterJoins` makes an anti join of a LEFT, RIGHT or FULL join when a condition above says IS NULL of a column that the join condition needs to be not NULL, as reduce_outer_joins does. For a pulled body the conditions above are those of all queries above it. In PostgreSQL such a join still has its nullable side in its target list, as NULLs, while the anti join of NOT EXISTS has not. Here the plan has a LEFT or RIGHT join with `Join.NoMatch`, which returns the rows without a match only, and `SpecialJoinInfo.NullsInner` says it in the join search: costs, sizes and the legal order are those of JOIN_ANTI, the columns those of JOIN_LEFT. So the conditions on the nullable side alone go to its scan, its relations take part in the search, and it is joined partitionwise. It is never sent to a foreign server, as in postgres_fdw. All IS NULL tests of columns of the nullable side are dropped, also those that did not make the anti join.

Left: PostgreSQL has a merge right anti join, for NOT EXISTS too (P16-81).

**FULL joins (P16-10, done).** They took no part in the search: always a merge join or a nested loop, wide inputs, and `a FULL JOIN b ON a.a<b.id` returned rows where PostgreSQL has 0A000. Now a FULL join is a special join as any other
(`JOIN_FULL` in `make_outerjoininfo`), its two sides are a problem of their own (`deconstruct_recurse`), and hash and merge paths are offered in both directions. 0A000 is raised when no path was found.
- A WHERE condition above a FULL join, or one that reads the nullable side of any outer join from inside a semijoin, is a `delayedQual`: it waits for the outer join that `required_relids` names.
- `joinSearch` gives a finished problem to the enclosing one as one item with one plan. For a foreign join the item keeps the `FdwRelContext`, so the join above can still be sent. It does not keep the other paths: a merge join above a FULL join sorts, where PostgreSQL finds an ordered path of the lower relation (320).
- Constant TRUE conditions of ON are dropped before the search looks at the link.
- Identity 3 needed no code: the search has min and syn hands but no outer-join numbers in its relids, so both orders are legal from the hands alone, and the condition keeps its place. Seven plans were compared with PostgreSQL's.

**User-defined operators as join clauses (P16-45, done).** `restrictInfo.isEquijoin` knew the built-in `=` only, so after P16-10 a FULL JOIN on a user-defined `=` had no path at all and failed. As in `check_mergejoinable` and `check_hashjoinable`, an operator is now mergejoinable if it has MERGES and is the `=` (strategy 3) of a btree family, and hashjoinable if it has HASHES; its function must not be volatile. (`joinableOperator`, `optimizer/operator_call.go`.) What follows from that depends on its function, because goopg sorts and hashes with its own functions, not with the support functions of a family:
- The function of a built-in `=`, or an alias of one (`LANGUAGE internal AS 'int8eq'`): the clause becomes that `=` on the operands as they are stored (`joinableEqualities`), without merge joins (`BinaryOp.NoMerge`) or hash joins (`NoHash`) if the operator does not allow them. This needs the operator to be named `=`, since EXPLAIN prints a key with that name, and is not done in a query with foreign tables, where the operator has to be sent.
- Any other function: a FULL JOIN runs as a nested loop (`fullJoinByLoop`), where PostgreSQL has a merge or hash join; the rows are the same. PostgreSQL fails if the family has no comparison function ("missing support function 1"); goopg runs the join.
- An operator without MERGES and HASHES gives 0A000 as in PostgreSQL.

`ALTER OPERATOR FAMILY` and `CREATE OPERATOR CLASS` can add members to a built-in family. These members belong to one database (`AmOpMember.DBOid`). User-defined base types are lost at a restart (P14-38), and with them the operators on them; `TestPort_JoinableOperators` tests the restart with operators on built-in types.

Left: 3294 (name of a whole row in EXPLAIN), 3304 (partitionwise, document 13), 569 (a derived table inside a derived table below an outer join is not flattened).

**Memoize.** Done for every inner path that PostgreSQL caches (`get_memoize_path`, joinpath.c:675): index and bitmap scans, an Append of them, foreign scans, and LATERAL subqueries and functions. `memoizeCacheKeys` takes the keys from the parameterised conditions of the path and from the
lateral references of the leaf. PostgreSQL's refusals are kept: SEMI and ANTI joins without a unique inner side, volatile functions, a unique inner side whose condition is not completely parameterised. `Cache Mode: binary` for lateral references and for operators that do not hash.
A LATERAL item outside the join search gets its Memoize from `memoizeLaterals`, by cost. The probe of an index join stays fused with its cache (`InnerMemo`); every other inner side has a `memoizeScanOp`. The cache may use `work_mem * hash_mem_multiplier`, as the planner counts.
Differences: a LATERAL subquery with a volatile function is not cached (PostgreSQL looks for volatile functions in the `reltarget` of the leaf, which has only the columns of the subquery, and so runs the function once per key), and EXPLAIN ANALYZE has no "Memory Usage".

**Parameters of an outer relation.** A parameterised path for a *join* relation does not exist for foreign tables, nor for subqueries whose body reads the outer relation below an outer join (1100, 4051).
`get_joinrel_parampathinfo` (relnode.c) and `reparameterize_path` for appends. The wrapper's part is there: `GetForeignJoinPaths` gets the required outer relations in the `FdwRelContext`; `foreignparam.go` calls it as for base relations. Size M.

**Sorting what is sorted.** `SELECT DISTINCT a ... ORDER BY a` and `row_number() OVER (ORDER BY a)` put a Sort above an index scan with that order. `distinctCandidates` (`distinctpaths.go:282`) and the window step (`planner.go:9850-9900`) work on one finished input
node. PostgreSQL loops over the whole pathlist and adds a sort only if `pathkeys_count_contained_in` fails (`create_final_distinct_paths` :5043, `create_one_window_path` :4620, planner.c). Change:

- one function `sortedInputs(rel, keys)` that returns for each kept path itself, an incremental sort or a full sort, used for grouping, DISTINCT, windows and ORDER BY;
- the pathkeys of windows and DISTINCT must be among the `query_pathkeys` (`standard_qp_callback`), or the search drops the ordered path. `setQueryPathkeys` has the place;
- `LIMIT` over DISTINCT then gets `Unique` over the index scan without another change.

Size M. Entries: scan "DISTINCT and window functions sort what is sorted", the plan part of 271, 649, 657, and upper `LIMIT 2` (4).

**Join order at equal cost** (548, 1398, 1419, 1449, dmljoin "put together in another order"; 1368 and 1547 write another member of the class). Causes, in the order to look at them: the sides of a semijoin (1419 is another tree since the inner EXISTS joins
the outer list), `t3 LEFT JOIN (t2 LEFT JOIN t1)` against `(t3 LEFT JOIN t2) LEFT JOIN t1`, which is identity 3 of the optimizer README with `commute_above_l/r` in `make_outerjoininfo` (missing in goopg's `SpecialJoinInfo`), and the order in which pairs are tried. After P16-7, P16-8 and P16-10
548, 585, 1398, 1419 and 1449 still differ, with the same relations and conditions in another order. In 1473 a semijoin lies on each side of a LEFT JOIN; goopg sends one statement too, with the preserved side's semijoin below the LEFT JOIN instead of above it, because the tree of `pushForeignSubqueries` is not searched. A semijoin is not sent if a join above it can use a column of its inner side (`semijoin_target_ok`; for the members of an equivalence class `classReadAbove`): 1489 is a local semijoin of two foreign joins.

**What the server can group.** `groupForeign` (`foreignupper.go:310`) offers finished plan nodes to `GetForeignGroupingPaths`. PostgreSQL calls `GetForeignUpperPaths(root, stage, input_rel, output_rel, extra)` for each upper relation; a partitionwise child grouping needs it per child. Replace the two calls by one with the stage; the
relations exist (`upperRels`). Together with P17's partitionwise aggregation. In the wrapper (`rexpr/resolve.go`):

- `aggregate()` :1172 refuses hypothetical-set aggregates and more than one direct argument. Resolve the direct arguments, then the sort columns; for kind `h` unify each direct argument with its sort column as `ParseFuncOrColumn` does (`unify_hypothetical_args`, parse_func.c). Deparse writes them correctly already. (929, 934)
- the direct argument of `percentile_cont` needs the implicit cast to float8, which `functionArguments` adds. (929)
- VARIADIC: the aggregate of 959 is `VARIADIC anyarray`. `collectVariadic` builds the array, but the statement is not pushed; the cause was not traced (candidates: the polymorphic type in `funcCandidate`, or that `ALTER EXTENSION ... ADD AGGREGATE` does not make it shippable). An explicit `VARIADIC array` must be kept in `AggregateCall`. (959)
- 848, 858, 1088 and 1147 have the same plan. They differ in repeated or unused columns and names: document 14. So do all `group` entries but 872 (constant group key: PostgreSQL drops an InitPlan key as redundant, `groupkeyconst.go` does not).

**The rest.** `lock` (573): one scan returns the rows and the LockRows node with whole-row marks is missing; it appears when `rowCopies` counts marks of subqueries (`foreignsearch.go:299`). `epq` (713 and others): the recheck plan is right, and differs in join order and columns; compare again after P16-9 and document 14; until then their reason is `join`.
`ORDER BY` an expression that a view computes: the pathkey is the view's column and not its expression; expand it when the view is flattened (`setQueryPathkeys` runs with `ctx.pulledDerived` known). A hashed subquery is planned before its use is known: `subplan_is_hashable` (subselect.c) decides after planning in PostgreSQL too, but on
the columns that the outer query needs; P18-5. "Another scan order": which side starts first follows from the plan; what then remains is a test matter.

**Permissions (P16-16, done).** Before, each scan checked for itself when it opened, so `SELECT s2.a FROM s2, s1 WHERE false` and `EXPLAIN` of any query succeeded without rights on s1, a scan type could be forgotten (the bitmap scan was, and returned rows), `MERGE` and `UPDATE ... WHERE` missed rights,
and a right on columns counted for nothing. PostgreSQL checks all `RTEPermissionInfo` in `InitPlan` → `ExecCheckPermissions` (execMain.c:582). Now `optimizer/permissions.go` lists the relations with the role, the bits and the columns, the top node of the plan carries the list, and `LockPlan`, which every execution
passes, checks it (`executor/permissions.go`), in EXPLAIN too.
- The list comes from a pass of its own over the statement as parsed, not from the planner's resolver: the planner rewrites the statement (views, sublinks, CTEs, dropped joins) before it resolves names, and resolves some of them several times. The pass resolves names only. One that it cannot resolve counts as a whole-row reference to every relation in sight, so a gap refuses and does not leak.
- System catalogs: everybody may read the virtual ones, nothing more. Only a superuser writes a system catalog, whatever was granted (`pg_class_aclmask_ext`; `aclObject.superuserOnly`), and nobody truncates one. A system view, a virtual table here, is refused as a view that cannot be updated, except `UPDATE pg_settings`. `LOCK TABLE` needs the rights of `LockTableAclCheck`, below a view those of its owner. `TestPort_RelationPermissions` compares each relation of `pg_catalog` and `information_schema`, and each kind of user relation under each grant, with PostgreSQL 18.3. The first version let every role write the virtual catalogs.
- The role of an entry is *empty* for "the user who runs the statement" (`checkAsUser` = 0) and is filled in at the check, since a plan in the cache is shared by all sessions (document 15 §7) and `PREPARE; SET ROLE; EXECUTE` must go by the new role. Relations inside a view carry the view's owner, whom a superuser too is checked as.
- The checks in the scans stay for a plan that is opened without `LockPlan` (tests do), and are skipped otherwise (`Context.permsChecked`).
- Rights on columns count now, so a column `GRANT` checks the grantor (`grantableColumnPrivs`). A right on a system column (`GRANT SELECT (tableoid)`) is not stored, and refused.
- `MERGE` marks its names by the clause: an INSERT sees the source only. A CTE that nothing refers to asks for nothing.
- Row security is not part of this: goopg stores policies and does not apply them.

**Permissions of DDL (P16-24).** Statements that change objects had almost no permission checks. The first part covers
roles and databases, which the grammar does not have: `postmaster/role_stmt.go` parses the option list of `CREATE` / `ALTER ROLE`
from tokens (before, options were looked for in the text, so a password with ` superuser ` in it made a superuser) and holds
the rules of `commands/user.c`; `postmaster/database_perm.go` those of `commands/dbcommands.c`. A role that a
`CREATEROLE` user creates is granted to that user with the admin option by the bootstrap superuser, as `CreateRole` does; without
that the user could not alter it. Roles that an older version created this way have no such grant: a superuser has to
give it (`GRANT r TO creator WITH ADMIN OPTION, INHERIT FALSE, SET FALSE`). PL/pgSQL hands text that the parser refuses to
`Context.CompatDDL`, and reports a syntax error for the rest; before, `EXECUTE` dropped it without a word.

The second part covers all other objects. `executor/ddl_permissions.go` checks a statement before it looks at anything else, so that a
missing right is reported before a missing column or a dependency: ownership (`check_object_ownership`), `CREATE` on the schema or
database, the rules for a new owner, and for everybody that system catalogs stay as they are. An object that does not exist is left to
the statement. `REINDEX`, `CLUSTER`, `VACUUM`, `ANALYZE` and `CHECKPOINT` check in their operators, a foreign key where it is made
(`REFERENCES` on the referenced columns), GRANT on a type, database or parameter through `restrictOldGrant`. Internal work runs as
the bootstrap superuser, or below this check, and is not affected.

- Collations, conversions, text search objects, aggregates and extended statistics now record who creates them. Those from an older
  version belong to the bootstrap superuser, as before.
- Unqualified collations, conversions and text search objects still go to `public`, whatever `search_path` says; the check is on
  `public` too.
- Statements that goopg accepts without doing anything are not checked: `COMMENT ON` a database, role, tablespace, language, event
  trigger, publication, subscription, operator, conversion or text search object, `ALTER MATERIALIZED VIEW ... RENAME` / `SET`,
  `ALTER OPERATOR`, `GRANT ON TABLESPACE`. Whoever implements one adds its check.

The answers in `testport/testdata/permissions/*.txt` come from PostgreSQL 18.3
(`go test -run TestPort_DDLPermissions -args -permissions-oracle <dsn>` writes them).

## 9. Violations of the coupling rule

The core has rules for "a foreign table is present" where PostgreSQL has none. All are corrections that belong to every statement:

| place | becomes |
|---|---|
| `keepWrittenSides`, gate in `reduce_outer_joins.go:219` | general (2.6), then removed by §3 |
| `foreignClausePlaces` | done: `placeHeldClauses`, for every statement (2.4) |
| `semiAcrossOuterJoin` | done: `MinLefthand` and `readsNullableSide` (2.4) |
| `foreignConstantClasses`, `joinsearchseam.go:695` | general (§7), done: `constantClasses` |
| `targetJoinsSafe` | removed (§6, done) |
| `planForeignChange` beside `planUpdate` | one path (§6) |
| `FdwUpperRoutine` with finished nodes | `GetForeignUpperPaths` per stage (§8) |

`addForeignJoinPaths` (`foreignjoin.go:113`) is called at the place of `add_paths_to_joinrel` and is right as it is.

## 10. Tests

- `internal/testport/join_semantics_test.go` (P16-1): the queries of §1 to §5 on local tables, compared with a PostgreSQL 18.3 that the test starts. Every query runs under seven settings of `enable_*`.
  An entry marked `known` still differs under one of them; the test fails when it no longer does, so the mark goes with the defect. P16-1 began with 59 marks.
- §2.0 and §2.10 with their tables, each query also under `enable_hashjoin` and `enable_mergejoin` off, and with `enable_bitmapscan` off.
- The generator as a tool, `scripts/join-fuzz.py`, as described below. Not in a gate, since it needs a PostgreSQL. Each task of §2 and §3 runs seeds 1 to 6 with and without the large table before and after, and records the counts. The goal after P16-7 is zero of 20,000.
- Every task that touches the planner: `scripts/tpch-spotcheck.sh`, the TPC-DS SF0.25 gate, TPC plan captures. Row counts alone do not show a plan change.
- Isolation tests for §6, the regression cases `join`, `subselect`, `aggregates`, `update`, `merge`, `rowsecurity`, `privileges`: the number of differing lines must fall.

### The generator

`scripts/join-fuzz.py [--setup] GOOPG_PORT PG_PORT`, Python without libraries; one persistent `psql -X -q -At` per server with `VERBOSITY=verbose` and `statement_timeout` 5 s (1 s for PostgreSQL, whose slow queries are discarded). A query ends with `\echo` of a counter; end of file means a lost connection, and the session is opened again, with a pause and a limit.
PostgreSQL can be lost too: the oracle is an assertion build and aborted three times (two assertions, `execUtils.c:648` and `pathkeys.c:1268`), each time on LATERAL over a UNION ALL. Discard such a query and wait for the recovery, or use `NO=union`.

- **Tables**, analyzed, all but t0 and t5 with 4 to 6 rows and NULLs: `t0(a,b)` empty; `t1(a primary key, b, c)`; `t2(a, b, d not null)`, index (b,a); `t3(a unique not null, e)`; `t4(a, b, f)`, index (a). With `BIG=1` also
  **`t5(a primary key, b, c)`, 3000 rows**, `b = nullif(i%50,7)` with an index, `c = nullif(i%7,3)`: small outer sides then take an index on it. At most one t5 in a query, or it runs into the timeout.
  `t6(a, b, g, h)` has the generated columns `g` (stored) and `h` (virtual); v10 has a check option, v11 is a view on t6 with a sublink.
- **DML** (`DML=1`): UPDATE, DELETE, INSERT ... SELECT and MERGE on the tables and through views, with RETURNING, each as `begin; ...; select from the table; rollback`. A statement whose result depends on the order of the joined rows says nothing:
  with a second item in FROM the generator writes only values of the target, and RETURNING shows only the target.
- **Grammar**: random and recursive. A node is `N(parts, alts)`: parts are texts and nodes, alts are simpler replacements (`true` for a condition, one side for a join, `1` for a value, nothing for a WHERE).
  - FROM: 1 to 4 relations split at random; inner, LEFT, RIGHT, FULL; a right side of several relations in parentheses; ON is a comparison of both sides plus random conditions. A relation is a table, a derived table (plain, DISTINCT, GROUP BY with HAVING, a set operation), a view (v1 to v11), a function (`generate_series`, `unnest` of two arrays) or LATERAL; it can have an alias list, and conditions and values can read its whole row.
  - With `BIG=1` half of the joins inside a sublink or LATERAL have a key that **mixes a sibling and an outer column**: `s.a = i.a + o.a`.
  - A query can have a set-returning function in the select list, or only in ORDER BY. Rows are compared with rows (`=`, `<`, IN, `.*`).
  - Values: columns, constants, `coalesce`, `+1`, scalar sublinks (an aggregate, an aggregate of outer columns, `ORDER BY 1 LIMIT 1`, and with `BIG=1` a bare `SELECT value FROM t WHERE t.x = outer` without LIMIT, where the value may read the outer row: §2.10).
  - Conditions: comparisons, IS NULL, IS DISTINCT FROM, AND, OR, NOT, EXISTS, IN, NOT IN, ANY, ALL; in sublinks half of the WHERE conditions compare with an outer column.
- **Verdict**: PostgreSQL first. An error there other than 21000 discards the query. Then sorted rows are compared; two errors are equal if the SQLSTATE is. Classes: `W` other rows, `M` missing error, `E` plus the message with numbers and names masked.
- **Shrinking**: replace nodes by their alternatives as long as the class stays the same, at most 400 attempts, for the first K queries of a class.
- **Environment**: `SEED`, `T` (seconds) or `N` (number of queries), `K`, `LOG` (file for all differing queries), `BIG`, `SET` (settings for goopg, separated by `;`), `NO` (parts to leave out: outeragg, sublink, outeron, subq, group, union, full, lateral, distinct, row, view, alias, dml, srf, generated). Output: number of queries, sums by kind (other rows, XX000, lost connections, other errors, missing errors, timeouts), queries per class, shortest examples.
- **Comparing two builds**: same seed with `N` and `K=0`, then `diff` of the two `LOG` files. A run limited by time does not compare the same queries.

## 11. Rows, functional notation, ctid

Done (P16-30, P16-43); the tests are `TestPort_RecordSemantics`, `TestPort_OuterCtid` and `TestPort_OuterJoinKeepsRows`.

- **Comparison.** Between two row constructors the fields are compared one by one with three values (`make_row_comparison_op`). If one side is the row of a relation, the operator is `record_eq` or `record_cmp`: two NULL fields are equal, and NULL sorts last.
  `RowExpr.Constructor` tells them apart; the comparison is in `record_cmp.go` and knows the types of the columns (document 11, P15-12), so sorts and IN lists see `1.0 = 1.00`. Such an equality is a hash or merge key only if the text of all field types is canonical (`unhashableRecords`), since a row is a text in goopg; GROUP BY and DISTINCT still compare the texts.
- **Missing or NULL.** The row of a relation is NULL only if an outer join did not find it (`RowExpr.NotNullElem`, `Datum.IsNullExtended`). The changed row in RETURNING always exists, even if a NULL was read from an outer join; the source in WHEN NOT MATCHED BY SOURCE does not.
- **`f(t)` and `t.f`** are the same (`ParseFuncOrColumn`): a column wins for `t.f`, then a function of the row type is looked up. In a function in SQL `$1.a` and `arg.a` are fields of the argument. The name of a function in FROM with a scalar result is its one column, not a row.
- **Relations of a clause.** `rel.*` and a bare relation name count in `pull_varnos` (`sjiQualRelids`), otherwise min_lefthand is too small.
- **RIGHT and FULL JOIN.** The right side is never LATERAL to the left one. It can read the items before the whole join.
- **ctid of an outer row** is `OuterColumnRef` with the index `CTIDIndex`; it is passed to the SubPlan as an argument, or travels with the row in `ctx.OuterRows` (SET, MERGE, ON CONFLICT, RETURNING, CTE).
- **A lateral leaf** (a derived body of a pulled sublink) runs one level below the statement. A condition that the search puts on it is raised by one level.

Open: "cannot compare dissimilar column types" (42804) is not raised, except for different numbers of columns.
PostgreSQL 18.3 returns the *constants* of a source subquery in WHEN NOT MATCHED BY SOURCE; goopg returns NULL for all its columns.

## Tasks

| id | what | needs | size | files mostly | verified by; entries removed |
|---|---|---|---|---|---|
| P16-1 | Tests of §10 with a list of known failures; the generator | – | S | `testport/join_semantics_test.go`, `scripts/join-fuzz.py` | – |
| P16-2 | Small wrong results, in this order: **levels of outer references below a nested loop (2.0)**, the value map (2.10), NULL in ANY/ALL (2.3), `walkExprTree` (2.2), upper Vars and leftover conditions of ANY (2.8), volatile keys (2.7), OR clauses (2.4), gate of `keepWrittenSides` (2.6) | P16-1 | M, one commit each | `createplannl.go`, `paramjoin.go`, `createplanjoin.go`, `executor/expr.go`, `unnest.go`, `jointreepullup.go`, `joinrestrict.go`, `orclauses.go`, `reduce_outer_joins.go` | the queries of 2.0 and 2.10; generator, also with `BIG=1`; 1067 |
| P16-3 | Panics (2.9); a panic in planning becomes an error | – | S | `searchedtree.go`, `derivedpullup.go`, `postmaster` | generator: no lost connection |
| P16-4 | Sublinks get their arguments before quals are placed, and correlation is replaced in the body before the body is planned, as `SS_replace_correlation_vars` does (2.1) | P16-2 | L | `sublinkjoinclause.go`, `subplan_lower.go`, `joinsearchseam.go`, `unnest.go` | generator; TPC plans unchanged |
| P16-5 | Relids of pulled conditions, semijoins and constants (four cases); self-joins (2.4, 2.5); foreign-only versions deleted | P16-4 | M | `jointreepullup.go`, `specialjoin.go`, `joinsearchseam.go`, `remove_self_joins.go`, `foreignclause.go` | generator; join and dmljoin tests |
| P16-6 | `tableoid` of a missing row (§4) | – | S | `planner.go`, `foreignsearch.go` | join "tableoid is not NULL for the missing row" |
| P16-7 | Join tree instead of the chain, USING alias, reduction at every depth (§3); `targetJoinsSafe` deleted (§6) | P16-5 | L | `parser/ast.go`, grammar, `planner.go`, `reduce_outer_joins.go`, `derivedpullup.go`, `foreigndirect.go` | generator at zero; 585, 607, 1567, probably 1383 and 1473; join "does not reduce this FULL join"; dmljoin "a subquery or a view in FROM", "an outer join in USING" |
| P16-8 | One conversion of EXISTS and IN; lateral bodies; the legacy one deleted (**done**, 2.8) | P16-4, P16-7 | L | `jointreepullup.go`, `unnest.go` | 1419 is another cause (order of the entries, 14); TPC-DS plans compared |
| P16-9 | Aggregate levels (§5) | P16-4 | M | resolver, `planner.go` | 914, 925 |
| P16-10 | done, but for the tie order (§8): FULL joins in the search, 0A000 when no path exists; identity 3 for outer joins; tie order (§8) | P16-7 | M | `joinpaths.go`, `specialjoin.go`, `operators_join_agg.go` | 316, 320, 548, 3294; join and upper "another plan" with FULL |
| P16-11 | `ModifyTable` for a plain local target (§6); includes P14-14, recheck as in document 10 §13; the node keeps the projection of NEW | P14-1, P14-7b, P14-7c, P16-5, P16-7, P17-1 | L | `planchange.go` (new), `planner.go`, `plan.go`, `foreignmodify.go`, `epqplan.go`, `operators_storage.go`, `operators_explain.go` | isolation family with `eval-plan-qual`; regress `update`, `delete`, `join`, `rowsecurity`, `updatable_views`; the 3000-row case under 20 ms; EXPLAIN as PostgreSQL's. From P14-14: 1557, 1600, 1621, 1630 lose `epq` |
| P16-12 | MERGE as a join | P16-11 | M | `operators_merge.go`, `planner.go` | regress `merge`, isolation `merge-*` |
| P16-45 | done: user-defined operators as merge and hash clauses; members of built-in operator families (§8) | P16-10 | M | `operator_call.go`, `joinpaths.go`, `operators_ddl.go` | `TestPort_JoinableOperators`; regress `equivclass` |
| P16-13 | Constants, gates on outer rows, HAVING (§7) | P16-4 | M | `pseudoconstant_gate.go`, `havingtowhere.go`, `foreignclause.go`, `joinsearchseam.go` | 696; join "a constant is not carried over", "checks the condition on the outer row above"; upper "keeps a condition on an InitPlan" |
| P16-14 | Ordered inputs for DISTINCT and windows; pathkeys through views (§8) | – | M | `distinctpaths.go`, `planner.go`, `window_order.go` | scan "sort what is sorted", "an order by an expression that a view computes" |
| P16-15 | Memoize for any parameterised inner path; parameterised joins and subqueries (§8) | P16-4 | M | `joinpathsmemoize.go`, `foreignparam.go`, `paramjoin.go` | 681, 1100, 4051, 4053 (the last two with P17-7). Memoize is done; parameterised joins are not |
| P16-16 | done: permission checks before execution (§8) | – | M | `optimizer/permissions.go`, `executor/permissions.go` | scan "permissions are checked when a scan starts" |
| P16-24 | done: permission checks of DDL (§8) | – | L | `executor/ddl_permissions.go`, `postmaster/role_stmt.go`, `postmaster/database_perm.go`, `executor/role_perm.go` | `TestPort_DDLPermissions` |
| P16-17 | `security_barrier` views as subqueries, leakproof test (§7) | – | S | `derivedpullup.go`, `subquerypushqual_ast.go` | scan "a view with security_barrier"; regress `rowsecurity` |
| P16-18 | `GetForeignUpperPaths` per stage; hypothetical-set and VARIADIC aggregates (§8) | – | M | `foreignupper.go`, `contrib/postgresfdw/upper.go`, `rexpr/resolve.go` | 929, 934, 959 |

Entries with `output`, `unique`, `rtindex` or `columns` as a second reason stay listed until document 14 has removed that part.

Order: the waves of document 15 §5. P16-1, P16-2, P16-3 and P16-6 come first; the first item of P16-2 (§2.0) gives wrong rows for ordinary queries with default settings and must not wait for anything. P16-4, P16-5 and P16-9 follow. P16-7 is the key to the rest. P16-11 is the most expensive and riskiest task, and the one with the largest gain in time; P14-15, P16-12 and P17-10 wait for it.
P16-14, -16, -17 and -18 can be done at any time.
