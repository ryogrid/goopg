# TODO-PFDW — built-in FDW framework and `postgres_fdw`

Design: [`docs/design/postgres-fdw/`](docs/design/postgres-fdw/README.md).
The design is followed in principle; a deviation is written into the design document in the same commit.

Owner clarification 2026-12-22: the FDW framework is core, not an extension; `postgres_fdw` works without any setting upstream does not need.

Marks: `[ ]` open, `[~]` in progress, `[x]` done (with commit), `[!]` blocked (with reason).
Branch: `emb-pfdw` (from 2026-12-22; earlier commits up to 8ebcc6977 are also on `after-planparity-261029`).
Commits use `git commit -n` except at the phase gates (`Gn`), which run the full gates of design 09 §4.

## P0 — Design

- [x] P0-1 Stash local changes (`stash@{0}`: "interactive 2026-12-22: ralph M0110-0001e WIP …", restore with `git stash pop --index`)
- [x] P0-2 Survey of the current code (design appendix)
- [x] P0-3 Design documents, two independent agent reviews, revision

## P1 — Foreign DDL and catalogs (design 02)

- [x] P1-1 `pg_user_mappings` masks options (password exposure) — first
- [x] P1-2 No statement reaches local storage of a foreign table: refusals of 02 §6, executor backstop, MIN/MAX rewrite
- [x] P1-3 Grammar and statement nodes for FDW / SERVER / USER MAPPING / FOREIGN TABLE
- [x] P1-4 Semantics: existence, duplicates, options, owner, rename, ALTER SERVER, ALTER USER MAPPING
- [x] P1-5 User-defined validator dispatch; handler/validator lookup in the current database
- [x] P1-6 Dependencies and RESTRICT/CASCADE
- [x] P1-7 Privileges: USAGE/ownership checks, `has_server_privilege`, `has_foreign_data_wrapper_privilege`
- [x] P1-8 Foreign partitions keep server/options; durable options; `attfdwoptions` quoting; command tags
- [x] P1-9 Copying accessors incl. PUBLIC fallback (`GetUserMapping`)
- [x] G1 Phase gate (with `foreign_data` diff count, 713 mismatches at the start, 176 after P1)

## P2 — Extension surface (design 01)

- [x] P2-1 `scripts/pgfdw-oracle.sh`: private PostgreSQL + original `postgres_fdw`
- [x] P2-2 Preload GUCs, module registry, per-session loading, dotted names in config files, `LOAD`, `pg_get_loaded_modules()`
- [x] P2-3 `MarkGUCPrefixReserved` equivalent and module-defined GUCs
- [x] P2-4 Extension registry replaces `knownExtensions`; `pg_available_extension*`, `pg_extension_update_paths`
- [x] P2-5 Extension membership (`pg_depend` 'e'): registry, undo, reload, view, DROP protection
- [x] P2-6 `CREATE EXTENSION` runs scripts; checks and messages of `extension.c`
- [x] P2-7 `ALTER EXTENSION` (UPDATE, SET SCHEMA, ADD/DROP); `DROP EXTENSION` (list, RESTRICT/CASCADE)
- [x] P2-8 Go-backed LANGUAGE C functions (scalar, SRF, OUT, defaults), `probin`/`prosrc`, reload
- [x] P2-9 `postgres_fdw` registered, available without any configuration (the framework is core, no `fdw` extension); `\dx`, `\dx+`, `pg_dump` equal to the oracle
- [x] G2 Phase gate

## P3 — Wire client (design 03) — done, `internal/libpq/client`, commits 1c0586a12..e009c732d

- [x] P3-1 Option table, conninfo merge, environment, service, passfile
- [x] P3-2 Connect: TCP, Unix socket, host lists, `target_session_attrs`, timeouts
- [x] P3-3 Authentication: cleartext, MD5, SCRAM, SCRAM-PLUS, `require_auth`, key pass-through
- [x] P3-4 TLS modes
- [x] P3-5 Simple and extended queries, prepared statements, notices, error fields
- [x] P3-6 Cancel, transaction status, peer-closed detection
- [x] P3-7 Live tests against PostgreSQL 18.3

## P4 — Transaction hooks (design 04 §1)

