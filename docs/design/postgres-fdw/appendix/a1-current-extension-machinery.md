# goopg extension infrastructure — state for embedding postgres_fdw

HEAD 63f27f2eb. Paths relative to <repo>. **[L]** = observed live on a
throwaway cluster (port 5534, PG 18.3 psql/pg_dump clients; since stopped). **[R]** = read from source only.

## 0. What the contrib module needs (postgres/contrib/postgres_fdw)
- control: default_version 1.2, module_pathname `$libdir/postgres_fdw`, relocatable = true, no `trusted`,
  no `requires`, `superuser` default true. comment `foreign-data wrapper for remote PostgreSQL servers`.
- scripts: 1.0 (handler, validator, FDW), 1.0--1.1 (get_connections(OUT server_name, OUT valid), disconnect(text),
  disconnect_all()), 1.1--1.2 (ALTER EXTENSION DROP FUNCTION + DROP + new get_connections). No 1.2 base script.
- Members at 1.2 (6 'e' rows: 5 pg_proc + 1 pg_foreign_data_wrapper):
  | function | proargs | ret | flags | prosrc |
  |---|---|---|---|---|
  | postgres_fdw_handler | () | fdw_handler 3115 | strict, parallel u | postgres_fdw_handler |
  | postgres_fdw_validator | (text[] 1009, oid 26) | void 2278 | strict, u | postgres_fdw_validator |
  | postgres_fdw_get_connections | IN check_conn bool DEFAULT false; OUT server_name text, user_name text, valid bool, used_in_xact bool, closed bool, remote_backend_pid int4 | SETOF record 2249 | strict, r, retset, prorows 1000 | postgres_fdw_get_connections_1_2 |
  | postgres_fdw_disconnect | (text) | bool | strict, r | same |
  | postgres_fdw_disconnect_all | () | bool | strict, r | same |
- `_PG_init` (option.c:577-599): DefineCustomStringVariable("postgres_fdw.application_name", USERSET, boot NULL,
  short_desc "Sets the application name to be used on the remote server.") then MarkGUCPrefixReserved("postgres_fdw").
- connection.c:230-231: RegisterXactCallback + RegisterSubXactCallback.
- PG does NOT require preloading: the library loads on first call. "Only available when named in postgresql.conf"
  is a goopg policy choice, not PG behaviour.

## 1. CREATE / ALTER / DROP EXTENSION
### Parser
- Grammar: grammar/goopg_ext.y:3408-3426 (`create_extension_stmt`, ext_opts SCHEMA|VERSION|CASCADE); options applied by
  internal/parser/support.go:3828-3848; AST internal/parser/ast.go:1898 `CreateExtensionStmt{Name,IfNotExists,Schema,Version,Cascade}`.
  Legacy twin internal/parser/ddl.go:934. Regenerate via the Makefile target near :205-217 (goyacc; conflict grep is load-bearing).
- Routing: internal/parser/dispatch.go:375 `routedCreatePairs` — "extension" under create and drop, **not under alter**.
- ALTER EXTENSION: only the legacy stub internal/parser/ddl.go:9479-9492 — skips to `;`, returns
  `CompatNoopStmt{Tag:"ALTER EXTENSION"}`. UPDATE, UPDATE TO, SET SCHEMA, ADD/DROP member all print
  `ALTER EXTENSION` and do nothing **[L]**; a nonexistent extension is not looked up either **[R]**.
- DROP EXTENSION: `drop_compat_kind` goopg_ext.y:3308 -> DropCompatStmt{ObjType:"extension"}.

### Executor
- Dispatch internal/executor/operators_ddl.go:378; `execCreateExtension` :463-521.
- Known set: `knownExtensions` :426-433 (amcheck 1.4, pg_prewarm 1.2, hstore 1.8, injection_points 1.0) — name->version map only;
  `availableExtensionComments` :439; `catalog.AvailableExtensionsFunc` set in init :447. plpgsql is added there by hand
  and installed by initdb (internal/initdb/pg_plpgsql_bootstrap.go:25; pg_depend rows from bootstrapPgDepend).
- Flow: already-installed check -> known? -> version/schema defaults -> Catalog.CreateExtension (internal/catalog/catalog.go:15752)
  -> `writeExtensionCatalogRow` (internal/executor/sys_pg_extension.go:77) -> `writeExtensionMemberProcs`
  (internal/executor/sys_pg_extension_members.go:114).
