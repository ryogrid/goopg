# 03 Programs and kernels

## 1. Terms

- **Program**: the provider-independent description of the work for one row: input columns, constants, a list of steps,
  results. The counterpart of `ExprState`. Built by the executor, interpreted by `interp.go`, translated by the provider.
- **Kernel**: a program plus the kind of loop around it, compiled to one native entry point.
- **Batch**: what one call processes: the visible tuples of a page, or a block of inner rows.
- **Verdict** of a row: `reject`, `pass`, `redo`. `redo` has exactly the meaning of `pageUnknown` in `scan_page_qual.go`: Go decides.

## 2. Values in a program

| Class | Native form | SQL types |
|---|---|---|
| bool | i1 | boolean |
| int | i64, with the declared width 2, 4 or 8 for overflow checks | int2, int4, int8, oid |
| time | i64, microseconds as goopg's `Datum` holds them, with a kind | date, timestamp, timestamptz |
| dec | i64 mantissa and i32 scale | numeric that fits goopg's int64 lane |
| str | pointer and length, borrowed from the page or the constants | text, varchar, bpchar, "char", name |

Each value has a null flag. All else, among it a numeric that does not fit, infinite and NaN values, TOAST pointers and compressed
varlenas, gives `redo`. float4 and float8 are not supported at first: goopg has no float64 `Datum`, and no benchmark query depends on them (deferred).

A date is stored as days and held as microseconds; the conversion with its range check is that of the decoder in `codec.go`.

## 3. Steps

### 3.1 Supported steps

| Step (name as in `execExpr.h`) | Use |
|---|---|
| `SCAN_FETCHSOME` | deform up to column n |
| `SCAN_VAR`, `INNER_VAR`, `OUTER_VAR` | read a column |
| `CONST` | constant |
| `PARAM_EXEC`, `PARAM_EXTERN` | parameter, column of an outer query: like a constant, but written into the state block again at each rescan. A value of an unexpected class switches the kernel off for that scan |
| `FUNCEXPR_STRICT` with an operator code | arithmetic `+ - *`, unary minus; comparison; the operator is emitted in line |
| `BOOL_AND_STEP_*`, `BOOL_OR_STEP_*`, `BOOL_NOT_STEP` | three-valued logic with PG's short cut |
| `QUAL` | implicit AND; NULL and false leave the program |
| `JUMP`, `JUMP_IF_NULL`, `JUMP_IF_NOT_NULL`, `JUMP_IF_NOT_TRUE` | CASE, COALESCE |
| `NULLTEST_ISNULL`, `NULLTEST_ISNOTNULL`, `BOOLTEST_*` | |
| `SCALARARRAYOP` over constants | `IN` lists of integers, numerics and strings; more than 8 elements: sorted, binary search |
| `AGG_STRICT_INPUT_CHECK_*`, `AGG_PLAIN_TRANS_*` | aggregate transitions, §5 |
| `HASHDATUM_*` | group keys, §5.3 |

Not supported: functions, casts except those the slab treats as a relabel, LIKE, sublinks, arrays, rows, JSON, collation-aware ordering. A
string comparison for order is supported under the C collation only; equality under every deterministic collation.

### 3.2 Where programs come from

From the compiled slab (`ExprNode`), the plan's expression and the types of the input columns, walked together as `planPageQual` does. The slab
alone is not enough: a `ColumnRef` node has only an index, `BinaryOp` only an overflow code, and `IN` is an adapter around the plan's expression. The slab gives the resolved
coercions. Constants are folded only in scan quals; for aggregate arguments and join filters the builder folds them itself, and a failure of that means "not supported".

The builder accepts a node only if operand classes are known *statically* from the column types. int and dec meet in CASE and COALESCE (`ELSE 0`): the int becomes a dec of scale 0. `evalFastExpr` chooses by the kind of the value; where a static type allows two kinds, native
code handles the common one and gives `redo` for the others.

Above a scan the kind is not fixed even by the type: a numeric sum may be held as an integer, special values as strings. K4 checks each value when it copies it.

### 3.3 Splitting a qual

If some conjunct is not supported, only the **leading** supported conjuncts go into the program, and Go evaluates the rest for the rows that
pass. A conjunct after an unsupported one is never moved forward, since it could raise an error, or hide one.

### 3.4 Limits

Compile time grows faster than the number of columns (measured, passes and emission): 16 columns 4-12 ms, 100 columns 36-73 ms, 400 columns 0.2-0.8 s, 1600 columns 1.2-3.9 s.
So: at most 512 steps, 4096 IN elements, 200 walked columns and 64 output columns; `default<O3>` only up to 64 walked columns. A program above a limit is not compiled. The limits are
constants that P5 checks against measurements.

## 4. Kernel ABI

### 4.1 Entry point

