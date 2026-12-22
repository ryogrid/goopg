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

- [ ] P8-1 INSERT, RETURNING, ON CONFLICT DO NOTHING, triggers
- [ ] P8-2 Batch insert
- [ ] P8-3 Single-table UPDATE/DELETE through `ForeignModify`
- [ ] P8-4 Direct modify, single table
- [ ] P8-5 COPY FROM, TRUNCATE
- [x] G8 Phase gate

## P9 — Joins (design 05 §4)

- [ ] P9-1 `foreign_join_ok`, join deparse, costs, EXPLAIN `Relations`
- [ ] P9-2 Shapes the join search declines (FULL, nested outer)
- [ ] P9-3 Parameterised paths
- [ ] P9-4 UPDATE ... FROM / DELETE ... USING, direct modify over joins
- [ ] G9 Phase gate

## P10 — Upper relations (design 05 §5)

- [ ] P10-1 Aggregates and HAVING
- [ ] P10-2 Final ORDER BY
- [ ] P10-3 LIMIT/OFFSET
- [ ] G10 Phase gate

## P11 — Utilities and partitions (design 08)

- [ ] P11-1 ANALYZE
- [ ] P11-2 IMPORT FOREIGN SCHEMA
- [ ] P11-3 Foreign partitions: scan, routing, UPDATE/DELETE on mixed trees

## P12 — Remaining features

- [ ] P12-1 Asynchronous append
- [x] P12-2 SCRAM pass-through
- [x] P12-3 Wait events

## P13 — Conformance and hand-over

- [ ] P13-0 User-defined operators in the parser; `CREATE DATABASE TEMPLATE` clones extensions and foreign objects
- [ ] P13-1 Upstream `postgres_fdw.sql` burn-down (loopback and against real PostgreSQL)
- [ ] P13-2 `query_cancel`, `eval_plan_qual`, `001_auth_scram`
- [ ] P13-3 User documentation, `docs/design/README.md` entry, ledger rows
- [ ] G13 Final gate

## Open differences

See the deviation table in the design README. Additional items found during implementation are listed here.

- Server certificates that Go's `crypto/x509` rejects (for example SHA-1 signatures) fail verification although OpenSSL may accept them.
- P6: some expressions that PostgreSQL ships are evaluated locally (same results, slower): non-decimal integer strings, multidimensional array literals, money, interval literals with fields, calls relying on default arguments, constant calls of functions not in `rexpr/foldable.tsv`. Listed in `quals_test.go`.
- P4 (existing defect, not part of this work): PL/pgSQL statements get no fresh snapshot under READ COMMITTED, so the documented upsert retry loop never ends when another session inserts the key first. Needs its own task.
- P2: ALTER EXTENSION ADD/DROP of rare object kinds (cast, transform, collation, ...) and SET SCHEMA of extensions with types or operators raise 0A000. postgres_fdw is not affected.
- Gates G1, G2, G4 were run together on 293a25720: units, `internal/postmaster`, `internal/initdb` (needs more than the gate's 10 minutes on a busy host), extension/foreign testport tests, tpch-spotcheck, TPC-DS SF0.25 (99 of 99, plans unchanged).
- P7: differences from the original's plans are listed with reasons in the scan test; the main ones are in design 05. Existing goopg defects reported by the P7 agent, not yet confirmed, outside this work: `float8 * int` yields 0 for NULL; a parameterised nested loop in a correlated subquery can use the wrong outer reference; an aggregate whose arguments are all outer columns is computed at the wrong level.
