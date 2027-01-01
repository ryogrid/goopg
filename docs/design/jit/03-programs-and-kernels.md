# 03 Programs and kernels

## 1. Terms

- **Program**: the provider-independent description of the work for one row: input columns, constants, a list of steps,
  results. The counterpart of `ExprState`. Built by the executor, interpreted by `interp.go`, translated by the provider.
- **Kernel**: a program plus the kind of loop around it, compiled to one native entry point. The kinds are `KernelScan` (K1), `KernelAgg` (K2, with keys K3), `KernelJoin` (K4) and `KernelAggBatch` (§5.3 (c)).
- **Batch**: what one call processes: the visible tuples of a page, or a block of 1024 rows that Go has copied (`RowBlock`).
- **Verdict** of a row: `reject`, `pass`, `redo`. `redo` has the meaning of `pageUnknown` in `scan_page_qual.go`: Go decides.

## 2. Values in a program

| Class | Native form | SQL types |
|---|---|---|
| bool | i1 | boolean |
| int | i64, with the declared width 2, 4 or 8 for overflow checks | int2, int4, int8, oid |
| time | i64, microseconds as goopg's `Datum` holds them, with a kind | date, timestamp, timestamptz |
| dec | i64 mantissa and i32 scale | numeric that fits goopg's int64 lane |
| str | pointer and length, borrowed from the page, the block or the constants | text, varchar, bpchar, "char", name |

Each value has a null flag. All else, among it a numeric that does not fit or has more than 5 base-10000 digits, infinite and NaN values, a "char" that is not ASCII, TOAST pointers and compressed
varlenas, gives `redo`. A column of another type has no value: it is stepped over, or tested for NULL. Among these are float4 and float8, as goopg has no float64 `Datum` and no benchmark query depends on them (ledger, JIT-P2-programs), and
columns whose values are kept in their stored form, except as keys of groups, where only the bytes matter.

A date is stored as days and held as microseconds; the conversion with its range check is that of the decoder in `codec.go`.

## 3. Steps

### 3.1 Supported steps

`internal/jit/program.go`; the names are those of `execExpr.h` with the prefix `EEOP_`.

| Step | Use |
|---|---|
| `SCAN_FETCHSOME` | locate the columns before n; a program can have several, each before the first step that needs its columns |
| `SCAN_VAR`, `INNER_VAR`, `OUTER_VAR` | a column of the tuple, of a row in a block, of the outer row. The last is a constant that is written again for each outer row |
| `CONST` | constant |
| `PARAM_EXEC`, `PARAM_EXTERN` | parameter, or column of an outer query: a constant that is written into the state block again at each rescan. A value of an unexpected class switches the kernel off for that scan |
| `ASSIGN_TMP` | copy a register, for CASE and COALESCE |
| `FUNCEXPR_STRICT_1`, `_2` with a function code | `+ - *` and unary minus of integers and numerics; comparison; casts from integer to numeric and between integers. Emitted in line |
| `BOOL_AND_STEP*`, `BOOL_OR_STEP*`, `BOOL_NOT_STEP` | three-valued logic with PG's short cut |
| `QUAL` | implicit AND; NULL and false leave the program |
| `JUMP`, `JUMP_IF_NULL`, `JUMP_IF_NOT_NULL`, `JUMP_IF_NOT_TRUE` | CASE, COALESCE, FILTER; only forward |
| `NULLTEST_*`, `BOOLTEST_*` | |
| `SCALARARRAYOP` over constants | `IN` and `NOT IN` lists of integers, dates, numerics and strings; more than 8 elements: sorted, binary search |
| `GROUP_LOOKUP`, `AGG_PLAIN_TRANS` | aggregates, §5.2 and §5.3 |
| `DONE_RETURN` | the row passes |

Not supported: division, functions, other casts, LIKE, sublinks, arrays, rows, JSON, collation-aware ordering, IS DISTINCT FROM (ledger, JIT-P2-programs, JIT-P3-division, JIT-P3-initplan-values, JIT-P7-refused-casts). A
string comparison for order is supported under the C collation only; equality under every deterministic collation. A `to_date` of literals, also with an interval added, is stable and has one value in a statement: it is a `PARAM_EXEC`.

### 3.2 Where programs come from

