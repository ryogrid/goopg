# 13 — Partitions, inheritance and appends in the planner

- Status: proposed
- Date: 2026-12-23

Oracle: `partprune.c`, `partbounds.c`, `execPartition.c`, `predtest.c`, `plancat.c`, `inherit.c`, `appendinfo.c`,
`allpaths.c`, `joinrels.c`, `relnode.c`, `planner.c`, `createplan.c`, `setrefs.c`, `nodeAppend.c`, `nodeMergeAppend.c`,
`nodeModifyTable.c` (all under `postgres/src/backend`). goopg paths are relative to `internal/`.
Ownership between the documents is decided in [15](15-roadmap-part-two.md). "Old binary" is the state before this work (79d9d5008).
Everything here is core work for local tables. Foreign tables take part only through `optimizer.FdwPlanRoutine`.

Test tables used below: `r(a int, b int, c text)` RANGE on `a` with partitions r1 [0,1000), r2 [1000,2000), r3 [2000,3000) and r4 (default);
`s` like `r`; `l` LIST(text); `h` HASH(a, b); `ip` with inheritance children `ic1`, `ic2`; `loc(a, b)` plain.

## 1. Findings

| # | Finding | Kind | Section |
|---|---|---|---|
| 1 | UPDATE and DELETE of a table with grandchildren (`gp ← c1p ← c2p`) skip the grandchildren | wrong result, data | 2 |
| 2 | RANGE on date, timestamp, timestamptz, numeric, float8: rows go silently into the default partition, or are refused if there is none | wrong partition, data | 3 |
| 2a | No partition constraint is checked for rows that name a partition directly (INSERT, COPY, UPDATE) nor by ATTACH, for int keys too | wrong partition, data | 3 |
| 2b | A bound written as a decimal literal or an expression is stored as Go text (`FROM (&{50 1.2})`), LIST loses it at once (`IN ()`); after a restart the partition has no bound | wrong partition, dump unusable | 3 |
| 2c | `ALTER TABLE ... RENAME COLUMN` of a key column leaves the old name in the key: every later row goes to the default partition or is refused | wrong partition, data | 3 |
| 3 |
| 3 | A sub-partitioned partition is matched by the bounds of its own children | wrong result, data | 3 |
| 4 | Overlapping and empty date ranges are accepted at CREATE; valid text ranges and later partitions are refused | wrong result, data | 3 |
| 5 | Hash partitioning uses another hash function than PostgreSQL | wrong partition, on-disk incompatibility | 3 |
| 6 | Errors in the join condition of UPDATE ... FROM and DELETE ... USING are dropped, the row counts as not matching | wrong result | 2 |
| 7 | `UPDATE r ... FROM r x ... RETURNING x.tableoid` returns the partition of the target row | wrong result | 2 |
| 8 | `RETURNING tableoid` with VALUES in FROM fails as ambiguous (42702) | false error | 2 |
| 9 | CHECK constraints are never used, line 1758 of the upstream script sums 821 instead of 0 | wrong answer against a remote table that violates its CHECK | 5 |
| 10 | No pruning for SELECT, UPDATE, DELETE of local partitions, at any time | slow | 4 |
| 11 | UPDATE ... FROM is a nested loop in the executor: 2055 ms against 13 ms for 3000 × 3500 rows; DELETE ... USING 1563 against 2.4 | slow | 2, 6 |
| 12 | Partitionwise join only for two base tables, inner join, equal bounds, local members; no partitionwise aggregate | plan | 8, 9 |
| 13 | No Merge Append over inheritance or UNION ALL, nested appends not flattened, no parameterized path into a partition tree | plan | 7 |
| 14 | Gating Result above the append, target list computed above it | cosmetic, more data from remote | 7 |

Did not reproduce: SELECT, also with FOR UPDATE, finds grandchildren; UPDATE and DELETE of multi-level *partitioned* tables are right;
int RANGE, text LIST, uuid RANGE, bool LIST and expression keys (`abs(a)`) route correctly; a target row matched twice is changed once,
by the same FROM row as in PostgreSQL. `WHERE false` and `b IS NULL` on a NOT NULL column already give a Result.

## 2. UPDATE and DELETE: defects to fix before the new plan

`updateOp`, `updateWithFrom`, `deleteOp` and the USING loop (`executor/operators_storage.go:6479, 8197, 7713, 8826`) scan the heaps
themselves. Section 6 replaces the scans. It is large, so the wrong results are fixed first, in the loops:

- **Grandchildren.** All four sites (6551, 7780, 8273, 8898) call `InMemory.InheritanceChildren`, which returns direct children only.
  The planner's walk (`optimizer/planner.go:6017`) is breadth-first over all levels, with each child once. Move that walk to
  `catalog.AllInheritors(oid, tempOwner)` (`find_all_inheritors`, pg_inherits.c) and use it in the planner and the four sites.
  `UPDATE gp SET b = 2` must change `c2p`; today it silently does not, and `DELETE FROM gp` leaves the row.
- **Dropped errors.** `v, _ := evalExpr(o.plan.FromPred, …)` at 8309, 8620, 8946 and 9139 becomes an error return.
  Repro: `UPDATE r SET b = us.b FROM us WHERE us.a = r.a AND 1/(us.a-5) > 0` must raise 22012. The loop evaluates the whole
  predicate for each pair, so conditions are evaluated for pairs that a join would never build: `r.a = us.a AND 1/(us.a-r.b) > 0`
  could then fail where PostgreSQL does not. Evaluate the conjuncts from left to right and stop at the first false one, equalities first.
- **`tableoid` of another relation.** The combined row takes `tableoid` from the target's current heap. Resolve it by relation:
  the FROM items carry their own `tableoid` column (a partitioned one already has it in its append).
- **False ambiguity.** VALUES, subqueries and functions have no system columns (`scanRTEForColumn`, parse_relation.c, only looks for them
  in RTE_RELATION). Only plain relations may contribute a candidate.
- **Volatile conditions.** `WHERE vf(a) = 5 AND a = 5` calls `vf` 3500 times, PostgreSQL once: cost order (`order_qual_clauses`) and pruning.
  Solved by sections 4 and 6.

**As built (deviations).** The four loops are one now (`executor/dml_local.go`, see 10 §2), so the changes are there.
- `optimizer.JoinQuals` divides the condition: conjuncts that read one relation are applied to its rows before the join, once for each row, then the equalities between
  relations, then the rest. MERGE uses the same order for `ON`, without applying the source's own conditions first.
- `tableoid` of the *target* in WHERE, SET, WITH CHECK OPTION and in the clauses of MERGE is that of the member too (`memberExprs`); it was the parent's. Inside a sublink it still is.
- `ctid` of the joined relations had the same defect as their `tableoid`; both are columns of the item (`planJoinedItems`), also inside `FROM a JOIN b`.
- The rule for system columns (`bindingIsRelation`, `scopeRelIsRelation`) holds for SELECT too: `tableoid` of a subquery, function, CTE, view or `excluded` is 42703, it was 0.

## 3. Typed partition bounds

### Cause

`catalog.PartitionBound` (`catalog/catalog.go:2206`) holds bound values as strings. Routing formats the key to a string and
compares it (`compareKeyToRangeBound`, `:6563`): both sides through `fmt.Sscanf("%d")`, else as bytes. So `'2024-01-15'` equals
`'2024-02-01'` (2024), `1.2` equals `1.5`, text `'10'` is above `'9'`, and LIST compares text exactly, so `1.0` does not match `1`.
`FindRangePartitionForDatums`, `FindRangePartitionForValue` and `FindPartitionForValue` loop over all of `t.PartitionBounds`, but the
bounds of a sub-partitioned child also contain those of its own children: with `z1 [0,500)` divided into `z1a`, `z1b`, key 550 went
into `z1`, and `CREATE TABLE z2 ... FROM (500) TO (600)` failed with a false overlap. The planner has a third
comparison (`compareBoundValue`, `optimizer/partitiondesc.go`), DDL a fourth (`executor/operators_ddl_partition.go:835`).

### Change

New package `internal/partition` (imports `catalog`, not the optimizer or executor):

