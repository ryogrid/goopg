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

### 5.3 K3: the same with GROUP BY

The kernel has its own open-addressing table in the C block: a key of up to 64 bytes with a null bit per column (integers, times, decimals, short strings), a hash,
and a group number. The transition states are arrays indexed by the group number. The kernel stops before a row if the table is full (4096 groups) or the key does not fit.

Go then **flushes**: it merges all native groups into its own groups. There are two implementations of the receiving side behind one interface:

| Mode | Receiver |
|---|---|
| Partial (default plans; Q1) | the generic loop of `aggregateOp.Open` with its maps; it never spills |
| Simple, one grouping set | `hashAgg` (`hashesOneSet`) |

Final, sorted and grouping sets keep the ordinary path.

`hashAgg` spills *input rows* of new groups when memory is full; a flushed group has no row any more. So a flush always founds its groups, and may exceed the limit by one table. Before each
call `h.full()` is checked, and once it is true the node leaves the kernel for good. The flush also maintains `h.used`, `h.rows`, `h.founded` and `intKeys`. The node also leaves the kernel
if it flushes more than once per 16 pages.

Equality of keys is SQL equality: decimals are compared without trailing zeros, bpchar without trailing blanks. The first value seen of a
group is what is returned, as in Go; so the table keeps the first key as it was. NULLs form one group.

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
