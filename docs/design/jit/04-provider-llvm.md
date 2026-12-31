# 04 The LLVM provider (`jit/llvmjit`)

## 1. Process state

Port of `llvm_session_initialize` (llvmjit.c:824). PG has one per backend, goopg one per process (`session`), created at first use:

- native target, host CPU name and features; the triple and data layout of the target machine;
- one shared `jit.LLJIT`;
- the library (`library.go`, the counterpart of `llvmjit_types.c`): the functions that kernels call to decode a numeric or a varlena, and to compare, hash and search strings and lists. They are compiled once, into the
  LLJIT, and a kernel refers to them by name. With copies of its own in each kernel, `decode_numeric` alone took as long to compile as 15 integer columns;
- two pools of `target.TargetMachine`: code generation level Less for plain JIT, Aggressive for the joins with OPT3. Level None, which PG has for plain JIT, is never used, as its code is slower than Go.
  A `TargetMachine` is not thread-safe, so a compilation takes one from the pool.

LLVM creates calls to `memcpy`, `memset`, `memcmp` and `__udivti3` by itself, also with `no-builtins`, and `LLJIT` resolves them, and every other symbol, from the process by default. These four are harmless.
Before `AddObjectFile` the undefined symbols of the object are read (`debug/elf`), and anything but these, `_GLOBAL_OFFSET_TABLE_` and the library makes the compilation fail.

The library takes about 15 ms. It is compiled with the first kernel, in the background like that, so no query waits for it.

## 2. One compilation

A goroutine of the cache (§6) calls `Provider.Compile`; no query waits for it (02 §3). It is `session.compile`, the counterpart of `llvm_compile_module`, for a module with one kernel:

1. A new `llvm.Context`, an `ir.Module`, triple and layout applied.
2. Generate one function, `kernel_<generation>_0`, with the loop, the deforming and the program. PG has a function for the expression and one for deforming, and inlines the second.
3. `Module.Verify`, always, also in release builds. An error is a failed compilation.
4. Passes. PG without OPT3 runs `default<O0>,mem2reg`, and with it `default<O3>` (reference-postgres-jit.md §3.5). Here `early-cse` alone, because the code is generated in SSA form: more passes made it at most 10 % faster, if at all, for as
   much more compile time. For a join filter with OPT3 and at most 16 columns `default<O3>`, with its own copies of the library to inline; its loop becomes 1.2 to 2.1 times as fast. A scan never gets O3: its loop became at most 5 % faster, and
   the compilation took three times as long (37 ms instead of 12 for 4 columns).
5. `TargetMachine.Emit` into an object, and the check of its symbols (§1). The module and the context are closed.
6. `ResourceTracker.AddObjectFile`, `Lookup`. The address and the tracker are the `jit.Code`.

Release is `ResourceTracker.Remove` (8 µs), when the cache frees the kernel. Then no call can be running, as no context uses it. An error of the release is logged, and the code stays in memory.

A panic in these steps, which is how go-llvm reports a wrong use, is recovered in `internal/jit` and is a failed compilation; what the steps have opened is closed.

The bitcode of a module can be had before and after step 4 (`session.dump`); so far only a test uses that, `jit_dump_bitcode` has no effect (ledger, JIT-P5-dump-bitcode).

## 3. Deforming

`deform.go`, a port of `slot_compile_deform`. What is known at compile time is used as in PG:

- the alignment of the offset after columns of fixed width, so `att_align` is folded where possible;
- the offset itself, until the first varlena or column that is NULL.

Differences:

1. **NOT NULL is not used.** PG leaves out the tests of `natts` and of the null bitmap up to the last column that is valid NOT NULL. A kernel does not trust the tuple so far (03 §4.3): it tests `natts` once for each `SCAN_FETCHSOME`, and the bitmap
   always, if the tuple has one.
2. **Two bodies**, for tuples with and without a null bitmap, chosen once per row, so that the second has no tests at all. A test per column made 16 nullable columns without NULLs 4.7 times slower than O3 code. The two are one again behind the last
   `SCAN_FETCHSOME`. With `KernelProgram.NoBitmap` there is only the one without, and a tuple with a bitmap gives `redo`. That halves the compile time. The scan sets it if the tuples that it has seen so far have none, and
   asks for the other kernel if it was wrong (02 §3). With `jit_tuple_deforming` off there is one body, with a test per column.
3. **Bounds.** `data <= end <= 8192` and the length of the bitmap are checked first. A run of columns of fixed width has one check behind it, as offsets only grow; a varlena is checked before its header is read and behind it. All in i64. A failure
   gives `redo`.
