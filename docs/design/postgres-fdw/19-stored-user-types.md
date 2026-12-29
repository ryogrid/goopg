# 19 — How values of the user's enum and composite types are stored

- Status: reviewed 2026-12-26 (by reading the code); the findings were checked and are incorporated
- Date: 2026-12-26
- Tasks: P18-79 in `TODO-PFDW.md`; part A is P18-97, part B is P18-100, part C is P18-101

An enum value is stored as its label and a composite value as its text, `(1,x)`. Everything that `ALTER TYPE` changes in the type is therefore
wrong in the rows that exist. PostgreSQL stores the OID of the label, and a tuple with the OID of its type; goopg shall do the same.
A changed on-disk format is allowed: data that is loaded now can be loaded again (section 8).

## 1. What is wrong today

Each line was run on d02a7e555 and on PostgreSQL 18.3 with the same statements.

| Statement | goopg | PostgreSQL |
|---|---|---|
| `ALTER TYPE en RENAME VALUE 'b' TO 'bb'` | stored rows still show `b`; `v = 'bb'` finds nothing | shows and finds `bb` |
| about 23 times `ADD VALUE ... AFTER 'a'` | the labels are renumbered, the index entries hold the old numbers: `v = 'z'` finds 0 of 1000 rows, a primary key accepts a second `z`, `min` and `max` are wrong | an entry holds the OID, nothing changes |
| `ALTER TYPE ct DROP ATTRIBUTE b` | `(1,x,2)` keeps three fields, the later ones move: `invalid input syntax for type integer: "x"` | `(1,2)` |
| `ALTER TABLE a DROP COLUMN x` with a column of type `a` elsewhere | the field `z` returns the value of `x` | the field is skipped |
| `ALTER TYPE ct ALTER ATTRIBUTE a TYPE bigint` while a column uses it | accepted | `cannot alter type "ct" because column "t.va" uses it` |
| `pg_column_size` of an enum / of `(1,2,)` | 1 (length of the label) / 7 | 4 / 33 |
| `pg_attribute.attbyval` of an enum column | false | true |
| histogram of an enum column | in the order of the texts | in the order of the type |

A label that was rolled back must never be stored, as its OID means nothing afterwards. Today that is guarded by the name of the type and of the
label (`isUnsafeEnumValue`), so it can be avoided: `ADD VALUE`, then `RENAME VALUE` or `RENAME TO`, then use, then ROLLBACK; and a type created in the same
transaction makes its labels safe also if they are added in a savepoint. This is repaired first (section 10, step 1).

100,000 rows `(id int, st en, sts en[], c co)`, bytes, labels of 6 to 8 letters:

| | PostgreSQL | goopg |
|---|---|---|
| table | 10,117,120 | 11,075,584 |
| index on `st` | 712,704 | 679,936 |
| index on `(st, id)` | 2,260,992 | 3,178,496 |
| index on `sts` | 5,005,312 | 5,021,696 |
| index on `c` | 5,931,008 | 4,104,192 |

## 2. What PostgreSQL does

| Part | Source | Rule |
|---|---|---|
| Enum value | `enum_in`, `enum_out`, enum.c:109, :155 | 4 bytes, by value, alignment `i`: the OID of the row in `pg_enum`. Output reads the label from the catalog. |
| OIDs of labels | `EnumValuesCreate`, pg_enum.c:84; `AddEnumLabel`, :292 | CREATE TYPE takes even OIDs in ascending order. A label added later gets an even OID only if that sorts correctly against all even ones, otherwise an odd one. |
| Order | `enum_cmp_internal`, enum.c; `compare_values_of_enum`, typcache.c:2664 | Equal OIDs are equal; two even OIDs compare as numbers; otherwise by `enumsortorder` from the type cache, which is loaded again if an OID is missing. Equality and hashing look only at the OID. |
| Renumbering | `RenumberEnumType`, pg_enum.c:761 | Changes `enumsortorder` of all labels and nothing else: the order between them is the same. |
| Composite value | `heap_form_tuple`, heaptuple.c:1117; `heap_copy_tuple_as_datum`, :1081 | A varlena with alignment `d`: `HeapTupleHeader` whose first 12 bytes are length, typmod and type OID, `t_ctid` invalid, number of attributes, null bitmap, attributes as in a table row. No external TOAST pointer inside (`toast_flatten_tuple_to_datum`). The type OID is never that of a domain. |
| Attributes | `record_out`, `record_in`, rowtypes.c | By position in the row type; dropped ones are skipped, and stored as NULL. A value with fewer attributes than the type has NULL for the rest. |
| Order | `record_cmp`, rowtypes.c:823; `record_eq`, :1067; `hash_record`, :1812 | Attribute by attribute, without the dropped ones, by the default btree or hash operators of their types; NULL is greater than a value and equal to NULL. |
| Index entry | — | The value as it is stored in the table; the order comes from the operator class. |
| ALTER | `find_composite_type_dependencies`, tablecmds.c:6936 | What would need stored values to be converted is refused if a column has the type, also through arrays, ranges, domains and other row types: another type of an attribute, a new column with a default that has to be computed or stored in the rows. ADD, DROP and RENAME of an attribute are allowed. |