`internal/executor/jit_compile.go`: from the compiled slab (`ExprNode`), the plan's expression and the types of the input columns, walked together. The slab
alone is not enough: a `ColumnRef` node has only an index, `BinaryOp` only an overflow code, and `IN` is an adapter around the plan's expression. The slab gives the resolved
coercions, and has the constants folded; where the nodes that Go evaluates are not folded (join filters, arguments of aggregates), the builder makes its own.

The builder accepts a node only if operand classes are known *statically* from the column types, and refuses everything that it does not name. int and dec meet in CASE and COALESCE (`ELSE 0`): the int becomes a dec of scale 0. Where Go
can have an integer although the type is numeric (`asInt`), the builder refuses what would give another result for the two, as the sum.

Above a scan the kind is not fixed even by the type: a numeric sum may be held as an integer, special values as strings. So each value is checked when it is copied into a block (§5.3, §5.4).

`NewKernelProgram` checks what a provider relies on: the limits, the classes of all operands, that jumps go forward, that no jump leads over a `SCAN_FETCHSOME`, and that each register is set on every way to a step that reads it.

### 3.3 Splitting a qual

If some conjunct is not supported, only the **leading** supported conjuncts go into the program, and Go evaluates the rest for the rows that
pass. A conjunct after an unsupported one is never moved forward, since it could raise an error, or hide one.
This covers nearly all scans of the benchmarks. Of the quals of sequential scans, TPC-H has 24 that are compiled whole, 2 in part and 8 not at all; TPC-DS 216, 3 and 6. The kernels leave no tuple to Go there.
For an aggregate (§5.2, §5.3) the qual, all arguments and all keys have to be supported; otherwise the scan has the kernel of K1, and the aggregate that for batches.

### 3.4 Limits and optimization level

A program above a limit is not compiled, or a conjunct that would pass it is left to Go:

| Limit | |
|---|---|
| steps | 512 |
| columns up to the last one read | 200 |
| output columns | 64 |
| elements of all IN lists | 4096 |
| aggregates | 64 |
| grouping columns, groups | 16, 32,768 |

They are there because compile time grows with the length of the code (04 §6 has the times), and was up to 0.8 s for 400 columns with all passes.

`PGJIT_OPT3` has an effect only on a join filter with at most 16 columns (`MaxOptimized`): it costs 0.1 s for 16 and 0.6 s for 64 columns, and the code for many columns is not faster. A scan never gets it, as its loop became at most 5 % faster in three times
the compile time. All others run `early-cse` alone (04 §2).

## 4. Kernel ABI

### 4.1 Entry point

```c
int32_t kernel(const uint8_t *input, const uint8_t *rows, struct KernelState *st);
```

- `input`: the 8 kB page, or the bytes of the strings of a block. Go memory without pointers, valid for the call.
- `rows`: `[]visibleTuple`, 12 bytes each, or the columns of a block (`[]BlockColumn`); pointer-free. Its layout is asserted at compile time on the Go side.
- `st`: allocated in C memory once per operator instance (per worker), never shared.

The call goes through goopg's own trampoline with `#cgo noescape` and `#cgo nocallback`. `st` and the function are passed as `uintptr`, the two Go
buffers as `unsafe.Pointer`. No Go pointer is stored in C memory.

### 4.2 The state block

`internal/jit/kernel.go`. A block belongs to one operator instance, so each worker has its own. It has no pointers: where its parts are are offsets from its start, which `KernelProgram.Layout` computes for the provider, the interpreter and the
executor alike. The provider has them as constants in the code. All parts begin at a multiple of 8:

| Part | Content |
|---|---|
| `StateHeader` | `First`, `Count`, the rows to judge; `NSel`, the entries of the selection vector, or of an aggregate the rows that passed; `Stop`, what the kernel returned |
| constants | 16 bytes each: value, scale or length, null flag. Of a string or a list the offset of its data |
| selection vector (K1, K4) | u16 for each row that passes or is `redo`: its index, with bit 15 for `redo` |
| output columns (K1) | for each: `Val` i64[n], an integer, microseconds, mantissa or the page offset of a string; `Aux` i32[n], scale or length; `Null` u8[n] |
| table of groups (K3) | §5.3 |
| states of the aggregates | `AggState`, 24 bytes: number of values, value, scale; for each group |
| data | the elements of lists and the bytes of strings |

