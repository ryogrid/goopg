# 0095\-0004n–p — reindexdb / vacuumdb script ports and their engine children

Status: in progress \(0004n open\)\. Split 2026\-12\-21 from
[0095\-0004 — goopg as the postgres executable under pg\_ctl](0095-0004-goopg-as-postgres-under-pg-ctl.md)
\(D3 800\-line limit\); the earlier 0004 sections, the prove recipe and the pgb001 harness are described there\.

## 0004n1 — regclassin resolves pg\_toast names \(done 2026\-12\-20\)

- scripts/t/090\_reindexdb\.pl setup prints `reltoastrelid::regclass` and feeds the name back as
  `'pg_toast.pg_toast_N'::regclass`\. goopg keeps TOAST relations and their indexes as synthetic OIDs \(parent \+ 100M /
  \+ 200M\) outside the table and index maps: regclassout rendered them \(ToastRelName\) but regclassin failed 42P01\.
- regIdentifierInput's regclass arm now resolves a pg\_toast\-qualified name through LookupToastRel before the miss,
  scoped to the connection's database \(LookupToastRel gained the dbOid argument\)\. The \.pl then runs to its end:
  64/64 reached, 50 pass; the remaining blockers are filed as 0004n2–n5\.
- Catalog TOAST tables \(the seeded pg\_toast\_NNNN rows of system catalogs\) still do not resolve by name \(deferral
  ledger\)\.

## 0004n2a — catalog indexes in pg\_index; regclass for system relations \(done 2026\-12\-20\)

- scripts/t/090\_reindexdb\.pl snapshots pg\_constraint\_oid\_index and pg\_constraint's TOAST index through pg\_class
  joined with pg\_index and prints them with ::regclass; reindexdb \-\-jobs resolves
  `'information_schema.sql_features'::regclass`\. goopg's pg\_index listed only user indexes, and regclass could
  neither print nor read the names of catalog indexes, catalog TOAST relations or information\_schema relations
  \(none of them are in the table / index maps\)\.
- The seed generator \(scripts/gen\-pg\-catalog\-seed\-rows\.py\) now also captures seedPgIndexRows, the 163 pg\_index
  rows of a PG 18\.3 initdb, which PGIndexRowsForDBOid appends to every database's view\.
- internal/catalog/system\_rel\_names\.go indexes seedPgClassRows by OID and by schema\.name; regclassout,
  regclassin \(an unqualified name looks in pg\_catalog\) and pg\_table\_is\_visible fall back to it\.
- Relfilenode / OID changes on REINDEX remain open as 0004n2\.

## 0004n2b — REINDEX builds into a new relfilenode \(done 2026\-12\-20\)

- PG's reindex\_index calls RelationSetNewRelfilenumber: the rebuilt index gets a new file, numbered from the OID
  counter \(GetNewRelFileNumber\); the new file is removed if the transaction aborts and the old one once it commits;
  pg\_class\.relfilenode names the new one\. goopg rebuilt the index in place under the file named by its OID, and
  REINDEX DATABASE had no case at all\.
- catalog\.Index gained RelFileNodeOID \(zero = named by the OID\) and FileOID\(\); every index locator goes through it:
  IndexRelFileNode, IndexRealPages, the pg\_class virtual and heap rows \(catalogRelfilenodeForIndex\), the
  CREATE DATABASE template copy \(which keeps the template's relfilenode, as PG's file copy does\) and the restart
  reload from pg\_class \(which advances the OID counter past the number\)\.
