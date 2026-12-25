# 14 — Target lists, evaluation place and EXPLAIN

- Status: proposed
- Date: 2026-12-23

Oracle: PostgreSQL 18.3 under `postgres/`; C paths are relative to `src/backend`. goopg paths are relative to `internal/`, lines
as of 79d9d5008. Queries were run on goopg and PostgreSQL side by side: 67 `EXPLAIN (VERBOSE, COSTS OFF)` (9 equal) and about 50
that show where and how often an expression is evaluated, nearly all on local tables. Upstream line numbers (`624`) are the keys
in `testport/testdata/fdwupstream/{loopback,remote}.diff`.

## 1. Findings

| # | Finding | Kind | § |
|---|---|---|---|
| 1 | `SELECT random() r FROM a ORDER BY r` is not sorted; `nextval` is called twice per row | wrong result | 3 |
| 2 | `SELECT nextval('s') FROM a OFFSET 5 LIMIT 2` returns 1, 2; PostgreSQL 6, 7: skipped rows are not evaluated | wrong result | 3 |
| 3 | `SELECT 10/x FROM a ORDER BY y LIMIT 1` hides a division by zero that PostgreSQL reports | missing error | 3 |
| 4 | `SELECT y FROM (SELECT 10/(id-1) e, y FROM a OFFSET 0) s` fails with division by zero; PostgreSQL drops `e` | false error | 4 |
| 5 | Uniqueness is taken from deferrable constraints and from the parent of an inheritance tree: joins lose or repeat rows | wrong result | 5 |
| 6 | Columns to fetch are found by name in the parse tree, so unneeded ones are fetched | more data | 6 |
| 7 | EXPLAIN VERBOSE prints the row layout, not target lists; no Output on Hash; no Inner Unique | cosmetic | 7, 5 |
| 8 | A whole row is fetched as its columns | see document 11 | 6 |
| 9 | Range-table numbers, names, casts, node labels | cosmetic | 8, 9 |

1 to 5 are not in `TODO-PFDW.md`. They are core defects on local tables and come first.

## 2. How the two carry their output

**PostgreSQL.** Every path has a `PathTarget`. The final one is `processed_tlist` (`preprocess_targetlist`, preptlist.c: the
select list plus resjunk entries for ORDER BY/GROUP BY, row marks and row identity). `grouping_planner` (plan/planner.c) derives
`make_sort_input_target`, `make_window_input_target`, `make_group_input_target` and the scan/join target from it, and
`apply_scanjoin_target_to_paths` *replaces* the reltarget of the topmost scan/join relation: a pushed-down join therefore fetches
in select-list order including the ORDER BY columns. Lower joins have what `build_joinrel_tlist` (util/relnode.c) finds in
`attr_needed`: outer's columns, then inner's. `create_plan_recurse` passes `CP_*` flags down; `use_physical_tlist` (plan/createplan.c)
gives a base scan the whole row unless the parent wants an exact, small or labelled list. `set_plan_references` turns
references into OUTER_VAR/INNER_VAR; ruleutils prints the referent, in parentheses unless it is a Var.

**goopg.** A node has a `Schema`. Scans return the table's row (unread columns not decoded), a join returns left ++ right, Sort,
Limit, Filter and Hash return their input's row; a single `Project` on top of the level computes the select list
(`optimizer/planner.go:2901`). Column references are positions in the child's row. `narrowBuildInput`/`narrowMergeInput`
(`narrowoutput.go`), `upper_narrow_*.go` and `ordered_input_narrow.go` insert Projects where a node *stores* rows. They run
after path election; costs use separate widths (`narrowcostinputs.go`). `InputTarget` (`sort_input_target.go` and siblings) is computed
and asserted but places nothing. EXPLAIN hides Projects and prints the child's schema, corrected case by case in
`explainOutputNames` (`executor/operators_explain.go:7270`): foreign grouping, locked rows, set operations, ProjectSet, appends,
aggregates, "through children". `optimizer/lockedoutput.go` derives real target lists top-down, but only for plans with LockRows.

**Decision.** Four things decide what is evaluated, sent or locked, and become real:

1. the node that computes an expression (§3), and which subquery outputs exist at all (§4);
2. the columns, whole rows and system columns a foreign scan fetches (§6);
3. whether a join stops at the first match (§5);
4. the existing narrowing below Hash, Sort and Agg, which stays as it is.

What remains is which *unchanged* columns a node lists: `Output: t1.c1, t2.c1` on a hash join. In goopg these cells pass through
by position without cost. Real lists would mean a new row layout at each join, with every position in every predicate rewritten,
and a copy per row where slots are passed on now. They would change no result. So these lists are **derived for display**,
in one place, by PostgreSQL's rules (§7). EXPLAIN then says less than the executor holds: columns not listed may be present in the
row, and a physical list may name columns that were not decoded. That is acceptable because no result depends on it, and
the rule must be written down at the derivation: *an expression is printed as computed at a node only if that node, or a Project
directly above it, computes it.* The derivation asserts this in test builds, so EXPLAIN cannot claim an evaluation place that is not real.

## 3. Evaluation place

### Cause

The sort key is built from the select-list expression (`resolveOrderBySubstitution`, `planner.go:9300`), and the select list is computed
above Sort and Limit. A volatile target that is also a sort key is evaluated twice with different values. Reproduced
with `random()`, `nextval`, `gen_random_uuid()`, `(SELECT random() + a.id*0)`, `count(*)*random()` over GROUP BY, with a window function,
over a foreign table and in INSERT ... SELECT. DISTINCT, GROUP BY of a volatile expression, set operations and volatile
expressions of a subquery are right already.

