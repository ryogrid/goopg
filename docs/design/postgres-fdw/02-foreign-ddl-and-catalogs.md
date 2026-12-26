# 02 — Foreign-data DDL, catalogs, privileges

- Status: accepted
- Date: 2026-12-22

Oracle: `postgres/src/backend/commands/foreigncmds.c`,
`postgres/src/backend/foreign/foreign.c`, `tablecmds.c`, `gram.y`,
`postgres/src/test/regress/{sql,expected}/foreign_data.*`.
Current state: [appendix a2](appendix/a2-current-foreign-ddl.md).

## 1. Grammar

The skip-to-semicolon parsers in `internal/parser/ddl.go:478-605` are replaced
by grammar rules in `grammar/*.y` (worktree root; `make gen-parser`) that follow `gram.y`, producing real
statement nodes instead of `CompatNoopStmt`:

`CreateFdwStmt`, `AlterFdwStmt`, `CreateForeignServerStmt`,
`AlterForeignServerStmt`, `CreateUserMappingStmt`, `AlterUserMappingStmt`,
`DropUserMappingStmt`, `ImportForeignSchemaStmt` (`internal/parser/foreign.go`).
`CREATE FOREIGN TABLE` stays a `CreateTableStmt` with `ForeignServer` set, since
it shares every column and constraint rule with `CREATE TABLE`, including
`PARTITION OF`. `RENAME TO` and `OWNER TO` are fields of the two `Alter`
statements, as goopg has no generic `RenameStmt` / `AlterOwnerStmt`.
`AlterTableStmt` gains `Foreign`, so `ALTER FOREIGN TABLE` can be checked and tagged.
Options are a list of `{action, name, value}`; "no value" and "empty value" stay
distinguishable.

## 2. Semantics to port (function → behaviour)

| `foreigncmds.c` | Behaviour missing today |
|---|---|
| `transformGenericOptions` | duplicate on CREATE (42710), SET/DROP of a missing option (42704), then **call the validator** |
| `CreateForeignDataWrapper`, `AlterForeignDataWrapper` | handler must return `fdw_handler`; duplicate HANDLER/VALIDATOR; warnings on change of either; owner |
| `CreateForeignServer` | exists → 42710 / NOTICE with IF NOT EXISTS; USAGE on the wrapper |
| `AlterForeignServer` | currently a harmful no-op: VERSION, OPTIONS; missing server is 42704 |
| `CreateUserMapping`, `AlterUserMapping`, `RemoveUserMapping` | server and role must exist, duplicates, `user_mapping_ddl_aclcheck` |
| `CreateForeignTable` | server required, USAGE on the server, option validation |
| `ImportForeignSchema` | see 08 |
| owner changes, `RenameObject` | `ALTER SERVER/FDW ... OWNER TO / RENAME TO` |

**Validator dispatch.** `callFDWValidator(ctx, validatorOID, options, catalogOID)`
calls the function identified by `fdwvalidator`: the built-in 2316, a Go C
symbol (01 §5), or a user SQL/plpgsql function. `lookupFDWHandler` and
`lookupFDWValidator` search the current database, along the search path.

## 3. Links between objects

Servers, mappings and foreign tables refer to each other by *name*. Renames go
through one catalog method that rewrites all referrers under the catalog lock,
in one undo-journal entry, and re-syncs their heap rows. A full move to
OIDs is not needed for this project.

The functions of `foreign.c` for wrappers are in
`internal/optimizer/foreign_get.go`, because the planner and the executor both
need them and their error is a `PlanError`: `GetForeignDataWrapper`,
`GetForeignServerByID`, `GetUserMapping(user, server)` **with the PUBLIC
fallback** and its error (42704 `user mapping not found for user "u", server
"s"`), `GetForeignTable`, `GetForeignColumnOptions`. Options are name/value
pairs, copied from the catalog. Registry entries (`internal/catalog/foreign.go`) are
immutable: a change stores a new entry, so what a lookup returned is a snapshot.
A mapping refers to its user by role OID (0 for PUBLIC), so a role can be renamed.

## 4. Dependencies