## 3. How a decoder learns the type

`DecodeRowIntoMctx` and its relatives get `[]catalog.Column` and no catalog. They are called from about 170 places in 43 files, 58 of them in
`initdb/catalog_heap_reload.go`, which reads only system catalogs. `LookupEnum` per value once took 18 % of the CPU of TPC-H (`enumcols.go`).

**Pointer in `catalog.Type`.** No signature changes, and a forgotten caller works. But `Type` is copied into every expression, column and plan
node, and grows from 48 to 56 bytes. It is compared with `reflect.DeepEqual` (undo journal, plan locks) and written as JSON (decoding history), where a
pointer to a type that itself has fields with types leads through the whole catalog. A copy that was made before a rollback or a DROP points to an
object that is no longer the registered one, and nothing shows it.

**Table of resolved types per relation descriptor.** `colTypeInfo` is this already: resolved once in the operator's `Open`, one entry per column, with the
other properties of the type, and `TupleDesc` (packedtuple.go) holds columns and `colTypeInfo` together for rows that are kept. One pointer in it costs nothing
for a table without such types. The disadvantage is that every caller has to pass it, and that a caller without it must not read four bytes of an
enum as text.

**Decision:** the table, plus one fact in `catalog.Type` that needs no resolution: `Class byte` (0 built-in or unknown, `e`, `c`, `r`, `m`; a domain has
the class of its base type), in the padding after `IsArray`, so that `Type` stays at 48 bytes. It is set where a column gets its type: CREATE and ALTER
TABLE, the attributes of a composite type, and the reload of `pg_attribute`. It is enough for length, alignment and storage, so a tuple can be walked, and a dropped
column whose type is gone too can be skipped, without the type. The type is found by database and name as now, which is unambiguous for enums until P18-99;
`RowTypeOID` keeps its meaning.

`colTypeInfo` gets `user *userType`:

```go
type userType struct {
	oid    uint32
	enum   *catalog.EnumType // immutable; the live one after an unknown OID
	fields *TupleDesc          // composite: all attributes by number, with the dropped ones
	elem   *userType           // range: of its subtype
}
```

- `ctx.colTypes(cols)` resolves and keeps it for the statement, keyed by the address of the column list, and is nil if no column needs it; `ctx.resolveColTypes(cols)` is
  for an operator that needs the rest of `colTypeInfo` too. The decoder makes the enum datum. `ctx.enumColumns` and `applyEnumColumns` remain for rows that do not come
  from storage (constraints, generated columns, triggers).
- The decoding functions with a column list alone remain for system catalogs, which have no such column. For a user's table there are `ctx.decodeHeapTuple`,
  `ctx.decodeHeapTupleInto` and `ctx.decodeValue`. The encoder resolves through its context.
- A value of a class other than 0 without its type is an error (`XX000`, with the name of the column), never a text. This is the guard against a caller that uses a
  function for system catalogs.

**States of a type.** The catalog is versioned: a session reads the live state or a view without the changes of others' open transactions
(uncommitted.go), and a rollback puts back fields by reflection (undo_journal.go). `EnumType.Values` is changed in place today, which neither can see and which races
with readers. An `EnumType` becomes immutable; every ALTER puts a new one into the registry, and views and undo work on the map as for other objects. A statement
keeps the one it resolved.