### What PostgreSQL does

Limit does not project, so the select list is always computed below it, also for rows that OFFSET skips. For Sort,
`make_sort_input_target` (planner.c:6441) computes below it: columns with a sortgroupref always; others too, except volatile ones,
set-returning ones if no sort column returns a set, and those that cost more than 10 * `cpu_operator_cost` ("expensive"). An expensive
column is postponed if there is a LIMIT, if `tuple_fraction > 0` (a cursor), or if any other column is postponed, since then the
projection after the Sort is needed anyway. If nothing is left to postpone, all is computed below the Sort: also `SELECT sl(id) ... ORDER BY y`
with an expensive `sl` and no LIMIT, and always a cheap `10/x`. Checked: `SELECT random(), sl(id) FROM a ORDER BY y` computes both above
the Sort; a cursor over `sl(id) ... ORDER BY y` calls `sl` once for `FETCH 1`. goopg has both right today, by computing everything late.

If a set-returning column is postponed, the Sort must not be bounded by the LIMIT (`have_postponed_srfs`: `limit_tuples = -1`): a row may
return no rows, so the first n sorted rows may not be enough.

A set-returning function that only ORDER BY has is an entry of the list, too (resjunk), and makes rows. `withSetKeys`
(`optimizer/srforder.go`) adds it to the list of the ProjectSet. One in GROUP BY, or in PARTITION BY or ORDER BY of a window, is
expanded below that stage by PostgreSQL; the ProjectSet of goopg is above both, so such a statement is refused (`0A000`) instead of
returning too few rows. EXISTS computes no list at all: `simplifyExists` (`existsbody.go`) is `simplify_EXISTS_query`.

### Change

Done as follows. `optimizer/evalplace.go` (`placeTargets`) runs once, at the end of the outermost planning call and before `MaybeAddGather`, over
the finished tree with its sublinks. Paths and costs are therefore those of before. (The first plan was to call it at each level before
`stampSemiProbePrices`; rewrites that come after that match the old shape `Project(Limit(Sort))`.)

- **Match by reference, not by equality.** ORDER BY resolution records the target number in `SortKey` (`TargetRef`, 0 = none), which is
  PostgreSQL's `ressortgroupref`. `exprEqual` is not enough: it does not match two sublinks.
- **A key has two forms.** `SortKey.Expr` stays an expression over the input below the new Project, since costs, the parallel pass and EXPLAIN read
  it; `SortKey.Input` is the column of the Project that the executor sorts by (`SortKey.Source`). The Project is marked (`Placed`), and EXPLAIN
  looks through it.
- **No Sort**: `Project(Limit(x))` becomes `Limit(Project(x))`.
- **Sort**: a Project below the Sort holds the referenced and the non-postponed targets, and the columns still needed above. The
  keys become references to its columns. Postponed targets are computed by a Project between Sort and Limit.
- The rule for postponing is `make_sort_input_target`'s, in one function with its three conditions. `tuple_fraction` is the level's, so a cursor
  and a subquery below a LIMIT count. ProjectSet above the Sort clears the Sort's bound. The bound is the executor's (`operators_bound.go`,
  as `ExecSetTupleBound`): goopg had no top-N sort.
- Expensiveness uses `procost` as `cost_qual_eval_node` does. The existing `InputTarget` stamps become the input of this step.
- **Only if a target is not a plain column, constant or parameter.** Other levels keep their tree.
- Gather Merge over a partial Sort: the Project goes below the partial Sort if the expressions are parallel safe; otherwise PostgreSQL
  has another plan and the Project stays above the Gather Merge, with the key computed once.
- WITH TIES, DISTINCT, DISTINCT ON and VALUES with ORDER BY/LIMIT (`planner.go:6491`) use the same function. DISTINCT ON evaluates postponed
  volatile targets only for rows it returns. Its sort has the DISTINCT ON columns that ORDER BY lacks after those of ORDER BY
  (`transformDistinctOnClause`), and ORDER BY must begin with DISTINCT ON columns (42P10). `liftLimitAboveLockRows` matches `Project(Limit)` and must learn the new shape. `pushForeignUpper`
  runs before and matches the old one; it stays where it is.
- ProjectSet: `SELECT generate_series(1,2), f(id)` evaluates `f` once per output row in PostgreSQL (nodeProjectSet.c) and once per input row
  in goopg. The non-set columns move into ProjectSet's evaluation loop.

### Trial

A prototype of about 150 lines (no Project between Sort and Limit, keys matched by `exprEqual`) was run in a private copy. It
corrected all sort-order cases but the sublink, the OFFSET cases without Sort and the missing errors. What stayed different is exactly
what it left out: a volatile target below LIMIT with ORDER BY, the sublink key, DISTINCT ON, ProjectSet and §4.

The top-N sort of the trial was 30 to 60 % slower, because 400,000 instead of 100 expressions are computed, as in PostgreSQL.

### Cost

400,000 rows, no parallel workers, millions of user instructions of one execution. PostgreSQL is an assert build.