- **No script is executed.** Existing extensions are Go special cases by bare function name:
  bt_index_check (expr.go:12236-12241), verify_heapam (planner.go:7630), pg_prewarm / injection_points (expr.go:14715-14721),
  result types planner.go:18572-18580. The code contains no installed-check, so they work without CREATE EXTENSION **[R; ledger M0149-0079a says so for injection points]**.
- Member rows: `extensionCFunctions` (sys_pg_extension_members.go:38) has only pg_prewarm. Struct lacks:
  OUT/argmodes, proallargtypes, retset, prorows, volatility. Row builder :72 hard-codes NULL/false for them, owner 10, prolang 13.
- Nothing supports non-function members (FDW, type, table).

### Divergences from extension.c
| case | PG | goopg |
|---|---|---|
| unknown extension | 0A000 `extension "x" is not available` + HINT "The extension must first be installed on the system where PostgreSQL is running." (extension.c:668-674) | 58P01 `could not open extension control file: extension "x" is not available`, no hint **[L]** (operators_ddl.go:476-483) |
| SCHEMA nosuch | 3F000 schema does not exist | succeeds, extnamespace = 0 **[L]** |
| no SCHEMA | first search_path schema, else 3F000 "no schema has been selected to create in" (:1931/:1937) | always public **[L]** |
| VERSION '9.9' | 22023 `extension "%s" has no installation script nor update path for version "%s"` (:1857) | any string accepted **[R]** (:485-488) |
| name validity `a--b` | 22023 `invalid extension name: ...` (:369-403) | "not available" error **[L]** |
| non-superuser | 42501 `permission denied to create extension "x"` HINT "Must be superuser to create this extension." (:1217-1235) | allowed; non-superuser can CREATE and DROP **[L]** |
| extowner | GetUserId() | always 10 (sys_pg_extension.go:55, catalog.go extensionRowsLocked) |
| extrelocatable | control file | always false |
| requires / CASCADE | NOTICE `installing required extension`; 42704 `required extension "x" is not installed` (:2057, :2079) | parsed, ignored (postgres_fdw has no requires) |
| name case | case-sensitive | "PG_PREWARM" collides with pg_prewarm **[L]** |

### DROP EXTENSION (operators_ddl.go:25120-25141)
- Uses only `s.Names[0]`: `DROP EXTENSION pg_prewarm, amcheck` drops only the first, reports success **[L]**.
- `DROP EXTENSION IF EXISTS amcheck, pg_prewarm` with amcheck absent: drops nothing, and emits "does not exist" for both **[L]**
  (generic IF-EXISTS fallthrough :25003-25010 plus the case).
- No owner check, no dependency check (2BP01), no CASCADE. Member functions removed only from heap
  (`deleteExtensionMemberProcs` :159, matched by probin). DROP FUNCTION on a member is not refused
  (PG: 2BP01 `cannot drop function ... because extension ... requires it`).
- DROP SCHEMA ignores an extension inside it; the row is left with a dangling extnamespace **[L]**.
- DROP FOREIGN DATA WRAPPER RESTRICT with a dependent server succeeds, leaving srvfdw = 0 **[L]**; pg_dump then
  FAILS: `query returned 0 rows instead of one: SELECT fdwname FROM pg_foreign_data_wrapper w WHERE w.oid = '0'` **[L]**.
  Code :25205. Dropping a function used as the FDW handler is also accepted **[L]**.
- A user function `DROP FUNCTION postgres_fdw_handler()` used by an FDW: accepted **[L]**.

### pg_depend 'e'
- Heap: written (sys_pg_extension_members.go:138-150), no index entries for 2673/2674 (ledger M0149-0029e).
- **SQL view: missing.** `PGDependRowsForDBOid` (catalog.go:17624) = initdb rows + `pgDependRuntimeRowsForDBOid` (:17632), which
  synthesises sequences/attrdefs/opclass links etc. but no extension rows. Only plpgsql's 4 'e' rows show **[L]**.
  Nor are there FDW/server/foreign-table/user-mapping rows (0 rows with classid/refclassid 2328/1417 **[L]**).

### Durability, transactions, database scope
- Heap base/<db>/3079 + indexes 3080/3081. Reload `reloadUserExtensionsFromHeap` (internal/initdb/catalog_heap_reload.go:4431),
  called internal/initdb/open.go:3060. Survives restart, in default and user DBs **[L]**.
- ROLLBACK undoes CREATE and DROP: `captureObjects(&s.extensions)` and `&s.fdws` in internal/catalog/undo_journal.go:102-134 **[L for extensions]**.
- Registry key = database NAME + lower(name) (catalog.go:15784).
- `mirrorCatalogRelToPostgresDB` copies DefaultDBOid->PostgresDBOid; known template1 attribution wart (ledger 2026-09-22 rows).
- **New databases have no plpgsql row until restart**: CREATE DATABASE clones the heap image (initdb.go:604) but not the in-memory
  registry. pg_dump there prints 4x `warning: could not find referenced extension 13623` **[L]**; after restart the row appears **[L]**.