- reindexOp\.rebuildIndex allocates the new number, builds into it with the existing bulk build, schedules the new
  file's removal at abort \(createdRelationStorage\) and the old file's at commit \(dropRelationStorage\), records a
  session undo of the field, and rewrites the pg\_class heap row\. reindexDatabase rebuilds every user table of the
  current database in OID order \(system catalogs skipped since PG 16; other sessions' temp tables skipped\)\.
- Still open: the TOAST index \(0004n2c\), CONCURRENTLY's new OIDs \(0004n2d\), REINDEX SYSTEM \(0004n2e\)\.

## 0004o — scripts/t/091\_reindexdb\_all\.pl faithful port \(done 2026\-12\-21\)

- prove of the upstream \.pl against goopg passes 13/13 with no engine change: reindexdb \-\-all with \-\-system,
  \-\-schema, \-\-index and \-\-table, the invalid database \(datconnlimit \-2\) skipped by \-\-all, and its FATAL on
  \-\-dbname\.
- TestPort\_Scripts091ReindexdbAll replaces the one\-call stub: the \.pl transcribed in order over the pgb001
  Cluster\.pm / Utils mirror, with issues\_sql\_like reading the server log since each command and PGOPTIONS set as
  the \.pl sets it\.

## 0004p — scripts/t/101\_vacuumdb\_all\.pl faithful port \(done 2026\-12\-21\)

- prove of the upstream \.pl against goopg passes 5/5 with no engine change: vacuumdb \-\-all reaches every
  database, skips the invalid one \(datconnlimit \-2\), and \-\-dbname of it fails with its FATAL\.
- TestPort\_Scripts101VacuumdbAll replaces the stub: the \.pl transcribed in order over the pgb001 Cluster\.pm /
  Utils mirror, issues\_sql\_like reading the server log since the command\.

## 0004q — scripts/t/102\_vacuumdb\_stages\.pl faithful port \(done 2026\-12\-21\)

- prove of the upstream \.pl against goopg passes 4/4 with no engine change: vacuumdb \-\-analyze\-in\-stages issues
  the three SET / ANALYZE stages for one database and, with \-\-all, each stage across every database before the next\.
- TestPort\_Scripts102VacuumdbStages replaces the stub\. Go's RE2 has no /x mode, so the \.pl's qr//sx patterns are
  written out without their layout whitespace \(same tokens, same order\)\.

## 0004r — scripts/t/011\_clusterdb\_all\.pl faithful port \(done 2026\-12\-21\)

- prove of the upstream \.pl against goopg passes 7/7 with no engine change: clusterdb \-\-all \(and \-\-all \-\-table\)
  reaches every database including template1, skips the invalid one, and \-\-dbname of it fails with its FATAL\.
- TestPort\_Scripts011ClusterdbAll replaces the stub\. It sets PGDATABASE=postgres as Cluster\.pm's INIT does after
  Utils\.pm scrubs it; clusterdb \-\-all connects there first to list the databases\.

## 0004n2c — the TOAST index gets a new relfilenode \(done 2026\-12\-21\)

- reindex\_relation with REINDEX\_REL\_PROCESS\_TOAST rebuilds the TOAST table's index with the table's own, and
  reindex\_index gives it a new relfilenode \(RelationSetNewRelfilenumber\)\. scripts/t/090\_reindexdb\.pl test 12
  expects `test1|pg_toast.pg_toast_<oid>_index|OID is unchanged|relfilenode has changed` after REINDEX DATABASE\.
- goopg's TOAST index is synthetic: its OID is parent \+ 200M and it has no file \(chunks are found by a TOAST\-heap
  scan\)\. catalog\.Table gained ToastIndexFileNode \(zero = the synthetic OID\) and ToastIndexOID\(\) /
  ToastIndexFileOID\(\); the pg\_class TOAST\-index row renders ToastIndexFileOID\(\) as relfilenode\.
- reindexOp\.rotateToastIndexRelfilenode draws a new number from the OID counter and records a session undo, so a
  ROLLBACK restores the old one\. It runs at the end of rebuildTableIndexes \(REINDEX TABLE / SCHEMA / DATABASE\) and
  for a plain REINDEX TABLE or INDEX of a pg\_toast object\. CONCURRENTLY is 0004n2d\.
