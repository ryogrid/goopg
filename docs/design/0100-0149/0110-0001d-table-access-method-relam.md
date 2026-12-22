# M0110-0001d — table access methods recorded as pg_class.relam

Status: accepted (2026-12-21)

## Problem

002_pg_dump creates a table access method that is the heap under another name
and moves a partitioned table onto it:

```sql
CREATE ACCESS METHOD regress_table_am TYPE TABLE HANDLER heap_tableam_handler;
CREATE TABLE dump_test.regress_pg_dump_table_am_parent (id int) PARTITION BY LIST (id);
ALTER TABLE dump_test.regress_pg_dump_table_am_parent SET ACCESS METHOD regress_table_am;
CREATE TABLE dump_test.regress_pg_dump_table_am_child_1 PARTITION OF … FOR VALUES IN (1);
CREATE TABLE dump_test.regress_pg_dump_table_am_child_2 PARTITION OF … FOR VALUES IN (2) USING heap;
```

goopg refused every `SET ACCESS METHOD` except `heap` (0A000). Both parsers
also dropped the `USING am` clause of CREATE TABLE. pg_class.relam was
computed from relkind alone, so pg_dump could not emit
`ALTER TABLE … SET ACCESS METHOD regress_table_am;` or
`SET default_table_access_method = regress_table_am;`.

## Design

- **Catalog.** `catalog.Table.AccessMethodOID` holds an explicit relam. 0
  means the default: heap (2) for r/t/m, InvalidOid for a partitioned table.
  `catalog.TableRelam(t, relkind)` resolves the value. It is used by the
  virtual pg_class builder (`catalog.go`) and by the PG-format pg_class heap
  row (`pg18_user_catalog_rows.go`); `relamFor` now delegates to it.
- **Persistence.** The physical pg_class decoder reads relam (offset 84,
  `PGClassRow.RelAm`). The startup reload restores it for `p`, and for `r`/`m`
  when it is not heap.
- **Resolution** (`executor/table_access_method.go`) follows
  `get_table_am_oid`:
  - built-in `heap` → 2; any other built-in AM → 42809 "is not of type TABLE";
  - an unknown name → 42704;
  - a user AM of type INDEX → 42809.

  A user TABLE AM is accepted only when its handler is `heap_tableam_handler`
  (pg_proc 3). Its TableAmRoutine is heapam's, so the stored format is
  identical. Any other handler stays 0A000, because goopg has no other
  storage engine.
- **CREATE TABLE** takes DefineRelation's choice of AM:
  1. the explicit `USING` clause;
  2. otherwise, for a partition, the parent's relam;
  3. otherwise, for a relation with a table AM, `default_table_access_method`.

  A partitioned table without `USING` keeps InvalidOid. This choice is made
  in the plain CREATE TABLE path, in CTAS, and in PARTITION OF.
- **ALTER TABLE … SET ACCESS METHOD { name | DEFAULT }** follows
  ATPrepSetAccessMethod. DEFAULT on a partitioned table means InvalidOid;
  otherwise it means the GUC. Two such subcommands raise 42601. The statement
  only re-records relam and re-syncs the pg_class heap row. PG would rewrite
  a storage relation into the new AM, but every AM goopg accepts is the heap,
  so that rewrite would produce identical tuples.

## Verification

- `TestTableAccessMethodRelam`.
- On a live probe, pg_dump emits exactly the 002 lines, and the dump is
  byte-identical after a restart.
- Regress create_am: 150 → 90 mismatched lines against a HEAD worktree
  baseline. psql: 232 → 231.

## Not done

- No pg_depend row ties the relation to its AM, so `DROP ACCESS METHOD`
  does not refuse while tables still use it.
- `ALTER MATERIALIZED VIEW … SET ACCESS METHOD` is not routed here.
- The rewrite gives the table no new relfilenode.
