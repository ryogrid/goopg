# Partitioned and inheritance tables in a created database (M0150-0001)

Status: done 2026-12-16.

## Problem

In a database made by `CREATE DATABASE`, INSERT into a LIST, RANGE or HASH
partitioned table failed with `no partition of relation "lp" found for row`.
The same statements worked in `postgres`. With routing fixed, more broke:

- a SELECT on the parent returned no rows;
- UPDATE and DELETE on it affected 0 rows;
- TRUNCATE left the partitions' rows;
- an inheritance parent's scan missed its children.

## Cause

`catalog.InMemory` keeps each database's tables in its own namespace
(`c.ns(dbOid)`), but partition and inheritance links are keyed by the
parent's OID alone:

- The routing lookups (`FindPartitionForValue`, `FindRangePartitionForValue`,
  `FindRangePartitionForDatums`, `FindHashPartitionForValue`,
  `FindHashPartitionByHash`) scanned `c.ns(DefaultDBOid)` only.
- `PartitionChildren` and `InheritanceChildren` resolve the children in the
  database the caller passes, and default to the default database. Almost no
  caller passed one.
- The inheritance child scan's "vanished child" check (`skipIfVanished`)
  looked the child up in the default database, so every child of a created
  database counted as dropped.

The fix can't fall back to searching every database: CREATE DATABASE copies
the template's tables with the same OIDs, so an OID-only search could return
the template's children.

## Change

- **Routing:** the five lookups take an optional database (`dbOid
  ...uint32`). The executor's routing passes `parent.DBOid`, resolved with
  `catalog.NamespaceDBOid`.
- **Child lookups:** every `PartitionChildren` / `InheritanceChildren` call
  whose argument is a table's `.OID` passes that table's database:
  - the planner's leaf and inheritance expansion
    (`collectAllPartitionLeaves`, `collectInheritanceDescendants`);
  - the DML leaf collection (`collectDMLPartitionLeaves`);
  - foreign keys, MERGE, ANALYZE, the DDL paths, relation sizing and self-join
    removal.

  In the default database the result is unchanged: `NamespaceDBOid(0)` is
  the default database.
- **Vanished-child check:** the scan's check and the parent type re-check
  look in the child's own database.

## Verification

- `TestPort_PartitionsInCreatedDatabase` (PG 18.3 arm) runs in a created
  database:
  - LIST, RANGE and HASH routing;
  - SELECT, UPDATE and DELETE;
  - a DEFAULT partition;
  - ATTACH and DETACH;
  - TRUNCATE;
  - an inheritance parent with SELECT, UPDATE and DELETE.

  It fails on HEAD.
- Regress against a HEAD binary, 11 cases: partition_prune, partition_join,
  partition_aggregate, inherit, insert, update, truncate, alter_table,
  create_table and foreign_key are unchanged. Regress runs in the default
  database.
- Gates:
  - units;
  - tpch-spotcheck;
  - tpcds-sf025 sweep;
  - TPC-H acceptance arm;
  - TPC-DS fire set (99/99 match, no plan changed).

## Left open

- `regclass` output prints the OID for a table in a created database
  (M0150-0079).
- Child lookups that take a bare OID still use the default database: the
  `IndexPartitionChildren` callers, the OID-keyed `InheritanceChildren` /
  `PartitionChildren` calls in operators_ddl.go, ANALYZE's
  `catalogPartitionChildren`, and the detach-pending markers
  (`MarkPartitionDetachPending`). Recorded in the ledger.
