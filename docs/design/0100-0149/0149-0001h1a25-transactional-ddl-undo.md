# M0149-0001h1a25 — ROLLBACK reverses every kind of DDL

Status: done (2026-12-14). This is a correctness fix (S2), not plan-parity work. No planner change.

## The defect

`BEGIN; CREATE FUNCTION f() ...; ROLLBACK;` left `f` callable. So did almost every other DDL statement: of 139 statements tried on HEAD,
73 changed the catalogs although they were rolled back, and the changes of the first ones hid more. The rows on disk were right, because
heap rows are MVCC; the in-memory registries of `catalog.InMemory`, `Routines` and `PubSub` hold one value per object, and only some of
them (created tables and indexes, constraints, enums, ACLs) had an undo of their own. A restart repaired the state.

A statement that failed halfway had the same problem: `DROP TABLE a, b, missing` dropped `a` and `b`.

## The undo journal (`internal/catalog/undo_journal.go`)

Every registry change happens in a mutator, between `c.mu.Lock()` and `c.mu.Unlock()`. `mu` is now the lock of a *handle* on the shared
state. `InMemory.WithUndo(record)` returns a second handle whose lock also journals:

- `Lock` copies the registries; `Unlock` compares and gives `record` one function that reverses the difference.
- Only the mutator can run inside the critical section, so another session's change is never recorded as this one's.
- An undo changes an entry only if it is still as the mutator left it, and puts back only the changed fields of an object.
- No mutator had to be changed for this, and a new registry is covered by adding one line.
  `TestUndoJournalCoversEveryRegistry` fails for a registry that is neither captured nor listed as exempt with a reason.

The maps with an entry per relation (tables, indexes, comments, type row TIDs) are not copied; their mutators name the entry they are
about to change (`noteTable`, `noteIndex`, `noteEntry`). A journaled change costs about 7 µs, with 100 tables and with 10,000.

Some statements change an object in place, without a mutator. For those the handle captures the object first: every table and index an
`ALTER TABLE`, `CREATE TRIGGER` and their like look up (`TrackRelations`; they hold a lock on it), or a single object (`Track`,
`SnapshotRoutines`). Sequences live in the executor and have `saveSequences`. As in PostgreSQL, a rolled-back `ALTER SEQUENCE` restores
`last_value` too, in memory and on the sequence's page, because it writes new storage, and a rolled-back rename or drop does not undo `nextval`.

`ddlOp.Next` runs every DDL statement on such a handle when the session can roll back (`recordCatalogChanges`). The functions go to the
existing list of undos by savepoint depth, so `ROLLBACK`, `ROLLBACK TO`, an error in an autocommit message and a lost connection use the same
path. The `CONCURRENTLY` forms are left out: they commit in between, and a failed `CREATE INDEX CONCURRENTLY` must leave its invalid index.

The enum / composite / range undo that ran by type name is gone. It ran after the other steps and would have dropped a type that the
journal had just restored under the same name.

## Found on the way and fixed, because rolled-back DDL depends on it

- **`ROLLBACK TO` kept the rows of a savepoint released inside it (S1, wrong results; older).**
  `SAVEPOINT s; SAVEPOINT i; INSERT ...; RELEASE i; ROLLBACK TO s; COMMIT` committed the row. Only the XIDs still on the savepoint stack were
  aborted. A released subtransaction now leaves its XIDs with its parent (`AtSubCommit_childXids`, xact.c).
- **A COMMIT that fails did not undo DDL.** A deferred constraint, a serialization failure or a failed commit rolled the heap back and kept the
  registries. All these paths now run the ROLLBACK steps (`abortExplicitBlock`, `abortCommit`).
- `ROLLBACK TO` after `ALTER TABLE ... DROP CONSTRAINT` of a primary key ended the connection (nil table in the drop record).
- `ALTER DEFAULT PRIVILEGES` was undone by ROLLBACK but not by ROLLBACK TO.
- The reload at startup collected `pg_ts_config_map` rows before it checked that they were live, so a dropped or rolled-back text search
  mapping came back after a restart.
- A rollback of DDL invalidates cached plans.

## Not covered

- `CREATE / ALTER / DROP ROLE`, `ALTER ROLE / DATABASE ... SET`: they write their catalog rows in a transaction of their own, so rows and
  registry agree, but both survive a ROLLBACK (M0150-0039).
- Triggers, rules, policies and comments are right after a ROLLBACK, but are still lost at a restart (M0150-0033).

## Checks

- `TestPort_RolledBackDDLLeavesNoTrace`: 82 statements (some of them sequences of statements), each with ROLLBACK and with ROLLBACK TO, on goopg
  and PG 18.3; the catalogs must not change, also not after a restart.
- `TestPort_FailedCommitUndoesDDL`, `TestPort_FailedDDLStatementLeavesNoTrace`, `TestPort_RollbackToUndoesReleasedSavepoints`, unit tests in
  `internal/catalog/undo_journal_test.go`.
- Regress, 57 cases against HEAD: transactions 207→186, opr_sanity 101→95. event_trigger +2, foreign_data +3 and one line each in privileges
  and copy2 follow from older gaps that a kept change had hidden: the table of a failed multi-table DROP stays, as in PG, and collides later;
  a failed `ALTER ... INHERIT` no longer marks the column (M0150-0041).