```go
type Key struct { Strategy Strategy; Cols []KeyCol; OldHash, OwnOrder, Ext }   // RelationGetPartitionKey
type KeyCol struct { AttNum int; Expr parser.Expr; Type catalog.Type; Collation string; Input, Compare, Hash func }
type Value struct { Null bool; Kind Kind; V any }      // Kind: MINVALUE, finite, MAXVALUE; V: decoded, comparable
type BoundInfo struct { ... }                          // PartitionBoundInfoData: Datums, Kinds, Indexes, NullIndex, DefaultIndex, Interleaved
type Desc struct { Key *Key; Parts []*catalog.Table; Bounds *BoundInfo; Broken []Problem; OldForm bool }
func Describe(cat, parent) (*Desc, error)              // RelationBuildPartitionDesc, cached per catalog version
func (d *Desc) Route(vals []Value) int                 // get_partition_for_tuple
func CheckNewBound(d *Desc, b *Bound) error            // check_new_partition_bound
```

- `Describe` takes one bound per partition, chosen by `ChildName` (the rule of `ownPartitionBound`), converts it once with the input
  function of the key type and sorts as `create_range_bounds`, `create_list_bounds` and `create_hash_bounds` do. The order of `Parts` is
  PostgreSQL's canonical order, which `partitionDescOrder` imitates today.
- Input, comparison and hash functions belong to types and live in the executor, which `catalog` and `optimizer` cannot import. The
  executor sets two hooks, `partition.ResolveKey` and `partition.ReadBound`, in the style of `optimizer.EvalConstFunc`
  (`executor/fold_func.go:11`). A registry by type OID would not do: arrays, ranges, composite types, domains and operator classes of
  users have no fixed OID. A type without a comparison is an error at CREATE, never a comparison of text.
- Text is compared by bytes, as every operator of goopg does; only a nondeterministic ICU collation uses its own order (`Key.OwnOrder`),
  and such a table is not pruned. Its hash is that of goopg's collation key, not that of ICU's sort key as in PostgreSQL.
- jsonb keys use a port of `compareJsonbContainers`. tsvector has no comparison in goopg and is refused (0A000).
- Ordered append works for RANGE keys of every type.
- Users: routing (`routeToPartitionDepth`), the check of the default partition, `CheckNewBound`, `partitionBoundsEqual`,
  `satisfies_hash_partition`, and pruning. The string comparers in `catalog`, `partitiondesc.go` and `operators_ddl_partition.go` go away.
- `CheckNewBound` raises PostgreSQL's errors: `partition "%s" would overlap partition "%s"` and `empty range bound specified for
  partition "%s"` with its DETAIL, both 42P17 with a position.
- The missing DETAIL `Partition key of the failing row contains (a) = (9).` (`ExecBuildSlotPartitionKeyDescription`,
  execPartition.c:1619, subject to column privileges) is added at the same place.

**Hash.** `executor/hash_partition.go` adds the seed to `c` and `b`; `hash_bytes_extended` and `hash_bytes_uint32_extended`
(hashfn.c) add it to `a` and `b` and then call `mix`. `hashint4extended(1, 8816678312871386365)` is 5968994663651403477 in PostgreSQL and
-3412542642532872140 here. Types other than int4 and text use a fallback (open task M0149-0001h1a50, which this absorbs).
The fix would move existing rows to other partitions, so the function is a property of the table, see "Form of the bounds".

**Bounds on disk.** `exprToString` (`executor/operators_ddl.go:11968, 31745`) formats an unknown expression with `%v`. The text goes into `pg_class.relpartbound`; at the next start
`ParsePartitionBoundText` fails and `initdb/open.go:4362` ignores that, so the partition is loaded without a bound and pg_dump writes a statement that is a syntax error.
CREATE and ATTACH must evaluate the bound (`transformPartitionBoundValue`, parse_utilcmd.c: coerce, fold, no columns or subqueries) and store the value as a typed literal.
The loader reads the old text too: `&{<pos> <number>}` and `&{<pos> <type> <text>}` give the value back; `&{92 + 0x27cb… 0x27cb…}` holds only Go pointers and is lost. The next rewrite of that pg_class row would
delete what can still be read, so the loader repairs the text (`FROM (1.2)`, still the old form) in memory and any rewrite of the row stores the repaired one; what cannot be read is kept as it is in `PartitionBound.Stored`. A bound that cannot be read makes the table *broken* (below), never one without a bound. LIST values of other types than integer, string and boolean were written as nothing (`IN (1, )`) and are lost.

**Key.** The key is kept by column name, in memory and in `pg_partitioned_table.partexprs` as the text `RANGE (a)` (`writePartitionedTableRow`, `executor/sys_pg_partitioned_table.go`). RENAME COLUMN changes neither (checked, also after a restart). `Key` holds attribute numbers;
the loader (`loadPartitionKeysFromHeap`, `initdb/catalog_heap_reload.go`) takes them from `partattrs`, which old rows have right except after RENAME COLUMN (0 there), and uses the text only for expressions and operator classes.
The old RENAME COLUMN also left the columns of the partitions unrenamed, and the parent then read NULL for them. The loader finds such pairs by position and renames them in memory at each start, with a warning. The catalog's `Table` still keeps the key by name, and RENAME COLUMN now changes it.

**Partition constraint.** `ExecPartitionCheck` (execMain.c) runs for every INSERT, COPY and UPDATE whose result relation is a partition that was named directly, and for a routed row after a BEFORE trigger.
goopg checks only default partitions reached by routing (`checkDefaultPartitionInsertConstraint`). Repro: `ii1` for 0 to 10, `INSERT INTO ii1 VALUES (15)` succeeds; PostgreSQL raises 23514. ATTACH must scan the table
(`partition constraint of relation "%s" is violated by some row`, 23514) and a new partition the default one (`check_default_partition_contents`). `pg_get_partition_constraintdef` is empty for a default partition; port `get_qual_from_partbound`.

### Broken bounds

Old clusters can hold what CREATE accepted: overlapping ranges, empty ranges, unreadable bounds. `Describe` never fails for them; it returns a `Desc` with `Broken []Problem` (partition, reason, other partition).

- *Empty range*: contains no key. It is left out of `BoundInfo`; its rows, if any, are misplaced ones.
- *Overlap*: no order exists, so routing walks all bounds. A key in exactly one partition is routed there. A key in two raises 55000 `partitions "%s" and "%s" of "%s" both accept this row` with the HINT to detach one of them.
  Refusing every INSERT of the table would also stop keys that are not ambiguous, and taking the first match would repeat the old fault.
- *Unreadable*: a row that fits no other partition raises 55000 and names it; it must not go to the default.
- In all three cases: no pruning, no ordered append, no partitionwise join or aggregate. Reading scans every partition, as today.
- One WARNING per table in the server log at the start and one to the client at the first INSERT of a session. `CheckNewBound` compares a new partition with each old one and still refuses overlaps; DETACH works and rebuilds the `Desc`.

### Rows in the wrong partition

They come from findings 2, 2a, 2b, 2c and 3, from ATTACH, and, for hash tables, from a dump of PostgreSQL, whose COPY into the partitions was not checked. Pruning would hide them, also with int keys. Checked on both servers: `ddx` (default) held
all of 2024-01-10 to 2024-03-10 although `dd1` and `dd2` cover them; 1.2, 1.5 and 2.1 were in the default beside [1.2, 2.5).

The query for the guide, with the new binary, in every database. It needs the constraint functions above and is wrong on the old binary (which prints nothing for default partitions and after 2b):

```sql
SET constraint_exclusion = off;   -- "on" would prove each check empty
SELECT format('SELECT %L AS leaf, count(*) FROM ONLY %s WHERE NOT (%s) HAVING count(*) > 0',
              oid::regclass, oid::regclass, pg_get_partition_constraintdef(oid))
  FROM pg_class WHERE relispartition AND relkind = 'r' \gexec
