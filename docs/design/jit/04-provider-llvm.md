# 04 The LLVM provider (`jit/llvmjit`)

## 1. Process state

Port of `llvm_session_initialize` (llvmjit.c:824). PG has one per backend, goopg one per process, created at first use under a `sync.Once`:

- native target, host CPU name and features; the triple and data layout of the target machine;
- one shared `jit.LLJIT`;
- the library: the functions that kernels call for a numeric, a varlena, a string or a list (`library.go`, the counterpart of `llvmjit_types.c`). They are compiled once, into the
  LLJIT, and a kernel refers to them. Before, each kernel had its own, and `decode_numeric` alone took as long to compile as 15 integer columns;
- two pools of `target.TargetMachine`: code generation level None is never used (its code is slower than Go), Less for plain JIT, Aggressive for
  the joins with OPT3. A `TargetMachine` is not thread-safe, so a compilation takes one from the pool.

LLVM creates calls to `memcpy`, `memset`, `memcmp` and `__udivti3` by itself, also with `no-builtins`, and `LLJIT` resolves them, and every other symbol, from the process by default. These four are harmless.
Before `AddObjectFile` the undefined symbols of the object are read (`debug/elf`), and anything but these, `_GLOBAL_OFFSET_TABLE_` and the library makes the compilation fail.

The library takes about 15 ms. It is compiled with the first kernel, in the background like that.

## 2. One compilation

1. A new `llvm.Context`, an `ir.Module`, triple and layout applied.
2. Generate one function, `kernel_<generation>_0`, with the loop, the deforming and the program. PG has a function for the expression and one for deforming, and inlines the second.
3. `Module.Verify`, always, also in release builds. An error is a failed compilation.
4. Passes. PG without OPT3 runs `default<O0>,mem2reg`, and with it `default<O3>` (reference-postgres-jit.md §3.5). Here `early-cse`, because the code is generated in SSA form, and
   for a join with OPT3 `default<O3>`, with its own copies of the library to inline. A scan never gets O3: its loop became at most 5 % faster, and the compilation took three times as long
   (37 ms instead of 12 for 4 columns). The loop of a join becomes 1.2 to 2.1 times as fast.
5. `TargetMachine.Emit` into an object, close the module and the context.
6. `ResourceTracker.AddObjectFile`, `Lookup`. The address goes into `jit.Kernel`, the tracker into its owner.

Release is `ResourceTracker.Remove` (8 µs). A kernel is removed only when no call can be running: the reference count of its cache entry is 0.

`jit_dump_bitcode` writes the module before and after step 4 (`jit.Dumper`). A file that cannot be written is a warning in the log.

A panic in steps 1 to 6 is recovered, the context closed, and an error returned.

## 3. Deforming

Port of `slot_compile_deform`. Compile-time analysis as in PG:

- the last column that is valid NOT NULL, has no missing value and is not dropped (llvmjit_deform.c:126): every tuple has at least so many attributes, and up to it the test of `natts` is left out;
- a column that is NOT NULL needs no test of the null bitmap;
- the alignment of the offset is known after fixed-width columns, so `att_align` is folded where possible;
- the offset itself is constant until the first varlena or nullable column. PG never uses a constant offset across attributes of the generated code explicitly,
  LLVM finds it; the same holds here.

NOT NULL counts only if the constraint is validated, as `attnullability` in PG.

Differences:

1. **Bounds.** Before a load the function checks `width <= end - offset`, in i64 and with `offset <= end` known, so that it cannot overflow. For a run of fixed-width NOT NULL columns one check covers the run. A failure gives `redo`.
2. **Read set.** Columns that nobody reads are stepped over and not loaded. PG stores all up to the last one.
3. **Values** leave in registers to the expression function, and are written to the output arrays only when the row passes.
4. Missing columns (`natts` too small) give `redo` in the first version. PG calls `slot_getmissingattrs`.
5. A varlena: a 1-byte header or an uncompressed 4-byte header is read in line; TOAST pointer and compressed give `redo` when the value is needed, and are stepped over otherwise.
6. numeric: the base-10000 digits are turned into mantissa and scale as `NumericInt64FromStoredPayload` does, at most 5 digits in line by a loop; more, or an overflow, or a special value gives `redo`.