### Views and functions
- `pg_available_extensions` view works (catalog.go:11095). `pg_available_extension_versions` view exists, always empty (:11112).
- Function forms `pg_available_extensions()`, `pg_available_extension_versions()`, `pg_extension_update_paths()`:
  0A000 `table-valued function ... not supported` **[L]**.
- **psql `\dx` errors** (`column ae.default_version does not exist`) since describe.c:6193 joins the function **[L]**. `\dx+ x` lists 0 objects **[L]**.
- COMMENT ON EXTENSION: operators_ddl.go:27723. CREATE EXTENSION does not install the control-file comment in pg_description (PG does) **[R]**.

## 2. LANGUAGE C and set-returning functions
- **No Go registry of C symbols exists.** `execCreateFunction` (operators_ddl.go:19927) accepts any library/symbol with no validation **[L]**.
- Parser: `AS 'obj','sym'` accepted only for C (support.go fnAttrsCheck); the first item goes to Routine.Body and the symbol does not
  surface: prosrc shows `$libdir/nosuch`, probin NULL **[L]**. catalog.Routine (internal/catalog/routines.go) has no Probin/Symbol field.
  pg_proc view hard-codes probin NULL: internal/initdb/pg_proc_view.go:507. `MODULE_PATHNAME` is not substituted anywhere.
- Scalar call: `dispatchStoredRoutineByLanguage` (internal/executor/plpgsql_runtime.go:623), `case "c"`: bool->TRUE, int2->0, else NULL.
  **Danger**: an unregistered postgres_fdw_disconnect() would silently return true.
- SRF call of a C routine: falls into the SQL path and errors 42601 `invalid SQL body ... expected digit after '$'` **[L]**
  - FROM: internal/executor/operators_user_srf_scan.go:49 (`plpgsql` else SQL)
  - SELECT list: internal/executor/operators_project_set.go:284-290
- Built-in SRF machinery to reuse: `builtinSRFFuncs map[string]func(ctx,args)([]Row,error)` (operators_builtin_srf.go:27; NULL/strict handling :95),
  specs optimizer/planner_builtin_srf.go:18, columns catalog/builtin_srf_columns.go:42, FROM dispatch planner.go:7722,
  select list planner.go:6851, analyzer analyzer.go:2657/2675. It is global by bare name: would exist without CREATE EXTENSION.
- User-routine path: planner.go:7728-7800 resolves by bare name, takes the FIRST candidate, ignores schema and arity
  (schema discarded at parser/select.go:1481-1499), no default filling visible there; columns from `catalog.RoutineResultColumns` / `userRoutineColumnSchema`, which
  handle OUT params. Named args are mapped positionally (fine for the single `check_conn`).
- FDW hooks:
  - `resolveFDWHandlerFunc` (operators_ddl.go:3426) and `resolveFDWValidatorFunc` (:3443) call `rs.LookupByName(funcName)` on
    `im.Routines()` with no dbOid -> **default database only**. In a CREATE DATABASE'd db: 42883 `function postgres_fdw_handler() does not exist` **[L]**;
    in `postgres` it works **[L]**. Fix: pass NamespaceDBOid(o.ctx.CurrentDatabaseOid). Callers :25933, :25942, :26042, :26049.
  - `validateFDWOptions` (internal/executor/fdw_validator.go:65) runs only OID 2316 postgresql_fdw_validator; every other validator is ignored
    (`OPTIONS (bogus 'x')` accepted **[L]**). It has no ctx parameter; postgres_fdw's validator needs a superuser check.
  - `foreignTableWithoutHandler` (internal/optimizer/planner.go:5770, used :5220): handler 0 -> 55000. **Handler != 0 -> planned as local heap Seq Scan;
    INSERT stores rows locally** **[L]**. No FdwRoutine, no ForeignScan node anywhere.
- Reload: reloadUserRoutinesFromHeapForDBMode (catalog_heap_reload.go:2028) decodes goopg JSON from proargdefaults; PG-layout C rows
  (prolang 13, probin set) are **skipped** (:2052-2059). So members written like pg_prewarm have no Routine: absent from pg_proc view,
  `regproc`/`regprocedure`, GRANT EXECUTE, `\df`, schema-qualified calls **[L]**. `pgProcRowRoutine` (:2145) can decode real columns but
  ignores argmodes, OUT args, names and defaults, and rejects type OIDs it has no name for.

