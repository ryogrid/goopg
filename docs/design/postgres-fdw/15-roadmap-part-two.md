# 15 Roadmap of the second part (P14 to P18)

Documents 10 to 14 each design one area. This one decides what crosses them: who owns shared changes, the order, the gates and the rules for clusters that already hold data.
Where it disagrees with an area document, this one is right.

## 1. Scope

The entries P7, P9/P10, "Existing goopg defects ..." and both P13-1 entries of `TODO-PFDW.md`, and the defects that the investigation found in the same code. Most are defects of the core that show on local tables.
Not part of it: P15-17 (remaining built-ins by family). No entry of the task needs it; it stays in the documents as a note. P17-13
(`partition_bounds_merge`) came back with the goal of sharding: S-3b in [16](16-sharding.md) §8.

## 2. Owners of shared changes

| Change | Owner | Others |
|---|---|---|
| `ModifyTable` over a planned join: node, junk columns, recheck, plain local target | P16-11 | P14-14 is merged into it: document 10 §13 is the specification of the recheck, its list entries and tests move along. Needs P14-1, P14-7b, P14-7c, P16-5, P16-7, P17-1. After a recheck NEW is computed again from the newest version, so the node keeps the projection, not a finished row. P16-12 (MERGE), P14-15 and P17-10 (trees, foreign members) build on it |
| Junk `tableoid`/`ctid` of partitioned tables | P14-7b | P16-11 and P17-10 use them |
| Rewrites of a table inside a transaction | P14-20 | P14-2 and P14-9 build on it |
| The present DML loops, until then | P14-1, then P17-1 | – |
| `tableoid` of a missing row | P16-6 | dropped from P14-11 and P18-4 |
| Swallowed errors | P15-3 | UPDATE ... FROM and DELETE ... USING: P17-1 |
| Contradicting constants of an equivalence class | P17-6 | P16-13 leaves them |
| Evaluation order, needed columns, target lists | P18-1, P18-4, P18-6 | P17-8 and P18-9 wait for them |
| Function resolution | P15-1, P15-2 | P14-13, P14-16, P14-19 use the resolved OID |
| Exact names in the catalogs | P14-3, P14-12, P14-16 | – |

## 3. Coupling

The core gets no knowledge of `postgres_fdw` and no special case for foreign tables where PostgreSQL has none. Violations that exist now and the task that removes each:

| Violation | Task |
|---|---|
| Core operators resolve through `init()` of `contrib/postgresfdw/rexpr`; `postmaster/param_deduce.go` imports it | P15-1, with a test that no core package imports `contrib/postgresfdw` (`cmd/goopg` registers it) |
| `boundParams` of postgres_fdw decides between custom and generic plan | P15-6 |
| `keepWrittenSides`, `foreignClausePlaces`, `semiAcrossOuterJoin` correct plans only when a foreign table is present | P16-2, P16-5 make them general (`foreignConstantClasses` is general since P16-13) |
| The core computes the remote fetch list (`ForeignScan.Target()`) | P18-8 |

A change of the core is tested with local tables; the fdw lists are only the second check.

## 4. Clusters that hold data

- Partition routing (P17-2): rows that the old code put into the wrong partition stay there and would vanish from pruned queries. P17-2 therefore comes with a query for the user guide that finds such rows by the partition
  constraint of each leaf, and with the statement that moves them. P17-4 does not land before it.
- Hash partitions (P17-3): the function belongs to the table, not to the cluster. The form of `relpartbound` carries it: goopg's old text means the old function, PostgreSQL's node tree, which new tables get, PostgreSQL's.
  Routing and pruning ask the table. A cluster flag would misjudge a PostgreSQL cluster that an old goopg has opened once.
- Pruning on a table with bounds in the old form is off. `goopg check-partitions --move --convert` (P17-2d) finds and moves misplaced rows and writes the new form only after a clean check, so the new form means checked.
  An old binary cannot read the new form: there is no way back to it, and the release note says so.
