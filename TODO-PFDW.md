# TODO-PFDW — built-in FDW framework and `postgres_fdw`

Design: [`docs/design/postgres-fdw/`](docs/design/postgres-fdw/README.md).
The design is followed in principle; a deviation is written into the design document in the same commit.

Owner clarification 2026-12-22: the FDW framework is core, not an extension; `postgres_fdw` works without any setting upstream does not need.

Marks: `[ ]` open, `[~]` in progress, `[x]` done (with commit), `[!]` blocked (with reason).
Branch: `emb-pfdw` (from 2026-12-22; earlier commits up to 8ebcc6977 are also on `after-planparity-261029`).
Commits use `git commit -n` except at the phase gates (`Gn`), which run the full gates of design 09 §4.

## What we repair, and what is only recorded (decision of the user, 2026-12-28)

Repaired are only (A) defects that this work has built in since cb530e620 and (B) defects that are fatal for a cluster of shards
(postgres_fdw and declarative partitions). Everything else that is older or was never implemented is recorded here and in
`.ralph/deferral_ledger.md`. The test for "older": the case is wrong on 63f27f2eb, the commit before this work, too.

Marks behind the number of an open entry: `[ours]`, `[sharding]`, `[recorded: ledger <task-id>]`. About 190 scripts were run with
PostgreSQL 18.3, 63f27f2eb and a5e976f91; what needs a restart, a standby, concurrent sessions or other rights was marked by reading.

**[sharding]**, by weight:

1. P18-230 Reading all of pg_wal at the start (repaired in 24134a462)
2. P17-207 (repaired in 4890897e2)
3. P17-270 (repaired in 37aa3aef5); P17-140, the visibility of open savepoints (repaired in 18824d9c4)
4. P18-258 (repaired in a02e24cec) After a transaction that added a partition and took another one away, ROLLBACK did not bring that one back:
   its rows were not found any more
4. S-9 (done) Parallel shards, and the instructions against PostgreSQL: the last item of the goal

**[ours]**, by weight for the shards:

1. P18-253 (repaired in 5a3710de2) The time of CREATE TABLE ... PARTITION OF grew with the number of partitions. Instructions of the server for the
   partitions 251 to 500: 1870 M on 63f27f2eb, 9049 M on a5e976f91, 3937 M now; 100 ATTACH beside 500: 23820, 40938, 10912 M
2. P18-255 (repaired in c95b1825a) The limit of 10000 index probes for several arrays is gone; it only made such statements slower
3. P18-254 (repaired in ee13013ef) `c = ANY ('{a,b}'::char(3)[])` over a foreign table is sent; EXPLAIN prints the array in `'{a,b}'::name[]` as it
   is. An array constant of two dimensions with a length, such as `'{{a,b},{c,d}}'::char(3)[]`, is still tested here
4. P17-80, second half (repaired in 3d19a22af): the foreign scans of a SubPlan are rescanned for each outer row, as in PostgreSQL
5. P15-50 (repaired in 102ea2d84) The same composite type in two schemas is found under both names. With different fields the two still share one
   entry, and DROP TYPE of one takes the columns of the other: older, P18-99
6. P16-29 (repaired in 6616e0e72) UPDATE, DELETE and MERGE on pg_proc and pg_constraint that find no row answer as PostgreSQL; the change of a row that
   they find is an error (0A000), on 63f27f2eb it was "UPDATE 0"
7. P18-252 (repaired in 40b031890) `text[] || c` with c of type char(3) takes the padding away

**Limit for shards of PostgreSQL next to goopg** (P18-186, P15-81, both recorded): goopg orders text by its bytes. The order of a shard with
another collation, such as en_US.UTF-8, is another one, and a Merge Append or merge join over it can give wrong rows. The collation must be
C on all servers, or the columns are declared with COLLATE "C" (docs/reference/postgres-fdw.md); the original, too, wants the same
collation everywhere.

**Recorded on 2026-12-28, without an entry of their own below** (ledger task-id in brackets):

- [x] P18-250, P18-251 (done, by decision of the user on 2026-12-28) The function of the concat operator was guessed from the values: jsonb,
  tsquery, bit and arrays with untyped or computed operands gave wrong values, also in PL/pgSQL. It is taken by the types as in PostgreSQL now
- [ ] P18-213 jsonb is stored as text; P18-205 timestamp(9) is stored as 9 without a warning; P17-234 (rest) SET seed is unknown, setseed(2)
  is accepted, one random generator serves the whole process [PFDW-R1]
- [ ] P18-256 Operators and functions, found by the comparison of all operators with P18-251: `-`, `&`, `#>`, `->`, `&&` and others take operands that
  PostgreSQL refuses; tsquery_or() by name is wrong; missing are to_tsvector(json), jsonb_set_lax, array_larger, bytea_larger, varbit() and
  the *send functions; `&&` of a tsquery with a literal says "invalid box value" [PFDW-R1]
- [ ] P18-203, P18-210 (large and deep statements): the time of planning grows with the square (3000 times `+ 1`: 12.8 s; 500 scalar subqueries:
  more than 20 s), statement_timeout does not end the planning; a malformed record of 20 MB closes the connection [PFDW-R4]
- [x] P14-115 (by decision of the user on 2026-12-29) TOAST as in PostgreSQL: real pg_toast relations with an index, reads by the index, old values
  are deleted, VACUUM works on them (design 22). Left: jsonb is stored as text (P18-213), so PostgreSQL cannot read it [PFDW-R23]
- [ ] P14-114 ON CONFLICT: a killed row keeps its xmin, nobody waits for the speculative token, 40P01 is possible (by reading) [PFDW-R6]
- [ ] P17-271 bt_index_check of some system indexes checks nothing [PFDW-R5]; P17-272 REINDEX SYSTEM takes no lock on the catalogs (by reading;
  ledger M0095-0004n2e2)
- P18-257 SERIALIZABLE, a 40001 that PostgreSQL gives and goopg does not: no defect. PostgreSQL locks the whole index page for reading, so that it
  also ends transactions that do not touch each other's rows; the result of goopg is serializable [PFDW-R6, corrected by PFDW-R13]
- [ ] P17-278 No record CLOG_ZEROPAGE is written when the transaction ids begin a new page of pg_xact (each 32768): PostgreSQL started on the
  directory after a crash, and probably a standby of PostgreSQL, stop with "could not access status of transaction 32768"; goopg recovers
  (reported, not run again here) [PFDW-R11]
- [ ] P17-122 A join is sent that the original does not send; the rows are right and it is less data. An output of a subquery below an outer join,
  a constant or a value of the outer row, is a PlaceHolderVar in PostgreSQL and stays one if a condition makes an inner join of the outer one;
  goopg drops it then. To keep it would change the plans of local queries, too [PFDW-R14]
- [ ] P18-261 An ordered-set aggregate of a user whose final function is a function of a user returns NULL (`create aggregate d(order by
  anyelement) (sfunc = ..., finalfunc = ...)`, also with direct arguments); found with the polymorphic types of P18-251, so on 63f27f2eb too [PFDW-R19]
- [ ] P18-259 Catalogs, found with P18-258 and P16-29: the unique and primary key constraints of partitions have conislocal t and coninhcount 0 in
  pg_constraint, PostgreSQL f and 1; inhdetachpending stays f after a cancelled DETACH CONCURRENTLY (FINALIZE works); pg_statistic and
  pg_user_mapping are missing as relations; pg_database can only be updated in datconnlimit; the error of lock_timeout has no LINE;
  PREPARE does not wait for the lock of a partition that is being attached or detached; the rest of P16-29: row locks on joined system
  views and MERGE into pg_settings are accepted, PostgreSQL refuses them (0A000) [PFDW-R12]
- [ ] P18-235 Recovery, found with P18-233 and older: the checkpoint at the end of a start removes no old WAL (pg_wal had 1.2 GB after 20 crashes with
  max_wal_size at 256 MB); with recovery.signal and the redo segment missing after a crash as a primary goopg fetches it from the archive, PostgreSQL
  refuses to start [PFDW-R17]; BASE_BACKUP sends the archives of tablespaces after pg_control, so a backup of a standby, or one with -X fetch, can count
  as consistent too early; with recovery.signal connections are taken only at a pause [PFDW-R20]
- [ ] P18-234 Speed of local plans, found with S-9 (user instructions, 300000 orders; PostgreSQL with assertions): the scan below
  `ORDER BY ... LIMIT 5` of `SELECT *` decodes all columns of each row, PostgreSQL only up to the sort key (1555 against 600 million);
  `count(DISTINCT)` over a sort 4291 against 1134 million, most of it in the comparisons of the sort [PFDW-R16]

- [x] P18-236 (done) A recovery target in the WAL already in pg_wal was ignored by a standby and refused with recovery.signal. All forms, actions and
  timelines as in PostgreSQL; design 21. Tests: TestPort_WALStartTarget (goopg and PostgreSQL), TestRecoveryStopsRules. A difference stays: with
  recovery.signal goopg takes connections only when it pauses at the target, not as soon as it is consistent [PFDW-R17]
- [x] P18-237 (done) A standby and archive recovery raised the minimum recovery point only at restartpoints; a killed standby answered queries before it
  had replayed what its pages held. It is raised before a group of records (at most 1 MB) is replayed, and must be on the target timeline's history;
  design 21. Tests: TestPort_WALStartMinRecoveryPoint (goopg and PostgreSQL), TestMinRecoveryPointGroup. Recorded only: BASE_BACKUP sends tablespaces
  behind pg_control (PostgreSQL before), so in a backup of a standby, or with -X fetch, their pages can be newer than its consistent point [PFDW-R17]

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

# Part two (P14 to P18)

Design: documents 10 to 14, order and owners in [document 15](docs/design/postgres-fdw/15-roadmap-part-two.md). The number says the document: P14 → 10, P15 → 11, P16 → 12, P17 → 13, P18 → 14.
Not planned: P15-17 (no entry below needs it). P17-13 is S-3b. P14-14 is part of P16-11.

- [x] P14-D Investigation, design documents 10 to 15, two independent agent reviews, revision
- [x] P14-0 Merge `after-embd-pfdw` (d7179d855) into `emb-pfdw`

## Goal: sharding with foreign partitions

Decision of the owner (2026-12-24), within what the original postgres_fdw can do: a table is
partitioned over several servers with foreign tables as partitions, tables that are joined are
placed together by the same key, and the planner uses that: one shard for a key, joins and
aggregates on the shards, shards in parallel, writes sent to them, one transaction over all.
Design: `docs/design/postgres-fdw/16-sharding.md`. The first comparison of 16 statements on
three shards with PostgreSQL 18.3 as coordinator: 6 have the same scans and Remote SQL as in
PostgreSQL (one shard for a key, top n, UPDATE of all or one shard, join with a small local
table); joins and aggregates are done above the Append, not per shard.

- [x] S-1 Design document 16 with acceptance statements and the limits of the original; review by an agent
- [x] S-2 `TestPort_PostgresFdwSharding`: coordinator goopg and PostgreSQL over the same shards, plans and results compared, list of differences; shards PostgreSQL and goopg
- [x] S-3 Joins per shard, also sent as a whole: inner, outer, semi, anti, n-way (P17-11)
- [x] S-4 Aggregates per shard, full and partial (P17-12); DISTINCT and ORDER BY ... LIMIT over them
- [x] S-3b Joins of tables with unequal bounds (P17-13, `partition_bounds_merge`), after S-4; a listed difference until then
- [x] S-5 UPDATE and DELETE with a join on the key (P17-10, P16-11)
- [x] S-6 (done; transition tables are P14-17) Placement: routing of INSERT and COPY in batches, rows moved by UPDATE of the key, same hash as PostgreSQL, ATTACH and DETACH, partitions on several levels
- [x] S-6 (done) Placement: routing of INSERT and COPY in batches, rows moved by UPDATE of the key, same hash as PostgreSQL, ATTACH and DETACH, partitions on several levels
  - [x] Compared with PostgreSQL as coordinator, 335 statements more (`fdwsharding/routing.sql`, design 16 §12): what is sent, batches, errors, moves, levels, defaults and prepared
    statements are the same; the hash is the same for 48 combinations of types
  - [x] `DETACH PARTITION ... CONCURRENTLY` ran inside a transaction block and beside a default partition and left no CHECK constraint; `FINALIZE` was ignored, and a plain DETACH completed
    an interrupted one. ATTACH and CREATE TABLE ... PARTITION OF scan nothing if the constraints of the table imply the bound, as `PartConstraintImpliedByRelConstraint`
  - [x] An UPDATE that would move a row into a foreign partition it also updates failed before the BEFORE DELETE trigger instead of after it; a bound of another kind than the
    table's was reported without its position; a syntax error in a failed transaction block was reported as the refusal of the block
  - [x] 150 scripts of random writes over local and foreign partitions, hash partitions below, triggers, batches of 1 to 5 rows: the same rows, answers and errors
- [x] S-7 Pruning at plan time, start and run time over foreign partitions, `= ANY`, joins with a pruned side
- [x] S-8 Transactions over several shards: snapshot of REPEATABLE READ, savepoints, `parallel_commit`, `parallel_abort`, errors and lost connections in each phase, as in the original (no two-phase commit)
- [x] S-9 Parallel shards: async Append with joins and aggregates; time of the statements against PostgreSQL as coordinator and against one server. Plans are the same in 19 statements; instructions in design 16 §10
- [x] S-10 User documentation: a sharded setup step by step, what is sent, limits
- [x] S-12 `bench/sharding`: forms of Q18 and Q12 that leave more to the shards, times against one server and against PostgreSQL as coordinator
- [x] S-16 (done) goopg builds for macOS and Linux on arm64 (`GOOS=darwin|linux GOARCH=arm64 go build ./cmd/goopg`); it has not run there yet
- [x] S-20 (done) `bench/sharding/demo_q18.sh`: Q18 at scale factor 1 on one machine and on two, with a measured split of the partitions
- [x] S-21 (done) `x = ANY (ARRAY(SELECT ...))` without outer references is sent with the array as a parameter, as by PostgreSQL; all rows were fetched
- [x] S-22 (done) An async scan waited for the answers to DECLARE CURSOR and CLOSE, partition after partition (design 16 §10a)
- [x] S-23 (done) The same for START TRANSACTION, one round trip for all servers; a dead cached connection is replaced when the answer is read
- [x] S-24 `x = ANY (ARRAY(SELECT ...))` is sent for text types, if the subquery has the default collation, and for an array of arrays; so is
  `x = (SELECT min(x) ...)`. The elements of an array that is a parameter or the result of an InitPlan are parsed once, and nine or more are
  looked up in a set, also for `<> ALL` (150000 rows and 54 elements: 1.6 s before, 0.08 s now, PostgreSQL 0.04 s)
- [x] S-25 (done) A CLOSE that failed was an error of the next statement on the connection, or of COMMIT, when other shards were committed already: nobody
  waited for the answer (S-22). An Append waits now for the answers of all its scans together, before the statement ends. CLOSE of a cursor, SQL and PL/pgSQL
  functions and sublinks dropped such an error, also of a scan that is not async. Test: two scenarios in fdwsharding/transactions.sql
- [x] S-17 (done) What compiles for macOS and arm64 but behaves otherwise; the round trips of Q18 and Q12 with the delay of a network. The last part: the EXPLAINs of remote estimates run on all servers at once (design 16 §10b); with 16 shards 4 ms away planning took 0.9 to 2 s, now 0.1 to 0.3 s
- [x] S-13 (done) Loading through goopg into goopg shards takes as long as into PostgreSQL shards (was 450 s against 91 s for the whole setup of the demo)
- [x] S-14 (done) goopg as a shard for Q18 and Q12: Q12 is as fast as with PostgreSQL shards; a shard chooses the joins of Q18 as PostgreSQL does with the same
  `work_mem`, 4MB or 512MB; the grouped view takes fewer instructions than in PostgreSQL (286 against 348 million for one of 16 shards, design 16 §11). Times were not taken again, the host was busy
- [x] S-15 (done) Q18 as written on the coordinator: 5.1 G instead of 12.0 G instructions for 1.2 million fetched rows of scale factor 0.2
- [x] S-18 (done) Memory and spilling of Q18 at scale factor 1, on shard and coordinator
- [x] S-19 (design: 16-sharding.md §13; INSERT ... SELECT, CREATE TABLE AS and REFRESH write one record per row in PostgreSQL too) COPY FROM wrote one WAL record per row, PostgreSQL one per page (`heap_multi_insert`, XLOG_HEAP2_MULTI_INSERT): 2.5
  of the 12.1 G instructions of a COPY of 400000 rows of lineitem, and the larger part of its WAL
- [x] S-11 (done) Custom plans for prepared statements as in `plancache.c` (design 16 §9): a prepared join with `key = $1` asks one shard; plans and the
  counters of `pg_prepared_statements` are those of PostgreSQL for a skewed and an even table. Regress `plancache` differs only where
  `CREATE SCHEMA s CREATE TABLE t` does not create the table (M0134-0115)

## Order from 2026-12-24 on: postgres_fdw as the original first

Decision of the owner: that postgres_fdw behaves as the original comes first. Defects of
user rights are recorded here and come later. The measure is the list of answers that
differ in upstream's regression test (`internal/testport/testdata/fdwupstream`): 243
statements at 79d9d5008, 232 on wave 3, 223 with the work on types. In this order:

1. Answers that differ: `opclass` (P15-10, P16-48), `cteorder` (P14-15), `typeschema`
   (P14-16), `wholerow` (P18-9), `ddl` (P14-9), `activity` (P15-13), `order`, `textsearch`
   (P15-14 to P15-16); TRUNCATE order and ANALYZE of foreign tables.
2. What is sent or computed: `partitionwise` (P17-11, P17-12), `inherit` (P17-10),
   `epq`, `dmljoin`, `lock`, `rowmark` (P16-11), `join`, `param`, `equivalence`, `sort`,
   `limit` (P16-15, P16-46), `aggregate`, `group` (P16-18).
3. `output`, `columns`, `names`, `rtindex` (P18-6 to P18-12): 190 of the plans.
4. Later: rights (P14-59, P14-60, P14-79, P16-34 to P16-36, P16-21), autovacuum (P14-67),
   TOAST (P14-66), rules (P14-72, P16-26), standby (P14-73), DDL cost (P14-74), and all else.

Data that is loaded now can be made again: no upgrade notes, recovery tools or code for
data directories of older versions (P14-22 and the like come last).

## Wave 1 — damaged data, wrong rows

