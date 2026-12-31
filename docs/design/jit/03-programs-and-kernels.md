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
| `FUNCEXPR_STRICT` with an operator code | arithmetic `+ - *`, unary minus; comparison; the operator is emitted in line |
| `BOOL_AND_STEP_*`, `BOOL_OR_STEP_*`, `BOOL_NOT_STEP` | three-valued logic with PG's short cut |
| `QUAL` | implicit AND; NULL and false leave the program |
| `JUMP`, `JUMP_IF_NULL`, `JUMP_IF_NOT_NULL`, `JUMP_IF_NOT_TRUE` | CASE, COALESCE |
| `NULLTEST_ISNULL`, `NULLTEST_ISNOTNULL`, `BOOLTEST_*` | |
| `SCALARARRAYOP` over constants | `IN` lists of integers and strings; more than 8 elements: sorted, binary search |
| `AGG_STRICT_INPUT_CHECK_*`, `AGG_PLAIN_TRANS_*` | aggregate transitions, §5 |
| `HASHDATUM_*` | group keys, §5.3 |

Not supported: functions, casts except those the slab treats as a relabel, LIKE, sublinks, arrays, rows, JSON, collation-aware ordering. A
string comparison for order is supported under the C collation only; equality under every deterministic collation.

### 3.2 Where programs come from

From the compiled slab (`ExprNode`, `buildQual`, `buildExprCtx`), not from the plan's expressions: the slab has constants
folded and coercions resolved, so both evaluators start from the same decisions. The builder accepts a node only if operand classes
are known *statically* from the column types. `evalFastExpr` chooses by the kind of the value; where a static type allows two kinds, native
code handles the common one and gives `redo` for the others.

### 3.3 Splitting a qual

If some conjunct is not supported, only the **leading** supported conjuncts go into the program, and Go evaluates the rest for the rows that
pass. A conjunct after an unsupported one is never moved forward, since it could raise an error, or hide one.

### 3.4 Limits

At most 512 steps, 64 IN elements inline and 4096 in the constants, 1600 columns to walk. A program above a limit is not compiled.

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

n is `MaxHeapTuplesPerPage` (291). Constants are in the block and not in the code, so that the same code serves other literals (cache, 04 §6).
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
locks, an ACL column hook, a requested ctid or system column, or deferred probe columns are armed; these keep the present path. Later slices may lift some.

The rows of a page are judged before the first one is returned. This is not visible: native code raises nothing, evaluates only immutable
operators, and `redo` rows are evaluated in order when their turn comes, or never if a LIMIT stops earlier.

### 5.2 K2: scan, filter and plain aggregate

An aggregate without GROUP BY directly above a sequential scan, perhaps through a Project, where `aggregateBorrowsScanRows` holds. The
program ends in transition steps, and no `Datum` is built.

| Aggregate | Native state |
|---|---|
| `count(*)`, `count(x)` | i64 |
| `sum`, `avg` of integers | i64 sum, i64 count |
| `sum`, `avg` of numeric | i64 mantissa at a fixed scale, i64 count |
| `min`, `max` of int, time, dec | value, has-value |

Everything else keeps the ordinary path for the whole aggregate node.

At a `redo` row, or when a sum would overflow the int64 lane, the kernel stops **before** that row and returns its index. Go merges the
native state into `aggRuntime`, runs the row through scan and `applyAgg`, clears the native state and continues behind it. The rows are
thus processed in order. The merge uses the same addition as the combine step of parallel aggregation, and the display scale of a numeric result is the
maximum of the input scales, as `numericAdd` has it.

### 5.3 K3: the same with GROUP BY

The kernel has its own open-addressing table in the C block: a key of up to 64 bytes (integers, times, normalised decimals, short strings), a hash,
and a group number. The transition states are arrays indexed by the group number. The kernel stops at a full table (4096 groups) or at a key that
does not fit. Go then merges all groups into `hashAgg` through its ordinary lookup, and either continues with an empty table or, if merging happens
too often (more than one flush per 16 pages), leaves the kernel for the rest of the node. `work_mem` accounting and spilling stay in `hashAgg`.

Equality of keys is SQL equality: decimals are compared without trailing zeros, bpchar without trailing blanks. The first value seen of a
group is what is returned, as in Go; so the table keeps the page data of the first key as it is.

### 5.4 K4: join filter over a materialised inner side

For a plain nested loop with a stored inner side (`nlJoinStream.pairMatches`; 77 % of TPC-DS Q74). At build time the inner columns that the leading
conjuncts read are copied into column blocks of 1024 rows in C memory (numbers; strings as offset and length into a byte block). One call takes the values of an
outer row and a block, and returns the matching inner rows. Go evaluates the remaining conjuncts. The memory counts against `work_mem` like
the tuplestore. K4 needs no deform function.

### 5.5 K5: bitmap heap scan

As K1, on the pages of `operators_bitmap.go`, which uses the same `preparePage`. Pages that need a recheck keep the present path.

### 5.6 Not planned

Projection above other operators, hash join keys and probes, index scans, sort comparison: one row per call, so the call costs more than it
saves. PG compiles these. They need a batch interface between operators first; recorded in the ledger.

## 6. Instrumentation of fused nodes

K2 and K3 absorb a scan (and a Project). Under EXPLAIN ANALYZE they add to the scan's node: loops, rows passed, rows removed by the
filter, and its buffer counts, which come from Go as before. The time of the native call is counted for the scan node, as it includes reading the tuples.

## 7. Exactness

| Topic | Rule |
|---|---|
| integer overflow | `llvm.s{add,sub,mul}.with.overflow` at the declared width; overflow gives `redo`, and Go raises `integer out of range` with its position |
| numeric `+ -` | align to the larger scale, as `numericAdd`; overflow of i64 gives `redo` |
| numeric `*` | scale is the sum of the scales, as `numericMul`; overflow gives `redo` |
| numeric compare | align with overflow check, otherwise `redo` |
| NULL | strict steps skip; `QUAL` treats NULL as false; AND and OR as in PG |
| short cut | a conjunct after a false one is not evaluated, and so gives no `redo` |
| division | not supported |
| bpchar | trailing blanks are ignored in comparison and grouping |

The oracle is the Go path; PG is the oracle of both.
