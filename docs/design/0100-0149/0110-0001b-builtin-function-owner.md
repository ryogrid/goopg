# 0110-0001b — ALTER FUNCTION … OWNER TO on a built-in function

Status: accepted (2026-12-21). Task: M0110-0001b (002\_pg\_dump setup).

## Problem

002\_pg\_dump.pl runs `ALTER FUNCTION pg_stat_reset OWNER TO regress_dump_test_role;` followed by
`REVOKE EXECUTE ON FUNCTION pg_stat_reset FROM regress_dump_test_role;`. Its regexp checks that pg\_dump
never emits either statement. The task was filed as "pg\_stat\_reset\(\) does not exist", but `SELECT
pg_stat_reset()` works. The statement that actually fails is the ALTER: execAlterFunction looked only in the
user routine registry, so a built-in function raised 42883.

In PostgreSQL, AlterFunctionOwner resolves the function with LookupFuncWithArgs across pg\_catalog too.
AlterObjectOwner\_internal \(alter.c\) then changes that database's pg\_proc.proowner, because pg\_proc is
per\-database.

## Design

- **Catalog:** catalog\.InMemory\.builtinProcOwners is keyed by BuiltinProcKey \{DB, OID\} and holds the role
  that now owns a built\-in function in that database\. SetBuiltinProcOwner records the change through the undo
  journal \(noteEntry\), so a ROLLBACK reverts it; owner 10 clears the entry\. BuiltinProcOwners\(db\) lists a
  database's overrides\.
- **Lookup:** execAlterFunction falls back to alterBuiltinFunctionOwner when no user routine matches\.
  - Without an argument list it uses BuiltinProcOIDsByName\. A unique name re\-owns that function; an overloaded
    one fails 42725 "function name … is not unique" with LookupFuncName's hint\.
  - With an argument list it uses builtinProcByArgs on the argument type OIDs\.
  - A name that is not a built\-in still fails 42883\.
  - Only a superuser may re\-own \(42501\), and an unknown role fails 42704\.
- **View:** the pg\_proc view \(initdb/pg\_proc\_view\.go rowsFor\) patches proowner \(column 8\) of the overridden
  built\-in rows for the connection's database\.

## Not done \(ledger row 2026\-12\-21 M0110\-0001b\)

- **Persistence:** the override is not persisted\. No pg\_proc heap UPDATE is made, and the ACL reload skips
  built\-in rows\.
- **ACL:** proacl is not rewritten for the new owner, as aclnewowner would do\. has\_function\_privilege still
  treats every built\-in as owned by the bootstrap superuser\.
- **GRANT / REVOKE:** on a built\-in function these are silent no\-ops; goopg keeps no ACL for built\-ins\. Filed
  as the S2 M0150\-0111\.