n is `MaxHeapTuplesPerPage` (291); for a block of rows 1024. A damaged page can list more visible tuples than that (`PageLinePointerCount` follows `pd_lower` without a limit, and tuples can overlap); such a
page takes the Go path. `State.Run` checks `0 <= First <= Count <= n` before the call, and what the kernel returns behind it.

An output column takes 13 bytes per row, 3.8 kB per scan and worker. The block is allocated when the kernel is there and freed when the operator closes, so that an Append over many partitions holds only one. Constants are in the block and not
in the code, so that the same code serves other literals (cache, 04 §6). A rescan with other parameters writes them again; only if a string or list does not fit any more is there a new block.

### 4.3 Deforming

`SCAN_FETCHSOME` emits what `slot_compile_deform` does (04 §3), always with the null bitmap of the tuple: **NOT NULL constraints are not used**. PG leaves out tests for such columns. Here a tuple that breaks a constraint, on a
damaged page or after a defect elsewhere, would then be read wrongly; the time is saved in another way, by code of its own for tuples without a null bitmap (04 §3).

With `jit_tuple_deforming` off, the code does not specialise on the tuple descriptor: alignment and null bits are tested for each attribute as `decodeRowRangeInfo` does.

## 5. Kernels

### 5.1 K1: scan filter and extraction

`internal/executor/scan_jit.go`. In `seqScanOp`, after `preparePage`, one call per page. Input: the leading conjuncts of the qual and the read set (`readCols`, `deformBound`). Output: `sel` and
the read columns of the passing rows. `Next` then walks `sel`:

- a passing row: build the `Datum`s of the read set from the columns (numbers directly, strings copied into the page's arena), leave the others NULL;
  evaluate the rest of the qual, if any;
- a `redo` row: the ordinary path, unchanged.

A scan without a kernel yet, or a page for which it cannot be used, takes the ordinary path for all rows. So the kernel can come, or be replaced, at any page.

**When it is compiled.** `Open` makes the program, and the first page asks for the kernel (02 §3 says when the compiler starts). Not earlier: a scan that never reads a page needs no code, and 40 partitions of which one is read would have 40
kernels. Until the first page a hash join above a scan without a qual can also still ask it to defer columns (`probe_defer.go`); such a scan has no kernel, as only the columns of the keys are read then (ledger,
JIT-P4-kernel-or-deferred-columns).

**A scan without a qual** has a kernel that only extracts. The same is so if the first conjunct is not supported, as `LIKE`. For 2 million rows that took 1.10 of the time without a kernel if 1 % of the rows pass, and 0.71 if all do (ledger,
JIT-P4-uncompiled-first-condition).

**A kernel that only filters.** If a column that the scan reads cannot be extracted, as a `float8`, the kernel has no output columns, and Go judges the passing rows once more. That took 0.84 of the time if 1 % of the rows pass, and 1.03 to 1.06 if half
or all do.

It is not used if the scan has a sampler, GiST/GIN predicate locks, returns the ctid or a system column (UPDATE, DELETE, FOR UPDATE; ledger, JIT-P4-ctid), or reads a catalog whose ACLs are rewritten.

What `Next` does for each row stays exact:

- `statReturned` and `filterRemoved` count as the scan advances, not per page: the rejected rows are the gaps between consecutive entries of `sel`, and the rest at the end of the page.
- For each returned row `curSlot` and the ctid fields of the slot are set, since `currentTID` feeds row locks and joins; the row is cloned unless `borrowRows`.
- A rescan loads the parameters again.

The rows of a page are judged before the first one is returned. This is not visible: native code raises nothing, evaluates only immutable
operators, and `redo` rows are evaluated in order when their turn comes, or never if a LIMIT stops earlier.

### 5.2 K2: scan, filter and plain aggregate

`internal/executor/agg_jit.go`. An aggregate without GROUP BY directly above a sequential scan, in Simple or Partial mode. The program ends in transition steps, and no `Datum` is built. The aggregate offers itself to the scan when the operators are
built (`offerJit`), and its loop does not change: the scan does not return the rows that the kernel has taken. It returns those that the kernel leaves to Go, and all rows of pages without the kernel.

| Aggregate | State in the kernel |
|---|---|
| `count(*)`, `count(x)` | count; for `count(x)` the value is not read, so its type does not matter |
| `sum`, `avg` of integers and numerics | count, sum, and the scale of a numeric |
| `min`, `max` of integers, dates, timestamps, numerics | count, value, scale |

- `FILTER` is a jump in the program. DISTINCT, ORDER BY, the variance family, money, interval, float, strings in min and max, user-defined aggregates: no kernel for the whole node (ledger, JIT-P7-refused-aggregates).
- **Sum of numerics:** the columns of the TPC-H corpus have no declared scale, so it varies from row to row. As in Go, the state starts with the first value's scale; a larger scale of an input
  rescales the sum, a smaller one the input.
- **min, max:** on a tie the later value replaces the state, as numerics that are equal can differ in the scale.

**Two phases per row.** All filters, arguments and new states of a row are computed first, in registers, and stored only if none of them asks for `redo`. Otherwise a `redo` in
the last aggregate would count the row twice in the others.

At a `redo` row, which includes every overflow, the kernel stops before that row and returns its index. The scan returns the row, and before the aggregate advances its state in Go it merges that of the kernel into it and clears it. So the
values arrive in their order. The merge is that of parallel aggregation (`combineAggRuntime`).

**Giving up.** A row that is left to Go costs 0.2 to 0.35 µs more than without a kernel, another one 0.1 to 0.6 µs less. If there are at least 1000 of the first kind, and more than one in four, the scan does without the kernel from then on.

### 5.3 Grouped aggregates

Measured before anything was built (numbers in `TODO-JIT.md`, "P8 analysis"): for the same nodes with the same rows goopg needed 2 to 4 times the time of PG 18.3 in the aggregate (Q1 of TPC-H 1.4 times, Q18 less than PG), and PG's own JIT
saves only about 10 % of its time there. So most of the difference was not interpretation of expressions, except in Q1. Hence three parts: better grouping in Go, a kernel for few groups above a scan, and a kernel for batches of rows from Go.

**(a) Grouping in Go, in every build** (`agg_transition.go`, `group_table.go`, `agg_hash.go`), in `hashAgg` and in the generic loop of `aggregateOp`, which also runs Partial aggregates:

1. *Transitions are chosen once* (`transitionOf`, as `ExecBuildAggTrans` does it): `count`, `sum`, `avg`, `min`, `max` and the variance family of int2 and int4, without DISTINCT, ORDER BY or FILTER, have short functions; everything else, and
   values such as an interval or NaN, goes to `applyAgg`.
2. *Grouping expressions are compiled* (`evalFastExpr`).
3. *Keys are binary, in a table of its own* (`groupTable`), as simplehash.h's: linear probing in an array of a power of two that is at most two thirds full. If the only key is an integer, the entry has it; otherwise it has the hash of the
   binary key, which is in the group. In a binary key each column has a tag, and a length that follows from it: an integer 8 bytes, a numeric scale and mantissa without trailing zeros, a string length and bytes, a timetz the zone too. Two keys are equal
   exactly if the text keys of `appendGroupKey` are; `TestBinaryGroupKeyEqualAsText` compares the two. DISTINCT inside of an aggregate, and Partial aggregates that hand their groups to a Finalize node by key, keep the text (ledger,
   JIT-P8-text-keys-left).
4. *The slot of an integer* (`intKeySlot`) puts 8 successive integers side by side, as neighbours often come together, and mixes the rest twice. One multiplication by a constant (Fibonacci hashing) puts the multiples of some numbers side by side: with
   keys such as `k * 43000000` there were chains of hundreds of entries, and the aggregate took four times as long. The probe index of hash joins (`int_probe_index.go`) had the same defect and uses the same function.
5. *States are used in place and close together*: a group of plain aggregates has an array of `plainAggState`, with only the fields that these need, a fifth of the size of `aggRuntime`; the entry of the table points to it. A transition that
   needs all of the state copies it out and in.

**(b) K3: scan, filter, groups and transitions in one kernel** (`agg_jit.go`). It is K2 with one more step before the transitions, `EEOP_GROUP_LOOKUP`, which finds the group of the row and with it the states to advance.

- *The table* is in the state block (`internal/jit/group.go`): open addressing with linear probing, an index of 65,536 entries of 32 bits (number of the key, 16 bits of the hash), room for 32,768 keys, 2 MB for strings of more than 8 bytes,
  and for each group an array of `AggState`. Together 1 to 10 MB, of which only the touched pages exist (`calloc`). The size is part of the program, so that tests can use small tables.
- *A key is the raw value of the columns*: an integer, a mantissa with its scale, the bytes of a string. Keys that are equal for the kernel are equal for Go; the reverse need not hold: 1.0 and 1.00, or a `bpchar` with and without trailing
  blanks, are two keys of one group. So the kernel needs no common key format with Go, and an expression that it cannot compile (`substr`, `extract`) is replaced by the columns that the expression reads, unless it is volatile
  or calls a user's function (ledger, JIT-P8-refused-keys).
- *Go founds the groups.* A row with an unknown key is an ordinary `redo` row: the kernel stops there, and the aggregate evaluates the row, finds or founds its group and advances it as without a kernel. When it knows the group, `aggJit.enter` tells the
  kernel its number, while the page is still pinned. So the first value of a key, the order of the groups, the passthrough columns, the count of the memory and errors are Go's.
- *Order.* `enter` is called for every row that Go gets, before its group is advanced, and merges the kernel's states of this group first. At the end of the scan, or when the kernel is replaced or given up, all states are merged.
- *No flush.* A key that Go has not told the kernel, because the table is full or because the row went to a file (`hash_agg_enter_spill_mode`), stays unknown, and its rows are `redo` rows. These count for the rule of K2 (more than a quarter of the
  rows, and at least 1000), which ends the use of the kernel; the rows that got to know a key do not. Go's groups in memory never miss a row, and rows of groups in files never reach the kernel.
- Used for Partial and Simple mode with strategy hashed and one grouping set, directly over a sequential scan. Final, sorted and several sets keep the ordinary path (ledger, JIT-P7-aggregate-shapes).

NULLs form one key. Strings of 1 to 7 bytes in the first 8 bytes of a page would be `redo`; there are none, as the page header is there.

**(c) A kernel for batches of rows from Go (`KernelAggBatch`, `internal/executor/agg_batch_jit.go`).** For aggregates over joins, index and bitmap scans, appends, subqueries, and over a sequential scan whose filter or keys have no kernel.

- *The rows.* Go reads a row from the child and finds or founds its group, as without a kernel. Then it copies the columns that the aggregates read into a block of 1024 rows as that of K4 (`RowBlock`), with the number of the group next to it.
  The kernel computes arguments and transitions for the whole block; it has no filter, no keys and no table, only the states of up to 32,768 groups. Any key and any child will do, so the program depends only on the aggregates.
- *The values.* The type of a column does not fix the kind of a `Datum` above a scan (§3). A block takes a value only if a scan would have the same one for the type: a numeric that is held as an integer, one beyond int64, or a date that is
  tagged as a timestamp stays with Go, together with its row. So every value in the block can be turned back into the `Datum` that it was, and the results are of the kinds that Go gives.
- *Order.* As in (b), the kernel's states of a group are merged into Go's before Go advances the group. A row at which the kernel stops is made again from the block and advanced by Go. A row that the block does not take has the block done first.
- *Errors.* A row is aggregated later than it is read. When reading, grouping, founding or saving a row fails, the rows in the block are aggregated first, and an error of one of them is the one that is raised (`aggregateOp.failed`).
- *Cost control.* The kernel is compiled after 16,384 rows of the operator, counted over all its runs. It is given up for the rest of a run by the rule of K2 (at least 1000 rows, and more than a quarter, left to Go), if the
  states are full, and if after 16,384 rows there are more than three groups for four rows, as a merge costs more than the transitions of one row.
- *Files.* Rows of groups in files (`hashAgg`) are read back and aggregated by the same loop, so they reach the kernel, too. At the end of each pass all states are merged.
- Used for Partial and Simple mode with strategy hashed and one grouping set, or without GROUP BY. Not for sorted input, where the loop reads only up to the end of a group (ledger, JIT-P8-batch-limits).

### 5.4 K4: join filter over a materialised inner side

For a plain nested loop whose inner side is a `materializeOp`; it was 77 % of the time of TPC-DS Q74. Two parts, of which a join uses at most one:

**The hash filter, in Go and in every build** (`join_nl_filter.go`). If a conjunct is the equality of an outer and an inner column, and nothing before it can raise an error, the join keeps for each cached inner row a key of 64 bits (a number, or the hash of
a string) and one byte of its hash as a tag. For an outer row `bytes.IndexByte` finds the next tag that is equal; the rows between are those for which the filter is false or NULL. A row that is found is judged as without the filter. It is given up if more
than half of the rows that it looks at are found, if the side has gone to disk, or if both do not fit `work_mem`. This is about 10 times faster than a native kernel over blocks, as it does not touch most rows, so it has precedence, and Q74 has
its gain without the JIT.

**The kernel, for the other filters** (`jit_join.go`, `join_nl_jit.go`):

- `materializeOp` reads its child lazily, and semi, anti and unique joins stop early. Reading ahead could raise errors, or run volatile functions, that would never have run. So the first pass over
  the inner side stays in Go. The kernel sees only rows that are cached already.
- Blocks of 1024 rows hold the columns that the leading conjuncts read: numbers, or strings as offset and length into the bytes of the block. Every value is checked when it is copied; one of an
  unexpected kind is marked, and a step that reads it gives `redo`. The memory counts against `work_mem`. No kernel if the store has spilled (ledger, JIT-P6-join-spilled).
- One call takes the values of an outer row, which are constants of the program, and a block, and returns the ordinals of the pairs that pass or are `redo`, in ascending order. Go evaluates the remaining conjuncts, and the whole filter for a `redo`.
- It is compiled after 65,536 pairs of the join, counted over its rescans, for which Go takes about as long as the compiler. This is the only kind of kernel that `PGJIT_OPT3` makes better (§3.4).
- Semi, anti and unique joins stop at the first true pair, so they have only 16 rows judged at first, then four times as many each time. The count of rows removed by the join filter includes only the pairs before a match.
  RIGHT and FULL joins mark the inner row, LEFT joins fill after the last block. Not used if `probeQual` is set, whose counts are kept apart.

### 5.5 K5: bitmap heap scan

Not built (ledger, JIT-P9-bitmap-scan). It would be K1 on the pages of `operators_bitmap.go`, which uses the same `preparePage`; pages that need a recheck would keep the present path. The bitmap scans of TPC-H and TPC-DS give it nothing to do: none has a filter
or removes a row on recheck, and they return 1 or 2 rows per page, so there would be a native call for each. Deforming is 7 % of the CPU time of the query where they matter most (Q53, 67 ms). The numbers are in TODO-JIT.md, P9.

### 5.6 Not planned

Projection above other operators, hash join keys and probes, index scans, sort comparison: one row per call, so the call costs more than it
saves. PG compiles these. They need a batch interface between operators first (ledger, JIT-P2-operators).

## 6. EXPLAIN ANALYZE of nodes that a kernel joins

K2 and K3 run inside of the scan's `Next`, so their time and buffers are those of the scan. The rows that the kernel has aggregated never leave the scan; they are added to its counters (`instrumentedOp.skipped`), and those that the filter rejects to
`Rows Removed by Filter`. Rows, loops and buffers are those without JIT; the startup time of the scan is not, as its first row can be aggregated (ledger, JIT-P7-startup-time). K4 counts the inner rows that it passes over in the same way.

## 7. Exactness

| Topic | Rule |
|---|---|
| integer overflow | `llvm.s{add,sub,mul}.with.overflow` at the declared width; overflow gives `redo`, and Go raises `integer out of range` (without a position, as now) |
| numeric `+ -` | align to the larger scale, as `numericAdd`; overflow of i64 gives `redo` |
| numeric `*` | scale is the sum of the scales, as `numericMul`; overflow gives `redo` |
| numeric compare | align with overflow check, otherwise `redo` |
| NULL | strict steps skip; `QUAL` treats NULL as false; AND and OR as in PG |
| short cut | a conjunct after a false one is not evaluated, and so gives no `redo` |
| casts | integer to numeric: scale 0; to a smaller integer: `redo` if it does not fit |
| division | not supported |
| bpchar | trailing blanks are ignored in comparison and grouping, per operand: a text column on the other side is not trimmed |
| strings | compare as strings if their declared types are character types, whatever they look like; the ordinary path does the same |

The oracle is the Go path; PG is the oracle of both.