```c
int32_t kernel(const uint8_t *input, const uint8_t *rows, struct KernelState *st);
```

- `input`: the 8 kB page. Go memory without pointers, valid for the call.
- `rows`: `[]visibleTuple`, 12 bytes each, pointer-free. Its layout is asserted at compile time on the Go side.
- `st`: allocated in C memory once per operator instance (per worker), never shared.

The call goes through goopg's own trampoline with `#cgo noescape` and `#cgo nocallback`. `st` and the function are passed as `uintptr`, the two Go
buffers as `unsafe.Pointer`. No Go pointer is stored in C memory.

### 4.2 `KernelState`

A header (`first`, `count`, `nsel`, `stop`, pointers into the block itself), then the constants, the selection vector, and the output columns:

| Array | Type | Content |
|---|---|---|
| `sel` | u16[n] | index of the row in `rows`; bit 15 set for `redo` |
| `val[c]` | i64[n] | integer, microseconds, mantissa, or page offset of a string |
| `aux[c]` | i32[n] | scale, or length of a string |
| `null[c]` | u8[n] | |

n is `MaxHeapTuplesPerPage` (291). A damaged page can list more visible tuples than that (`PageLinePointerCount` follows `pd_lower` without a limit, and tuples can overlap); such a
page takes the Go path, and the Go side of the call asserts `first <= count <= n`.

An output column takes 13 bytes per row, 3.8 kB per scan and worker. The block is allocated at the first page and freed at the end of the scan, so that an Append over many partitions holds only one. Constants are in the block and not in the code, so that the same code serves other literals (cache, 04 §6).
Offsets come from one Go function in `internal/jit/kernel.go` that the provider and the executor both use.

### 4.3 Deforming

`SCAN_FETCHSOME` calls the deform function, generated as `slot_compile_deform` does (04 §3). With `jit_tuple_deforming` off, the program
does not specialise on the tuple descriptor: alignment and null bits are tested for each attribute as `decodeRowRangeInfo` does.

## 5. Kernels

### 5.1 K1: scan filter and extraction

In `seqScanOp`, after `preparePage`, one call per page. Input: the qual and the read set (`readCols`, `deformBound`). Output: `sel` and
the read columns of the passing rows. `Next` then walks `sel`:

- a passing row: build the `Datum`s of the read set from the columns (numbers directly, strings copied into the page's arena as now), leave the others NULL;
  evaluate the rest of the qual, if any;
- a `redo` row: the present path, unchanged.

K1 replaces `pageQual`, the prefilter and `scanQualLead` for the scan. It is not used if the scan has a sampler, GiST/GIN predicate
locks, an ACL column hook, a requested ctid or system column, or deferred probe columns are armed; these keep the present path. (Deferral is never armed on a scan with a qual, so
little is lost.)

What `Next` does for each row stays exact:

- `statReturned` and `filterRemoved` count as the scan advances, not per page: the rejected rows are the gaps between consecutive entries of `sel`, and the rest at the end of the page.
- For each returned row `curSlot` and the ctid fields of the slot are set, since `currentTID` feeds row locks and joins; then `poisonDeformTail`, and the clone unless `borrowRows`.
- `rewind` resets the cursor in `sel` and reloads the parameters.

The rows of a page are judged before the first one is returned. This is not visible: native code raises nothing, evaluates only immutable
operators, and `redo` rows are evaluated in order when their turn comes, or never if a LIMIT stops earlier.

### 5.2 K2: scan, filter and plain aggregate

An aggregate without GROUP BY directly above a sequential scan, perhaps through a Project, where `aggregateBorrowsScanRows` holds. The
program ends in transition steps, and no `Datum` is built. Simple and Partial mode; both run the loop in `aggregateOp.Open`.

| Aggregate | Native state |
|---|---|
| `count(*)`, `count(x)` | i64 |
| `sum`, `avg` of integers | i64 sum, i64 count |
| `sum`, `avg` of numeric | mantissa i64, running scale, count, has-value |
| `min`, `max` of int, time, dec | value, scale, has-value |

- `FILTER` is a jump in the program. DISTINCT, ORDER BY, variance, money, interval, float, user-defined aggregates, `GroupedNoKeys` and `Passthrough` columns: the ordinary path for the whole node.
- **Sum of numerics:** the columns of the TPC-H corpus have no declared scale, so it varies from row to row. As in Go, the state starts with the first value's scale; a larger scale of an input
  rescales the sum, a smaller one the input.
- **min, max:** on a tie of numerics with different scales the later value replaces the state (`operators_join_agg.go:4654`).

**Two phases per row.** All filters, arguments and new states of a row are computed first, in registers, and stored only if none of them asks for `redo`. Otherwise a `redo` in
the last aggregate would count the row twice in the others.

At a `redo` row, which includes every overflow, the kernel stops before that row and returns its index. Go merges the native state into `aggRuntime`, runs the row through scan and `applyAgg`, clears
the native state and continues behind it. So the rows are processed in order. The merge uses the combine functions of parallel aggregation (`combineNumericSum`).

### 5.3 Grouped aggregates: Go first, then K3 for few groups, then batches

Measured before anything was built (31 December 2026, numbers in `TODO-JIT.md`, "P8 analysis"). For the same nodes with the same rows goopg needs 2 to 4 times the time of PG 18.3 in the
aggregate (Q1 of TPC-H 1.4 times, Q18 less than PG), and PG's own JIT saves only about 10 % of its time. So most of the difference is not interpretation of expressions, except in Q1. Order of work:

**(a) Better grouping in Go, for every build and every input (first).** Four changes in `aggregateOp` and `hashAgg`:

1. *Transitions chosen once.* `applyAgg` finds the aggregate by its name and tests about ten properties for each row and aggregate. `compileAggExprs` can classify the call; `count`, `sum` and `avg`
   of integers and numerics without DISTINCT, ORDER BY or a user's function then go straight to a short function, and everything else to `applyAgg` as now. A value of another scale is handled there, not by a second evaluation.
2. *Compiled grouping expressions* (`evalFastExpr` instead of `evalExprSlot`).
3. *A binary key and an own table.* Now a key is text: integers are formatted as decimals, and a Go map hashes it. Instead: a tag and 8 bytes for a number without trailing zeros, length and bytes for text, one
   open-addressing table with the hash in the entry. Two keys must be equal exactly if `appendGroupKey` gives equal text; a randomized test compares the two. Partial aggregates that publish their groups by key, and spill files, keep the text at the border.
4. *States used in place and close together.* `hashAgg` copies 144 bytes per aggregate out and in for each row, and reaches them through table, group and slice: three cache misses with many groups.
   The entry gets a pointer to the states, and the fields that `count`, `sum` and `avg` need come first.

**(b) K3: scan, filter, groups and transitions in one kernel (second, built).** It is K2 with one more step before the transitions, `EEOP_GROUP_LOOKUP`, which finds the group of the row and with it the states to advance.

- *The table* is in the state block (`internal/jit/group.go`): open addressing with linear probing, an index of 65,536 entries of 32 bits (number of the key, 16 bits of the hash), room for 32,768 keys, 2 MB for strings of more than 8 bytes,
  and for each group an array of `AggState`. Together 1 to 10 MB, of which only the touched pages exist (`calloc`). The size is part of the program, so that tests can use small tables.
- *A key is the raw value of the columns*: an integer, a mantissa with its scale, the bytes of a string. Keys that are equal for the kernel are equal for Go; the reverse need not hold: 1.0 and 1.00, or a `bpchar` with and without trailing
  blanks, are two keys of one group. So the kernel needs no common key format with Go, and an expression that it cannot compile (`substr`, `extract`) is replaced by the columns that the expression reads, unless it is volatile.
- *Go founds the groups.* A row with an unknown key is an ordinary `redo` row: the kernel stops there, and the aggregate evaluates the row, finds or founds its group and advances it as without a kernel. When it knows the group, `aggJit.enter` tells the
  kernel its number, while the page is still pinned. So the first value of a key, the order of the groups, the passthrough columns, the count of the memory and errors are Go's. An earlier form of this section, with a list of the founding rows of a page that
  Go would evaluate after the call, would have needed a second way to found groups.
- *Order.* `enter` is called for every row that Go gets, before its group is advanced, and merges the kernel's states of this group first. At the end of the scan, or when the kernel is replaced or given up, all states are merged.
- *No flush.* A key that Go has not told the kernel, because the table is full or because the row went to a file (`hash_agg_enter_spill_mode`), stays unknown, and its rows are `redo` rows. These count for the rule of K2 (more than a quarter of the
  rows, and at least 1000), which ends the use of the kernel; the rows that got to know a key do not. Go's groups in memory never miss a row, and rows of groups in files never reach the kernel.
- Used for Partial and Simple mode with strategy hashed over a sequential scan with one grouping set. Final, sorted and several sets keep the ordinary path.

NULLs form one key. Strings of 1 to 7 bytes in the first 8 bytes of a page would be `redo`; there are none, as the page header is there.

**(c) A kernel for batches of rows from Go (`KernelAggBatch`, `internal/executor/agg_batch_jit.go`).** For aggregates over joins, index and bitmap scans, appends, subqueries, and over a sequential scan whose filter or keys have no kernel.

- *The rows.* Go reads a row from the child and finds or founds its group, as without a kernel. Then it copies the columns that the aggregates read into a block of 1024 rows as that of K4 (`RowBlock`), with the number of the group next to it.
  The kernel computes arguments and transitions for the whole block; it has no filter, no keys and no table, only the states of up to 32,768 groups. Any key and any child will do, so the program depends only on the aggregates.
- *The values.* The type of a column does not fix the kind of a `Datum` above a scan (§3). A block takes a value only if a scan would have the same one for the type: a numeric that is held as an integer, one beyond int64, or a date that is
  tagged as a timestamp stays with Go, together with its row. So every value in the block can be turned back into the `Datum` that it was, and the results are of the kinds that Go gives.
- *Order.* As in (b), the kernel's states of a group are merged into Go's before Go advances the group. A row at which the kernel stops is made again from the block and advanced by Go. A row that the block does not take has the block done first.
- *Errors.* A row is aggregated later than it is read. When reading, grouping, founding or saving a row fails, the rows in the block are aggregated first, and an error of one of them is the one that is raised (`aggregateOp.failed`).
- *Cost control.* The kernel is compiled after 16,384 rows of the operator, counted over its runs until it is closed. It is given up for the rest of a run by the rule of K2 (at least 1000 rows, and more than a quarter, left to Go), if the
  states are full, and if after 16,384 rows there are more than three groups for four rows, as a merge costs more than the transitions of one row.
- *Files.* Rows of groups in files (`hashAgg`) are read back and aggregated by the same loop, so they reach the kernel, too. At the end of each pass all states are merged.
- Used for Partial and Simple mode with strategy hashed and one grouping set, or without GROUP BY. Not for sorted input, where the loop reads only up to the end of a group.

### 5.4 K4: join filter over a materialised inner side

For a plain nested loop whose inner side is a `materializeOp` (`nlJoinStream.pairMatches`; 77 % of TPC-DS Q74).

- `materializeOp` reads its child lazily, and semi, anti and unique joins stop early. Reading ahead could raise errors, or run volatile functions, that would never have run. So the first pass over
  the inner side stays in Go, and each row is copied into the column blocks as it is cached. The kernel sees only rows that are cached already.
- Blocks of 1024 rows in C memory hold the columns that the leading conjuncts read: numbers, or strings as offset and length into a byte block. Every value is checked when it is copied; one of an
  unexpected kind marks the row `redo`. The memory counts against `work_mem`. K4 is not used if the store has spilled or is re-executed at rescan.
- One call takes the values of an outer row and a block, and returns the ordinals of the pairs that pass or are `redo`, in ascending order. Go evaluates the remaining conjuncts.
- Semi, anti and unique joins stop at the first true pair; the count of rows removed by the join filter includes only the pairs before it. RIGHT and FULL joins mark the inner row. LEFT joins fill after the last block.
  `finishOuterRow` runs before a match is emitted. Not used if `probeQual` is set, whose counts are kept apart. Cancel is polled for each block.

A plain Go loop over the same blocks may gain a large part of this. It is measured first, and is the baseline for the native version.

### 5.5 K5: bitmap heap scan

Not built. It would be K1 on the pages of `operators_bitmap.go`, which uses the same `preparePage`; pages that need a recheck would keep the present path. The bitmap scans of TPC-H and TPC-DS give it nothing to do: none has a filter
or removes a row on recheck, and they return 1 or 2 rows per page, so there would be a native call for each. Deforming is 7 % of the CPU time of the query where they matter most (Q53, 67 ms). The numbers are in TODO-JIT.md, P9.

### 5.6 Not planned

Projection above other operators, hash join keys and probes, index scans, sort comparison: one row per call, so the call costs more than it
saves. PG compiles these. They need a batch interface between operators first; recorded in the ledger.

## 6. Instrumentation of fused nodes

K2 and K3 absorb a scan (and a Project), and so bypass `instrumentedOp`, which takes times and buffers as differences around `Open` and `Next` of the scan. The fused loop calls `startUsage` and
`stopUsage` of the scan's node around each page, and adds loops, rows passed and rows removed by the filter itself. The time of the native call is counted for the scan node, as it includes reading the tuples.

## 7. Exactness

| Topic | Rule |
|---|---|
| integer overflow | `llvm.s{add,sub,mul}.with.overflow` at the declared width; overflow gives `redo`, and Go raises `integer out of range` (without a position, as now) |
| numeric `+ -` | align to the larger scale, as `numericAdd`; overflow of i64 gives `redo` |
| numeric `*` | scale is the sum of the scales, as `numericMul`; overflow gives `redo` |
| numeric compare | align with overflow check, otherwise `redo` |
| NULL | strict steps skip; `QUAL` treats NULL as false; AND and OR as in PG |
| short cut | a conjunct after a false one is not evaluated, and so gives no `redo` |
| division | not supported |
| bpchar | trailing blanks are ignored in comparison and grouping, per operand: a text column on the other side is not trimmed (`exprnode.go:889`) |

The oracle is the Go path; PG is the oracle of both.
