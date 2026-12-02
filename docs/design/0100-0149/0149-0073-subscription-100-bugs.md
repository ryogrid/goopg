# 0149-0073 — Port subscription/t/100\_bugs.pl: historical logical-replication bugs

Status: port landed 2026-11-30 with 0073a; 0073b and 0073d done; 0073c open; the M0149-0056d section open.

`100_bugs.pl` is a sequence of independent regression cases. The port
(`internal/testport/subscription_100_bugs_test.go`) makes each case a subtest with nodes of its own. The .pl instead
reuses one publisher and one subscriber across cases and drops the replication state between them. With fresh nodes,
one failing case no longer aborts the rest. The cost: the port does not carry state across a restart from one case
to the next, which the .pl does. That is how the unlogged-table bug below surfaced.

Sections that still fail are skipped per pairing unless `GOOPG_TAP_100` is set (`subscription100Blocked` names the
task that unblocks each). The pairings are all-goopg, PG 18.3 publisher → goopg subscriber, and goopg publisher →
PG 18.3 subscriber. The single-node cases run on the subscriber's engine.

| section | all-goopg | PG→goopg | goopg→PG | task |
|---|---|---|---|---|
| bug15114 (index predicate with an SQL function) | pass | pass | pass | |
| temp-unlogged | pass | pass | pass | 0073a |
| bug16643 (two databases of one node) | pass | pass | pass | 0073b |
| cascade (tablesync rows replicate on) | pass | pass | pass | |
| replident-index | pass | pass | pass | |
| schema-rename | skip | pass | skip | 0073c |
| dropped-cols | pass | pass | pass | |
| missing-attrs (RI FULL + attmissingval) | pass | pass | pass | 0073d |
| origin-advance (pg\_replication\_origin\_status) | skip | skip | pass | M0149-0056d |
| bug18988 (DROP SUBSCRIPTION, slot on a fresh db) | pass | pass | pass | |

## 0073a — temporary and unlogged tables (done)

