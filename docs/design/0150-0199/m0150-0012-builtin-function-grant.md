# GRANT and REVOKE on a built-in function or aggregate (M0150-0012)

Status: done 2026-12-30 for built-in functions and aggregates, languages
(M0150-0012a) and tablespaces (M0150-0012b).

## Problem

`GRANT EXECUTE ON FUNCTION lower(text) TO r1` reported `GRANT` and stored
nothing: `pg_proc.proacl` stayed NULL. goopg only kept the ACL of the 66
built-in functions whose EXECUTE `system_functions.sql` revokes from PUBLIC
(`catalog.BuiltinProcHasInitACL`). Every other built-in function or aggregate
was dropped from the target list by `aclTargets`.

## PostgreSQL

`ExecGrant_Function` (`aclchk.c`) starts from `acldefault(OBJECT_FUNCTION,
proowner)` when `proacl` is NULL. That default gives EXECUTE to PUBLIC and to
the owner. It then merges the change and writes the row with
`CatalogTupleUpdate`. So the first GRANT on `lower(text)` gives
`{=X/postgres,postgres=X/postgres,r1=X/postgres}`, and
`REVOKE ... FROM PUBLIC` gives `{postgres=X/postgres}`.

## goopg

- `aclTargets` (`internal/executor/object_acl.go`) returns a target for every
  built-in function or aggregate. `builtinACLTarget` sets `worldPrivs` to `X`
  when initdb left `proacl` NULL, so `aclDefault` is acldefault.
- `SyncObjectACL` (`acl_sync.go`) writes `proacl` of any built-in `pg_proc`
  heap row (`writeBuiltinProcACL`), not only the init-ACL rows.
- `reloadACLColumn` (`internal/initdb/acl_reload.go`) reads every non-NULL
  built-in `proacl` back into the per-database store at startup.
- The virtual `pg_proc` (`internal/initdb/pg_proc_view.go`) overlays the
  store's ACL onto every built-in row. Before this change it skipped rows
  whose initdb `proacl` was NULL.
- pg_shdepend already recorded such grants, so DROP ROLE and DROP OWNED
  already saw them.

## Not done

- A REVOKE on a built-in function that initdb did not revoke is stored but
  not enforced. `checkBuiltinExecute` checks only the init-ACL functions,
  by name. Enforcement belongs to M0150-0013; it needs the resolved function
  OID at the call site, because names are overloaded.

## Languages (M0150-0012a)

PostgreSQL: `ExecGrant_Language_check` refuses an untrusted language
(42809, "language ... is not trusted"). `acldefault(OBJECT_LANGUAGE)` gives
USAGE to PUBLIC and to the owner. `CreateFunction` and `ExecuteDoStmt`
(functioncmds.c) check USAGE on a trusted language with `object_aclcheck`.

goopg:

- `grantObjectClass` (parser) now has a `language` class, so GRANT and
  REVOKE ON LANGUAGE become an `ObjectACLChange`. Before this, the statement
  was a no-op that reported success.
- `languageACLTarget` (`object_acl.go`) resolves a built-in language
  (internal, c, sql, plpgsql) or a CREATE LANGUAGE one. It refuses an
  untrusted language.
- `syncLanguageACL` / `writeLanguageRow` (`sys_pg_language.go`) rewrite the
  `pg_language` heap row with the stored `lanacl`, for built-in rows too
  (`builtinLanguages` mirrors the bootstrap rows).
- The virtual `pg_language` (`catalog.go`) shows the store's ACL. The
  restart reload reads `lanacl` (`acl_reload.go`).
- `lanacl` was declared as `aclitem` with `IsArray`. That type has the text
  array codec, which cannot decode what the binary ACL encoder writes
  ("truncated array text element body"). The row was then dropped at reload
  as if it had a legacy layout. It is now `aclitem[]`, like `proacl`,
  `nspacl`, `fdwacl` and `srvacl`.
- pg_shdepend lists a language's grantees with the description
  `language <name>`, so DROP ROLE and DROP OWNED handle them.
- `checkLanguageUsage` runs at CREATE FUNCTION, CREATE PROCEDURE and DO.

Not done: the owner of a CREATE LANGUAGE language is not in pg_shdepend.
CREATE TRANSFORM's USAGE check (functioncmds.c CreateTransform) is missing.

## Tablespaces (M0150-0012b)

PostgreSQL: pg_tablespace is a shared catalog. `acldefault(OBJECT_TABLESPACE)`
gives the owner CREATE and PUBLIC nothing. `DefineRelation` and `DefineIndex`
check CREATE on a tablespace that is not the database's own. They do this
before the pg_global check.

goopg:

- `grantObjectClass` has a `tablespace` class. `tablespaceACLTarget` keys the
  ACL like a database's: `ACLKey{OID}`, with no database.
- `syncTablespaceACL` (`sys_pg_tablespace.go`) stamps the old global/1213
  row, writes the new one with `spcacl`, and adds its two index leaves. This
  covers pg_default and pg_global too.
- `reloadTablespaceACLsFromHeap` (`catalog_heap_reload.go`) runs after the
  roles and the datacl reload. The virtual `pg_tablespace` shows the store.
- `spcacl` is `aclitem[]` now, for the same codec reason as `lanacl`.
- pg_shdepend lists the grantees of pg_default and pg_global; a user
  tablespace's grantees were already listed with its owner. DROP OWNED has a
  tablespace arm.
- `resolveTablespaceClause` calls `checkTablespaceCreate`, so CREATE TABLE,
  CREATE INDEX and ALTER TABLE ... SET TABLESPACE check CREATE.

Not done: `spcowner` always reads 10, and the owner of a user tablespace is
lost at restart (M0150-0141). So after a restart, acldefault and the owner's
implicit CREATE use the bootstrap superuser.

## Test

`TestPort_GrantOnBuiltinWithNullProacl` (`internal/testport`): GRANT, GRANT
WITH GRANT OPTION on an aggregate, REVOKE FROM PUBLIC, and a rolled-back
GRANT. It checks before and after a restart, and checks that another
database's rows stay NULL. `TestPort_GrantOnLanguage`: lanacl, the
untrusted, unknown-language and wrong-privilege errors, the USAGE check of
DO and CREATE FUNCTION, DROP ROLE and DROP OWNED, before and after a
restart. `TestPort_GrantOnTablespace`: spcacl of pg_default and of a
CREATE TABLESPACE one, CREATE TABLE and CREATE INDEX refused without CREATE,
DROP ROLE and DROP OWNED, before and after a restart.