- [x] P15-0 First. Interrupted lock waits: a) ON CONFLICT (one line), b) the other sites
- [x] P14-1 `heapTupleUpdateStatus` at every stamp, each caller with its column of the table; moved and deleted rows; lost updates and second match in UPDATE ... FROM; self-referencing foreign key (§2)
- [x] P17-1 UPDATE/DELETE: grandchildren, dropped errors, `tableoid` of FROM items, false ambiguity (§2)
- [x] P14-20 Rewrites into a new file: a) helpers, TRUNCATE, ALTER TYPE with its indexes, REFRESH, index tablespace; b) DROP COLUMN page by page; c) ADD COLUMN with values for old rows; locks and replanning (§16)
- [x] P14-2 Renumber attributes in all catalogs at DROP COLUMN; damaged indexes marked at load (§3)
- [x] P14-3 Schema names exact (§5.1)
- [x] P14-4 pg_trigger rows and reload; rule for RI rows; indexes of partitioned tables reloaded, incomplete ones invalid; `TestCatalogRestartParity` (§4, §9)
- [x] P16-1 Tests of §10 with a list of known failures; the generator
- [x] P16-2 Small wrong results, in this order: levels of outer references below a nested loop (2.0), the value map (2.10), NULL in ANY/ALL (2.3), `walkExprTree` (2.2), upper Vars and leftover conditions of ANY (2.8), volatile keys (2.7), OR clauses (2.4), gate of `keepWrittenSides` (2.6)
- [x] P16-3 Panics (2.9); a panic in planning becomes an error
- [x] P16-6 `tableoid` of a missing row (§4)
- [x] P15-3 Report swallowed errors; the guard; lazy COALESCE; EXISTS
- [x] P15-4a Domains in DML: checks of base domains, exact IN, errors in checks reported
- [x] P17-2a Refusal of partitions that cannot be read; package `partition`: typed key and bounds, `Describe`, `Route`, `CheckNewBound`; key by attribute number; bounds evaluated at CREATE, old text read and repaired; broken bounds (§3)
- [x] P17-2b Partition constraint for rows that name a partition, for ATTACH and for a new partition beside a default; `get_qual_from_partbound`; DETAIL (§3)
- [x] P17-2c PostgreSQL's form of bounds and keys: nodes, writer, reader, `pg_get_expr`, `pg_partitioned_table`. New hash tables keep the old form until P17-3, and hash tables of PostgreSQL stay refused for changes (§3)
- [x] P17-2d `goopg check-partitions` with `--move` and `--convert` for RANGE and LIST; WARNING at the start; query and statement in the guide, release note (§3)
- [x] P17-3 PostgreSQL's partition hash for all types, used by tables in the new form; new hash tables get it; hash in `--convert` (§3)
- [x] P18-2 Proof of uniqueness: immediate, family, inheritance (§5.1)
- [x] P18-1 Evaluation place: `TargetRef`, Projects below Sort and Limit, ProjectSet (§3)
- [x] G-W1 Gate of the wave: full gates, instruction counts of TPC-DS and pgbench against the state before, difference lists.
  Result: all testport tests, units, postmaster, initdb; TPC-H spotcheck (Q12=2, Q13=35) and TPC-DS SF0.25 (99 of 99 with the oracle's rows and checksums); TPC-H and TPC-DS results and plans as before the wave, instructions 629.3 → 629.8 G and 924.0 → 923.1 G. pgbench, instructions per transaction: simple protocol +4 to +11 % before `d7f1c26ac`, `-S` +5.6 % after it (permission checks, `LockPlan`); extended and prepared between −5 and +10 %, one run each on a loaded host.
  Fails as before the wave: `TestPort_Scripts010Clusterdb` (needs a database named like the user), `TestPort_PgWaldump001BasicServerTier`, `TestPgWaldumpHeapRecordsCarryVMCleared`; `TestE2E_FailoverPGtoGoopg` passes only with TMPDIR on a disk; `TestE2E_GoopgStandbyRestoresFromArchive` fails now and then (P14-30).

## Wave 2 — foundations

- [x] P14-7 Locking clauses: a) errors, b) partitioned tables, with the junk columns `tableoid` and `ctid`, c) recheck of copied rows (§10)
- [x] P14-10 OLD/NEW without a row; `RETURNING WITH` (§11)
- [x] P14-5 Trigger clones; leaf's triggers everywhere; missing clones made at load; run-time and plan-time merging deleted (§9)
- [x] P14-24a Replay writes a page image, and initialises a page, without reading the old page: a page torn by a crash kept the server from starting
- [x] P14-25 `TestPort_Subscription013Partition` fails now and then ("update/delete target row is missing in tab2_1", 2 of 29 runs on a477e3910, 0 of 28 on c47eb4acd): the conflicts are detected and logged, but not yet in the log when the publisher already shows the position as replayed. Find out whether the apply worker reports a position before it has applied it. The test prints both logs when it fails Seen again on 835e24445: both conflicts are in the log file, but the test read nothing after its offset. `TestPort_Recovery002ArchivingFull` failed once in the same way ("recovery_end_command failure" not seen). The test now prints offset, size and read error. Also with a PG publisher (1 run). To be settled: does a subscriber ever report flush/replay beyond what it applied (lost transactions after a crash), or is only the log read too early. Settled: the harness copied the log through a pipe, late; the server writes it itself now (68870ffa7). A test holds the apply and kills the subscriber: nothing is confirmed early (c06e2216c, comes with P14-24b)
- [x] P14-27 Concurrent `SELECT ... FOR UPDATE` + `UPDATE` of one row (5 clients or more, no restart): committed updates are lost, FOR UPDATE returns no row, the row is no longer found through its primary key and the same key can be inserted again. Also before wave 1. First of all. Found on the way: VACUUM cuts off tail pages without a second look; statements through a partitioned parent take no lock on the partition, so VACUUM or TRUNCATE run beside them (a row was lost)
- [ ] P14-31 [recorded: ledger PFDW-R2] `pg_constraint.conkey` is empty for CHECK constraints; their expressions are saved as written, not as PostgreSQL deparses them
- [x] P14-32 DROP TABLE and CREATE INDEX outside a transaction block do not wait for open writers; DETACH and DROP of a partition do not lock the parent, so others see them before COMMIT
- [x] P14-33 A transaction begun by the server itself (VACUUM, ANALYZE, login check, apply worker) can take the proc array slot of an idle connection; the transaction that ends first then ends the other one: aborted work can count as committed, needed rows are pruned, COMMIT fails with `mvcc: unknown transaction`.
- [ ] P14-35 [recorded: ledger PFDW-R7] `max_connections` has no effect; the only limit is the number of proc array slots
- [x] P14-36 Apply workers write without the visibility map set: a changed page may keep its all-visible bit, so index-only scans on the subscriber could return wrong rows (from reading, to be proved)
- [ ] P14-38 [recorded: ledger M0146-0161] Lost at a restart: default privileges, privileges on parameters, `ALTER VIEW SET (security_barrier)` (all with P16-35), user-defined base types; comments and casts done
- [x] P14-39 `CREATE DATABASE ... TEMPLATE postgres` gives a database without the tables of postgres and says nothing
- [ ] P14-50 [recorded: ledger M0149-0001h1; left: the NOTICE counts 2 of 3 objects] DROP SCHEMA ignores aggregates and leaves sequences behind with CASCADE; its DETAIL lacks the schema names
- [ ] P14-37 [recorded: ledger PFDW-R5] Heap `t_ctid` has the halves of the block number in the wrong order; stale HEAP_HOT_UPDATED; no decoding of non-HOT updates from a PostgreSQL primary; `wal_receiver_status_interval` ignored; per-role settings not applied to workers; `autovacuum_naptime = 1s` rejected
- [x] P14-40 USAGE on a schema is not checked: a role with a privilege on the object can use it without USAGE on its schema (PostgreSQL: 42501, and the schema is skipped in the search path)
- [x] P14-41 A GRANT on a column by a superuser stores the superuser as grantor, not the table's owner; `ALTER ... OWNER TO` does not adapt attacl
- [x] P14-42 `SELECT *` in a view is not fixed at creation: the view fails after ADD COLUMN on its table (with P16-33)
- [x] P14-43 The inner side of a semi or anti join has no row mark: after waiting for a concurrent change, `UPDATE ... WHERE a IN (SELECT ...)` and `SELECT ... WHERE EXISTS (...) FOR UPDATE` keep a row that PostgreSQL drops
- [x] P14-44 "short read at block" once in regress btree_index (COPY into a new table) under heavy load; not reproduced in 7 runs
- [x] P14-45 A WAL segment that is needed at once gets its final name before it is filled; temporary segments stay after a crash
- [x] P14-46 Renaming a type or domain leaves the old name in the columns; the next ALTER TABLE stores them as text (fixed on pfdw2-ddl, to be merged)
- [x] P14-47 Names without a schema in views, defaults, checks, policies and other stored expressions are looked up in the search path of the session that runs them, not fixed at creation: a view can return the rows of another table with its owner's rights, and foreign functions can run with the caller's rights (with P14-42)
- [ ] P14-48 [recorded: ledger PFDW-R2; left: information_schema.tables, ROWS FROM with a schema] Functions, aggregates, enum and composite types outside of the search path are found without a schema; `pg_temp.x` and `information_schema.tables` do not exist; a function RETURNS SETOF s.t fails when called; PREPARE and CREATE FUNCTION do not check that tables exist; ROWS FROM drops the schema of a function
- [x] P14-49 A column of a composite type (`CREATE TABLE x(c t)`) has atttypid text in pg_attribute, so \d shows text
- [x] P14-51 (closed 2026-12-28: the cases below give the answers of PostgreSQL) DROP FUNCTION ignores the operators that use the function (without CASCADE no error, with it they are left): every later use of an operator of that name fails with 0A000
- [x] P14-52 A sequence goes on 32 values later after a clean stop
- [x] P14-53 The walsender filters changes by the publications as they are when it decodes, not as they were at the change: after ALTER PUBLICATION, rows that the subscriber had not received yet are lost, or rows of other tables are sent
- [x] P14-59 (closed 2026-12-28: the cases below give the answers of PostgreSQL) DROP OWNED drops a function but leaves the operators that use it; CREATE FUNCTION does not check the operators in a SQL body
- [ ] P14-60 [recorded: ledger PFDW-R9] A view with `pg_relation_size('s.t')` asks the reader for USAGE on s
- [x] P14-61 After `ALTER SCHEMA ... RENAME`, the CHECK and the default of the schema's domains are not used for columns until the next restart: violating values are stored
- [x] P14-63 (closed 2026-12-28: the cases below give the answers of PostgreSQL) The registry of user aggregates has one entry per name: CREATE AGGREGATE replaces an aggregate of this name in any schema and database without an error, also another user's; overloads replace each other
- [x] P14-64 A function made in pg_temp stays after the session, and is in pg_catalog after a restart: another user's unqualified call runs it with their rights
- [x] P14-65 An ordinary role could store superuser-only parameters for itself (`ALTER ROLE joe SET session_replication_role`), which were in effect after its next login
- [x] P14-71 (closed 2026-12-28: the cases below give the answers of PostgreSQL) The function of a user cast is never called: `x::t` gives the value unchanged or fails; INSERT accepts a composite of another type without a cast; `$1.x` in SQL functions is a syntax error
- [ ] P14-72 [recorded: ledger M0134-0065; an INSERT into a table with an INSERT rule is refused now (0A000), base ignored the rule] Rules are stored and dumped but not applied to statements; no pg_rules, pg_policies; `DROP TABLE CASCADE` keeps rules of other tables that read it
- [ ] P14-73 [recorded: ledger PFDW-R5] A running standby does not see ALTER and RENAME of known tables, nor new columns, views and indexes, until it is restarted
- [ ] P14-74 [recorded: ledger PFDW-R4] The time of CREATE TABLE and ALTER TABLE grows with the number of tables (3000 CREATE TABLE: 281 s)
- [ ] P14-75 [recorded: ledger M0149-0001g; left: pg_views] `xmax` in SELECT is not supported; pg_views and row_to_json are missing; ANALYZE and VACUUM ignore ONLY for the children
- [x] P14-76 A role can take over another user's function: ALTER FUNCTION without a schema looks the name up twice, also outside the search path
- [x] P14-77 (closed 2026-12-28: the cases below give the answers of PostgreSQL) After ALTER TYPE ... RENAME, casts and functions with the type fail: their registries have the names of types as keys
- [ ] P14-78 [recorded: ledger PFDW-R2; left: DROP CAST while a view uses the cast (0A000)] DROP FUNCTION does not see indexes, defaults, generated columns and CHECK constraints that call the function; DROP CAST is refused while a view uses the cast
- [ ] P14-79 [recorded: ledger PFDW-R2] CREATE COLLATION, CONVERSION and TEXT SEARCH objects without a schema go to public, not to the first schema of search_path; ALTER and DROP OPERATOR look the name up twice
- [x] P14-80 After a restart, out-of-line values in databases other than postgres get chunk ids that are in use: a row reads the value of an older row
- [x] P14-88 Arrays, numeric, tsvector, ranges and composites are never stored out of line: a value above 8 kB fails with "not enough free space in page"
- [ ] P14-86 [recorded: ledger PFDW-R9] (rights, later) ALTER OPERATOR ... OWNER TO and SET SCHEMA report success and do nothing
- [ ] P14-81 [recorded: ledger PFDW-R9] (rights, later) DROP and ALTER OPERATOR of a role that owns nothing work on another role's operator: name of a built-in one, or an older operator of the attacker on the search path
- [x] P14-83 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `BEGIN; DROP TABLE p; ALTER TABLE p_new RENAME TO p;` fails with 42P07
- [ ] P14-84 [recorded: ledger PFDW-R5] (later) EXCLUDE constraints with operators other than btree `=` and box `&&` are accepted and never checked, nor are those of a directory made by PostgreSQL; half a fix, with P14-22c, P14-22d and P14-5, on branch p22c
- [x] P14-85 A bitmap heap scan compares enums by their text, does not fetch out-of-line values and leaves out rows that it cannot decode; ON UPDATE CASCADE compares TOAST pointers and changes rows of other keys
- [ ] P14-87 [recorded: ledger PFDW-R5] (first part done, design 22) Reading an out-of-line value scanned the whole TOAST relation. Left: an index on an enum column is not used for `e > 'z'`; elements of enum arrays compare as text; no index-only scan over INCLUDE columns; `goopg stop` leaves a server whose query does not end
- [ ] P14-82 [recorded: ledger PFDW-R5] (first part done, design 22) The first large INSERT after a start scanned the TOAST relation; no SELECT from pg_toast tables. Left, not checked again: a row whose large value cannot be read can be neither updated nor deleted; pg_read_file
- [x] P14-66 TOAST values of deleted and updated rows are never removed (done with P17-131, design 22)
- [x] P14-67 Autovacuum works in the database postgres only and does not clean index entries
- [ ] P14-68 [recorded: ledger PFDW-R6; the UPDATE with IN and the MERGE that were run are right without concurrent writes; EXPLAIN of MERGE lacks the SubPlan] UPDATE and DELETE with IN or EXISTS evaluate the subquery again in the recheck and can change a row that PostgreSQL leaves; MERGE has no row marks for subqueries; UNION ALL members without the join condition are checked against the old row
- [ ] P14-69 [recorded: ledger PFDW-R5; DROP and TRUNCATE are refused now; the rest was not run] A table with pending events of deferred foreign keys can be dropped, truncated or rewritten; the truncation lock of VACUUM is not in the WAL for standbys; a rollback flushes the WAL
- [ ] P14-70 [recorded: ledger M-NIGHTLY AI-20261020-013101-002; left: pg_isolation_test_session_is_blocked; that LIMIT below FOR UPDATE locks only its rows was not run] `(SELECT ...) LIMIT n FOR UPDATE` locks all rows; `NEW."Col"` in SQL of triggers is not replaced; `SELECT * FROM f()` of a composite type gives one column; `pg_isolation_test_session_is_blocked` cannot be called
- [x] P14-54 The histories of relations and publications for logical decoding (relhistory.go) do not survive a restart of the publisher
- [x] P14-55 `ALTER FUNCTION f(int) OWNER TO` or `SET SCHEMA` takes any of several functions of this name and these arguments, not the one on the search path
- [x] P14-56 The checks of USAGE cost an ordinary role 17 % more instructions per simple query, 10 % extended
- [x] P14-57 ALTER ROLE ... RENAME leaves owners and privileges under the old name: the renamed role loses them, and the next role of the old name gets them
- [x] P14-58 `ALTER MATERIALIZED VIEW ... RENAME` reports success and does nothing
- [x] P14-62 An UPDATE or DELETE that waited for a non-HOT update of the row could change nothing and report success (about 1 of 50000 with 25 clients on one row)
- [x] P14-34 relfrozenxid and relminmxid are not durable; VACUUM does not freeze or truncate multixacts, so pg_multixact (P14-26) only grows
- [x] P14-30 A standby that fetches a partly copied segment from the archive stops restoring until it is restarted; PostgreSQL retries. This made `TestPort_Recovery002ArchivingFull` fail, not the late log. Done in 789c51c2d, comes with P14-24b
- [x] P14-29 The logical replication apply worker takes no relation lock (M0149-0110): VACUUM can cut off pages it writes to, so replicated rows can be lost
- [x] P14-28 Wrong data written, found by TestDMLRestartParity: INSTEAD OF triggers of views are ignored and the base table is written; GENERATED ALWAYS identity columns accept values (428C9), OVERRIDING is a syntax error; `UPDATE view SET c = DEFAULT` stores NULL, a domain's DEFAULT is ignored
- [x] P14-26 Durable pg_multixact: a committed row can disappear after a restart (UPDATE of another column in one session, FOR KEY SHARE by a second, ROLLBACK of the first, restart), since the members of a MultiXactId are only in memory (ledger M0131-S24). Then the KEY SHARE lock of foreign key checks — first part done: a row whose MultiXactId is unknown after a restart is repaired or shown at the first start. Open: the WAL and files of multixacts (3d1252282 on pfdw3-multi)
- [x] P14-24b The first change of a page after a checkpoint carries its image in the same record; goopg writes the change first and the image after it, so a torn page still fails (heap insert, update, delete, lock; B-tree). Test that tears every page changed since the redo point
- [x] P15-18 Generated columns: wrong values of functions, operators and casts; INSERT into a domain over an array; enums compared as text in the conditions of UPDATE, DELETE, MERGE, ON CONFLICT and in GROUP BY
- [x] P15-19 Found with it: numeric `sqrt`, `exp`, `ln`, `log`, `power`, `trunc` and others with the precision of numeric.c, `lower`/`upper` of ranges, `array_agg(DISTINCT x)` by value, `-0`, enums in PL/pgSQL
- [x] P15-20 Missing functions and operators (`jsonb_set`, `jsonb_typeof`, `isempty`, `host`, `width_bucket`, `to_json`, jsonb `?` and `-`, multiranges, ...); non-immutable casts accepted in generated columns; `IF CASE ... END THEN` in PL/pgSQL; `round`/`ceil`/`floor`/`trunc`/`sign` of an integer are double precision; `div`, `cbrt`; `regtype` and other reg types as arguments of `concat`, `concat_ws`, `format` print their number
- [x] P14-23 `ALTER COLUMN` SET EXPRESSION, DROP EXPRESSION and the identity options do nothing but report success
- [x] P14-22a, P14-22b Catalogs that PostgreSQL can read: indexes on catalogs, pg_constraint and pg_depend rows of tables
- [ ] P14-22 [recorded: ledger PFDW-R5] Data directories made by PostgreSQL: tables with dropped columns (`attisdropped`; refused with 0A000 now), INCLUDE indexes written without their columns, indexes that goopg cannot load and does not maintain but PostgreSQL trusts (22c, 22d are left)
- [x] P14-21 Temporary tables in a name space of their own: a temporary table hides the permanent one of the same name from other sessions
- [ ] P14-6 [recorded: ledger PFDW-R2] ACL maps keyed by database and OID; `...AllDBs` lookups removed (§6)
- [ ] P14-8 [recorded: ledger M0146-0161] Remaining lost objects: default and parameter ACLs; CREATE ROLE undone (§4, §8); rules, comments, languages, casts and sequence values done
- [x] P16-4 (sublinks in ON of outer joins) Sublinks get their arguments before quals are placed, and correlation is replaced in the body before the body is planned, as `SS_replace_correlation_vars` does (2.1)
- [x] P16-5 Relids of pulled conditions, semijoins and constants (four cases); self-joins (2.4, 2.5); foreign-only versions deleted
- [x] P16-9 Aggregate levels (§5)
- [x] P16-4a Found with it: merged column of FULL JOIN USING, aliases of CTE references, `LIKE ANY/ALL (SELECT …)`, one list of volatile builtins, no system columns on system views
- [x] P16-19 Small wrong results: `int = ANY (SELECT text)` false instead of 42883, negative LIMIT from an outer row ignored, `name`/`text LIKE char(n)`, DISTINCT ON with expressions, `whole_row IN (SELECT whole_row …)`; missing errors: FOR UPDATE on a nullable side, ambiguous ORDER BY names; wrong errors: `ARRAY(SELECT …) = ARRAY[…]`, `VALUES … ORDER BY column1+1`, DISTINCT ON of a sublink
- [ ] P16-20 [recorded: ledger M0149-0001h1a81a; left: pg_get_viewdef] `pg_temp` functions survive a restart; `row_to_json` and `information_schema.tables` are missing; `pg_get_viewdef` prints raw text for some views
- [x] P15-1a Move `rexpr` to `internal/rexpr`
- [x] P15-1b Split off `internal/parser/parsefunc`; selection over types; adapters instead of the `ResolveOperator` hook
- [x] P15-2 Static function resolution: a) names in the grammar, b) resolver, comparison run, c) switch, OID in the executor, `search_path` of atomic bodies
- [x] P15-4b `CoerceToDomain` for casts, arguments and results; the check in text input
- [x] P15-4c Error fields schema, table, column, data type, constraint
- [x] P15-8 `OutputText`: a) function and wire, b) other boundaries, c) canonical arrays and records, reg*, d) reg* input, with the shippability of reg* constants
- [x] P17-4 Pruning at planning, all strategies and levels, `enable_partition_pruning`; `partitionExcluded` replaced (§4)
- [x] P17-5 Pruning at run time, initial and exec, "Subplans Removed" (§4)
- [x] P17-6 `predtest.go`, `relExcludedByConstraints`, `constraint_exclusion`; contradicting constants in classes (§5)
- [x] P18-4 `levelNeeds` from resolved expressions; `foreignNeed` replaced (§6)
- [x] P18-5a Computed outputs of a subquery that nobody reads are not computed (§4)
- [ ] P18-5b [recorded: ledger PFDW-R3] The rest, before the subquery is planned (plain columns, index-only scans, UNION ALL members, several levels): unused outputs of subqueries and inlined CTEs (§4)
- [x] G-W2 Gate of the wave: full gates, instruction counts of TPC-DS and pgbench against the state before, difference lists.
  Result: all testport tests (784), units, postmaster, initdb; TPC-H spotcheck and TPC-DS SF0.25 (oracle's rows and checksums). TPC-H and TPC-DS results and plans as before the wave, instructions 629 → 626 G (22 queries; Q19 measured again alone) and 924.0 → 921.3 G. pgbench, instructions per transaction: −1 to +7 % (P16-47).
  Fails as before the wave: `TestPort_Scripts010Clusterdb`; `TestTPCHScaleLoadAndQueryRun`, Q20 only (time limit of 20 minutes): its tables have no indexes, and the correlated SubPlan reads lineitem for each row, with the same plan before and after the wave. The replication tests ran before the last four fixes (`f41ee99df`, `9b175e790`, `b265a039b`, `71c3ad326`).

## Wave 3 — plans and lists

- [x] P14-11 System columns (§11)
- [x] P14-12 Column names exact, then aliases, CTEs, windows (§5.2, 5.3)
- [ ] P14-13 [recorded: ledger PFDW-R2] Dependencies through one engine; DROP FUNCTION, OPERATOR, COLUMN, TYPE (§7)
- [x] P16-7 Join tree instead of the chain, USING alias, reduction at every depth (§3); `targetJoinsSafe` deleted (§6)
- [x] P16-8 One conversion of EXISTS and IN; lateral bodies; the legacy one deleted
- [x] P16-10 FULL joins in the search, 0A000 when no path exists; identity 3 for outer joins; tie order (§8)
- [x] P16-13 Constants, gates on outer rows, HAVING (§7)
- [ ] P15-5 [recorded: ledger PFDW-R1; the assignments that were run are right] Assignment coercion at parse analysis, its messages, FROM name errors; the row check of domains goes; what a shared plan may hold: IntervalStyle in input and key, no storing with `'now'`
- [ ] P15-6a [recorded: ledger PFDW-R1] One simplifier in the core, without parameters
- [ ] P15-6b [recorded: ledger PFDW-R1] Bound parameters, after which `boundParams` and the folding in `rexpr` are removed; exempt class; `choose_custom_plan` with counters; Parse and Describe without a plan
- [ ] P15-7a [recorded: ledger PFDW-R1; the case that was run is inlined] Inline scalar functions; `InlinedFunctions`, the EXECUTE check at each use of a stored plan
- [ ] P15-7b [recorded: ledger PFDW-R1; the case that was run is inlined] Inline set-returning functions
- [x] P15-12 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Whole-row values: record_in, CONTEXT, `record_eq`/`record_cmp`
- [x] P17-9 An operator that can rescan itself is not cached by a nested loop (§7)
- [x] P17-7 Appends: flattening, Merge Append for every appendrel, foreign members with their own context, parameterized members (§7)
- [x] P18-3 Inner Unique in nodes and EXPLAIN, then `Memoize.SingleRow` and early stop in the executor (§5)
- [x] P18-6 `PlanTargets`, Hash Output, joins, sorts, scans (§7)
- [x] P18-7a Lists of SELECT with VALUES, aggregates, windows, and of INSERT; one writer for text and JSON (§7, §9)
- [ ] P18-8 [recorded: ledger PFDW-R3] Reltarget and order handed to the wrapper; repeated group key (§6)
- [ ] P18-10 [recorded: ledger PFDW-R3] Range-table numbers when allocated (§8)
- [ ] G-W3 [recorded: ledger PFDW-R3] Gate of the wave: full gates, instruction counts of TPC-DS and pgbench against the state before, difference lists

## Wave 4 — UPDATE and DELETE as joins, partitionwise plans

- [ ] P16-11 [recorded: ledger PFDW-R3; EXPLAIN of UPDATE and DELETE with a join is as in PostgreSQL] `ModifyTable` for a plain local target (§6); includes P14-14, recheck as in document 10 §13; the node keeps the projection of NEW
- [x] P16-12 (done) MERGE joined the target and the source with nested loops in the executor, one evaluation of ON for each pair: 8000 rows of the source and 20000 of the target took 32 s (PostgreSQL 65 ms), now 0.2 s. The planner makes the join of transform_MERGE_to_join and the executor streams it, as UPDATE and DELETE; RETURNING comes in the order of the join, EXPLAIN shows the plan, and partitions are pruned. Also new: the errors for an unreachable WHEN clause, for one name of target and source, for window functions in WHEN conditions and for merge_action() elsewhere. Tests: tables/merge_join.
- [x] P17-167 (done) `UPDATE v ... FROM (SELECT DISTINCT ...) s WHERE s.a = v.x` and DELETE ... USING through a view of a foreign table failed with "missing FROM-clause entry": the conditions that are moved into subqueries did not know the view's names. Test: foreign/change_view_subquery.
- [x] P17-168 (done) `TABLESAMPLE bernoulli (t.p)` in a LATERAL subquery or a sublink failed with "missing FROM-clause entry"; EXPLAIN printed the filter of a function scan with its prefix (`g.g`) and aliases of subqueries and functions without quotes. Test: tables/sample_parameters.
- [ ] P17-166 [recorded: ledger PFDW-R6] MERGE, left by P16-12: EXPLAIN shows the name of a view for its table; EXPLAIN VERBOSE lists the columns of the source in another order and not for each node; row security policies are not applied to the actions (permissions: recorded only); `MERGE INTO t AS x (a)` is accepted; a source that names the target has the error without DETAIL.
- [x] P17-170 (done) UPDATE ... FROM and DELETE ... USING on a view of a local or partitioned table joined by nested loops in the executor. They are planned as for a table. Test: tables/view_changes_joined.
- [x] P17-169 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A reference to an item of the same FROM list that is not visible: goopg says "missing FROM-clause entry", PostgreSQL "invalid reference to FROM-clause entry" with DETAIL ("There is an entry for table ..., but it cannot be referenced from this part of the query.", for columns "There is a column named ...") and the hint about LATERAL (errorMissingRTE, errorMissingColumn).
- [x] P17-171 (done) `(q.s).d` and `(q.s).*` where s is the row of a table in a subquery that is pulled up: 42703 or 42P01. Tests: types/fields_of_row_columns, tables/merge_row_values.
- [x] P17-172 (done) A field of a record that a subquery, a WITH query, a set operation or a function with OUT parameters returns: `(x.r).f2 FROM (SELECT row(a, d) r ...) x` failed with "could not identify column", `(x.r).*` with "record type has not been registered", and row_to_json of it with "fields are not known". Test: types/fields_of_records.
- [x] P17-177 (done) `coalesce(t2.v, t1.id) IN (SELECT 7 FROM a FULL JOIN b ...)` above `t1 LEFT JOIN t2` failed with "createPlan: join filter references binding column", local and foreign: a join below did not return the value of the subquery, which has no name in the statement. Test: tables/sublink_value_above_outer_join.
- [x] P17-194 (done, was a second P17-185) "createPlan: join filter references binding column" for EXISTS whose body reads the whole row of a view with an outer join: the inner side was an index-only scan without the columns of the row. Test: tables/sublink_whole_row_index_only.
- [x] P17-195 (done, was a second P17-186) "createPlan: a lateral leaf reads column ..., which the outer side does not have" for a CTE in the body of a LATERAL subquery that reads the outer query within a subquery of its FROM list. Test: tables/lateral_cte_nested_outer.
- [ ] P17-178 [recorded: ledger PFDW-R3] Plans and texts only, seen with P17-177: a constant that a subquery with a FULL JOIN returns stays a column of it, PostgreSQL puts the constant into the condition; EXPLAIN names a column of `a t1` as that of `a t3` if both are the same partitioned table. Verbose EXPLAIN prints another column of the same table for a member of UNION ALL (`select qq from (select t1.id from (select id x, id, 1 from c union all select id, k, id from c) t1 where x = x offset 0) qq`).
- [ ] P17-193 [recorded: ledger PFDW-R1] (was a second P17-183; rows done, test tables/row_without_columns) The whole row of a relation without columns was NULL and `count(q)` 0, PostgreSQL gives `()`. Left: on the nullable side of an outer join it is NULL also with a partner, because nothing tells the two apart.
- [ ] P17-176 [recorded: ledger PFDW-R1] Records, left by P17-172, no wrong rows: goopg finds the fields also where PostgreSQL refuses them (records of VALUES, of GROUP BY, of the recursive part of WITH, and those within a record); a function that returns SETOF record without a column list fails with another message; pg_get_viewdef of `(q.s).d` shows the text as written.
- [x] P17-174 (done) INSERT and MERGE check the WITH CHECK OPTION of a view after the unique indexes, as ExecInsert does; the errors of a duplicate key have no position. Test: tables/view_check_after_indexes.
- [x] P17-175 (done) COPY FROM STDIN into a view, materialized view or sequence was refused before the client was asked for the data, so that psql sent the lines of data as statements. It also comes after the checks of the columns and options now. Test: tables/copy_refused. (COPY FROM a file that does not exist reports the kind of the relation first.)
- [x] P15-36 `timestamptz` compared with `timestamp` or `date` ignored the time zone of the session
- [x] P15-37 float4 compared with float8 or a numeric constant was equal where PostgreSQL's is not
- [x] P15-38 A bpchar parameter with trailing blanks found nothing
- [x] P15-39 Aggregates of float4 and float8 compute with decimals and round to 15 digits
- [x] P15-40 A cast or assignment of float4 or float8 to numeric kept 17 digits (PostgreSQL 15 and 6); float8 2.5 assigned to an integer gave 3 instead of 2
- [x] P15-42 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL has no FOREACH and no EXECUTE ... INTO with several targets; `DO` fails for a variable declared `r text := ''`
- [x] P15-43 `int[] = array[1,2]` failed with "operator does not exist: integer = int8[]"
- [x] P16-77 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A condition `a = '{1,2}'` on an `int[]` column with an index does not use the index; PREPARE of a comparison without an operator fails at EXECUTE only
- [x] P15-51 (done) A literal that is not valid for the type of the other side of a comparison raises no error and is compared as text: `DELETE FROM t WHERE id <> 'x'` deletes every row
- [x] P15-57 (done) The branches of UNION, INTERSECT and EXCEPT were compared without a conversion to their common type: `text UNION char(n)` kept duplicates, `date UNION integer` was no error; the same for WITH RECURSIVE
- [x] P15-58 (done) An EXISTS inside IN or = ANY took the table of the outer query if both have the same name: rows were missing
- [x] P15-59 (done) A merge LEFT or ANTI join returned the rows with a NULL in a key at the end: wrong ORDER BY, groups returned twice
- [x] P15-62 (done) DROP DATABASE and ALTER DATABASE SET TABLESPACE refused at once a database whose last session was just ending; they wait up to 5 s, and CREATE DATABASE refuses any template in use
- [x] P18-13 (done) A foreign join below a local join lost its ORDER BY, and a column that only a derived equality reads was fetched as NULL (found by random statements)
- [x] P18-14 (done) `TestPort_PostgresFdwRandomQueries`: random statements over local, foreign and partitioned foreign tables, compared with PostgreSQL (`GOOPG_RANDOM_QUERIES=<first seed>:<number>`)
- [x] P18-15 (done) A window function above a semijoin or a right join read other columns
- [x] P18-16 (done) `a IS DISTINCT FROM b + 1` and other expressions on the right were syntax errors
- [x] P18-17 (done) DISTINCT ON with an expression of the select list was refused with ORDER BY
- [x] P18-18 (done) UPDATE of a partitioned table ran an uncorrelated subquery once for each foreign partition, which saw the rows changed before
- [x] P18-19 (done) The merged column of JOIN USING and NATURAL JOIN had the type of one side: `id / 2` of an integer and a numeric column divided integers
- [x] P18-20 (done) `GROUP BY t1.id, id` after `USING (id)` was refused
- [x] P18-21 (done) Conditions of a view inside of a subquery, and a hashed EXISTS with a class of several columns, compared columns that were not fetched
- [x] P18-22 (done) DELETE or UPDATE of a foreign table with a subquery over foreign tables in USING or FROM took a scan of the subquery for the target and changed nothing
- [x] P18-23 (done) A subquery with LATERAL in a condition sent as a parameter: "scan of foreign table was not planned"; LATERAL below a full join: "outer column ref out of range"
- [x] P18-24 (done) DELETE or UPDATE of a partitioned table with foreign partitions changed nothing if the plan had an Incremental Sort
- [x] P17-26 (done) DETACH PARTITION with an unqualified name silently did nothing; a missing table, schema or partition is an error now
- [x] P17-27 (done) ATTACH PARTITION in a transaction was put off to COMMIT, so the transaction's own rows went to the default partition; other sessions do not see it before COMMIT, neither in plans nor in `pg_inherits` and `pg_class`
- [x] P17-28 (done) A BEFORE UPDATE trigger of a foreign table saw the old value of a stored generated column in NEW; PostgreSQL has NULL there
- [x] P17-29 (done) EXECUTE of a query ignored `lock_timeout` and `statement_timeout` while it waited for a table lock
- [x] P17-30 (done) Untyped literals of bytea were read twice: `b = '\x5c5c'` found nothing or failed; also in LIKE, IN, `||`, position, overlay and trim
- [x] P17-31 (done) COALESCE, GREATEST, LEAST, ARRAY and CASE returned an untyped literal beside a value of bytea, uuid, jsonb, inet, a range, an array, an enum or a composite type as it was written and did not check it; RETURNING did so for interval and bytea
- [ ] P17-32 [recorded: ledger M0134-0070] (done: COALESCE, CASE, GREATEST, ARRAY and VALUES accepted values of types that do not match, such as uuid and inet or `text[]` and `int[]`; test types/common_type_errors) `standard_conforming_strings = off` has no effect
- [x] P17-33 Arrays with several dimensions or a lower bound other than 1 lost their shape when they were stored, sent in binary form, sliced, joined or read by a function
- [x] P17-34 (done) `array_sort`, `array_reverse`, `array_shuffle`, `array_sample`, `trim_array` and `width_bucket` over an array do not exist
- [x] P17-35 (done) An index built over updated rows named the wrong tuple of a HOT chain and led to other rows later. Indexes built before by CREATE INDEX or REINDEX after an UPDATE need `REINDEX DATABASE` once in each database
- [x] P17-36 (done) Two conditions of an outer join on one column of its inner side (`a LEFT JOIN b ON a.v = b.x AND a.k = b.x`): one of them was not checked in a nested loop
- [x] P17-37 (done) Two columns of a subquery, WITH query or VALUES with one type became the same parameter of a remote query
- [x] P17-38 (done) `lag`, `lead`, `first_value`, `last_value` and `nth_value` had the wrong type; a bigint above 2^53 was compared with a double precision without rounding
- [x] P17-39 (done, P14-99) `REINDEX CONCURRENTLY` loses rows that are written during the build, `REINDEX TABLE` of a partitioned table and `REINDEX SCHEMA` leave out the partitions
- [x] P17-40 (done) `a FULL JOIN b USING (k) RIGHT JOIN c USING (k)` can lose a condition when the FULL JOIN is reduced
- [x] P17-41 (done, P14-101) A btree index stores one spelling for equal values of `numeric` and `double precision` (1.0 and 1.00, 0 and -0); an index-only scan returns it for all of them
- [x] P17-42 (done) The length of the elements of `bit(n)[]` and `varbit(n)[]` was not checked
- [x] P17-43 TRUNCATE, DROP, ALTER TABLE, CREATE INDEX, CLUSTER, REINDEX and REFRESH went ahead on a table that an open cursor or the statement around them reads, or that has pending trigger events
- [x] P17-50 (done) `array_position`, `array_positions`, `array_remove` and `array_replace` compared the texts of the elements (`'24:00'` and `1 day`, dates with another DateStyle, `jsonb`, ranges)
- [x] P17-51 (done) `ARRAY[1,'NaN']::float8[]` brought the elements to a common type before the cast, `= ANY (ARRAY[1.5,'3']::int[])` did not cast them at all, `x::varchar(1)[]` and `x::numeric(3,1)[]` were syntax errors, `x::timestamp(0)[]` ignored the precision
- [x] P17-52 (done) `1::date`, `true::date`, `1.5::date` returned the number: a cast between built-in types that does not exist is the error 42846 of parse analysis now
- [x] P17-49 (done) A row that does not belong to the partition it is inserted into was refused with `moving row to another partition during a BEFORE FOR EACH ROW trigger` though the trigger had not changed it
- [ ] P17-53 [recorded: ledger PFDW-R3] `col = ANY ('{a,b}'::type[])` does not use the index if col is `name` or `char(n)`, or a `text` compared with a `bpchar[]` (`varchar` with `text[]`, and elements in quotes, are done)
- [x] P17-59 (done) WITH RECURSIVE: only one non-recursive arm was accepted, more than 1000 rounds failed, two references to a volatile recursive query read different rows, a self-reference in a wrong place read a table of the same name, and the items had to stand in order
- [x] P17-55 (done) `FOR r IN query LOOP` in PL/pgSQL read the whole query before the first round: an endless query with EXIT in the loop took all memory, functions of the query ran for rows that the loop never reached; a loop without rows did not set its target to NULL
- [x] P17-56 (done) INSERT ... VALUES ... ON CONFLICT DO UPDATE did not see the queries of its WITH clause (`relation does not exist`), and failed with `unexpected self-updated tuple` if such a query updates the same row; `WITH ordinality AS (...)` was a syntax error
- [ ] P17-57 [recorded: ledger PFDW-R2] `WITH RECURSIVE ... SEARCH DEPTH|BREADTH FIRST BY` and `CYCLE` are syntax errors (rewriteSearchCycle.c)
- [x] P17-58 (done) `unnest(indkey)`, `attnum = ANY (indkey)` and `array_position(indkey, attnum)` took an `int2vector` or `oidvector` for one text: the usual queries for the columns of a key returned nothing. `pg_input_is_valid('{1,x}', 'int[]')` was true
- [x] P17-61 (done; found by random statements like Q18 over shards) `integer = ANY (numeric array)` found no rows and `<> ALL` all of them (1 is not the text 1.0); `x = ANY (ARRAY(SELECT c ...))` with a char(n) column compared with the padding; string_agg kept the padding of char(n)
- [x] P17-63 (done; found by random statements like Q18 over shards) with `enable_partitionwise_aggregate`, `SELECT l_orderkey, qty FROM order_qty` (a view with GROUP BY and one more output that is not read) got NULL for sum() and max() of each partition that is grouped on the coordinator: the scan did not fetch the column (since 565e78d1b, P17-8)
- [x] P17-64 (done; found by random changes over shards, but local tables have it too) an IN or EXISTS that compares one column of the subquery with two outside (`x.i + 1 IN (SELECT a FROM k WHERE a = x.j)`, `(t.i, u.i) IN (SELECT a, a FROM k)`) lost one of the comparisons below a nested loop with a parameterized scan, and gave rows too many
- [x] P17-65 (done) `x.i + 1 IN (SELECT a FROM k WHERE a = x.j)`: the scan of x checks x.i + 1 = x.j (generate_base_implied_equalities), and classes of equal members take columns of different integer types
- [x] P17-66 a checkpoint stopped all statements that write WAL while it recycled old segments: it held writeMu and filled each 16 MB file with zeros. It renames them now as PostgreSQL does; the readers end at a wrong page address or xl_prev
- [x] P17-67 logical replication applied many small transactions slower than PostgreSQL. Found and repaired: a parallel apply worker took the hand-over of the next message for a deadlock and was restarted after 5 s; each update made new index entries (no HOT); each commit sent a status message and wrote a log line. And a wrong result: the worker did not wait for a row that a local transaction was changing, but wrote over it, so that the subscriber had two versions of the row in spite of the primary key. What is left is the time that ALTER TABLE, VACUUM FULL and TRUNCATE hold their locks: about 38 ms for the statements of TestSubscriptionApplyLocksUnderLoad, 4 ms in PostgreSQL
- [x] P17-68 INSERT, COPY and updates of the catalog failed with "not enough free space in page", "freshly extended page did not accept tuple" or "ExtendRelationBatch: n=0 must be > 0" when several sessions load the same table: others can fill a new page before the session that made it. In a test with 3 sessions and 5000 rows for each INSERT 281 of 331 statements failed. It was filed as uneven progress, because the script did not show the errors
- [ ] P17-62 [recorded: ledger PFDW-R1; left: (ARRAY(SELECT c ...))[1]] rare forms of char(n) in arrays: `(ARRAY(SELECT c ...))[1]` is not a char(n) for functions of text, and char(6)[] = char(9)[] compares the padding; EXPLAIN VERBOSE prints pg_temp_28.t for pg_temp.t
- [ ] P17-44 [recorded: ledger PFDW-R6] COPY FROM into a partitioned table stops at the first bad row; PostgreSQL finds the partitions of a batch of rows before it stores them and may report the error of a later row (no wrong data)
- [x] P17-120 (was a second P17-68) (done) Below a nested loop, a member of an Append without an index compared a date with a timestamptz, or a real with a float8, without the cast of the comparison: rows were missing
- [x] P17-75 (done) `WITH r AS MATERIALIZED` in a view or an inlined function and `WITH r` in the query around it shared their rows if both stood at the same offset of their texts; two references to a view with a volatile WITH query did, too
- [x] P17-69 (done) `x.c IN (SELECT …)` in the condition of an outer join, or in NOT EXISTS, tested a column of the other side that had the same name
- [x] P17-70 (done) EXTRACT and CAST as keys of an index or of a partitioned table needed another pair of parentheses; RANGE with an offset refused `ORDER BY i, i`; `current_date` was accepted in an index expression
- [x] P17-71 (done) `a LEFT JOIN (SELECT i, coalesce(j, 1) k FROM b) s ON s.i = a.i` read all of b, whatever indexes it has, unless b has a NOT NULL column. Left: a condition without a strict comparison of a column of b, and `tableoid` of a table on the nullable side that the query names (addTableoidColumn puts a Project above the scan)
- [ ] P17-72 [recorded: ledger PFDW-R3] Small differences of plans and texts, rows are right. EXISTS with a constant false in its body is not simplified to a Result; the startup cost of a hashed SubPlan in the filter of a scan is left out (TPC-H Q16); `int = numeric` in a join is printed twice and derives no constant for the other side; `x.i = x.j` derived from two classes does not go into a grouped subquery; a condition on an expression column of a partition member stays at the join; TPC-H Q22 sorts after the anti join, where PostgreSQL sorts the members by the expression and merges them; EXISTS in a select list has no second plan to choose; InitPlans are numbered in another order if one condition has two; "Planned Partitions" is not printed; the column of a grouped view in the Index Cond of the other side of a join has no relation (TPC-H Q15 `supplier_no`); the InitPlan of a condition moved into a subquery is printed at the scan that uses it and not at the Subquery Scan, and a view read twice has no `_1` there; `pg_indexes.indexdef` prints an expression as written, pg_get_indexdef does not
- [x] P17-73 (done, see P17-168) TABLESAMPLE cannot read columns of tables on its left (`t, LATERAL (SELECT … FROM u TABLESAMPLE bernoulli (t.p))`): 42P01
- [x] P17-74 (done) Upstream entry 1100: a LATERAL item whose body has a nested subquery that reads the outer item, also as an operand of a join, was not pulled up, so WHERE did not reduce its RIGHT JOIN and a constant was not pushed down. Left: `a LEFT JOIN LATERAL (SELECT … FROM (SELECT … WHERE b.j = a.j) s, c …) ON true` keeps the nested subquery; an equality with a column of the outer item makes no class with a constant (PostgreSQL: One-Time Filter)
- [x] P17-76 (done) `(s.a, s.b)` above an outer join was NULL and not a row of NULLs if s is a subquery that is not pulled up
- [x] P17-77 (done) `x.a IN (SELECT … FROM b LEFT JOIN c … WHERE b.j = x.j)` ran the body for each outer row; the outer joins in the body of a sublink are reduced by its WHERE clause and by the comparison of IN, and what is left is one input of the semi join
- [x] P17-78 (done) The index scan on the inner side of an outer join was estimated with the selectivity of a condition above that join
- [x] P17-82 (done) The hashed form of an EXISTS in an ON clause looked its names up among relations that are joined later
- [x] P17-86 (done) A condition on a subquery whose only aggregate belongs to an outer query (`select (select count(*) from (select b.id, sum(a.x) s from b) q where s > 3) from a`) went into HAVING, which made a grouping of the subquery: "must appear in the GROUP BY clause". Regression of P17-66, never in pfdw-w4.
- [ ] P17-122 [recorded: ledger PFDW-R14] (was a second P17-84) A value of the outer row that a LATERAL subquery shows above an outer join is a placeholder in PostgreSQL, and foreign_join_ok does not push a join down that has to evaluate one below its top. goopg sends the join (entry 1100 of the upstream test): same rows, less data, another plan. Low value.
- [ ] P17-89 [recorded: ledger PFDW-R4] Slow statements, rows are right: a subplan that is opened for each outer row costs more than in PostgreSQL (nested correlated or LATERAL subqueries of the fuzz scripts: 23.7 s against 6.2 s in the worst case found).
- [ ] P17-90 [recorded: ledger PFDW-R3] Plans that differ from PostgreSQL, rows are right. No Hash Right Semi Join over a ProjectSet; NOT IN (subquery) is planned with another tuple fraction; no removal of a self join written with JOIN … USING; two correlated value subqueries stay SubPlan filters above a grouping; no parameterised index-only scan for `a.x < b.x`; no InitPlans inside the arms of a BitmapOr, and no array of an InitPlan as index key if its integer type is another one; `b.id = ANY (ARRAY[a.x, …])` is no index key; selectivity of IS [NOT] DISTINCT FROM between two tables; ORDER BY without LIMIT over inheritance or UNION ALL prefers a Sort to a Merge Append; an ordered Append of three levels is flattened. The length coercion of a cast (`b::varchar(3)`) has no cost in castOps, which can change the order of filters (`order_qual_clauses`). In EXPLAIN: implicit casts are not printed, a Sort Key can be named by another member of its class, widths ignore avg_width. A scan with a disabled path below a partial aggregate wins over an enabled index scan (enable_seqscan = off). A query that reads `ctid` gets no index path for that table. No index-only scan for the partitions of a table that is joined to a foreign join, nor for the unrestricted partitions in a hashed subplan; the index condition there names another member of the equivalence class. An equivalence class with two columns of an outer query gives no One-Time Filter; a condition without relations is shown in a join filter instead of a Result; a constant column of a subquery below an outer join is no hash key; a partitioned member of UNION ALL that is read whole uses Seq Scan where PostgreSQL uses Index Only Scan. A condition with a sublink moves into the members of a UNION ALL (PostgreSQL leaves it at the Subquery Scan: qual_is_pushdown_safe); EXPLAIN shows `$0` instead of the name for the parameter of a sublink above a Subquery Scan, and NULL for the column of the subquery that only the sublink reads. Seen in the random joins of large tables: a grouping over a Gather without partial paths below takes its costs from the serial plan (parallelSeedCost), so it is chosen too often; UNION of ordered members sorts their Append instead of merging them; the cursors of foreign partitions get their numbers when they are opened, in PostgreSQL all at the start; a grouping with ORDER BY on its keys is sorted above the grouping where PostgreSQL merges sorted streams; `id IS NOT NULL` is a filter, not an index condition; the widths of EXPLAIN do not use the average width of the statistics; no parallel bitmap scan of a partition; `max_parallel_maintenance_workers` is not read.
- [x] P17-83 (done) A merge join whose outer rows are kept (LEFT, ANTI) was refused with an error, or not considered, if the order had its NULLs first (`ORDER BY 1, 2 DESC` above a LEFT JOIN): the operator put NULL keys last. It takes the place of the NULLs from the order of the outer side now, like the direction (tables/merge_nulls_first). Found by `GOOPG_RANDOM_QUERIES=21172:1` and 30636:1.
- [x] P17-88 (done) `createPlan: merge append key references binding column 11 …`: the paths of a partitionwise join of foreign tables were sorted by a query key of a relation that is not joined there, whose column number was taken for one of the partitions (foreign/partitionwise_foreign_order). Found by `GOOPG_RANDOM_QUERIES=31655:1`.
- [x] P17-85 (done) A member of a UNION ALL subquery whose columns are converted to the type of another member (`SELECT id AS k FROM ft UNION ALL SELECT 1::bigint`) fetched the column that is called as the output, or none: the needs were told by the names above the conversion (foreign/union_all_conversions).
- [x] P17-84 (done) A condition after one that is NULL was evaluated (`WHERE a > 1 AND 1/b = 1`): it could fail, and subplans ran for rows that were already rejected.
- [x] P17-92 (done) A condition after one that is NULL was evaluated (`WHERE a > 1 AND 1/b = 1`): it could fail, and subplans ran for rows that were already rejected.
- [x] P17-45 (done) Window functions over columns of one name of two tables (`sum(t1.k) OVER w, sum(t2.k) OVER w`) returned the first one twice; `PARTITION BY t1.s` and `t2.s` were one window
- [x] P17-46 (done) With `enable_partitionwise_aggregate`, HAVING was not applied to a grouping that ends above a Gather
- [x] P17-47 (done) `inet` and `cidr` values are compared as texts (ORDER BY, `<`, BETWEEN, min, max, index ranges), and enum values from arrays are sorted by label
- [x] P17-48 (done) `@>`, `<@` and `&&` on arrays of numeric, float, interval and jsonb compare the elements as texts (`array[1.0] @> array[1.00]` is false)
- [x] P17-54 (done) `char(n) = varchar` kept the trailing blanks of the varchar value, so joins and IN lost rows; the remote server compared as PostgreSQL does
- [x] P17-60 (done) numeric in binary format: values of PostgreSQL with trailing zero digits, NaN and the infinities were read wrongly (10000 became 1), NaN and the infinities sent wrongly; COPY BINARY, subscriptions with binary = true, binary parameters
- [x] P15-82 (done) PL/pgSQL: `i > ALL (a)`, `i <> ALL (a)` and `i < ANY (a)` in an expression were evaluated as `i = ANY (a)`
- [ ] P15-87 [recorded: ledger PFDW-R7] Extended protocol: a bad value of a domain, timestamp or array parameter fails at Execute and not at Bind, without `CONTEXT: unnamed portal parameter $1`; `insert into t(int4col, int2col) values ($1, $1)` is accepted (42P08 inconsistent types deduced for parameter $1, DETAIL integer versus smallint; as well with integer and numeric); a parameter number that the statement does not use is accepted without a type (42P18 could not determine data type of parameter $1)
- [ ] P17-121 [recorded: ledger PFDW-R7] (was a second P17-78) Bind and Describe of the extended protocol do not find a statement made by SQL `PREPARE`; PostgreSQL has one list for both
- [x] P17-79 (done; TPC-H over goopg shards) Work of a shard: dates of histograms were parsed with `time.Parse` for each plan; a semijoin whose right side is made unique got the selectivity of the inner join (HashAggregate instead of a semi join, Q4); a nested loop reuses the rows of an inner foreign scan; columns that only a sublink's arguments read are named exactly.
- [ ] P17-80 [recorded: ledger M0134-0082] `EXPLAIN (GENERIC_PLAN)` of a statement with `$1::numeric` prints "generic plan is not available for this statement" and shows a plan without index conditions. (done) A SubPlan's foreign scans were ended and begun again for each outer row where PostgreSQL rescans them, if its plan had a Materialize, Memoize, Result, DISTINCT ON or WITH query, or a row stood before IN. The server gets the same statements as from PostgreSQL now, see `postgres_fdw_subplan_rescans`. Two differences are left: goopg keeps the result for a parameter value it had before and asks less often (2 queries instead of 6 for 6 rows with 2 values), and `x = ANY (volatile subquery)` reads all batches where PostgreSQL stops at the first match.
- [x] P17-81 (done) An EXISTS under OR on a partitioned table takes the hashed plan where it is cheaper: the choice of S-18 also for sublinks that are lowered for the members.
- [x] P17-94 (done) A hash join whose hashed side is itself a RIGHT, FULL, right anti or left-hashed LEFT join over a table of 8 MB or more returned the rows without a match once for each producer of the build
- [x] P17-95 (done) A parallel nested loop whose inner side is a Memoize over an Append of index scans (a partitioned table) or over a bitmap scan returned each row once for each participant, with default settings too: the planner takes the plan, but the executor did not recognise the Memoize and did not divide the outer scan. With dropped columns below the Memoize over a bitmap scan the statement ended in an internal error.
- [x] P17-96 (done) A Gather or Gather Merge on the inner side of a lateral nested loop, which is opened once for each outer row, hung at the second Open (0% CPU, not ended by statement_timeout), with default settings too.
- [x] P18-67 (done) Quoted numbers as arguments of built-in functions were not converted: `repeat('ab', '2')` was NULL, `make_date('2020', '1', '1')` another date
- [x] P18-65 (done) The WINDOW clause was ignored in a view and in expressions such as `ORDER BY array[row_number() OVER w]`
- [x] P18-63 (done) A LATERAL item could not name a table on the other side of a parenthesized join
- [x] P18-64 (done) Names in FROM and USING of an UPDATE or DELETE in WITH were not checked
- [x] P18-66 (done) LATERAL items in FROM and USING of UPDATE and DELETE of foreign tables
- [x] P18-68 (done) A view over a FULL JOIN whose condition cannot be merged or hashed got wrong or missing columns
- [x] P18-69 (done) Invalid literals in DEFAULT, generated columns, policies, WHEN and defaults of parameters were accepted, and the statement that used them failed
- [x] P18-70 (done) `WITH w1 AS (UPDATE ... RETURNING id) SELECT w FROM w1, b` was refused: column reference "w" is ambiguous
- [x] P18-72 (done) `TestPort_PostgresFdwRandomLayouts`: random statements over four tables of random kinds, sizes and indexes: grouping sets, aggregates, windows, changes with other tables as sources, views, prepared statements, cursors (`GOOPG_RANDOM_LAYOUTS=<first seed>:<number>`)
- [ ] P18-71 [recorded: ledger PFDW-R1; left: jsonb_path_query, ts_rank] Built-in functions that goopg does not have (not part of postgres_fdw): `jsonb_set`, `jsonb_insert`, `jsonb_strip_nulls`, `jsonb_pretty`, `jsonb_path_query`, `json_object`, `json(b)_array_elements(_text)`, `json(b)_each(_text)`, `json(b)_object_keys`, `json(b)_populate_record`, `ts_rank`, `area`, `quote_nullable`; the list is not complete. Checked with 20 statements over a foreign table that is stored in goopg (conditions, lists, joins, UPDATE, DELETE, INSERT ... SELECT): each fails with "does not exist" or "not supported", from the coordinator or from the shard, no condition is left out and no row is changed; with a shard of PostgreSQL the statements that are sent as a whole give the right rows, the others fail in the same way
- [x] P18-73 (done) `query_start`, `xact_start` and `state_change` of `pg_stat_activity` were wrong after the host's clock was set (seen: `query_start` 107 s before `backend_start`)
- [x] P18-74 (done) A correlated subquery kept its hash table though a key of the hashed side reads the outer row: each outer row got the values of the first one (since P17-86)
- [x] P18-75 (done) A type or table of the user with the name of a built-in type (`create type s2.box as enum`, `create table s2.path`, `create domain public.date`) was taken for the built-in one in columns, casts, PL/pgSQL variables, functions, views, domains, COPY, PREPARE and after a restart: errors, or values of the wrong type. goopg knows types by name; such a type is called `schema.name` inside now, and the name alone is always the built-in type. Not done: `search_path` with `pg_catalog` named after the schema, where PostgreSQL takes the type of the user for the name alone. Tests: scripts types/shadowed_type_names, types/shadowed_type_ddl, types/row_type_schemas, `TestPort_ShadowedTypesRestart`
- [x] P18-76 (done) A subscript of a jsonb (`j['x']`) was rewritten as `jsonb_extract_path(j, 'x')`: EXPLAIN wrote that, and a condition or a group key with it was not sent to the remote server. It is a node of its own now, and `\d`, `pg_get_indexdef` and the like print the subscript with its type. Tests: script types/jsonb_subscripts, quals.txt
- [x] P18-77 (done) 100 000 calls of a set-returning PL/pgSQL function with one row each cost 17 % more instructions than before P15-15 (3.39 G against 2.96 G); now 2.95 G: a call made a whole new context only to overwrite it, and each constant and variable of an expression asked the catalog for casts of the user. Left: the expressions are lowered in each call (15 %)
- [x] P18-78 (done) Types with one name in two databases: many lookups did not name the database and found either one, for a domain that of the database `postgres` (a value checked against the wrong constraint, a field that "is not a composite type", functions missing in `\df`). The handle of a session on the catalog knows its database now. Test: script types/two_databases
- [x] P18-79 (done) `ALTER TYPE ... RENAME VALUE` does not change the values that are stored: they are stored as text, not as the OID of the label. The old label is still shown and a condition with the new one does not find the rows. In the same way a stored composite value keeps an attribute that `ALTER TYPE ... DROP ATTRIBUTE` removed, and its other attributes move. Design: docs/design/postgres-fdw/19-stored-user-types.md; parts P18-97, P18-100, P18-101
- [x] P18-90 (done) Range types of the user: `pg_cast` has the cast to the multirange type, which goes with the range type; the multirange type has a schema of its own (`multirange_type_name = s.mr`, ALTER TYPE ... SET SCHEMA moves only the type that is named) and can be renamed. PL/pgSQL assigned any text to a variable of a range type without its input function. Test: script types/range_schemas
- [x] P18-91 (done) `->`, `->>`, `#>`, `#>>`, `json[b]_extract_path[_text]` and `j['x']` built the element again: jsonb lost its spaces and the order of its keys (`(j->'x')::text`, `md5`), json its spelling, and of a key given twice the wrong value could be taken. The element is cut out of the text now. `'5'::jsonb->0` is `5`, a scalar being an array with one element inside. Not done: `j->1::int8` is accepted. Test: script types/json_elements
- [ ] P18-92 [recorded: ledger PFDW-R3] An index on an expression of type jsonb, inet or an array serves no condition (`where j->'a' = '5'` with an index on `(j->'a')` is a Seq Scan), nor does an index on a jsonb column give an order
- [x] P18-93 (done) `SELECT id, a[1] FROM ft WHERE a[i] = 3 OR i = 0` fetched `i` too. A condition that the planner changed (a common part taken out of an OR, `x = 1 OR x = 2` as ANY, rows compared column by column) was not found again among the restrictions of the scan, so its columns counted as read above it. Test: testdata/postgres_fdw_scan.sql
- [ ] P18-94 [recorded: ledger PFDW-R3] EXPLAIN: a call with a VARIADIC parameter of a built-in function is `jsonb_extract_path(j, 'x'::text)`, in PostgreSQL `jsonb_extract_path(j, VARIADIC '{x}'::text[])`; and a constant jsonb with a subscript is not folded
- [x] P18-95 (done) `CREATE DOMAIN d AS int DEFAULT 3 DEFAULT 3` was accepted; PostgreSQL: `multiple default expressions` (42601). Test: script types/domain_and_schema_errors
- [x] P18-96 (done) `ALTER TYPE ... ADD VALUE` that has to renumber the sort orders (after about 23 insertions at one place) leaves the indexes with the old ones: conditions, min/max and unique checks through an index on the enum were wrong until REINDEX. Repaired by P18-97. The new positions of the other labels were not stored, so the order of the labels was wrong after a restart
- [x] P18-97 (done) Part A of P18-79: an enum value is stored as the OID of its label, in arrays, index entries, missing values and statistics too; indexes compare by the current order of the labels. PostgreSQL 18.3 reads and writes such tables and indexes. A directory of an older version with enum types is refused at the start. Tests: script types/enum_stored, `TestPort_EnumStoredAsPostgres`
- [ ] P18-98 [recorded: ledger PFDW-R3] A volatile condition (`random() < 2`) is not part of the restrictions of a table in the planner: its cost is missing, and `ORDER BY key LIMIT n` with one sorts instead of reading an index in order (local tables) or sending the ORDER BY (foreign tables). Rows are right
- [ ] P18-99 [recorded: ledger M0110-0001e2] Enum, composite and range types are registered by database and name, without the schema: a second enum with the name in another schema is refused with `already exists`, a second range type with 0A000, and ALTER TYPE and DROP TYPE accept the name of a type that is in a schema outside of search_path. See also P15-50
- [ ] P18-102 [recorded: ledger PFDW-R1] `enum = domain over the enum` is accepted, PostgreSQL has no operator for the two types (anyenum = anyenum wants one type)
- [x] P18-100 (done) Part B of P18-79: a composite value is stored as a tuple with the OID of its row type, in arrays, index entries, missing values and statistics too; attributes keep their numbers when one is dropped, and what would need stored values to be converted is refused (`cannot alter type "ct" because column "t.v" uses it`). `DROP COLUMN` of a table rewrites the tables with values of its row type. An index is no longer used for `IS [NOT] NULL` of a composite column, which gave wrong rows, and indexes on enums and composites are used for an order. `typoutput` and others of domains in pg_type are those of the base type. PostgreSQL 18.3 reads and writes such tables. A directory of an older version with composite types is refused at the start. Tests: scripts types/composite_ddl, composite_stored, composite_changed, composite_read, `TestPort_CompositeStoredAsPostgres`
- [x] P18-101 (done) Part C of P18-79: ranges and multiranges, also built-in ones, are stored as PostgreSQL does, with the OID of the type and the bounds in stored form, in arrays, index entries, missing values and statistics too, so a renamed label of an enum reaches the ranges over it. Indexes compare with `range_cmp`. Bounds of composite, text and array types were compared as untyped texts. `min`/`max` and range bounds of a row type of a table compare by its columns. ANALYZE makes no most common values for ranges, as in PostgreSQL. A directory of an older version with columns of range types is refused at the start. Tests: scripts types/range_stored, range_changed, `TestPort_RangeStoredAsPostgres`, `internal/utils/adt/ranges`
- [x] P18-103 (done) PL/pgSQL `EXECUTE` of a string with several statements ran only the first one and reported nothing: `EXECUTE 'create table a(i int); insert into a values (1)'` left the table empty. Test: script types/execute_several_statements. `RETURN QUERY EXECUTE` of several is refused (0A000), PostgreSQL returns the rows of all
- [x] P18-104 (done) PL/pgSQL kept a text assigned to a variable of an array, json[b], uuid, inet, bytea, bit, time, geometric or text search type as it was written, instead of reading it with the input function. Test: script types/plpgsql_assign_input
- [x] P17-254 (was a second P17-182, done) `~` and its variants had a fixed estimate and used no index; LIKE used one by a rule without costs, in a query over one table only.
  Now as in PostgreSQL (`patternsel_common`, `match_pattern_prefix`): estimates of the prefix and the rest, also without statistics,
  and conditions for plain, bitmap (also for the arms of an OR), index-only and expression index scans. `a LIKE 'a\bc%'` lost
  rows with an index, because the backslash quotes any character. An index with `text_pattern_ops` serves `=` and patterns only.
  Test: script tables/pattern_index
- [x] P17-183 (done) What was left of patterns: `starts_with` and `^@` had no estimate and used no index, `~<~`, `~<=~`, `~>=~`, `~>~` no index and
- [x] P17-222 (done, tests testport/outer_ctid_test.go) Since P17-183 a Tid Scan dropped every condition it does not test itself: `WHERE ctid = '(0,1)' AND k = 2` returned, updated and deleted the row whatever k was; also in subqueries, ON CONFLICT and MERGE.
- [ ] P17-223 [recorded: ledger M0146-0077] `old.ctid` and `new.ctid` in a PL/pgSQL trigger function (42703) and in the WHEN condition of a trigger (0A000) are errors; PostgreSQL has them.
  a constant estimate; `bpchar_pattern_*` did not ignore the padding; a regular expression in a condition that is not valid was reported
  only when a row was compared. Test: script tables/pattern_prefix. Left: statistics of another collation (`a COLLATE "C" LIKE`) are used as
  they are, and EXPLAIN shows no cast of a varchar column to text with operators like `^@`.
  Done: the index scan with a `*_pattern_ops` class or another collation than the statistics counts the bounds of the histogram
  (198 rows, goopg had 101), and those of bytea are interpolated as bytes. Test: script tables/pattern_ops_estimate
- [x] P17-214 (was a second P17-184, also in the message of commit 53d5d590a; done) An index-only scan of a partial index was not planned if the query names a column of the predicate only in a condition
  that the predicate implies. Now also in joins, views, pulled-up subqueries and EXISTS. The Recheck Cond named the first table of the query.
  Left: inlined CTEs (the body counts as read above the joins), a whole-row reference to a subquery. Test: script tables/partial_index_only
- [ ] P17-185 [recorded: ledger M0149-0001h1a80] EXPLAIN differs, found with NOT IN and patterns (the plans are the same): the width of a scan below another node counts all columns (that of the first line: P18-260); a Result
  that returns nothing has rows=1 (0 in PostgreSQL); no Batches of a HashAggregate with grouping sets; `::text[]` of an InitPlan's
  varchar[] value; a CTE that only a subquery reads is missing if the condition is false; the outer condition of a lateral left join
  is a Filter of the Subquery Scan and no Join Filter; EXPLAIN ANALYZE counts one loop of the Materialize below ANY and ALL
- [x] P18-260 (done) EXPLAIN showed the width of the column types of the whole table, not that of the target list from the statistics. A postgres_fdw
  with use_remote_estimate reads it, so a goopg shard changed the plans of a PostgreSQL coordinator (TPC-H Q13 and Q14; Q14 needed six times
  the instructions). Test: script tables/explain_width. Left: UNION ALL and DML with RETURNING have the widths of the types
- [x] P17-186 (done) Parallel grouping with `enable_sort = off` took a disabled Sort, not a Partial HashAggregate: the arms of the split did not
  count disabled nodes. The hash table of the partial step was priced with the width of all columns, that of the final step with the input's
  width and not that of the partial groups, so with a small `work_mem` the split looked too expensive. Test: script
  tables/parallel_grouping_disabled. Left: no Sort above a Gather for the final step (`enable_gathermerge = off`), no hashed partial
  step for DISTINCT and GROUP BY without aggregates
- [x] P17-210 (done) `SET work_mem` in a message with several statements, in the SET clause of a function or by set_config held for the planner
  at once, for the memory limits of the executor only from the next message on; so did `default_statistics_target`, `max_parallel_workers`,
  `min_parallel_table_scan_size` and `parallel_leader_participation`. `COPY (query) TO` on its own had no memory limit and no workers. Test:
  script tables/settings_within_message
- [x] P17-215 (done, test: TestPgCtlDrivesGoopgAsPostgres) `inet_client_addr()`, `inet_client_port()`, `inet_server_addr()` and
  `inet_server_port()` did not exist
- [x] P17-216 (done, test: script types/collation_schema) The schema after COLLATE was dropped: `a COLLATE nos."C"` was accepted. Columns,
  indexes, partition keys, attributes and defaults took any unknown name of a collation, too. `ALTER COLUMN ... TYPE ... COLLATE` was a
  syntax error, and without COLLATE the column kept its old collation. Stored expressions keep the collation now, whatever its schema is
  called later, and show it with the schema. DROP of a qualified name in a missing schema was a notice also without IF EXISTS
- [ ] P17-221 [recorded: ledger PFDW-R1] What is left of the names of collations: a column, an index key and a partition key keep the bare name of a user's collation, so two
  of one name in different schemas are the same and ALTER COLLATION RENAME loses that of the column; a bare name is found without regard to
  search_path; CREATE TABLE AS and CREATE VIEW give their columns no collation; `ON CONFLICT (a COLLATE ...)` ignores it; DROP COLLATION
  does not see what uses it; EXPLAIN shows no schema; errors in CHECK and GENERATED of CREATE TABLE have no position
- [x] P17-219 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Advisory locks, found with P17-210: `lock_timeout` does not end the wait for one; if `statement_timeout` or a cancel ends it, the
- [x] P17-217 (done, test: script types/mutable_after_planning) A call of an overloaded function in the body of an SQL function was refused in
  an index, a partition key or a generated column if one overload is not immutable; casts and operators were never asked, so an index on
  `(a::date)`, `(c::text)` or `(d > c)` of a date and a timestamptz was made. Now the planned expression decides. Left: `d = ANY (ARRAY[c])`
  of a date and a timestamptz is taken
- [ ] P17-255 The CONTEXT of PL/pgSQL names the function as the search path of the moment of the error wants it (`public.f(integer)`); PostgreSQL keeps the name from the first use in the session
- [x] P17-256 (done, test: script tables/partial_index_joins) A partial index gave no parameterized path to a join: `a JOIN u ON a.k = u.k WHERE
  a.v = 5` with an index a(k, id) WHERE v = 5 was a hash join. Index, index-only and bitmap scans of the inner side take it now, if the
  conditions of the table prove the predicate, or the join clause proves `k IS NOT NULL`. The number of its entries is a whole number, so
  that numIndexPages is not one too high. Left: an ordered scan for a merge join (`WHERE k IS NOT NULL` proven by the join clause), a skip
  scan, and join clauses with `<` as index conditions (also of a full index).
- [x] P18-131 (done, test: script types/collate_clause) `ORDER BY 1 COLLATE "C"` sorted by the first column; PostgreSQL refuses it (`collations are not supported by type integer`)
- [ ] P18-132 [recorded: ledger M0095-0004m4] The database shows the collation C (`datcollate`, `datctype`), but upper and lower know all of Unicode, and collations of the
  operating system (`en_US.utf8`) do not exist
- [x] P18-133 (done) After DROP SCHEMA public CASCADE and CREATE SCHEMA public new functions, row types and constraints still had the namespace
  2200, which no longer exists: `pronamespace = 'public'::regnamespace` was false. Aggregates and operators read from the log looked for
  their schema in all databases. Test: script types/public_schema_again
- [x] P18-139 (done, test: script catalogstmts/statistics_databases) CREATE STATISTICS kept its objects by schema and name for all databases
  together: one database showed those of another, and two databases could not have the same name. An existing object of the name was
  replaced without a word, IF NOT EXISTS had no effect, and a missing table was accepted. After ALTER SCHEMA public RENAME in one database
  the next start put its tables, indexes, types and functions back into public
- [ ] P17-220 [recorded: ledger M0134-0172] The rest of CREATE STATISTICS: the checks of the relation kind, the schema, the number of columns, duplicates, the kinds and
  types without a btree operator class; aggregates and subqueries in an expression; the tag of a statement without a name and the name
  PostgreSQL chooses; `(LIKE t INCLUDING STATISTICS)` copies neither columns nor kinds and writes no row, so the copy is gone after a
  restart; `stxkeys` is empty and `stxstattarget` is -1 instead of NULL in `pg_statistic_ext`; the limits of the statistics target
- [x] P18-134 (done) `cannot use subquery in DEFAULT expression` had 42P17 (0A000); CREATE DOMAIN did not know `CONSTRAINT name DEFAULT`, UNIQUE,
  PRIMARY KEY and REFERENCES, which DefineDomain refuses by name; CREATE TABLE took a clause after `CONSTRAINT name` that is no
  constraint (COLLATE, STORAGE, DEFERRABLE). Test: script types/domain_clauses
- [x] P18-138 (done) pg_get_viewdef gave a view with joins, set operations, subqueries, WITH, aggregates or window functions as it was written.
  The query is now analyzed as far as ruleutils.c needs it (viewdef_query.go) and printed as there: names of relations and columns as
  set_deparse_for_query makes them, USING and its merged columns after renames, casts, SQL syntax of functions, both pretty forms. `x NOT BETWEEN a
  AND b` is `x < a OR x > b` now, as transformAExprBetween makes it. Tests: scripts types/view_text, _after_changes, _joins, _values (198 views).
  The views of the regression tests create_view, rules, with, window, groupingsets, union, aggregates, rangefuncs, select_views, matview,
  updatable_views, join, subselect and tablesample are printed alike, except where P17-257 to P17-259 matter.
- [ ] P17-257 A view over two relations of the same name in two schemas (`FROM s.t WHERE EXISTS (SELECT 1 FROM t WHERE s.t.a = t.a)`) keeps the names as
  they were written: storeNames cannot give both a stored name, because the columns would lose the schema. It is looked up with the
  search path of the reader, does not follow RENAME, and pg_get_viewdef gives the text as written.
- [ ] P17-258 FROM takes no function in SQL syntax: `FROM current_date`, `FROM COALESCE(1, 2) c`, `FROM CAST(1 AS int) x`, `COLLATION FOR (...)`
  (func_expr_windowless); 42601.
- [ ] P17-259 Accepted by goopg and refused by PostgreSQL: CREATE OR REPLACE VIEW that changes the collation of a column; security_barrier=100 and
  unknown options of CREATE VIEW; `CREATE VIEW s.v` over a temporary table with a permanent schema s; ALTER TABLE DROP COLUMN of a row type that a
  view reads from a function; DEFAULT with an a_expr (`DEFAULT 1 IN (...)`, only b_expr there); `CONSTRAINT c NOT DEFERRABLE`. Names longer
  than 63 bytes are not cut, and "will be a temporary view" is not told.
- [x] P18-130 (done) `lower`, `upper`, `initcap`, ILIKE, `~` and the regexp functions ignored the collation of their arguments (COLLATE, the
  column's, `C` of the catalogs): `lower('É' COLLATE "C")` was `é`. `initcap` began words at spaces only and joined them with one space.
  Test: script types/collation_ctype. (An unknown collation name: P18-136.)
- [x] P18-135 (done) The body of a function did not get the collation of the call: `f(c)` with `SELECT lower($1)` mapped case with the
  collation of the database. Now parameters and variables of SQL and PL/pgSQL functions, procedures, functions of operators and of
  aggregates have it, NEW and OLD the collations of the columns, and a domain its own (also one over a domain, whose typcollation was
  wrong). Test: script types/function_collation. Left: the fields of a record that a query filled have the default collation;
  `x op ANY (...)`, IN, CASE and NULLIF with a user's operator, and casts by a user's function, give none
- [x] P18-137 (done) Whether a function may be in an index, a partition key or a generated column was asked of all functions with its name in
  any schema: an immutable one was refused because of its namesake. In a database other than the default one no function was found, so
  volatile ones were accepted. An SQL function that is not inlined (it has a FROM) counted by its body; now its own marker decides, as
  does IMMUTABLE. Test: script types/function_mutability
- [x] P18-136 (done) Two explicit collations that meet, as in `a COLLATE "C" || b COLLATE "x"`, in a function, an aggregate, CASE, ARRAY or a list, were no
  error; an unknown name after COLLATE was none either. Test: script types/collate_clause
- [x] P18-110 (done) A strict function in SQL that is not inlined ran its body for a NULL argument that was no constant: `coalesce($1, 3)` gave 3. The same for casts and operators with such a function.
- [x] P18-111 (done) An output of a subquery that nobody reads was computed, and could fail, if its name was also that of a table, an alias, an output or a column of another table in the statement around it. The same for an output that only an unread output of the subquery around it hands on.
- [x] P18-112 (done) `(text_array || text_column) || text_array` took the first part for text: the array became one element of the result. `int_array || 2.5` said to be `int[]` is `numeric[]`.
- [x] P18-113 (done) A field or star of a scalar subquery, `(select p from t).x`, was a syntax error, also with more parentheses.
- [x] P18-114 (done, hotfix 53c0e42cd) `update c set q.t = 'new' from ta ...` with the join pushed down lost the other fields of q, `a[1] = 7` the other elements: the old value of the column was not fetched.
- [x] P18-115 (done, hotfix 8279d1a41) A whole row of a pushed join below a projection (a subquery with a computed output beside it) had the values of the first row in every row.
- [x] P18-116 (done) The whole row of a foreign table with a virtual generated column in a pushed join was refused: the server was asked for the column. Open: PostgreSQL pushes a join whose virtual columns are read, goopg computes it here.
- [x] P18-117 (done) A join with a foreign table that has a column the server does not know reported "current transaction is aborted" instead of `column "nope" does not exist`.
- [x] P18-118 (done, hotfix) An enum value that is a field, an array element or a result compared with an enum column or constant by `<`, `>` or BETWEEN as text: `where (p).m < m` gave wrong rows.
- [x] P18-119 (done) `x = any (a[1:2])` was refused: the slice of an array column had the type of its elements.
- [x] P18-140 (done) `ROW(a, b) IS NOT NULL`, also `v is not null` for a view with a whole row among its columns, lost rows whose field b is a row with a NULL in it: a field that is a row is a value, whatever its fields are. Open: PostgreSQL splits such a condition into one for each field when it plans, and can check them in the scans.
- [x] P18-141 (done) `IS [NOT] NULL` of a constant or a value of a domain over a composite type did not look at the fields: `select '(,,)'::dpt is null` gave false.
- [x] P18-142 (done) A NULL that constant folding leaves of a CASE lost its type, so `mood || NULL::mood[]` was taken for an element appended to an array and gave NULL: `where (m || case null::small when 1::small then ms end) is null` gave all rows.
- [x] P18-143 (done) An operator "=" that a user made and that is in no btree family was taken for an equality of an equivalence class or of a unique index: GROUP BY, DISTINCT, ORDER BY and windows lost keys, joins were removed, conditions moved to other columns.
- [x] P18-144 (done) `ROW(p, a)::nest IN (ROW(p, a)::nest, ...)` with a NULL field gave true, PostgreSQL gives NULL: transformAExprIn compares written rows field by field, also below a cast. The same for plain rows above GROUP BY and window functions and for rows in rows.
- [ ] P18-145 [recorded: ledger PFDW-R1] (open) `p = ROW(1, 'a')`, IN, CASE and IS DISTINCT FROM with an untyped literal in the row are computed; PostgreSQL refuses them ("cannot compare dissimilar column types text and unknown").
- [x] P18-146 (done) `||` beside an array function or ARRAY(SELECT ...) guessed from the values: `string_to_array('a,b', ',') || s` was the text `{a,b}y`, `array_remove(a, 'q') || NULL::text` was NULL.
- [x] P18-147 (done) IS [NOT] NULL of an outer column of a composite type in a subquery took the scalar test: `DELETE ... WHERE 1 IN (SELECT ... WHERE c.q IS NULL)` deleted wrong rows. IS NULL of `'{a}'::text[]` is folded.
- [x] P18-148 (done) A LEFT JOIN to a subquery that is distinct for the join columns (aggregate, GROUP BY) is not removed (query_is_distinct_for); seed 13454.
- [x] P18-149 (done) `array_append(int_array, 2.5) || 1.5` was refused: the array was taken for `int[]`.
- [ ] P18-150 [recorded: ledger PFDW-R3] (open) A constant row `'(,)'::pt IS NULL` in WHERE is a filter of the scan, PostgreSQL has a One-Time Filter.
- [x] P18-151 (done) char(n) and inet as arguments of type text: a function that is called by name saw the blanks of char(n), and a cast of inet to text had no netmask. Test: script types/bpchar_inet_as_text
- [x] P18-152 (done) A field of char(n) of a composite type was read as the type "char" of one byte (`(x).c = 'a'` found 'ab', GROUP BY and joins too); elements of char(n)[] lost their blanks; COALESCE, GREATEST, LEAST and CASE took the length of the first value; a domain over an array did not apply its length or precision. Tests: scripts types/typmod_of_parts, types/typmod_common
- [x] P18-153 (done) BETWEEN and POSITION refused CASE and casts with a length. Test: script types/between_b_expr
- [x] P18-154 (done) json_strip_nulls, jsonb_strip_nulls, json_array_length and jsonb_array_length were missing. Test: script types/json_strip_nulls
- [x] P18-155 (done) `range @> element` and `element <@ range` with a constant range had no support function: no index could be used, and an empty or unbounded range gave NULL for a NULL element where PostgreSQL gives false or true. The bounds are used for the built-in range types only: the operator class and the collation of a user's range type are open. Test: script types/element_in_range
- [x] P18-156 (done) make_time(8, 15, 23.5) was 08:18:55, make_date took 30 February and was a year off before Christ; `timestamptz - date` and `timestamptz - timestamp` ignored the time zone; `date + (timestamp - date)`, `make_date(...) + 1` and `(jsonb || jsonb) = jsonb` were refused. Test: script types/date_fields_and_differences
- [x] P18-157 (done) `op ANY|ALL (array or subquery)` with the operators of ranges, jsonb and geometric types was refused. Test: script types/any_of_function_operators
- [x] P18-158 (done) wrong values of built-in functions, found by a call of each immutable function of pg_proc with values: date_trunc of an interval was NULL, `1 << -3` was 0 and `1 << 33` an error, length(lseg) and length(path) counted characters, center(box) was NULL, uuid_extract_timestamp was wrong before 1678, pg_size_pretty(2.50) lost the 0, float8_accum and the like took any array. The operators and functions of geo_ops.c that search intersections and closest points were missing or failed with "requires integer operands". Open: the last digit of gamma(), and 270 functions without an implementation, most of them internal (*send, hash*, *larger, in_range; also jsonb_path_*, ts_rank, ts_headline, jsonb_object). Test: scripts types/function_values, date_trunc_interval, geometric_functions
- [x] P18-159 (done) tsvector and tsquery were sorted, and given to min, rank() and range joins, as texts; tsvector || tsvector and tsquery || tsquery were refused for columns; tsvector_lt() and the like compared texts. Open: a btree index on them. Test: script types/text_search_order
- [x] P18-160 (done) functions without an implementation: jsonb_pretty, json_object, jsonb_object, jsonb_set_lax, casefold, the functions behind min and max (for aggregates of users), the send functions, and those of the array operators; overlay and substring of bit strings gave the type text, so `>>`, `|` and the like on them were refused. Tests: scripts types/missing_functions, types/bit_string_functions
- [x] P18-161 (done) substr, substring and overlay counted bytes in a text, so every value with a character that is not ASCII was cut wrongly; format() counted bytes for a width. Test: script types/multibyte_text
- [x] P18-162 (done) the locale of a database was not followed: upper, initcap, ILIKE, `~*` and `\w` always worked as in C.UTF-8, though only ASCII letters have a case with LC_CTYPE C; pg_database showed C for every database, and CREATE DATABASE dropped its locale. Open: the server encoding is always UTF8, whatever init is told. Test: TestPort_DatabaseLocale
- [ ] P18-163 [recorded: ledger PFDW-R1] (open) documented functions that are still missing: ts_rank, ts_rank_cd, ts_headline, ts_rewrite, json_to_tsvector, jsonb_to_tsvector, to_ascii, the jsonb_path functions, extended hash functions
- [x] P18-164 (done) a cidr that becomes an inet (min, max, coalesce, greatest, an array, an argument) kept the /32 or /128 of a single address, which inet does not show; pg_typeof(min(c)) was cidr. Test: script types/cidr_as_inet
- [x] P18-165 (done) `timestamptz > NULL::timestamp`, casts by way of text and `NULL AND NULL` were not folded to NULL, so the other operand was evaluated and could raise an error (to_timestamp('nan')). Test: script types/null_operands
- [x] P18-166 (done) `array || x` was NULL for a NULL x that came from `~`, array_position() and other functions whose argument needs a cast: the executor did not know the type of x. Test: script types/array_concat_null
- [x] P18-167 (done) `(date - '...'::timestamp) / 2` and comparisons of it with an interval were refused: the analyzer took the difference for a date. Test: script types/date_minus_timestamp
- [x] P18-168 (done) NULLIF(cidr, inet) gave a cidr, which shows `/32`: the result is the first argument as the operator = takes it. Test: script types/nullif_type
- [x] P18-170 (done) `array || x` kept the length of the array's type, so that CREATE TABLE AS and views had columns char(3)[] for it. Test: script types/char_arrays
- [x] P18-171 (done) "char"[] was stored with varlena elements of type 1042, PostgreSQL has one byte and 18; a "char" above 127 was stored as a backslash. Open: such values sort by their octal form. Test: script types/char_arrays
- [x] P18-172 (done) `b'101' << 1`, `~ b'101'` and `~ inet` failed in PL/pgSQL. Test: script types/plpgsql_bit_strings
- [x] P18-173 (done) `(x::inet + 1) > column` was refused as `integer > inet`. Test: script types/inet_arithmetic_types
- [x] P18-174 (done) in PL/pgSQL `to_jsonb(5) -> 0` was NULL: a jsonb scalar is an array of one element. Test: script types/plpgsql_jsonb_scalar
- [x] P18-176 (done) `time * 2` and `time / 2` failed; time is cast to interval. Test: script types/time_times_number
- [x] Not a defect of goopg: seed 6941 of the random layouts differs because PostgreSQL 18.3 loses the condition `t3.v is not null` of a `NOT IN` subquery with a foreign join and LIMIT. It is the defect in docs/design/postgres-fdw/appendix/a6-postgresql-limit-over-one-time-filter.md, like seed 3263 of the random changes.
- [x] P18-120 (done) PL/pgSQL had no `$0`, the variable for the result of a function with a polymorphic result, so `r alias for $0` was refused. Test: script types/plpgsql_time_bit_result_variable
- [x] P18-121 (done) PL/pgSQL: operators and functions of a time of day or a bit string in a variable failed (`t - interval '1 hour'`, `extract(hour from t)`, `b & B'01'`). Same test
- [ ] P18-123 [recorded: ledger M0134-0134] jsonpath is kept as it was written: `'$.a'::jsonpath` prints `$.a`, PostgreSQL `$."a"`
- [x] P18-124 (done) `a BETWEEN 0 AND b[1]` was refused ("argument of WHERE must be type boolean"): the operands of BETWEEN had no subscripts, and the upper one no COLLATE or AT TIME ZONE. Test: script types/between_operands
- [x] P18-125 (done) Logical decoding left out a transaction that only drops objects: rows were deleted from the catalogs with page images that have no transaction, and not with the record of a deletion. Test: `TestPort_TestDecodingSQLMatchesPG`. Left: a transaction whose only changes were rolled back to a savepoint has no BEGIN and COMMIT, in PostgreSQL it has
- [x] P18-126 (done) PL/pgSQL passed char(n) to functions of text with its blanks (`md5(c)`, `strpos(r.c, ' ')`), and the elements of a char(n)[] in a row or a
  record were read as the type "char" of one byte (`{ab,cd}` became `{a,c}`). Still open: a record variable reports the base type for a column
  of a domain (`pg_typeof(r.x)`). Test: script types/char_in_records
- [x] P17-107 (done) Rows were lost without an error by a condition on the merged column of USING or NATURAL JOIN, written without a qualifier, when one side of the outer join is a subquery, VALUES, a WITH query or a function: `select k, id, w from a full join (select * from b) b using (k) where k > 1`. The reduction of outer joins knows the columns of tables only, so it took the column for that of the one table that has it and made FULL a LEFT join. A merged column belongs to neither side now. Test: scripts merged_columns (tables and foreign tables).
- [x] P17-108 (done) Joins with semijoins that the search could not plan. The value that an IN body gives (`min`, `?column?`) was narrowed away when a join above the semijoin compares it ("join clause references binding column N"). A semijoin is made unique by one member of each equivalence class, and one clause of a class is checked also beside outer joins, as in PostgreSQL. A condition that reads no relation, in an inner join below an outer join, no longer ends the search. Tests: scripts sublink_value_above_joins, semijoin_unique_keys, gate_below_outer_join.
- [x] P17-111 (done) Partitions and members of a UNION ALL on the inner side of a nested loop are read by index-only scans, and Memoize counts the distinct values over the whole parent. A correlated EXISTS is planned for its first row (`make_subplan`: just like a LIMIT 1), its conditions reach the relations of the body, and EXPLAIN names the outer side of a loop also when it is a partitioned table. Test: script partition_probes.
- [x] P17-260 (was a second P17-180, done) `x NOT IN (subquery)` whose rows are more than `hash_mem`, `x op ALL (subquery)` and `(a, b) IN (subquery)` ran the
  subquery again for each outer row. The rows are kept in a Materialize or a hash table, and the plan has its cost (`build_subplan`,
  `cost_subplan`). Left: `EXPLAIN ANALYZE` counts one loop of the Materialize, since the values are read from it once if they fit
- [x] P17-261 (was a second P17-181, done) CREATE DOMAIN accepted two defaults and two constraints of one name, CREATE TYPE an attribute twice; the default of a domain
  could name a column. Repeated labels of an enum are left to the change of the enum code (branch pfdw13-types)
- [x] P17-118 (done) A partitioned table was only read in parallel by one worker with an approximate cost, and never joined in parallel. Its scan has partial paths now (Parallel Append, or Append with `enable_parallel_append` off, a setting that was ignored), with the costs of `cost_append`; a member with a cheaper serial path is run whole by one participant. Members with dropped, reordered or additional columns as well. Test: scripts parallel_append, parallel_append_layouts (tables), schema q of the random queries.
- [x] P17-117 (done) ANALYZE put values wider than 1024 bytes into the most common values and the histogram, and chose the most common values with the number of distinct values of the sample instead of the estimate for the table. Test: script analyze_wide_values (tables).
- [x] P17-116 (done) `join_collapse_limit` and `from_collapse_limit` were ignored. Left: `from_collapse_limit` has no effect on subqueries in a FROM list with commas that are flattened in the syntax tree. Test: script collapse_limits (tables).
- [x] P17-115 (done) A backward index scan had no parallel path, and `min_parallel_index_scan_size` of the session was ignored. Test: script parallel_index_backward (tables).
- [x] P17-126 (done) Conditions are brought into the forms of PostgreSQL: `x = x` is `x IS NOT NULL` (process_equivalence; the estimate was one row), and NOT goes into the condition (negate_clause), so that `NOT (a < 5)` can use an index. The estimates of `<>`, `<> ALL` and NOT IN take off the share of NULLs (neqsel, scalararraysel). Test: script condition_forms (tables).
- [x] P17-127 (done) `pg_get_viewdef('name')` did not look at the search path and returned NULL for a relation that does not exist. Test: script viewdef_by_name (tables).
- [x] P17-211 (done) The physical walsender cut its messages every 8192 bytes, also inside a record within a page. A PostgreSQL standby reads a record up to the page end as soon as it has the header (XLogSendPhysical promises that this is safe), so it reported "incorrect resource manager data checksum in record", ended its walreceiver and streamed the segment again. The bytes were right, so it always recovered. Messages now end at a page end or at the flush position, and have up to 128 kB as in PostgreSQL. START_REPLICATION at a position inside a segment also began one byte early. Tests: TestNextRawCutsAtPageEnd, TestPort_WalsenderMessageCuts.
- [x] P17-212 (done) A flush could fail with "requested LSN is beyond written WAL" while another session appended: the published WAL included a record whose writer had not yet moved WrittenLSN. Commits tried again; pg_logical_emit_message and others failed. Test: TestFlushOfRecordNotYetInWrittenLSN.
- [ ] P17-213 [recorded: ledger PFDW-R4] pg_logical_emit_message flushes every non-transactional message, and a transactional one with flush = true. PostgreSQL flushes only a non-transactional one with flush = true. Only slower
- [x] P17-155 (done) The same for a subquery with such an item on the nullable side of a LEFT JOIN LATERAL, and for one that joins such an item. Test: tables/pulled_subquery_join_leaves.
- [x] P17-154 (done) A subquery in FROM was not pulled up if its own FROM list has a subquery that is not simple (GROUP BY, DISTINCT, LIMIT, window functions, UNION), or if it reads a UNION ALL with `*`. A LATERAL one was then only joined by a nested loop. Test: tables/pulled_subquery_leaves.
- [x] P17-153 (done) A partitioned table inside a UNION ALL kept an Append of its own if members can be left out at run time (a parameter, or a value of the outer row), where PostgreSQL has one Append with all members (`accumulate_append_subpath`). Each member of an Append now has its own pruning (`PartitionPrune.Members`). Tests: tables/union_all_pruning, postgres_fdw_async.
- [x] P17-148 (done) A correct parallel statement failed with "parallel hash join: no shared build state is registered for this join": a Gather that ran while another one was open, in an InitPlan or below the same join, replaced and then removed the shared hash tables of the other. Older than Parallel Append, which made it more frequent. Test: tables/parallel_initplan.
- [x] P17-160 (done) Outer joins lost rows, or subqueries on their nullable side had values in rows without a partner, if an expression had `||` of arrays (text[], arrays of a user's type) or a cast of CREATE CAST with a function that is not strict: they were taken for strict. Test: tables/outer_join_strictness.
- [x] P17-162 (done) `IN`, `= ANY`, `<> ALL` (a list, an array or a subquery), `CASE x WHEN`, `NULLIF` and `IS DISTINCT FROM` ignored an operator `=` or `<>` of a user and compared the values as texts. `OPERATOR(pg_catalog.=)` took a user's operator that search_path finds first. Tests: tables/user_operator_quantified, tables/user_operator_path.
- [x] P17-187 (done) `CASE x WHEN`, `NULLIF` and `IS DISTINCT FROM` with a user's operator `=` or cast refused a volatile operand (a regression of P17-162) and evaluated any other one several times. The operand is evaluated once now, and the operator reads its value (CaseTestExpr). NULLIF calls the operator only for two values that are not NULL. EXPLAIN shows the statement as written. New functions: `array_eq` and the others that compare arrays. Tests: tables/case_operand_*, foreign/case_user_operator.
- [ ] P17-188 [recorded: ledger PFDW-R1] (rows done: a column of a subquery, CTE, view, function or group keeps its domain, and `VALUES`, `UNION`, `CASE`, `COALESCE` over a domain and NULL have the base type; tests types/domain_derived_operator, types/domain_derived_type, types/min_max_type) Left, found with P17-187: that an operator's function is volatile is not seen: a view with one is pulled up, and it is accepted in an index expression. `CASE NULL WHEN y` without an operator `text = y` is accepted. EXPLAIN leaves out the implicit cast of a domain argument. `ORDER BY v::text` over an index on a varchar column sorts, PostgreSQL uses the order of the index.
- [x] P17-235 (regression of P17-188, 13b263d94) A column over a domain whose base is an array became an array of the domain in CREATE TABLE AS, views, materialized views and UNION, and pg_dump's output could not be restored. attndims of a column that is made from a query, LIKE, INHERITS or a partition's parent is 0. Tests types/domain_over_array_derived, types/domain_over_array_aggregates
- [ ] P17-236 [recorded: ledger PFDW-R1] Arrays and domains, found with P17-235: `select a from t union all select '{4}'::int[]` with a of `dom[]` has the type int[], PostgreSQL dom[] and checks the domain; attndims and typndims of `int[][]` are 1 and 0 for a domain over an array (2 and 1); `array[i, j]` of two different domains over int[] gives int[], PostgreSQL refuses it (`could not find array type for data type integer[]`); NULLIF(d, NULL) with a user's operator for the domain keeps the domain; `values ('{ab}'::domc), ('{c}')` over `char(4)[]` pads the unknown literal, PostgreSQL does not; the DETAIL of DROP DOMAIN names `view v`, PostgreSQL `column i of view v`
- [x] P17-241 (done) The scripts that are compared with PostgreSQL's output can restart goopg after each change of the catalog: GOOPG_SCRIPT_RESTART=fast, immediate or reconnect (internal/testport/restart_mode_test.go). What it found: P17-242 and the following.
- [x] P17-242 (done) After a restart the operators of CREATE OPERATOR over a composite, range or array type of a user had no operand types: `=`, CASE, NULLIF and IS DISTINCT FROM took the built-in comparison and gave other rows, and of two such operators with one symbol only one was left. Test: catalogstmts/operators_restart. Left: CREATE OPERATOR refuses an array of a user's type and CREATE CAST a type with its schema ("does not exist").
- [x] P17-243 (done) After a restart the columns had lost SET STORAGE and SET COMPRESSION: STORAGE PLAIN took values that are too big, and the next ALTER TABLE wrote the defaults into pg_attribute. ALTER COLUMN TYPE resets both. Test: catalogstmts/column_storage_restart.
- [x] P17-244 (done) An index that was dropped after ALTER SCHEMA RENAME stayed in use until a restart: queries failed with "short read at block", a dropped unique index was still enforced. Test: catalogstmts/schema_rename_indexes.
- [x] P17-245 (done) DROP OPERATOR CLASS and FAMILY left the rows of the members in pg_amop, pg_amproc and pg_depend; they were back after a restart. Test: catalogstmts/opclass_members_restart.
- [x] P17-246 (done) After a restart no column was inherited (`attislocal` was not read): `ALTER TABLE parent DROP COLUMN` left it in the children. Also without a restart: DROP COLUMN took a column that the child has from a second parent, `DROP COLUMN` with ONLY did not make it the own column of the children, `attinhcount` was at most 1, and a child could drop an inherited NOT NULL. Test catalogstmts/inherited_columns_restart.
- [x] P17-247 (done) Publications had their tables by the name of CREATE PUBLICATION: a renamed or moved table was not published until the next restart, a new table of the old name was. Row filters and column lists did not follow RENAME COLUMN. After ALTER SCHEMA RENAME and a restart, functions over types of the schema were in pg_catalog and its aggregates in public. Tests catalogstmts/publication_members, schema_rename_restart. Left: the pg_publication_rel row gets a new OID when a column of the filter is renamed.
- [x] P17-237 (regression of P16-49, 5292d5e3c) After a restart an index on a user's function was not kept or used in its own format: unique ones accepted duplicate keys, scans did not find them. The same, older, for a user's operator class, wrong rows; and its name was looked up in all databases. Test catalogstmts/function_index_restart
- [ ] P17-238 [recorded: ledger PFDW-R3] Indexes on expressions, found with P17-237: a function that returns a domain is compared without a cast to the base type (`(fd(a))::integer = 7` in PostgreSQL), so no index on it is used and the estimate has no statistics; a plain Index Scan of a table whose columns are not all needed shows the width of all; an index knows its operator class by name only, so two of one name in two schemas are mixed up; `EXCLUDE (f(k) WITH =)` is a syntax error
- [x] P17-248 (done) After a restart rows went to the wrong partition, or were refused, when the key was an enum: the bounds were read with a type of the same name of another database, and labels added between others were compared as float8 with float4. pg_dump wrote such bounds as node trees. Test: catalogstmts/partition_types_restart.
- [x] P17-249 (done) After ALTER TYPE RENAME of the type of a partition key no partition was pruned until a restart. Test: catalogstmts/partition_type_rename.
- [x] P17-250 (done) After ALTER SCHEMA public RENAME its tables were not found under the new name until a restart. Test: catalogstmts/schema_public_rename.
- [x] P17-251 (done) DDL of partitioned tables with postgres_fdw partitions is compared with PostgreSQL over restarts: TestPort_ForeignPartitionScripts, testdata/foreign_partitions. No difference was found.
- [x] P17-252 (done) CREATE CAST with a function whose argument or result is a type of a schema outside the search path was refused ("return data type of cast function must match …", "type … does not exist"). Test: catalogstmts/cast_type_schemas.
- [ ] P17-253 (older; recorded only, ledger PFDW-R18) After a restart, found with P17-248: a trigger's WHEN has the old label after ALTER TYPE RENAME VALUE, and every INSERT into the table fails; a composite field or domain over a table's row type loses its type and its fields read as NULL; row values of a composite type named like a built-in one (`point`) are refused; a domain over an enum whose name differs from another only by case is resolved wrongly; lost are invalid indexes, the hash method of an index, expressions and predicates of GIN, GiST, SP-GiST and BRIN indexes, and the `toast.*` options. Without a restart: CREATE CONSTRAINT TRIGGER ... FROM, CREATE MATERIALIZED VIEW ... WITH and ALTER POLICY are syntax errors; `restrict_nonsystem_relation_kind` has no effect; mixed explicit collations are accepted; DROP RULE and DROP OPERATOR in a missing schema give a wrong error or none
- [x] P17-196 (done) Every call of an SQL function that is not inlined parsed and planned its body: 150 µs, PostgreSQL 2-3 µs. The plans are kept in the session as in SQLFunctionCache and plancache.c (five custom plans, then the generic one if it is not dearer); a call takes 9 µs. Also: an SQL function with a pseudo-type argument or result was accepted, and an unnamed OUT column of CALL had no name. Test: tables/sql_function_plans.
- [x] P17-163 (done) Two types of users, or one of them and text, counted as the same type (`TypeNameToOID` is text for every name it does not know): `ADD COLUMN` merged a child's column of another type, type modifier or collation; a partition bound of another enum type was taken; `COLLATE` was allowed for every type in expressions, indexes and columns of a user's type; `CREATE OPERATOR CLASS` took operators that do not exist, `CREATE TRANSFORM` another result type; `oprresult` and `trftype` were wrong. `BuiltinTypeOID` reports an unknown name. Tests: tables/user_types_told_apart, collate_types, opclass_operator_types.
- [ ] P17-164 [recorded: ledger PFDW-R1] A user's operator `=`, what is left. `IN`, `CASE x WHEN`, `NULLIF` and `IS DISTINCT FROM` in a view, constraint or index are resolved again at each use: no dependency on the operator, another one with another search_path, which returns wrong rows if the operator is not in it. `(a, b) = (...)`, `(a, b) IN (...)` and `JOIN ... USING` accept operands that PostgreSQL refuses, as does `c1 = row(...)`. A subquery whose column is an array is refused. `x OPERATOR(s.=) ANY (SELECT ...)` is refused. Messages about `OPERATOR(pg_catalog.=)` name the operator without the schema. No semijoin for `IN (SELECT ...)`.
- [ ] P17-165 [recorded: ledger PFDW-R1] Found with P17-163: `ALTER COLUMN ... TYPE t COLLATE c` is a syntax error; a second enum of one name in another schema is refused; `CREATE OPERATOR FAMILY` ignores search_path; an index expression with a cast of an enum to text is taken for immutable.
- [x] P17-152 (done) `w = w` over whole rows and columns of a composite type became `w IS NOT NULL` (P17-126), which looks into the row: rows with a NULL column were lost. The type was looked up by a name that is `text` for every unknown type. Still different: EXPLAIN shows `(p = p)` for a composite column, PostgreSQL `(p IS DISTINCT FROM NULL)`, and the casts of domains and varchar in `(v)::text IS NOT NULL`
- [x] P17-149 (done) `pg_subscription` showed only the subscriptions of the current database; in PostgreSQL it is a shared catalog. `TestPort_PgCreatesubscriber040` therefore found no subscription from db `postgres`, skipped its two waits for the catch-up and failed on a loaded host (assertion 42, 'third row' missing): it read the table before the apply workers had connected. No row was lost and no position was reported too early. Older than 0df42f593 (since 0519b7707). The test now fails if it does not find both subscriptions. Test: `TestPort_PgSubscriptionIsShared` (PostgreSQL 18.3 as the oracle).
- [x] P17-173 (done) INSERT ... ON CONFLICT into a view WITH CHECK OPTION never checked the option: rows that the view does not show were stored, by DO NOTHING and DO UPDATE, also in partitions. Test: tables/view_check_on_conflict.
- [x] P17-179 (done) Wrong rows, local too: `SELECT t4.k FROM (SELECT v AS k FROM c) t2, LATERAL (SELECT t2.k FROM c) t4` gave NULLs. Of two pulled-up subqueries the scan of the first lost a column that only the LATERAL one after it reads. Test: tables/lateral_reads_renamed_output.
- [x] P17-180 (done) Wrong rows or "column ref out of MaterializedSlot range", local too: `SELECT x.m FROM c t1, LATERAL (SELECT (SELECT max(k) FROM e WHERE e.b = t7.v) AS m FROM (SELECT t1.m AS v FROM d) t7) x`. A sublink that reads an output of a pulled-up subquery, itself a value of an outer query, looked for it one query too low. Test: tables/outer_value_below_sublink.
- [x] P17-181 (done) Wrong rows, local too: a column of `UNION ALL` whose members have the names in other places (`SELECT id, k, b ... UNION ALL SELECT m, v, v ... AS t(v, id)`) was that of the member with this name, if the other members are left out (WHERE false) or a UNION ALL is a member of another one. Test: tables/union_all_same_names.
- [x] P17-182 (done) Planning did not end for a sublink within the body of a sublink that reads the outer query and has a LEFT JOIN that its WHERE makes an inner join. Test: tables/sublink_twice_reduced_join.
- [x] P17-150 (done) No ordinary commit waited for the synchronous standbys: `synchronous_standby_names` had an effect only on two-phase commands, so a commit reported as replicated could be lost by a failover. Autocommit, COMMIT, COPY, DDL and COMMIT PREPARED now wait on their commit record before the transaction becomes visible; cancel and termination give PostgreSQL's WARNINGs. A standby flushes received WAL and reports it at once, and reports the replay of a `remote_apply` commit when it is done; before, it answered every 10 s and reported unflushed WAL as flushed. Older than 0df42f593. Design: docs/design/0100-0149/0102-0005-synchronous-replication.md. Tests: sync_commit_wait_test.go.
- [ ] P17-190 [recorded: ledger PFDW-R7] With synchronous standbys, a transaction that has an xid but wrote no WAL (only `txid_current()`, only rows of temporary tables) waits for them; in PostgreSQL it does not
- [ ] P17-191 [recorded: ledger PFDW-R7] A two-phase apply worker (PREPARE, COMMIT PREPARED, ROLLBACK PREPARED of a subscription) does not wait for the synchronous standbys of the subscriber
- [ ] P17-192 [recorded: ledger PFDW-R7] A cancel that ends the wait for the synchronous standbys also cancels the rest: `COMMIT; INSERT ...` in one message, or a procedure after its COMMIT, then fails with 57014; PostgreSQL goes on
- [x] P17-184 (done) Lost rows in parallel plans, local too: a Hash Right or Full Join as a member of a Parallel Append, whose hash table Gather builds before the workers start, did not return the rows of the hashed side with a NULL key. Test: tables/shared_hash_null_keys.
- [x] P17-119 (done) A correct parallel statement failed with "canceling statement due to user request" when a Gather or Gather Merge on the inner side of a join was closed before its first run, because the first outer rows do not read it (a LATERAL subquery with a condition on the outer row); its workers were also not stopped at the end. Left by P17-96. Test: script gather_rescan (tables).
- [x] P17-114 (done) An EXISTS with OFFSET or a volatile condition, or with few outer rows, beside a join was always hashed and evaluated above the join; its costs decide now, and it is checked at the scan that it reads, as in PostgreSQL. `t.k = (subquery that reads t)` has the selectivity 0.005 (get_restriction_variable). Test: pullup_nested_sublink_test.go, script exists_beside_joins.
- [x] P17-113 (done) `x.s = <text column of a subquery, view or WITH query>` in a correlated or LATERAL subquery was not sent to the foreign server, which sent the whole table: the collation of such a column was not known. It is the default one if no expression below has another. Test: script outer_value_collation (foreign tables).
- [x] P17-106 (done) `sum` and `avg` of bigint wrapped around at 64 bits without an error
- [x] P17-109 (done) A foreign table that is not the first of a join, with a condition that has a correlated subquery, did not fetch the column that the subquery reads: it was NULL there, wrong rows without an error
- [x] P17-110 (done) A UNION ALL with a foreign table that reads a row of another table (`t2.id in (select … union all select … where t5.s = t2.s)`, also in FROM with LATERAL) was planned without the parameters it needs: the error "outer column ref … out of range", or, inside a further subquery, the row one level further out was read, wrong rows without an error
- [x] P18-80 (done) Subqueries could read wrong values of the row they are evaluated for, also on local tables: IN, EXISTS and ARRAY in the SET list of an UPDATE … FROM, or in the select list of an INSERT … SELECT over a join, in a WITH list (DELETE, MERGE and RETURNING lists were right in the cases tried); such subqueries that have a WITH query of their own reading the outer row, in any statement (found below an aggregate); and `SET (a, b) = (SELECT …)` in UPDATE … FROM, with and without WITH, which took the values of neighbouring columns. Wrong values were stored without an error.
- [x] P18-81 (done) ORDER BY with several keys on the result of a GROUP BY or DISTINCT over a join (a subquery, a view, grouping sets) could leave out a key, so that the order was wrong, and with LIMIT the rows, without an error; also on local tables. It happened when two sort columns had the positions of two columns that the join sets equal.
- [x] P18-82 (done) MERGE on a partitioned table with a foreign partition was always refused. As in PostgreSQL, it is refused only if ON (or the condition of a view) does not exclude the foreign partition; rows can be inserted into it and moved to it. One deviation, with the values that RETURNING shows if the server changes the row: 06 §6.
- [x] P18-83 (done) A string literal or NULL in the target list of a subquery lost its type text if the subquery was pulled up: `json_agg(s)`, `array_agg(s)`, `first_value(s) over ()` over `(select 'a' as s from t)` were refused, `s + 1` was accepted. The same for a text parameter of a custom plan in `to_json($1)`.
- [x] P18-84 (done) Comparisons and CASE between types that do not fit are refused everywhere (JOIN ... ON, IN lists, NULLIF, MERGE, RETURNING, with subqueries and functions), with PostgreSQL's messages. Test: `testdata/types/operand_types.sql`. Open: `time = interval` is refused though PostgreSQL has a cast for it, `row(1) = 1` is accepted, sums of integers are shown as bigint in the message, and the caret of `CASE x WHEN y` is at x.
- [x] P18-85 (done) `old` and `new` in RETURNING: `tableoid` was not NULL if there is no old or new row, and in a sublink it was that of the partitioned table; `(SELECT old)` and `(SELECT new)` were NULL if nothing else read the rows; `old.ctid` and `new.ctid` of ON CONFLICT were NULL; `coalesce((SELECT new.id), 1)`, any function with such an argument, was refused for UPDATE and DELETE (since P18-10). Open: EXPLAIN shows neither the name nor `.*` for these in a sublink.
- [x] P18-86 (closed 2026-12-28: the cases below give the answers of PostgreSQL) The analyzer does not see MERGE and the UPDATE, DELETE and INSERT of a WITH query (only their FROM lists): an ambiguous column of a LATERAL subquery in them (`select n` below two tables with `n`) is that of the nearest table instead of 42702. The same statements outside WITH are refused.
- [x] P18-87 (done) A parallel plan sorted the input of an ordered aggregate in the workers also by a SubPlan or by a PARALLEL RESTRICTED function, and ran the branches of UNION with such a function there: with postgres_fdw below them "connections can only be used in a client session". `array_agg(id ORDER BY 10 / d) FILTER (WHERE d <> 0)` failed for the rows that FILTER removes.
- [x] P18-88 (done) A hash join built its table in the workers also when the hashed side has a SubPlan or a function that is not PARALLEL SAFE: with postgres_fdw below it "connections can only be used in a client session".
- [x] P18-89 (done) PREPARE and CREATE FUNCTION accepted MERGE into a foreign table and changes of views that are not updatable, the error came at EXECUTE; MERGE into a sequence did nothing and reported success. The table functions of the core that FROM did not know are there too, with the names and types of their OUT columns. Open: `jsonb_path_query[_tz]` (no jsonpath), `pg_get_aios`, `pg_get_shmem_allocations[_numa]`, `pg_stat_get_recovery_prefetch`, `pg_stat_get_backend_io`, `pg_stat_get_backend_wal`, `pg_stat_get_backend_subxact` (no such data; they stay errors). Found with them, open: CREATE TEXT SEARCH TEMPLATE and PARSER report success and make nothing; pg_rewrite and pg_depend have no rows for the rule `_RETURN` of a view of a user; a text assigned to an array, json[b], point, inet, uuid or tsvector variable of PL/pgSQL does not go through the input function; `r := pg_stat_file(...)` gives a record without field names; the sequence of a serial column gets its OID after the table and not before it.
- [x] P18-169 (done) char(n)[] was taken for "char"[] in many places, so that only the first character of each element was left: UPDATE and INSERT of a foreign table, ALTER COLUMN TYPE, domains (also after a restart and in a dump), fields, PL/pgSQL, the keys of an index. Tests: scripts types/bpchar_arrays and foreign/bpchar_arrays, TestPort_BpcharArrays
- [x] P18-177 (done) replace(x, '', y) inserted y before each character; starts_with took the padding of a char(n) for part of the prefix in PL/pgSQL. Test: script types/replace_empty
- [x] P18-178 (done) time -> timetz took the offset +00 instead of that of the session's time zone, and stored it; time < timetz compared without the cast. Test: script types/time_to_timetz
- [x] P18-179 (done) PL/pgSQL expressions, step 0: a value is assigned with the cast that an INSERT plans, kept by its two types (get_cast_hashentry), and a variable holds the form of its type. `date[] := timestamp[]` and `RETURN` of numeric[] for int[] kept the elements, `time := interval '25:00'` gave 25:00:00, a bit field '011' was read as 11. Design: docs/design/postgres-fdw/20-plpgsql-expressions.md, 2.1. Test: scripts types/plpgsql_assign_casts, types/plpgsql_typed_variables
- [x] P18-200 (done; the commit 5b0121eee calls it P18-190) A parameter with the name of a column was taken instead of the column in RETURNING of INSERT and UPDATE, in ON CONFLICT DO UPDATE, everywhere in MERGE and in the changes of WITH, in FILTER and ORDER BY of aggregates and in DISTINCT ON: wrong values and wrong changes. PL/pgSQL gave no 42702 there, took the variable also under use_column, and under use_variable refused `ORDER BY n` and `GROUP BY n`. Tests: scripts types/parameter_names and types/parameter_names_statements. Open: which of several ambiguous names the 42702 message gives; `n[1]` of an integer variable `n` has another SQLSTATE; json_table and xmltable with COLUMNS.
- [ ] P18-201 [recorded: ledger PFDW-R2] CREATE FUNCTION f(old int) … LANGUAGE sql AS 'UPDATE … RETURNING old' is accepted and the call fails; PostgreSQL takes `old` for the old row and refuses the CREATE (return type mismatch).
- [x] P18-207 (done) Recursion without end in a PL/pgSQL trigger function, or in a set-returning function (SQL or PL/pgSQL, in the target list or in FROM), ended the server: the stack of the goroutine reached 1 GB, all sessions were lost. The check of the depth that scalar functions, procedures and DO had is now in every way into the body of a routine: 54001 as in PostgreSQL. Test: script tables/routine_recursion. Not covered because goopg does not do it: event triggers are stored but not fired, row security policies are not applied (M0134-0163a). Found with it: a cast from the same source to a type of the same name in another schema is refused as existing; INSERT and CREATE INDEX in a function that is not volatile are not refused; TRUNCATE of a table in use is not refused.
- [x] P18-208 (done) A deeply nested json or jsonb text (1000000 times `[`), in a cast, a column, COPY, json_populate_record or json_to_record, ended the server. Now max_stack_depth, which did not exist, limits it: 54001 at the depth where PostgreSQL 18.3 has it (at 2 MB 21800 levels json, 14500 jsonb). With it: json_populate_record lost the values of objects and arrays below 10000 levels (encoding/json reads no more) and made `{}` of an array of more than 6 dimensions without elements; the binary format of jsonb refused more than 10000 levels and gave its error without DETAIL. Test: script types/json_depth. Open: jsonb_build_array called 14000 times on its own result is much slower than PostgreSQL (each call reads the text again).
- [x] P18-209 (done) A chain of 300000 operators (`a + 1 + 1 ...`) ended the server. The parser refuses a tree of more than 11000 levels with 54001 and a stack of more than 10000 symbols with `memory exhausted`, as bison does; PostgreSQL's limits by max_stack_depth are between 2000 levels (CASE) and 10900 (IS NULL), so nothing it runs is refused. A chain of more than 500 terms with AND or OR, which PostgreSQL allows in any length, is a balanced tree; 16000 terms took 11 s, now 0.5 s. With it: walks over the parse tree that stopped without a word at 64 to 400 levels now go to the end: a variable or parameter in an expression of about 130 terms was `column does not exist`, and GROUP BY took deep expressions for the same. Tests: script types/deep_statements, TestTreeDepthLimit.
- [x] P18-211 (done) 8000000 times `(` in a tsquery ended the server; more than 7800 give 54001 now, PostgreSQL stops at 7700. Test: script types/deep_statements. Read with 8000000 to 20000000 levels and safe: arrays, records, multiranges, regular expressions, SIMILAR TO, LIKE, xml, aclitem, regprocedure, to_char. Open: a malformed record or multirange of 20 MB closes the connection (not the server) instead of the error; `int[][]...` with 3000000 brackets as regtype is refused.
- [ ] P18-210 Statements that PostgreSQL runs at once and that take long here, some without reacting to statement_timeout: 3000 times `+ 1` 20 s (exprType goes through the tree below for each operator; the type belongs in the node), `||` and nested function calls 4300 deep, 500 nested scalar subqueries, 1000 nested subqueries in FROM, 3000 nested ROW, 16000 times `and (b = 1 or a = 1)` 8 s, `(a, b) in (...)` with 16000 rows 30 s, UNION ALL of 1500 members 6 s, a chain of 1500 views, jsonb_build_array on its own result 14000 times. Also: walks that give up at 64 to 512 levels and then only choose a plainer plan (ctepullup, derivedpullup, remove_self_joins, unusedoutput, inline_function); num_nulls and other built-in functions accept more than 100 arguments; COPY TO/FROM PROGRAM, IS JSON and to_tsvector(jsonb) are missing.
- [ ] P18-180 [recorded: ledger PFDW-R8] PL/pgSQL expressions, step a: simple expressions are planned once with the variables as parameters, and the kept tree is evaluated. Design: docs/design/postgres-fdw/20-plpgsql-expressions.md, 2.1 to 2.3
- [ ] P18-181 [recorded: ledger PFDW-R8] PL/pgSQL expressions, step b: the other expressions run a kept plan; the casts of assignments are planned and kept. Design: docs/design/postgres-fdw/20-plpgsql-expressions.md, 2.4 and 2.5
- [ ] P18-182 [recorded: ledger PFDW-R8] PL/pgSQL expressions, step c: remove the interpreter's own rules about types (lowerPLpgSQLNode), after the speed is measured. Design: docs/design/postgres-fdw/20-plpgsql-expressions.md, 4
- [ ] P17-197 [recorded: ledger PFDW-R8] PL/pgSQL statements, step d: statements, cursors and queries over foreign tables use kept plans with parameters. Design: docs/design/postgres-fdw/20-plpgsql-expressions.md, 4
- [x] P18-190 (done) The expression of an index was resolved without the catalog: after `create table a2 (a int4range, m int); create index on a2 ((case when a @> 3 then m end));` the statement `insert into a2 values ('[1,5)', 1)` failed ("operator @> requires box operands"; an index on `(a && '[1,2)')` alone took its rows), `analyze a4` failed for an index on `(p * '[1,100)')` ("operator * requires integer operands"), `create unique index on a5 (lower(a))` over two equal ranges reported `Key (lower(a))=()`, `lower(range)`, `((v).field)` and functions of users served no condition, and `pg_index.indclass` and `indcollation` were 0 for expressions. Tests: script types/index_expressions, TestPort_IndexExpressionsAfterRestart. Open: ALTER TYPE ... RENAME ATTRIBUTE does not reach `(v).field` in expressions of indexes, constraints and defaults (the next write reports the old name); a cast by a stable function (enum to text) in an index expression is accepted; an Index Only Scan of a partial index whose predicate reads other columns is not made
- [x] P18-183 (done) PL/pgSQL planned `float8 + 1.5` and every calculation of a floating-point number with another type at each evaluation (170 us). Test: script types/plpgsql_float_arithmetic
- [x] P18-184 (done) float8 -> float4 rounded the shortest text of the double: 0.3::float4 + 1.5 became 1.8000001 instead of 1.8, also in tables. Test: script types/float8_to_float4
- [x] P18-185 (done) `goopg init` ignored LC_ALL, LC_* and LANG and took locale C, so that since P18-162 upper('é') and ILIKE knew only ASCII letters in every cluster made without --locale. Test: TestInitLocaleOfTheEnvironment
- [ ] P18-186 [recorded: ledger M0095-0004m4] Text is ordered and compared by its bytes whatever LC_COLLATE or COLLATE says (as C and C.UTF-8 do); a locale such as en_US.UTF-8 is recorded but not followed, and `goopg init` says so. Needs strcoll's order of the host's libc
- [x] P18-175 (done) in PL/pgSQL, CASE, COALESCE, GREATEST, LEAST and NULLIF over several types returned a value without the cast to the common type: a date became a timestamptz of midnight UTC, a char(n) kept its padding. Test: script types/plpgsql_result_types
- [x] P17-112 (done) Joins of foreign tables with a condition `column IN (SELECT constant FROM … JOIN … USING …)` can fail with XX000 "createPlan: join clause references binding column" (random queries, seed 133466; an error, no wrong rows) Repaired by P17-108: the values of an IN have names. Test: script sublink_value_above_joins.
- [x] P17-101 (done) A parallel index scan or index-only scan returned rows twice while other sessions split pages of the index (inserts, rolled back or not): the participants walked the leaf pages each for itself and claimed them by number, and the right half of a page that split after its owner had read it was claimed by another one. The position is shared now, as in PostgreSQL (`_bt_parallel_seize`, `_bt_parallel_release`): the next page is the neighbour that the page had when it was read. Backward scans too, though the planner makes no parallel one yet
- [x] P17-100 (done) A pushed-down join under a subquery or view did not fetch a column that only a condition of the query reads which is checked in a LATERAL subquery beside it: the column was NULL there and rows were lost
- [x] P17-99 (done) `SELECT k FROM (SELECT count(*) AS k, max(s) AS s FROM t EXCEPT SELECT …) x`: an aggregate that is not read above was dropped although EXCEPT, INTERSECT or UNION compares it, or the statement of the subquery reads it from its WITH query
- [x] P17-130 (done) EXPLAIN (ANALYZE, BUFFERS): a bitmap scan on the outer side of a nested loop had the blocks of the whole loop, sequential scans and the Hash node above a scan had none, a subquery in the select list was not counted in its scan, temporary files and `Index Searches` were not shown. See `testdata/types/explain_usage.sql`.
- [ ] P17-131 [recorded: ledger PFDW-R4] What is left of goopg as a shard and of its EXPLAIN, found with TPC-H Q12, Q18 and TPC-DS Q39:
  - EXPLAIN: no `Planning: Buffers` in text; (done) nodes below a Gather had no `Buffers`, and other sessions were counted, too; each participant has counters of its own now, which the leader adds up, and `VERBOSE` prints those of each worker (left: WAL is still counted for the whole server and not shown below a Gather; blocks of batch files that the leader writes when it ends a shared hash table are those of the Gather, not of the join); the time of a node does not include its select list; `Index Searches` of a skip scan was not compared; `VERBOSE` prints a CASE of type text without `::text`.
  - Instructions against PostgreSQL's: hash join 1.8 times, plain aggregates over a column 2 times, grouped index scan 1.1 times. Numeric division with a divisor of more than 64 bits (an average above about 1844) uses big.Int.
  - (done) `FETCH ALL` built its whole result in memory, and so did a cursor that keeps its rows (SCROLL, WITH HOLD); they keep to work_mem now. (done) The extended protocol kept the result of every SELECT in memory; the rows go to the client as they are read, an Execute with a row limit leaves the plan open like a cursor, and portals end with their transaction. (done, P17-132) Each Execute outside of a transaction block was a transaction of its own. Left: a cursor's `cursor_tuple_fraction` does not reach subqueries, the arms of a UNION ALL and cursors of PL/pgSQL.
  - (done) An index scan with a parameter of a nested loop, plain or bitmap, took the join condition only: for `a = 40 AND k = o.k` an index on (a, k) could not be used, and with one on (k, a) `a > 2` was a filter. See `testdata/types/param_index_local.sql`. (done) Arrays, too, before and behind the join condition: `a IN (3, 4) AND k = o.k` with an index on (a, k). See `testdata/types/param_index_array.sql`. (done) Such a scan with a bound (`a = 3 AND k = o.k AND b > 1`) below a parallel nested loop was an error of the planner. Left: a range before the join condition (`a BETWEEN 3 AND 4 AND k = o.k`), a comparison or an array with a column of the outer table (`b > o.b`, `a = ANY (ARRAY[3, o.v])`), and conditions behind a column that has none (`k IN (7, 14)`, `a = 3 AND b IN (1, 2)`), for which PostgreSQL skips through the index. `tenk1_thous_tenthous` in create_index.sql: a Seq Scan instead of an Index Only Scan with an OR that holds a SubPlan as its filter.
  - (done) EXPLAIN of TPC-H Q15 (a grouped view joined by a nested loop, `total = (SELECT max(total) FROM the view)`): the InitPlan of a condition that moves into a view was shown, numbered and priced in the view and not in the query it is written in, and the sort key and the index condition had the view's column (`supplier_no`) or that of another relation. See `testdata/types/subquery_initplan.sql`. Left: `v.x = (SELECT ...)` over a UNION ALL is not given to all arms where PostgreSQL does it, and is a filter of the Append then; the group key of a UNION has the names of the view; no `Subquery Scan on "*SELECT* 2"`.
  - (done) `count(*)` without a condition, also of a partitioned table, did not consider an Index Only Scan of a narrower index, and such a scan did not take bounds behind an equality (`k = 7 AND a > 5`). The scan reads one index page at a time now; it kept all its rows in memory. `enable_seqscan = off` was ignored for the partitions of a table. (done, wrong rows) Pruning at run time by an index scan with `b = ANY (…) AND a > $1` compared the bound of a with the partition key b. See `testdata/types/index_only_bounds.sql`. Left: `= ANY` goes down the index again for each element before the first entry of the page (`Index Searches` is higher), and a node that reads no column has width 4, not 0.
  - (done) `a IN (1, 2) AND k IN (3, 4) AND b = 5` with an index on (a, k, b) used the first array and at most one bound behind it; the rest was a filter. Plain, index-only and bitmap scans take each column behind an array now: an equality, a further array, then bounds. An array that is no single constant is printed as `ANY (ARRAY[...])`. See `testdata/types/index_array_columns.sql`. (done, P18-255) At most 10000 combinations were looked up, because all were made before the scan; they are made one after the other now, and those without an entry in the index are left out, as `_bt_advance_array_keys` does. Left: `b IS NULL` behind an array is a filter; the `width` of a text column is not the average that ANALYZE found.
  - (done) `x IN (3, 4, y)` was one array, also in the statement for a shard; it is `x = ANY ('{3,4}') OR x = y` now, so an index can serve the parts. See `testdata/types/in_list_columns.sql`. Left: `t.x IN (o.a, o.b)` in a join is `x = ANY (ARRAY[o.a, o.b])` with an index in PostgreSQL, a Join Filter here.
  - (done) Arrays with values that are known when the scan starts (an InitPlan, a column of the outer query of a correlated subquery): each such element counted 0.5 % of the rows and not 1/n_distinct, a bitmap scan did not take them, and an OR of them was a BitmapOr instead of one array. See `testdata/types/runtime_array.sql`. As a join condition such an array was estimated at half of all pairs, and so was an OR in a semijoin. See `testdata/types/any_join_rows.sql`.
  - (done) `max(100)` was an Aggregate again once the table could be read by an Index Only Scan; with a WHERE it always was one. See `testdata/types/minmax_of_constant.sql`. Left: a WHERE with a subquery, and `WHERE false`.
  - No Merge Semi Join over a scan that could be index-only; a Sort over `SELECT *` of a join takes the Merge Join since widths in memory are priced.
- [x] P17-132 (done) The Execute messages up to a Sync are one transaction, from the second one on an implicit block. `INSERT ...; ROLLBACK;` in one Query message committed the insert: COMMIT and ROLLBACK end the implicit block of a message now. `SET TRANSACTION` was refused by the extended protocol and `SET LOCAL` outside of a block had no effect until Sync. CREATE INDEX CONCURRENTLY, CREATE and DROP TABLESPACE, DETACH CONCURRENTLY, DROP SUBSCRIPTION with a slot and COMMIT PREPARED are refused in a block. After PREPARE TRANSACTION the settings were still in the block. See `testdata/dml/implicit_block.sql` and `extended_pipeline.sql`. Left: a portal takes its snapshot at its first Execute, not at Bind; a Query message without a Sync before it commits the pipeline first; the role is not put back when an implicit block fails.
- [x] P17-133 (done) `SELECT ... FOR UPDATE` read and locked all rows before it returned the first, and kept them in memory: a cursor locked more rows than were fetched, and returned those that its own transaction had deleted since. See `testdata/dml/lock_rows.sql`. Left: the new version of a row that is locked and then updated by one transaction does not carry the lock (visible in xmax only).
- [x] P17-134 (done) `SET SESSION CHARACTERISTICS AS TRANSACTION ...` (JDBC: setTransactionIsolation, setReadOnly) was a syntax error, and `SET SESSION <name> = ...` alone in a message read SESSION as the name. See `testdata/dml/session_characteristics.sql`.
- [x] P17-135 (done, wrong rows and lost data) A prepared SERIALIZABLE transaction stayed on the connection: later statements of the session saw its rows as committed, the end of the session took the transaction with it, and no other session could finish it. CREATE SUBSCRIPTION with a slot ran in a block, and did not warn without `connect`. See `testdata/dml/prepared_serializable.sql`. Left: after a restart a prepared SERIALIZABLE transaction has no conflicts any more (predicatelock_twophase_recover assumes some).
- [x] P17-136 (done, wrong results) Advisory locks are locks of a lock manager now. Before, sessions could not share a shared lock, a wait that was cancelled or timed out returned as if the lock was there, unlocking did not look at the mode, `(bigint)`, `(int, int)` and the same key in another database were one lock, a deadlock with a row or a table was not found, ROLLBACK TO kept the locks, and a prepared transaction left them to the session. `pg_locks` has NULL for what does not apply. LOCK ... NOWAIT names the relation, and a deadlock of relation locks has a DETAIL. See `testdata/dml/advisory_modes.sql`. Left: a deadlock of mixed kinds has no DETAIL and is found without waiting for `deadlock_timeout`.
- [x] P17-137 (done) PREPARE TRANSACTION did not look at `max_prepared_transactions` (0 by default, so it is an error now) nor at the length of the name. ROLLBACK TO and an exception block of PL/pgSQL kept the relation locks of the subtransaction to the end of the transaction. COMMIT PREPARED in a failed block did not say that the block has failed.
- [x] P17-138 (done) The modes of a transaction: `transaction_read_only` comes back at the end of a subtransaction (ROLLBACK TO, RELEASE, exception block); after an error in a transaction that a chain began, the next chained one has the modes of the chain; `NOT DEFERRABLE` counts against the default; BEGIN in a block warns, and its modes count; START TRANSACTION has its own command tag; CREATE/ALTER FUNCTION refuses to SET or RESET the three parameters (the function could not be called afterwards). Left: SET TRANSACTION SNAPSHOT, and the check in ALTER ROLE.
- [x] P17-139 (done, wrong values) The value of a parameter is read as by parse_int, parse_real and parse_bool: `effective_cache_size = 1000` without a unit counts blocks, not kB (so does `shared_buffers`), `500us` for a parameter in ms is 0.5 ms, not 500 ms, fractions (`1.5GB`), hexadecimal and octal numbers work, `work_mem` ends at INT_MAX kB, a unit has to be spelled exactly, and errors have the text and hint of PostgreSQL. `vacuum_cost_delay` and `autovacuum_vacuum_cost_delay` had no effect, because the stored text `2ms` could not be read back. `SET x FROM CURRENT` and `SET x TO DEFAULT` of a function were dropped silently. See `testdata/dml/setting_values.sql`. Left: CREATE FUNCTION puts the function into `public` when `pg_catalog` comes first in the search path.
- [x] P17-140 (done, wrong results) Another session read rows of an open savepoint, or of a PL/pgSQL block with EXCEPTION, before the commit: by index, index-only, bitmap and TID scans, in foreign key checks and in the search of rows to change. Concurrent UPDATE and ON CONFLICT could store a second row with the same primary key. postgres_fdw opens savepoints on the shards, so a goopg shard was open to it. The defect is older than the work on postgres_fdw: 63f27f2eb, the commit before it, shows the dirty read, too; its index scans used a visibility function without a resolver of subtransactions. The message of 18824d9c4 names eb0ea3ede as the cause, which is wrong: that commit only kept the behaviour. See the specs `subxact_visibility`, `subxact_writers` and `subxact_serializable`. An insert into a leaf page that another SERIALIZABLE transaction scanned gives no 40001 where PostgreSQL gives one: that is no defect, the result here is serializable and PostgreSQL's error comes from its lock of the whole page.
- [x] P17-98 (done) A parallel nested loop whose inner side has a bitmap scan (a join without an equality) returned each row once for each participant, with default settings too: the executor refused to divide the outer scan, the planner did not.
- [x] P17-97 (done) The leader of a parallel plan or of a cooperative hash build waited for the rows of its workers without looking at the interrupt: when a worker did not end its channel (P17-96), statement_timeout, a cancel, pg_terminate_backend and a fast shutdown did not end the statement either.
- [x] P17-105 (done) One walk (executor/partial_input.go) finds what the participants of a Gather divide, instead of seven that could differ; a Gather without a scan to divide is an error and not wrong rows.
- [x] P17-104 (done) A valid statement was refused with `createPlan: … references binding column …` when a table is joined to a partitioned one whose partitions are read by a parameterised index scan: the check of the plan's columns counted the columns of a partition as if it were the whole table. The check takes such a relation as a whole now
- [x] P17-102 (done) A condition on a value of the outer query (correlated subquery, LATERAL) was not given to the partitions of a table for the choice of their paths: every partition was read whole for each outer row, never by its index (a statement of the comparison: over 20 s, now 1.7 s, PostgreSQL 2.3 s).
- [x] P17-103 (done) Outer joins in subqueries, IN and EXISTS bodies are reduced by the conditions above them before anything is planned; a FULL JOIN without a hashable condition was refused where PostgreSQL makes a LEFT or inner join of it.
- [x] P17-87 (done) An EXISTS or IN with two equalities lost one of them if its table was joined, made unique, before the tables of the other side: too many rows
- [x] P17-93 (done) A statement of a remote cursor was parsed four times on the shard; a plain SELECT copied each scanned row
- [x] P17-123 (was a second P17-94) (done) A hash join in a correlated subplan built its table for each outer row, with a remote statement each time
- [x] P17-124 (was a second P17-95) (done) A correlated subplan sent its remote query again for each outer row where PostgreSQL keeps the rows or rewinds the cursor (foreign scans were ended with the subplan's operators)
- [x] P17-125 (was a second P17-96) (done) The same for the inner side of a LATERAL join, which also built its hash tables again for each outer row
- [ ] P17-147 [recorded: ledger PFDW-R2] CREATE DATABASE and ALTER DATABASE with CONNECTION LIMIT, ALLOW_CONNECTIONS or IS_TEMPLATE report success and change nothing
- [ ] P17-151 [recorded: ledger PFDW-R3] A backward scan of a btree index returns equal keys of a posting list in descending TID order, PostgreSQL in ascending order (`_bt_readpage`): `ORDER BY k DESC` over `(k)` has ties in another order
- [x] P15-83 (done) `extract(...)` was an integer: `extract(year from d)/2` lost its fraction and `date_part('second', ts)` was stored as 4 for 3.5
- [x] P15-84 (done) `CASE WHEN c THEN numeric ELSE 1 END / 2` divides as integers where the ELSE branch is taken
- [x] P15-85 (done) PL/pgSQL: a block with DECLARE inside an integer FOR loop inside another loop crashed the server
- [x] P15-88 (done) Foreign keys and errors of AFTER triggers were ignored for statements inside SQL and PL/pgSQL functions and DO; COMMIT inside DO or a procedure did not run the deferred checks
- [x] P15-89 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `now()` and `current_timestamp` change inside a transaction block (repaired in the later version)
- [x] P15-90 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `SET TRANSACTION ISOLATION LEVEL` after `BEGIN` is ignored without an error; `BEGIN ISOLATION LEVEL …` works (repaired in the later version)
- [x] P15-91 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A function that returns void gives NULL; in PostgreSQL the value is empty, not NULL
- [ ] [recorded: ledger PFDW-R2] `CREATE DATABASE;` and other unfinished CREATE statements end with a syntax error in goopg's own words ("expected TABLE, INDEX, ...") and at CREATE instead of at the end
- [ ] [recorded: ledger PFDW-R4] COPY into a table with a unique index costs three times PostgreSQL's instructions (74000 for each row against 12000 for the index): the indexes are looked up and opened, the key is built and the tree descended several times for each row; numerics with another scale than the column's go through math/big (16-sharding.md §13)
- [x] S-26 (done; the commits of 2026-12-26 call it S-19) `DISTINCT`, set operations, window functions and recursive CTEs kept all rows in memory, `work_mem` did not limit them (hash aggregation: S-18).
  400000 rows at `work_mem` 1 MB: the plans of PostgreSQL, and files where it has them. The hash tables of INTERSECT, EXCEPT and of a recursive UNION stay in memory, as in PostgreSQL
- [x] P16-75 An index on an enum, inet or interval column gave only a part of the rows of a value that fills more than one page; `UPDATE` by it changed only these
- [x] P15-44 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A btree index on a jsonb column is refused; `min` and `max` accept ranges, which PostgreSQL does not have; values of an anonymous record type are compared by their texts
- [x] P16-76 `=`, GROUP BY, DISTINCT, joins and sorts compared the texts of arrays, jsonb, ranges and rows
- [x] P15-41 NULLIF of an array and a literal does not find equal arrays written differently
- [x] P16-72 An index condition with a value outside the type of the column failed (`i4 = 9999999999`, also `<`, `IN`, parameters) instead of finding no row; `i2 = $1` with a float4 parameter 7.1 found 7
- [x] P16-74 DISTINCT, UNION, EXCEPT, IN and NULLIF compared the texts of values: 'v1.10' and 'v1.1' were one row, the intervals '1 day' and '24:00' two
- [x] P15-45 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: a variable of a table's row type has no fields to assign (`r.a := 3`), and `(q.x).a` of a column that is a row fails
- [x] P15-46 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: `RETURN row(...)` whose columns have other types than the result is cast; PostgreSQL refuses it (42804)
- [x] P15-47 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `'{ab}'::char(4)[]` and `::varchar(3)[]` are syntax errors
- [ ] P15-48 [recorded: ledger PFDW-R1; left: INSERT of row(...) into a composite column, DISTINCT over a composite type with json] Accepted, but errors in PostgreSQL: `INSERT ... SELECT row(...)` into a column of a composite type, `row(1,2) = row(1,'x'::text)`, DISTINCT and GROUP BY of a composite type with a json column
- [x] P15-49 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `CREATE TABLE`, `CREATE DOMAIN`, `CREATE TYPE` and `CREATE FUNCTION` accept types that do not exist and make text of them; with a schema the name loses its case in the message
- [x] P15-50 (done, 102ea2d84) Of two composite types with the same name in different schemas, a ROW constructor, a cast and the argument of a function take the wrong one, also in a domain or a field (TestPort_RoutineTypesBySchema, TestPort_RowTypeColumns and TestPort_TypeReferencesFollowRename fail since af828079b)
- [x] P15-52 (closed 2026-12-28: the cases below give the answers of PostgreSQL) An error in the body of a function, DO or rule has no position in the statement, and shows the whole body as QUERY where PostgreSQL shows the statement or expression with a caret
- [ ] P15-53 [recorded: ledger PFDW-R1; left: a btree index on a range type of a user] Ranges: no `isempty`, `lower_inc`, `upper_inc`, `lower_inf`, `upper_inf`, `range_merge`; a range type of a user has no constructor function and no btree index; `subtype_diff` and `canonical` of CREATE TYPE are ignored
- [x] P15-54 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A numeric with a negative scale (`numeric(3,-1)`) is a syntax error, and so is SETOF before the type of an argument
- [ ] P15-55 [recorded: ledger M0149-0046f] hstore has only its type: the operators, the other functions, the casts and the operator classes are missing; COPY in binary format refuses arrays of types of users
- [x] P15-56 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A cast accepts a type of a user that search_path does not find: `'a'::ee` with only `x.ee`
- [x] P15-70 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Accepted, but errors in PostgreSQL: `a @> 1` for a range over a domain (operator does not exist), the quoted type name `"dec"`, `ALTER DOMAIN ... ADD CHECK` with a condition that cannot be evaluated
- [ ] P15-71 [recorded: ledger PFDW-R1; left: the second NOTICE] `%TYPE`: the second NOTICE for a column of RETURNS TABLE is missing, one error points two characters off, and a table named by an unreserved keyword is refused (`begin.a%type`)
- [x] P15-72 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A cast to a type of a missing schema says that the type does not exist, PostgreSQL that the schema does not; `pg_typeof` of a domain column read through a subquery in the select list gives the base type
- [x] P15-73 COPY FROM: an error in an array or `varchar(n)` value has no `column x` in its CONTEXT (part of P15-11 c)
- [x] P15-74 PL/pgSQL has no `FOREACH ... IN ARRAY [SLICE n]`; `variable%TYPE` became text, a type of a column or a row (`t.a%TYPE`, `t%ROWTYPE`) was refused; the length and precision of fields and array elements was ignored in assignments
- [x] P15-75 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: no CASE statement
- [x] P15-76 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: no ASSERT, no `plpgsql.check_asserts`
- [x] P15-77 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: no labels of blocks and loops (`EXIT label`, `CONTINUE label`, `label.variable`, labels after END and their messages), no `function.parameter` in expressions, no ALIAS FOR
- [x] P15-78 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: no cursor variables (bound cursors with arguments, OPEN ... FOR query or EXECUTE, FETCH, MOVE, CLOSE, FOR over a cursor, WHERE CURRENT OF, refcursor parameters)
- [x] P15-79 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: no COLLATE in a declaration, no `COMMIT AND CHAIN` and `ROLLBACK AND CHAIN`, no `x['a'] := ...` for jsonb, FOREACH over an array of anonymous rows fails
- [x] P15-80 (closed 2026-12-28: the cases below give the answers of PostgreSQL) PL/pgSQL: many syntax errors come as `invalid PL/pgSQL DO body: ... at byte n` instead of the message, the position and the context of PostgreSQL; FOR over rows with an undeclared variable fails only when it runs; `new%TYPE` is accepted
- [x] P15-33 `json_build_object`, `json_build_array` and the jsonb ones
- [x] P15-34 Window functions and aggregates inside `ARRAY[]`, `ROW()` and subscripts
- [x] P15-32 `CREATE TABLE AS`, `SELECT INTO` and `CREATE MATERIALIZED VIEW` stored `text[]`, `int2[]` and `oid[]` results as empty arrays; `ARRAY[1, 2.5]` was `integer[]` instead of `numeric[]`
- [x] P16-70 `SELECT ... FOR UPDATE` over a parallel hash join or below a Gather returned rows without a lock on them; a query with row marks is serial now, as in PostgreSQL
- [x] P16-71 `SELECT ... FOR UPDATE` gave wrong rows when a join condition in FROM had a correlated subquery
- [ ] P16-78 [recorded: ledger M0146-0028h] `parent p LEFT JOIN (SELECT c.*, true AS linked FROM child c) ss ON p.k = ss.k`: the subquery is not pulled up below an outer join (no PlaceHolderVar), so child.k is not known to be unique **Done: operands whose outputs are plain columns, on every side and with joins in the body (design 12, section 8).** **EXISTS and IN in the body and in ON clauses, if they read the nullable side only.** **Constants and expressions as outputs.** Left: views with a sublink in WHERE; bodies with a sublink below a FULL JOIN
- [ ] P16-79 [recorded: ledger M0146-0005dl] A join of a table with itself on a unique column is not removed (`enable_self_join_elimination`, `remove_useless_self_joins` in analyzejoins.c): `select * from (select * from l1) s, l1 where s.a = l1.a` stays a hash join.
- [x] P16-80 `a LEFT JOIN b ON a.k = b.k AND b.w > 10 WHERE b.k IS NULL`, an anti join in PostgreSQL (reduce_outer_joins): goopg kept the left join if another column of b was read, checked `b.w > 10` at the join and not in the scan of b, planned a join on the right side alone, and never joined partitionwise. Also for RIGHT and FULL joins, joins in parentheses, USING, and IS NULL above a view (design 12, section 8)
- [ ] P16-81 [recorded: ledger M0145-0030] no Merge Right Anti Join, neither for NOT EXISTS nor for P16-80: with an index on the nullable side goopg sorts both sides
- [x] P16-82 `FROM local, b, c WHERE b.k = c.k`: b and c were never joined first, since a join with its own condition inside did not count as unconnected (joinrels.c); with b and c on one server, or partitioned the same way, no join was sent
- [x] P16-83 a LATERAL subquery that is an operand of JOIN (`pa a CROSS JOIN LATERAL (SELECT b.w FROM pb b WHERE b.k = a.k) s`, and LEFT JOIN LATERAL ... ON true) is pulled up, and joins of shards with it are sent. Left: a condition of an outer join inside it that reads an operand outside; with a comma, a RIGHT JOIN in the body is not reduced by the WHERE clause above; columns that only the pulled subquery reads are fetched from a join too
- [x] P16-86 (done) PRIMARY KEY, UNIQUE, EXCLUDE and CREATE UNIQUE INDEX of a partitioned table were accepted without the columns of the partition key, so rows with equal keys in two partitions were stored; now the errors of DefineIndex, also for ATTACH PARTITION and sub-partitioned tables
- [ ] P16-87 [recorded: ledger PFDW-R4] (later, performance) Each shift and reduce of the parser copies a `yySymType` of 2224 bytes: a general cost of all statements that are parsed
- [x] P14-90 `DROP TABLE` of a table that a foreign key refers to succeeds and leaves the key; `DROP SCHEMA ... CASCADE` misses foreign keys, defaults and views outside the schema (both by `performDeletions`)
- [x] P14-91 A subscriber did not find rows by keys (or whole rows, REPLICA IDENTITY FULL) with numeric, float, date, time or bytea columns: UPDATE and DELETE were skipped with a log line, and a NULL in the old row matched any value
- [x] P14-92 A publisher sent `timestamptz` without a zone; a subscriber in another time zone stored another instant
- [ ] P14-93 [recorded: ledger PFDW-R4] (later) Every stop writes the visibility map and free space map of every relation again and syncs each file, changed or not (`SaveVM`, `SaveFSM` in initdb/open.go): 47 s for a server that had done nothing since its start (1217 `_fsm` and 35 `_vm` files, on a busy disk); `goopg stop` gives up after 30 s with an error although the server ends later
- [x] P14-95 A running standby followed only some changes of the primary's catalogs: after TRUNCATE, REINDEX, DROP INDEX, a rewrite by ALTER TABLE or a changed constraint it read index files that were gone ("short read at block"), a changed column type was decoded as the old one, and new indexes were unknown. After its promotion it did not maintain them, so that after the next restart unique indexes and primary keys lacked rows. The catalog is read again from the heaps after such a commit
- [x] P14-96 In a cluster taken over from PostgreSQL, CREATE EXTENSION, EVENT TRIGGER, PUBLICATION, FOREIGN DATA WRAPPER, SERVER, LANGUAGE and TABLESPACE ended the connection by a panic (names in the catalog's indexes are cstrings), and a sequence that had been altered began again at its start (its file is not named by its OID)
- [ ] P14-97 [recorded: ledger PFDW-R9] (later, permissions) GRANTs that PostgreSQL has written are not read: `relacl` is NULL on a standby of PostgreSQL and in a cluster taken over from it
- [x] P14-98 (done, design 22) `bt_index_check` does not find `pg_toast.pg_toast_N_index` (relation does not exist)
- [x] P14-89 `DROP SCHEMA` without `CASCADE` dropped a schema that still had members
- [x] P16-63 Tid Scan for `ctid = value` and `ctid = ANY(array)` in SELECT, UPDATE and DELETE; goopg reads the whole table (380 to 450 ms for 300,000 rows, PostgreSQL 0.3 ms), and postgres_fdw sends `WHERE ctid = $1` for each row that it changes
- [x] P16-64 UPDATE and DELETE read the whole table although EXPLAIN shows an Index Scan (all but UPDATE with one equality key); part of P16-11
- [x] P16-65 A bitmap scan gave the ctid of the old version after a HOT update: `SELECT ... FOR UPDATE` left the row out, and postgres_fdw's UPDATE on a goopg shard failed with 40001
- [x] P16-68 A statement that changes a row of a large table (more than a quarter of the buffer pool) whose page an open scan of the same statement had latched waited for itself for ever; the scan latches the page for each row now
- [x] P16-69 Page-at-a-time sequential scans as in PostgreSQL (heap_prepare_pagescan): one shared latch per page, the visible rows are collected under it, then only the pin is kept; for small and large tables, serial and parallel; a check in test builds for a latch that is held twice or while a row is returned
- [x] P16-67 Cursors: FETCH ABSOLUTE, RELATIVE and LAST run as FORWARD n (wrong rows); no INSENSITIVE, ASENSITIVE, BINARY; NO SCROLL is ignored; pg_cursors is empty; FOR UPDATE returns a row that the transaction changed after DECLARE
- [x] P16-66 `UPDATE`/`DELETE ... WHERE CURRENT OF` on a partitioned or inherited table changes the rows of all members that have the ctid of the cursor's row
- [x] P14-15 Data-modifying WITH row by row, EXPLAIN as CTE (§12)
- [x] P17-10 `ModifyTable` for trees and foreign members; `ModifyTree` and the remaining loops removed (§6)
- [ ] P14-16 [recorded: ledger M0110-0001e2; enums and other types only; two composite types with one name in two schemas can exist] Types, functions, roles and the other names exact, types by schema (§5.4, 5.5)
- [x] P14-17 Transition tables for statement triggers (§9)
- [ ] P14-9 [recorded: ledger PFDW-R2] Before-images for types and column lists; `MutateTable`; plan cache; lock levels of ALTER TABLE (§8)
- [ ] P16-14 [recorded: ledger PFDW-R3] Ordered inputs for DISTINCT and windows; pathkeys through views (§8)
- [ ] P16-15 [recorded: ledger PFDW-R3; the two cases that were run have the Memoize] Memoize for any parameterised inner path; parameterised joins and subqueries (§8)
- [x] P16-16 Permission checks before execution (§8), with column rights, views, MERGE, REFRESH, EXPLAIN
- [x] P16-22 (done) Constants in ORDER BY / GROUP BY / DISTINCT ON (`ORDER BY 'x'`) were accepted; PostgreSQL: 42601. Test: tables/constant_sort_items
- [ ] P16-23 [recorded: ledger M0149-0001h1a81a; left: pg_views] PL/pgSQL `DECLARE c CURSOR FOR`; pg_dump of a view with `*` that cannot be deparsed writes unqualified names and loses the column list; `pg_views` is missing
- [x] P16-24 Ownership is not checked for DDL: any role can `ALTER TABLE ... OWNER TO` itself, add columns, create indexes, lock tables, replace views of other roles. Matrix of statement x object kind against PG 18.3
- [x] P16-25 Role statements: options are searched in the statement text, literals included (`PASSWORD 'a superuser b'` makes a superuser; with P16-24); `IN ROLE` is ignored; a CREATEROLE user gets no ADMIN OPTION on the roles it creates; CREATE/ALTER ROLE survive ROLLBACK
- [x] P16-28 `SELECT t.*, generate_series(1,2) FROM t` returns the row as one column; `GROUP BY 1, 2` with a star in the list is refused ("position 1 is not in select list")
- [x] P16-29 (done, 6616e0e72) A superuser's UPDATE, DELETE or MERGE on `pg_proc` or `pg_constraint` fails with XX001 "could not read tuple (0,1)", even with WHERE false; row locks on joined system views are accepted (0A000), and MERGE into `pg_settings`
- [x] P16-30 Wrong results seen by the P16-28 work: `MERGE ... RETURNING *` without the source columns, `row(a.*)` nested, set-returning functions only in ORDER BY do not multiply the rows, `VALUES ... WITH TIES`, `EXISTS (SELECT 1/0)`
- [ ] P16-31 [recorded: ledger PFDW-R1] Accepted without error: `x IN (SELECT null)` for an integer x (the others of this entry are refused now)
- [x] P16-32 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Rejected although valid: (done: `(y).*` of the row of a table that a subquery returns; test types/fields_of_pulled_row) columns that differ only in case (to be checked again), column definition lists of other functions than `json_to_recordset` (to be checked again)
- [x] P16-33 Views: a view over a composite function fails when the type gains a column, DROP TYPE CASCADE leaves the view behind, pg_dump of a view that cannot be deparsed loses its column list
- [ ] P16-34 [recorded: ledger PFDW-R2; left: ALTER POLICY ... RENAME, names created in public] `ALTER POLICY ... RENAME` and `ALTER TRIGGER ... RENAME` are syntax errors; `SET SCHEMA pg_toast` for types and functions not compared; unqualified collations, conversions and text search objects are created in public whatever search_path is
- [ ] P16-35 [recorded: ledger PFDW-R2; left: GRANT on languages and tablespaces] Statements that are accepted and do nothing: ALTER MATERIALIZED VIEW RENAME/SET, ALTER OPERATOR OWNER/RENAME/SET SCHEMA, ALTER DOMAIN SET SCHEMA/VALIDATE, ALTER AGGREGATE SET SCHEMA, GRANT on tablespaces and languages, many COMMENT ON kinds CREATE RULE does nothing and says nothing.
- [ ] P16-36 [recorded: ledger PFDW-R2; left: OWNED BY a table of another owner; the others that were run are right] Wrongly accepted: ALTER SEQUENCE OWNED BY a table of another owner, DISABLE TRIGGER ALL by the owner, DROP COLUMN with a dependent view, foreign keys between temporary and permanent tables; ALTER DEFAULT PRIVILEGES IN SCHEMA does not reach an unqualified CREATE TABLE; CREATE and ALTER ROLE are not transactional
- [x] P16-37 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Set-returning functions in window clauses and in GROUP BY only (0A000); TABLESAMPLE arguments with outer references; `EXISTS (... OFFSET 0)` becomes a semi join
- [x] P16-38 21000 is missing for `r3.a <> all (select (select max(r13.a) from t4 r14) from t4 r13)` when the outer input is empty (joins-fuzz on pfdw-w2; shortened form does not show it)
- [x] P16-39 (1373dc4ab, for wave 3) `statement_timeout` and a cancel do not stop planning
- [x] P16-40 The whole row of `left join lateral (select b.w) u on true` is NULL instead of `()`
- [x] P16-41 `UPDATE ... FROM s1 JOIN s2 USING (x)` and DELETE USING do not find `s2.x`; `CREATE TABLE AS SELECT t FROM t` fails since P16-28
- [x] P16-42 A column alias list that reuses names of other columns (`FROM s AS x(b, a)`) reads the wrong index: rows are missing
- [x] P16-43 `v = v` on a row with a NULL field gives NULL instead of true; `$1.a` in SQL functions and `table.function` are not supported
- [ ] P16-44 [recorded: ledger PFDW-R2] `FROM ONLY t x(b, a)` is a syntax error
- [x] P16-45 A user-defined `=` in a btree or hash operator family is not used for merge or hash joins; with P16-10 a FULL JOIN on one fails (0A000), it ran before
- [x] P16-46 Virtual generated columns are not expanded in the planner: filters on them are priced too low (generated_virtual: nested loop instead of hash join)
- [x] P16-47 (closed 2026-12-28: a5e976f91 takes fewer instructions than 63f27f2eb in 9 of 9 read-only runs) pgbench takes 2 to 7 % more instructions per transaction after wave 2 than after wave 1: find what costs it
- [ ] P16-48 [recorded: ledger PFDW-R1; ORDER BY ... USING with an operator class works; merge and hash were not run] The support functions of a user-defined operator family are used by no sort, merge or hash; `ORDER BY ... USING` such an operator is 0A000
- [x] P16-49 (done) An index on a user's function was used neither for WHERE nor for ORDER BY and had no statistics: its key type was looked up without a catalog, so the index had the old key format without order. EXPLAIN shows an inlined function as PostgreSQL does. Along with it: keys that are domains and arrays; `CREATE INDEX` looked for the function's volatility in the database postgres; ALTER COLUMN TYPE did not refuse a type that the function of an index does not take, which lost the entries; the expression is resolved once for a statement instead of for each row (CREATE INDEX on 100,000 rows 0.9 s -> 0.13 s). `id::int` on an integer column kept its cast, so that no index was used. Tests: tables/index_user_function, tables/cast_to_own_type
- [ ] P17-207 (done: ORDER BY over UNION ALL and UNION of partitioned foreign tables merge the partitions that the servers sort, as PostgreSQL; test foreign/sharding_union) Left, plans and texts only: a branch of a UNION that is a join is sorted whole, PostgreSQL has a Merge Join over the sorted partitions; a branch with other types than the result has no `Subquery Scan on "*SELECT* 2"`; for `select id + 1, cust from o union select oid, no from l` EXPLAIN shows `(l.oid)` as a sort key and `o.id` in the Output of Unique; the branches of EXCEPT and INTERSECT, and of a UNION with a constant branch, are sorted by the coordinator and not by the shards; a UNION that is a subquery in FROM is sorted again for the merge join over it, and has no `Inner Unique` (test TestPort_PostgresFdwShardingUnions, three shards); a branch of such a UNION that is partitioned by range on the first key is a Merge Append, in PostgreSQL an Append
- [ ] P17-208 Plans and texts only: no Parallel Append over partial groupings of the partitions; a partial scan has no cost of the scan/join target (`Parallel Seq Scan` 2524 instead of 2530 for `group by cust + 1 - 1`); the width of a scan with expressions in its target is that of the whole row; a sort key that is computed a second time by the members is shown twice in their Output
- [ ] P17-229 Data race, harmless as far as read: DropRelBuffers, invalidateRel, DropDatabaseBuffers and ReplayTruncated (bufpool.go) read a slot's tag without a lock while pinLoad or pinNewXID writes it. The state is read before the tag and has a generation that each reuse of the slot changes, so that a wrong tag makes the CompareAndSwap fail, or marks a load that writes the generation again. PostgreSQL looks at the tag without a lock too. 82 of 104 reports of a load with DDL, COPY, asynchronous foreign scans and parallel queries; those three last had none of their own
- [x] P17-231 (done) VACUUM, ANALYZE and autovacuum released their lock on the table at once and had none on its indexes, so that REINDEX, CREATE INDEX and DROP INDEX ran beside them. They hold PostgreSQL's locks to the end of the transaction, and an autovacuum is cancelled by one who waits for it (DS_BLOCKED_BY_AUTOVACUUM). Found with it: DROP INDEX locked the index before the table (deadlocks); DROP INDEX CONCURRENTLY waited for all transactions and could hang; lock_timeout did not end the wait of REINDEX CONCURRENTLY; a lock just granted counted as a wait (false deadlocks). System catalogs are not locked, as before; the gate serves them. Tests TestPort_VacuumLocks, TestPort_IndexBuildsBesideVacuum
  To see it: a table with 20,000 rows and `autovacuum_vacuum_cost_delay = 100, autovacuum_vacuum_cost_limit = 20`, autovacuum_naptime 1 s, delete a third, `reindex table` while pg_stat_progress_vacuum has a row: 42 ms, the vacuum is at page 4 of 607. A repair needs a lock identity for autovacuum, its cancellation by a waiter, SKIP_LOCKED
- [x] P17-232 (done by P17-139) `vacuum_cost_delay` and `autovacuum_vacuum_cost_delay` had no effect as settings: they were kept as text with their unit, which the executor could not read. Test misc/real_unit_test.go
- [ ] P17-233 `VACUUM VERBOSE` prints none of PostgreSQL's INFO messages
- [ ] P17-234 `SET seed = 0.5` is `unrecognized configuration parameter`, PostgreSQL has the setting (the rest of this entry, the reading of integer settings, was done by P17-139). With it: random(), setseed() and random_normal() share one generator of the process; PostgreSQL has one for each session (pg_prng), and the same numbers after the same setseed(); setseed(2) is accepted; the bounds of random(min, max) give 22003 for 22023
- [ ] P17-205 [recorded: ledger PFDW-R2] `exclude using btree (f(a) with =)`, an expression in an exclusion constraint, is a syntax error
- [ ] P17-206 [recorded: ledger PFDW-R2] Catalogs: pg_index.indcollation is 0 for a column without a COLLATE clause, and indclass for an expression key; pg_statistic_ext.stxkeys is empty; `to_json(indkey)` gives a string instead of an array
- [ ] P17-225 [recorded: ledger PFDW-R7] Data race: VACUUM and ANALYZE, also those of autovacuum, replace `catalog.Table.Stats` under the catalog's lock (UpdateRelStats, SetTableStats, SetRelAllVisible), the planner of another session reads the field without it. The pointer is replaced as a whole, so that no value is torn, but one plan can be made of old and new numbers; PostgreSQL changes a relcache entry only where a session accepts invalidations. About 150 uses and 28 copies of the table: a statement needs its own view of the statistics.
  `go build -race`, autovacuum_naptime 1 s, 6 sessions with EXPLAIN of 7 joins, 2 with UPDATE, 90 s: 154 reports. The first: write catalog.(*InMemory).UpdateRelStats catalog.go:14530 < vacuumOp.vacuumRelation vacuum_relation.go:160 < AutovacuumWorker.vacuum; previous read optimizer.columnStatsByName pathparamindex.go:1228 < examineJoinVar joinselectivity.go:245 < hashKeyBucketsOf < addPathsForJointype
- [x] P17-201 (done, test: script types/restricted_search_path) CREATE INDEX, REINDEX, ANALYZE, VACUUM, CLUSTER and the filling of a materialized view ran functions with the search path of the session; it is `pg_catalog, pg_temp` now, while the names in the expressions and the query themselves are the stored ones. Recorded only: PostgreSQL runs this work as the owner of the table too (SECURITY_RESTRICTED_OPERATION), and `restrict_nonsystem_relation_kind = 'view'` has no effect
- [x] P17-202 (done, test: script tables/index_only_expression) An index-only scan was not planned for an index with an expression key (`(abs(id), id)` for `select id ... where abs(id) = 60`), nor did it have the order of the expression.
  As in check_index_only, the columns that the statement reads must be other keys of the index: the value of the expression itself is not taken from it. EXPLAIN VERBOSE shows the schema of a Bitmap Heap Scan's table
- [ ] P17-262 An index on an expression with an array as value (`((a || 1))`, `((a[1:1]))`) is not used: such keys have no tuple format (pgIndexKeyTypeOID), and newExprKeyView needs one. An index on an array column is used, but has no entries for NULL
- [ ] P17-226 [recorded: ledger PFDW-R7] Data race: a reload of the configuration writes `Variable.Value`, a string of two words, while other goroutines read it without a lock: a reader can get the address of one value with the length of the other
  Same run: write misc.(*Registry).ApplyReloadEntries guc.go:817 < Server.reloadConfig < pg_reload_conf(); previous read autovacuum.(*Launcher).setting launcher.go:171 < napTime < sleepTime
- [x] P16-50 (done before) PL/pgSQL: no CURSOR declaration, no `EXECUTE ... INTO a, b`, no `$q$` in RAISE; bit(n) variables did not check their length
  Now used for WHERE, except an index on a function of a user: `pgIndexExprKey` types the key without a catalog, does not find the
  function, and leaves the index in the old key format, for which newExprKeyView makes no path. PostgreSQL uses it
- [ ] P16-51 [recorded: ledger PFDW-R4] `TestTPCHScaleLoadAndQueryRun` cannot finish Q20: give its tables the indexes of the TPC-H schema, or compare the plan and the time with PostgreSQL on the same tables
- [x] P16-52 Rows lost without an error: a nested loop or LockRows over a hash join switched off the read-ahead of a filter below only after opening it (since `ffe1d020f`)
- [x] P16-53 The body of a view sees the CTEs and columns of the statement that uses it: `WITH t AS (...) SELECT ... FROM view_over_t` reads the CTE, and a DELETE deletes the wrong rows
- [x] P16-54 A view that reads itself made every statement over it plan without end since views are pulled up (wave 3 only); 42P17 now
- [x] P16-55 `INSERT INTO t AS x (b, a) ...` ignored the list of columns and stored the values in the first columns of the table
- [x] P16-56 Two `IN`, `NOT IN` or `op ANY/ALL` subqueries of one statement that read the outer row shared one result in SET, RETURNING, MERGE and ON CONFLICT
- [x] P16-57 A subquery in SET, RETURNING or MERGE that reads the ctid of the target row gets a wrong value
- [x] P16-58 Outer joins lost rows: `rel.* = rel.*` beside another equality in ON; RIGHT JOIN with an empty left side over a parenthesised join that reads the enclosing query
- [x] P16-60 (done before) An index on an expression served no condition: `where a*2 = 20` with an index on `(a*2)` was a Seq Scan
- [x] P16-61 count(DISTINCT) and others over a LATERAL subquery that cuts a string out of the outer row gave wrong values
- [x] P16-62 (done before) Planner settings (enable_hashjoin ...) did not reach statements run by PL/pgSQL EXECUTE
- [ ] P14-114 ON CONFLICT: a row that loses the race keeps its xmin when it is killed (`heap_abort_speculative` makes it invalid), so another session that inserts the key waits for the whole transaction; and an inserter that meets a speculative row in a second unique index waits for the transaction and not for the speculative token. Both can be a deadlock (40P01) that PostgreSQL does not have (design 10, section 26)
- [x] P14-115 (done, design 22) A PostgreSQL standby of goopg, or PostgreSQL started on its directory, crashes when it reads a value out of line: the TOAST table is a file beside the table (relfilenode + 100000000) without rows in pg_class, pg_attribute and pg_index and without an index, `reltoastrelid` is 0, and the pointer has goopg's own form (number of chunks) and not `varatt_external`. P14-66 and P14-82 need the same change. Short values, also after a short varlena without padding, and values compressed in line are read
- [ ] P18-213 The same standby crashes when it reads a jsonb column: goopg stores jsonb as text and not as JsonbContainer
- [x] P16-89 PL/pgSQL: a whole row of a table whose name is a variable too (`SELECT n::text FROM n` with a variable n) reads the variable; PostgreSQL raises 42702 "column reference is ambiguous". Done: 42702 as in PostgreSQL
- [x] P15-30 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `row_to_json(x)` of a view with column aliases gives the aliases as names, PostgreSQL the names of the columns of the view
- [x] P15-31 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Multiranges are plain text: the input is not checked or put in canonical form, and there are no constructors, operators, `range_agg` or `range_intersect_agg`
- [ ] P16-59 [recorded: ledger PFDW-R6; left: SET (a) = (5); the partial index was not run] (done: `SET (a, b) = row(x.*)` was refused, also in ON CONFLICT and PL/pgSQL; test tables/assign_row_star) `SET (a) = (5)` is accepted; a wider predicate infers a partial index; an ORDER BY key known from an equality is not removed
- [ ] P16-26 [recorded: ledger M0134-0065; the statement is refused now (0A000), base ignored the rule] Rules (`CREATE RULE`) are stored and never applied; the action is kept and printed (`pg_get_ruledef`, `pg_dump`) as the text of the statement, so it does not follow renamed objects and its literals are read under the settings of the reading session
- [ ] P14-111 [recorded: ledger M0146-0077] WHEN and `tgenabled` of AFTER triggers are looked at when the trigger fires, in PostgreSQL when the row is queued (TriggerEnabled in AfterTriggerSaveEvent): functions in WHEN run later, between the triggers
- [ ] P14-112 [recorded: ledger M0134-0078] `information_schema.triggers` is missing
- [ ] P14-113 [recorded: ledger PFDW-R6] `suppress_redundant_updates_trigger` is missing; firing it raises an error
- [ ] P14-116 [recorded: ledger PFDW-R6] NEW and OLD are variables of the table's type; PostgreSQL's are of type record. So `new := row(...)` and `SELECT ... INTO new` convert the values to the types of the columns, where PostgreSQL takes the row as it is and refuses another structure at RETURN (42804), and a field of NEW after `new := NULL` is NULL instead of the error "record \"new\" is not assigned yet"
- [ ] P16-88 [recorded: ledger PFDW-R6] CREATE TRIGGER: `UPDATE OR UPDATE OF a` is accepted (PostgreSQL: "duplicate trigger events specified"); `CREATE CONSTRAINT TRIGGER ... FROM table` is a syntax error
- [ ] P16-27 [recorded: ledger M0110-0001e2; left: the types; the constraint names are right] A type name can exist in one schema only (see P14-16); names of foreign keys over several columns (`t_a_fkey`, PostgreSQL `t_a_b_fkey`)
- [ ] P16-21 [recorded: ledger M0134-0163] Row security: policies are stored but hide no row (ledger 0149-0122)
- [ ] P16-17 [recorded: ledger M0146-0013] `security_barrier` views as subqueries, leakproof test (§7)
- [ ] P16-18 [recorded: ledger PFDW-R3; the local aggregates that were run are right] `GetForeignUpperPaths` per stage; hypothetical-set and VARIADIC aggregates (§8)
- [ ] P15-9 [recorded: ledger PFDW-R1; the cases that were run are right] Functions by `oprcode`/`castfunc`; make_interval, OVERLAPS, jsonb_typeof, inet, array `=`, point; formatting.c input
- [ ] P15-10 [recorded: ledger PFDW-R1; left: a qualified operator class in CREATE INDEX] `USING` and sorting by a user's operator class; qualified class in CREATE INDEX
- [ ] P15-11 [recorded: ledger M0095-0004h2] Error context stack: a) PL/pgSQL, SPI, SQL functions, b) lock waits, c) COPY, d) partition DETAIL, DROP ROLE, type names
- [x] P15-21 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Composite fields lose their typmod; float4 arithmetic keeps text digits; `ALTER COLUMN TYPE x[]` ignores the brackets
- [x] P15-22 (closed 2026-12-28: the cases below give the answers of PostgreSQL) A column-level `CONSTRAINT name` is lost for REFERENCES and PRIMARY KEY; CHECK, DEFAULT and CREATE AGGREGATE accept unknown functions; the position of a bad literal in a UNION branch points at the first branch
- [x] P15-23 (done before) `FOREACH` in PL/pgSQL; `array_replace`, `range_agg`, `to_jsonb`; `COPY ... WITH ;`
- [x] P15-24 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Seen by the P15-20 work: `f * '1e200'` gives Infinity instead of an overflow error; `pg_typeof` prints a number inside PL/pgSQL; `'101'::bit` is not cut to one bit; `char(n)[]` elements compare with their padding; a user's function named like a built-in is not considered for every argument type; width_bucket with an array; `@`, `|/`, `||/`
- [ ] P15-81 [recorded: ledger PFDW-R1] `deterministic = false` of a collation is stored and ignored: values are compared by their bytes, so rows are missing without an error.
  `create collation ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false); create table n1 (t text collate ci); insert into n1 values ('abc'), ('ABC');`
  `select * from n1 where t = 'aBc'` gives 2 rows in PostgreSQL and none here; `group by t` and `distinct` give 1 group and 2 here; `create unique index on n1 (t)` fails and is accepted here. LIKE, hash and merge joins and the keys of indexes are concerned as well
- [x] P15-25 `(1::numeric/1) * 3e-05::float8 <= 1` is false: numeric times float8 below 1e-4 compares wrongly
- [x] P15-27 Under DateStyle DMY a date literal in `SELECT`, `UPDATE ... SET` or `WHERE` inside a function is read as MDY (fixed on pfdw3-types, fb7f64a9c)
- [x] P15-28 PL/pgSQL replaces a variable's name in the column list of INSERT: `declare d date; ... insert into z(d) values (...)` is a syntax error
- [x] P15-26 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `INSERT INTO t(a[1])` is a syntax error; literals in a column DEFAULT and in BEGIN ATOMIC are read under the settings of the executing session
- [x] P17-21 `INSERT ... ON CONFLICT ON CONSTRAINT` with an exclusion constraint fails with "short read at block"
- [x] P17-20 `PARTITION OF` rejects or drops constraint forms (NO INHERIT, UNIQUE, PRIMARY KEY, FOREIGN KEY, REFERENCES); conditions are not moved into views of partitioned tables
- [x] P15-13 (closed 2026-12-28: the cases below give the answers of PostgreSQL) pg_stat_get_activity
- [ ] P17-8 [recorded: ledger PFDW-R3] Restrictions, one-time filters and target lists in the members (§7)
- [x] P17-22 Inherited statistics: ANALYZE of a partitioned table or a parent collects them for all trees (now only with foreign members), and the planner uses them; default selectivities now
- [x] P17-24 GROUP BY, ordered-set aggregates and text states over a partitionwise hash join returned empty strings (since 75b180073)
- [x] P17-25 enable_partitionwise_join is on by default; PostgreSQL has off
- [x] P15-29 json_agg, jsonb_agg, json_object_agg, jsonb_object_agg return NULL
- [x] P17-11 Partitioned join relations: outer, semi, anti, n-way, foreign children (§8)
- [x] P17-12 Partitionwise aggregation, full and partial (§9)
- [x] P17-200 (done) Wrong rows: a correlated sublink that calls a function (SQL that is not inlined, or PL/pgSQL) went on with the outer value that a sublink of the function had set. Test: tables/function_sublink_params
- [x] P17-209 (done) ORDER BY on a CASE, a test (IS NULL, IS DISTINCT FROM, IN) or extract() over partitioned foreign tables was sorted locally; it is sent to the servers and merged. Scans of partitions have the cost of the scan/join target, so that a grouping by an expression chooses as PostgreSQL does. EXPLAIN showed a wrong column for sort keys that the members of an Append compute. Tests: foreign/sharding_expressions, tables/partition_target_columns, types/case_literal_text
- [x] P17-224 (done) TestInsertFillsMissingColumnDefaultCurrentTimestamp failed on a busy machine: it took its lower bound after the start of the transaction, which is the value of current_timestamp
- [x] P17-227 (done) Data race: VACUUM looked whether a page is new before it had a lock on the page, while an INSERT or a prune wrote its header
- [x] P17-226 (done) Data race: a reload of the configuration wrote `Variable.Value`, a string of two words, while other goroutines read it. The variables of a Registry are replaced now, not written; a session takes the new ones with its next message, as in PostgreSQL. Tests: TestReloadBesideReaders, TestAcceptReload
- [x] P17-228 (done) Data race: a reload wrote checkpoint_timeout, max_wal_size and checkpoint_completion_target while the checkpointer read them
- [x] P17-230 (done) Data race: CREATE TEMP TABLE, VIEW and SEQUENCE wrote the owner, a string, into a relation that is registered already, while the end of another session compared it: a length without its address stops the server
- [x] P17-204 (done) Wrong rows were accepted: a unique index with NULLS NOT DISTINCT over an expression did not refuse a second NULL; one with a predicate refused rows because of rows that are not in it. The check asks the index now. Tests: tables/nulls_not_distinct_keys, TestPort_UniqueUnderConcurrency
- [x] P17-273 (done; came with P14-26, 30e6c4187) A foreign key was violated without an error when another session moved the referenced row to another partition at the same time: the old row had no HEAP_KEYS_UPDATED, so that FOR KEY SHARE and the check of the key did not wait. PostgreSQL's heap_delete sets it. Test TestPort_LocksOfMovedRows (91 cases against PostgreSQL); the isolation spec partition-key-update-1, which showed it as SKIP, must pass now
- [x] P17-281 (done; came with P17-226, de78f1f76) The loops of the logical replication apply, parallel apply and tablesync workers did not see a reload of the configuration (`debug_logical_replication_streaming`, `max_parallel_apply_workers_per_subscription`, `wal_receiver_status_interval`, `wal_writer_delay`): the settings of a session stay until AcceptReload, which only the statements of the workers called. All other processes read the server's settings directly. Tests TestWorkerSettingSeesReload, TestPort_Subscription023TwoPhaseStream
- [x] P17-274 (done; as old as the base) The WAL record of a row that an UPDATE moved to another partition did not say so (XLH_DELETE_IS_PARTITION_MOVE): after a crash, or on a promoted standby, a statement that had waited for the prepared transaction with the move took the row for deleted instead of failing with "tuple to be locked was already moved to another partition". The bits of xmax in the records of delete, update and lock are those of PostgreSQL. Test TestPort_RowLocksOfPreparedTransactions
- [ ] P17-275 (older, base the same; recorded only, ledger PFDW-R10) After a crash, what a subtransaction of a PREPAREd transaction wrote counts as committed before COMMIT PREPARED: `begin; savepoint s; update t set b = 'new'; prepare transaction 'x'`, crash, and every session reads 'new' and does not wait for the row. postgres_fdw prepares no transactions on its servers
- [ ] P17-276 (older, base the same; recorded only, ledger PFDW-R10) After a crash, an UPDATE that waits for a PREPAREd transaction whose UPDATE of the row is not HOT leaves the row as that transaction made it, without an error (UPDATE 0): the update is logged as a delete and an insert, and the link t_ctid between them is not logged
- [ ] P17-277 (older; recorded only, ledger PFDW-R10) `mvcc: no free process slots to detach prepared transaction` with 77 prepared transactions, although max_prepared_transactions is 100
- [x] P17-270 (done; older than this work) Sessions that ran DDL at the same time damaged the indexes of the system catalogs: a split read pages, built them anew and wrote them back without a lock. Statements failed with "parent blk has no downlink" or "lazy root sys btree", and the index stayed damaged: PostgreSQL on the directory reports "failed to re-find parent key". One session at a time writes to such an index now. Test TestPort_CatalogIndexesUnderParallelDDL
- [ ] P17-271 (older than this work, recorded only) bt_index_check() of a system index without an entry in goopg's catalog (those of pg_attribute, pg_type, pg_attrdef, pg_proc, pg_rewrite) returns without an error and has checked nothing; without `::regclass` the same call fails with "could not open relation"
- [ ] P17-272 (older than this work, found by reading, recorded only) REINDEX SYSTEM takes no lock on the catalogs: rows that another session inserts meanwhile can be missing from the new index
- [ ] P17-289 (older, base the same; recorded only) `CREATE FUNCTION f(int8) ... LANGUAGE internal AS 'pg_advisory_xact_lock_shared_int8'`: "there is no built-in function named" that; the advisory lock functions cannot be used under their C names (isolation spec deadlock-parallel)
- [ ] P17-279 (older, base the same; recorded only) In a database other than `postgres`, an UPDATE of a pg_class row by a second session does not wait for the first session's (isolation spec eval-plan-qual, updwcte on pg_class)
- [x] P18-262 (done, by decision of the user on 2026-12-29; test TestPort_PartialBlockAfterCrash; ledger PFDW-R25) After `kill -9` while a file grows, a last block that is written in part keeps the server from starting: `smgr-create replay NBlocks: ... not multiple of 8192` (internal/storage/smgr.go). PostgreSQL's mdnblocks rounds down
- [x] P18-263 (done, by decision of the user on 2026-12-29; test TestPort_NoFileOfCrashedTransaction; ledger PFDW-R26) After `kill -9` during VACUUM FULL, CREATE TABLE can take the file of the unfinished rewrite with its old pages (`VACUUM n`: invalid tuple slot): the OID counter does not go past the numbers in replayed Storage CREATE records, and CREATE TABLE does not look whether the file exists
- [x] P18-264 (done, by decision of the user on 2026-12-29; test TestPort_SavepointFiles; ledger PFDW-R26) CREATE TABLE after a savepoint, ROLLBACK TO and COMMIT leaves the files of the table on disk
- [x] P18-265 (done; built in by P14-9; test TestPort_ConcurrentDDL; ledger PFDW-R27) Sessions that change their own tables at the same time disturbed each other: "tuple concurrently updated" without a reason, and after that error the index of a table of the other session was broken (`short read at block`). ALTER TYPE, ALTER COLUMN TYPE, DROP TYPE and others look at all relations of the database, and the changes that other sessions made meanwhile counted as their own. Such scans now read without tracking (IndexesToRead, ToRead), fields are assigned under the lock (Assign), and a column dropped meanwhile ends no backend
- [x] P18-266 (done; built in by P14-9; test TestPort_ChangeAfterRollbackTo; ledger PFDW-R27) What a transaction had dropped or changed and undone with ROLLBACK TO could not be changed by other sessions until it ended: "tuple concurrently updated"
- [x] P18-267 (done; built in by P18-264; test TestPort_Recovery014UnloggedReinit) PostgreSQL did not start on the directory of a crashed goopg with an unlogged table with a serial column: the sequence had a Storage CREATE record, `could not create file: File exists`
- [ ] P18-268 (older; recorded only, ledger PFDW-R28) Relations and prepared transactions after a crash: PREPARE TRANSACTION after ROLLBACK TO, crash, COMMIT PREPARED also commits the work that was rolled back (the state file has only the live subtransactions; see P17-275); COMMIT PREPARED after a restart removes no files of dropped relations; relations that a prepared transaction has dropped are gone after the crash, and after ROLLBACK PREPARED a sequence is missing until the next start. postgres_fdw prepares no transactions on its servers
- [ ] P18-269 (older; recorded only, ledger PFDW-R28) After ROLLBACK TO and a crash before the end of the transaction the files of the subtransaction stay on disk, for it has no abort record. They take space only: their numbers are not used again (P18-263)
- [x] P17-280 (done with the TOAST work, design 22) In a database other than `postgres`, `pg_toast.pg_toast_N` is not found by name: REINDEX TABLE CONCURRENTLY pg_toast.x (isolation spec reindex-concurrently-toast)
- [x] P18-7b Lists of UPDATE and DELETE, row identity, RETURNING (§7)
- [ ] P18-9 [recorded: ledger PFDW-R3] Whole row fetched as a row (§6)
- [ ] P18-11 [recorded: ledger PFDW-R3] Names by origin, typed constants, collations (§9)
- [ ] P18-12 [recorded: ledger PFDW-R3] Catalog scans, `CTE t`, Subquery Scan (§9)
- [ ] G-W4 [recorded: ledger PFDW-R3] Gate of the wave: full gates, instruction counts of TPC-DS and pgbench against the state before, difference lists

## Wave 5 — large single pieces

- [x] P14-94 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `VACUUM FULL` removes dead rows but does not write the table and its indexes anew: the pages with rows stay as they are and the indexes keep their size (`cluster_rel`; `CLUSTER` is the same work with an order). Nothing of sharding needs it
- [x] P14-99 `REINDEX CONCURRENTLY` lost rows: goopg has no second scan of the table (`index_validate`), and rows that other sessions inserted or updated during the build were missing in the new index — wrong answers of index scans, duplicates in unique indexes. The build now holds ShareLock to the commit, as `CREATE INDEX CONCURRENTLY` did already. `REINDEX` of a partitioned table or index did nothing at all; it now rebuilds the indexes of the partitions, and this and the SCHEMA and DATABASE forms commit after each relation
- [x] P14-110 (done) CREATE TABLE did not check its foreign keys: a missing table, a view, columns without a unique index and types that cannot be compared were accepted, as were most of these by ALTER TABLE. Both have the checks of ATAddForeignKeyConstraint now. Test: tables/foreign_key_checks. (pg_constraint has no rows for the partitions of the two tables: P17-198.)
- [ ] P17-198 [recorded: ledger M0149-0001h1a29] pg_constraint has no rows for a foreign key in the partitions of the referencing table, nor one for each partition of the referenced table (`addFkRecurseReferenced`, `addFkRecurseReferencing`); the check of the rows is right
- [ ] P17-199 [recorded: ledger PFDW-R1] `insert into b values ('1 2')` into a column of type int2vector fails: "expected bytes for int2vector, got kind 3"
- [ ] P14-100 [recorded: ledger PFDW-R5] Both CONCURRENTLY forms therefore stop writers for the time of the build, where PostgreSQL lets them go on; a transaction that has read by the index and then writes can end in a deadlock with it. Needs: the new index in the catalog, not ready, then ready but not valid and kept up by writers; waits for lockers between the steps; a second scan that adds the TIDs that are missing, with the check of unique keys; a wait for older snapshots; the swap (`DefineIndex`, `ReindexRelationConcurrently`)
- [x] P14-101 btree indexes merged keys that are equal but not the same into one posting list. They follow `_bt_allequalimage` now: `numeric`, `double precision`, `real`, `jsonb`, nondeterministic collations and the like have no posting lists, as in PostgreSQL (`index_equal_not_same`)
- [ ] P14-18 [recorded: ledger PFDW-R2] Before-images for the remaining registries, one commit each (§8)
- [ ] P14-19 [recorded: ledger M0149-0100] View and expression deparser over the query tree (§14)
- [x] P15-14 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Text search stage A: catalog, regconfig, default configuration
- [x] P15-15 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Stage B: types, parser, simple dictionary, functions, `@@`
- [x] P15-16 (closed 2026-12-28: the cases below give the answers of PostgreSQL) Stage C: generated stemmers, stop words
- [x] P18-204 (done) A field of a composite value (`(c).v` of a column, of the row of a table and of a function's result) had no length or precision: \gdesc, CREATE TABLE AS and views had `character varying` for `varchar(3)`. Test types/composite_field_typmod
- [ ] P18-205 A precision above 6 for time, timetz, timestamp, timestamptz and interval is kept: `create table w (a timestamp(9))` shows `timestamp(9)`, PostgreSQL stores 6 and warns `TIMESTAMP(9) precision reduced to maximum allowed, 6`, also for a cast, a parameter, a PL/pgSQL variable and `CURRENT_TIMESTAMP(9)`. A view shows `"current_timestamp"(6)` for CURRENT_TIMESTAMP(6). `timestamp(-1)` is accepted. The filter in internal/testport/framework/regress.go that drops the warning can go with it. The values are rounded to 6 digits already.
- [x] P18-206 (done) An array of constants of a user's type was not one constant: shown as `ARRAY['a'::mood, 'b'::mood]`, `m = any('{a,b}')` without the type and in the output as `'{a,b}'::text`; an index served `m in (...)` only by an Index Scan and `m = any('{a,b}')` not at all. Test types/constant_arrays_of_types
- [x] P14-102 (done, test optimizer/plan_unsettled_test.go) A statement failed now and then with `column "m" of relation "t" does not exist` while another
  transaction altered the table and rolled back. The changes of an open transaction are hidden from other sessions since P14-83, but a statement
  that had looked the table up just before the change read it in the middle. Such a plan is made again (`untilSettled`); a plan that did not fail
  was made again before (`LockPlan`). Checked with ALTER TABLE RENAME COLUMN, ADD, DROP, ALTER TYPE, RENAME, SET SCHEMA, DROP TABLE, ALTER VIEW and
  ALTER FUNCTION in a loop. Left: the planner still reads such a definition without a lock (the race detector reports it).
- [x] P15-60 (done) An integer, smallint or decimal column times an interval was refused; IN lists of all types print as one array constant
- [x] P15-61 (closed 2026-12-28: the cases below give the answers of PostgreSQL) `t IN (constants, expression)` prints as one list; PostgreSQL makes an array of the constants and ORs of the rest. The number of `number * interval` lacks its cast `::double precision`. The error of `text * interval` over a VALUES list has another text
- [ ] G-W5 [recorded: ledger PFDW-R3] Gate of the wave: full gates, instruction counts of TPC-DS and pgbench against the state before, difference lists

## Open differences

See the deviation table in the design README. Additional items found during implementation are listed here.

- Small differences found with UNION ALL, WITH and outputs that nobody reads (P18-148), results the same unless said:
  - A WITH query read by another one through `*`: outputs that are not read are still computed when it runs, so `x/0` in one is reported; a window function there stays.
  - `DELETE ... WHERE false RETURNING 1/0` does not report the division.
  - A condition above a UNION ALL is tested here, not sent, if a member reads a subquery (`memberTargetTypeSig`).
  - One member of a UNION ALL left, with GROUP BY above: PostgreSQL keeps the Append.
  - The whole row of a member of a UNION ALL is shown as `orders_1.*`, in PostgreSQL as `ROW(...)`.
  - EXPLAIN leaves out the hidden sort column of a window function that was dropped.
  - `ctid` without a table in a WHEN of MERGE, if both sides have one: "ambiguous" for "cannot use system column".
  - `SELECT ... FROM (t)` is accepted.
  - GROUPING of an outer query is refused below more than one level.
  - GROUP BY ctid over a foreign table sorts here.
- The CHECK constraint of a concurrent DETACH prints the constants of varchar columns and of columns with a collation of their own with a cast or parentheses more than PostgreSQL.
- A table cannot store values of type int2vector and oidvector (XX000).
- Server certificates that Go's `crypto/x509` rejects (for example SHA-1 signatures) fail verification although OpenSSL may accept them.
- P6: some expressions that PostgreSQL ships are evaluated locally (same results, slower): non-decimal integer strings, multidimensional array literals, money, interval literals with fields, calls relying on default arguments, constant calls of functions not in `rexpr/foldable.tsv`. Listed in `quals_test.go`.
- P4 (existing defect, not part of this work): PL/pgSQL statements get no fresh snapshot under READ COMMITTED, so the documented upsert retry loop never ends when another session inserts the key first. Needs its own task.
- P2: ALTER EXTENSION ADD/DROP of rare object kinds (cast, transform, collation, ...) and SET SCHEMA of extensions with types or operators raise 0A000. postgres_fdw is not affected.
- Gates G1, G2, G4 were run together on 293a25720: units, `internal/postmaster`, `internal/initdb` (needs more than the gate's 10 minutes on a busy host), extension/foreign testport tests, tpch-spotcheck, TPC-DS SF0.25 (99 of 99, plans unchanged).
- (Entries P7, P9/P10, "Existing goopg defects" and P13-1 are worked on in part two.)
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
  - Not tried again: a template and its clone share table ACLs; `DROP FUNCTION` ignores dependent operators; some `IS NULL` antijoins fail; `FOR UPDATE OF` with ORDER BY over a FULL-join subquery fails with "short read at block" (not seen any more, P14-7); a semijoin made unique before an outer join gives wrong rows.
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