- Result: prove of 090\_reindexdb\.pl 52/64 → 53/64 \(test 12 passes\)\.
- Remaining \(ledger\): no real TOAST index file to rebuild; the number is not persisted across a restart, since
  the synthetic TOAST rows have no pg\_class heap row\.

## 0004n2d1 — REINDEX CONCURRENTLY rebuilds into a new relfilenode \(done 2026\-12\-21\)

- **PG:** index\_concurrently\_build writes the copy of each index under a new relfilenode, WAL\-logged as an
  ordinary index build\. index\_concurrently\_swap then gives the copy the old name, and the old index is dropped\.
  scripts/t/090\_reindexdb\.pl test 30 expects both `OID has changed` and `relfilenode has changed` for test1x and
  for test1's TOAST index after REINDEX DATABASE CONCURRENTLY\.
- **goopg before:** buildIndexShadow built the copy into a fresh file, then swapRelationPhysicalFile `os\.Rename`d
  it over the live file\. The relfilenode never moved, no WAL recorded the swap \(the M0122\-0009a defect\), and
  nothing removed the copy on abort\.
- **Now:**
  - buildIndexShadow schedules the copy's removal at abort \(createdRelationStorage\)\.
  - adoptShadow hands the copy over as the index's relfilenode through the same transactional path plain REINDEX
    uses \(setIndexRelfilenode: pg\_class row resynced, old file dropped at commit, session undo\)\.
  - rebuildTableIndexesConcurrently also rotates the TOAST index's relfilenode \(rotateToastIndexRelfilenode\)\.
  - swapRelationPhysicalFile is deleted\.
- **Result:** test 30 now matches PG on every relfilenode column, but still differs on OIDs; prove stays at 53/64\.
  Probed live: after REINDEX TABLE / INDEX CONCURRENTLY the old files are gone, index scans and inserts work, the
  relfilenode survives a restart, and bt\_index\_check with heapallindexed is clean\. The isolation specs
  reindex\-concurrently, reindex\-concurrently\-toast and reindex\-schema pass\.
- **Remaining:**
  - The new OID for a user index \(index\_concurrently\_swap\) is 0004n2d2\.
  - The new OID for the TOAST index is 0004n2d3\.
  - PG's second wait and validation phase \(index\_concurrently\_set\_dead / validate\_index\), which catches writes
    made during the build, is still missing, as before \(design 0122\-0007\)\.

## 0004n2d2 — REINDEX CONCURRENTLY gives the rebuilt user index a new OID \(done 2026\-12\-21\)

- **PG:** index\_concurrently\_create\_copy makes a new index; its OID is also its relfilenode\.
  index\_concurrently\_swap then gives it the old index's name, the constraint it backs \(conindid\), the comments,
  dependencies and statistics, and the old index is dropped\.
- **goopg:** adoptShadow now does the same for the copy:
  - It deletes the old index's catalog heap rows: pg\_class, pg\_attribute, pg\_index, and the UNIQUE / EXCLUDE
    pg\_constraint row, whose oid is the index's in goopg\.
  - catalog\.InMemory\.ReassignIndexOID makes the copy's file number the index's OID\. It moves the comments on
    the index and on its constraint, and the index\-partition links\.
  - syncIndexToCatalogHeap writes the new rows, including the table resync that rewrites the constraint row\.
  - A session undo restores the OID, and the relcache invalidation is flagged\.
- **Result:** test 30's test1x line now matches PG \(`OID has changed|relfilenode has changed`\); prove stays
  53/64 until the TOAST index OID \(0004n2d3\)\. Probed live, across a restart:
  - a primary key, a UNIQUE constraint and a partition leaf index each get a new OID;
  - conindid follows, uniqueness is still enforced, and the partition link follows;
  - the old pg\_index and pg\_constraint rows are gone, and bt\_index\_check is clean\.