- Decoders and encoders read the state of their session.
- **An OID that this state does not know** is possible in a right database: after waiting for a row lock, and in a unique check, a statement reads a row with a label that was
  committed after it began. The decoder then takes the live type and keeps that; only if the OID is missing there too it is an error (`invalid
  internal value for enum: %u`, 22P03, as `enum_out`). `compare_values_of_enum` does the same.
- Index comparators use the live state, whoever runs them: an index is shared, and the order between labels is the same in every state. They too load it
  again if an OID is missing. A comparator cannot return an error; an OID that does not exist at all sorts after all others, by number, and the decoder reports it when
  the row is read.
- `LookupEnumByOID` stays a scan of all types under the lock: a statement resolves a type once and keeps the result.
- One inaccuracy remains: values that a statement decoded before and after a renumbering that it met in this way have numbers from two states. It needs a
  renumbering and a lock wait in one statement, and concerns the order only.

## 4. Part A: enum

**In memory.** `KindEnum` stays, without growing `Datum`: `Int` holds the label's OID in the upper and `enumsortorder` (a float4) in the lower 32 bits, `Buf` is
the label in the immutable `EnumType`, not a copy. Order uses the float4. Equality, hash tables and join keys keep using the label, which is unique in a type: some values
reach an operator as `KindString` (elements of arrays, fields of composite values, foreign rows, PL/pgSQL), and OIDs would lose such pairs. Where such a value is
compared for order it must be made a `KindEnum`; that is wrong today already and a commit of its own. Spill files write the 8 bytes and the label.

**Encoding.** The label becomes the OID in the encoder, through the descriptor. A string that is not a label is `22P02` there too; it has passed `enum_in` before, so
this is only a net.

**Arrays.** The element type in the header is the enum's OID and an element is 4 bytes, both ways in codec_array.go; in memory an array remains its
literal. Domains need nothing of their own.

**Index keys.** Today `EncodeFloat8(sort order)`, compared as bytes. An enum key gets the tuple format of the other types
(`buildPGIndexKeyDesc`) with the OID as image and a comparator of `enum_cmp_internal`: even OIDs directly, otherwise by the live type as described in section 3. `buildPGIndexKeyDesc` gets the catalog as an argument.

The tuple format holds for a whole index, and `buildPGIndexKeyDesc` refuses it if one key has no comparator (arrays, inet, records, jsonb), an explicit operator class, a
collation that is not bytewise, or is an expression whose type is not known. Beside an enum such a key would send the index back to the byte format, where the sort order
would be stored again. So for an index that contains an enum anywhere (also `en[]`, and a composite with an enum attribute, whose text is read until part B) each of the
first three gets a comparator that decodes both images, makes the present byte keys of them, with operator class and collation as today, and compares those: slow, but the
order is by construction the one of today. An expression without a known type beside an enum is refused by CREATE INDEX. All other indexes keep their format. An array of
enums compares element by element with the enum's comparator. Deduplication is allowed for an enum (`btequalimage`).

**What a PostgreSQL standby sees.** `pgClassRelhasindex` publishes the indexes of a table if a descriptor exists for each. A descriptor with one of the slow comparators is ordered as
goopg orders, not as PostgreSQL, which would descend it wrongly. The descriptor therefore says `PGOrdered`, false with a slow comparator, and only indexes with it true
are published. An index on an enum alone, or with other types that have comparators, is.

A hash index is a btree in goopg and GiST, GIN and BRIN indexes have no storage, so nothing else holds keys. A BRIN index on an enum, which goopg creates, is refused:
`data type en has no default operator class for access method "brin"`.

This removes the conversions in the index build, in `ON CONFLICT`, in index-only scans (which cannot give the label today), in `bt_index_check` and in the probe.

**DDL.** CREATE TYPE and ADD VALUE take even and odd OIDs by the rule above. `RENAME VALUE` changes the row in `pg_enum` and nothing in tables.
Expressions are stored as text, so a DEFAULT, CHECK, index predicate, view or policy with the constant `'a'::en` needs the new label: the function that
rewrites them when a type is renamed gets a case for constants of this type. PostgreSQL has the OID in them and prints the new label.