- [x] P4-1 Portals materialised/closed before commit, dropped unread on abort
- [x] P4-2 Frame writer: pending CommandComplete, hook before ReadyForQuery
- [x] P4-3 `XactCallbacks` and all top-level sites (simple, extended, COPY, PREPARE, disconnect)
- [x] P4-4 Savepoint events with per-level abort
- [x] P4-5 PL/pgSQL: `RETURN` in nested blocks
- [x] P4-6 PL/pgSQL `EXCEPTION` blocks as real subtransactions (lazy sub-XID, GUC nesting)
- [x] P4-7 Extended protocol: Begin before planning, inline notices, `statement_timeout`; notices with CONTEXT
- [x] G4 Phase gate (with `internal/postmaster` suite)

## P5 — Connections (design 04 §2–3)

- [x] P5-1 `postgres_fdw_validator` and option handling
- [x] P5-2 Connection cache, remote session setup, password checks
- [x] P5-3 Remote commit/abort/savepoints, cleanup limits, cancel
- [x] P5-4 Invalidation by fingerprint
- [x] P5-5 `postgres_fdw_get_connections`, `_disconnect`, `_disconnect_all`

## P6 — Expressions (design 07)

- [x] P6-1 Constants and parameters keep their types through folding; parameter types in the plan-cache key
- [x] P6-2 Resolved IR and resolver (incl. simplification)
- [x] P6-3 `foreign_expr_walker`, shippability, volatility
- [x] P6-4 Deparser for base relations, unit-tested against oracle output

## P7 — Foreign scan (design 05 §2–3, 06 §2)

- [x] P7a-1 Plan/exec interfaces, `FdwEnv`, `ForeignScan` node, all type switches, guard test
- [x] P7a-2 Finalize pass for leaves the join search does not see
- [x] P7a-3 Cursor-based execution, rescan, parameters, value conversion
- [x] P7a-4 EXPLAIN
- [x] P7b-1 WHERE pushdown, relation size, costs
- [x] P7b-2 Expression corpus diff against the oracle
- [x] P7c-1 Sorted paths, row locks
- [x] P7c-2 `use_remote_estimate`
- [x] G7 Phase gate

## P8 — Data modification (design 06)

- [x] P8-1 INSERT, RETURNING, ON CONFLICT DO NOTHING, triggers
- [x] P8-2 Batch insert
- [x] P8-3 Single-table UPDATE/DELETE through `ForeignModify`
- [x] P8-4 Direct modify, single table
- [x] P8-5 COPY FROM, TRUNCATE
- [x] G8 Phase gate

## P9 — Joins (design 05 §4)

- [x] P9-1 `foreign_join_ok`, join deparse, costs, EXPLAIN `Relations`
- [x] P9-2 Shapes the join search declines (FULL, nested outer)
- [x] P9-3 Parameterised paths
- [x] P9-4 UPDATE ... FROM / DELETE ... USING, direct modify over joins
- [x] G9 Phase gate

## P10 — Upper relations (design 05 §5)

- [x] P10-1 Aggregates and HAVING
- [x] P10-2 Final ORDER BY
- [x] P10-3 LIMIT/OFFSET
- [x] G10 Phase gate

## P11 — Utilities and partitions (design 08)

- [x] P11-1 ANALYZE
- [x] P11-2 IMPORT FOREIGN SCHEMA
- [x] P11-3 Foreign partitions: scan, routing, UPDATE/DELETE on mixed trees

## P12 — Remaining features

- [x] P12-1 Asynchronous append
- [x] P12-2 SCRAM pass-through
- [x] P12-3 Wait events

## P13 — Conformance and hand-over

- [x] P13-0 User-defined operators in the parser; `CREATE DATABASE TEMPLATE` clones extensions and foreign objects
- [x] P13-1 Upstream `postgres_fdw.sql` burn-down (loopback and against real PostgreSQL)
- [x] P13-2 `query_cancel`, `eval_plan_qual`, `001_auth_scram`
- [x] P13-3 User documentation, `docs/design/README.md` entry, ledger rows
- [x] G13 Final gate

## Open differences

See the deviation table in the design README. Additional items found during implementation are listed here.