- **Remaining:**
  - Comments are not durable at a restart, with or without REINDEX \(M0150\-0033\)\.
  - A partitioned parent index is lost at a restart \(M0150\-0109, found here\)\.
  - Cumulative statistics \(pg\_stat\_user\_indexes counters\) are not carried to the new OID, where PG copies
    them \(pgstat\_copy\_relation\_stats\)\.
  - The constraint's OID changes with the index's, where PG keeps the constraint OID and updates conindid:
    goopg derives the constraint OID from the index\.

## 0004n2d3 — REINDEX CONCURRENTLY gives the TOAST index a new OID \(done 2026\-12\-21\)

- goopg's TOAST index identity is synthetic \(parent \+ 200M\)\. catalog\.Table gained ToastIndexOIDOverride, which
  ToastIndexOID\(\) returns when set\. The following honour it:
  - the pg\_class and pg\_index TOAST rows;
  - ToastRelName \(regclassout\) and LookupToastRel \(regclassin and REINDEX routing\);
  - ToastParentTable, through toastIndexOverrideParentLocked\.
- Once the OID is overridden, the replaced synthetic OID no longer names the index\.
- InMemory\.ReassignToastIndexOID sets a new OID, which is also the relfilenode \(ToastIndexFileNode reset\)\. It
  moves an ALTER INDEX … RENAME name with it and returns an undo\. reindexOp\.replaceToastIndex calls it from
  REINDEX TABLE/SCHEMA/DATABASE CONCURRENTLY and from REINDEX \(TABLE\|INDEX\) CONCURRENTLY of a pg\_toast object\.
- **Result:** prove of 090\_reindexdb\.pl 53/64 → 54/64 \(test 30 passes\)\. Isolation reindex\-concurrently\-toast,
  which reindexes renamed TOAST objects, still passes\.
- **Remaining \(ledger\):** like ToastIndexFileNode, the override is not persisted across a restart, because the
  synthetic TOAST rows have no pg\_class heap row\. A real TOAST relation and index is the long\-term fix
  \(M0150\-0088\)\.

## 0004n2e1 — catalog relations can live under a new relfilenode \(done 2026\-12\-21\)

- **PG:** REINDEX SYSTEM, or REINDEX of a catalog index, rebuilds the index into a new relfilenode
  \(reindex\_index → RelationSetNewRelfilenumber\)\.
  - For a non\-mapped catalog relation, the new number is written to the relation's own pg\_class row\.
  - Mapped catalogs \(relfilenode 0: pg\_class, pg\_attribute, pg\_proc, pg\_type, the shared catalogs\) record it in
    pg\_filenode\.map instead\.
  - scripts/t/090\_reindexdb\.pl test 15 checks pg\_constraint\_oid\_index \(non\-mapped\)\.
- **goopg before:** every writer of a catalog index addressed the file by the index's OID: the canonical leaf
  insert, the base/1 → base/5 mirror and the page splits behind them\. The pg\_class rows of system relations were
  static seed rows\.
- **n2e1 adds the indirection:**
  - catalog\.InMemory\.catalogFileNodes maps \(catalog heap database, relation OID\) to a relfilenode\. The keys are:
    - 0 for the shared catalogs;
    - the default namespace for both base/1 and its base/5 mirror\.
  - CatalogRelFileNode / SetCatalogRelFileNode read and set the map; the setter returns an undo\.
  - insertCanonicalSysBtreeLeafInDB and mirrorCatalogRelToPostgresDB resolve the file through
    catalogRelFileOID\.
  - PGClassRowsForDBOid renders the mapped relfilenode for that database\.
  - At startup, initdb\.ReloadCatalogRelFileNodes rebuilds the map from each database's pg\_class heap: a system
    row whose relfilenode is neither 0 nor its OID\.
- **Verification:**
  - A fresh cluster and its restart produce no entries\.
  - Catalog writes \(CREATE TABLE with constraints\) still work in postgres and in a CREATE DATABASE'd database\.
  - TestCatalogRelFileNodeMap\.
