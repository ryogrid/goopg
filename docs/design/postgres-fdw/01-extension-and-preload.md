# 01 — Modules, preload GUCs and the extension surface

- Status: accepted
- Date: 2026-12-22

Oracle: `postgres/src/backend/commands/extension.c`,
`postgres/src/backend/utils/init/miscinit.c:1851` (`load_libraries`),
`postgres/src/backend/utils/fmgr/dfmgr.c`, `CONTRIB/postgres_fdw.control`,
`CONTRIB/postgres_fdw--*.sql`, `CONTRIB/option.c:577` (`_PG_init`).
Current state: [appendix a1](appendix/a1-current-extension-machinery.md).

## 1. Module registry

Leaf package `internal/extension` (imports only `internal/utils/misc`), so that
the optimizer, the executor and `cmd/goopg` can all use it:

```go
type Module struct {              // stands in for a shared library
    Name, Version string          // PG_MODULE_MAGIC_EXT
    Symbols       []string        // C functions; nil: calls are not dispatched
    GUCs          func() []*misc.Variable // _PG_init's DefineCustom*Variable
    GUCPrefix     string          // _PG_init's MarkGUCPrefixReserved
}
type Extension struct {           // stands in for control file + scripts
    Name, DefaultVersion, Comment, ModulePathname, Schema string
    Relocatable, Superuser, Trusted bool
    Requires, NoRelocate []string
    Scripts map[string]string     // "1.0", "1.0--1.1" → text ("": goopg provides the objects)
}
func RegisterSymbol(library, symbol string, impl any)       // use executor.RegisterCFunction
func Symbol(probin, prosrc string) any
```

The module descriptions are static; the implementations are registered by the
packages that hold them (`internal/contrib/postgresfdw`) from `init`. A listed
symbol without an implementation raises an error when called. The optimizer
finds a wrapper's routine with `fdw.Lookup(r.Probin, r.Symbol())` (package
`internal/fdw`), `r` being the `catalog.Routine` of the handler OID.

A module name is looked up by the *base name* of the configured path with an
optional `.so` suffix removed, so `postgres_fdw`, `$libdir/postgres_fdw` and
`/any/dummy/path/postgres_fdw.so` are all the same module: there is no file, so a
path is accepted but never needed (R3).

The four entries of the former `knownExtensions` moved into this registry.
`pg_prewarm` runs its real scripts too; `amcheck` and `injection_points` keep
their built-in Go implementations and have empty scripts. That of `hstore` creates
only the type with its input and output functions; the rest is built in.

### The `postgres_fdw` extension

| Property | Value (from `postgres_fdw.control` and the scripts) |
|---|---|
| default version / versions | `1.2` / `1.0`, `1.1`, `1.2` |
| comment | `foreign-data wrapper for remote PostgreSQL servers` |
| relocatable / superuser / trusted | true / true / false |
| members | from the upstream scripts |

It is always available, as on a PostgreSQL installation that has contrib: it is
listed in `pg_available_extensions`, and `CREATE EXTENSION postgres_fdw` works
with an untouched `postgresql.conf` (R3).

The FDW *framework* is core functionality, exactly as in PostgreSQL. It is not
an extension or a module, has no entry in any extension view, and nothing named `fdw`
can be created or preloaded (R2).

## 2. Preload GUCs and library loading

Register, with boot value, context and flags from `guc_tables.c`:
`shared_preload_libraries` (POSTMASTER), `session_preload_libraries` (SUSET),
`local_preload_libraries` (USERSET), `dynamic_library_path` (SUSET),
`extension_control_path` (SUSET). Today naming the first one in
`postgresql.conf` stops the server with "unknown parameter".

- List syntax follows `SplitDirectoriesString`; a syntax error is LOG 42601
  and the list is ignored, as in `load_libraries`.
- All of them are optional. PostgreSQL does not need `postgres_fdw` in any preload
  list; naming it there is allowed and only loads it earlier.
- At server start each `shared_preload_libraries` entry is resolved. An unknown
  library is fatal: `could not access file "x": No such file or directory`
  (58P01, `dfmgr.c`).
- `session_preload_libraries` / `local_preload_libraries` are processed at
  session start; an unknown library fails that connection. `local_` entries
  get the `$libdir/plugins/` prefix. `postgres_fdw` is not installed there upstream, so
  naming it in `local_preload_libraries` fails as it does on PostgreSQL. An entry
  with a slash outside that directory fails with `access to library "a/b" is not allowed`.
- `LOAD 'x'` gets a grammar rule and the same resolver.

