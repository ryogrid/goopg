# goopg foreign-data DDL and catalogs: current state (HEAD 63f27f2eb)

Method: goopg built from the working tree and compared statement by statement with a scratch PG 18.3 cluster.
Raw evidence: `(session scratch, not kept) fddl/` — `p1`..`p4`, `p3`, `st`, `otherdb` `.sql` plus `.5533` (goopg) and
`.5535` (PG) outputs, `p2.diff`, `regdiff/foreign_data.diff`. "Observed" = live probe; "read" = code reading only.

## 0. Verdict

FDW/server/mapping/foreign-table support is **dump-fidelity metadata only**. A foreign table is an ordinary heap
table carrying `catalog.Table.ForeignServerName`. The only "FDW" behaviour is one planner refusal for reads when the
wrapper has no handler. With a handler set, SELECT is a `Seq Scan` of the local heap (observed). DML always writes the
local heap, handler or not (observed: INSERT 0 1, pg_relation_size 8192).

## 1. FDW / SERVER / USER MAPPING

### Parser (hand-written, internal/parser/ddl.go; NOT in grammar/*.y)
All forms produce `CompatNoopStmt` (ast.go ~2420-2458) from skip-to-semicolon loops, so junk is accepted.

| Form | Where | Gap (observed unless noted) |
|---|---|---|
| CREATE SERVER | ddl.go:478-538 | IF NOT EXISTS not parsed: creates a server named `if`; wrong clause order and junk accepted |
| CREATE USER MAPPING | ddl.go:539-552, scan 762 | IF NOT EXISTS flag dropped; missing SERVER accepted |
| CREATE FDW | ddl.go:555-605 | duplicate HANDLER accepted, last wins (PG 42601 "conflicting or redundant options") |
| ALTER FDW | ddl.go:9494-9545 | empty ALTER accepted; OWNER TO and RENAME accepted and ignored |
| ALTER SERVER | ddl.go:9546-9579 | everything discarded: OPTIONS, VERSION, OWNER, RENAME; see below |
| ALTER USER MAPPING | none | falls to role DDL (postmaster/dispatch.go:2278, role_ddl.go:122): `role "mapping" does not exist` |
| DROP ... | ddl.go:6298-6340 | DROP USER MAPPING passes [user, server] as two names, so messages are wrong |
| OPTIONS lists | scanFDWOptionsList 845, scanAlterFDWOptionsList 886 | `(a)`, `(a 1)`, `()` accepted; no duplicate check |
| COMMENT ON SERVER / FDW / FOREIGN TABLE | goopg_ext.y:3141-3142; exec operators_ddl.go:27700-27722 | works |
| GRANT ON FOREIGN SERVER / FDW | parser.go:488-494; object_acl.go:150-280 | works, incl. grant option; `GRANT ON FOREIGN TABLE` wrongly accepted |

**ALTER SERVER is worse than a no-op.** It reuses ObjType "server", and execCompatNoop's `case "server"`
(operators_ddl.go:25969) is the CREATE arm. `ALTER SERVER nos ...` *creates* server `nos` with srvfdw = 0. That then makes
`pg_dump` of the whole database fail: `query returned 0 rows instead of one: SELECT fdwname FROM pg_foreign_data_wrapper w
WHERE w.oid = '0'` (observed). On an existing server it silently changes nothing.

### Executor
- CREATE/ALTER arms: `execCompatNoop` operators_ddl.go:25802; ALTER FDW 25903-25966; CREATE SERVER 25969-26007;
  CREATE FDW 26008-26067; CREATE USER MAPPING 26068-26095.
- DROP arms: `execDropCompat` 24068; server 25093; user mapping 25182; FDW 25205.
- Option merge: `applyFDWOptionChanges` 21970 (correct for ALTER). CREATE does not go through it, so
  `OPTIONS (a '1', a '2')` is accepted (PG 42710).

Missing checks (all observed):
- CREATE SERVER duplicate: silently updates; PG 42710 / 42710 NOTICE with IF NOT EXISTS.
- CREATE USER MAPPING: no server check (42704), role check (42704) or duplicate check (42710).
- Owner is never recorded: FDW.Owner / Server.Owner stay 0 and render as 10. ALTER ... OWNER does nothing.
- Permissions: no USAGE check on CREATE SERVER (PG 42501), no owner check on DROP FDW/SERVER or on user mappings.
  Only CREATE/ALTER FDW check superuser.
- **umoptions leak**: pg_user_mappings shows every mapping's options (user/password) to every role. As role u2, goopg returned
  `{user=x}` for u1's mapping where PG returned NULL. PGUserMappingsRowsForDBOid (catalog.go:21665) has no per-user masking.
- Dependencies: no pg_depend/pg_shdepend rows for any of the three (0 vs 12 / 8). RESTRICT drops succeed and orphan
  dependents. `DROP FDW ... CASCADE` drops servers only (25215-25245), not mappings or foreign tables. DROP ROLE and
  DROP FUNCTION of a handler/validator are not blocked; fdwhandler then renders as a bare OID.
- pg_describe_object returns NULL; pg_get_object_address / pg_identify_object do not exist.

