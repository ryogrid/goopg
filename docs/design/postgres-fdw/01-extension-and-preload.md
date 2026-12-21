# 01 — Modules, preload GUCs and the extension surface

- Status: accepted
- Date: 2026-12-22

Oracle: `postgres/src/backend/commands/extension.c`,
`postgres/src/backend/utils/init/miscinit.c:1851` (`load_libraries`),
`postgres/src/backend/utils/fmgr/dfmgr.c`, `CONTRIB/postgres_fdw.control`,
`CONTRIB/postgres_fdw--*.sql`, `CONTRIB/option.c:577` (`_PG_init`).
Current state: [appendix a1](appendix/a1-current-extension-machinery.md).

## 1. Module registry

New package `internal/extension` (imports only `catalog`-level packages so
that both `executor` and `cmd/goopg` can use it):

```go
type Module struct {              // stands in for a shared library
    Name       string             // "postgres_fdw"
    Init       func(*misc.Registry) error   // _PG_init
    Functions  map[string]any     // C symbol → executor.CFunction
}
type Extension struct {           // stands in for control file + scripts
    Name, DefaultVersion, Comment, Library string
    Relocatable, Superuser, Trusted bool
    Requires  []string
    Versions  []string            // installable versions
    Updates   []UpdatePath        // {From, To, Script}
    Install   map[string]string   // version → script text (nil: legacy Go members)
    Gated     bool                // available only when Library is configured
}
```

A module name is looked up by the *base name* of the configured path with an
optional `.so` suffix removed, so `postgres_fdw`, `$libdir/postgres_fdw` and
`/any/dummy/path/postgres_fdw.so` are all the same module (R3).

The four existing entries of `knownExtensions`
(`internal/executor/operators_ddl.go:426`) move into this registry with
`Gated: false`; their behaviour does not change.

### Two gated extensions

| | `postgres_fdw` | `fdw` |
|---|---|---|
| default version | `1.2` | `1.0` |
| versions | `1.0`, `1.1`, `1.2` | `1.0` |
| comment | `foreign-data wrapper for remote PostgreSQL servers` | `foreign-data wrapper framework (built in)` |
| relocatable / superuser / trusted | true / true / false | true / true / false |
| members | from the upstream scripts | none |

`fdw` has no PostgreSQL counterpart; it exists only because R2 asks for it.
`postgres_fdw` does **not** require it: `CREATE EXTENSION postgres_fdw` alone
must work as it does upstream (R7). `fdw` is also a registered module, with an
empty `Init` and no symbols, so `shared_preload_libraries = 'fdw, postgres_fdw'` is
valid. Each extension is gated by its own name.

## 2. Preload GUCs and the availability gate

Register, with boot value, context and flags from `guc_tables.c`:
`shared_preload_libraries` (POSTMASTER), `session_preload_libraries` (SUSET),
`local_preload_libraries` (USERSET), `dynamic_library_path` (SUSET),
`extension_control_path` (SUSET). Today naming the first one in
`postgresql.conf` stops the server with "unknown parameter".

- List syntax follows `SplitDirectoriesString`; a syntax error is LOG 42601
  and the list is ignored, as in `load_libraries`.
- At server start each `shared_preload_libraries` entry is resolved. An unknown
  library is fatal: `could not access file "x": No such file or directory`
  (58P01, `dfmgr.c`).
- `session_preload_libraries` / `local_preload_libraries` are processed at
  session start; an unknown library fails that connection. `local_` entries
  get the `$libdir/plugins/` prefix, which the base-name rule ignores; an entry
  with a slash outside that directory fails with `access to library "a/b" is not allowed`.
- `LOAD 'x'` gets a grammar rule and the same resolver.

**Gate.** The *configured set* is the union of the three lists as given by the
configuration files or the command line (not per-role or per-session settings,
which would make a catalog object work in one session and not in the next).
It is computed at start and recomputed on reload for the two reloadable lists.
A gated extension outside the set behaves exactly as if its files were not
installed:

- absent from `pg_available_extensions` and `pg_available_extension_versions`;
- `CREATE EXTENSION postgres_fdw` → 0A000 `extension "postgres_fdw" is not
  available`, HINT `The
  extension must first be installed on the system where PostgreSQL is running.`
- if it was created earlier and the line was then removed, the catalog rows
  stay and any call into the library raises 58P01 `could not access file
  "postgres_fdw": No such file or directory` (`load_external_function` strips
  `$libdir/`, `dfmgr.c:111`; `LOAD '$libdir/x'` keeps it).

So with the default configuration nothing new is visible and vanilla
compatibility is unchanged.

`pg_get_loaded_modules()` lists loaded modules (`module_name`, `version`,
`file_name` = `postgres_fdw.so`), using `PG_MODULE_MAGIC_EXT` values.

## 3. Custom GUC

`Module.Init` for `postgres_fdw` defines `postgres_fdw.application_name`
(string, USERSET, no default, short description from `option.c`) and calls
`MarkGUCPrefixReserved("postgres_fdw")`.

- `misc.Registry` has no lock, and a reload already runs while sessions read it,
  so no map entry may be added after start. The GUCs of *all* built-in modules are
  therefore registered at server start and carry a `Hidden` flag (atomic) until
  their module is configured; while hidden they behave as unknown names. The
  prefix is reserved under the same condition. Reload only flips the flag.
- Dotted names in `postgresql.conf` are dropped today
  (`internal/utils/misc/guc.go:695`). Module registration has to come before
  `ApplyConfigEntries`, so that `postgresql.conf`, then `postgresql.auto.conf`, then
  `-c` options (fatal today for a dotted name) apply in the usual order. The preload list is read from the merged
  result afterwards. Dotted names of no known module stay placeholders.