4. **Read set.** Columns that nobody reads are stepped over and not loaded. PG stores all up to the last one.
5. **Values** stay in registers, and are written to the output arrays only when the row passes.
6. Missing columns (`natts` too small, after `ADD COLUMN`) give `redo` (ledger, JIT-P5-missing-columns). PG calls `slot_getmissingattrs`.
7. A varlena with a 1-byte header is read in line, others by a function of the library; a TOAST pointer or a compressed value gives `redo` when the value is needed, and is stepped over otherwise.
8. numeric: the base-10000 digits are turned into mantissa and scale by a function of the library, with a loop over at most 5 digits; more, or an overflow, a scale above 255 or a special value gives `redo`.

By-value columns are sign-extended, but for oid. (PG had a bug from zero-extension.)

Rules for access to tuples, without exception:

- Loads from the page have `align 1`. Data behind a 1-byte varlena header is not aligned, and `PageHeapTupleAt` checks the alignment of neither the tuple nor its data.
- No `inbounds`, `nuw`, `nsw` or `dereferenceable` on addresses in a tuple. Offsets are zero-extended to i64. A varlena size is checked to be at least 4, an index into powers of ten to be at most 18.
- Only `[bitmap, bitmap + (natts+7)/8)` and `[data, end)` are read, and `natts` comes from `rows`. The first 23 bytes of the tuple are never read, because other sessions set hint bits there.
- Strings: 8-byte words only while at least 8 bytes remain, then single bytes. For an ordered comparison the words are byte-swapped.

PG's entry block jumps through a `switch` on `tts_nvalid` to continue a partly deformed tuple. A kernel always starts at the first column, so there is no switch.
The first conjunct of a qual needs only its own columns: each `SCAN_FETCHSOME` emits the columns up to its number, and the later ones run only for rows that got so far.

## 4. Expressions

`expr.go`. `llvm_compile_expr` allocates one basic block per step and emits a `switch` over the opcode. The port has the `switch`, one emitter per operation, and a block for each step that is jumped to (`b.op.<n>.start`).

The registers of a program are `resvalue` and `resnull` of PG's steps. PG has them in memory, and `mem2reg` removes that. Here the generator keeps the LLVM values itself and makes a phi where ways meet, which is simple as jumps only go forward; a
register that no later step reads is dropped. NULL flags that are known at compile time are folded, so there is no code for a NULL that cannot be.

A step that asks for `redo` branches to the one `redo` block of the kernel, with a weight that says it is rare.

## 5. Driver

`compileKernel` in `kernel.go`:

```
once per call: lengths of constants without trailing blanks
for i in First..Count:
    load rows[i]                 (natts, null bitmap, data, end); over a block nothing
    evaluate the program         (in line, twice for tuples with and without a null bitmap)
    pass:   K1, K4: write sel[nsel], the output columns; nsel++
            K2, K3, batches: store the new states; nsel++
    reject: next row
    redo:   K1, K4: sel[nsel++] = i | 0x8000
            K2, K3, batches: Stop = i; return
```

## 6. Code cache

Compiling takes 2 ms for 1 column, 3.4 (without `NoBitmap` 9) for 16 of fixed length, and 10 (25) for 16 with numerics and strings, up to 90 for a few quals of TPC-DS with many strings (ledger, JIT-P9-slow-emission); 90 % of it is code
generation. Many TPC-DS queries run for less than 100 ms. PG has no cache, because its code has absolute addresses of the execution in it. goopg's
code has none, and the constants are in the state block. So the kernels of a provider are kept for all sessions
(`internal/jit/cache.go`).

- The key is the canonical form of the program (steps, operand classes, column layout, kernel kind), the flags of the statement but PERFORM, and `NoBitmap`. A statement that would be content with a kernel without the null bitmap code also takes
  one with it. The processor is that of the server.
- The column layout is part of the key, so DDL cannot make an entry wrong. Values are not, so nothing of a session's data is in it.
- The contexts that use a kernel hold it: `acquire` when an operator starts it, `release` at the end of the context. When the last one is released the kernel is idle. If all kernels together take more than 64 MB, idle ones are freed, the least recently used first. One that is in use is never freed, so the size
  can exceed the limit. A kernel counts with its object file and 16 kB for whole pages and symbols, typically 20 kB; measured growth of the process is 12 kB.
- Two sessions that need the same kernel at the same time compile it once. The compilation runs in a goroutine that belongs to none of them: it goes on when they end, and the next one has the kernel. One that waits for its turn (02 §3) is given up when no statement
  wants it any more.
- A failed compilation is not kept; the next statement tries again.
- The cache does not change when an operator asks for a kernel (02 §3), so what EXPLAIN counts does not depend on it.
- `jit.Cache()` shows the number of kernels, their size, hits and misses, for tests.

## 7. go-llvm in the build

`-tags llvm_release` for the server: IR generation is 2.6 times faster. Tests run without the tag, with the library's checks. `Verify` is called by us in both.
`EnablePrettyStackTrace` and `MapFunc` are never used (reference-go-llvm-spike.md §8).