- **Next:**
  - n2e2: setCatalogRelfilenode \(the pg\_class heap UPDATE\) and the rebuild of a non\-mapped catalog index from its
    heap rows \(catalogIndexDefs\) into a new file, for REINDEX SYSTEM / TABLE / INDEX of a catalog\.
  - n2e3: the catalog TOAST index\.
  - Mapped catalogs need a relmapper write path \(ledger\)\.

## 0004n2e2 — REINDEX SYSTEM rebuilds non\-mapped catalog indexes into new relfilenodes \(done 2026\-12\-21\)

- **Code:** reindexOp\.reindexSystemCatalogs \(internal/executor/reindex\_catalog\.go\) runs for REINDEX SYSTEM\. For
  every index catalogIndexDefs gives of the catalogs in catalogRebuildColumns, reindexCatalogIndex does the
  following:
  - Creates a new relfilenode with the old file's metapage shape \(allequalimage kept, no root\), scheduled for
    removal on abort\.
  - Calls setCatalogRelfilenode \(sys\_catalog\_relfilenode\.go\): a heap UPDATE of the relation's own pg\_class row,
    with entries in both pg\_class indexes, the in\-memory map, an undo and a relcache invalidation\.
  - Inserts every live heap row's key through insertCanonicalSysBtreeLeafInDB, now routed to the new file\.
  - Drops the old file at commit\.
  - The catalogs covered are pg\_constraint, pg\_inherits, pg\_statistic, pg\_statistic\_ext, pg\_publication\_rel,
    pg\_policy, pg\_am, pg\_amop, pg\_amproc and pg\_depend\.
- **Correction to 0004n2e1:** catalog\.DefaultDBOid and PostgresDBOid are both 5\. base/1 is template1, which goopg
  does not write at runtime, and the "base/1 → base/5 mirror" copies 5 onto 5\. REINDEX SYSTEM in postgres
  therefore leaves template1's catalog files alone, as in PG\.
- **Result:**
  - The pg\_constraint\_oid\_index line of 090 test 15 now matches PG\. The test still fails on the catalog TOAST
    index line \(0004n2e3\), so prove stays at 54/64\.
  - Probed: the new file holds exactly the live heap rows' keys, sorted; the old file is gone after commit; the
    relfilenode survives a restart, and later catalog writes land in the new file\.
  - TestReindexSystemRebuildsCatalogIndexes \(internal/testport\)\.
- **Remaining \(ledger\):**
  - Mapped catalogs: pg\_class, pg\_attribute, pg\_type and pg\_proc go through the relmapper, as do the shared
    catalogs\.
  - Catalogs with explicit inserters outside catalogIndexDefs, such as pg\_namespace and pg\_attrdef, are not
    rebuilt\.
  - REINDEX TABLE / INDEX of a catalog relation is not wired\.
  - The rebuilt tree keeps goopg's name\-key layout for name keys \(sysBtreeUsesCstringKeys\)\.

## 0004n2e3 — REINDEX SYSTEM rebuilds each catalog's TOAST index \(done 2026\-12\-21\)