- Server certificates that Go's `crypto/x509` rejects (for example SHA-1 signatures) fail verification although OpenSSL may accept them.
- P6: some expressions that PostgreSQL ships are evaluated locally (same results, slower): non-decimal integer strings, multidimensional array literals, money, interval literals with fields, calls relying on default arguments, constant calls of functions not in `rexpr/foldable.tsv`. Listed in `quals_test.go`.
- P4 (existing defect, not part of this work): PL/pgSQL statements get no fresh snapshot under READ COMMITTED, so the documented upsert retry loop never ends when another session inserts the key first. Needs its own task.
- P2: ALTER EXTENSION ADD/DROP of rare object kinds (cast, transform, collation, ...) and SET SCHEMA of extensions with types or operators raise 0A000. postgres_fdw is not affected.
- Gates G1, G2, G4 were run together on 293a25720: units, `internal/postmaster`, `internal/initdb` (needs more than the gate's 10 minutes on a busy host), extension/foreign testport tests, tpch-spotcheck, TPC-DS SF0.25 (99 of 99, plans unchanged).
- P7: differences from the original's plans are listed with reasons in the scan test; the main ones are in design 05. Existing goopg defects reported by the P7 agent, not yet confirmed, outside this work: `float8` arithmetic took NULL for 0 (fixed in d5c50de3d); a parameterised nested loop in a correlated subquery can use the wrong outer reference; an aggregate whose arguments are all outer columns is computed at the wrong level.
- P9/P10: partitionwise joins and aggregates over foreign partitions, and hypothetical-set aggregates, run locally. The target of an UPDATE or DELETE is not pushed down in a join with an outer join, a subquery or a view in FROM (design 06 §5), because goopg plans some of these wrongly, with local tables too; lift this when the defects below are fixed. Steps whose plan differs from the original's are listed with reasons in the join and upper tests.
- P11: ANALYZE of several tables is one transaction; relative `n_distinct` is stored as a number.
- P12-1: differences are listed in design 08 §7 and, with reasons, in `postgres_fdw_async_test.go`. Most are plans that goopg makes differently without this feature too (no pruning by `<` and none at run time, no parameterized path into an append, no order pushed into an append).
- P12-1 also fixed: a cursor first fetched after a savepoint and read on after `ROLLBACK TO` that savepoint returned its first rows again; it now fails as in PostgreSQL.
- P13-0: user-defined operators are refused (0A000) in generated columns, index expressions and predicates, statistics expressions and partition keys. `CREATE DATABASE ... TEMPLATE` refuses functions and operators over user-defined types, and does not copy types, casts, aggregates, operator classes and collations.
- Existing goopg defects reported by the P9/P10 and P11 agents, tried again for P13-1 on local tables. Still there:
  - `tableoid` of the nullable side of an outer join is not NULL.
  - After a restart, tables in a schema whose name needs quotes are not found, and user triggers are lost.
  - A cast to a domain does not check its constraints.
  - With overloads `f(int)` and `f(bigint)`, a call is an error (`function f is not unique`): the overload is chosen from the values, which have no integer width.
  - Not tried again: a template and its clone share table ACLs; `DROP FUNCTION` ignores dependent operators; some `IS NULL` antijoins fail; `FOR UPDATE OF` with ORDER BY over a FULL-join subquery fails with "short read at block"; a semijoin made unique before an outer join gives wrong rows.
  - No longer seen: two NULL groups above a merge LEFT JOIN; the same table name at two query levels; an aggregate of outer columns only; the ON condition of a LEFT JOIN at the wrong join; rows lost by a RIGHT JOIN on `<>`; empty whole rows above a hash join; names inside a parenthesised join; `oid::regclass` outside the `postgres` database.
- P13-1: `TestPort_PostgresFdwUpstream` runs all 1980 statements of `postgres_fdw.sql`. Statements that differ from PostgreSQL (lines), before and after: with goopg as the remote server 400 (4110) and 243 (about 2910), with PostgreSQL as the remote server 368 (3781) and 234 (about 2820). Each is listed in `internal/testport/testdata/fdwupstream/` with its reasons, which `fdwUpstreamReasons` explains. Most are EXPLAIN output. Answers other than plans that differ:
  - no text search (`to_tsvector`: 465 to 477, line numbers of the script); no sort by the operator class of a user-defined operator (1014 to 1054); no `constraint_exclusion` (1744 to 1758); no `pg_stat_get_activity()` in FROM (4276, 4282);
  - a data-modifying WITH runs to its end before the main statement, so an INSERT sees other rows of a foreign table (3838 to 3859);
  - DDL is seen by other sessions before the commit, so with goopg as the remote server IMPORT misses a type dropped in the same transaction (3199);
  - messages: a failed conversion in a whole row names the column (1290); a type is printed without its schema (1310, 1311);
  - the order of rows where none is asked for.
- P13-1, defects of the core found on the way and not fixed:
  - `FOR UPDATE` over a subquery with aggregates or UNION is accepted and locks nothing. (Over a join it locked the rows of the first locked table only; fixed by P13-2.)
  - UPDATE and DELETE do not fire the row triggers of a partitioned parent for rows of a partition; `TG_TABLE_NAME` is the parent's name.
  - A field of OLD or NEW that has no row is an error, not NULL. `xmax` cannot be selected. `RETURNING WITH (OLD AS o)` is not implemented.
  - `t1 LEFT JOIN (a JOIN b USING (x))` cannot name `b.x`. Column names that differ only in case (`n`, `"N"`) are refused as duplicates. `'nosuch'::regconfig` is accepted.
  - Wrong result: a subquery whose only target is an aggregate of the outer query returns the aggregate whatever its own rows are. PostgreSQL returns NULL for none and raises 21000 for several.
  - `array_agg` and `ARRAY[]` of regclass values print OIDs.
  - Errors in the final function of a user-defined aggregate and in generated columns may still become NULL.
  - Missing CONTEXT, DETAIL or HINT: updates in the lock timeout message, "no partition of relation found", errors and notices of PL/pgSQL, DROP ROLE, unknown functions (also without argument types), COPY of types whose input is checked late (float8, uuid).
  - `pg_get_viewdef` does not follow `search_path` for tables outside `public`.
  - The join of an `UPDATE ... FROM` of local tables is not in EXPLAIN. No partition pruning for SELECT.
- Gate G13 was run on 4e8ea230f: units, `internal/postmaster`, `internal/initdb`, tpch-spotcheck and TPC-DS SF0.25 (99 of 99, plans unchanged) pass. The sweep was slower only because other tests ran beside it: alone, all 99 queries take 921G instructions against 922G on 701c35833, with equal results. Of all testport tests three failed: `TestPort_Scripts010Clusterdb` needs a database named like the OS user and failed before this work too; `TestE2E_GoopgStandbyFollowsPGTimelineSwitch` and `TestPort_PgCtl001StartStop` failed at stopping a server under load and pass three times of three alone.
- `COPY ... TO/FROM` with a server file did not check any role; fixed in 987dbfd9e. `pg_ls_dir`, `pg_stat_file` and the other functions revoked from PUBLIC need EXECUTE since 2a0afb965 and b3ba65e00. The views `pg_hba_file_rules`, `pg_ident_file_mappings`, `pg_file_settings`, `pg_config`, `pg_aios` and `pg_backend_memory_contexts` are restricted since 23cdc7ba3. Still open: `COPY ... PROGRAM` is not supported.
- Fixed: checkpoints could fail for good (`WriteBlockAIO ... blk 0: out of range (nblocks=0)`), and the next start could stop in WAL replay (`btree: replay split-left`). Two separate causes. (1) A sublink in a function body, a PL/pgSQL expression or a COPY query was never closed and kept its page pinned; the page stayed dirty after DROP TABLE. (2) Splits of temporary and unlogged indexes were written to WAL without the inserts before them. WAL that already holds such records still cannot be replayed: stop the server cleanly before changing to the new version.
- Fixed in e19eb1302, for local tables too: the order of the nullable key of a merge LEFT JOIN, ON conditions applied at the wrong join, names inside a parenthesised join, `IS NULL` antijoins, column aliases of a subquery.
- Gates G9 and G10 and P11 were run together on the merge of `pfdw-p11`: tpch-spotcheck, TPC-DS SF0.25 (99 of 99, plans unchanged), all of `internal/postmaster`, `internal/initdb` and `internal/testport`. The units run did not pass as a whole on the busy host: `internal/initdb` ran into the 10 minute limit and one test of `internal/replication` timed out; both pass on their own. Committed with `-n` by permission of the owner. `TestPort_Scripts010Clusterdb` fails where no database has the name of the OS user, before this work too.