7. **Two bodies**, for tuples with and without a null bitmap, chosen once per row. A test per column made 16 nullable columns without NULLs 4.7 times slower than O3 code.
   With `KernelProgram.NoBitmap` there is only the one without, and a tuple with a bitmap gives `redo`. That halves the compile time. The scan sets it if the tuples that it has seen so far have none, and
   asks for the other kernel if it was wrong (02 §3).

By-value columns are sign-extended. (PG had a bug from zero-extension.)

Rules for access to tuples, without exception:

- Loads from the page have `align 1`. Data behind a 1-byte varlena header is not aligned, and `PageHeapTupleAt` checks the alignment of neither the tuple nor its data.
- No `inbounds`, `nuw`, `nsw` or `dereferenceable` on addresses in a tuple. Offsets are zero-extended to i64. A varlena size is checked to be at least 4, an index into powers of ten to be at most 18.
- Only `[bitmap, bitmap + (natts+7)/8)` and `[data, end)` are read, and `natts` comes from `rows`. The first 23 bytes of the tuple are never read, because other sessions set hint bits there.
- Strings: 8-byte words only while at least 8 bytes remain, then single bytes. For an ordered comparison the words are byte-swapped.

PG's entry block jumps through a `switch` on `tts_nvalid` to continue a partly deformed tuple. A kernel always starts at the first column, so there is no switch.
Step 1 of a qual needs only its own columns: the deform function is split at the last column of each `SCAN_FETCHSOME`, and later parts run only for rows that got so far.

## 4. Expressions

`llvm_compile_expr` allocates one basic block per step and emits a `switch` over the opcode. The port keeps that shape: `blocks[i]`, one emitter per `Op`, jumps between blocks.
Values between steps: PG goes through memory (`resvalue`, `resnull`); here through `alloca`s that mem2reg removes.

Blocks marked `redo` leave the function with that verdict.

## 5. Driver

```
for i in first..count:
    load rows[i]                 (null bitmap, data, end)
    v = evalexpr(...)
    pass:   write sel[nsel], the output columns; nsel++        (K1, K5)
            or run the transition steps                        (K2, K3)
    redo:   K1, K5: sel[nsel++] = i | 0x8000
            K2, K3: stop = i; return
```

## 6. Code cache

Compiling takes 2 ms for 1 column, 3.4 (without `NoBitmap` 9) for 16 of fixed length, and 10 (25) for 16 with numerics and strings; 90 % of it is code generation. Many TPC-DS queries run for less than 100 ms. PG has no cache, because its code has absolute addresses of the execution in it. goopg's
code has none, and the constants are in the state block. So the kernels of a provider are kept for all sessions
(`internal/jit/cache.go`).

- The key is the canonical form of the program (steps, operand classes, column layout, kernel kind), the flags of the statement, and `NoBitmap`. A statement that would be content with a kernel without the null bitmap code also takes
  one with it. The processor is that of the server.
- The column layout is part of the key, so DDL cannot make an entry wrong. Values are not, so nothing of a session's data is in it.
- The contexts that use a kernel hold it. When the last one is released the kernel is idle. If all kernels together take more than 64 MB, idle ones are freed, the least recently used first. One that is in use is never freed, so the size
  can exceed the limit. A kernel counts with its object file and 16 kB for whole pages and symbols, typically 20 kB; measured growth of the process is 12 kB.
- Two sessions that need the same kernel at the same time compile it once. The compilation belongs to none of them: it goes on when they end, and the next one has the kernel. One that waits for its turn is given up when no statement wants it any more.
- A failed compilation is not kept; the next statement tries again.
- The cache does not change when an operator asks for a kernel (02 §3), so what EXPLAIN counts does not depend on it.
- `jit.Cache()` shows the number of kernels, their size, hits and misses, for tests.

## 7. go-llvm in the build

`-tags llvm_release` for the server: IR generation is 2.6 times faster. Tests run without the tag, with the library's checks. `Verify` is called by us in both.
`EnablePrettyStackTrace` and `MapFunc` are never used (reference-go-llvm-spike.md §8).
