# 10 — Durability, DDL, triggers and row changes in the core

- Status: proposed
- Date: 2026-12-23

Oracle: PostgreSQL 18.3 under `postgres/`; C paths are relative to `src/backend`. goopg paths are relative to `internal/`, lines as of
79d9d5008. Every finding was run against goopg and PostgreSQL side by side, on local tables. All of it is core work without mention of
foreign tables. Two existing workarounds for foreign tables disappear: `withPartitionTriggers` (§9) and `setLocalJoin` for UPDATE and DELETE (§13).

## 1. Findings

| # | Finding | Kind | Section |
|---|---|---|---|
| 1 | A row changed twice by one statement (`WITH u AS (UPDATE t ...) UPDATE t ...`) becomes two live rows, also with a primary key | corrupt data | 2 |
| 2 | UPDATE ... FROM without RETURNING loses its change when the row was changed concurrently | lost update | 2 |
| 3 | DROP COLUMN renumbers the columns; column privileges move to another column at once, indexes after a restart, and a primary key can vanish | wrong privileges, corrupt data | 3 |
| 4 | Lost at every restart: triggers, indexes of partitioned tables, rules, comments, default ACLs, parameter ACLs, languages; schemas with upper-case letters unreachable | lost objects | 4, 5 |
| 5 | Names that differ only in case are one name: `DROP SCHEMA "Sc" CASCADE` drops the tables of `sc` | data loss, false error | 5 |
| 6 | A template and its clone share ACLs | wrong privileges | 6 |
| 7 | DROP FUNCTION ignores all dependents but partition keys, functions and wrappers | broken objects | 7 |
| 8 | Uncommitted DDL is visible to all sessions; CREATE ROLE is not undone by ROLLBACK | wrong result | 8 |
| 9 | Triggers of partitioned tables: not cloned, not fired by UPDATE and DELETE nor by changes of the partition itself | not executed | 9 |
| 10 | FOR UPDATE on a partitioned table returns the old version; in a join it locks nothing | lost lock | 10 |
| 11 | FOR UPDATE accepted where PostgreSQL refuses it, and locks nothing | missing error | 10 |
| 12 | A field of OLD/NEW without a row is an error; no `xmin`, `xmax`, `cmin`, `cmax`; no `RETURNING WITH` | false error | 11 |
| 13 | A data-modifying WITH runs to its end when it is first read | order | 12 |
| 14 | UPDATE ... FROM and DELETE ... USING: quadratic, not in EXPLAIN, incomplete recheck | slow, wrong result | 13 |
| 15 | `pg_get_viewdef` returns the source text for most views | wrong text | 14 |
| 0 | Statements that rewrite a table do it in place: a crash in an open DROP COLUMN, ALTER COLUMN TYPE or TRUNCATE leaves the table empty; ALTER COLUMN TYPE leaves all its indexes empty, also when it commits | data loss, wrong result | 16 |
| 16 | A row that references itself violates its own foreign key: `CREATE TABLE s(x int PRIMARY KEY, z int REFERENCES s)`, `INSERT INTO s VALUES (1,1)` | false error | 2 |

**Did not reproduce.**
- *CHECK constraint lost in a database made with TEMPLATE.* The test passes 8 of 8 times here; on 122a70841^ it failed 1 of 8. Cause:
  `LookupTableByOIDAllDBs` (`catalog/catalog.go:8244`) iterates a Go map, and template and clone have the same table OIDs, so the
  constraints of both were sometimes attached to one of them. Fixed by 122a70841 (`tableOfHeapRow`, `initdb/table_reload.go:69`). The remaining callers have the same defect (§6).
- *"short read at block"* for `FOR UPDATE OF` with ORDER BY over a FULL-join subquery: equal to PostgreSQL in every form tried; probably fixed by P13-2. Remove the entry.
- *EPQ of joins missing altogether.* 18 forms with RETURNING already agree (join, view, partition, subquery, function, CTE, LEFT JOIN, self-join, MERGE). README and 06 §7 are partly stale. What remains is in §2, §10, §13.
- *pg_get_viewdef ignores search_path*: only where it falls back to the source text.

## 2. Rows changed twice

**Repro.** `t(a int primary key, b int)` holds (1,1).

| Statement | PostgreSQL | goopg |
|---|---|---|
| `WITH u AS (UPDATE t SET b=b+1 RETURNING b) UPDATE t SET b=b+10 RETURNING b` | one row (1,11) | (1,2) and (1,11) |
| `WITH u AS (UPDATE t ...) DELETE FROM t RETURNING b` | no row | (1,2) remains |
| `WITH u AS (UPDATE ..+1), v AS (UPDATE ..+100) SELECT (SELECT count(*) FROM u),(SELECT count(*) FROM v)` | 1, 0; one row | 1, 1; two rows |

**Cause.** `isSelfModifiedWrite` (`executor/operators_storage.go:4737`) is asked only on the delete-and-insert path of UPDATE (6061, 7102).
`tryApplyHOTUpdateOut` (5182) checks only for *other* transactions at 5291 and stamps a row that this command has changed already. The DELETE loop (7989) checks
only for others too. The test does not look at cmax, so it cannot tell "same command" from "a trigger's command".

**PostgreSQL.** `HeapTupleSatisfiesUpdate` gives the status, the *caller* decides (all in nodeModifyTable.c). "Same command" is `tmfd.cmax == es_output_cid`; "later" is a trigger or a volatile function.

| Status | UPDATE (`ExecUpdate`) | DELETE (`ExecDelete`) | MERGE (`ExecMergeMatched`) | ON CONFLICT (`ExecOnConflictUpdate`) |
|---|---|---|---|---|
| own change, same command | skip | skip | 21000 `MERGE command cannot affect row a second time` + HINT | XX000 `unexpected self-updated tuple`; cannot happen |
| own change, later command | 27000 `tuple to be updated was already modified by an operation triggered by the current command` + HINT | same, `deleted` | same, `updated or deleted` | as above; from its `ExecUpdate`, after a BEFORE trigger, the 27000 of UPDATE |
| invisible | XX000 | XX000 | – | own xmin: 21000 `ON CONFLICT DO UPDATE command cannot affect row a second time` + HINT; else XX000 |
| updated by another | lock the newest version, recheck, retry | same | recheck the join; no longer matched → NOT MATCHED | start the row again (look for a conflict anew) |
| moved to another partition | 40001 `tuple to be locked was already moved to another partition due to concurrent update` (heapam_handler.c:415) | same | same; 40001 `tuple to be merged was ...` (3399) when the lock succeeds | as "updated" |
| deleted by another | skip | skip | go on with NOT MATCHED | start again |
| updated or moved / deleted, REPEATABLE READ and up | 40001 `could not serialize access due to concurrent update` / `... concurrent delete` | same | only for deleted; updated as above | same |

goopg today: both 21000 are right for rows matched twice (`mod.hasDuplicate`, `operators_merge.go:550`; `writtenPtrs`, `operators_upsert.go:490,610`) and **must stay**; none of the 27000 is raised (tried: UPDATE, DELETE, MERGE, ON CONFLICT with a BEFORE
trigger that updates the row); the moved row has 0A000 (`errMovedToAnotherPartition`, `operators_storage.go:970`, and 8582); a concurrent delete is reported as `concurrent update`. MERGE after a data-modifying WITH that changed the row multiplies it (5 rows for 2 keys).

**Change.** One function `heapTupleUpdateStatus(ctx, hdr) tmResult` (`tmOK`, `tmInvisible`, `tmSelfModified` with cmax, `tmUpdated`, `tmDeleted`, `tmBeingModified`), a port of
`HeapTupleSatisfiesUpdate` with `tmDeleted` and a flag "moved" (ctid sentinel) besides, in a new `executor/tuple_update_status.go`. Every place that stamps an xmax calls it under the page lock: the HOT path, both
UPDATE loops, DELETE, `updateWithFrom`, `deleteWithUsing`, MERGE, ON CONFLICT, the partition move, foreign key actions. `isSelfModifiedWrite` and
`concurrentlyUpdated` stay as thin wrappers until no caller is left. `cmax` comes from the combo store (`transam.GetCmax`). The HOT function returns the status instead of a bool; each caller applies its
column of the table. The function itself never decides to skip.

**Lost updates of UPDATE ... FROM** (`updateWithFrom` 8199, `deleteWithUsing` 8829), fixed in the loops now, since §13 is large:
- `fromPortion` is kept only for RETURNING (`needFromForReturning`). Without it, the recheck evaluates `FromPred` without the FROM columns and drops the row
  (`UPDATE t SET b=t.b+1 FROM s WHERE s.a=t.a` against a concurrent `b=50`: PostgreSQL 51, goopg 50). Always keep it.
- `seen[key]=true` (8449, 8966) is set before the recheck. A second join row for the same target is never tried when the first fails. Set it only after the change;
  collect all join rows of a target in join order.
- BEFORE ROW triggers get the old version of the row before the wait. Order as in `ExecBRUpdateTriggers` → `GetTupleForTrigger`: lock, recheck, then fire with the new OLD row and recomputed NEW.
- `NOT EXISTS` in DELETE: PostgreSQL rechecks only rows of marked relations and deletes; goopg evaluates the sublink again and keeps. Needs §13.

**Self-referencing foreign key.** The check runs inside the row loop, before the row is visible to it. PostgreSQL's `RI_FKey_check_ins` is an AFTER ROW trigger and fires at the end of the statement.
Queue the immediate checks with the after-row triggers (`after_trigger.go`) under the same ordering by trigger name; `VALUES (2,3),(3,2)` must pass as well. Deferred checks already work this way.

**As built (deviations).**
- The old loops are gone, not patched: `executor/dml_local.go` has one set of member tables, one `updateRow` and one `deleteRow` for plain, FROM/USING and index access;
  MERGE and ON CONFLICT use the same `rowTarget.settle` (`tuple_update_status.go`), which locks, waits and follows `t_ctid`. `isSelfModifiedWrite`, `concurrentlyUpdated` and the `epq*` helpers have no caller left and were removed.
- "Invisible" is SQLSTATE 55000 `attempted to update invisible tuple`, not XX000 (heapam.c, `ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE`).
- MERGE in REPEATABLE READ follows a row that another transaction updated; `ExecMergeMatched` checks the isolation level only for a deleted row. The last line of the table is corrected.
- Foreign keys are events of the after-row queue on both sides (`ri_event.go`), ordered by trigger name, also for COPY. ON UPDATE CASCADE / SET NULL / SET DEFAULT did not exist and were added; RESTRICT is 23001.
- A foreign key remembers the OID of the table it refers to (`ForeignKey.RefOID`); lookups by name found the wrong table, or none, outside `public`.
- HOT is decided from the columns that differ after BEFORE triggers and generated columns, not from the SET list; before, such an update left the index without an entry.
- WITH CHECK OPTION and "no partition found" are checked where `ExecUpdate` does it, after the old row is settled, so that 21000 and 27000 come first.

**Risks.** Rows that a trigger or a volatile function of the same transaction changed now raise 27000 where goopg silently went on; that is PostgreSQL's behaviour, but the
regress expected files must be compared. pgbench smoke covers the hot path; the extra test is one comparison of an already loaded header.
**Tests.** Table test for the status function, and one SQL case for each cell of the table that can be reached, the two 21000 among them (duplicate source rows with UPDATE and with DELETE; duplicate keys in VALUES); the statements above with and without index, HOT and not HOT, inside a savepoint; isolation family (`eval-plan-qual*`, `update-locked-tuple`, `merge-*`, `partition-key-update-*`).

## 3. Attribute numbers after DROP COLUMN

**Repro.** `CREATE TABLE agr(a int, b int, c int); GRANT SELECT(b) ON agr TO r; ALTER TABLE agr DROP COLUMN a;` → `r` may now read `c` and not `b`.
`CREATE TABLE dk(a int, b int, c int UNIQUE, d int, e int); CREATE INDEX dk_e ON dk(e); ALTER TABLE dk DROP COLUMN b; ALTER TABLE dk ADD COLUMN n int;`, restart:
`dk_c_key` is on `d`, `dk_e` on `n`. Uniqueness of `c` is no longer enforced and the index holds keys of another column. If the old number is larger than the number of columns, the loader drops the key: `t(a, b, c int PRIMARY KEY)`, DROP COLUMN `b`, restart:
the table has **no primary key and accepts a duplicate**. Extended statistics lose a column in the same way.

**Cause.** `ddlOp.dropColumn` (`executor/operators_ddl.go:30295`) rewrites the heap without the column (§16) and renumbers the others (phase 2). It writes new
pg_attribute rows but leaves the numbers in the other catalogs: pg_index.indkey, pg_statistic_ext.stxkeys, column ACLs (`attrACLs`), and probably pg_statistic.staattnum,
pg_partitioned_table.partattrs, pg_publication_rel.prattrs, pg_depend.refobjsubid, column comments. The reload reads `tbl.Columns[attnum-1]` (`initdb/open.go:5004`, 5067).

**PostgreSQL.** `RemoveAttributeById` (catalog/heap.c) keeps the number: `attisdropped`, `atttypid = 0`, name `........pg.dropped.N........`. The heap is not rewritten, so an older snapshot still sees the rows.

**Decision.** Keep removing the column physically, but safely (§16), and renumber everything (P14-2). `attisdropped` is not done first: `tbl.Columns` is read in about 1800 places outside tests and its length in about 570. A place that is missed decodes the wrong column
without an error, the same class of damage as today. The way chosen touches one function, and the new file is needed for the other statements anyway.
1. *P14-2 (done):* `renumberAttributes` (`executor/renumber_attributes.go`): for every catalog in the list above stamp the old row, write the new one, shift the keys of the in-memory maps, with undo. `pg_statistic_ext_data` holds numbers inside its values;
   its rows are deleted and ANALYZE builds them again. `renumberedCatalogs` lists the columns that hold attribute numbers; a test compares it with `pg_catalog_fk_data.go`.
2. *Later, a milestone of its own:* `attisdropped`. The gain is `attnum` as in PostgreSQL, physical standby and `pg_upgrade` compatibility. It needs no conversion: tables without the column are valid tables that never had it.