| Query | before | now | PostgreSQL |
|---|---|---|---|
| `SELECT id, x+1 e ... ORDER BY x LIMIT 100` | 4024 | 1285 | 832 |
| `SELECT id, x+1 e ... ORDER BY e LIMIT 100` | 4457 | 1223 | 738 |
| `SELECT id, x ... ORDER BY x LIMIT 100` | 4024 | 944 | 725 |
| `SELECT id, x+1 e ... ORDER BY x LIMIT 20000` | 4104 | 2064 | 993 |
| `SELECT id, x+1 e, y\|\|w ... ORDER BY e, id` | 7783 | 7129 | 2456 |
| `SELECT id, x ... ORDER BY x` | 5488 | 5205 | 1855 |
| `SELECT id, x+1 e ... LIMIT 300000` | 1728 | 1730 | 646 |
| `SELECT DISTINCT x%1000 ...` | 1212 | 1212 | 662 |
| `SELECT DISTINCT ON (y) y, x+1, w ... ORDER BY y, x` | 4828 | 4927 | 10299 |
| `SELECT id, x+1, row_number() OVER (ORDER BY x)` | 7702 | 7647 | 2697 |
| the same with `ORDER BY id LIMIT 100` | 9455 | 6652 | 2550 |
| cursor over `SELECT id, x+1 ... ORDER BY x`, `FETCH 100` | 4028 | 4121 | 1399 |

Three things pay for the evaluation of all rows: the bounded sort; the new Project takes the place of one that only narrows the row; and a sort in the
server's operator tree lets the scan below lend its row instead of copying it (`borrowBelow`). What remains of the top-N with a computed
column over the one without is the evaluation itself, about 850 instructions per row. The evaluation is not skipped for "harmless"
expressions: integer arithmetic can overflow. A cursor and DISTINCT ON are 2 % dearer.

## 4. Unused outputs of subqueries

`remove_unused_subquery_outputs` (path/allpaths.c:4126) replaces outputs nobody reads by `NULL::type`, unless the subquery has
DISTINCT (not ON), set operations, or the column has a sortgroupref, returns a set or is volatile. goopg plans the subquery as written. Effects:
finding 4, columns fetched for nothing, no index-only scan. Outputs with a sublink are done by name (`unusedsublink.go`, P16-2); this section replaces that.

**Done so far (P18-5a):** `removeUnusedOutputs` (`unusedoutput.go`, before P18-5 for sublinks only) replaces computed outputs in the finished plan of the subquery, so they
cannot fail and cost nothing: below Limit, Sort and DISTINCT ON too, not those that are a key of ORDER BY, GROUP BY or DISTINCT ON, volatile or
set-returning. Plans do not change. **Open (P18-5b)** is what needs the replacement before planning: plain columns (narrower rows,
index-only scans; foreign scans have it, see §6), an output that only the replaced output of an outer subquery reads, aggregates and window functions nobody
reads, members of UNION ALL (PostgreSQL pulls them up), and use judged by column, not by name.

Change (P18-5b): before `planSelect` of a FROM subquery that stays a subquery, replace the unused outputs in a copy of its target list. This runs
after qualifier pushdown, as in `set_subquery_pathlist`. Used are the outputs in the level's needs (§6), those in conditions that were **not**
pushed down, and those in conditions that became a window's run condition (`run_cond_attrs`: `rn <= 3` leaves the parent's
list, but the WindowAgg still needs `rn`). An output read only by a pushed-down condition is unused: the condition is now inside. Correlated references from LATERAL siblings and sublinks count as uses, and so does a whole-row
reference (all columns). Views that are not pulled up take the same way. A CTE that is
inlined is such a subquery and is trimmed; a materialised one is not. `WITH s AS (SELECT 10/(id-1) e, y FROM a OFFSET 0) SELECT y FROM s`
returns rows in PostgreSQL and "division by zero" in goopg; with `AS MATERIALIZED`, or with two references, both fail. So the inlining of `with.go`
must come before this step.

This may change plans (cheaper scans, index-only scans), always in PostgreSQL's direction. The TPC-H and TPC-DS plan captures decide;
a changed plan must be nearer to PostgreSQL's.

## 5. Inner Unique

PostgreSQL sets `inner_unique` in `add_paths_to_joinrel` (path/joinpath.c:162) from `innerrel_is_unique` (plan/analyzejoins.c) and stores it in the Join
node. The executor's `single_match` then goes to the next outer row after the first match (nodeNestloop.c:229, nodeHashjoin.c:578, nodeMergejoin.c:807).
EXPLAIN prints it in VERBOSE text if true, and in other formats always (explain.c:1943).

### The proof is wrong today

goopg decides "unique" in several places, from `Index.Unique` and at most the predicate. `relation_has_unique_index_for` (path/indxpath.c)
also requires `indimmediate` and an operator of the index's family, and `get_relation_info` (util/plancat.c:175) gives the parent of an
inheritance tree no indexes. Setup: `ou` has 2000 rows, `k` = 1 to 5, 400 each; `du(k, v, UNIQUE (k) DEFERRABLE INITIALLY DEFERRED)` has 20000 rows, and
a second `k = 1` was inserted in the open transaction; `ip` and its child `ic` both hold 1 to 20000.

| Query | goopg | PostgreSQL | Place |
|---|---|---|---|
| `ou JOIN du USING (k)` | 2001 | 2400 | `memoizeNodeFor` (`createplannl.go:453`): `SingleRow` ends an entry after one row |
| `ou LEFT JOIN du ON ou.k = du.k`, `du` not used | 2000 | 2400 | `remove_useless_joins.go:172` drops the join (also with `enable_memoize = off`) |
| `ou WHERE k IN (SELECT k FROM du)` | 2001; 2400 without Memoize | 2000 | `reduce_unique_semijoins.go:74` makes it an inner join |
| `ou LEFT JOIN ip ON ou.k = ip.k`, `ip` not used | **2000** | 4000 | `remove_useless_joins.go:172`; needs neither a transaction nor a deferred constraint |

`remove_self_joins.go:332` tests `Deferrable` already.

### Change