**Missing values.** `Column.MissingValue` (attmissingval) is a decoded value kept with the table. For a column of class `e` it is kept as the stored image and decoded with the
descriptor, otherwise the old label and number stay after a rename.

**ANALYZE.** Most common values and histogram bounds are kept as text in memory and as an array in `pg_statistic`. That array holds OIDs, as every other enum
array, and the texts are made when it is loaded; `RENAME VALUE` drops the loaded copy. `StatValuesDecoder` gets the catalog, as the array names only the element's OID. The histogram is sorted by the type's order.

## 5. Part B: composite

**Format.** As in section 2, built with the functions that build a heap row; the fields go through the same encoder with the descriptor of the row type, so nested types, arrays and
enums inside need nothing more. `Class` `c` gives alignment `d` and a varlena length; compression and TOAST work on it as on any varlena. A field that is
an external TOAST pointer is fetched first.

**In memory** a composite value stays its text for all that reads it (over 40 places): the encoder runs `record_in`. But a scan does not make the text. Its Datum is a
string whose `ArenaID` is `mmgr.NoContextID` and whose `Buf` is a `rowValue`: the stored tuple and its type. `StringValue` runs `record_out` once, when it is asked;
`(v).a`, the key for GROUP BY and hash joins and storing the value in a column of the same type take the tuple. The `ArenaID` makes operators that keep or hand over a row turn it
into the text, so a `rowValue` stays with the goroutine that read it. A scan checks the sizes of the attributes, as `StringValue` cannot return an error.

**Attribute numbers.** `CompositeField` gets `Dropped` and keeps its place; the number is the place plus one. `DROP ATTRIBUTE` marks the field, and
`pg_attribute` gets the row `........pg.dropped.N........`. All loops over `Fields` that mean the visible ones must skip it. To let the compiler help, `Fields`
is renamed to `Attrs` and a method `Visible()` is added.

The row type of a table takes the table's columns. goopg's `ALTER TABLE ... DROP COLUMN` takes the column out of the rows and gives those behind it new numbers, so a
table never has a dropped attribute, and values of its row type that are stored elsewhere would be read wrongly. Therefore DROP COLUMN writes those tables again
(`row_type_changes.go`): each value is read with the old row type, in which the column is marked as dropped, and stored with the new one; their indexes are built
again, the statistics of these columns go. PostgreSQL touches none of them. ADD COLUMN and RENAME COLUMN need nothing.

**Index keys.** The stored value, with a comparator of `record_cmp`: for each attribute that is not dropped, the comparator of its type from part A. The row type
is looked up by the OID in the value's header.
An attribute without an order (json) is refused at the first row (`could not identify a comparison function for type json`), by PostgreSQL at the first comparison.

**Statistics.** `pg_statistic` has the values as tuples, in memory they are texts. A change of a type in them (attributes, labels) encodes the texts before and decodes them after it.

**DDL.** `find_composite_type_dependencies` over `pg_depend`, called where PostgreSQL calls it (ALTER TYPE, ALTER TABLE, and typecmds.c for domain
constraints), with its messages. Without it a value with an attribute of the old type would be read as the new one, so it belongs to this part.

## 6. Part C: ranges

`er` as a range over an enum was stored as the text `[a,b)`, and so were all other ranges and multiranges, built-in ones too. A renamed label was therefore still
wrong in a range after part A. Now they are stored as `range_serialize` and `multirange_serialize` do: type OID, bounds as stored values, flag byte (package
`internal/utils/adt/ranges`). `Type.Class` is also set for the built-in ranges (`r` and `m`; `R` and `M` if the subtype and so the type is aligned to 8 bytes).

- In memory a value stays its text, or is made on demand as in part B (`storedValue`). The range functions, keys and `INSERT ... SELECT` read the bounds from the stored form. The text
  of a range is read once for an INSERT.
- The bounds are laid out as the attributes of a row of two columns, so `appendRowPGCtx` and the row decoder read and write them.
- An index has the stored value in PostgreSQL's tuple format, with `range_cmp` as comparator (`range_ops`, `multirange_ops`). The byte keys that were made from the text are gone.
  An index on a range over composite values was refused before.