### Required for the five functions
1. `catalog.Routine`: add `Probin` (and use Body = symbol); render it in pg_proc_view.go:507 and buildPGProcRow (sys_pg_proc.go:255).
2. New executor registry, e.g. `map[library]Module{Init, Funcs map[symbol]CFunc{Scalar, SRF}}`.
3. Dispatch from plpgsql_runtime.go:629, operators_user_srf_scan.go:49, operators_project_set.go:284; unknown -> PG's 42883
   `could not find function "%s" in file "%s"` (dfmgr.c:132) or file-access error. NOTE existing regress cases rely on the stub defaults; keep the stub for
   libraries not registered in Go, or measure the regress suite first.
4. SRF result: those paths carry `[]Datum` rows; check composite expansion for the 6-column record (get_connections) — builtinSRFScan returns []Row directly.
5. Register member Routines in memory AND keep PG-layout heap rows; replace the reload skip by decoding (extend pgProcRowRoutine with d[20..23] modes/names/defaults).

## 3. Preload GUCs, LOAD, pg_get_loaded_modules
- shared_/session_/local_preload_libraries, dynamic_library_path, extension_control_path appear only in metadata tables
  (internal/utils/misc/pg_gucs_gen.go:101,133,194,315,321; pg_settings_meta_gen.go:94,126,185,303,309). **Not registered** in BuildDefaultRegistry.
  - SHOW -> 42704; SET -> 22023 "unrecognized configuration parameter"; ALTER SYSTEM -> 42704; absent from pg_settings **[L]**.
  - **`shared_preload_libraries = 'postgres_fdw'` in postgresql.conf stops startup**: `goopg start: ...: unknown parameter "shared_preload_libraries"` **[L]**
    (guc.go ApplyConfigEntries :688 -> internal/goopgmain/main.go:461).
- LOAD: token exists, no rule: 42601 `unsupported statement (got load)` (parser.go:1537) **[L]**.
- pg_get_loaded_modules(): pg_proc row only (pg_proc_seed_data.go:3328); FROM -> 0A000, SELECT -> 42883 **[L]**.
- No consumer / library loading code.
- PG reference: load_libraries miscinit.c:1851 (list syntax error = LOG 42601 and continue; local_* restricted to `$libdir/plugins/`),
  process_shared_preload_libraries :1903, process_session_preload_libraries :1917. Missing file: dfmgr.c:213 `could not access file "%s": %m` (58P01) —
  FATAL at postmaster start, connection failure for session_preload.
- Insertion points: register the five near internal/utils/misc/defaults.go:1112 (contexts per pg_gucs_gen.go, FlagListInput|FlagListQuote for the preload lists);
  shared preload in internal/goopgmain/main.go after the argGUC loop (~:491) but before the listener; session preload in
  internal/postmaster/server.go after startup-packet settings (~:1785).
  Boot values/flags to copy from guc_tables.c; internal/utils/misc/guc_registry_pg_parity_test.go checks contexts and names.

## 4. GUC framework
- `misc.Variable` / `Registry.MustRegister` (guc.go:175, :632); precedent for library variables: plpgsql.* in defaults.go:1112-1147,
  description in `customSettingShortDescs` (pg_settings.go:344), rendered with category "Customized Options" by goopgSettingMeta (:355). These show in pg_settings **[L]**.