1. **One predicate** `provesUnique(idx, table, inherited)`: `Unique`, `IsImmediate()`, no predicate, not the parent of an inheritance tree
   unless ONLY. A **partitioned** table is not excluded: its unique indexes hold for all partitions, PostgreSQL keeps them in the list for this
   purpose and prints `Inner Unique: true` for a join to one. Invalid indexes are filtered by `plannerIndexes`. The clause must use an equality of the index's
   opfamily. PostgreSQL does not compare collations here ("XXX" in indxpath.c). Used by the Memoize, `remove_useless_joins.go`,
   `reduce_unique_semijoins.go`, `remove_self_joins.go` and `innerRelProvenUnique`. `uniqueKeyColumnSets` (`joinkeyproof.go:55`) and `keysCovering`
   (`joinrelsize.go:639`) also serve row estimates, which may stay laxer: they get two functions, "key for estimates" (`uniqueKeyColumnSets`)
   and "proven unique" (`provesUnique`, `provenUniqueKeys` in `joinkeyproof.go`; the family is `sameBtreeFamily`).
   This step alone corrects the table above: `SingleRow` uses the predicate at once.
2. The search computes the proof already (`extraInnerUnique`, `hashjoin_innerunique.go:410`), for costs only. Carry the flag `Path.InnerUnique` → `Join.InnerUnique`, `NestedLoopIndexJoin.InnerUnique`; each `try*JoinPath` already has the value.
   Joins built outside the search keep false. From here on `Memoize.SingleRow` is this flag, as `create_memoize_path` gets `extra->inner_unique`: a join that stops
   at the first match never drains the inner side, so an entry is only complete if the Memoize closes it after one row. The other half of the rule,
   no Memoize if the join is unique but a clause is not part of the probe (joinpath.c:752), is in `nliMemoizeCandidate`.
3. Executor: after a pair passes the join condition, leave the bucket (`joinOp`, `operators_join_agg.go:1913`: set `lazyMatchIdx` to the end), end the outer
   row in `nlJoinStream` (`join_nl_stream.go:470`), stop the probe in `operators_nljoin.go`, and skip mark/restore in the merge stream. For
   RIGHT and FULL the matched mark is set first. A pushed-down condition that fails after the match also ends the outer row.

Uniqueness is a property of the join clauses only, so a join whose residual conditions are in `Predicate` may stop only after
the *join* condition matched; for inner joins PostgreSQL proves with all clauses, for outer joins without the pushed-down ones
(`joinQualsOnly`). Risk: with 3 every wrong proof loses rows, in all join methods. Therefore 1 is a commit of its own, in wave 1, and 3 is the last.

### Done (P18-3)

As planned, with these differences. The flag of the pair travels in `costParams.innerUnique` (set once in `addPathsToJoinrel`), and every join path copies it; paths,
costs and the executor so use one proof, where merge joins counted pushed-down conditions and hash joins only their keys. The proof also uses `key = constant` of the inner
relation, a grouping that a foreign server does, and an aggregate without GROUP BY (one row for any condition). RIGHT SEMI and RIGHT ANTI hash joins have
it too, with the costs that PostgreSQL gives them. A semi or anti join gets no Memoize (joinpath.c:726): it leaves with the entry incomplete.
A Memoize over a disabled scan counts as disabled. `inner_unique_test.go` compares answers, joins and the rows removed by a Join Filter with PostgreSQL.

## 6. Which columns are needed

### Cause

`foreignNeed` (`optimizer/foreignsearch.go:293`) walks the parse tree and collects names. An unqualified or ambiguous name is needed
from every relation that has it; `all: true` stands for column alias lists, `SELECT *` in a subquery, parenthesised and
NATURAL joins, and sources of UPDATE, DELETE and MERGE (`foreignmodify.go:376`, `:388`). Two examples (PostgreSQL's fetch lists are `r1.id, r4.id`
and `r1.id`):

```
FROM fa t1 JOIN (SELECT * FROM fa WHERE x<10) t2 ON t1.id=t2.id                  -- goopg: r1.id, r4.id, r1.x
FROM fa t1 JOIN (SELECT id FROM fa WHERE y='a') s ON ... JOIN (SELECT id y FROM fa) u ON u.y=s.id
                                                                                 -- goopg: r1.id, r6.id, r7.id, r1.y, r7.y
```

### Done (P18-4), smaller than planned

`foreignNeed` stays, because its conjuncts are matched by position with the clauses that the wrapper takes, and that works. What was wrong
is how it was filled: by name. `optimizer/levelneeds.go` (`needCollector`) resolves each reference in the scope it was written in and enters
the relation number and column. References of a subquery's own level are left out; what it reads of this level counts. A pulled-up
subquery keeps its scope (`pulledDerivedRel.scope`) for its WHERE and ON. A scan notes its relation number when the needs are
collected (`needKey`), since a sublink that becomes a join gets new numbers. The columns that a planned sublink reads
are found one by one too (`AddColumns`). Names remain only for what does not resolve as a column. The first statement above now fetches `r1.id, r4.id`.

Still all columns: the common columns' relations of a NATURAL join, partitions under a column alias list, sources of UPDATE, DELETE and MERGE (row marks). Not
done of the plan below: the `attrs` order with RTIDs and clause sets, which P18-6 and P18-8 need, and `narrowcostinputs.go`.

### Done (P18-8), differently

The core keeps the reltarget (`FdwRelContext.Target`), and `build_tlist_to_deparse` is `joinTarget` and `foreignGroupingOK` of the wrapper, so there is no
`levelNeeds`; the needs of P18-4 were completed instead:

- A subquery or view in a JOIN is planned by itself, before the need of the query around it is known. `ForeignScan.narrow` then
  translates that need through the select list (`foreignNeed.readBy`) and plans the scan again. The same holds below ORDER BY, LIMIT and
  DISTINCT ON and in the members of a simple UNION ALL (`markForeignOutputsOf`, P17-8). Sort keys and volatile outputs keep their columns, and a
  UNION ALL with its own ORDER BY or LIMIT keeps all of them, as in `remove_unused_subquery_outputs`. A subquery with a volatile output is not pulled
  up in PostgreSQL, so nothing above it goes to the server.
- The members of an equivalence class with a relation outside a join are needed above it (`classColumnsAbove`, `ec_relids`).
- The order of the members is that in which deconstruct_distribute finds the conditions: a FROM item, also a pulled-up subquery, before what is around it
  (`qualPlaces`). It decides which member a join clause names.
- GROUP BY goes to the wrapper as written (`Aggregate.Written`, `FdwUpper.Clause`): in its order, with the keys that a constant makes redundant and
  with repeated ones. The aggregation here groups by each key once (`processed_groupClause`).

- A grouping below windows computes their keys too (`windowNeeds`, `make_window_input_target`). Keys that are constant are not grouped, sorted or
  compared here (`columnClasses`, `isConstantKey`), but are in GROUP BY of the remote query.

Open: a condition of the query around a subquery in a JOIN is
checked here, not by the server; EXPLAIN of a local join does not show the class members (`PlanTargets`).

### Done (P18-9), smaller than planned

A relation that a query with a pushed-down join uses as a value is one entry of `FdwRelContext.Target()` (`-RTIndex`, as for the copies of row marks), and
`RowValues()` tells the wrapper which output columns belong to it. `scan.go` splits the text it gets into the cells of these columns, or makes them the
columns of a missing row if it is NULL. There is no extra cell: everything above the scan builds the row from its columns as before, so that no expression had to
change. The same goes for RETURNING of an UPDATE or DELETE that the server runs over a join (`ForeignReturned.RowOf`, `Fields`). `(rel).f` counts as `rel.f`
(`needCollector`), as after `eval_const_expressions`. If one scan answers a query with FOR UPDATE, its local join is dropped (`foreignScanIsAll`,
`add_foreign_final_paths`). Not done: `rel.*` inside an expression fetches the columns.

### Plan

One structure per query level, filled from **resolved** expressions, `optimizer/levelneeds.go`:

```go
type levelNeeds struct {
    final []TargetExpr            // processed_tlist: select list, then resjunk, with TargetRef
    attrs []attrNeed              // in order of first use
}
type attrNeed struct {
    rel  int32                    // RTID
    col  int                      // attribute number; 0 = whole row, negative = system column
    by   RelSet                   // relations of the clauses that use it; bit 0 = the output
}
```

It is PostgreSQL's `attr_needed`, filled in the order of `build_base_rel_tlists` (select list, then HAVING) and `deconstruct_jointree`
(clauses in the order of the join tree). References of sublinks to this level, RETURNING and the outputs of pulled-up subqueries
(after substitution) are entered by the resolver, not by name. A constant that equivalence put in place of a column leaves the
column needed, as in PostgreSQL. Row marks add `ctid` for a local table and the whole row for a foreign one or a subquery (`preprocess_targetlist`), for every
relation that is neither the target nor locked, in UPDATE, DELETE, MERGE and SELECT FOR UPDATE; that is reason "rowmark".
For UPDATE/DELETE, `AddForeignUpdateTargets` of the wrapper adds its columns, as now.

Consumers: `foreignJoinNeed`, `columnsAbove`, `Target()` in `foreignjoin.go`, §4, §7, and `narrowcostinputs.go`, which has a second collection
by name (`attrNeededAbove`). The last switch is separate, because it moves costs: keep the old one until the plan captures agree.

**Order.** `RelOptInfo` of a foreign path gets the PathTarget: at the top scan/join relation the scan/join target; at a lower join outer's
then inner's columns; at a base relation the order of `attrs`. `build_tlist_to_deparse` (contrib) adds the columns of local conditions at the end; in goopg that
belongs to `contrib/postgresfdw`, which receives the reltarget and returns `fdw_scan_tlist`. Today the core computes the fetch list
(`ForeignScan.Target()`), which is knowledge of the wrapper in the core: this is the coupling violation met here, and moving it removes it.
The scan's row keeps its full-width layout; `retrieved_attrs` maps fetched positions to it, so nothing above moves.

- *Repeated grouping key* (`GROUP BY 1, 2` over the same `x`): keep both entries in the grouped target; PostgreSQL sends `GROUP BY 1, 2`.
- *Subquery in RETURNING*: collected through the resolver; no `all`.
- *DELETE/UPDATE through a view*: columns resolve to the base table; those the view lacks are no longer returned.
- *Whole row*: `col 0` makes the wrapper deparse `CASE WHEN (r1.*)::text IS NOT NULL THEN ROW(...) END`. The scan stores the value in an extra cell of its row
  and whole-row references read it. `ROW(a, b, ...)` built from the columns gives the same for a present row, and the null test on a system
  column is not needed any more for a missing one. Value side: document 11, §13.
- `tableoid` of a missing row (NULL in PostgreSQL) belongs to P16-6; this structure only has a place for system columns.

## 7. The display derivation

New `optimizer/targetlist.go` replaces `NodeOutputs`:

```go
type OutputEntry struct {
	Column RelOutput // a column of a relation, or
	Expr   Expr      // an expression over the rows of Over, or a result of Agg or Window
	Home   Node      // the node that computes it; every node above refers to it
	...
}
func PlanTargets(root Node) map[Node][]OutputEntry
func EntryOf(n Node, i int) (OutputEntry, bool) // what output column i of n is
```

