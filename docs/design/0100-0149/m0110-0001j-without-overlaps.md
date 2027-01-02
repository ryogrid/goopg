# PRIMARY KEY / UNIQUE … WITHOUT OVERLAPS (M0110-0001j)

Status: done 2027-01-02. Origin: 002_pg_dump round 1 (M0110-0001), which creates
`dump_test.test_table_tpk` / `test_table_tuq` and expects pg_dump to print
`ADD CONSTRAINT … PRIMARY KEY (col1, col2 WITHOUT OVERLAPS);`.

## PostgreSQL

- gram.y `columnList opt_without_overlaps` on PRIMARY KEY / UNIQUE.
- parse_utilcmd.c transformIndexConstraint: at least two columns ("constraint
  using WITHOUT OVERLAPS needs at least two columns", 42601); the last one a
  range or multirange (42804 at the constraint); the index method becomes gist.
  ComputeIndexAttrs then needs a GiST opclass with an equality strategy on the
  other columns: without btree_gist an `int` has no default opclass (42704 +
  HINT), a `box` has one without `=` ("could not identify an equality operator").
- The constraint is an exclusion constraint in all but contype: conexclop
  `{=, &&}`, conperiod, indisunique + indisexclusion, amname gist.
- execIndexing.c: ExecWithoutOverlapsNotEmpty raises 23514 for an empty range /
  multirange before the exclusion check; check_exclusion_or_unique_constraint
  raises 23P01 "conflicting key value violates exclusion constraint" (at insert)
  or "could not create exclusion constraint" (index build, IndexCheckExclusion:
  first heap row with a conflict is the "new" key). A NULL in any column means
  no conflict (the operators return NULL).
- ON CONFLICT: a column-list target infers no exclusion constraint; ON
  CONSTRAINT and bare DO NOTHING accept it; DO UPDATE is refused (42809).

## goopg

- Parser: `pk_cols` / `uq_cols` return a `keyCols{cols, withoutOverlaps}`;
  `TableConstraintDef.WithoutOverlaps` (CREATE TABLE, anonymous and named) and
  `AlterTableAction.WithoutOverlaps`. The old rule took the two words as two
  more column names (a reproduced legacy quirk); the one golden line changed.
- Catalog: `catalog.Index.WithoutOverlaps`. The index is `Unique` (+`Primary`),
  `IsConstraint`, `Method: "gist"`, **not** `IsExclusion` (that flag means
  contype `x` to ~50 readers, including the contype-x heap row writer). The
  virtual pg_constraint and the heap row carry conperiod; pg_index reports
  indisexclusion; `loadUniqueConstraintsFromHeap` restores the flag from
  conperiod on restart.
- Executor (`internal/executor/without_overlaps.go`): goopg's GiST indexes have
  no storage, so `checkWithoutOverlaps` scans the heap like the box overlap
  exclusion, comparing through `rangeCalc.spansOf` / `spansCmp` /
  `spansOverlap` (ranges and multiranges alike), under one probe stripe.
  `checkUniqueIndex` and `insertIndexEntry` route the flag first.
  `addWithoutOverlapsIndex` is ALTER TABLE ADD: empties first, then the
  first-heap-row conflict as IndexCheckExclusion reports it.
- LIKE INCLUDING INDEXES copies the key as a WITHOUT OVERLAPS constraint.
- Planner: the three ON CONFLICT arbiter sites treat the flag as an exclusion.

## Left (deferral ledger, 2027-01-02)

Temporal FOREIGN KEY `(…, PERIOD col)` (the rest of regress without_overlaps,
142 lines); the virtual pg_constraint has no conexclop column; DEFERRABLE is
recorded but checked immediately; each insert scans the heap (no GiST).