- Bounds of a composite type, text or array were compared as untyped texts: `["(zz)","(aa)"]` over an enum attribute was refused.
- ANALYZE makes what `compute_range_stats` makes, null fraction, width and `n_distinct` -1, and no most common values. The histograms of bounds and lengths are missing, as nothing uses them.

## 7. WAL, decoding, replicas, restart

- **WAL.** Heap and index records carry tuples as bytes. No record changes. Replay does not compare keys; it never needs a type.
- **Physical standby.** It reads `pg_enum`, `pg_type` and `pg_attribute` from the same pages and reloads them as before.
- **Logical decoding.** `pgoutput` and `test_decoding` print from `ColumnDef.Type` without a catalog. `ColumnDef` gets the labels by OID (part B: the attributes) with it.
  PostgreSQL decodes with the labels of the time of the change; goopg has `DecodingHistory`, which compares the definitions of all relations before and after a DDL and
  keeps the replaced ones in the WAL. With the labels inside the definition this covers RENAME VALUE, DROP TYPE and DROP TABLE without a new kind of entry. They are compared by
  pointer first.
- **Apply worker.** It gets text, but looks for the local row by comparing stored forms: `applyStoredForm` encodes and decodes without a descriptor and ignores
  errors, and `applyDatumEqual` calls values of different kinds unequal. Both get the descriptor, and an error there is an error of the worker.
- **Restart.** Types are loaded before user tables are read, and each label's OID moves the OID counter. New: attributes that are dropped, and `Class`
  from `atttypid`; for a dropped column, whose `atttypid` is 0, from `attlen` and `attalign`.
- **TRUNCATE, VACUUM FULL, ALTER TABLE with a rewrite** decode and encode again and need only the descriptor. A template copy of a database copies files; label OIDs and
  type OIDs stay the same with `pg_enum` and `pg_type`.
- **postgres_fdw** sends and receives text. Nothing changes; whether an enum is sent is decided as before.

## 8. Directories of older versions

Not supported, and there is no conversion. `goopg_features` of a new directory has the line `enum-oids`. The server refuses a directory without that line if
an enum type exists in one of its databases (`checkUserTypeFormats`, `database files are incompatible with server`, with the hint to dump and load); otherwise it adds the line.
Directories without enum types, the TPC-H and TPC-DS ones included, go on working. A directory that PostgreSQL made gets the line when it is adopted. Part B has the line `composite-tuples`; it counts
composite types and columns with the row type of a relation. Part C has `range-bounds` and counts
columns of range and multirange types.

## 9. What must not get worse

Before each merge, against the commit before, in instructions of the server process (`perf stat -e instructions:u`), limit 1 % without a reason:

| Measurement | Why |
|---|---|
| pgbench `-S` and simple update, simple, extended and prepared | a descriptor per statement |
| Sequential scan, index scan and INSERT ... SELECT of a table with only built-in types | the decoder's inner loop |
| TPC-H and TPC-DS plans and times (coordinator) | the same; plans must be identical |
| Enum: scan with a condition, sort, GROUP BY, hash join, index build, index-only scan, COPY in and out | fewer bytes, no search of the label by text; expected better |
| Composite: scan of `c`, scan of `(c).id`, INSERT, index build | the text is made when it is asked for. Measured with 5 attributes and 100,000 rows, new to old: INSERT 1.3, INSERT ... SELECT 0.6, `(c).id` 0.4, index build 0.3, GROUP BY 1.4, `count(c)` 1.8 (3,400 instructions a row), output of `c` 6 (it is formatted now; 3.1 times PostgreSQL) |
| Ranges: 100,000 rows `(int, int4range, numrange, int4multirange)` | measured, new to old: INSERT 1.15, INSERT ... SELECT 0.5, `r @> 500` 1.2, `lower(r)` 1.05, join on `r` 0.9, index build 0.8 and 0.6, ORDER BY 0.7; output of `r` 2.7 (it is formatted now) |

Sizes of the tables and indexes of section 1: those with an enum must reach PostgreSQL's within 2 %.
Plans can change for tables with enum columns, by smaller tables and right histograms; TPC has none.

## 10. Order of the work