**Clusters that are already wrong.** At load, an `indkey` larger than the number of columns, or one that differs from the `conkey` of its constraint, is certain damage, and so is a primary key on a nullable column: WARNING with table, index and the columns of its constraint, and the index is not loaded. (Marked invalid, as first planned, it would still have checked uniqueness on the wrong column, and its name would be in the way of the repair.) An
`indkey` that is only shifted cannot be recognised. The guide says for every table that ever had a column dropped:
look for a missing primary key (`SELECT oid::regclass FROM pg_class c WHERE relkind='r' AND oid>=16384 AND NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid=c.oid AND contype='p')`), look for duplicates
(`SELECT key, count(*) FROM t GROUP BY key HAVING count(*)>1`), then drop and create its indexes and constraints; REINDEX does not help. Check column GRANTs (`\dp`) and extended statistics too.

## 4. Catalog rows that are not written

After a clean stop, and equally after `kill -9`, these are gone:

| Object | Now | Catalog to write and reload |
|---|---|---|
| user triggers, `tgenabled` | `tbl.Triggers` only (`execCreateTrigger`, `operators_ddl.go:22785`) | pg_trigger 2620 (§9), pg_class.relhastriggers |
| indexes of partitioned tables, their pg_inherits links, `relispartition` | written, but skipped by `loadUserIndexesFromHeapForDB` (`initdb/open.go:4782`); a partition created later gets **no index** and its primary key is not enforced | read relkind `I`, then `IndexPartitionChildren` from pg_inherits |
| foreign key to a partitioned table | loads as `REFERENCES p()` because the key above is missing | follows from the line above |
| rules | `tbl.Rules` and a compat registry (`execCreateRule`) | pg_rewrite 2618; views already do (`sys_pg_rewrite.go`) |
| comments | `catalog.SetComment` | pg_description 2609, pg_shdescription 2396 |
| default privileges | `catalog/default_acl.go` | pg_default_acl 826 |
| `GRANT ... ON PARAMETER` | `parameterACLOIDs` | pg_parameter_acl 6243 |
| user languages | `userLanguages` | pg_language 2612 |
| list bound `IN (7, NULL)` of an attached partition | printed as `IN (7, )`, gone after a restart | `relpartbound` text of the pg_class row |

The heaps exist as empty files (`initdb/initdb.go:1872`). All other kinds tried (constraints, policies, statistics, operators, aggregates, casts, collations, reloptions,
column ACLs, sequences, partition bounds, extensions, text search, access methods) survive.

**Old clusters: partitioned indexes.** Partitions made after a restart have no index and may hold duplicates. Once P14-4 loads the parent's index it would look valid, and the planner's uniqueness proofs would trust it. So at load, compare for each partitioned index the partitions of
the table with the index partitions (pg_inherits). If one is missing: `indisvalid = false` on the parent, which PostgreSQL also uses for this state (`validatePartitionedIndex`), and a WARNING naming index and partition. Uniqueness is then neither trusted nor a target of ON CONFLICT or a new foreign key.
The guide: find duplicates with `SELECT k, count(*) FROM parent GROUP BY k HAVING count(*) > 1`, remove them, then `CREATE UNIQUE INDEX i ON part (k)` and `ALTER INDEX parent_idx ATTACH PARTITION i`, which makes the parent valid when the last one is attached. For a primary key:
`ALTER TABLE part ADD PRIMARY KEY (k)` first, for a unique constraint `ADD CONSTRAINT ... UNIQUE (k)`.
As built (P14-4): the old binary wrote no pg_inherits rows for indexes at all, so at load a partition's index with the same definition is linked first (`LinkPartitionedIndexes`, `executor/partition_index.go`) and only what is then missing makes the parent invalid, with one WARNING that names the
partitions. An index created again under the name of one that was not loaded supersedes it; the older rows are deleted with the newer one. ON CONFLICT and a new foreign key refuse the invalid index (42P10, 42704, 42830). DROP INDEX takes the partitions' indexes along and refuses an attached child (2BP01).

**Change.** Follow the existing pattern of `sys_pg_policy.go`: a file `executor/sys_pg_<name>.go` with column list, writer, stamping by OID, index entries, and a loader in `runCatalogReloads`
(`initdb/catalog_heap_reload.go:2399`) that runs after tables and functions. Order: trigger → index of partitioned table → description → the rest. The action of a rule is stored as text in `ev_action` in
the form the view writer uses for non-canonical trees; which rules goopg executes does not change here.
A generic guard: `TestCatalogRestartParity` creates one object of every kind, compares a fixed list of catalog queries before and after a restart, and fails on any difference. The kinds of the table and of the list above are its start.
As built: it covers all kinds that have rows, with P14-8 also rules (tables and views), comments, languages, casts and default and parameter privileges.

**As built (P14-8, P14-38).** `ev_qual` and `ev_action` hold the text of the condition and of the action as it was written (`catalog.RuleInfo`), and `<>` where there is none; a rule stays under its name when it is replaced. So `pg_get_ruledef` shows the action as the user wrote it, not in PostgreSQL's layout, a name
without a schema stays one, and a column renamed later is not followed. Rules are still not applied to queries; COPY refuses the tables that have them as PostgreSQL does. pg_language has a row for each language of the database, also those of initdb. A cast belongs to its database (`Cast.DBOid`): before, the same CREATE CAST in
a second database replaced the function of the first one's. DROP FUNCTION and DROP TYPE take or refuse the casts that depend on them. The function of a cast is stored but not called: that is not part of this document.

**Also seen.** After a clean stop, sequences and identity columns skipped up to 32 values. PostgreSQL logs 32 ahead (`SEQ_LOG_VALS`) but the page holds the true value, so only a crash skips. In goopg the page
holds the logged value while the server runs, which saves a page write per `nextval`; a clean stop writes the true counters, logged, before the shutdown checkpoint (`executor.WriteSequenceCounters`, P14-52).
`nextval('"S 1"."Sq"')` does not parse quoted names: use the splitter of `to_regclass`.

## 5. Names are case-sensitive

**Symptom.** Columns `n` and `"N"` are refused (42701 false), `cc."N"` is ambiguous, NATURAL and USING join `n` with `"N"`; types, aggregates, roles, collations, publications, CTEs, FROM aliases and windows collide;
`"Ag"(x)` runs `ag`; schemas `"Sc"` and `sc` are one, so dropping one drops both. After a restart `"S 1"."T 1"` does not exist.

**Cause.** The lexer folds correctly (`parser/lexer.go:188`), so every name after it is exact. But the code folds and compares without case again: `EqualFold`/`ToLower` occur in catalog 277, executor 1082,
optimizer 569, parser 474, postmaster 117 places. Roughly 290 concern columns, 250 relations and aliases, 110 schemas, 47 roles, 330 types. Tables are already exact (`key`, `catalog.go:14269`), schemas are folded:
`RegisterSchema` 15304, `SchemaOID` 14925, `schemaOIDInLocked` 14998, `SchemaHeapTID` 15066, rename 15423, reload `catalog_heap_reload.go:277`. `SchemaNameForOID` returns the folded name, so the reloaded table gets the key `s 1.T 1`.
The pg_namespace heap has the true name.

**PostgreSQL.** `NameData` comparison with `strcmp`; only `downcase_truncate_identifier` in the scanner folds. A few places compare options with `pg_strcasecmp` (EXPLAIN options, GUC names, storage parameters: exact after folding).

**Change.** Replace per object kind, exact comparison everywhere, no compatibility layer, since a folded map key would keep the collision. Each kind is one commit:
1. *Schemas* (S/M, 110 places). Fixes the restart loss, the wrong `DROP SCHEMA`, and `search_path = "Sc"`. Heaps need no conversion.
2. *Columns* (M/L): duplicate checks `operators_ddl.go:4010`, 4205, 7216, `copy.go:179`, `planner.go:15920`; name resolution `planner.go:21094-21238`, `analyzer.go:2431-2512`; USING/NATURAL; index, constraint, trigger and
   ACL lookups; `_old_<col>` in PL/pgSQL. First `catalog.Table.ColumnIndex(name) int` and `SameName(a, b)`, which is `==`; then replace.
3. *Aliases, CTEs, windows, cursors, prepared statements* (S).
4. *Types* (M): `domainKey` 4822, `enumKey` 4871, `compositeKey` 4879, `rangeKey` 4887 become (schema, name); today two schemas cannot have types of the same name either. Built-in type names need an alias table for the grammar only.
5. *Functions, aggregates, operators, collations, publications, roles, tablespaces* (M): `routines.go:266,791,870`, aggregates 5549-5659 (also not separate per database), roles 18450-18752. Overlaps with document 11 §2; after P15-2.

**As built (P14-3).** Schemas (kind 1) are exact. Sequences of serial and identity columns are found by the OID of table and column, not by name, which also covers their part of kind 5. Two types of the same name in two schemas are still one (kind 4).

**As built (P14-12).** Columns, fields, constraints, indexes, triggers, aliases, CTEs, windows, cursors, enum labels, sequences and PL/pgSQL variables (kinds 2 and 3) are compared with `==`; there is no helper. `quotedNames` and `explainIdent` quote where PostgreSQL does.
`TestNoCaseFoldingOfIdentifiers` finds the usual ways to fold such a name again. Names of types, functions, aggregates and roles still fold (kinds 4 and 5).

**Risk.** A place that relied on folding because a *caller* builds a name in upper case (virtual catalogs, `"char"` types, information_schema, internal SQL). Therefore after each kind: the whole regress runner against the pinned results, not picked cases,
and `rg` for the removed helper. A vet-style test `TestNoCaseFoldingOfIdentifiers` lists the remaining allowed files and fails for new ones.

## 6. State keyed by OID only

`tableACLs map[uint32]…` (`catalog.go:3471`) and the other ACL maps (`tableACLGrantor`, `tableACLOrder`, `aclItems`, `relACLEmptied`, `relACLOwnerRevoked`, `aclOwnerDisplay`, `attrACLs`, `attrACLOrder`, `attrACLGrantor`, `tableACLChangeXID`)
have the OID as key. A clone made with TEMPLATE has the OIDs of its template, as in PostgreSQL: `REVOKE` in the template and `GRANT INSERT` in the clone show the same ACL in both, also after a restart.

**Change.** Type `objKey{db, oid uint32}`, db = 0 for shared objects (`IsSharedRelation`, roles, databases, tablespaces, parameters). All accessors in `acl_restore.go`, `initdb/acl_reload.go`, `SnapshotACLEntry` and
`SnapshotColumnACL` take it. Comments already have the database in their key. Then remove `LookupTableByOIDAllDBs` and `LookupIndexByOIDAllDBs`: callers `sys_pg_statistic_ext.go:86`, `heap_fillfactor.go:37`, `operators_vacuum.go:624,653`,
`operators_lockrows.go:1129`, `catalog_heap_reload.go:1144,1226,1401,3126,3301,4576`, `foreign_depend.go:167`, `acl_restore.go:233`, `publishable.go:135,185`, each knows its database or the RelFileNode. The lookups without a database argument
(`deferred_unique.go:105`, `operators_ddl.go:9622`, `routingRoot` `operators_storage.go:8817`, `IndexPartitionChildren` 6346) use the default database and are wrong elsewhere; make the argument mandatory so that the compiler finds them.
**Test.** Two databases by TEMPLATE; ACL, column ACL, statistics, VACUUM fillfactor and deferred unique in each, before and after a restart.

## 7. Dependencies of functions

**Symptom.** DROP FUNCTION succeeds although an operator, aggregate, default, CHECK, generated column, view, index expression, trigger, cast, policy, operator class, domain or SQL-body function uses it. The operator then fails with a wrong message.
PostgreSQL: 2BP01 `cannot drop function f(integer) because other objects depend on it`, DETAIL per object, HINT; CASCADE drops them with a NOTICE. Similarly DROP COLUMN and ALTER TYPE of a column that a view uses are allowed.

**Cause.** `execDropFunction` (`operators_ddl.go:21135`) knows three cases by hand. goopg has no general pg_depend; there are two engines: `planDrop`/`performDeletions` (`drop_foreign.go:33,102`), a port of
`findDependentObjects` and `reportDependentObjects`, and `drop_type_dependents.go` with its own `typeDepNode`.

**PostgreSQL.** `recordDependencyOnExpr` (catalog/dependency.c) at creation; `performMultipleDeletions` at drop.

**Change.** goopg does not decide by pg_depend rows: only tables with their parts (columns, defaults, constraints, indexes, triggers) have them, for PostgreSQL on the same directory (`table_depend.go`); functions, types, sequences and rules have none. Compute the reverse edges at drop time from the catalog, through the existing engine:
- `exprRefs(expr) []ObjectAddress` over the *resolved* expression: functions, operators, types, columns, collations (`find_expr_references_walker`). Matching by name as today (`funcExprContainsName`) is wrong with overloads and schemas.
- `dependentsOf(addr) []*dropObject` walks the kinds of the list above. `dropObject` gets constructors per kind: `dropOperatorObject`, `dropAggregateObject`, `dropTriggerObject`, `dropConstraintObject`, `dropDefaultObject`, `dropViewObject` ...; those of `typeDepNode` move there and its engine goes away.
- `execDropFunction`, DROP OPERATOR, AGGREGATE, CAST, DROP COLUMN and DROP TYPE use `performDeletions`. Rename `drop_foreign.go` to `dependency.go`; it is not specific to foreign objects.

**Risk.** Regress files where goopg accepted a DROP by mistake and later statements depend on it; order of DETAIL lines (`compareDropObjects`, newest OID first).
**Tests.** One statement per kind, RESTRICT and CASCADE, message compared; regress `create_function_sql`, `create_operator`, `create_aggregate`, `dependency`, `drop_if_exists`.

## 8. Uncommitted DDL

**Symptom.** Of 23 kinds of DDL tried, other sessions see 21 before the commit: names of new tables, schemas, types, roles; GRANT, COMMENT, OR REPLACE, RENAME, ADD COLUMN, dropped types and views. Script line 3199: `DROP TYPE "Colors" CASCADE` in an open
transaction, and the remote session already gets `???` as the type name. ALTER TABLE does not block a reader (`AccessExclusiveLock` is not taken for ADD COLUMN and RENAME; DROP TABLE and TRUNCATE do block).