It runs only for EXPLAIN VERBOSE and reads only the finished plan; planning and execution cost nothing more.
A constant that went through an outer join (`Nullable`) is a value of `Home` too, since PostgreSQL has a PlaceHolderVar there. It walks down once with the wanted list and flags, as `create_plan_recurse`:

| Node | List | Child gets |
|---|---|---|
| Project | not printed; its targets are those of the node below, if PostgreSQL's node projects | its targets, EXACT |
| Result, Agg, WindowAgg, Join, scans | the wanted list | what its expressions need |
| Limit, Sort, IncrementalSort, Material, Memoize, Unique, SetOp, LockRows, Gather Merge | the child's | flags below |
| Hash | the child's; **printed**, which goopg does not do now | — |
| Append, MergeAppend, ModifyTable | Append prints none | EXACT |

Flags: SMALL for the inner side of a hash join, for inputs of an explicit Sort, for Material and Memoize; LABEL for Agg, Group, Unique, WindowAgg; EXACT
for Append, ModifyTable, LockRows, Gather; none for nested loops and for the outer side of a hash join with one batch. A base scan
with none of EXACT and SMALL prints the physical row if `use_physical_tlist` agrees (no system column or whole row needed, not an
append member, sort columns are plain and distinct under LABEL). Sort adds missing keys as junk (`prepare_sort_from_pathkeys`).

The number of hash batches is an executor decision in goopg. Use the planner's `numbatches` from the cost of the elected path, as PostgreSQL does.

The executor only formats: `explainOutputNames` becomes a lookup plus `formatExprQual`, for the text, ANALYZE and JSON walkers
alike. An entry that is not a column goes into parentheses at every node but its `Home`. The helpers `foreignGroupingOutput`, `lockedOutput`, `explainScanProjectionOutput`,
`explainAppendMemberOutput`, `explainAggProjectionOutput` and `explainDeparseThroughChildren` are still there for plans whose
lists the walk does not know (UPDATE and DELETE of trees with foreign members, MERGE, ProjectSet); they go away with P18-10.

Lists the walk must build from the node instead of the schema:

- INSERT (`targetlist_dml.go`): the expressions with `NULL::type` or defaults for missing columns, not the target's column names;
  `"*VALUES*".column1`. `Insert.omitted` has the defaults that the executor computes itself, only under VERBOSE. A SELECT that PostgreSQL would not
  pull up stays below a `Subquery Scan on "*SELECT*"` (`insert_source.go`), which the executor passes through. Not done: the `Result`
  above the Append of a UNION ALL (P18-10), and InitPlans, which hang at the ModifyTable in PostgreSQL and at the input here.
- The `Result` above an Append is no node of the plan (`ResultAbove` in `PlanTargets`, `belowResult`): EXPLAIN prints it where the list to return is not
  that of the relation (create_projection_plan). The partitions of a partitioned table compute the list themselves (apply_scanjoin_target_to_paths).
  Not done: its cost, which is shown as that of the Append.
- The row of a partition is converted above its scan (`((t1.*)::parent)`, `PartitionedRows`).
- A kept subquery: what nothing above reads is `NULL::type` in its lists (`unusedColumns`, remove_unused_subquery_outputs). Its aggregates that no output, condition or key reads are not computed (`dropUnusedAggregates`): that is decided when the grouping is planned, so a foreign scan does not fetch them.
- UPDATE/DELETE: assigned expressions, then row identity (`(x + 1), ctid`); wholerow for foreign rows with triggers.
- `UPDATE ... FROM`, `DELETE ... USING` and trees have a planned join below them (P16-11). Their lists come from the same walk; the marks of the other relations stand where `preprocess_targetlist` adds them. Not done: a column that RETURNING reads and SET casts implicitly is listed twice.
- Aggregates with FILTER, ORDER BY, WITHIN GROUP, grouping sets and window calls are printed in full (`synthAggCall`, `:1029`, prints the bare name).
- Result of a locked plan and the "epq" local join: the join below a pushed-down scan takes the lists of `RecheckPlan` by the same walk.

## 8. Range-table numbers

Of the 25 entries tagged "rtindex", 14 show other numbers; the other 11 have the same numbers and differ by columns only. The
tag should be removed there. Two causes:

- `numberForeignLeaves` (`foreignrtable.go:90`) finds a leaf by its *name*. A leaf below an outer join carries the subquery's alias or was planned
  by itself, is not found, and gets the next free number: `r5` for `r4` (533, 538), `s6, s7` for `s4, s5` (557, 560, 565, 1082), 1368, 1398, 1449.
- `t1 LEFT JOIN t2 JOIN t3 ON .. ON ..` is a nested join but treated as a subquery (310, 316, 320); an IN sublink takes its entry in another order (1419).

Change: give every range-table entry its number when `planState` allocates its RTID: relations, subqueries, joins (after their arms)
and the grouping step in the order of `transformFromClause`; `pull_up_simple_subquery` appends a subquery's entries when it is
pulled up, `convert_ANY_sublink_to_join` adds the subquery first. The leaf carries the number; nothing is found by name. The numbers for
EXPLAIN's `_1` suffixes (`renumberRTIDsFlatRtableOrder`) then come from the same table. 310, 316 and 320 need the
nested join as a tree, which P16-7 makes, so this task follows it. 696 changes only with the join order (area "join").