```

The statement that moves the rows of one leaf, with its root table and any ordinary column `c`:

```sql
SET enable_partition_pruning = off;          -- else the condition excludes the leaf itself: UPDATE 0
SET session_replication_role = replica;      -- no user triggers, no foreign key actions
UPDATE root SET c = c WHERE tableoid = 'leaf'::regclass AND NOT (<constraint of leaf>);
```

An UPDATE that leaves the key alone still checks the partition and moves the row (`ExecCrossPartitionUpdate`); verified on PostgreSQL with a leaf whose bound was changed behind its back, and goopg's loop does it for int keys. DELETE plus INSERT is worse:
it fires ON DELETE CASCADE and needs a column list. If the key already exists in the right partition, the move fails with 23505 and the owner has to choose a row. A table with an overlap is repaired by DETACH first.

### Form of the bounds

`pg_class.relpartbound` has two forms. The form is the only mark; there is no flag for the cluster.

| | Old form: `FOR VALUES …`, `DEFAULT` | PostgreSQL's: `{PARTITIONBOUNDSPEC …}` |
|---|---|---|
| Written by | goopg up to now | PostgreSQL; goopg for new tables |
| Hash function | goopg's old one | PostgreSQL's |
| Rows | placed by the old code, perhaps wrong | placed or checked by the new code |
| Pruning, ordered append, partitionwise | no | yes |

- **One form per parent.** The form of the present partitions decides that of a new or attached one; a parent without partitions gives the new form. Two hash functions below one parent are therefore impossible. If both forms are found (damage), the table is broken. Each level of a tree has its own form, and pruning stops at the first level in the old one.
- **Existing code.** `internal/nodes` has `Out`, `Read`, `Const` with PostgreSQL's datum bytes, and constructors for 18 types; column defaults, policies, publications and views use it. New there: `PartitionBoundSpec` and `PartitionRangeDatum` in `ir.go`, `outfuncs.go`, `readfuncs.go`
  (fields in the order of `outfuncs.funcs.c`, all locations -1). A `Const` for any key type, also uuid, enum and user-defined ones, takes `constlen` and `constbyval` from pg_type and its bytes from the encoder of heap tuples (`executor/codec.go`), not from a constructor per type. inet, cidr, macaddr, bit, money and the like are written in PostgreSQL's form; an enum value is its OID; jsonb, ranges and composite values keep goopg's text.
- **Writer**: the executor, once, in CREATE ... PARTITION OF and ATTACH, after the bound is evaluated. It keeps the string in `PartitionBound.Stored`. Both producers of pg_class rows (`catalog/catalog.go:9203`, `executor/pg18_user_catalog_rows.go:566`) copy `Stored`, so a later ALTER, RENAME or SET SCHEMA cannot change the form. In the old form they copy the old text.
- **Reader**: `initdb/open.go:4362` chooses by the first character: `{` → `nodes.Read` and the decoder of heap values, otherwise `ParsePartitionBoundText`. An error is no longer ignored: the table is broken.
- **Key**: the same for `pg_partitioned_table`. New tables get PostgreSQL's row: `partattrs`, `partclass`, `partcollation`, `partexprs` as node list (the old key text if goopg cannot write the expression as nodes), `partdefid`, updated when the default partition comes or goes (`update_default_partition_oid`). The reader takes both. The catalog shows no rows of this table in SQL today; it shows them after this.

What the statements do:

- **ATTACH** evaluates the bound, compares it (`CheckNewBound`), scans the rows with the parent's hash function, writes the form of the parent. A partitioned table that is attached keeps the form of its own partitions: the scan has checked its leaves against the new bound, not the levels below.
- **DETACH** clears `relpartbound` as now. The table itself keeps nothing of the form; the partitions below it do. When the last partition in the old form is gone, the next one gets the new form.
- **ALTER**: a type change of a key column is refused (42P16, exists). RENAME of a column or table changes no bound, as bounds contain neither.
- **`pg_get_expr`** (`executor/expr.go:14617`) passes text through. For `{PARTITIONBOUNDSPEC` it deparses like `get_rule_expr`: `get_const_expr` without a type label, so `IN ('1.5')` for float8, `IN (1.50)` for numeric(4,2), `'3000000000'` for int8, MINVALUE and MAXVALUE bare. `relpartbound::text` shows the tree, as in PostgreSQL.
  `pg_get_partition_constraintdef`, `\d+` and `satisfies_hash_partition` take the function of the table.
- **pg_dump** uses `pg_get_expr`, so a dump does not contain the form, and what is restored gets the new one. See below for the option it needs.
- An older binary cannot read the new form and would load the partition without a bound. Downgrade is not supported; the release note says so.

**From the old form to the new one**: `goopg check-partitions -D <dir> [--move] [--convert]`, offline, per tree of partitions, one transaction for each:

1. The query above over all leaves; with `--move` the statement above, until nothing is left. Broken tables are only reported.
2. `--convert`: write bounds and keys of the whole tree in the new form. For RANGE and LIST that is a change of the catalog and no row moves, since both forms mean the same bounds.
3. If the tree has a hash level: after 2 the constraint uses PostgreSQL's function, so about (n-1)/n of the rows of n partitions are misplaced. The same UPDATE through the root moves them, leaf by leaf, and the query must then find nothing, else the transaction is rolled back. No duplicate can arise if step 1 was clean.
   It needs room for the moved rows twice until VACUUM and writes them to the WAL.

4. The names of columns that an old RENAME left unchanged in the catalog rows of partitions and child tables (loading repairs them in memory only; pg_dump reads the catalog) are written, also for plain inheritance.

The command runs the server in its own process, on a socket in a private directory, with autovacuum and logical replication off, and works through SQL. What SQL has no words for are three functions that only this server has (`executor/partition_maintenance.go`): the state of a table, its rows in the heap of a parent, the conversion.
A tree with a foreign partition below a hash level is not converted. The guide is `docs/reference/partition-upgrade.md`.

A table is thus pruned exactly when its form is new; the state "rows are checked" needs no mark of its own. Without the command everything works as today, without pruning, and the start logs one WARNING with the names of the tables in the old form.
Without a stop of the server: `CREATE TABLE new (LIKE old INCLUDING ALL) PARTITION BY …`, its partitions, `INSERT INTO new SELECT * FROM old`, rename; or dump and restore.
The present pruning of foreign targets (`foreigntree.go`) continues for both forms: it never skips local partitions.

**Clusters of PostgreSQL.** goopg cannot read their partitions today: INSERT into the partitioned table stores the row *in the parent itself* (checked for hash and numeric RANGE), where PostgreSQL never looks. With the reader above they work as tables in the new form.
Refused, until read: relkind `p` without a usable key, or a partition with an unreadable bound. SELECT works; with an unusable key, INSERT, COPY, a moving UPDATE, CREATE ... PARTITION OF and ATTACH raise XX000 `could not read the partition key of relation "%s"`, with an unreadable bound a row that fits no other partition raises 55000 as above.
Not readable are bounds of the types jsonb, range and composite, whose values goopg stores in another form than PostgreSQL, and key expressions with COALESCE or CASE.
Rows that an old goopg has already put into the parent: `SELECT count(*) FROM ONLY` does not show them for relkind `p` in PostgreSQL. `check-partitions` reads the heap of a parent that has a file with pages, and `--move` inserts them through the root.

### Dump and restore

pg_dump loads each partition by name, so a misplaced row fails with 23514 and the whole COPY with it. Checked, goopg to PostgreSQL: both partitions of a hash table arrive empty; with `--load-via-partition-root` all 100 rows arrive (52 and 48), and all rows of the date table.
Release note and user guide say: take the dump with the *new* binary and with `--load-via-partition-root`, for hash tables in the old form always, for other tables unless the check found nothing. A dump of PostgreSQL loads into goopg without the option, as its CREATE statements make tables in the new form; only a data-only dump into an existing hash table in the old form needs it.
Before that, detach overlapping partitions and those with empty ranges, which PostgreSQL refuses (42P17). The option does not help with bounds of the kind `&{50 1.2}`: a dump taken with the old binary fails at ATTACH.

## 4. Pruning

### What PostgreSQL does

`prune_append_rel_partitions` (partprune.c:779) is called by `expand_partitioned_rtentry` after the restrictions of the relation are known.
`gen_partprune_steps_internal` turns the clauses into steps; `match_clause_to_partition_key` (:1819) accepts btree operators of the
key's opfamily, `<>` for LIST only, IN and `= ANY` for constant arrays, NullTest, boolean keys, OR and AND; `get_steps_using_prefix` builds
multi-column steps. `get_matching_{hash,list,range}_bounds` evaluate them. At run time `make_partition_pruneinfo` (:224)
gives Append and Merge Append a `PartitionPruneInfo`; `ExecDoInitialPruning` evaluates steps with external parameters and stable
functions once, `ExecFindMatchingSubPlans` those with PARAM_EXEC again whenever such a parameter changes.

### Change

- **Steps** in `internal/partition/prune.go`: `StepList` makes them from comparisons and `Desc.Matching` evaluates them, with the three
  targets (planner, initial, exec) and the flags `contradictory`, `has_mutable_op`, `has_mutable_arg`, `has_exec_param`. The clauses are
  `optimizer.Expr`, so the matcher of clauses is in `optimizer/partprune.go`.
- **Not ported** are two defects of PostgreSQL 18.3 that lose rows of a default partition. `get_matching_range_bounds` without values leaves out
  a gap at the end of the bounds, so `a IS NOT NULL AND (a > 7 OR a > 8)` has an empty intersection; and it takes a bound like `(5, MAXVALUE)` for
  the end of all keys, so `a = 6 AND b < 7` finds nothing. goopg scans the default partition in both cases.
- **Constants.** The planner needs values of the key type. `partkey_datum_from_expr` corresponds to a hook `optimizer.EvalPruneArg`,
  set by the executor; the planner calls it for immutable expressions only. An error in it means "no pruning
  by this clause" here; the error is raised when the clause runs. PostgreSQL's constant folding would have raised it earlier anyway.
- **Comparison across types.** `a < 2.5` for int `a` is `numeric` comparison of a cast column and matches no key in PostgreSQL either.
  int2/int4/int8, date/timestamp/timestamptz and name/text are in one opfamily: use the cross-type function of the family.
  date and timestamptz compare by the session time zone, which is stable, so only run-time pruning may use it (`has_mutable_op`).
- **Where.** goopg expands the tree while planning FROM (`planScanRangeVar`, `optimizer/planner.go:5584`), before WHERE is known, and distributes
  the restrictions later. Prune at one function, `pruneAppendRel`, called
  (a) in the join search when the leaf gets its restrictions, before it is sized (`joinsearchseam.go`, for a single relation too),
  so that rows and costs are those of the live partitions, and
  (b) in `planOnce` next to `pushAppendRelRestrictions` (`prunePlan`) for relations the search does not see.
  It includes ON conditions of the nullable side, and constants derived from equivalence classes (`r.a = s.a AND s.a = 5`).
- **Result.** Survivors rebuild the chain with `rebuildUnionAllChain`. One survivor becomes the bare member with the alias of the parent
  (`Seq Scan on r1 r`), none becomes `dummyRelResult`. A bare table is another kind of leaf from the start of planning (index paths, parallel scans, foreign
  joins), so the statement is planned a second time with the partitions found (`planPruned`) if a table is left with one.
  A partitionwise join compares the bounds before pruning and joins the partitions that are left on both sides. A table left with one partition takes part too (`singlePartScheme`), so that the other table is limited to the partner. Children are numbered among the survivors (`r_1`, `r_2`), and the size of the range table,
  on which later aliases depend, counts only them, as PostgreSQL does not open pruned children. Planning must still lock and check privileges of the parent only.
- **Multi-level.** `newPartScheme` returns nil for a sub-partitioned table. Replace by a tree of `partition.Desc`; pruning walks it, and the append stays flat.
  One `PartitionedRelPruneInfo` per level, as `make_partitionedrel_pruneinfo`.
- **Run time.** `SetOp` gets `Prune *PartitionPrune` (`optimizer/partprunerun.go`): the steps of both kinds, each with the levels of the
  tree and a map from partition to member. It is attached to the finished plan, after the parameters of subplans are numbered, and reads the
  clauses from the Filter above the Append and from its first member: quals, index keys, bitmap quals, conditions sent to a server.
  So that the members have them, conditions with outer references and InitPlans now move into the members, as in PostgreSQL.
  `setOp` and `asyncAppendOp` ask it for the valid members at each open: the initial steps again too, as a goopg plan is opened more than
  once. An error in a value removes nothing; the scans, which evaluate the condition too, raise it or not.
  `enable_partition_pruning` is also read then. `Subplans Removed: n` is printed for initial pruning, also by plain EXPLAIN of EXECUTE;
  if all are removed, the Append has no child in EXPLAIN (checked:
  `Append` / `Subplans Removed: 2`). Members that exec pruning skips print `(never executed)`. No request is sent to a removed member.
  A foreign partition keeps the conditions with values of the execution as recheck conditions even if they are sent, so that its Append can prune by them.
- **Constants of joins.** A constant on the key reaches the other relation by the equivalence class, also into the relation of IN, EXISTS and NOT EXISTS (`deriveOuterLinkConstants`).
  Parameters and the values of InitPlans are such constants too (`memberIsFixed`).
- **Subqueries, views, CTEs.** Conditions on their columns go into them before they are planned (`pushWhereQualsIntoSubqueries`), so that the partitions inside are pruned. This includes a simple
  subquery that PostgreSQL pulls up and goopg does not (JOIN USING, outer joins).
  Only conditions on plain columns, and none with a sublink; PostgreSQL also moves those with an InitPlan.
- **Joins.** `a JOIN b USING (k) WHERE k = $1` prunes both sides: a parameter is a constant of an equivalence class. With a partitionwise join it asks all
  shards, as in PostgreSQL, because an Append of joins is not pruned at run time; only an outer join with such a condition is never partitionwise.
  PostgreSQL avoids this with a custom plan, which goopg does not make for prepared statements.
- **UPDATE, DELETE.** `optimizer/foreigntree.go:408-571` (`partitionExcluded`, `keyExcluded`) is an own small pruning for foreign targets only.
  It is replaced by the common function in both the local loops, where it runs at the start of the execution, and `planForeignMembers`; with bounds in the old form foreign members are no longer pruned either. This keeps the rule in one place until section 6.
- `enable_partition_pruning` is declared (`utils/misc/defaults.go:1560`) but read nowhere. Add it to `PlannerSettings`, to the reader
  (`postmaster/dispatch.go:1701`) and to the key of the plan cache (`:1838`). A cached generic plan prunes at run time, never by a value of a parameter.

- Pruning uses a level of the tree only if its bounds are in the new form and its `Desc` is not broken (section 3): `Desc.Sound()`, asked by planning, run time, ordered appends and partitionwise joins. In the old form all partitions of the level are members, as today. The steps use the hash function of the table, which is then always PostgreSQL's.

Cost of planning twice, in instructions per statement (thousands; user mode, whole server; pgbench with one client; `select b from r where a = :x`
with a random value; 100 range partitions with a primary key; `s` is the same as a plain table):

| statement | before P17-4 | with P17-4 and P17-5 |
|---|---|---|
| `r`, simple protocol (one partition is left, planned twice) | 73,100 | 5,300 |
| `r`, `a = :x OR a = :y` (two are left, planned once) | 87,300 | 6,100 |
| `r`, prepared (generic plan, pruned at run time, planned once) | 33,400 | 3,500 |
| `r`, the same text again (cached plan) | 25,500 | 410 |
| `s`, simple protocol | 760 | 780 |
| `s`, prepared | 257 | 264 |

The second planning sees one table and costs about as much as planning a query of a plain table (0.8 million with its execution); most of the
rest is the first planning, which still opens every partition. It is done once for each plan, so a prepared statement or a cached one
does not repeat it.

Risk: a wrong step silently loses rows, and so does a right step over a misplaced row. The first is tested with `enable_partition_pruning` off and on, the second only with a data directory of the old binary, see section 11.

## 5. Constraint exclusion

`relation_excluded_by_constraints` (plancat.c:1610) is called for every base relation (allpaths.c:364) and every child (:1050).
In order: a constant false or NULL clause; then, by `constraint_exclusion`, nothing (`off`), only appendrel members (`partition`), or all
(`on`, then with the partition constraint of a partition that is named directly); restrictions that refute each other (weak refutation);
constraints refuted by the restrictions (strong).

Done (P17-6):

- `optimizer/predtest.go` is a port of `predicate_implied_by`, `predicate_refuted_by`, both recursions, `clause_is_strict_for` and the operator
  tables. Operators are btree strategies; the comparison of two constants is evaluated by a hook of the executor. Arrays
  longer than `MAX_SAOP_ARRAY_SIZE` (100) are not taken apart. `TestPredicateProofs` has the statements and answers of PostgreSQL's `test_predtest` module.
- `optimizer/relexcluded.go` (`relExcluded`, `excludedMembers`). Constraints: validated and enforced CHECK, NOT NULL,
  NO INHERIT only if the table is scanned without children. Expressions with functions that are not immutable are left out on both sides.
- It is called where section 4 prunes: `pruneAppendRel` also removes the members that are excluded, now of inheritance trees too, and plans again
  if one is left; a base relation becomes `dummyRelResult` in the join search and in a query of one table. A join
  with a dummy input on the side that it needs is a dummy too.
- Constants that contradict each other for one column (`a = 1 AND a = 2`) are found whatever the setting is, as by `process_equivalence`
  (`contradictoryClasses`).
- The proofs trust CHECK constraints, so two defects had to go: a check of a `char(n)` column saw the value cut to one character, and
  an unnamed CHECK in `CREATE TABLE … PARTITION OF` was dropped. Rows that an older binary let in are not looked for.

Differences that remain, none in the rows:

- With `on`, the partition constraint of a partition that is named directly is tested by pruning its root, not by proofs.
- The executor finds the tables of a local UPDATE or DELETE itself, so its plan is not replaced by a Result, and the scan finds no row (until section 6).
- A relation on the inner side of a semijoin or antijoin is scanned with its contradicting conditions: the join search takes only scans there.
- A member is not excluded below FOR UPDATE of an inheritance tree, where the condition is evaluated above the append, nor below a view of such a tree
  (partitioned tables too) that is not pulled up: goopg moves no condition into it. As built (P17-8), views that a subquery in their place would be pulled up for are (05 §3).
- goopg does not derive `s = '2020-01-01'` for a timestamp from a date that it equals, so such a member is scanned. On the other hand it keeps
  every `a = constant` where PostgreSQL keeps one of a class, and so sometimes excludes more.
- `provePartialIndexPredicate` and `predicateImpliedBy` stay for now. Their replacement would let partial indexes win in more plans; that is
  a task of its own (P17-13) as it can change gated plans.

The core does not mention foreign tables here: they are base relations with CHECK constraints. That PostgreSQL trusts a CHECK of a foreign
table is what lines 1744 to 1758 test.

## 6. UPDATE and DELETE as one plan

PostgreSQL (since 14) plans the source once: an Append over the target's members is joined with the rest and gives `tableoid`,
`ctid` or the wrapper's row identity as junk columns (`add_row_identity_var`, `distribute_row_identity_vars`, appendinfo.c); one ModifyTable
picks the result relation by `tableoid` (`ExecModifyTable`, `ExecLookupResultRelByOid`).

**Done** (06 §6, 12 §6): one plan, one loop, rows given to the members by `tableoid`, for local trees and those with foreign members. What follows is the state before, and the plan.

goopg has three designs: loops for local targets, `planForeignChange` for a foreign one, and `ModifyTree` (06 §6), which plans each foreign
member on its own and runs the loop for the local ones. That is why "other tables are read once for each foreign member", why the join is not in EXPLAIN,
why 15 upstream lines have the reason `inherit`, and why local joins are quadratic.

Change:

- The node `ModifyTable` for one plain local target, its child query (`planChangeQuery`) and the row functions are P16-11 (document 12 §6, with 10 §13). The junk columns `tableoid` and `ctid` of an Append's members come from P14-7b (10 §10).
  **P17-10 adds**: more than one result relation, chosen by `tableoid`; NULL in the identity columns that a member does not have; foreign members with what `AddForeignUpdateTargets` asks for; moves between partitions; the old row where a member's triggers or RETURNING need it.
- The interface that P16-11 has to offer for that. `updateRow(target, tid, newRow)` is not enough: after a concurrent change NEW is computed again from the newest version (`ExecGetUpdateNewTuple` in the retry of `ExecUpdate`), as `SET b = b + 1` shows. So a result relation carries the way to the new row, not the row:

  ```go
  type ResultRel struct { Table *catalog.Table; IdentCol int; Project *UpdateProjection } // ri_projectNewInfo: SET columns from the plan row, the others from the old row; columns mapped per member
  func (m *modifyTable) updateRow(rel *ResultRel, tid ItemPointer, planRow Row) (tmResult, error)
  func (m *modifyTable) recheck(rel *ResultRel, newest Row) (planRow Row, ok bool, err error) // EvalPlanQual: the child again with this row and the marked rows of the others
  ```

  `updateRow` reads the old version, projects NEW, fires triggers, writes; on an updated row it locks the newest version, calls `recheck`, and projects again from *both* results. `recheck` replaces the target by `rel`, one member of the Append, and lets the other members return nothing
  (`EvalPlanQualBegin` marks the other result relations as done); goopg's `epqplan.go` does not know this for an Append. If the row was moved to another partition, the error is 40001 `tuple to be locked was already moved to another partition due to concurrent update` (heapam_handler.c).
- Halloween: the child must read with the statement's snapshot and command id. The present loops partly collect first; keep that until tested.
- Foreign members: `PlanForeignModify` per result relation, `PlanDirectModify` when the member's subplan is a bare foreign scan. With one Append this is
  asked per member as in `make_modifytable`. `ModifyTree` and `planForeignMembers` go away.
- EXPLAIN: `Update on r` followed by one line `Update on r1 r_1` per live member; `Result` above the Append where PostgreSQL has it, columns in VERBOSE.
- Order: rows are changed in the order of the plan, which can change the order of RETURNING for joins. PostgreSQL's order results from the same plans.

Risky are the isolation tests, triggers, RI, WHERE CURRENT OF and views. MERGE over trees follows after P16-12.
Smallest useful step if it is not done: section 2 plus pruning in the loops. The speed of joins and the `inherit` lines then stay.

## 7. Appends

- **Merge Append** (`generate_orderedappend_paths`, allpaths.c:1749). `addMergeAppendRelChildPaths` needs a `partScheme`, so inheritance and UNION ALL
  sort above the Append. Take any appendrel: for each useful pathkey, the cheapest presorted path of each member or a Sort above its cheapest one.
  An ordered plain Append needs partition bounds (`partitions_are_ordered`) and stays limited to those, now also with a default partition that is pruned.
- **Order into foreign members.** The members' paths come from the wrapper's `GetForeignPaths`, which already offers `ORDER BY` paths for
  useful orders (05 §3). `appendChildRel` (`optimizer/partitionwisejoin.go:136`) accepts only `*SeqScan`; let it take a `*ForeignScan` with the child's own `FdwRelContext`,
  the column map of the member and the child's equivalence members (`add_child_rel_equivalences`).
- **Flattening** (`accumulate_append_subpath`, and `pull_up_simple_union_all`): UNION ALL over a partitioned table gives one append. Without it neither
  order nor pruning reaches the inner members.
- **Parameterized paths** (`get_cheapest_parameterized_child_path`, :2048). `optimizer/paramappend.go` builds them only for UNION ALL members with index or bitmap scans. Extend to partition
  and inheritance members and to foreign paths with `RequiredOuter`; all members must have the same outer relations. Exec pruning then applies per outer row.
  As built (P17-7): `appendrelmember.go` makes a relation of every member, with the restrictions, columns and statistics of its table (`splitAppendMember`, `memberRel`), local or foreign; the sizes of all members are known before the first path is made.
  `flattenAppendRels` runs before the search and pulls the members of an append below into the one above when they only choose columns (`SetOp.pulledUp`). An append whose order the plan relies on is not asynchronous (`SetOp.ordered`).
  A member without an index for the parameter reads its table with the clause as a filter, as PostgreSQL's does.
- **Restrictions into members.** `pushAppendRelRestrictions` leaves clauses with outer references and sublinks on the Append. PostgreSQL
  gives each child its translated copy of every restriction (`apply_child_basequals`, inherit.c:842). A sublink that is copied to n members is one SubPlan or InitPlan printed n times.
- **One-time filters**: `gatePseudoconstantQuals` puts one Result above the append; PostgreSQL has one in each member, since each child has the pseudoconstant clause.
  Apply it to the members' paths. This holds for UNION ALL subqueries with a qual pushed into them, too.
  As built (P17-8): `gateAppendMembers` moves it at the end of planning, for appends of inheritance children, partitions, partitionwise joins and pulled up UNION ALLs. The paths are all the same with it,
  as PostgreSQL adds the Result in `create_gating_plan` too. Run-time pruning, row locks and EvalPlanQual look through the Result. `(A) UNION ALL (B)` is `A UNION ALL B` for the parser, as in gram.y; a compound in parentheses, or a member
  with its own ORDER BY or LIMIT at the left, still makes the UNION ALL one that is not pulled up, with the Result above.
- **Target list**: `apply_scanjoin_target_to_paths` (planner.c:7829) gives the target to every member of a *partitioned* relation; for inheritance and UNION ALL a
  Result remains above (line 4205). Doing this makes the foreign members fetch only what is needed ("a scan below an append reads all columns"). It depends on the area "target lists", which decides how scans compute their columns.
- **Rescan** (async list). The plan has no Materialize, but `join_nl_stream.go:195` wraps such an inner side in a `materializeOp` unless `GOOPG_NL_BARE_REEXEC=1`.
  The reason in the comment is one query, the second statement of TPC-DS Q14 (11 s to over 300 s). PostgreSQL has no such cache: each node has a rescan (`ExecReScan`), and only a Material in the plan keeps rows.
  As built (P17-9), this is decided by a property of the operator: `rescansItself` looks through projection, filter and instrumentation, and finds an operator whose `Open`, when it is open already, is its rescan. The join opens such an inner side again; any other keeps the cache as a debt.
  These are `foreignScanOp` (`ReScanForeignScan`) and `asyncAppendOp` (`ExecReScanAppend`, for its local members too); `seqScanOp`, `setOp` and joins are not yet, so no plan of the benchmarks changes. RIGHT and FULL joins keep the cache, since they know the rows of the inner side by their number. Each further operator is a change of its own with the plan and time gates,
  and with the last one the cache and `GOOPG_NL_BARE_REEXEC` go away. The join knows nothing of foreign tables. An ordinary (not asynchronous) append over foreign scans keeps the cache until `setOp` has it.
  Rows that two sessions change meanwhile cannot differ, the remote transaction is REPEATABLE READ.

## 8. Partitionwise join

`tryPartitionwiseJoin` (`optimizer/partitionwisejoin.go:39`) handles `sjinfo == nil`, two base appendrels, equal bounds, SeqScan members.
In PostgreSQL the join relation itself is partitioned (`build_joinrel_partition_info`, relnode.c:1985): it has the scheme, the key expressions and child
relations, so that joins of joins, and grouping above, find children. Change:

1. `RelOptInfo` gets `part *partInfo{desc, partExprs, nullablePartExprs, partRels []*RelOptInfo}`. Base appendrels get it from the pruned tree of section 4; pruned
   partitions are nil entries. `buildJoinrelPartitionInfo` sets it for join relations, `have_partkey_equi_join` also accepts equivalences known from classes.
2. Join types: translate the `SpecialJoinInfo` (`build_child_join_sjinfo`, joinrels.c:1644). Empty children (:1505 ff.): inner and semi joins skip the pair if
   either side is empty, LEFT and ANTI if the outer side is, FULL if both are. If a child of a pair that is not skipped was pruned (nil, not merely dummy), the whole join is not partitionwise.
3. Members: index, bitmap and foreign paths besides the SeqScan, as in section 7.
4. For every child pair `makeJoinRel`'s steps run in PostgreSQL's order: local paths, then `addForeignJoinPaths` (`foreignjoin.go:113`), which works from the two
   `foreign` contexts of its inputs. The child relations have them after 3, so the wrapper is asked per pair and nothing in the wrapper changes. `foreign_join_ok` sees child
   relations; the names in `Relations: (public.ftprt1_p1 t1_1) INNER JOIN …` come from the child's alias.
5. Different but compatible bounds (P17-13): `Key.Merge` (`partition/merge.go`) is `partition_bounds_merge` (partbounds.c:1118) for lists and ranges. It gives the bounds of the join and the pairs of
   partitions, or nothing if one partition would have two partners. A join keeps them in its `relPartition`, so that joins above it merge again.
6. Paths: cheapest total, cheapest startup and ordered paths of the children through the same function that builds appends for base relations
   (`generate_partitionwise_join_paths` calls `add_paths_to_append_rel`). No partial paths of children: goopg makes parallel plans by a Gather that is put on finished paths, so partitionwise
   joins stay serial there. Difference to PostgreSQL only with parallel workers; the difference tests run without.
7. `EXISTS` over a partitioned table stays a `SubPlan` filter today. Its conversion to a semi or anti join belongs to the join area; with it, 2 applies.
8. FOR UPDATE: done with P14-7b. The rows have `tableoid` and `ctid` as junk columns (`preprocess_rowmarks`, `expand_single_inheritance_child`), so LockRows takes the
   same plans as other queries. `KeepAppendRelsWhole` remains for UPDATE, DELETE and MERGE.

Built in P17-11 (`partitionedrel.go`, `partitionedforeign.go`): `relPartition` with the members, key expressions and nullable key expressions of a relation or join; inner, outer, semi
and anti joins, n-way, FULL JOIN over FULL JOIN across join searches (`asItem`); children that are joined on their server. Two things follow PostgreSQL that are easily missed: an
Append in the order of the partitions is for base relations only (`IS_SIMPLE_REL` in `generate_orderedappend_paths`), joins get a Merge Append; and a relation whose whole row
is read is not joined by partitions, which includes every query with a row mark on foreign partitions.

A tree of which one foreign partition is left is that foreign table for the join search (`inOrderOf` gives it the parent's column order, unless it is the table to change).
Its relation is still the parent, which has no wrapper in PostgreSQL. So `foreignInputOf` (`foreignupper.go`) and `makeJoinRel` do not offer the wrapper its
GROUP BY, aggregates, LIMIT or joins (`FdwRelContext.isMember`); partitionwise join and aggregation do, if they are on. The same holds for the only member
that is left of a UNION ALL (`ForeignScan.alone`). A partition that the query names itself is a foreign table like any other.
Test: `TestPort_PostgresFdwShardingSingle`. Until 2026-12-28 all of this was sent.

A grouping that reads sorted rows returns sorted groups, and those of the server have no order. At the same cost the local one stays then
(`Aggregate.sortedOn`), as in `add_path`.

Open: a subquery below an outer join is not pulled up, so its partitions are not seen.

`enable_partitionwise_join` and `enable_partitionwise_aggregate` are off by default, as in PostgreSQL (P17-25, owner decision of 2026-12-24). They were on until then,
while `pg_settings` said off. Planning without a session has them off too.

## 9. Partitionwise aggregation

`enable_partitionwise_aggregate` was read nowhere before P17-12. PostgreSQL: `create_ordinary_grouping_paths` (planner.c:4031) chooses FULL if GROUP BY contains all
partition keys with the same collation, else PARTIAL if the aggregates allow it, else none; no grouping sets. `create_partitionwise_grouping_paths` (:8064)
calls it for each child with translated target and HAVING, and appends the results: FULL into the grouped relation, PARTIAL into the partially
grouped one, above which a Finalize Aggregate runs. The wrapper is asked in each call: `UPPERREL_GROUP_AGG` (:4152) and `UPPERREL_PARTIAL_GROUP_AGG` (:7625).

- Setting `EnablePartitionwiseAggregate` (default off), read and part of the plan cache key like the others.
- `createGroupingPaths` (`optimizer/groupingpaths.go`) takes the input relation; with `part != nil` it recurses over `partRels`. The input is the join
  relation of section 8 or a single base appendrel, so grouping must run before the search's result is lowered to nodes. Today the search returns a finished node. Return
  the relation with it (`searchResult{node, rel}`), and lower the chosen child paths through `createplanpartitionwise.go`.
- PARTIAL without a Gather: `Aggregate` has `AggModePartial` and a `PartialSource`, which `partialaggpaths.go` builds only below Gather. The executor needs
  Finalize over an Append of Partial aggregates, by hash and sorted (line 3359: Finalize GroupAggregate over Merge Append).
- `pushForeignUpper` (`foreignupper.go`) is a pass over finished nodes, not a stage. For children the call must come at the stage: `addForeignGroupingPaths(childInput, childGrouped, extra)`
  invokes `GetForeignUpperPaths` with the child's context. The original ignores the partial stage (`postgresGetForeignUpperPaths` handles GROUP_AGG, ORDERED and FINAL only), so partial aggregates run locally over foreign scans, which
  gives the plans of lines 3980 and 3987. Moving the top level to the stage is not needed here.
- The parent's name is not used by any scan, so PostgreSQL gives it to the first child: `r, r_1, r_2, r_3`, and `Group Key: r_1.b`. In goopg the name assignment is by source position; extend the per-level map of EXPLAIN to child relations.

Built in P17-12 (`partitionwiseagg.go`, `groupPartitions`; children are lowered through `createplanpartitionwise.go`). Grouping stays a stage after the search: it reads the relation that the
search left (`relPartition`, section 8) instead of being given it as a parameter, and files its paths beside those of `createGroupingPaths`. FULL or PARTIAL is decided per level: `ev` by tenant, then
by day, grouped by tenant gives a whole grouping per tenant, each a Finalize over partial groupings of its days. A partition that is partitioned itself is a member with a `part` of its own (`partitionBuilder`,
`partitionedrel.go`), which joins and groupings go down into; `flattenAppends` is `accumulate_append_subpath`. A child whose grouping is complete is offered to its wrapper (`foreignGrouping`), with HAVING; partial ones never are, as in the original.
DISTINCT is a Unique or a hash over the appends (PostgreSQL has no partitionwise DISTINCT); `addPresortedDistinctPaths` takes every input that has the order, so that the shards sort.

Rules of PostgreSQL that decide plans here: an ordered Append starts with the sum of its children's startup costs, another with that of the first; one child alone has no Append and no cost of one;
the size of a partition that was never analyzed is guessed for each partition, not divided; the join selectivities of a merge join are those of the partition's own columns. `get_variable` names the column of an Append after
the topmost parent if that is one of the Append's relations, else after the first child (`Group Key: ev_1.tenant`, `SetOp.SubpartitionMerge`).

A foreign member returns the columns that are read above the grouping, in the order of the select list, ORDER BY and GROUP BY
(`columnsAboveGrouping`); the others are NULL in the row of the Append. Open: the names of columns inside an expression over the Append of a sub-partitioned partition; no parameterized paths of sub-partitioned members; no partial (parallel) paths of children.

## 10. Entries that remain

- Difference in cursor numbers of local members, nested append opened late, FOR loops reading all rows, WITH: executor order, not planning; stays listed.
- "each partition is analyzed in the transaction of the statement" and the trigger entries belong to the areas of DDL and DML.
- "The foreign members of a target are read one after the other" goes with section 6.

## 11. TPC-H and TPC-DS plans, and tests

How the gated plans stay as they are:

- Their tables have no partitions, no inheritance children, no foreign tables and only default settings. Pruning, partitionwise joins and aggregates and
  inheritance appends start from `part != nil` or an inheritance append, which never occurs there. Partitionwise settings are off.
- What can reach them is code for UNION ALL (TPC-DS: Q2, 4, 5, 11, 14, 23, 33, 54, 56, 60, 66, 71, 74, 76, 77, 80) and exclusion, since `partition`
  also examines members of UNION ALL. Flattening, Merge Append, parameterized paths and gating Results are therefore separate commits (P17-7, P17-8). For each,
  the captured plans of both suites are compared before and after; a changed plan is accepted only if it becomes PostgreSQL's, otherwise the arm is limited to partition, inheritance and foreign members.
- No constant of the cost model changes. `cost_append` and `cost_merge_append` exist and get new callers only.
- UPDATE and DELETE do not occur in the queries. pgbench runs them: `ModifyTable` must keep the direct index path for one plain table.
- Each planner task runs `scripts/tpch-spotcheck.sh`, the SF0.25 sweep and the plan comparison.

Tests beside the difference lists:

- `internal/partition`: table tests per type for route, overlap, order; hash values against a file recorded from PostgreSQL (all hashable types, seeds 0 and the partition seed).
- Pruning property test, on fresh tables, so it tests the steps and not old data: random clauses over int, text, date and numeric keys, three strategies, two levels, NULLs and defaults; the rows with pruning on, with it off, and
  by a full scan of the leaves must agree; the list of scanned partitions must be PostgreSQL's (recorded).
- **Data directory of the old binary.** 79d9d5008 creates it and is stopped; a generator script and the compressed directory are kept in `testdata`, so that the old binary need not be built. Contents: date and numeric RANGE with a default partition, int leaves with rows inserted by name, an attached table
  with a row outside its bound, `IN (1.5)`, a pointer bound, two overlapping and one empty date range, a sub-partitioned table, a hash table. P17-2a: starts; WARNINGs; bounds and a renamed key read back; overlap raises the error for a key in both and routes others; a row inserted into each table lands right. P17-2d: the query finds exactly the known rows; `--move` moves them; the query then finds none; `--convert` changes the form and two more starts read it; a kill during the command leaves the old state.
  P17-3: the old hash table keeps its placement, its unique keys are found, and new rows go where the old ones are; a new hash table in the same cluster has PostgreSQL's placement; `--convert` moves the rows to PostgreSQL's partitions. P17-4: every query of the property test over this directory *before* the conversion (all partitions scanned)
  and *after* it (pruned), equal to the full scan of the leaves.
- **Data directory of PostgreSQL 18.3** with hash, RANGE (numeric, date, two keys, expression) and LIST (uuid, enum) tables: goopg starts twice, reads, inserts, adds a partition; PostgreSQL then opens the same directory, `relpartbound` and `partexprs` written by goopg are equal byte for byte to its own for the same statement, and its
  query for misplaced rows finds none.
- Round trip: dump of the directory with the new binary into PostgreSQL and back, with and without `--load-via-partition-root`; the first gives all rows, the second fails for the hash table in the old form and nothing else once the rows are moved.
- `predtest`: the cases of `src/test/modules/test_predtest`, recorded. Regression cases `partition_prune`, `partition_join`, `partition_aggregate`, `inherit`, `constraints`: number of differing lines must fall.
- DML: local tables, multi-level trees, EPQ (isolation specs `partition-key-update-*`, `eval-plan-qual`), triggers.

## 12. Constraints of a new table

As built (P17-20): the parser gives CREATE TABLE and ADD COLUMN one list of constraints in the order of the text, `CreateTableStmt.Constraints`; a partition's columns are `ColumnDef`s without a type. `executor/table_constraints.go` does what `transformIndexConstraints`, `MergeCheckConstraint` and `MergeChildAttribute` do with them, the same for a table and a partition. Before, `PARTITION OF` dropped NO INHERIT, NOT ENFORCED and the names of keys, refused table constraints other than CHECK, and an INHERITS child dropped its own default.

A row that goes through the parent is checked against the foreign keys of the partition where it is stored and of the partitions above it (`partitionForeignKeys`). The error names the parent's constraint if both have the same one.

goopg stores virtual generated columns, with the value of the table that has the row. If a child computes one in another way than the table that the query names, the value is computed again when the row is read: by the projection of the member (`buildInheritanceRemapProject`), by `dmlMember.toTarget` and `rowOfParent` for DML, and for a foreign member by its scan, which gets the parent's expressions (`readThrough`). What the query does not read is not computed (`dropUnusedVirtual`).

Known difference: `attinhcount` of a column that a child defines too is 0.

## 13. Statistics of a tree

`ANALYZE` took the statistics of a tree (`pg_statistic.stainherit`) only if it had a foreign member, and the planner read none: a scan of a partitioned table had no statistics, one of an inheritance parent those of the parent's own rows.

- `analyzeRel` samples every table with children a second time with them (`analyzeTree`, `acquire_inherited_sample_rows`). A partitioned table is a target like any other. A named table brings its inheritance children too (`childTargets`, `expand_vacuum_rel`), for VACUUM as well. Without a row the old statistics stay.
- The planner reads `InhColumns`, and nothing else, for a relation that is scanned with its children (`inheritedStats`; `rte->inh` in `examine_simple_variable`), also when pruning leaves one member. The members use their own. `rel->tuples` is the sum over the members.
- The joins of partitionwise join are estimated with the statistics of the two partitions (`withStatisticsOf`), and an equality between columns of one relation with DEFAULT_EQ_SEL, as eqsel does.
- Autovacuum takes them for an inheritance parent that it analyzes, unless a child is foreign or busy; like its other statistics they are not in `pg_statistic`. As in PostgreSQL it does not analyze partitioned tables.
- With these estimates a plan over the whole tables can be cheaper than the partitionwise join. PostgreSQL drops the other paths of a partitioned top relation (`apply_scanjoin_target_to_paths`), so it takes the partitionwise one; that is left to P17-11.
- Not done: extended statistics of a tree (`stxdinherit`) are neither built nor used; ANALYZE and VACUUM do not know `ONLY`'s effect on the list of children.

## Tasks

Sizes: S up to 300 lines, M up to 1000, L above, without tests. Each is one commit or a few. "Up" is the upstream list (loopback and remote), line numbers as there. A line that also has the reason `output`, `unique` or `columns`
disappears only when that area is done too; the reason named here is then removed from it.

| Id | Task | Needs | Size | Files | Verified by | Removes |
|---|---|---|---|---|---|---|
| P17-1 | UPDATE/DELETE: grandchildren, dropped errors, `tableoid` of FROM items, false ambiguity (§2) | P14-1 (same loops) | S | `catalog/catalog.go`, `executor/operators_storage.go`, name resolution in `optimizer` | new testport cases against recorded output; isolation family | core defects, no list entry |
| P17-2a | Refusal of partitions that cannot be read; package `partition`: typed key and bounds, `Describe`, `Route`, `CheckNewBound`; key by attribute number; bounds evaluated at CREATE, old text read and repaired; broken bounds (§3) | – | L | `partition/*`, `catalog/catalog.go`, `executor/operators_storage.go`, `operators_ddl.go`, `operators_ddl_partition.go`, `optimizer/partitiondesc.go`, `partscheme.go`, `initdb/open.go`, `catalog_heap_reload.go` | type tables, old data directory, regress `create_table`, `insert` | TODO: RANGE on date and timestamp |
| P17-2b | Partition constraint for rows that name a partition, for ATTACH and for a new partition beside a default; `get_qual_from_partbound`; DETAIL (§3) | P17-2a | M | `executor/operators_storage.go`, `operators_ddl_partition.go`, COPY | regress `insert`, `alter_table`, `copy` | partition: "no DETAIL for a row without a partition" |
| P17-2c | PostgreSQL's form of bounds and keys: nodes, writer, reader, `pg_get_expr`, `pg_partitioned_table`. New hash tables keep the old form until P17-3, and hash tables of PostgreSQL stay refused for changes (§3) | P17-2a | M | `nodes/{ir,outfuncs,readfuncs}.go`, `executor/sys_pg_partitioned_table.go`, `pg18_user_catalog_rows.go`, `expr.go`, `catalog/catalog.go`, `initdb/*` | data directory of PostgreSQL in both directions; dump round trip | none |
| P17-2d | `goopg check-partitions` with `--move` and `--convert` for RANGE and LIST; WARNING at the start; query and statement in the guide, release note (§3) | P17-2b, c | M | `cmd/goopg`, new file in `executor`, `docs/reference/` | old data directory, kill during the command, dump round trip | none |
| P17-3 | PostgreSQL's partition hash for all types, used by tables in the new form; new hash tables get it; hash in `--convert` (§3) | P17-2c, d | M | `executor/hash_partition.go`, `partition/*`, `cmd/goopg` | recorded hashes; both data directories; regress `hash_part` | closes M0149-0001h1a50 |
| P17-4 | Pruning at planning, all strategies and levels, `enable_partition_pruning`; `partitionExcluded` replaced (§4) | P17-2a to d, P17-3 | L | `partition/prune.go`, `optimizer/partprune.go`, `planner.go`, `joinsearch.go`, `foreigntree.go`, `postmaster/dispatch.go` | property test, the same on the old data directory before and after the conversion, regress `partition_prune`, plan gates | async: `a < 3000`, `a < 2000`, the LEFT JOIN pair; up 4009, 4012, 4021, 4028, 4126, 4128 as far as `prune` (those with parameters: P17-5) |
| P17-5 | Pruning at run time, initial and exec, "Subplans Removed" (§4) | P17-4 | M | `optimizer/plan.go`, `partprune.go`, `executor/append_async.go`, `operators_setop.go`, `operators_explain.go` | generic plans, InitPlans, nested loops against PostgreSQL | async: `EXECUTE async_pt_query` and its plans; rest of `prune` |
| P17-6 | `predtest.go`, `relExcludedByConstraints`, `constraint_exclusion`; contradicting constants in classes (§5) | P17-4 for the call sites and the constant hook | M | `optimizer/predtest.go`, `relexcluded.go`, class building, `dispatch.go` | test_predtest cases, regress `inherit`, `constraints`; plan gates | up 1744, 1757, 1758 (`exclusion`); scan: "conditions that contradict each other are sent" |
| P17-7 | Appends: flattening, Merge Append for every appendrel, foreign members with their own context, parameterized members (§7) | P17-4 | L | `partitionwisejoin.go`, `paramappend.go`, `orderedappend.go`, `foreignsearch.go`, `joinsearch.go` | plan gates per commit; regress `inherit`, `union` | up 492, 499 (`mergeappend`); async: "an order is not pushed into an append", "a join has no parameterized path into an append" |
| P17-8 | Restrictions, one-time filters and target lists in the members (§7) | P17-7, area target lists | M | `appendrel_pushdown.go`, `pseudoconstant_gate.go`, `planner.go` | plan gates; regress `partition_prune` | up 3309, 4103, 4111, 4205 (`result`); async: "a one-time filter is above the append"; async and partition: "a scan below an append reads all columns" |
| P17-9 | An operator that can rescan itself is not cached by a nested loop (§7) | – | S | `executor/join_nl_stream.go`, `append_async.go`, `fdwapi.go`, `instrument.go` | async test, a volatile function in a member | async: "a rescan replays the rows that were kept" |
| P17-10 | `ModifyTable` for trees and foreign members; `ModifyTree` and the remaining loops removed (§6) | P16-11, P14-7b, P17-1, P17-4, P17-7 | L (about 1500 above P16-11) | `optimizer/plan.go`, `planner.go`, `foreigntree.go`, `executor/operators_storage.go`, `foreign_modify.go`, `operators_explain.go` | whole isolation family, regress `update`, `inherit`, `triggers`, `foreign_key`, pgbench smoke, dmljoin lists | up 2345 to 2745 (`inherit`); partition: "other tables are read once for each foreign member"; async: "the foreign members of a target …" |
| P17-11 | Partitioned join relations: outer, semi, anti, n-way, foreign children (§8) | P17-7 | L | `partitionwisejoin.go`, `joinsearchlevel.go`, `foreignjoin.go`, `createplanpartitionwise.go`, EXPLAIN names | regress `partition_join`; results equal with the setting off and on | up 3284, 3289, 3299 (`partitionwise`); async: "foreign partitions are not joined one by one" |
| P17-12 | Partitionwise aggregation, full and partial (§9) | P17-11 | L | `groupingpaths.go`, `partialaggpaths.go`, `foreignupper.go`, executor of Finalize, `dispatch.go` | regress `partition_aggregate`; results equal with the setting off and on | up 3343, 3348, 3354, 3359, 3980, 3987 (`partitionwise`); TODO P9/P10: partitionwise |
| P17-13 | Optional: `partition_bounds_merge`; `predtest` for partial indexes (§5, §8) | P17-6, P17-11 | L | `partition/merge.go`, `predicate_implication.go`, `pathbitmapor.go` | regress `partition_join` (advanced part); plan gates | none |
| P17-20 | Constraints of a new table are kept as written and applied in PostgreSQL's order: `PARTITION OF` with NO INHERIT, keys, REFERENCES and EXCLUDE; foreign keys of a partition for rows through its parent; columns merged with those of INHERITS parents (§12) | – | M | `parser/column_constraints.go`, `create_table_build.go`, `executor/table_constraints.go`, `ri_event.go`, `operators_ddl.go` | `TestPort_TableScripts`, `TestConstraintsSurviveRestart` | – |
| P17-22 | Statistics of partitioned tables and inheritance trees (§13) | – | M | `executor/foreign_analyze.go`, `operators_analyze.go`, `operators_vacuum.go`, `optimizer/inheritedstats.go` | `TestPort_TableScripts`, `TestAnalyzeTreeSampled`; isolation `vacuum-*` | – |

The order is that of the waves in document 15 §5.
Lines 3343 and 3354 also need PostgreSQL's choice between sorted and hashed grouping over ordered foreign paths; recheck them after P17-7.