**Loading is per session**, as a library is loaded into one backend: a session
has a set of loaded modules, initially those of `shared_preload_libraries` (plus
its session preloads). A module is added on first use: a call of one of its C
functions (which includes the handler on first access to a foreign table and the validator),
`CREATE FUNCTION ... LANGUAGE C` naming it (`fmgr_c_validator`, hence also `CREATE EXTENSION`), or `LOAD`.
Being loaded is visible only through `pg_get_loaded_modules()` and the custom GUC of §3.

`pg_get_loaded_modules()` lists loaded modules (`module_name`, `version`,
`file_name` = `postgres_fdw.so`), using `PG_MODULE_MAGIC_EXT` values.

## 3. Custom GUC

The `postgres_fdw` module defines `postgres_fdw.application_name`
(string, USERSET, no default, short description from `option.c`) and reserves the
prefix as `MarkGUCPrefixReserved("postgres_fdw")` does.

- `misc.Registry` has no lock and is read by all sessions, so no map entry may be
  added after start. The GUCs of all built-in modules exist in every registry from
  the start, set aside from the others (`misc/modules.go`). A session that has not loaded the module sees the name as PostgreSQL does before
  `_PG_init`: unset it is unrecognised, set it is an unchecked placeholder. Loading the module turns a placeholder's value into the
  variable's value and makes the prefix reserved for that session.
- Dotted names in `postgresql.conf` are dropped today
  (`internal/utils/misc/guc.go:695`). Module registration has to come before
  `ApplyConfigEntries`, so that `postgresql.conf`, then `postgresql.auto.conf`, then
  `-c` options (fatal today for a dotted name) apply in the usual order. The preload list is read from the merged
  result afterwards. Dotted names of no known module stay placeholders. So
  `postgres_fdw.application_name` in `postgresql.conf` works without a preload entry, as upstream.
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

Inside a transaction block goopg defers `DROP FUNCTION` to COMMIT. A script's
`DROP FUNCTION` runs at once instead, so that the 1.1→1.2 script leaves one
`get_connections`; the undo journal restores it on ROLLBACK.

The cascade of `DROP EXTENSION` and the refusal to drop a member use P1's
`performDeletions` (`executor/drop_foreign.go`). `DROP TYPE ... CASCADE` and the like,
which have their own code, do not look at the membership of what they drop along.

### `ALTER EXTENSION`

Grammar for `UPDATE [TO v]`, `SET SCHEMA`, and `ADD`/`DROP` of every member kind
of `gram.y`. The parser holds the member as the DROP statement that would name it.
Resolved are relations, types and domains, routines and aggregates, schemas, languages,
wrappers, servers, operators, operator classes and families, and text search
configurations and dictionaries. The remaining kinds (cast, transform, collation,
conversion, text search parser and template, access method, event trigger) raise 0A000.

`SET SCHEMA` raises 0A000 for a member whose own `ALTER ... SET SCHEMA` has no effect in
goopg: types, aggregates, operators, operator classes and families.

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

- module registered, symbol known → load the module into the session if needed and call it;
- symbol missing in a registered module → 42883 `could not find function "s" in
  file "<expanded path>/postgres_fdw.so"` (a dummy `pkglibdir` path);
- library not known to goopg at all → today's stub behaviour is kept, because
  regression cases depend on it. Narrowing the stub is out of scope.

Default arguments (`check_conn boolean DEFAULT false`) and OUT parameters work in the
select list and in FROM. The code is in `executor/cfunction.go`.

Symbols: `postgres_fdw_handler`, `postgres_fdw_validator`,
`postgres_fdw_get_connections`, `postgres_fdw_get_connections_1_2`,
`postgres_fdw_disconnect`, `postgres_fdw_disconnect_all`.
Calling the handler from SQL returns a value of pseudo-type `fdw_handler`,
which cannot be displayed (0A000 `cannot display a value of type fdw_handler`).

## 6. Acceptance

`\dx`, `\dx+ postgres_fdw`, `\df postgres_fdw*`, `\dew+`, the three extension
views, `pg_depend` rows and `pg_dump` of a database holding the extension equal the
oracle's output (OIDs normalised); state survives restart and ROLLBACK.

### `CREATE DATABASE ... TEMPLATE`

The new database gets the template's routines, operators, wrappers, servers, user mappings, foreign tables and extensions with their members, owners, privileges and comments
(`catalog/template_copy.go`, `postmaster/database_template_objects.go`). PostgreSQL copies the catalog files and so keeps the OIDs; goopg looks these objects up by OID without naming the database,
so the copies get new OIDs and references among them are mapped. Rows are written in two steps: foreign-data objects before the tables, since a foreign table's row names its server, and the rest
after them, since functions may use row types and views get a new OID.

Refused with 0A000: a function or operator over a user-defined type, and an extension with a member of a kind that is not copied. Types, casts, aggregates, operator classes and
collations of the template are not copied, as before. From the database `postgres` only the schemas are copied; `template1` and every other database work as templates.