**Done (first part): members of trees.** `numberRelations` gives each relation of a query level its index. It has the first number after the
entries of the query, `pull_up_subqueries` and the sublinks; from there `numberMembers` numbers the partitions and children of all relations, in the
order of the relations, partitioned tables on the way down included, as `add_other_rels_to_query` does. `rtableScope.expansion` records these
entries when the scan is made. Pruning runs later here than in PostgreSQL, so `renumberMembers` does the last step again after it, before there are
any paths. The relations of an INSERT's SELECT that is pulled up begin at 3. The sharding list went from 127 to 74 entries by this.
Open: relations are still found by name within `transformFromClause` order; the two causes above; members that a constraint excludes have a number in
PostgreSQL but not here if the statement is planned a second time (`planPruned`). In an UPDATE or DELETE of views, `rewriteTargetView` adds one entry for
each view after FROM; the last one is the table (`foreignRTable.views`).

## 9. Names, casts and labels

All reproduced on local tables; each is a rule in the formatter or name table (`operators_explain.go`, `explain_names.go`).

| goopg | PostgreSQL | Change |
|---|---|---|
| `Output: p` for a child table; `Filter: (p > 1)` | `par_2.p` | qualify by the RTID of the member, not by name |
| `Filter: (x1 = 3)` on a view, `Hash Cond: (a.id = c.k)` | `((a.x + 1) = 3)`, `(a.id = s.k)` | column by origin; the subquery's name if the scan stays, the expression if pulled up |
| `Merge Cond: (fa.id = fa.id)` for `fa t1` joined to a subquery on `fa` | `(t1.id = fa.id)` | the same lookup; now takes the first relation with that name |
| `(id / id) * random()` | `((id / id))::double precision * random()` | print the coercion, which the resolver must keep as an implicit cast node (document 11, §5) |
| `COALESCE(y, 'z')`, `<> ALL ('a','b')` | `'z'::text`, `'{a,b}'::text[]` | constants print by their resolved type; IN lists as ScalarArrayOp |
| `('foo')::text` | `'foo'::text COLLATE "C"` | keep the collation node |
| `$1` in EXECUTE with a custom plan (1196, 1200) | the value | bind parameters as constants before planning (document 11, §7) |
| `Filter: (tableoid = 'pg_class')` | `(fa.tableoid = '1259'::oid)` | fold the constant when planning |
| `Result` for a system catalog | `Seq Scan on pg_catalog.pg_enum` | label virtual catalog scans; the filter belongs to the scan |
| `Join Filter: (a.id = b.id)` beside two constants | nothing | drop clauses implied by a constant equivalence class |
| CTE DML node on top (done with P14-15) | `CTE t` section with the ModifyTable below | print as an init plan. Order of execution: area "ddl" |
| INSERT ... SELECT with LIMIT without its node | `Subquery Scan on "*SELECT*"` | keep the scan, unless trivial (`trivial_subqueryscan`) |

JSON: the same lists, plus `Inner Unique`, `Alias`, `Schema`, `Disabled` for all nodes. Text and JSON must use one property writer; now they are two walkers.

The order of conditions follows `order_qual_clauses` (createplan.c: by cost, stable). Reasons "result", "sort", "join" and the
place of a subplan are other plans, not other printing, and are left to their areas.

## 10. What it removes

Counted from the reasons in `fdwUpstreamReasons`; both lists have the same numbers unless two are given. "Alone": all other
differences stay. "Without": what the area removes if only this is not done.

| Cause | Statements with it | Alone | Together with output | All but this one |
|---|---|---|---|---|
| output | 195 / 191 | 75 | 75 | 14 |
| columns | 27 | 2 | 80 | 108 |
| names | 18 | 10 | 90 | 109 |
| unique | 14 | 0 | 79 | 121 |
| rtindex | 25 | 0 | 76 | 115 |
| epq | 8 | 0 | 82 | 119 |
| rowmark | 4 | 0 | 75 | 127 |
| subquery / cte / catalog | 2 / 2 / 2 | 0 | 76 / 77 / 76 | 125 / 125 / 126 |
| wholerow | 1 | 1 | 76 | 126 |
| **all of them** | | **127** | | |

127 of 243 (loopback) and of 234 (remote) become equal by this document. The others also need, most often: join (25), sort (9), inherit
(9), aggregate (7), opclass, prune, group (5 each). The numbers rest on hand-given reasons, which are not all right (§8). A mechanical
check, dropping the lines in question on both sides, gives an *upper bound* for display alone: Output 81/84, with Inner Unique 85/88, with select
lists of Remote SQL 93/96, with numbers 96/99.

Statements whose Output differs, by kind (a statement may have several): expressions or junk 59, columns not needed above 53/50, source of
UPDATE/DELETE and RETURNING 44, whole row 20, source of INSERT 19, order or name 18, Hash without Output 11. So §7 needs the DML lists as much as the joins.

## 11. Tests