**Cause.** The registries of `catalog.InMemory` hold one value per object. The undo journal (`catalog/undo_journal.go`) restores it at ROLLBACK; nothing hides it before.

**PostgreSQL.** Catalog rows are MVCC; `systable_beginscan` reads with a catalog snapshot, `AcceptInvalidationMessages` runs at lock time.

**The fix** is smaller than a versioned catalog, because the locks allow only one uncommitted writer for an object: keep the *image*, what was there before. As built (`catalog/uncommitted.go`):
- The undo journal already compares the registries before and after each change of a DDL statement. The same comparison gives, for each registry entry and each object changed in place, the image of the first change of the transaction. It stays until the transaction ends (`transam.Manager.AtEnd`), also
  through PREPARE TRANSACTION.
- While there are images, the handle of another session reads a *view*: a copy of the state in which the registries with a change are copied and the images put in place of the changes. Views are cached per session group and remade after a change. A handle chooses its state when it takes the lock for
  reading, so all users of the maps stay as they are; without uncommitted DDL this costs one test of an atomic counter. The first plan of this section was a look for an image at every lookup, and `MutateTable` for the 66 places that change a table in place. That would have touched each of
  the 420 accesses, and one forgotten would have been a silent error.
- A commit publishes under the lock, so another session sees all or nothing.
- It covers all registries of the catalog, the routines and the publications at once (P14-9 and P14-18).
- The five lists that delayed a change to the commit (DROP INDEX, TABLE and FUNCTION, ATTACH PARTITION, [NO] INHERIT) are gone. The own transaction did not see its own change with them.
- *Plan cache.* A session with uncommitted DDL has its own fingerprint in the cache. Every change of what a session sees moves the epoch of the plans (`PlansOutdated`): the DDL statement, the commit, abort and ROLLBACK TO. `LockPlan` plans again when the epoch has moved since planning.

**Differences that remain.** Two transactions that change the same object without a common lock, or create the same name: PostgreSQL waits for the first one, goopg fails at once ("tuple concurrently updated", "already exists").

**CREATE ROLE and ROLLBACK.** `postmaster/role_ddl.go:107` uses `s.cfg.Catalog`, not the session's view, so the journal does not see it; the role remains. Credentials and `registerRole` are a second copy. Move the statement to `ddlOp` and derive the credential from the catalog (S, P14-8).

**Tests.** `TestPort_UncommittedDDLIsHidden` (about 85 commands, two sessions, commit, rollback and savepoint), `TestPort_UncommittedDDLSessions` (plans, PREPARE TRANSACTION), `catalog/uncommitted_test.go`, and the isolation tests with DDL.

## 9. Triggers

**Symptom.** With `BEFORE/AFTER ... FOR EACH ROW` triggers on partitioned `pp`: INSERT fires them with `TG_TABLE_NAME = 'pp'` (PostgreSQL: the partition); UPDATE fires no BEFORE trigger of the parent; DELETE fires AFTER only through the parent; a change of the partition itself
fires none. Partitions created or attached later have no trigger, and pg_trigger shows none. DISABLE TRIGGER does not reach partitions. A BEFORE trigger may move the row to another partition. Ordinary inheritance is right.

**Cause.** `partitionTriggers` (`executor/partition_triggers.go`) collects the ancestors' triggers at run time and only for INSERT; `updateOp` and `deleteOp` read `scanTbl.Triggers`. For foreign partitions `withPartitionTriggers` (`optimizer/foreigntree.go`, ~355) merges them at plan time.

**PostgreSQL.** `CreateTriggerFiringOn` (commands/trigger.c) recurses to partitions with `tgparentid`; `CloneRowTriggersToPartition` (tablecmds.c) at CREATE and ATTACH, `DropClonedTriggersFromPartition` at DETACH; `EnableDisableTrigger` and `renametrig` recurse. The executor only looks at the leaf's triggers.

**Change.** Clones, as in PostgreSQL:
- `catalog.Trigger` gets `OID`, `ParentOID`, `Internal`; all are written to pg_trigger (`sys_pg_trigger.go`: tgrelid, tgparentid, tgname, tgfoid, tgtype, tgenabled, tgisinternal, tgconstrrelid, tgconstrindid, tgconstraint, tgdeferrable, tginitdeferred, tgnargs, tgattr, tgargs, tgqual, tgoldtable, tgnewtable: 19 columns, order of pg_trigger.h).
  `CreateDatabase` (`postmaster/database_ddl.go:1299`) then copies rows and no list.
- *Rows of a cluster made by PostgreSQL.* Its foreign keys and deferrable unique constraints have rows with `tgisinternal`, `tgconstraint <> 0` and a function `RI_FKey_*` or `unique_key_recheck`. goopg enforces these from pg_constraint, so the loader must not register them as triggers to fire
  (they would fail or check twice). Rule: `tgisinternal` and a function of these names → keep the row for pg_trigger only, do not fire. A clone (`tgparentid <> 0`) is not internal in PostgreSQL 18 and is loaded as a trigger. `CREATE CONSTRAINT TRIGGER` has a `tgconstraint` too and does fire. DROP CONSTRAINT
  stamps the kept rows. goopg itself writes no RI rows; that is unchanged.
- `cloneRowTriggers(parent, child)` in CREATE TABLE PARTITION OF and ATTACH, with WHEN and column list mapped by name to the child's numbers; statement triggers are not cloned. Removal at DETACH.
- DROP, RENAME, ENABLE and DISABLE recurse; `cannot drop trigger x on table p1 because trigger x on table p requires it` (2BP01) with the HINT; 42710 for a name that exists on a partition.
- INSERT, UPDATE, DELETE, MERGE, COPY and foreign routing fire the leaf's triggers. `TG_RELID`, `TG_TABLE_NAME`, `TG_TABLE_SCHEMA` are then right. `partition_triggers.go` and `withPartitionTriggers` are deleted.
- `ExecBRInsertTriggers`: after a BEFORE ROW trigger of a cloned trigger, check the partition constraint: 0A000 `moving row to another partition during a BEFORE FOR EACH ROW trigger is not supported`, DETAIL as there.
- UPDATE that moves a row: BEFORE UPDATE on the source, then BEFORE DELETE and BEFORE INSERT, AFTER DELETE and AFTER INSERT; no AFTER UPDATE row trigger (`ExecCrossPartitionUpdate`).
- ROW triggers with transition tables on a partitioned table: 0A000 (trigger.c:261); on partitions and inheritance children 465, 469.
- Statement triggers with REFERENCING: see "Transition tables" below.

**As built (P14-4), rows and reload.** `catalog.Trigger` has `FuncOID`, `ParentOID`, `Internal`; the rows of RI and `unique_key_recheck` triggers are in `Table.InternalTriggers`, which nothing fires. The function is found by OID after ALTER FUNCTION ... RENAME; if it does not exist or goopg does not
have it (`suppress_redundant_updates_trigger`, `tsvector_update_trigger`), firing raises an error instead of doing nothing. `tgqual` is PostgreSQL's node tree with OLD as range table entry 1 and NEW as 2. A condition without a node tree here (`old.* IS DISTINCT FROM new.*`, subscripts, ...) is stored
as text in a tree that PostgreSQL can read and that raises an error with the text when it fires there; the text is the source text where goopg cannot deparse. ALTER TABLE renumbers `tgattr` and `tgqual`; DROP COLUMN (2BP01, or CASCADE) and ALTER COLUMN TYPE (0A000) look for triggers. A running standby
reads pg_trigger again after DDL of the primary. Functions that PostgreSQL made are loaded at start too, not only by a standby; without that no trigger of such a cluster could fire. goopg writes no pg_depend rows for triggers.

Not done: copies for directories of an older version (no upgrade work).

**As built (P14-5), row triggers.** `executor/row_trigger_clones.go`. CREATE OR REPLACE TRIGGER and ALTER TRIGGER ... RENAME exist. The WHEN condition is checked as `CreateTriggerFiringOn` does: PostgreSQL crashes on a stored condition that reads a row which the event does not have. ATTACH ... DEFAULT did not
copy indexes and foreign keys; it does now. Firing a statement trigger with REFERENCING raises 0A000 until P14-17.
**Risk.** Trigger order: by name among the leaf's triggers; the clone has the parent's name, so the order changes only where goopg fired parent triggers separately. Deferred triggers keep the leaf's OID. pg_dump must not dump clones (`tgparentid <> 0`).
**Tests.** Matrix of operation × through parent or leaf × created before, after, attached, detached, two levels; regress `triggers`; upstream lines of foreign partitions unchanged.

### Transition tables (P14-17)

**PostgreSQL 18.** A trigger `AFTER INSERT | UPDATE | DELETE ... REFERENCING OLD TABLE AS o NEW TABLE AS n` sees, as relations `o` and `n`, all rows that the statement changed through the table that it names. `MakeTransitionCaptureState` (trigger.c)
looks at the triggers of that table, not of the partition or child that holds the row, and gives the statement up to three pairs of tuplestores, for INSERT, UPDATE and DELETE. `AfterTriggerSaveEvent` puts each row there, in the columns of the named table
(`ExecGetChildToRootMap`). The stores belong to the query level (`AfterTriggersTableData`: relation OID, command, `closed`, `before_trig_done`, `after_trig_done`), so statements of one WITH query share them. `closed` is set when the first trigger that uses them runs;
rows that are changed later at the same level, by actions of foreign keys, go to new stores and fire the statement triggers once more. The same record decides that statement triggers fire once (`before_stmt_triggers_fired`, `cancel_prior_stmt_triggers`).
PL/pgSQL registers the stores for the statements of this call of the function (`SPI_register_trigger_data`): an *ephemeral named relation*, looked up after the WITH queries and before the catalog, if the name has no schema.

**Before.** The clause was parsed, stored and shown by `pg_get_triggerdef`. Statement triggers with it raised 0A000 when they fired; row triggers ignored it and the function did not find the relation.
Foreign partitions already refused to collect rows (`capturesRows`, `foreignRouter.captures`), and COPY into a partitioned table with such a trigger inserts row by row, as PostgreSQL does.

**Collecting.** `transition_tables.go`:

- `triggerTable{tbl, event, taken, beforeDone, old, new *tupleStore}`, a list in `afterTriggerQuery`; `tableOf(tbl, event)` is `GetAfterTriggersTableData`. `queueAfterStatementTriggers` cancels only events of the same record, so a closed one keeps its triggers.
- `captureTransitions(ctx, target, events...)` is `MakeTransitionCaptureState`: nil without such a trigger (disabled ones count, as in PostgreSQL), and then nothing else happens for any row. A trigger's `tgenabled` and WHEN are looked at when it fires.
- `capture.add(event, member, oldRow, newRow)` before the row's event is queued. The row is detoasted and put into the columns of the target by name (`rowOfParent`), without columns that only the child has. It owns its bytes: a scanned row can point into a page. The caller names the event: a row that
  UPDATE moves to another partition is an update for the stores and DELETE and INSERT for the row triggers; one that MERGE moves is DELETE and INSERT for both (`mtstate->operation == CMD_UPDATE` in `ExecInsert` and `ExecDelete`). A member without triggers of its own is the usual case, so this comes
  before the early return of `queueAfterRowEvent`.
- Callers: INSERT (also the batches), COPY, UPDATE and DELETE of tables, partitions and inheritance trees, ON CONFLICT DO UPDATE (update stores for the changed row, insert stores for a new one), MERGE (all three), and the actions of foreign keys, whose target is the table that has the key.
  The operators that foreign keys and MERGE build without Open get it from their maker. No capture: TRUNCATE, views (refused at CREATE TRIGGER), and logical replication's apply, as `execReplication.c`; there a function does not find the name (42P01). COPY has its own level, and its statement triggers go through the queue as well. A foreign member raises 0A000 `cannot collect transition tuples from child foreign tables` when a row of it is changed, not before (`ExecAR*Triggers`), and a change that the server could do alone is not sent.
- The stores are `tupleStore`s with `work_mem`, which go to disk when they grow. They exist from the start, so no rows is an empty relation. `endTables` closes them when the level ends or is given up, so that a loop with exception blocks keeps none. A closed store is not an empty one: a scan of it (a returned cursor) raises an error. PostgreSQL has no test there and reads freed memory.
- Without a level (`ctx.afterTrigQuery == nil`) a table with such a trigger raises an internal error, as `MakeTransitionCaptureState() called outside of query`.

**Queue.** `afterTriggerEvent` gets the record. A row or statement trigger with the clause gets its stores when it fires, and the record is closed then; one whose WHEN is false does not close it. Known deviation, as before: `tgenabled`, WHEN and the columns are looked at when the trigger fires, in PostgreSQL when the event is queued. A row trigger sees all rows of the statement, not its own: the events run after the statement.

**The name in a statement of the function.** `Context.namedStores` (name, columns, row count, store) is set for the body and its DECLARE defaults, and cleared for a function, DO block or CALL below it (a new SPI level). `ctxPlanCatalog` adds them to the catalog it makes; `storedPlanCatalog` (CHECK, defaults, generated columns,
WHEN, index predicates) does not, and the result is never kept in `PlanCatalog`. From there they are entries of `planState.ctes` before the first WITH list is planned, as the working table of a recursive query is, so what looks at that scope knows the kind already; `hideStatementScope` clears them for the body of a view. The analyzer and
`permissions.go` have scopes of their own and ask for the names after the WITH queries, without an outer scope: a statement of the function is still at the top level, where a WITH query may change data.