`pg_depend`/`pg_shdepend` rows and RESTRICT/CASCADE for: wrapper → handler and
validator functions (n), server → wrapper (n), mapping → server (n), foreign table →
server (n), owners (o), ACL grantees (a), extension membership (01 §4). DROP reports the PostgreSQL message set
(2BP01 with DETAIL lines and `NOTICE: drop cascades to ...`).

The `pg_depend` and `pg_shdepend` views are rendered from the registries
(`internal/catalog/foreign_depend.go`), as for every other kind of object, and not
written to their heaps. `internal/executor/drop_foreign.go` ports the search, the
report and the deletion order of `dependency.c` for these objects and for what
depends on a foreign table (views, inheritance children, functions); DROP OWNED BY
uses it too.

## 5. Privileges and visibility

- `has_foreign_data_wrapper_privilege`, `has_server_privilege` (all signatures).
- `pg_user_mappings` must mask `umoptions` as in `system_views.sql`: shown only
  to the mapped user (if also a member of the server owner's role, or with USAGE on the server), to members of the
  server owner's role (`pg_has_role(srvowner,'USAGE')`) for a PUBLIC mapping, or to a superuser; the view text is copied, not paraphrased. **Today every role sees every password**; this is fixed first and
  covered by its own test. Direct reads of `pg_user_mapping` are superuser only.
- `pg_foreign_*` information_schema views as far as `information_schema`
  queries work at all (a1/a2 report they currently fail for unrelated reasons;
  fixing the general failure is not part of this project).

## 6. Foreign tables never touch local storage

Every site in a2 §3 gets the PostgreSQL behaviour. Either the FDW routine is
used (05, 06, 08) or the error is raised:

| Statement | Result |
|---|---|
| any access, wrapper without handler | 55000 `foreign-data wrapper "w" has no handler` |
| MERGE target, or a child of it that ON does not exclude | 0A000 `cannot execute MERGE on relation "ft"` + DETAIL |
| COPY TO | 42809 `cannot copy from foreign table "ft"` + HINT |
| LOCK, CREATE INDEX, REINDEX, CLUSTER | 42809 with the per-command text |
| VACUUM | WARNING `skipping "ft" --- cannot vacuum non-tables or special system tables` |
| PRIMARY KEY, UNIQUE, FOREIGN KEY, EXCLUDE | 0A000 `... constraints are not supported on foreign tables` |
| unique index on a parent with a foreign partition | 42809 + DETAIL |
| TABLESAMPLE | 0A000 |
| foreign partition under a parent that has a unique index | 42809 `cannot create foreign partition of partitioned table` |
| FOREIGN KEY referencing a foreign table | 42809 `referenced relation "ft" is not a table` |
| constraint trigger, transition tables | 42809 + DETAIL |
| COPY ... FREEZE | 0A000 `cannot perform COPY FREEZE on a foreign table` |
| `restrict_nonsystem_relation_kind` contains `foreign-table` | 55000 `access to non-system foreign table is restricted` |
| `CREATE PUBLICATION FOR TABLE ft` | 22023 |
| DROP TABLE on a foreign table and the reverse | 42809 + HINT |

A single helper, `requireForeignRoutine(table)`, is called from the planner and
utility sites. Scans are also built outside `planScanRangeVar`: the MIN/MAX rewrite
(`planner.go:13433`, `:13921`, `:13969`, `:14010`) must decline foreign tables.
As a backstop the executor refuses relkind `f` when a heap scan is opened and when a
heap tuple is inserted, so a missed site is an error and not a silent local access.
`CREATE VIEW` over a foreign table whose wrapper has no handler must succeed; view
validation uses the schema-only planning mode of 05 §1. No heap or toast file is created for a foreign table. An unknown
server or wrapper must fail closed (today the check fails open).

## 7. Catalog bugs fixed on the way

`CREATE FOREIGN TABLE ... PARTITION OF` keeps server and options; `ALTER
FOREIGN TABLE ... OPTIONS` is durable; `ADD COLUMN ... OPTIONS` is kept;
`attfdwoptions` is written with proper array quoting; `LIKE` does not copy column options;
command tags say `FOREIGN TABLE`.

## 8. Acceptance

`foreign_data` regression case: the number of non-reproduced expected lines (713 at the
start) falls substantially and every remaining difference is explained in the
ledger. DDL round-trips through restart, ROLLBACK and `pg_dump`.