### Handler / validator
- `resolveFDWHandlerFunc` operators_ddl.go:3426, `resolveFDWValidatorFunc` 3443: user routines only, plus built-in
  postgresql_fdw_validator (OID 2316, fdw_validator.go). OIDs are stored on the struct and in the heap row, and survive restart.
- `validateFDWOptions` (fdw_validator.go:65) returns nil unless the OID is 2316. **User-defined validators are never called**
  (PG called mine twice; goopg never). Ledger M0122-0015g item 1.
- `SELECT postgresql_fdw_validator(...)` → 42883 (pg_proc row exists, no evaluator).
- SQL and plpgsql functions returning fdw_handler are accepted (PG 42P13).

### Durability and scoping
- FDW, server, mapping rows: real heap rows + indexes via sys_pg_foreign.go; reload in
  initdb/catalog_heap_reload.go:4024-4210, called from initdb/open.go:2946. Restart round-trip OK (observed), both databases.
- Per-database: OK for all four catalogs (observed with same names in `dbb`). The ledger's 2026-10-12 M0122-0015e claim that
  non-default rows return in the default database did not reproduce for servers/mappings/tables.
- Rollback observed OK for: CREATE SERVER, DROP SERVER, DROP USER MAPPING, ALTER FDW OPTIONS, ALTER FOREIGN TABLE OPTIONS
  (table and column). Rollback of CREATE/DROP FDW and CREATE USER MAPPING was not probed.

## 2. Foreign tables

Parser: `parseCreateForeignTableTail` ddl.go:2393 = regular CREATE TABLE tail + optional SERVER + OPTIONS + skip.
ALTER FOREIGN TABLE: FOREIGN is discarded at ddl.go:9586-9588 and `AlterTableStmt` has no flag, so
no relkind check and tag `ALTER TABLE`. Table OPTIONS action ddl.go:9854, column OPTIONS 10045.
IMPORT FOREIGN SCHEMA: no grammar at all (42601 `unsupported statement`).

### CREATE FOREIGN TABLE (observed)
| Case | goopg | PG |
|---|---|---|
| tag | CREATE TABLE | CREATE FOREIGN TABLE |
| no SERVER | plain table created | 42601 |
| PARTITION OF ... SERVER | **plain heap `r` partition, server and options silently lost** | foreign partition |
| PARTITION BY, trailing WITH | accepted | 42601 |
| PRIMARY KEY / UNIQUE / FK / EXCLUDE | accepted | 0A000 "... constraints are not supported on foreign tables" |
| duplicate options | accepted | 42710 |
| INHERITS, LIKE, CHECK, DEFAULT, generated, COLLATE | work | work |
| LIKE copying attfdwoptions | copied, even onto plain tables | not copied |
| relkind / relam / relfilenode | f / 0 / 0 | same (reltoastrelid is non-zero in goopg, 0 in PG) |

The partition loss: execCreateTable dispatches at operators_ddl.go:4067 to `execCreatePartitionChild` (7308) before the
SERVER handling at 5689-5713 and 5770-5773, which it never repeats. ATTACH PARTITION of an existing foreign table keeps `f`.

### ALTER FOREIGN TABLE
Works: OPTIONS, ALTER COLUMN OPTIONS, add/drop/alter/rename column, rename, set schema, inherit, constraints CHECK.
Gaps (observed):
- **ALTER ... OPTIONS on the table is lost on restart**: `{t=2}` before, `{t=1}` after. operators_ddl.go:13478-13501 mutates memory
  only; its comment says no re-sync is needed, which stopped being true when the heap row became the reload source. Fix: call
  the same delete + syncTableToCatalogHeap as the column arm at 13462-13474.
- `ADD COLUMN ... OPTIONS (...)` drops the options (execAlterTableAddColumn 14248).
- **attfdwoptions array literal is not quoted**: pg18_user_catalog_rows.go:1084 joins with ",". `j 'x,y'` stores `{k=2,j=x,y}`, and
  pg_dump emits `j 'x', y NULL`. Use formatTextArray / optionsDatum as pg_foreign_table does.
- OPTIONS combined with another action after a comma is a syntax error.
- PK/UNIQUE/ADD COLUMN PRIMARY KEY accepted; SET TABLESPACE, REPLICA IDENTITY, ENABLE RLS accepted; ALTER TYPE USING accepted;
  `ALTER FOREIGN TABLE plain ADD COLUMN` accepted (PG 42809).

### DROP
DROP FOREIGN TABLE of a plain table drops it (PG 42809); DROP TABLE of a foreign table drops it (PG 42809 + hint); missing table
gives 42P01 (PG 42704). Arm at operators_ddl.go:24073. dropTableByRef handles rows (stampForeignTableRows 21604).

### psql / information_schema / pg_dump
- \dew \des \deu \det work. Direct `SELECT ... FROM pg_user_mapping` → 42P01 (the relation is in pg_class but not queryable).
- **All of information_schema is unqueryable** on a fresh cluster (`tables` and `foreign_tables` both 42P01). Not FDW-specific.
- `\d` fails with `column a.depth does not exist` on any table that has a trigger. Not FDW-specific.
- pg_dump: schema dump of foreign tables is right except the attfdwoptions quoting bug and foreign partitions dumped as plain
  tables. `--include-foreign-data` reaches the right "has no handler" error.