- A WITH query of the same name wins in FROM; a name with a schema is the table. A target is the other way round (`setTargetTable`): `WITH o AS (...) INSERT INTO o` is refused.
- CREATE TABLE AS sees the names. CREATE MATERIALIZED VIEW does, and raises 0A000 `transition table "o" cannot be referenced in a persistent object`; CREATE VIEW does not see them. COPY, LOCK, TRUNCATE and other commands with a table's name take the table.
- The plan node is a `WorkTableScan` with a `Store`: rows as counted, the costs are the same (`cost_namedtuplestorescan`); EXPLAIN writes `Named Tuplestore Scan`, without the name, as PostgreSQL. Statistics are none (`examine_variable` knows no such relation), types and collations are the table's. No parallel plan (`set_rel_consider_parallel`).
- The whole row (`o`, `o.*`, `o::text`) has the table's row type (`reliddesc`). There are no system columns: 42703.
- INSERT, UPDATE, DELETE, MERGE into the name: 0A000 `relation "o" cannot be the target of a modifying statement`, before a table of that name is looked up. `FOR UPDATE OF o`: 0A000 `FOR UPDATE cannot be applied to a named tuplestore`. A plain FOR UPDATE leaves it out.
- `EXECUTE`, cursors and FOR loops see it, since they plan in the same context. goopg plans each execution, so no kept plan points to an old store. The store is read by several scans at once: each has its own reader. 

**Errors at CREATE TRIGGER.** All of `CreateTriggerFiringOn` (trigger.c:416-600), in its order. The grammar knows `OLD ROW` and `NEW ROW` for their message, and no REFERENCING for constraint triggers.

**Virtual generated columns.** PostgreSQL 18.3 raises an internal error (`unexpected virtual generated column reference`) when a function reads one of a transition table. goopg computes the value.

**Risk.** A statement without such triggers must not become slower: one test of a pointer for each row. The planner sees another name scope only in a trigger with these relations. TPC-H and TPC-DS plans do not change.

**Tests.** `testdata/tables/transition_tables.sql` with PostgreSQL's output; `placement.sql` for foreign partitions.

## 10. Locking clauses

**Missing errors.** `analyzeLockingClauses` (`parser/analyzer/analyzer.go:512`) knows GROUP BY, HAVING and the built-in aggregates by name. PostgreSQL's `CheckSelectLocking` (parser/analyze.c:3387) also refuses DISTINCT, window functions, set-returning functions in the target list
and all aggregates, and names the strength (`FOR SHARE is not allowed with ...`, 0A000). `transformLockingClause` recurses into subqueries and views, which gives the error for `SELECT * FROM (SELECT count(*) FROM t) s FOR UPDATE`; it refuses `OF` for functions, joins, VALUES, CTEs, table functions with their own texts.
`make_outerjoininfo` (optimizer/plan/initsplan.c:1722) refuses the nullable side: `FOR UPDATE cannot be applied to the nullable side of an outer join`.
Change: port the first two over the analysed query, called for each level with the strength; move the third to the place where goopg builds its outer-join list, after views and subqueries are merged. Aggregates are recognised by catalog, not by name.

**Partitioned tables.** A single partitioned table waits and then returns the *old* row; in a join it neither waits nor locks. `findScanLeafForRel` (`executor/operators_lockrows.go:565`) finds no leaf for the parent's RelFileNode below an Append in a join, and `refetchRow` (2013) decodes with the parent.
Change: the append's children emit `tableoid` and `ctid` as resjunk columns (`add_row_identity_var`), LockRows takes the relation from the row (`ExecLockRows`: `erm->relid`), and the walk over operators to find a scan is deleted for this case. P14-7b owns these junk columns (`tableoid`, `ctid` from an append); P16-11 and P17-10 use them.

**Recheck.** `recheckChildren` (`optimizer/epqplan.go:223`) and `canRecheckRows` (308) do not know set operations, function scans and materialized CTEs. There goopg returns a row that no longer matches. PostgreSQL gives these relations `ROW_MARK_COPY`: the whole row is carried
and handed to the recheck plan (`EvalPlanQualFetchRowMark`). Change: `RecheckLeaves` gets the kind "copy", whose row comes from the current join row; Append over partitions uses the locked child.
**As built.** Rows of a subquery, function, VALUES, WITH query or set operation are copied as junk columns, one for each field (`copyRows`), and not as one composite value: goopg has no whole-row datum that keeps the types of a subquery's columns.
A semi join returns the junk columns of its inner side behind the outer row (`Join.marks`): the recheck takes the row that was found before, and does not look for another one that fits the new version. With `NOT EXISTS` there is none, so the row stays also if one fits now. An inner side that cannot be marked (a system catalog, an index scan by a row comparison, a UNION ALL) is read again. UPDATE and DELETE have no join for `IN` and `EXISTS` in WHERE; they evaluate the subquery again for the new version, so they change a row that has another match now, which PostgreSQL leaves out. An Append below LockRows is planned like any other, so restrictions go to the members and joins can be partitionwise. A Limit is above LockRows for every locking clause.
Not computed again, and so checked only with the scan's own condition: plans with an index scan by a row comparison, a lateral semi join over a copied relation, and system catalogs.
One difference is left on purpose: PostgreSQL gives the relation of a pulled-up UNION ALL a mark for a copy, but no member of it finds that mark, so the recheck reads *all* members again and joins the first row that fits.
goopg does the same if the members have the join condition (a parameterised Append, or a LATERAL subquery) and if a semi join made their rows unique (`ReadsUnionAgain`). Otherwise it checks the row that the join had. The row counts can differ if the locked row's join column was changed concurrently.

**Risk.** Plan shape of FOR UPDATE queries through the new junk columns; compare the plan gates. **Tests.** `lockp`-style pairs of sessions per node kind as isolation specs; regress `select_distinct`, `privileges`, `updatable_views`.

How a row is locked (`stampLock`, `lockVersion`): the newest version is found and
locked with no limit on the steps, and check and stamp are under one page lock. A
row is returned locked or not at all; an unlocked one would let the caller write
an old value back. All waits for a transaction (`waitForXact`: row locks, UPDATE
and DELETE, unique keys, foreign keys) and for a tuple lock are in one wait-for
graph, and closing a cycle is 40P01. PostgreSQL looks for a cycle only after
`deadlock_timeout`, so the victim can be another session there. A tuple lock is
given back when the statement goes on to another row. Waits for table locks and
advisory locks are not in the graph: they find only cycles among themselves.

**Table locks of partitions.** A statement locks every table that it reads or
changes until the transaction ends, not only the one it names: `LockPlan` does it
before the snapshot that the statement uses, and plans again if it had to wait.
UPDATE, DELETE and MERGE lock the members that the condition does not exclude and
the levels above them (`lockTargetMembers`), a routed row its partition and the
levels above (`lockRoutingPathPartitions`), row marks take RowShareLock, and
checks of foreign keys RowShareLock on the tables they read (`lockForRICheck`).
VACUUM relies on it when it cuts off the end of a table. A partition that
pruning at the start of execution leaves out is not locked (`prunedPartitions`):
the plan of a prepared statement is generic here from its first execution, where
PostgreSQL makes custom plans, which do not contain it. Differences: a cascade locks all
partitions of the referencing table; a child that was taken out of an inheritance
tree while the statement waited for it is not changed any more.

## 11. OLD and NEW, system columns, RETURNING WITH

**No row.** `injectTriggerVars` (`executor/plpgsql_runtime.go:3685`) adds `_old_<col>` only if there is a row, `lowerPLpgSQLExpr` (3176) then raises 42703. In PostgreSQL since 11 the record is NULL with the table's structure, so `OLD.b` in an INSERT trigger is NULL (pl_exec.c, `plpgsql_exec_trigger`).
Change: always add all columns, typed NULLs without a row; also for statement triggers. A field that does not exist: `record "new" has no field "x"` (42703, pl_exec.c:5238).

**System columns.** `xmin`, `xmax`, `cmin`, `cmax` give 42703 on every table. Only `ctid` and `tableoid` exist (`optimizer/ctidcolumn.go`). Change: extend `wrapWithCtid`/`statementCtidNeed` to a set of system columns: the need is computed per statement, the scan appends the wanted ones from the tuple header.
Values as `heap_getsysattr` (access/common/heaptuple.c): xmin and xmax raw (also multixact), cmin and cmax the raw command id. Index-only scans are not possible with them; `heapSystemColumnNames` (`pathindexonly.go:176`) has the list. NULL on the nullable side, by the mechanism that P16-6 makes for `tableoid`. RETURNING reads the new version's header.
Also refuse them as column names (42701 `column name "xmin" conflicts with a system column name`).

**As built.** Scans append only `ctid` and `tableoid`, as before. `xmin`, `xmax`, `cmin` and `cmax` are the internal function `__goopg_tuple_header(tableoid, ctid)`, which reads the header of that version again (`optimizer/ctidcolumn.go`, `executor/header_column.go`).
So joins, locks and rechecks carry nothing new, and a statement without them pays nothing; one that reads them pins the page once more for each row and column. INSERT ... ON CONFLICT DO UPDATE locks the new version as PostgreSQL does, so that `xmax = 0` tells an inserted row from an updated one.
Differences that stay: every statement counts as a command id; `DISTINCT ON (cmin)` is refused; the catalogs that goopg makes up in memory have no `xmin` (0A000); a pushed join computes the header columns locally; WHEN of a trigger knows only `tableoid`.

**RETURNING WITH.** `grammar/pg_grammar.y:4088`: add `returning_with_clause`, `returning_options`, `returning_option_kind` (gram.y:12377). `resolveReturning` (`optimizer/returning_oldnew.go:30`) has the names `old` and `new` built in; pass them from the parse node. `transformReturningClause` (analyze.c:2645):
42601 `OLD cannot be specified multiple times`; 42712 for a name that is in use; if renamed, `old.x` is a missing FROM entry (42P01). If a table is called `old`, the default name is not added. INSERT, UPDATE, DELETE, MERGE and ON CONFLICT share the rule.
As built, RETURNING of MERGE also sees the columns of the source relation, which come first in `*`; without them the names of the WITH clause could not be checked against it.

## 12. Data-modifying WITH on demand

**Symptom.** Lines 3838, 3847, 3856: the trigger sees 0 rows twice, PostgreSQL 0 and 1.
**Cause.** Since M0125-0054 the CTE runs when it is first read, and unread ones after the main plan in reverse order (`executor/operators_cte_dml.go`, `runPending`), which is right. But `materializedCTEScanOp.Open` runs it to the *end*, and the DML operators change all rows in their first `Next` and only then give out the RETURNING rows.
**PostgreSQL.** `CteScanNext` (nodeCtescan.c:90) pulls one row when its reader is at the end of the shared tuplestore. `ExecModifyTable` returns after each row. `ExecPostprocessPlan` (execMain.c:1494) finishes the rest.
**As built.** The operators keep their loops. `returned` (`executor/returning.go`) runs the whole statement as a coroutine (`iter.Pull2`) that stops at each RETURNING row if the statement is a WITH query, so nothing of a loop has to move into the operator. What of the `Context` belongs to the query that runs (`contextState`) is exchanged around each pull, and the coroutine reports its waits as the session's.
**First plan.**
- `dmlCTEState{op, rows, eof}` per CTE in `cteDMLPrefixOp`; `materializedCTEScanOp.Next` reads `rows` and pulls one more at the end; `runPending` drains. The snapshot swap is done around each pull. An error in a pull closes the operator.
- `insertOp`, `updateOp`, `deleteOp`, `mergeOp`: with RETURNING, `Next` handles one collected row and returns it. The collecting phase stays, so the loop index moves into the operator. Without RETURNING nothing changes. AFTER triggers stay queued to the end of the statement.
- EXPLAIN: print the CTE as `CTE t` below the main plan with `CTE Scan on t`, not the node `CTE DML`; `operators_explain.go:4944,9023,9490`. Removes the reason `cte` of 1613 and 4155.

**Risk.** Interleaved changes of the same table rely on §2. A batch insert into a foreign table reads several rows ahead (`BatchSize`), which PostgreSQL does too. **Tests.** The three upstream statements against a local table; three unread CTEs; LIMIT on the main query; a cursor closed early.

## 13. UPDATE ... FROM and DELETE ... USING through the planner

**Done** (12 §6); the target rows are not collected first, as the scan does not see the changes of its own command.

**Symptom.** FROM items are read into memory and combined with every row of the target (`updateWithFrom`, `deleteWithUsing`): quadratic (13 §1: 2055 ms against 13), no join in EXPLAIN, LATERAL references to the target's neighbours fail (`missing FROM-clause entry`).
`planForeignChange` (`optimizer/foreignmodify.go:250`) already plans the same statement for a foreign target as an internal SELECT.

**Decision.** P16-11 (document 12 §6) implements this; P17-10 puts the Append below it. This section is the specification of the recheck and of the errors. Interface: the junk columns of P14-7b, the old row where needed, and one row mark for each other relation.
- `planChangeQuery` (12 §6, from `planForeignChange`): the SELECT goes through the normal join search with the target as an ordinary relation. FOR UPDATE semantics are *not* requested; the change itself locks.
- The executor keeps the row functions behind the loops, `updateRow` and `deleteRow` (names of 13 §6), with §2's status function. The first join row of a target changes it; later ones get `tmSelfModified` and are skipped (UPDATE and DELETE only; MERGE raises 21000, §2).
- On `tmUpdated`: lock the newest version, call `rowRecheck` (`executor/epq.go`) with it and the marks of the other relations, compute NEW from the result, go on. Every further join row is tried by itself, which gives PostgreSQL's result for a second match.
  Only marked relations are replaced; the inner side of an anti join is not marked and is rescanned with the old snapshot, hence PostgreSQL's DELETE with NOT EXISTS.
- For a foreign join below the change `localJoinPath` (`epqplan.go:137`) gives the local plan. The special case for LockRows only goes away, and EXPLAIN shows it.
- Halloween: the scan reads with the statement's snapshot and command id, so new versions are invisible to it. Hash joins read the target first; index scans may meet the new version but the command id hides it. Keep collecting (`pending`) until the isolation family passes, then remove it.
- MERGE: P16-12.

**Risk.** The highest here: views with checks, WHERE CURRENT OF, generated columns, triggers, RI, order of RETURNING rows. Keep the old loops behind a build-internal switch for one commit and compare both on the regress suite; then delete them.
**Entries.** 1557, 1600, 1621, 1630 lose the reason `epq` (their reason `output` stays until document 14 is done). 713, 718, 728, 733 are SELECT ... FOR UPDATE whose local plan exists but uses another join method or sort; their reason `epq` is stale, change it to `join`. The text of the reason and 06 §7 are to be corrected.

