# 04 The LLVM provider (`jit/llvmjit`)

## 1. Process state

Port of `llvm_session_initialize` (llvmjit.c:824). PG has one per backend, goopg one per process, created at first use under a `sync.Once`:

- native target, host CPU name and features; the triple and data layout of the target machine;
- one shared `jit.LLJIT`, with no process symbols: generated code calls nothing outside itself;
- two pools of `target.TargetMachine`: code generation level None is never used (its code is slower than Go), Less for plain JIT, Aggressive for
  OPT3. A `TargetMachine` is not thread-safe, so a compilation takes one from the pool;
- a semaphore of `GOMAXPROCS/2`, which bounds memory and CPU of concurrent compilations.

`memcmp` and `memcpy` may be created by LLVM from loops. The functions carry the attribute `no-builtins`, and the emitted object is checked for undefined symbols
through the failing `Lookup`. String comparison is an emitted loop over 8-byte words.

## 2. One compilation

1. A new `llvm.Context`, an `ir.Module`, triple and layout applied.
2. Generate: deform function, expression function, driver. Names as in PG: `evalexpr_<generation>_<n>`, `deform_<generation>_<n>`, plus `kernel_<generation>_<n>`.
   The first two are `internal alwaysinline`.
3. `Module.Verify`, always, also in release builds. An error is a failed compilation.
4. Passes. PG without OPT3 runs `default<O0>,mem2reg`, and with it `default<O3>` (reference-postgres-jit.md §3.5). Here `always-inline,mem2reg` plus
   `instcombine,simplifycfg` without OPT3, and `default<O3>` with it.
5. `TargetMachine.Emit` into an object, close the module and the context.
6. `ResourceTracker.AddObjectFile`, `Lookup`. The address goes into `jit.Kernel`, the tracker into its owner.

Release is `ResourceTracker.Remove` (8 µs). A kernel is removed only when no call can be running: the reference count of its cache entry is 0.

`jit_dump_bitcode` writes the module before and after step 4.

A panic in steps 1 to 6 is recovered, the context closed, and an error returned.

## 3. Deforming

Port of `slot_compile_deform`. Compile-time analysis as in PG:

- the last column that is NOT NULL and has no missing value, and is needed by nothing else than being there: tuples have at least so many attributes, and up to it the test of `natts` is left out;
- a column that is NOT NULL needs no test of the null bitmap;
- the alignment of the offset is known after fixed-width columns, so `att_align` is folded where possible;
- the offset itself is constant until the first varlena or nullable column. PG never uses a constant offset across attributes of the generated code explicitly,
  LLVM finds it; the same holds here.

NOT NULL counts only if the constraint is validated, as `attnullability` in PG.

Differences:

1. **Bounds.** Before a load the function checks `offset + width <= end`. For a run of fixed-width NOT NULL columns one check covers the run. A failure gives `redo`.
2. **Read set.** Columns that nobody reads are stepped over and not loaded. PG stores all up to the last one.
3. **Values** leave in registers to the expression function, and are written to the output arrays only when the row passes.
4. Missing columns (`natts` too small) give `redo` in the first version. PG calls `slot_getmissingattrs`.
5. A varlena: a 1-byte header or an uncompressed 4-byte header is read in line; TOAST pointer and compressed give `redo` when the value is needed, and are stepped over otherwise.
6. numeric: the base-10000 digits are turned into mantissa and scale as `NumericInt64FromStoredPayload` does, at most 5 digits in line by a loop; more, or an overflow, or a special value gives `redo`.

By-value columns are sign-extended. (PG had a bug from zero-extension.)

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

Compiling takes 1-6 ms, and many TPC-DS queries run for less than 100 ms. PG has no cache, because its code has absolute addresses of the execution in it. goopg's
code has none, and the constants are in the state block. So a process-wide cache is possible: the key is the canonical form of the program (steps, operand classes, column layout, kernel kind, optimisation level).

- The column layout is part of the key, so DDL cannot make an entry wrong.
- Entries are reference-counted. Unused entries are kept up to 256, and evicted in LRU order.
- Two sessions that need the same entry at the same time compile it once.

The cache is a phase of its own (06, P8), so that the gain without it is known.

## 7. go-llvm in the build

`-tags llvm_release` for the server: IR generation is 2.6 times faster. Tests run without the tag, with the library's checks. `Verify` is called by us in both.
`EnablePrettyStackTrace` and `MapFunc` are never used (reference-go-llvm-spike.md §8).
