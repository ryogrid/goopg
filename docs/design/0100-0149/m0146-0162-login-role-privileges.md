# M0146-0162 — A direct login runs with its own role's privileges

Status: done (2026-12-12). This is a correctness fix (S2, privilege), not plan-parity work.
It also closes the duplicate filing M0149-0119.

## The defect

```sql
CREATE ROLE lu LOGIN; CREATE TABLE secret (a int);   -- as postgres
SELECT * FROM secret;                                -- connected as lu: allowed
```

PG 18.3 answers `permission denied for table secret`. Every privilege check in goopg keys on
`Context.NonSuperuserRole`, where an empty string means "superuser". Only `SET ROLE` and `SET SESSION AUTHORIZATION`
filled it, so after a plain login it stayed empty for every role. Three more holes were next to it:

- `RESET ROLE` and `RESET SESSION AUTHORIZATION` cleared the field, so they also ended in superuser rights.
- `SET ROLE postgres` and `SET SESSION AUTHORIZATION postgres` were never checked, so any role could take them.
- Only the name `postgres` counted as a superuser. A role with the SUPERUSER attribute was refused after `SET ROLE`.

## PG's mechanism

- `InitializeSessionUserId` (`postgres/src/backend/utils/init/miscinit.c`) sets the authenticated and session role at
  connection start.
- `superuser()` looks the current role up in `pg_authid`, so an `ALTER ROLE ... NOSUPERUSER` reaches running sessions.
- `check_session_authorization` (`postgres/src/backend/commands/variable.c`): the role must exist (22023). A role
  other than the login role needs the **login** role to be a superuser (42501).
- `check_role` (same file): the role must exist, and the **session** user must pass `member_can_set_role` (42501).

## What goopg does

`internal/postmaster/session_role.go` is the one place that changes or derives the session's role. The simple and
extended SET fast paths and both executor dispatchers (`wireSetRole`) call it. Before, each had its own copy.

- `connTxState` stores facts: `LoginUser`, `SessionUser`, `SetRoleIsActive`, and the new `ActiveRole` (the SET ROLE
  target). `NonSuperuserRole` is derived from them by `Server.nonSuperuserRole`.
- The derivation runs at login, at each SET / RESET, and before each client message. The last one gives
  `superuser()`'s live lookup.
- `setSessionAuthorization` and `setRole` port the two PG check functions. A refused SET changes nothing. A server
  without a role catalog (embedded, protocol-only) still checks nothing.
- `Context.ActingRole` names the role to stamp as an owner or a grantor. `NonSuperuserRole` cannot do that: it is
  empty for a superuser other than `postgres`, whose objects were recorded as owned by `postgres`.
- `ALTER ... OWNER TO CURRENT_USER` resolves to the current role. It used to mean `postgres`.
- The startup `is_superuser` report and the `datconnlimit` exemption follow the SUPERUSER attribute too.

## Defects the hole was hiding

A non-superuser never hit these, because every login was a superuser.

- **Ownership was lost at a restart.** `pg_class.relowner` was written at CREATE but never read back, so each relation
  came back owned by `postgres` and its owner was locked out. `loadUserTablesFromHeapForDBMode` now reads it. The row
  holds a role OID and `Table.Owner` is a name, so `pg_authid` is now loaded before the user tables.
- **`ALTER ... OWNER TO` changed only memory.** `changeTableOwner` (`ATExecChangeOwner`) rewrites the `pg_class` rows
  of the table and its indexes, and is undone by ROLLBACK and ROLLBACK TO.
- **A serial column's sequence kept its old owner**, so the new owner's INSERT failed in `nextval`. `changeTableOwner`
  recurses into owned sequences (`change_owner_recurse_to_sequences`).
- **An owner could not TRUNCATE its own table.** The check asked only for a stored grant.

- **`CREATE ROLE` stopped working after about 100 roles.** The name index could not split its first page. `pg_database`
  had the same gap. Both catalogs' indexes are now in `keyMetaForSysBtree`, and the registry test covers the shared
  catalogs.

## Clusters loaded before this fix

A table created by a direct non-superuser login was recorded as owned by `postgres`. After an upgrade that role is
refused its own tables until a superuser gives them back with `ALTER TABLE ... OWNER TO`. The TPC-H bench cluster is
such a cluster: HammerDB loaded it as `tpch`. `tpch_clone_restore_owner` (`scripts/lib/tpch-private-clone.sh`) repairs
the private clones the gates use, and refuses the shared ports. The shared cluster is an owner action (M0146-0162c).

## Verification

- `internal/postmaster/session_role_test.go`: login, refused and allowed SETs, RESET, a live attribute change, and a
  second superuser.
- `TestPort_LoginRolePrivileges`: the same over the wire, in two databases, before and after a restart.
- A side-by-side probe of 40 login-role statement groups against a scratch PG 18.3. The remaining differences are the
  follow-ups below.

## Not covered

- goopg has no ownership check on most DDL, and some commands lack their privilege check (M0146-0162a).
- `ALTER MATERIALIZED VIEW ... OWNER TO` is still parsed as a no-op (M0146-0162b).
- A grant made by a superuser records that superuser as the grantor. PG's `select_best_grantor` records the object's
  owner.
- `SET LOCAL ROLE` outside a transaction block warns, as PG does, but does not then validate the role name.
- The session stores role names, not OIDs, so renaming a role does not follow into its running sessions.