## 14. pg_get_viewdef

**Cause.** `executor/viewdef_deparse.go` re-parses the source text and knows single SELECTs over plain tables; for joins, sublinks, set operations, CTEs, windows, constants it gives up and returns the *text of CREATE VIEW*. So `search_path`, renamed tables and columns and PostgreSQL's layout are ignored.
`pg_get_constraintdef`, `pg_get_indexdef` and `pg_get_expr` always print the schema of a function; not-null constraints print an empty definition; `PRIMARY KEY (C 1)` is not quoted.
**PostgreSQL.** `get_query_def` (utils/adt/ruleutils.c) over the stored query tree.
**Change.** Deparse from the *analysed* query. Since objects are referenced by OID there, renames are followed. The reload already rebuilds the query from `ev_action` (`nodes.RebuildViewQuery`), so for canonical rules the tree exists. Steps: (a) `get_from_clause`/`get_from_clause_item` with joins and `set_deparse_for_query` for unique
aliases; (b) sublinks, set operations, CTEs, windows, GROUPING SETS; (c) `get_rule_expr` completed and shared with constraint, index and default printing, with `generate_function_name` and `generate_relation_name` for visibility; (d) keep the old text only for a tree that could not be stored, and log it.
Size L (ruleutils.c is 13000 lines, about 4000 needed). It is display and pg_dump, not a wrong answer: last. The expression part should use the resolved calls of P15-2.
**Tests.** Round trip: create the view from the printed text and print again; regress `create_view`, `rules`; pg_dump tests.

## 15. Overlaps

- Document 13: §2 and §13 against P17-1 and P17-10 (same loops; do P14-1 first, then P17-1). §10 owns the junk columns. Document 12: §13 is specification for P16-11; `tableoid` of a missing row is P16-6. Document 15 decides ownership.
- Document 11: §5 step 5 and §7 need its function resolution (P15-2); CONTEXT of 3199 (P15-11); "UPDATE FROM swallows errors" is P17-1.
- M0149 on `after-embd-pfdw` changes `operators_ddl.go` and the analyzer; merge it before §5.

## 16. Statements that rewrite a table

**Repro.** 1000 rows, with or without CHECKPOINT; the statement in an open transaction, `kill -9`, start. "Reader" is another session during the open transaction.

| Statement | Reader | After the crash | Otherwise |
|---|---|---|---|
| DROP COLUMN, also by `DROP TYPE ... CASCADE` | 0 rows, not blocked | **0 rows** | a REPEATABLE READ snapshot taken before sees 0 rows after the commit; PostgreSQL all |
| ALTER COLUMN TYPE | 0 rows, not blocked | **0 rows** | **committed, no crash: every index of the table is empty.** `WHERE pk = 5` by index finds nothing, a duplicate key is accepted; REINDEX repairs or finds the duplicates |
| TRUNCATE | blocked, right | **0 rows** | – |
| REFRESH MATERIALIZED VIEW | 1000, not blocked (PostgreSQL blocks without CONCURRENTLY) | heap right, **indexes empty** | the same after a plain ROLLBACK |
| ALTER INDEX SET TABLESPACE | right | **`short read at block`**: the old file is removed at once | – |
| ADD COLUMN with a volatile default, identity, `bigserial`, GENERATED STORED | right | right | **old rows get NULL**: goopg never rewrites; with NOT NULL it refuses a table that has rows |
| VACUUM FULL, CLUSTER | – | right | do not rewrite: no space is returned, no order |
| table SET TABLESPACE, REINDEX, constant default | right | right | new file, pending deletes: the model to follow |
| SET LOGGED, SET UNLOGGED | – | – | 0A000 |

**Cause.** `dropColumn` phase 3 (`operators_ddl.go:30476`), `execAlterColumnType` phase 3 (30959), `truncateTableAndPartitions` (19711) and `materializeView` (23961, indexes) call `TruncateRelation` on the live file; the file system does not wait for the commit. The before-image is in the session's memory only (`recordRewriteUndo` 30615,
`TruncateUndoEntry`), and REFRESH has none. ALTER TYPE writes the rows back with `writeHeapRow`, which does not maintain indexes, and its index trees were made empty before that.

**PostgreSQL.** `RelationSetNewRelfilenumber` (relcache.c) for TRUNCATE; `ATRewriteTables` → `make_new_heap` / `finish_heap_swap` (cluster.c) for ALTER TYPE and volatile defaults, `REFRESH` likewise; indexes by `reindex_relation`. `RelationCreateStorage` and `RelationDropStorage` (catalog/storage.c) register both files.
A relation that is new in the same subtransaction may be truncated in place.

**Change.** New `executor/rewrite_table.go`, on the pieces REINDEX uses (`operators_reindex.go:337`, `rel_drop_storage.go`):
- `newRelationStorage(rel)`: number from `AllocOID` that has no file yet, `createdRelationStorage`; `swapRelationStorage(tbl|idx|toast, new)`: set the file number, session undo, `dropRelationStorage(old)`, new pg_class row. Heap, every index, TOAST heap; FSM and VM start empty.
- *TRUNCATE*: empty new files. *ALTER TYPE, ADD COLUMN that needs values* (volatile, identity, serial, stored generated; NOT NULL is then checked per row): scan old, write new, then `bulkBuildBTreeFull` for each index. A default with one value for all rows is evaluated once and stored with the column (`attmissingval`), without a rewrite, for every type and expression; a virtual generated column is filled like a stored one, because goopg stores it. The constraints in the column definition (PRIMARY KEY, UNIQUE, CHECK, REFERENCES) are added after all other actions of the statement. *REFRESH*: the same with the query as source; CONCURRENTLY keeps the file and deletes and inserts rows with index maintenance, under `ExclusiveLock` (`refresh_by_match_merge`, matview.c). *ALTER INDEX SET TABLESPACE*: `deferTablespaceMove` for indexes.
- *DROP COLUMN*: copy page by page to the same block and line pointer, taking the attribute out of each tuple. A tuple never grows by that (offsets and alignment are monotone, the bitmap gets no longer). All headers, dead versions and ctid chains stay, so TIDs, the remaining indexes and older snapshots remain valid:
  nothing to rebuild, and PostgreSQL's visibility although the file is new. The TOAST heap is copied in the same way, without the chunks of the dropped column (PostgreSQL keeps them as garbage). Tuples with fewer attributes than the table (ADD COLUMN) keep their short form.
- *WAL*: the pages of the new file as full page images (`log_newpage`), `SMGR_CREATE` before, no truncate record; no logical decoding. Unlogged and temporary tables write none (init fork for unlogged).
- *End*: commit unlinks the old files after its record, abort the new ones; replay does the same from the record's list. A crash without an abort record leaves the new file as an orphan, in PostgreSQL too; it must not be *used* again: the OID counter is logged ahead, and the existence test above covers the rest.
  ROLLBACK TO: the undo swaps back; the file stays until the end (`endPendingRelDeletes` forgets it at commit; remove that exception for these entries).
- *Lock*: `acquireDDLLockTxn(AccessExclusiveLock)` before the first read of the catalog, on table, TOAST and indexes. A reader that waited must plan again: it was planned on the uncommitted columns, and after a ROLLBACK would decode with the wrong ones. PostgreSQL locks before analysis; goopg gets a generation test after each lock that had to wait, as for the plan cache in §8.
  Built as `executor/lock_plan.go`: statements keep their weak locks to the end of the statement, and an epoch that moves when an AccessExclusive lock is granted or released tells when to plan again. If only the inheritance tree changed, and that change is not committed, the first plan is kept (`find_all_inheritors` before the lock).
- `recordRewriteUndo`, `TruncateUndoEntry`, `restoreTruncateUndo` and `logRelationTruncate` are deleted. Old WAL records of truncation must still replay.
- VACUUM FULL and CLUSTER on the same functions, with headers kept (`rewriteheap.c`), are a separate step (M, no damage today), as are SET LOGGED and UNLOGGED.

**Old clusters.** Rows lost by a crash are gone. After any ALTER COLUMN TYPE the indexes may lack rows: the guide asks for `REINDEX DATABASE` once after the upgrade; it reports the duplicates that were let in (23505), which have to be removed first. Rows with NULL from ADD COLUMN need an UPDATE. No format changes.
Found on the way: an index on a `serial` column was written with a collation in `pg_index` and searched with a text comparison after a restart. The loader now ignores that collation, and the first use of such an index checks its order (`executor/index_order.go`); one in the wrong order is not used, and new entries are refused, until REINDEX.

**Risk.** Code that takes the table's OID for its file number: search `RelOid` in standby replay, logical decoding, statistics, autovacuum, `tableOfHeapRow`; a test runs regress with a table that was truncated once. Disk space doubles during a rewrite.
**Tests.** For each statement: kill in the open transaction with and without a checkpoint, kill after the commit, ROLLBACK, ROLLBACK TO, two rewrites in one transaction, concurrent reader (waits, then right result for commit and rollback), older snapshot; each result by sequential and by index scan; no file left (`018_wal_optimize`); standby.

## 17. Full-page images in the change records

**Defect.** After a checkpoint, the first change of a page wrote its record and then the page's image as a separate `XLOG_FPI`. A crash during a page write leaves old and new halves. Replay applied the change to that page before it came to the image: with checksums the server did not start ("invalid page in block 0"); without them the change went onto garbage where the header was the old half, and the server did not start either ("will not overwrite used line pointer") or went on with it. PostgreSQL recovering the directory failed in the same way.

**PostgreSQL.** `XLogRecordAssemble` decides per registered page: an image goes into the record itself when `pd_lsn <= RedoRecPtr` and the page is not `REGBUF_WILL_INIT`. Redo restores it without reading the page (`BLK_RESTORED`) and runs the change only on the other pages.

**Change.** `Pool.LogChange` (several pages) and `MarkDirtyChangeRecordImage` (one page) make that decision for each block reference, call the encoder with the images, and stamp `pd_lsn`, the image watermark and the dirty bit. All of it runs under one read lock of `fpiPublishMu`; `PublishRedoBarrier` takes the write lock. The dirty bit was set after the unlock before: a checkpoint between the two could finish without the page and start replay after its record.
`MarkDirtyLogicalChange` and `MarkDirtyCoveredByRecordLocked` are deleted.

| Record | Blocks that take an image | Rebuilt by redo, no image |
|---|---|---|
| heap insert | the page | first tuple of a page (`INIT_PAGE`) |
| heap delete, HOT update, lock | the page | – |
| heap update (catalogs) | 0 new page, 1 old page, each alone | – |
| prune, freeze, vacuum (were right) | the page | – |
| btree insert leaf, vacuum, dedup rewrite | the page | – |
| btree insert upper | 0 parent, 1 child | – |
| btree split | 0 left, 2 old right sibling, 3 child | 1 right |
| btree new root | 1 left child | 0 root, 2 metapage |
| btree half-dead | 1 parent | 0 leaf |
| btree unlink | 1 left, 2 right sibling | 0 target, 4 metapage |
| sequence | – | the page |
| hint bits, LP_DEAD marks | `XLOG_FPI_FOR_HINT` | – |

- *Data beside an image* is left out, except the new tuple of insert and update when logical decoding reads it (`REGBUF_KEEP_DATA`): `wal_level = logical` and not a catalog. Without it `CONTAINS_NEW_TUPLE` is not set and the decoder skips the record. The old tuple is in the main data and always stays. goopg never writes the prefix/suffix form of `log_heap_update`. So decoding below `wal_level = logical` cannot work, and creating or reading a logical slot there is an error (55000), as in `CheckLogicalDecodingRequirements`; goopg let it pass.
- *Split*: the main data describes the left page by offsets also when it has an image. A split that the record cannot describe has the image always.
- *Row locks* had a goopg record without block references. It could take no image, and PostgreSQL stops at it with PANIC. They are `xl_heap_lock` now, with the all-frozen flag; the old record still replays.
- *Hints* need an image only with checksums or `wal_log_hints`: a torn page differs then only in bits that do not matter, but its checksum fails. `MarkBufferDirtyHint`: first hint on a clean page. The hint is set and marked under the exclusive content lock.
- *Redo*: an image of block 0 of an update no longer ends the redo of block 1; a lock clears the all-frozen bit also when its page has an image.
- *Bare* `XLOG_FPI` remains where the image is the whole record: metapage and root flag changes, the catalog index writers, rewritten tables.
- *Visibility map*: goopg logs clears in the heap records, which replay applies without looking at the page's LSN; a torn page counts as clear. PostgreSQL's recovery zeroes such a page in memory only and leaves the file, with stale bits; so the loader (`readVMFork`) now verifies the checksum too. A page without one, from an older goopg, is taken as it is. *FSM*: never logged; a wrong entry costs a visit to a full page. No images are compressed: `wal_compression` has no effect in goopg.

**WAL of older versions.** There the image is the next record that names the page. When a change meets a page whose checksum fails, `restoreTornFromNextImage` takes that image first, with its own LSN; the change is then older than the page and is skipped. If the next record that names the page has no image of it, the error stays. That hides nothing: the image replaces the page in any case. A standby that streams old WAL does not do it; its restart does.

**Not covered.** A row lock shared by several transactions (multixact) and the in-place change of `pg_database` had no change record, only the image on the first change; §18 has them now.

**Tests.** `testport/recovery_torn_page_test.go`: every page changed since the redo pointer is torn after a kill, with and without checksums; PostgreSQL 18.3 recovers such a directory. `change_record_image_test.go`: each record over torn pages, tuple kept or not, old WAL.

## 18. MultiXactIds

The members of a MultiXactId were in memory only. After a restart a row whose xmax
was a multi with an updater was hidden for good, also if the update had been rolled
back; the primary key accepted its key again, and VACUUM FULL threw it away. After a
crash the ids were given out again, and old rows got the members of others.

