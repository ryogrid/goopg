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

## 0001c — CREATE LANGUAGE … HANDLER \(done 2026\-12\-21\)

- **PG:** gram\.y CreatePLangStmt, then proclang\.c CreateProceduralLanguage\.
  - With no HANDLER, the grammar turns the statement into CREATE EXTENSION name, with IF NOT EXISTS for OR
    REPLACE\.
  - With one, a superuser creates a pg\_language row\. The call handler is looked up with no arguments and must
    return language\_handler; the inline handler takes \(internal\); the validator takes \(oid\)\.
  - A duplicate name fails 42710 unless OR REPLACE\.
- **goopg:**
  - The legacy hand parser rejected the statement\. It is now routed to the grammar \(dispatch\.go
    routedCreatePairs\["create"\]\["language"\], with TRUSTED and PROCEDURAL skipped by secondKeywordRouted\), whose
    create\_language\_stmt builds CreateLanguageStmt\.
  - execCreateLanguage \(executor/create\_language\.go\) implements the rules above\. languageSupportFunc tries
    user functions, then pg\_catalog built\-ins, then the plpgsql extension's three support functions
    \(13624–13626\)\.
  - catalog\.InMemory\.userLanguages holds the per\-database pg\_language rows \(captured by the undo journal\)\.
    The pg\_language view appends them through VirtualRowsForDB, with lanispl = t\.
- **Result:** pg\_dump emits `CREATE PROCEDURAL LANGUAGE pltestlang HANDLER dump_test.pltestlang_call_handler;`
  and `ALTER PROCEDURAL LANGUAGE pltestlang OWNER TO …`, which are 002\_pg\_dump's two regexps for it\.
  TestCreateLanguageWithHandler\.
- **Not done \(ledger\):**
  - Languages are not persisted\.
  - DROP / ALTER LANGUAGE do not act on these rows\.
  - A built\-in handler's return type is not checked\.
  - `::regproc` does not resolve plpgsql's support functions\.
  - The C function `AS 'obj', 'symbol'` loses the symbol \(M0110\-0001m\)\.