- **PG:** reindex\_relation with REINDEX\_REL\_PROCESS\_TOAST rebuilds a catalog's TOAST table index together with
  the catalog's own indexes\. 090 test 15 expects `pg_constraint|pg_toast.pg_toast_<oid>_index|…|relfilenode has
  changed`\.
- **goopg:** catalog\.SystemToastIndex resolves a system relation's TOAST table and index from the seeded pg\_class
  rows \(reltoastrelid, then pg\_toast\.pg\_toast\_<oid>\_index\)\. After a catalog's indexes, reindexSystemCatalogs
  rebuilds that TOAST index through the same reindexCatalogIndex:
  - keys \(chunk\_id oid, chunk\_seq int4\);
  - rows decoded with toastRelationColumns;
  - reindexCatalogIndex and fillCatalogIndex now take the column list\.
- **Result:** prove of 090\_reindexdb\.pl 54/64 → 55/64 \(test 15 passes; M0095\-0004n2e closes\)\. The new relfilenode
  of pg\_toast\_2606\_index survives a restart\. TestReindexSystemRebuildsCatalogIndexes checks both indexes\.
- **Remaining:** catalogs outside catalogRebuildColumns, such as pg\_rewrite's pg\_toast\_2618\_index, keep their
  files; this is in the 0004n2e2 ledger row\.

## 0004n3 — REINDEX SYSTEM CONCURRENTLY is refused \(done 2026\-12\-21\)

- **PG:** ReindexMultipleTables raises 0A000 "cannot reindex system catalogs concurrently" for REINDEX\_OBJECT\_SYSTEM
  with REINDEXOPT\_CONCURRENTLY, before any database\-name check \(indexcmds\.c\)\. ExecReindex's
  PreventInTransactionBlock runs earlier\.
- **goopg:** the reindexOp SYSTEM case raises the same error\. It used to skip silently, so `reindexdb
  \-\-concurrently \-\-system` exited 0\.
- **Result:** prove of 090\_reindexdb\.pl 55/64 → 56/64 \(test 37 passes; 42–49 are 0004n4\); regress create\_index
  607 → 606\.
- **Found nearby:** the REINDEX option\-list form `REINDEX \(CONCURRENTLY\) …` is a syntax error \(M0150\-0110\)\.

## 0004n4 — REINDEX \(TABLESPACE x\) of a TOAST relation is refused \(done 2026\-12\-21\)

- **PG:** ExecReindex resolves the TABLESPACE option first\. An unknown name fails 42704, and the database's own
  default tablespace means no move\. A system relation, which includes TOAST tables and indexes, cannot be moved,
  even with allow\_system\_table\_mods: 0A000 "cannot move system relation \\"%s\\""\. reindex\_index names the
  index; ReindexRelationConcurrently names the heap relation\.
- **goopg before:** the grammar parsed `TABLESPACE ColId` and dropped it\.
- **Now:**
  - The grammar carries the option list as reindexOpts and sets ReindexStmt\.Tablespace\. The parity\_goldens diff
    is exactly the 9 ReindexStmt lines, each gaining the field\.
  - reindexOp\.reindexTablespace resolves the option\.
  - The pg\_toast branch refuses a move, naming the TOAST index for the plain forms and the TOAST table for
    CONCURRENTLY\.
- **Result:**
  - prove of 090\_reindexdb\.pl 56/64 → 64/64; every M0095\-0004n child is done\.
  - regress tablespace 108 → 106\.
  - TestReindexToastWithTablespaceIsRefused\.
- **Remaining \(ledger\):**
  - REINDEX \(TABLESPACE x\) of a user table or index does not move the rebuilt index to x\. PG builds it there
    \(reindex\_index → RelationSetNewRelfilenumber in the new tablespace\)\.
  - The CREATE permission check on the tablespace is not done\.
  - Catalog relations other than pg\_toast ones are not refused, because REINDEX TABLE / INDEX of a catalog is
    not routed here \(0004n2e2 ledger\)\.

## 0004n — scripts/t/090\_reindexdb\.pl faithful port \(done 2026\-12\-21\)

- TestPort\_Scripts090Reindexdb \(internal/testport/scripts\_090\_reindexdb\_test\.go\) replaces the stub that only
  ran `reindexdb postgres`\. It transcribes the \.pl in order over the Cluster\.pm / Test::More mirror and makes
  all 64 assertions: the relfilenode / OID comparisons, the TOAST tablespace refusals, connection strings,
  \-\-jobs and object combinations\. It passes 64/64\.
- The engine work it needed was 0004n1 \(regclass for pg\_toast names\), 0004n2a–e \(catalog indexes in pg\_index;
  new relfilenodes and OIDs for REINDEX, CONCURRENTLY and SYSTEM\), 0004n3 \(SYSTEM CONCURRENTLY refused\), 0004n4
  \(TOAST TABLESPACE refused\) and 0004n5\.