`multixact/slru.go` keeps pg_multixact/offsets and members in PostgreSQL's layout.
It writes through: a multi is in the files before CreateFromMembers returns, so
before a page can have it, and a killed server loses none. A checkpoint makes the
files durable after it has written the heap pages. Members are written first and the
end of the multi, which is the start of the next one, last: a multi whose end is set
is complete. Memory has up to 8192 multis.

**WAL.** The records are PostgreSQL's (`multixact/wal.go`): ZERO_OFF_PAGE,
ZERO_MEM_PAGE and CREATE_ID come before the change of any page that has the multi, and
redo knows TRUNCATE_ID too. The records of delete, update and lock have the xmax and
the flags that the page has after the change (`storage.TupleXmax`), with the
transaction's own number in the header; the record of a HOT update also has the xmax of
the new version, which are the lockers of the old one. The counters are pg_control's,
moved on by redo; the files are not asked, since they can have multis that WAL lost.
Only for a directory without `multixact-wal` in `goopg_features` the start looks into
them.

**Lockers of the old version.** An update keeps the KEY SHARE locks of others: the old
version's xmax has them besides the updater, and the new version gets them, also if it is
on another page (`lockNewVersion`).

**Limits.** As in GetNewMultiXactId: error 54000 when the ids come within 3 million of
half of the number space after the oldest one, or the members within a segment of the
oldest one's.

**Older directories.** The first start looks at all tables once (`repairLostMultiXacts`)
and replaces each multi that is not in the files. The new version that the row points
to names the updater, and the commit log what became of it: the row stays replaced or
is visible again. Without a new version the row was deleted, or its update was rolled
back and pruned. A dead entry in a btree index, or none in the primary key, proves the
delete, since older versions never took a row with an unknown multi for dead. The
other rows cannot be decided; they are visible again. The server log names the table
and the ctids of the rows that are visible again, before their pages change. `multixact-wal` in
`goopg_features` ends this after the next checkpoint. A standby does not do it.

Freezing and truncation: next section.

### Freezing, relfrozenxid and truncation

goopg kept relfrozenxid in memory. The oldest one of the tables that had one was the
limit up to which a checkpoint removed pg_xact, so a table that no VACUUM had frozen
was left out: after a million transactions a rolled back row of such a table was
visible. relminmxid did not exist.

- `commands/vacuum/cutoffs.go` is `vacuum_get_cutoffs`, `freeze.go` is
  `heap_prepare_freeze_tuple` and `FreezeMultiXactId`. xmin stays and gets
  `HEAP_XMIN_FROZEN`. A page is frozen if one of its tuples has to be; PostgreSQL also
  does it when that costs no extra image, goopg does not. A tuple whose xmin has
  aborted or whose multi is not known is no error, but stays and holds the table's
  horizon back; the log names the relation. An all-frozen page has no ids at all.
- A new table starts with the oldest running transaction. VACUUM writes relfrozenxid and
  relminmxid into the pg_class row and datfrozenxid and datminmxid, the minimum of
  pg_class, into pg_database, in place with `XLOG_HEAP_INPLACE`
  (`executor/frozen_ids.go`). They never go back. goopg's TOAST tables have no pg_class
  row, so the horizon of the table is that of both. A VACUUM of the database takes
  the catalogs too, and `goopg_relstats`, which is in no catalog and is read
  for the minimum.
- The autovacuum launcher takes the database with the oldest datfrozenxid or datminmxid
  if that is older than autovacuum_freeze_max_age or its multixact sibling, also
  template0.
- VACUUM warns about a horizon that is held back and about multixacts near wraparound as
  `vacuum_get_cutoffs` does. A full pg_multixact/members lowers the age
  (`MultiXactMemberFreezeThreshold`).
- A standby of goopg takes both ids into its catalog when it replays the in-place change
  of a pg_class row (`StreamReplayer.SetInplaceReplayHook`).
- After a checkpoint pg_xact is truncated up to the oldest datfrozenxid, pg_subtrans up to
  the oldest running transaction, and pg_multixact up to the oldest datminmxid with
  `XLOG_MULTIXACT_TRUNCATE_ID`. A transaction can have read a multi just before
  VACUUM removed it from the row, so those that run when the horizon is seen must end
  first, and a later checkpoint truncates. pg_control has oldestXid and oldestMulti, and a start
  takes older transactions for committed.
- A directory without `frozen-ids` in `goopg_features` gets datfrozenxid from its pg_class
  rows at the first start. Until then nothing is truncated.

## 19. Locks of the logical replication workers

An apply worker, a parallel apply worker and a table copy each have a lock identity and
a slot in `pg_stat_activity` (`executor.ApplyProc`; `internal/executor/applyworker_locks.go`).
A change takes RowExclusiveLock on its table and, for a partitioned one, on the
partitions from there to the leaf. TRUNCATE takes AccessExclusiveLock on all its
relations, partitions included, before it empties the first. The snapshot is taken after
the lock, and the table is looked up again after a wait. The locks go with the
transaction; a relation that is not to be applied is released at once.

A prepared transaction takes the identity over. Its state file has a record per
relation lock, as PostgreSQL's, also for sessions; startup and promotion grant them
again. The records of older files are none, those transactions have no locks after the
restart, as before.

Deadlocks: relation locks are in the lock manager, transactions in the wait-for graph of
`operators_storage.go`, and each side found only its own cycles. A wait for a relation
lock is now an edge of the graph too (`rel_lock_deadlock.go`). Cycles of relation locks
only are left to the lock manager.

Difference from PostgreSQL: the table synchronization worker there waits for the lock on
its table without a limit. goopg copies the tables one after the other, in the
statement that adds them or in a retry that holds the apply worker. The copy therefore
does not wait. If the table is locked, it is tried again after
`wal_retrieve_retry_interval`; the retry waits for the lock, visibly, before it stops the
apply worker. `lock_timeout` does not apply to that wait.

## 20. Foreign key queries lock the rows they find

The queries of `ri_triggers.c` end with `FOR KEY SHARE`. goopg only looked at the
referenced row, and waited if another transaction was deleting it at that moment. For the
other order (the reference is there, not committed, and somebody deletes the parent) each
DELETE and key UPDATE of a referenced table first read the whole referencing table for
rows of open transactions. Between those two looks a reference could get lost, and in
REPEATABLE READ a reference that was committed after the snapshot was not seen at all.

`lockMatchingRow` (`operators_fk.go`) is now that query for one row: it finds the row by
the unique index, or by a scan of the table, and locks it with `lockRowsOp.stampLock`. A
row that was deleted meanwhile is not there; one that was updated has to match again; in
REPEATABLE READ both are 40001. The check of a new reference, NO ACTION and RESTRICT use
it, and the lock is all that a concurrent DELETE has to wait for. ADD CONSTRAINT and
ATTACH PARTITION check without row locks as before (`assertParentExists`), like
`RI_Initial_Check`.

**Snapshots** (`beginRIQuery`, for `ri_PerformCheck`). In REPEATABLE READ the check of a
new reference uses the transaction's snapshot, unless the referenced table is partitioned.
The other queries see all that is committed; if they come to change a row that the
transaction's snapshot does not see, that is 40001 (`riCrosscheck`). A trigger function
that they fire has the transaction's snapshot.

**Deferred.** The session keeps the events, one per row, not the names of the constraints:
at COMMIT or SET CONSTRAINTS each is checked as it would have been at the end of its
statement, and a deleted parent gives the message of a deleted parent. PostgreSQL refuses to
rewrite or truncate a table with pending events. goopg does not yet, so if the file of the
table is another one than when the event was queued, the whole table is checked.

**Cost.** One row lock with its WAL record per new reference, as in PostgreSQL; none if the
transaction has the lock already.

## 21. Roles by OID

Owners, privileges, default privileges, policies, user mappings and memberships have the
OID of the role in memory, as the catalogs on disk do; a name is looked up when a
statement has one and printed when it is asked for. ALTER ROLE ... RENAME therefore
changes nothing but the role. An open session keeps names, which are what its settings
hold, together with the OIDs they stood for (`connTxState.roleOIDs`), and follows a rename
before its next message: it never becomes a new role of the old name.

Privileges are kept by database, object and column (`catalog.ACLKey`). Each database has
its own for the built-in functions and the schema public; older versions had one for all
databases, and after the upgrade each database has what is in its own pg_proc and
pg_namespace.

CREATE, ALTER and DROP ROLE run in the transaction of the statement, and so does the
password in the login store.

**Older directories.** In older versions the tables of a renamed role went to the
bootstrap superuser at the next change of their pg_class row or at a restart, and GRANT
and REVOKE after the rename dropped the entries of the role from the object. What the
files no longer have cannot be found again. Where a role was ever renamed: look for
relations that `postgres` should not own and give them back with ALTER TABLE ... OWNER TO,

    SELECT oid::regclass, relkind FROM pg_class WHERE relowner = 10 AND oid >= 16384;

and for entries without a grantor or with a number for a name,

    SELECT oid::regclass, relacl FROM pg_class
      WHERE relacl::text ~ '/[,}]' OR relacl::text ~ '[{,/"][0-9]+[=,}"/]';

there REVOKE ALL and GRANT again; then repeat the grants to the role itself. The ACLs of
functions and types are right.

## 21. Former definitions for logical decoding

**Defect.** A walsender decodes a change with the names, columns and publications of its time. goopg's catalog has only the present, so DDL kept what it replaced in memory. After a restart or a crash of the publisher that was gone: rows changed before an `ALTER TABLE ... RENAME` or `ALTER PUBLICATION ... DROP TABLE` and not yet sent came under the new name, or not at all. DDL over the extended protocol or in a function was never kept, and a standby had nothing.

**PostgreSQL** reads its versioned catalogs with a historic snapshot, and keeps the old rows with the slot's `catalog_xmin`.

**Change (P14-54).** At `wal_level = logical` each DDL statement logs the definitions that it replaced (`xlog.DecodingHistory`), as JSON in a logical message with the prefix `goopg.decoding_history` and database 0. The record is ordinary: PostgreSQL replays it as nothing, and its decoding skips it because no slot has database 0 (`logicalmsg_decode`). A slot keeps the WAL from its `restart_lsn` on, which is all that it can still decode, so the entries that it needs are always there.

- In memory are the entries since the server started, while a logical slot exists. A decoder that begins earlier first reads the WAL between its `restart_lsn` and that point (`Load`), once.
- A standby takes the entries while it replays. The primary logs them also without a slot of its own, because the standby may have one.
- Entries of a rolled back or crashed transaction do no harm: the changes after them are not decoded.

**Cost.** Two passes over the tables of the database for each DDL statement; with 3000 tables an `ALTER TABLE` takes 170 ms instead of 134 ms. Nothing below `wal_level = logical`.

**Not covered.** A change that another transaction makes between a DDL and its commit is decoded with the new definition.

## 22. Objects in pg_temp

Temporary relations are per session (`catalog/temp_relation.go`); the other objects of a
temporary schema are too (`catalog/temp_objects.go`). A name `pg_temp` in a statement becomes
`pg_temp_N` of the session (`ddlOp.realTempSchema`), after the check of TEMP on the database.
Nothing of them is written to the catalog heaps, so a crash leaves nothing. The end of a
session and DISCARD TEMP drop them with CASCADE (`dropTempRoutines`, `DropSessionTempObjects`).

- Functions, aggregates and operators are never found without the schema, as in PostgreSQL.
  Types are; their registries have one entry per name, so a temporary one has a key with its
  session in it.
- Columns store the name of a type. A temporary domain with the name of a permanent one would
  take the place of its CHECK in the session, so a permanent type wins, and making a temporary
  type of that name is an error (0A000). PostgreSQL lets it hide the permanent one.
- A permanent object may not use a temporary function, operator or type (0A000,
  `refuseTempRefs`, `checkTypeFor`). PostgreSQL makes the object and drops it with the session.
  Expressions are texts here, in which `pg_temp` is the schema of whoever reads them.
- Casts, collations, conversions, operator classes and families, statistics and text search
  objects in pg_temp are 0A000.
- pg_type does not list temporary types; pg_proc, pg_operator and pg_aggregate list all.

Older versions wrote these functions with the OID of pg_catalog. The reload leaves them out,
and `Server.dropTempLeftovers` deletes the rows before the first connection. A routine that is
made in pg_catalog on purpose has the mark `InPGCatalog` in its row; without the mark the owner
decides (`executor.FindTempLeftovers`).

## 23. Names in stored expressions

PostgreSQL resolves the names in a view, default, constraint, index, policy, trigger condition,
partition key, statistics object or argument default once, at CREATE, and stores OIDs. goopg stores
SQL text and looked the names up again at each use, with the `search_path` of whoever used the object:
a view could read another user's table, and a rename broke or redirected it.

**Form.** The text stays, but a name that was resolved gets a mark in the place of the schema:
`"\x01<oid>".name` (`catalog.StoredName`). The parser needs no change; `LookupTable` and
`Routines.LookupByName` find the object by the OID and ignore the name behind the mark. System functions
that an exact match does not choose are written as `pg_catalog.f`. A client cannot use a mark:
an ordinary role has no USAGE on such a schema, and a superuser gains nothing by it.
`bindViewNames`, `bindTreeNames`, `bindExprNames` (`executor/stored_names.go`) make the text and keep the
old one if it does not resolve to the same columns.

**Columns of a view.** `*` and `(f()).*` are written out. A relation gets an alias list with the names its
columns have at CREATE (`"\x01<oid>*"` if the query had none), and RENAME, ADD and DROP COLUMN change that
list in all views (`followColumnInViews`), so the names in the query stay valid. A column added later has a
name there that no query can use.
The same happens to relations in the subqueries of policies (`followColumnInPolicies`). A view that is
stored as a query tree has column numbers and needs nothing.

**Comparison.** Two expressions can be the same with and without the mark. ON CONFLICT resolves its target and
compares it with the expressions of the index, as `infer_arbiter_indexes` does; a call is identified by the
OID of its function. Partition keys and trigger conditions are compared without `pg_catalog.`.

**Dependencies.** `storedUses` and `viewReads` find the users of an object by the marks. DROP uses them, and
so does ALTER COLUMN TYPE, which refuses a column that a view or policy names.