- **All comments are lost on restart** (pg_description empty afterwards, plain tables too). Not FDW-specific.

## 3. Access to a foreign table whose wrapper has no handler (observed)

PG raises 55000 `foreign-data wrapper "w1" has no handler` for every row marked H.

| Statement | goopg | PG |
|---|---|---|
| SELECT / EXPLAIN | same error, plus a LINE caret PG does not print | H |
| SELECT on inheritance or partition parent | **silently reads the child's local heap** | H |
| CREATE VIEW over it | error at CREATE | succeeds; H at SELECT |
| CTAS / CREATE MATVIEW | nested error, wrong SQLSTATE (42601 / 58000) | H |
| INSERT / UPDATE / DELETE | **runs on local heap** | H |
| MERGE | runs | 0A000 cannot execute MERGE on relation |
| TRUNCATE, ANALYZE | succeeds | H |
| COPY FROM | loads local heap | H |
| COPY TO | succeeds, empty | 42809 cannot copy from foreign table |
| VACUUM | silent | WARNING skipping |
| LOCK TABLE | succeeds | 42809 cannot lock relation |
| CREATE INDEX | creates | 42809 cannot create index on relation |
| UNIQUE/PK on parent with foreign partition | creates | 42809 cannot create unique index on partitioned table |
| REINDEX | succeeds | 42809 not a table or materialized view |
| constraint trigger, rule, policy, FK to it, publication | created | 42809 / 22023 |
| TABLESAMPLE | "no handler" | 0A000 |

CREATE PUBLICATION FOR TABLE accepts a foreign table although catalog/publishable.go:22 excludes foreign tables.

## 4. In-memory representation
- `ForeignDataWrapper` catalog.go:20456, `ForeignServer` 21388, `UserMapping` 23785, `Table.ForeignServerName/ForeignOptions` 857-864,
  `Column.FDWOptions` 551-560. Maps at 3671 / 3693 / 3700, keyed "<nsDbOid>:<name>" (use catalog.NamespaceDBOid).
- Options are `[]string` "name=value". A bare name and an empty value are not distinguishable from "name".
- **Links are by NAME**, not OID (server→FDW, mapping→server+role, table→server). RENAME of a server, wrapper or role must therefore
  rewrite every referrer, or the links must move to OIDs first.
- Accessors: LookupForeignServer 21420, LookupForeignServerByOID 21430, ListForeignServers 21506, LookupForeignDataWrapper 20598,
  ...ByOID 20560, LookupUserMapping 23844. No GetUserMapping-style fallback to PUBLIC exists.
- `pg_options_to_table`: executor/operators_pg_options_to_table.go, works (matches PG).
- `has_foreign_data_wrapper_privilege` / `has_server_privilege`: pg_proc rows only → 42883. Add arms at executor/expr.go:12252-12267,
  optimizer/planner.go:18204-18206 and has_privilege_objects.go:472-474; model on evalHasTypePrivilege (has_privilege_objects.go:432).

## 5. Regression status
- Runner: `scripts/pg-regress-runner.sh foreign_data` (`--port`, `--out-dir` for a private server). Go suite:
  internal/testport/regress_suite_test.go:47, must-pass set read from postgres-oracle-target-inventory.csv (line 73 for this case).
- foreign_data: FAIL. Measured now 713 of 2092 expected lines not reproduced (2374 diff lines); inventory still says 757.
- Largest causes: has_*_privilege missing (14 errors), ALTER USER MAPPING → role (17 `role "?" does not exist`, which also
  includes other roles), ownership/USAGE checks absent (~35 expected 42501), no dependency tracking, IMPORT FOREIGN SCHEMA,
  constraint/index refusals, foreign partitions.
- postgres_fdw's own suite is not wired; CREATE EXTENSION postgres_fdw fails, no control file (PG scratch install has none either).

## 6. Insertion points for the framework
1. Planner refusal: optimizer/planner.go:5220 with foreignTableWithoutHandler 5769 (fails open when the server or wrapper is unknown).
   This is where a ForeignScan leaf should replace SeqScan.
2. SeqScan construction sites that bypass 5220 for children: planner.go:5394, 5463 (partitions), 5519, 5534 (inheritance), 5559 (plain).
   Each needs the foreign check, or children keep reading local heaps.
3. DML: planInsert 15489, planUpdate 16382, planDelete 16587, planMerge 16763.
4. Executor node dispatch: executor/executor.go:351 (SeqScan), 395 Insert, 460 Update, 466 Delete.
5. Utilities: execTruncate operators_ddl.go:19126, execLockTable 31250, execCreateIndex 9865, expandAnalyzeTargets
   operators_analyze.go:267, expandVacuumTargets operators_vacuum.go:442, planCopy optimizer/copy.go:31.
6. Handler: map HandlerOID → Go FdwRoutine. Nothing maps a handler OID to code today.
7. DDL: replace the CompatNoopStmt arms by real statements; the parser dispatch tables are parser/dispatch.go:382-405.
