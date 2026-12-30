# GRANT and REVOKE on a built-in function or aggregate (M0150-0012)

Status: done 2026-12-30 for built-in functions and aggregates; languages
(M0150-0012a) and tablespaces (M0150-0012b) are still open.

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
- `pg_language.lanacl` (M0150-0012a) and `pg_tablespace.spcacl`
  (M0150-0012b).

## Test

`TestPort_GrantOnBuiltinWithNullProacl` (`internal/testport`): GRANT, GRANT
WITH GRANT OPTION on an aggregate, REVOKE FROM PUBLIC, and a rolled-back
GRANT. It checks before and after a restart, and checks that another
database's rows stay NULL.