**Display.** `displayNames` replaces the marks by the present name, with the schema if `search_path` does not
find the object. Virtual catalogs pass through it in `valuesOp.Open`, EXPLAIN in `explainShown`.

**CREATE DATABASE ... TEMPLATE** gives views, sequences and functions new OIDs; `StoredNumbers` translates the
marks.

Not covered: types and collations in casts, bodies of SQL functions, rule actions. PostgreSQL also has text in
the body of an ordinary SQL function; BEGIN ATOMIC bodies and rules should follow. An older version cannot read a
directory with such expressions. What older versions stored stays as it is: `SearchPathDependents` lists it in
the log at each start; `docs/reference/upgrade-notes-part-two.md` says how to create it again.

## 24. Functions in statements

A statement that names a function (ALTER, DROP, GRANT, COMMENT, CREATE TRIGGER, EVENT TRIGGER, OPERATOR, CAST, TRANSFORM, LANGUAGE, ACCESS METHOD, CONVERSION, FOREIGN DATA WRAPPER, ALTER EXTENSION) finds it with `lookupFuncWithArgs` or `functionNamed` (`executor/routine_name.go`). Both use `parsefunc.LookupFuncWithArgs`, the counterpart of the C function: types by OID, the first schema of the search path, functions and procedures of one signature hiding each other, built-in functions included. The registry's own lookups by name without a schema look in all schemas and are not for statements.

DROP FUNCTION, PROCEDURE and ROUTINE look up all their functions first and drop them together (`dropRoutines`), so a list may contain a function and what depends on it. In a transaction block the drop is carried out at the commit, but later statements of the transaction do not find the function (`functionCatalog`).

The owner check and the statement share the result of the lookup (`ddlOp.foundRoutines`), and CREATE OR REPLACE replaces only the function whose owner it has checked (`Routines.CreateReplacing`): with two lookups the statement could change a function that nobody checked, because the name was ambiguous for one of them or because another session moved something in between. For the same reason `ddlOp.qualifyNames` gives a schema to the names of collations, conversions, statistics and text search objects before the check, since their registries take a name without one for public's.

A call finds functions of the search path only. The exception is a text that a version before section 23 stored, which does not say where its names were found (`SearchPathCatalog.FindsAnywhere`).

## 25. Page locks of scans

A sequential or bitmap heap scan holds the content lock of a page only while it looks for the visible tuples (`executor/scan_pagemode.go`, the counterpart of `heap_prepare_pagescan` and `BitmapHeapScanNextBlock`). It notes offset, length and attribute count of each tuple that its snapshot sees, releases the lock, keeps the pin, and decodes the rows one by one from the page. A lock that is held while a row is returned is held for as long as the plan above takes, and a statement that reads the page again waits for itself as soon as a writer queues between the two.

Without the lock only what the pin protects may be read: the body of a tuple, since pruning needs the cleanup lock. xmin, xmax and the infomask can change, so whatever depends on them is decided under the lock: visibility, the conflicts of SERIALIZABLE, and which hint bits are missing. The snapshot and the command id are those that the scan was opened with, not the current ones of the context, which a function in the statement can have moved. On a page marked all-visible the tuples are not tested, except on a standby. Hint bits are set for the whole page at once, under the exclusive lock.

Index scans, index-only scans and TID scans fetch one tuple under the lock and evaluate nothing while they hold it.

A build with the tag `goopg_latchcheck` panics if a goroutine locks a page that it has locked already, or returns a row of a statement while it holds the lock of a page. For the executor: `go test -tags goopg_latchcheck ./internal/executor`; for the servers of testport: `GOFLAGS=-tags=goopg_latchcheck`.

## 26. Insertion into unique indexes

`_bt_doinsert` checks for a duplicate and inserts the entry in one step, with the leaf latched. goopg looked for the duplicate with an index scan before it wrote the heap row, and inserted the entry afterwards with a second descent. A counter per hash of the key (`unique_insert.go`) told whether someone had inserted the key in between, and then the check was repeated. A row of a table with a primary key cost four times as many instructions for its index as in PostgreSQL.

**The insertion.** `BTree.InsertUnique(key, ptr, dup, mode)` (`access/nbtree/doinsert.go`) is `_bt_doinsert`:

1. The search key is the entry without a heap TID, so the descent ends at the first leaf that can have an entry with the key. In the blob format, whose separators have no heap TID, it takes the leaf before a separator that is equal to the key. All inserters of a key begin there. If the leaf that was the rightmost one at the last insertion still is, has room, and its first entry sorts before the key, it is taken without a descent (`_bt_search_insert`); it is tried with TryLock and forgotten when it does not fit.
2. The leaf is latched exclusively. `checkUnique` finds the first entry with the key by a binary search that compares on the page, and asks `dup.Conflicts` for the heap TID of each entry of that key, each one of a posting list, except those marked dead. If the high key has the key too, it goes on to the pages on the right with a shared latch on one of them at a time, while the first leaf stays latched.
3. Without a conflict, `stepRight` goes to the leaf where the entry with its heap TID belongs. The page on the left stays latched until the next one is (`_bt_stepright`); an unfinished split on the way is finished first. The place found by step 2 is used if the leaf is still the same and has no entry with the key.
4. The entry is put on the page and logged under the same latch. If it does not fit, deduplication and splits work as before, with the latch that is already held.

Another inserter of the same key waits for the latch of step 2 and then finds the entry. So nothing has to be repeated and the counters are not needed.

**Waiting for another transaction.** `Conflicts` never waits. When the row that has the key was inserted, or is being deleted, by another open transaction, it answers "conflict" and leaves the transaction's number. `InsertUnique` returns, which releases all latches and pins, and nothing has been inserted. `insertUniqueKey` (`executor/index_insert.go`) then waits for the end of that transaction, with the error context `while inserting index tuple (b,o) in relation "t"`, and begins with step 1 again, as `goto search` does: the page may have been split, and others may have inserted the key. The heap row that the entry points to is already there, so two transactions that insert the same two keys in different order wait for each other, and the deadlock check finds it.
A live row with the key gives 23505 at once. Under SERIALIZABLE the check for a conflict with readers comes first and can give 40001.

**Order of latches.** Index page before heap page: `Conflicts` takes the shared latch of one heap page while the leaf is latched, as `table_index_fetch_tuple_check` does. This is safe if nothing latches an index page while it holds a heap page. That was already required, since the removal of dead entries before a split reads the heap under the leaf's latch. Within the index the order is left to right and child before parent. A shared latch in step 2 is taken only to the right of a held page. Vacuum latches in the same directions.

**When the check is made.** `insertCheckedEntry` checks each entry of a unique index, unless the check of an UPDATE has left the note that the key is as it was (`uniqueProbe.unchanged`). A note that gets lost costs a check and not a duplicate. The body of a function has its own notes, since it can store rows while the caller is between the check and the entry. The cases:

| Case | Entry | Check |
|---|---|---|
| unique, not deferrable | `UniqueYes` | in the insertion |
| UPDATE that does not change the key | plain insertion, or none for a HOT update | none (`UNIQUE_CHECK_NO` with `indexUnchanged`) |
| deferrable: at the end of the statement or transaction | `UniquePartial` | in the insertion; only a key that is there already, or in an open transaction, is queued. At the end the index is searched and open transactions are waited for (`unique_key_recheck`). Of two transactions the one that inserts later finds the other; if both were queued, they would wait for each other |
| key with a NULL | plain insertion | none; NULLs are distinct |
| NULLS NOT DISTINCT | `UniqueYes` | in the insertion: the index has entries for NULLs, and NULL is equal to NULL in the comparison (P17-204) |
| NULLS NOT DISTINCT, index without entries for NULLs (blob format) | plain insertion under the lock of the key's counter | before, by a scan of the heap, as until now |
| exclusion constraint | plain insertion under the lock of the key's counter | before, as until now |
| arbiter of ON CONFLICT | `UniquePartial` | see below |
| other unique indexes with ON CONFLICT | `UniqueYes` | before the row is written, as until now, and again in the insertion |

**Rows of failed statements.** The heap row is written before the check, so the row of a failed INSERT stays until its transaction ends. PostgreSQL ends it at the error (`AbortCurrentTransaction`): the transaction, or the innermost savepoint, is marked as aborted, and nobody waits for it although the client has not sent ROLLBACK yet. goopg did that at ROLLBACK or ROLLBACK TO only. Now `abortCurrentLevel` marks the XIDs of the level at the error: those of the savepoint with `MarkSubxactAborted`, that of the transaction with `ReleaseXIDWaiters`, which keeps its slot in the proc array until the block ends but makes `IsXIDActive` false and `IsAborted` true.

**ON CONFLICT.** `ExecInsert` first asks for a conflict without inserting (`ExecCheckIndexConstraints`), which can wait. Then it writes the heap row speculatively and inserts the arbiter's entry with `UniquePartial`: the entry is inserted in any case, and a conflict is only reported. With a conflict the heap row is killed (`heap_abort_speculative`) and everything starts again with the first question. The answer "conflict" of `UniquePartial` includes rows of transactions that are open, and the wait for them happens in the first question, after the own row has been killed; so two sessions with the same key do not wait for each other. With DO NOTHING without a target every index is an arbiter in PostgreSQL; goopg inserts into the others with `UniqueYes` and turns 23505 into a skipped row. The result is the same, but under SERIALIZABLE a conflict with a reader can be 40001 there.

Two differences from PostgreSQL stay as they were (P14-114). The killed row keeps its xmin, where `heap_abort_speculative` makes it invalid, so a third session waits for the transaction. And an inserter that meets a speculative row in another unique index waits for the transaction and not for the speculative token (`SpeculativeInsertionWait`). Both can end in a deadlock (40P01) that PostgreSQL does not have.

**Open indexes.** `ExecOpenIndices` opens the indexes of a result relation once for a statement. The context of the statement keeps the list of indexes of each table it inserts into, and for each index the tree, the check and the form of the tuple. Each has the version of the catalog it was read at, and is read again if the version has changed, so a function in the statement can create an index. The file is compared for each row, since REINDEX and its undoing change it without a new version.

**The key.** `indexTupleForm.key` writes the index tuple for the usual types directly from the row into a buffer that is used for all rows. NULLs, expressions and other types go through `indexEntryKey` as before. The test `TestIndexTupleFormIsTheGeneralTuple` compares both. The search key of step 1 is a copy of the tuple with TID (0,0), since heap offsets begin at 1.

**Instructions for 400,000 rows by COPY** (in 10^9; the table alone, and with an index):

| | PostgreSQL | before | now |
|---|---|---|---|
| no index | 9.1 | 11.1 | 10.6 |
| unique (orderkey, linenumber), ascending | 13.8 | 36.7 | 21.6 |
| unique, random | 16.4 | 44.9 | 30.4 |
| not unique, ascending | 13.9 | 29.0 | 20.7 |

What remains is the allocation per row for the entry and the WAL record, and the split with its copies of all items of the page.

## 27. Rewrite rules (P16-26)

Not merged: the work was stopped, and statements with rules are refused (0A000). The unfinished code is on the branch pfdw11-rw.

**PostgreSQL.** `QueryRewrite` turns a statement into a list of queries. `RewriteQuery` takes the enabled rules for the event (`matchLocks`, in the order of their names), makes one query for each action (`rewriteRuleAction`) and treats each of them the same way again. An action is planned with the FROM items and conditions of the original statement added to its own: OLD is the target relation of the original, NEW.x is the expression that the original assigns to x. An unconditional INSTEAD rule replaces the original; a conditional one adds `(condition) IS NOT TRUE` to it. The original comes first for INSERT and last for UPDATE and DELETE, and each query sees what the queries before it did.

Only the relation that the statement names counts. Rules of the partition that a row goes to, or of a child that an UPDATE of the parent changes, do not fire; OLD in an action of the parent's rule does read the children, unless the statement says ONLY. COPY FROM runs no rules. The queries of foreign key actions do.

DO ALSO NOTHING is stored and does nothing, but counts for MERGE and, if it is ON UPDATE, for ON CONFLICT.

**goopg** has no query tree but plans the parse tree, so the rewriting is a step from statements to statements before one is planned (`optimizer/rules.go`). A rewritten query is a statement, where it comes from (original, INSTEAD, conditional INSTEAD, ALSO), and whether it sets the command tag. The original is analyzed first, also if it will not run: its errors (unknown columns, 428C9 for GENERATED ALWAYS) come before those of the rules, and the types of `$n` are taken from it alone.

**The source.** For an action that needs rows of the original, the FROM items and the WHERE of the original become a derived table in the FROM of the action (USING of a DELETE; INSERT ... VALUES becomes INSERT ... SELECT):

    UPDATE t SET a = a + u.n FROM u WHERE t.id = u.id
    ON UPDATE TO t DO ALSO INSERT INTO log VALUES (old.id, new.a)
    INSERT INTO log SELECT s."t.id", s."t.a" + s."u.n"
      FROM (SELECT t.id AS "t.id", t.a AS "t.a", u.n AS "u.n" FROM t, u WHERE t.id = u.id) s