- Partitions of a cluster made by PostgreSQL: goopg could not read their bounds and stored rows in the parent itself. P17-2 (wave 1) reads them, and refuses what it cannot read.
- DROP COLUMN (P14-2): catalogs that an earlier DROP COLUMN has left wrong are not repaired; the guide says to recreate the indexes and keys of such tables and to look for duplicates, because a primary key may have been missing.
- Partition indexes (P14-4): a partition made after a restart had no index. At load the parent's index is compared with its partitions and marked invalid with a WARNING; the guide has the query for duplicates and the statement that builds the index.
- ALTER COLUMN TYPE (P14-20): it left all indexes of the table empty, the primary key too. The guide says to look for duplicates and to run `REINDEX TABLE` (or `REINDEX DATABASE`) on clusters where it was used.
- Bounds that overlap or are empty were accepted: document 13 §3 says what happens to such tables. They are never pruned.
- Loading a goopg dump of a hash-partitioned table into PostgreSQL needs `--load-via-partition-root`.
- A change of the format of a catalog row or a WAL record has to read what the old binary wrote. Each such task has a test that starts on a data directory made by 79d9d5008.

## 5. Order

Each wave ends with a gate (design 09 §4: units, `internal/postmaster`, `internal/initdb`, testport, tpch-spotcheck, TPC-DS SF0.25) and a commit through the hook. The tasks of a column are done in the order given there. The columns of a wave are for different people, but not free of common files. These are changed by one task at a time, in the order given: `operators_storage.go`
(wave 1: P15-0, P14-1, P17-1, then P17-2; wave 2: P14-7, then P14-5), `operators_ddl.go` (P14-20, 2, 3, 4), `planner.go` (small commits, merged daily), the grammar (regenerated after each merge).

| Wave | DML and locks | DDL | Joins | Types and partitions | Target lists |
|---|---|---|---|---|---|
| 1: damaged data, wrong rows | P15-0, P14-1, P17-1 | P14-20, P14-2, P14-3, P14-4 | P16-1, P16-2, P16-3, P16-6 | P15-3, P15-4a, P17-2a, b, c, d, P17-3 | P18-2, P18-1 |
| 2: foundations | P14-7, P14-10 | P14-5, P14-6, P14-8 | P16-4, P16-5, P16-9 | P15-1a, P15-1b, P15-2, P15-4b, P15-4c, P15-8; P17-4, P17-5, P17-6 | P18-4, P18-5 |
| 3: plans and lists | P14-11 | P14-12, P14-13 | P16-7, P16-8, P16-10, P16-13 | P15-5, P15-6a, P15-6b, P15-7a, P15-7b, P15-12; P17-9, P17-7 | P18-3, P18-6, P18-7a, P18-8, P18-10 (after P16-7) |
| 4: DML as a join, partitionwise | P16-11, P16-12, P14-15, P17-10 | P14-16, P14-17, P14-9 | P16-14 to P16-18 | P15-9, P15-10, P15-11, P15-13; P17-8, P17-11, P17-12 | P18-7b (after P16-11), P18-9, P18-11, P18-12 |
| 5: large single pieces | – | P14-18, P14-19 | – | P15-14, P15-15, P15-16 | – |

Before wave 1 the branch `after-embd-pfdw` is merged (P14-0): it changes result types, the grammar and the resolver that P15 and P18 build on. It is merged again at the start of each wave.

## 6. Plans and speed

- TPC-H and TPC-DS plans may change only where the new plan is PostgreSQL's (`PLAN-SHAPE` of the sweep, reviewed per query). A change that is only different is restricted until it no longer appears.
- P18-1 makes a top-N sort with a computed column slower, because PostgreSQL evaluates it for every row unless it is volatile, set-returning or expensive. Measure with instruction counts, not wall time.
- Each wave compares instruction counts of all 99 TPC-DS queries, `FOR UPDATE` by key and pgbench (`-M simple`, `extended` and `prepared`) with the state before the wave; more than 2 % is explained or removed.

- P15-6b must not plan every statement of a driver anew. PostgreSQL does (an unnamed statement gets a custom plan at each Parse), goopg shares plans between sessions by text. The closed
  list of statements in document 11 §7, whose plan cannot depend on the values, keeps the shared generic plan; others follow `choose_custom_plan`. SQL `EXECUTE` and `EXPLAIN` always follow it.

## 7. Shared plans and privileges

The plan cache is shared by all sessions. Whatever a plan has decided must hold for each user of it: privileges are checked at every execution for the role of that moment; tables in a view are checked for the view's owner, functions for
the reader, as in PostgreSQL. EXECUTE on inlined functions is checked too. No plan carries a value read under another session's settings (IntervalStyle, DateStyle, time zone, `'now'`); a session with uncommitted DDL neither reads nor fills the cache; the cache is cleared at commit and abort of DDL.

## 8. Difference lists

An entry goes away in the commit that removes its cause; a commit that adds one says why. No reason may be `?`.