Each step is a commit that passes all tests. Steps 1 to 5 are right without the new format. All are done.

1. Labels that are not committed are known by their OID; types created at the outermost level only, as `uncommitted_enum_types`.
2. Immutable `EnumType`; even and odd OIDs.
3. Constants of the type in stored expressions follow RENAME VALUE: the texts are analyzed before the change to find the literals of the type, and get the new
   label after it (`enum_stored_labels.go`).
4. `KindEnum` where values of an enum are compared for order without a scan. Done: elements, fields, casts, PL/pgSQL variables and record fields, and the functions of enum.c by their OID.
5. `Class` in `catalog.Type`; decoders of a user's table take the resolved types; measurements of section 9.
6. **A**, one commit, as a mixture reads wrongly: the OID in heap, arrays, missing values and `pg_statistic`; labels in `ColumnDef`; index format with comparators and
   `PGOrdered`; hash and range keys of partitions. What came out differently:
   - The comparator beside an enum that makes byte keys is the one of the present format of that column. An index stays in the byte format, with the order of the labels inside, if
     no key is an enum or an array of one (a composite with an enum attribute), or if an expression beside an enum has no known type; the latter is not refused.
   - A hash index with an enum has the tuple format too, but is not published: PostgreSQL would look for hash pages.
   - `RENAME VALUE` renames the labels in the loaded statistics; they are not dropped. The `stavalues` of an array column are an array of arrays (`_int4` in the header), for built-in elements
     too: PostgreSQL crashed on the texts that were there.
   - `pg_index.indcollation` of a key of a user's type is 0 and `indclass` is `enum_ops` or `array_ops`; with the values before PostgreSQL used no such index, or refused the table.
   - A label that a statement meets for the first time in the text of an array or a composite value is looked up in the live state too (`labelOfValue`), as an unknown OID is; what a user
     writes is not.
   - An index build numbers the labels once and sorts by the numbers.
   - BRIN on an enum is still accepted (without storage).
7. **B:** dropped attributes and refusals, then format and index comparator. What came out differently:
   - Tables with values of a table's row type are written again by DROP COLUMN (section 5).
   - `x IS [NOT] NULL` of a composite column was taken as a condition for an index and folded for a NOT NULL column; it is a question about the fields (`argisrow`).
   - The planner knew nothing of NULLs in indexes with a key of a user's type and did not use them for an order.
   - The text on demand (section 5): without it `count(c)` cost 12 times as much as before.
   - The row of a domain in `pg_type` had `textout` for each base type that is not a scalar of the system; PostgreSQL printed the bytes.
8. **C:** ranges (section 6).

A is estimated at 1,200 to 1,800 lines with tests, more than the first estimate, because steps 1 to 5 are in it; B at 1,500 to 2,500; C at 300 to 500.

Tests: scripts of `testport/testdata/types` recorded from PostgreSQL for each line of section 1, each also after a restart and through an index; a comparison of `heap_page_items` and
`bt_page_items` bytes with PostgreSQL for one row of each type; decoding a RENAME VALUE, a DROP TYPE and a DROP TABLE after the change; renumbering under a running index scan of another session.
From the review: ADD VALUE with RENAME VALUE, RENAME TO, a savepoint and a rollback; a row read again after a lock wait with a label that is new to the statement; joins
between values from a scan and from arrays, functions and foreign tables; indexes of an enum with an operator class, a collation and an expression beside it; a PostgreSQL standby that
queries a table with an index on `(en, int[])`; the apply worker with REPLICA IDENTITY FULL; ADD COLUMN with a default, then RENAME VALUE; prepared plans and open cursors
across a rename.

## 11. Known gaps

- GiST and SP-GiST indexes on ranges have no storage, as before.
- PostgreSQL cannot follow goopg's TOAST pointers (13 bytes instead of 18), in columns of any type.
- `ROW(...)::ct` in a stored expression (DEFAULT, CHECK) is a text: it fails after an attribute is dropped or a label in it renamed. PostgreSQL has a constant there.
- Sorting across a renumbering within one statement (section 3).
- A PL/pgSQL variable, and a cursor that is open, show the old label after `RENAME VALUE` in the same transaction; the scans of the function that renames follow it.