- The source has only *columns* of the original's FROM items. The expression for NEW.x stands in the action at each reference, over the columns of the source. It is therefore evaluated where and as often as in PostgreSQL: `nextval` in a SET runs for each reference and each row of the action's join, and a division by zero under a false CASE is not met.
- INSERT ... SELECT and INSERT with several rows of VALUES: the query is the source, and NEW.x is its output column, evaluated once per row whatever the number of references. So is a DEFAULT written in one of several rows. The default of a column that the INSERT leaves out is an expression at each reference.
- INSERT with one row of VALUES has no source; its expressions are put in place of NEW.x.
- Expressions of the original are resolved in the scope of the original, never in that of the action: an expression that is moved carries its resolved columns, and a name that the original does not know is an error although the action would know it.
- The source is not seen by `*` nor by plain names. `RangeVar.OfTarget` says so today for table functions and in the analyzer only; it must hold for derived tables, pulled up or not.
- NEW.x has the *assignment* coercion of the column, for a written value as for a default: `'abcdef'` for a varchar(3) is an error, not 'abc'; an integer column refuses a text value with 42804. It is a node of its own (`parser.AssignedExpr`), since a cast in SQL is an explicit one. `SET arr[2] = 5` and `SET c.f = 1` give NEW.arr and NEW.c as the whole new value, in the same node.
- NEW.x without an assignment is OLD.x for UPDATE; for INSERT the default, or NULL. A generated column is not assigned: NULL for INSERT, the old value for UPDATE. Several rows of VALUES with DEFAULT into a view: NULL for the actions, while the original keeps DEFAULT for the base table.
- A system column of NEW is that of OLD for UPDATE and NULL for INSERT. `new`, `new.*` and `old` are rows of the table's type, with NULL for dropped columns.
- `UPDATE t SET (a, b) = (SELECT ...)` with a rule that uses NEW.a is PostgreSQL's error about a multiple assignment.
- `WHERE CURRENT OF c` belongs to the source, for which SELECT gets that condition as an internal form.
- The target relation is left out of the source if neither OLD nor NEW nor a condition needs it (`keeporig`).
- An action with UNION to which a source or a condition would be added is "conditional UNION/INTERSECT/EXCEPT statements are not implemented".
- A subquery in the FROM of the action that uses OLD or NEW becomes LATERAL.

**The original** stays, or gets `AND (condition) IS NOT TRUE`. An INSERT with one row of VALUES then becomes INSERT ... SELECT ... WHERE.

**WITH.** The WITH of the original is copied into each query, with PostgreSQL's errors for equal names, for data-modifying items in INSERT ... SELECT, and for more than one resulting query (utility queries do not count). A data-modifying item of any statement, SELECT included, has the rules of its own target applied first; it may only become one query, with the five errors of `RewriteQuery`. A name in the action must not be caught by a WITH query of the user, since the action runs as the owner. So the marks below come before this.

**Refused by PostgreSQL**, with its texts: a relation and event met again on the way down ("infinite recursion detected in rules for relation"), only if queries came out of the rules, so not for INSTEAD NOTHING; ON CONFLICT if queries came out of the rules or the table has any ON UPDATE rule, a disabled one included; MERGE into a relation with an enabled rule; RETURNING without a matching list (below).

**Views.** Without an unconditional INSTEAD rule a view is changed through its base table or its INSTEAD OF triggers as now (`resolveViewTarget`), with the rules of each relation on the way applied: a level that has rules ends the walk. A conditional INSTEAD rule makes a view not updatable, with PostgreSQL's DETAIL. The INSERT that a rule makes is planned as any other, triggers included, which repairs `european_city_view` of triggers.sql.

**RETURNING.** With only ALSO rules the original keeps its list. If an unconditional INSTEAD rule has a list, the target's columns in the user's list, under the names that the user gave to OLD and NEW, are replaced by the rule's expressions, and other FROM items come from the source. If an INSTEAD rule applies and none has a list: "cannot perform INSERT RETURNING on relation", with the HINT.

**Execution.** `RuleQueries` is one node with the plans of all queries, each with its own scope of parameters, WITH queries and triggers. They run one after the other, each with a new command id, with their triggers at the end of each. All of them run before the first row of RETURNING is given out, also for a cursor and for Execute with a row limit.

What becomes of the rows of a query that does not set the tag depends on the caller (`PortalRunMulti`):

| Caller | A SELECT action | Tag, count |
|---|---|---|
| simple protocol | each is sent as a result set of its own | of the query that sets the tag |
| simple protocol, that query has RETURNING | dropped | the same |
| extended protocol | dropped; Describe says NoData | the same |
| SPI | dropped; if no query sets the tag: FOUND false, ROW_COUNT 0, and no error about a missing destination | the same |
| SQL function | dropped | rows of the last query that sets the tag |

So the node has the output of the query that sets the tag only, and the simple protocol gives it a receiver for the others. A query sets the tag if it is the original, or, if that does not run, the last INSTEAD query of the same command. If there is none, the tag is `INSERT 0 0` and so on. The count of the original leaves out the rows that a conditional INSTEAD took.

EXPLAIN prints the plans one after the other, "NOTIFY" for a NOTIFY and "Query rewrites to nothing" for none; with ANALYZE it runs all of them.

**Permissions.** What the rule touches is checked as the owner of the relation with the rule (`setRuleCheckAsUser`). What the original names is checked as the user, in each query that is made from it; if no query is left, nothing is checked, as in PostgreSQL. `findPermissions` must return those of all queries.

**Names in actions.** Actions and conditions are stored as text. They get the marks of section 23 at CREATE RULE, so that they follow renamed objects and depend neither on `search_path` nor on the user's WITH; `pg_get_ruledef` shows the present names.

**Rules that a PostgreSQL server made** (`RuleInfo.Tree`) hold a query tree. A statement that needs one is refused (0A000).

**Where it is called.** At the common entry of the planner and in `planDMLCTEBody`, which plans the DML of a WITH directly. Foreign key actions build their operators without a plan (`ri_event.go`); a table with a rule for the event must take the way over a statement, with PostgreSQL's "gave unexpected result" if the rule changes the number of rows. Places that ask for the type of the top node must know `RuleQueries`: the command tag, the lazy portal, PL/pgSQL's DML test, parallel plans, plan walks, `PlanIsPrivate`, `HasForeignScan`. The plan caches must drop a plan when a rule changes, and have `session_replication_role` in their key.

**Order of work.**
1. A statement that a rule would change is refused everywhere: planner entry, WITH items, foreign key actions (done).
2. Marks in actions and conditions.
3. INSERT, UPDATE and DELETE on tables: source, original, errors (MERGE, ON CONFLICT, UNION, multiple assignment), tag, receivers, EXPLAIN, permissions.
4. RETURNING. 5. Views. 6. WITH. 7. Foreign key actions.

Until a step is done, its statements stay refused, never ignored.

**Tests.** `tables/rules_*` against PostgreSQL 18.3 for each paragraph; one test for each row of the table of callers; a random test that makes tables, rules and statements and compares all tables with PostgreSQL after each statement; regress `rules`, `updatable_views`, `with`, `returning`, `triggers`.

## Tasks

Sizes: S up to 300 lines, M up to 1000, L above, without tests. "Up" is the upstream difference list (loopback and remote), "TODO" the entries in `TODO-PFDW.md`. Every task that touches planner or executor also runs tpch-spotcheck and the SF0.25 gate.

| Id | Task | Needs | Size | Files | Verified by | Removes |
|---|---|---|---|---|---|---|
| P14-20 | Rewrites into a new file: a) helpers, TRUNCATE, ALTER TYPE with its indexes, REFRESH, index tablespace; b) DROP COLUMN page by page; c) ADD COLUMN with values for old rows; locks and replanning (§16) | – ; before P14-2, 3, 4 | L (a M, b M, c S) | `executor/rewrite_table.go` (new), `operators_ddl.go`, `rel_drop_storage.go`, `session.go`, `access/transam/pending_rel_delete.go` | crash matrix of §16; `018_wal_optimize`; regress `alter_table`, `truncate`, `matview`; standby test | none |
| P14-1 | `heapTupleUpdateStatus` at every stamp, each caller with its column of the table; moved and deleted rows; lost updates and second match in UPDATE ... FROM; self-referencing foreign key (§2) | – | M (upper end) | `executor/tuple_update_status.go` (new), `operators_storage.go`, `operators_merge.go`, `operators_upsert.go`, `operators_fk.go`, `operators_lockrows.go` | a case per cell, both 21000; isolation family; pgbench smoke | core defects, no entry |
| P14-2 | Renumber attributes in all catalogs at DROP COLUMN; damaged indexes marked at load (§3) | P14-20b | M | `executor/operators_ddl.go`, `sys_pg_*.go`, `catalog/catalog.go`, `initdb/open.go` | restart test per catalog; primary key on the last column; column ACL; guard over catalogs; a data directory of 79d9d5008 | none |
| P14-3 | Schema names exact (§5.1) | – | M | `catalog/catalog.go`, `initdb/catalog_heap_reload.go`, `executor`, `optimizer` | restart with `"S 1"."T 1"`; `DROP SCHEMA "Sc"` keeps `sc`; all of regress | TODO: quoted schemas after a restart |
| P14-4 | pg_trigger rows and reload; rule for RI rows; indexes of partitioned tables reloaded, incomplete ones invalid; `TestCatalogRestartParity` (§4, §9) | P14-20 (same file) | M | `executor/sys_pg_trigger.go` (new), `operators_ddl.go`, `initdb/open.go`, `catalog_heap_reload.go`, `postmaster/database_ddl.go` | parity test after stop and after kill; new partition has its index; a data directory of 79d9d5008 with a partition without index; a cluster made by PostgreSQL with foreign keys | TODO: user triggers lost |
| P14-5 | Trigger clones; leaf's triggers everywhere; missing clones made at load; run-time and plan-time merging deleted (§9) | P14-4 | L | `operators_ddl.go`, `operators_ddl_partition.go`, `operators_trigger.go`, `partition_triggers.go`, `foreign_route.go`, `optimizer/foreigntree.go` | trigger matrix; regress `triggers`; upstream lists unchanged | TODO: partition triggers, `TG_TABLE_NAME` |
| P14-6 | ACL maps keyed by database and OID; `...AllDBs` lookups removed (§6) | – | M | `catalog/catalog.go`, `acl_restore.go`, `initdb/acl_reload.go`, callers in §6 | template and clone, before and after a restart | TODO: template and clone share ACLs |
| P14-7 | Locking clauses: a) errors, b) partitioned tables, with the junk columns `tableoid` and `ctid`, c) recheck of copied rows (§10) | c: P14-1 | S + M + M | `parser/analyzer/analyzer.go`, `optimizer/planner.go`, `epqplan.go`, `executor/operators_lockrows.go`, `epq.go` | texts against PostgreSQL; two-session specs per node kind | TODO: FOR UPDATE over aggregates or UNION; "short read" (stale) |
| P14-8 | Remaining lost objects: rules, comments, default and parameter ACLs, languages; sequence value after a clean stop; CREATE ROLE undone (§4, §8) | P14-4 | M | new `executor/sys_pg_{description,default_acl,parameter_acl,language}.go`, `sys_pg_rewrite.go`, `postmaster/role_ddl.go` | parity test extended | none |
| P14-9 | Images of uncommitted changes, views for the other sessions; plan cache; lock levels of ALTER TABLE (§8) | P14-20, P14-2 | L | `catalog/undo_journal.go`, `catalog.go`, `executor/ddl_catalog_undo.go`, `operators_ddl.go` | two-session script of the kinds covered; plan cache with two sessions; race gate | Up 3199 (with P15-11 for its CONTEXT) |
| P14-10 | OLD/NEW without a row; `RETURNING WITH` (§11) | – | S + S | `executor/plpgsql_runtime.go`, `grammar/pg_grammar.y`, `optimizer/returning_oldnew.go` | statements of §11; regress `returning`, `triggers` | TODO: OLD/NEW, RETURNING WITH |
| P14-11 | System columns (§11) | P16-6 | M | `optimizer/ctidcolumn.go`, `planner.go`, `pathindexonly.go`, scan operators | values against PostgreSQL in savepoints, combo ids, multixacts; plan gates | TODO: `xmax` |
| P14-12 | Column names exact, then aliases, CTEs, windows (§5.2, 5.3) | merge of M0149 | L | `catalog`, `optimizer/planner.go`, `parser/analyzer`, `executor/operators_ddl.go`, `copy.go`, `plpgsql_runtime.go` | all of regress; `n` and `"N"` in every statement kind | TODO: columns that differ in case |
| P14-13 | Dependencies through one engine; DROP FUNCTION, OPERATOR, COLUMN, TYPE (§7) | P15-2 for resolved calls | L | `executor/dependency.go` (from `drop_foreign.go`), `drop_type_dependents.go`, `operators_ddl.go` | one case per kind, RESTRICT and CASCADE; regress `dependency` | TODO: DROP FUNCTION and operators |
| P14-15 | Data-modifying WITH row by row, EXPLAIN as CTE (§12) | P14-1, P16-11 | M | `executor/operators_cte_dml.go`, `operators_storage.go`, `operators_merge.go`, `operators_explain.go` | upstream statements on local tables; regress `with` | Up 3838, 3847, 3856 (`cteorder`); reason `cte` of 1613, 4155 (`output` stays) |
| P14-16 | Types, functions, roles and the other names exact, types by schema (§5.4, 5.5) | P14-12, P15-2 | L | `catalog/catalog.go`, `routines.go`, `pubsub.go`, `executor` | all of regress | Up 1310, 1311 (`typeschema`) as far as they need the type's schema |
| P14-17 | Transition tables for statement triggers (§9) | P14-5 | M | `executor/operators_trigger.go`, `after_trigger.go`, `plpgsql_runtime.go` | regress `triggers` | none |
| P14-18 | The remaining registries (§8; done with P14-9) | P14-9 | XL | `catalog`, all users of the maps | two-session script, 23 of 23; isolation family | TODO: DDL seen before commit |
| P14-19 | View and expression deparser over the query tree (§14) | P15-2, P14-16 | L | `executor/viewdef_deparse.go`, `expr.go`, `internal/nodes` | round trips; regress `create_view`, `rules` | TODO: pg_get_viewdef |

P14-14 is merged into P16-11 (document 12); §13 is part of its specification. With it go reason `epq` of up 1557, 1600, 1621, 1630, the change of 713, 718, 728, 733 to `join`, and the TODO entry about the join in EXPLAIN. P14-7b, c come before it.

Order by value: P14-20, 1, 2, 3, 4 (lost, damaged or wrong data), 5, 6, 7 (triggers, privileges, locks that do not work), then 8, 10, 11, 12, 13, 15 (after P16-11), 9, then 16 to 19.
P14-18 and P14-19 can be left out without a known wrong answer in the upstream lists; P14-18 is the only one that I would plan as a milestone of its own, together with `attisdropped` (§3).
P14-1 is independent of the others. P14-20, 2, 3 and 4 share `operators_ddl.go` and are done in this order.