- `internal/testport`: `eval_place_test.go` (local tables, PostgreSQL's results as constants): the cases of §3 and §4 with `nextval`, a function that raises a
  NOTICE, and division by zero; with LIMIT, OFFSET, WITH TIES, DISTINCT ON, cursors, UNION arms, INSERT ... SELECT, parallel plans.
- Inner Unique: deferred constraint, partial index, inheritance parent (and ONLY), partitioned table (proof holds), cross-type equality, duplicate NULLs, LEFT/RIGHT/FULL with residual conditions, each compared
  with `enable_*` forcing every join method.
- The four queries of §5 go in with P18-2, in the open transaction, with `enable_memoize` on and off and each join method, compared with PostgreSQL's counts.
- Postponing: `random(), sl(id)` with ORDER BY, a cursor with FETCH 1, a set-returning column that returns no row for the first sorted rows with LIMIT; an inlined CTE,
  a materialised one, and a run condition for §4.
- Derivation: a unit test that no entry printed as computed lacks a computing Project; then the regress files join, aggregates, window, subselect,
  A/B including pinned cases, since most of their unmatched lines are Output.
- `fdwUpstreamReasons`: each task deletes its entries; an entry left with a removed reason is an error of the task.
- For each task that touches plans (P18-1 to P18-5): `scripts/tpch-spotcheck.sh`, the TPC-DS SF0.25 gate, and unchanged plan captures; timing A/B for
  P18-1 and P18-3 with servers of equal age.

## 12. Overlaps

- Open Ralph task **M0148-0001f3** ("sort-input expressions, join targetlists, Inner Unique") is P18-1, -3 and -6 seen from EXPLAIN. One of the two should
  be closed in favour of the other before work starts.
- Document 10: recheck itself, order of data-modifying WITH. Document 12: UPDATE ... FROM through a planned join (P16-11), join tree (P16-7), `tableoid` of a missing row (P16-6). Document 11: whole-row values, implicit casts,
  folding and parameters. Document 13: targets in append members (P17-8 needs P18-4) and Result above appends (4205).

## Tasks

| Id | Task | Depends on | Size | Files | Verified by; removes |
|---|---|---|---|---|---|
| P18-1 | Evaluation place: `TargetRef`, Projects below Sort and Limit, ProjectSet (§3) | — | M | `optimizer/planner.go`, new `evalplace.go`, `sort_input_target.go`, `executor/operators.go` (`sortOp`), `operators_project_set.go` | `eval_place_test.go`, timing, plan captures. Corrects results; part of `output` |
| P18-2 | Proof of uniqueness: immediate, family, inheritance (§5.1) | — | S | `createplannl.go`, `joinkeyproof.go`, `remove_useless_joins.go`, `reduce_unique_semijoins.go`, `joinrelsize.go`, `hashjoin_innerunique.go` | the queries of §5, 2400 for `ou JOIN du`; TPC plans unchanged. Corrects results |
| P18-3 | Inner Unique in nodes and EXPLAIN, then `Memoize.SingleRow` and early stop in the executor (§5) | P18-2 | M | `joinpaths*.go`, `createplan*.go`, `plan.go`, `operators_join_agg.go`, `join_nl_stream.go`, `operators_nljoin.go`, merge stream | join tests with each method; `unique` (14) |
| P18-4 (done, see §6 for what is left to P18-6 and P18-8) | `foreignNeed` filled from resolved references (§6) | — | L | new `levelneeds.go`, `foreignsearch.go`, `foreignjoin.go`, `foreignmodify.go`, resolver | `columns`, `rowmark`; join "all columns of a subquery are fetched"; modify and dmljoin "a subquery in RETURNING ..."; "only the columns of a subquery's table ..." |
| P18-5 (a done, b open, see §4) | Unused outputs of subqueries and inlined CTEs (§4) | P18-4 | M | `planner.go`, `derivedpullup.go`, `with.go` | `eval_place_test.go`; plan captures reviewed |
| P18-6 (done) | `PlanTargets`, Hash Output, joins, sorts, scans (§7) | P18-1, P18-4 | L | new `targetlist.go`, `lockedoutput.go` (removed), `operators_explain.go`, `explain_foreign.go` | `output` of SELECT, `epq`; regress A/B |
| P18-7a (lists done; the writer for JSON is open) | Lists of SELECT with VALUES, aggregates, windows, and of INSERT; one writer for text and JSON (§7, §9) | P18-6 | L | `operators_explain.go`, `explain_*.go` | `output` of INSERT (19); modify "EXPLAIN writes INSERT, Result ..."; partition "EXPLAIN has other properties ..." |
| P18-7b (done, with FROM and partitions too; a tree with foreign members keeps the lists of `lockedoutput.go`) | Lists of UPDATE and DELETE, row identity, RETURNING (§7) | P18-7a, P16-11 | M | `operators_explain.go`, `explain_foreign.go` | `output` of UPDATE/DELETE (44) |
| P18-8 (done but for the points in §6) | Reltarget and order handed to the wrapper; repeated group key (§6) | P18-4 | M | `foreignjoin.go`, `foreignupper.go`, `contrib/postgresfdw` | "the columns are in another order" (join, upper), "a repeated grouping key ...", "the columns that only ORDER BY needs ..." |
| P18-9 (done, see §6) | Whole row fetched as a row (§6) | P18-8, P15-12 | M | `contrib/postgresfdw`, `foreignjoin.go`, `executor` foreign scan | `wholerow`; "the columns of a row are fetched, not the row" (join, modify, dmljoin) |
| P18-10 | Range-table numbers when allocated (§8) | P16-7 | M | `foreignrtable.go`, `rtid_flat_order.go`, `planstate.go` | `rtindex`; "a view's table has another number" (modify, dmljoin) |
| P18-11 | Names by origin, typed constants, collations (§9) | P18-6; casts: document 11 | M | `explain_names.go`, `operators_explain.go` | `names` (18); scan "EXPLAIN writes the filter or the join differently ..." |
| P18-12 | Catalog scans, `CTE t`, Subquery Scan (§9) | P18-7a | M | `operators_explain.go`, `explain_cte.go`, `subqueryscan_strip.go` | `catalog`, `cte`, `subquery` |

Order (waves of document 15 §5): P18-2, P18-1 in wave 1, since they correct results and depend on nothing. P18-4, P18-5 in wave 2; most others and P17-8
wait for P18-4. P18-3, P18-6, P18-7a, P18-8 and, after P16-7, P18-10 in wave 3. P18-7b after P16-11, P18-9, P18-11 and P18-12 in wave 4.