- Registry is documented as NOT goroutine-safe (guc.go:571). Defining a GUC when a session first loads the module (PG's lazy path) would race;
  define at server start, or add a per-session definition overlay (`SessionRegistry.custom`).
- `TestRegistryNamesArePGOrGoopgNamespaced` (guc_registry_pg_parity_test.go:131) allows only goopg./plpgsql. in the DEFAULT registry: register postgres_fdw.* from the module Init, or widen the test.
- Placeholders: per-session, created by SET (session.go:265 prepareSet) and startup packet (:319 SetStartup); FlagCustom, string, USERSET.
  Not in pg_settings (correct: PG placeholders are GUC_NO_SHOW_ALL).
- **Dotted names in postgresql.conf / auto.conf are discarded**, not kept as placeholders: guc.go:695 (`continue`) and reload :769.
  `postgres_fdw.other = 'fromfile'` then SHOW -> 42704 **[L]**. If the variable is defined after ApplyConfigEntries, its file value is lost:
  retain the skipped entries in Registry and apply them on definition, or define before main.go:461 (needs a two-pass read, since the preload list is in the same file).
- MarkGUCPrefixReserved: absent (comments operators_ddl_parameter_acl.go:41-46, session.go:467). `SET plpgsql.nosuch='x'` succeeds **[L]**; PG: 42602
  `invalid configuration parameter name "plpgsql.nosuch"` DETAIL `"plpgsql" is a reserved prefix.` (guc.c:1143-1157). Existing placeholders:
  WARNING `invalid configuration parameter name "%s", removing it` DETAIL `"%s" is now a reserved prefix.` (guc.c:5305-5313).
  Insert the check at all five sites: session.go:267, session.go:321, config_array.go:61 (ALTER ROLE/DATABASE/FUNCTION SET), the custom-name branch in alter_system.go:66,
  operators_ddl_parameter_acl.go:57. Prefix comparison is case-sensitive strncmp.
- config_array.go uses a separate `builtinRegistry()` built from defaults, so runtime-registered variables are invisible there: validation of
  `ALTER ROLE ... SET postgres_fdw.application_name` would treat it as an unknown custom name.
- SHOW of a session/role-set placeholder works, and ALTER ROLE SET applies at login **[L]**.

## 5. pg_dump
- getExtensions needs pg_extension.extrelocatable/extconfig/extcondition; goopg's NULLs are fine. postgres_fdw has no config tables, so
  pg_extension_config_dump is not needed (goopg types it void, planner.go:18596, implementation not checked).
- Membership: pg_dump.c:5499 reads `pg_depend d, pg_extension e WHERE refclassid = pg_extension AND deptype='e' AND refobjid = e.oid`;
  checkExtensionMembership :1894 then suppresses the definition, leaving ACL deltas only.
- Today `CREATE EXTENSION IF NOT EXISTS pg_prewarm WITH SCHEMA public;` is dumped, and the function is not dumped only because it is absent from the
  pg_proc view **[L]**. Once functions + FDW are registered as objects, missing 'e' rows would make pg_dump emit CREATE FUNCTION / CREATE FOREIGN DATA WRAPPER as well.
- pg_init_privs: rows with privtype 'e' only when the script GRANTs/REVOKEs; postgres_fdw does neither -> no rows needed. (View source: catalog/pg_init_privs.go.)
- `--binary-upgrade` emits binary_upgrade_create_empty_extension(...) plus ALTER EXTENSION ... ADD (now a silent no-op); function implementation not checked.
- Servers and user mappings of the FDW are ordinary user objects and dump normally. pg_dump needs srvfdw to resolve (see FDW drop bug).

## 6. Suggested design
1. New package-level descriptor replacing knownExtensions + comments + extensionCFunctions:
   `BuiltinExtension{Name, DefaultVersion, Comment, Library, Relocatable, Superuser, Trusted, Requires, Versions, UpdatePaths, Members func(version)}`.
   Feed it to all three availability views/functions.
2. CREATE EXTENSION: validate name -> already installed -> available (policy gate here: library in the preload list) -> superuser -> version -> schema
   (search_path / 3F000) -> pg_extension row (owner, relocatable) -> members via the ordinary paths (Routine create; FDW block of execCompatNoop :26008) with
   a "current extension" on Context, so each records its 'e' row.
3. In-memory registry of membership `(dbOid, classid, objid) -> extOID`, included in captureRegistries (undo_journal.go:102; undo_journal_test.go:39 requires each state field to be captured or exempted),
   reloaded from pg_depend heap (reader precedent catalog_heap_reload.go:2238), rendered in pgDependRuntimeRowsForDBOid, consulted by DROP FUNCTION / DROP FDW (2BP01).
   Caution: that function returns early if SequenceParamsFunc == nil (:17633).
4. DROP EXTENSION: loop over Names, owner check, members, RESTRICT vs CASCADE (servers -> foreign tables, user mappings).
5. ALTER EXTENSION UPDATE [TO] / SET SCHEMA / ADD / DROP grammar rules + "extension" in routedCreatePairs["alter"].
6. Transaction callbacks do not exist. A pgfdw_xact_callback equivalent has at least these commit sites: executor/operators_tx.go:125 execCommit (and :263, :573 rollback / rollback-to),
   postmaster/txn_verb.go:~440 (simple-query path bypasses execCommit), conn_tx.go implicit transactions, twophase (PREPARE must be refused).
   Session end: server.go:2299 defer list (close remote connections).

## 7. Not checked
Behaviour of user C routines on a real PG standby beyond existing test internal/testport/extension_c_function_pg_proc_test.go; pg_upgrade path;
binary_upgrade_* implementations; regress impact of changing the C stub; whether DROP DATABASE/template copies of extension members are right.
