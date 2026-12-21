# 0110-0003b — bt\_index\_check of the nailed catalog index stubs

Split from [0110-0003](0110-0003-pg-amcheck-tap-port.md) \(pg\_amcheck TAP port\), which is over the D3 size limit.

## Nailed catalog index stubs checked under their real key shape \(AI-20261221-001705-001, 2026-12-21\)

**Regression:** `TestPort_PgAmcheck002Nonesuch` failed in nightly
20261221-001705. Since M0095-0004n2a, `pg_index` lists the catalog
indexes, so pg\_amcheck runs `bt_index_check` on every one of them. The six
nailed index stubs (`catalog.go`, M0134-0062) are registered with no table
and no key columns:

- `pg_class_oid_index` (2662)
- `pg_class_relname_nsp_index` (2663)
- `pg_index_indexrelid_index` (2679)
- `pg_index_indrelid_index` (2678)
- `pg_database_oid_index` (2672)
- `pg_shdescription_o_c_index` (2397)

With no key columns, the check fell back to the blob key format and compared
the PG tuple images bytewise. A little-endian oid then misorders: 256 sorts
below 1. The healthy pages were therefore reported as "high key invariant
violated" (2662) and "item order invariant violated" (2678, 2679). The two
shared indexes were also looked up under `base/<db>/` instead of
`global/`, and failed with "lacks a main relation fork".

**Fix:** `nailedIndexKeyShape` (`operators_bt_index_check.go`) gives
`bt_index_check` a copy of the stub with the key columns PG declares (all
`oid`). The key format and comparator come from that copy, and a shared
index is read from `global/`. The stub itself stays table-less, so REINDEX
of it remains a no-op.

**Results:** every btree catalog index in a fresh cluster checks clean
(heapallindexed and parent/rootdescend forms included). All 8 pg\_amcheck
ports pass. `TestNailedIndexKeyShapeOrdersOidKeys` pins the ordering.

**Not done** (ledger row 2026-12-21):

- `pg_class_relname_nsp_index` keeps the bytewise path. PG stores its name
  key as a cstring image.
- For the stubs, the heapallindexed and checkunique tiers still do nothing
  (they need `idx.Table`).
- The other ~157 catalog indexes resolve as captured system relations and
  are reported clean without being read.
