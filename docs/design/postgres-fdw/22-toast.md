# 22 — Values out of line are stored and read as in PostgreSQL

- Status: implemented
- Date: 2026-12-28, merged 2026-12-29
- Tasks in `TODO-PFDW.md`: P17-131, P14-66, parts of P14-82 and P14-87; replaces `docs/design/0000-0049/0046-0006-toast.md`

## 1. What was wrong

The chunks were in a file beside the table that no catalog described. A pointer had a form of its own. Each value was found by a scan of the whole
file, so reading 2000 values of 9 kB took 18 s, and `octet_length` read them too. The values of deleted rows stayed forever, and a PostgreSQL that
started on the directory, or replicated from it, could not read a value out of line.

## 2. What is there now

- **Relations.** A table has `pg_toast.pg_toast_N` and its unique index `pg_toast_N_index` on `(chunk_id, chunk_seq)`, with rows in `pg_class`,
  `pg_attribute` and `pg_index`, on disk too. The index is PostgreSQL's btree and is maintained and logged as such. If its file is missing, the
  first user builds it from the chunks (`executor/toast_relation.go`).
- **Pointers.** `varatt_external`, 18 bytes with the tag (`access/common/varatt`). The chunks are PostgreSQL's: 1996 bytes, pglz with its header.
- **When.** `executor/toast_helper.go` is `heap_toast_insert_or_update`: the four rounds, the `toast_tuple_target`, and the storage of the column.
- **Reading.** `executor/toast_fetch.go` is `heap_fetch_toast_slice`: by the index, and only the chunks of the slice for `substr` and `left` of
  a value with storage EXTERNAL. `octet_length` and `pg_column_size` read the pointer only.
- **Visibility.** SnapshotToast: a chunk counts unless its inserter is known to be aborted, and its xmax is ignored. The row decides.
- **Deletion.** The values of a version are deleted by the command that replaces or deletes it, unless the new version has the same pointer
  (`executor/toast_delete.go`). Values that were stored for a version that is not placed (a concurrent change came first, or ON CONFLICT took the
  row back) are deleted at once by the same command.
- **Unchanged values.** An UPDATE writes the pointer that the old version has. It is never computed from the value: the type may have changed.
- **VACUUM.** A TOAST relation is vacuumed after its table (`PROCESS_TOAST`, `PROCESS_MAIN`) or by its name, with horizons, statistics, a free
  space map and a visibility map of its own. Autovacuum takes it as a target of its own, with the `toast.` options, else those of the table.
- **Logical decoding** puts the chunks of a transaction together. A HOT update logs the old row only if an identity column is out of line.
- **Composite, range and enum values** that are out of line are read the same way (`decodeToastPointer`), also by logical decoding.
- **amcheck.** `verify_heapam` checks a TOAST relation, and with `check_toast` the values of a table; `bt_index_check` checks the index.
- **Identity (M0150\-0088).** When a table first needs its TOAST relation, the relation and then its index take OIDs of their own from
  the OID counter, each with the file of the same number, as `create_toast_table` does (`giveToastRelationOIDs`, recorded in
  `Table.PGToastRelOID` / `ToastIndexOIDOverride` and their file fields). `pg_class`, `regclass`, the reload after a restart and
  `ToastRelFor` / `ToastIndexFor` all read these. CLUSTER and `VACUUM FULL` keep both OIDs and give both new file numbers from the
  counter, as `swap_relation_files` with `swap_toast_by_content` does. Logical decoding has only the files of a change, so
  `catalog.NoteToastFile` records each table file's TOAST file (never removed: older WAL may still be decoded) and decoding asks
  `catalog.IsToastFile` / `ToastFileOf` instead of testing the old number range. A synthetic number (table OID plus 100 000 000,
  index plus 200 000 000) is left only for tables of older data directories, and for a table whose TOAST relation is first made by
  a rewrite; it no longer resolves for a table that has OIDs of its own.

## 3. Differences from PostgreSQL that are kept

- `ALTER TABLE` that rewrites a table leaves the values where they are, and the TOAST relation keeps its OID.
  PostgreSQL's `ATRewriteTables` swaps the TOAST relations themselves (`swap_toast_by_content` false), so there the table gets the new
  TOAST relation's OID.
- Such a rewrite does not keep the compression of a value that is short enough for the row.
- `INSERT ... SELECT` compresses a value again instead of passing on the compressed one.
- A numeric that is out of line is stored again by each UPDATE of its row.
- `chunk_id` begins at 1 for each TOAST relation; PostgreSQL takes it from the OID counter.
- `jsonb` is stored as text (P18-213), so PostgreSQL cannot read it, and its size differs.
- TOAST relations of temporary tables are in `pg_toast`, not in `pg_toast_temp_N`.
- `verify_heapam` does not check the values of rows whose inserter is still running.
- The lock on the TOAST index lasts to the end of the transaction, so a reader in an open transaction holds up `REINDEX` of that index.

## 4. Tests

`testdata/tables/toast_*.sql`, `testdata/decoding/toast.sql` and the spec `toast_versions` have the output of PostgreSQL 18.3.
`TestE2E_PGStandbyReadsToastedValues` reads the values on a PostgreSQL standby.