- `MarkGUCPrefixReserved`: new `Registry.ReservePrefix`. Unknown names under
  the prefix raise 42602 `invalid configuration parameter name "..."` with
  DETAIL `"postgres_fdw" is a reserved prefix.` (`guc.c:1143`) at the five sites
  listed in a1 §4; existing placeholders are removed with the WARNING of
  `guc.c:5305`. `config_array.go` builds its own registry from defaults and
  must consult the live one.

## 4. `CREATE EXTENSION` executes the real scripts

The upstream scripts are embedded verbatim (`go:embed`, with the PostgreSQL
licence header kept) and executed through the ordinary statement path, as
`execute_extension_script` does. This gives the same catalog contents as
upstream without a hand-written member table, and makes `VERSION '1.0'` plus
`ALTER EXTENSION ... UPDATE` work for free.

Order of checks follows `CreateExtension` → `CreateExtensionInternal`: name
validity, already exists (42710 or NOTICE), availability, version/update path
(22023), schema (named schema 3F000; otherwise first schema of `search_path`, else
3F000), `requires` / `CASCADE`, and last, in `execute_extension_script`, superuser (42501 with HINT).

Script execution: strip `\echo ... \quit`, replace `MODULE_PATHNAME` by the
control value `$libdir/postgres_fdw`, set `search_path` to the target schema
(plus `pg_temp`), `client_min_messages` at least WARNING, run as the current user, and set
`Context.CurrentExtension` so that every created object records a `pg_depend`
row with deptype `e` (`recordDependencyOnCurrentExtension`).

`findUpdateExtensionScript`'s shortest-path search is ported so that `1.0 → 1.2`
goes through `1.0--1.1` and `1.1--1.2`, and `CREATE EXTENSION` for 1.2 starts
from the `1.0` base script exactly as upstream (there is no 1.2 base script).

### Membership

New catalog registry `(dbOid, classid, objid) → extension OID`:
captured by the undo journal, persisted as `pg_depend` rows, reloaded at start,
rendered by `pgDependRuntimeRowsForDBOid` (missing there today, so `pg_dump`
would dump members twice), and consulted by:

- `DROP FUNCTION` / `DROP FOREIGN DATA WRAPPER` on a member: 2BP01 `cannot drop
  function f because extension e requires it`, HINT to drop the extension;
- `DROP EXTENSION a, b`: every name, owner check, RESTRICT/CASCADE over
  dependents (servers → user mappings, foreign tables), members removed;
- `ALTER EXTENSION x ADD/DROP member` (used by the 1.1→1.2 script).

Inside a transaction block goopg defers `DROP FUNCTION` to COMMIT, so after the
1.1→1.2 script both `get_connections` signatures would be visible until then.
Lookups must exclude pending drops of the own transaction.
`pgDependRuntimeRowsForDBOid` returns early when `SequenceParamsFunc` is nil; the
new rows are produced before that check.

### `ALTER EXTENSION`

Real grammar for `UPDATE [TO v]`, `SET SCHEMA`, and `ADD`/`DROP` of every member kind
of `gram.y` that goopg can resolve to an object address. Upstream's regression file needs
FUNCTION, OPERATOR, AGGREGATE, OPERATOR CLASS, OPERATOR FAMILY and TEXT SEARCH CONFIGURATION. A kind that
cannot be resolved raises 0A000 instead of the present silent no-op.

### Catalog functions

`pg_available_extensions()`, `pg_available_extension_versions()` and
`pg_extension_update_paths(name)` become callable (psql `\dx` needs the first).
`extowner` is the creating role and `extrelocatable` comes from the registry.

## 5. LANGUAGE C functions backed by Go

`catalog.Routine` gains `Probin` and `Symbol`; both are written to and reloaded
from `pg_proc` (the reload skips PG-layout C rows today).

```go
type CFunction struct {
    Scalar func(ctx *Context, args []Datum) (Datum, error)
    SRF    func(ctx *Context, args []Datum) ([]Row, error)
}
```

Resolution at call time: library base name → module → symbol. Outcomes:

- module registered and configured, symbol known → call it;
- registered but not configured → 58P01 as in §2;
- symbol missing in a registered module → 42883 `could not find function "s" in
  file "<expanded path>/postgres_fdw.so"` (a dummy `pkglibdir` path);
- library not known to goopg at all → today's stub behaviour is kept, because
  regression cases depend on it. Narrowing the stub is out of scope.

Dispatch sites: `dispatchStoredRoutineByLanguage`
(`plpgsql_runtime.go:623`), `operators_user_srf_scan.go:49`,
`operators_project_set.go:284`. Default arguments (`check_conn boolean DEFAULT
false`) and OUT parameters must work through both call forms; scalar calls do
not fill defaults today.

Symbols: `postgres_fdw_handler`, `postgres_fdw_validator`,
`postgres_fdw_get_connections`, `postgres_fdw_get_connections_1_2`,
`postgres_fdw_disconnect`, `postgres_fdw_disconnect_all`.
Calling the handler from SQL returns a value of pseudo-type `fdw_handler`,
which cannot be displayed (0A000 `cannot display a value of type fdw_handler`).

## 6. Acceptance

`\dx`, `\dx+ postgres_fdw`, `\df postgres_fdw*`, `\dew+`, the three extension
views, `pg_depend` rows and `pg_dump` of a database holding the extension equal the
oracle's output (OIDs normalised); state survives restart and ROLLBACK.

`CREATE DATABASE ... TEMPLATE` copies tables, sequences and views in memory but not
routines, wrappers, servers or extensions (`database_ddl.go:816`). Cloning those is its own task (P13),
not part of this acceptance.
