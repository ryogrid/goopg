# 0149-0116 — Subscription commands check privileges

Status: done (2026-12-12). This is a correctness fix (S2, privilege), not a TAP port.

## The defect

Any login role could `ALTER` or `DROP` any subscription, including `OWNER TO` itself. Only `RENAME TO` and `CONNECTION`
checked ownership. `CREATE SUBSCRIPTION` checked nothing, so any role could make the server open connections to a host
of its choice. `password_required` was parsed and thrown away.

## PG's rules (`postgres/src/backend/commands/subscriptioncmds.c`)

| command | checks, in order |
| --- | --- |
| `CREATE` | privileges of `pg_create_subscription`; `CREATE` on the database; superuser for `password_required = false`; a password in the conninfo unless the caller is a superuser |
| `ALTER`, all forms | owner's privileges; superuser when the subscription has `password_required = false` |
| `ALTER ... CONNECTION` | also a password in the conninfo, unless the **owner** is a superuser |
| `ALTER ... SET (password_required = false)` | also superuser |
| `ALTER ... OWNER TO` | as `ALTER`, plus `SET ROLE` to the new owner and `CREATE` on the database; naming the present owner is a no-op |
| `ALTER ... RENAME TO` | owner's privileges; `CREATE` on the database |
| `DROP` | owner's privileges only |

## What goopg does

The checks are in `internal/executor/operators_ddl.go`, next to the commands: `checkCreateSubscriptionPermission`,
`checkSubscriptionAlter`, `checkSubscriptionOwnerChange`, `checkSubscriptionRenamePermission`, and
`checkSubscriptionOwner`, which the others build on. They run before the command's options are examined.

- **`password_required`** is `Subscription.PasswordNotRequired`, inverted so that the zero value is PG's default. It is
  written to `pg_subscription` and read back at startup, and a change restarts the apply worker. `SET` checks it before
  it stores any option, because goopg writes options one at a time where PG updates one tuple.
- **Dropped roles.** `currentDDLOwnerOID` and `currentRoleOID` fell back to the bootstrap superuser for a role they could
  not resolve. A session whose role was dropped therefore became a superuser for these checks. `checkCurrentRoleExists`
  now refuses its DDL. PG fails as well, when it records the new object's owner (`shdepLockAndCheckObject`); its message
  has the role's OID, goopg's has the name. `currentRoleOID` returns InvalidOid, which holds only what PUBLIC does.

## Not covered

- PG also refuses the connection when the publisher did not ask for the password (`libpqrcv_connect`). goopg's
  replication client supports trust authentication only (M0150-0004).
- `ALTER PUBLICATION` and `DROP PUBLICATION` have no owner check yet (M0146-0162a).

## Verification

`internal/executor/subscription_privilege_test.go` covers every command as an unrelated role, a member of the owner, and
a superuser, also with a wrapped catalog. The regress case `subscription` goes from 107 to 88 mismatch lines.