- **Replica identity check.** `checkCmdReplicaIdentity` now returns early for a relation that is not publishable
  (`catalog.IsPublishableTable`, PG's is\_publishable\_relation). This is what RelationBuildPublicationDesc does
  before it looks at publications. Without it, a FOR ALL TABLES publication made `UPDATE` on a temporary or unlogged
  table without a replica identity fail with 55000.
- **UNLOGGED across a restart.** `loadUserTablesFromHeap` (`internal/initdb/open.go`) rebuilt each table from its
  pg\_class row but never set `Table.Unlogged` from `relpersistence 'u'`. So every UNLOGGED table came back
  permanent after a restart. As a result it was WAL-logged, a FOR ALL TABLES publication published it, and crash
  recovery would not reset it. In the .pl, the publisher keeps `tu1` from the temp-unlogged case through a restart,
  and the schema-rename case's CREATE SUBSCRIPTION then failed with "table public.tu1 does not exist on the
  subscriber".

Tests: TestCheckCmdReplicaIdentitySkipsUnpublishable, TestUnloggedTableStaysUnloggedAcrossRestart.

## 0073b — a subscription to another database of the same node (done)

`d2` subscribes to a publication in `d1` of the same node. On goopg it synced nothing. CREATE SUBSCRIPTION warned
that the publication does not exist on the publisher, `fetch_table_list` returned no tables, and so no
`pg_subscription_rel` rows were made. The apply worker then dropped every change. There were two causes:

- **The conninfo's dbname was never read.** `parseSubscriptionConninfo` took only host, port and application\_name.
  So every connection a subscription makes to its publisher reached the user-name database: the apply worker's
  replication connection, the table sync's, `fetch_table_list` and the publication check.
  `subscriptionConninfoDBName` now reads dbname, and `LogicalReceiverConfig.Database` is sent as the startup
  packet's `database` parameter, as libpqrcv\_connect does.
- **`pg_get_publication_tables` looked up FOR TABLE members in the default database.** Its FOR ALL TABLES and
  FOR TABLES IN SCHEMA branches already used the current database; the FOR TABLE branch now does too.

Tests: TestPublisherConnSendsDatabase, TestPgGetPublicationTablesOtherDatabase.

Ledgered: the rest of libpq's conninfo (password, sslmode, options, quoted values, URIs) is still ignored, and
`pg_replication_slots.database` is empty for SQL-created slots (M0149-0109).

## 0073c — in-transaction schema rename (open)

`begin; insert into sch1.t1 …; alter schema sch1 rename to sch2; create schema sch1; …; commit`: PG decodes the
first insert with the historic catalog snapshot as of that change, so it goes out as `sch1.t1`. goopg decodes against
the catalog as of decoding (`CatalogSnapshot.Current`), so it goes out as `sch2.t1`, which the subscriber is not
subscribed to.

Fixing it needs SnapBuild-style historic catalog snapshots, including the transaction's own catalog changes by
command id. That is one large feature, named directly by a failing assertion. An earlier note called it a 4-link
detour by counting the feature's internal steps; that was wrong. The section stays gated until it lands.

## 0073d — RI FULL old tuple and attmissingval (done)

A row stored before `ALTER TABLE … ADD COLUMN b … DEFAULT false` has fewer attributes than the relation. PG's
`logicalrep_write_tuple` reads the row with `heap_getattr`, which supplies the column's `attmissingval`. goopg's
`encodePgoTuplePhysicalMasked` wrote NULL for every attribute beyond the stored natts. Under REPLICA IDENTITY FULL,
the old tuple then failed to match on a PG subscriber.

`ColumnDef.Missing` / `HasMissing` now carry the value's text output. `relationDefFor` fills them through
`xlog.MissingValueText`; xlog cannot import the executor, so the executor installs that function in
`internal/executor/xlog_hooks.go`. The encoder emits the value, except for a non-identity column of a key-only old
tuple, which stays NULL.

Tests: TestPgoTupleMissingAttribute, TestXlogMissingValueText.

## 0073c — a change keeps the relation definition it was made under (done 2026-12-03)

PG decodes each change with a historic catalog snapshot that includes the transaction's own catalog changes up to
the change (`ReorderBufferProcessTXN`, `SnapBuildProcessChange`). A row inserted into `sch1.t1` before
`ALTER SCHEMA sch1 RENAME TO sch2` in the same transaction therefore still goes out as `sch1.t1`. goopg decodes a
transaction after it commits and named every change from the catalog at that time, so the row went out as
`sch2.t1`.

goopg's catalog is not versioned, so the publisher now keeps a relation-definition history
(`internal/access/transam/xlog/relhistory.go`):

- While a logical slot exists, `executeOneSimpleStmt` (dispatch.go) captures every table's `RelationDef` before a
  planned DDL statement runs (`CaptureRelationDefs`).
- After the statement succeeds, `RecordRelationDefChanges` diffs that capture against the catalog. It records the
  old definition of each changed or dropped relation, with the WAL insert position at that moment
  (`WAL.WrittenLSN()`) as the boundary.
- `CatalogSnapshot.CurrentAt(rel, lsn)` is `Current` for a change whose record ends at `lsn`. It uses the first
  recorded definition whose boundary is at or after `lsn`, otherwise the live catalog. A switch between definitions
  reports `changed`, so pgoutput sends the Relation message again. pgoutput's change, truncate and
  publish\-via\-root lookups all pass the change's LSN.
- A rolled\-back DDL leaves entries behind. They stay correct: the changes after the DDL roll back with it, and a
  change made after the rollback lies past the boundary and reads the restored live definition.
- Each relation keeps at most 32 versions.

Not covered (ledgered):

- DDL run outside `executeOneSimpleStmt`: the extended protocol and PL/pgSQL `EXECUTE`.
- Another transaction's change made between an uncommitted DDL and its commit. PG decodes it with the old
  definition; goopg uses the new one.
- History is in memory only, so it is lost at a restart.

Tests: TestCurrentAtUsesDefinitionAsOfChange. 100\_bugs schema\-rename now runs ungated and passes in all three
pairings. Movement: tap 100\_bugs all\-goopg 12/16 → 15/16, goopg publisher → PG subscriber 13/16 → 16/16.
