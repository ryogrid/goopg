# go-llvm spike: measured facts for a goopg LLVM JIT

Date 2026-12-31. Library `github.com/kkkunny/go-llvm` at `v0.0.0-20261006060351-b5ef04e1705e`, LLVM 23.1.8
(apt.llvm.org build), Go 1.27.5, Linux x86-64 (WSL2), Ryzen 7 5700X, 16 threads. The host was shared (load 4-9): values are
minima of 3-5 runs unless marked min/median. Expect 5-10 % noise.

Spike source: `/tmp/claude-1000/s/057122323981/scratchpad/jit/spike` (`env.sh`, `kern/`, `call/`, `cmd/`, `mock/`). It is in
a temporary directory; copy what should be kept.

## 0. Recommendations

| Topic | Recommendation |
|---|---|
| Module layout | Nested module `github.com/goopg/goopg/jit` with its own `go.mod` (go 1.27), `replace => ../`, and its own `main` that registers the provider. The root `go.mod` does not change. |
| Entering JITed code | Own cgo trampoline taking `uintptr` arguments, `noescape` + `nocallback`: 25 ns. Call per page or batch, never per tuple. No assembly trampoline. |
| Argument memory | C or mmap memory for the argument block and output arrays, allocated once per executor node. |
| Compile route | `TargetMachine.Emit` to an object, close the context, `ResourceTracker.AddObjectFile`, `Lookup`. Not `LLJIT.AddIRModule`. |
| Why that route | It is safe with a shared LLJIT, selects the codegen level, and avoids the library's per-module leak. |
| Optimisation | Codegen O2 with few or no IR passes when the generated IR is already in SSA form. Codegen O0 is slower than Go. |
| `jit.LLJIT.Func` | Do not use it: 219 ns and 3 allocations per call. |
| Library | Usable, but one author and no releases. Pin the pseudo-version, keep it behind a small goopg interface, be ready to vendor. Build with `-tags llvm_release`. |

## 1. Build, tests, start-up

| Item | Result |
|---|---|
| Library tests | All packages pass: default (debug) build; root, `jit`, `ir`, `pass` with `-tags llvm_release`; `jit`, `ir` with `-race` |
| `go build ./...` of the library, empty cache | 15.3 s wall, 39 s user (standard library included) |
| Program using `jit`, `ir`, `pass`, `target`; standard library mostly cached | 9.5 s wall, 22 s user |
| Same program, one IR file changed / nothing changed | 1.2 s / 1.0 s |
| Binary size | 1.90 MB without cgo, 1.93 MB cgo, 3.51 MB with go-llvm (2.08 MB stripped) |
| `libLLVM.so.23.1` | 153 MB, linked dynamically |

| Process | Start to exit, min / median | Max RSS |
|---|---|---|
| Go, no cgo | 1.30 / 1.43 ms | 1.8 MB |
| Go, cgo | 1.71 / 1.82 ms | 3.5 MB |
| Links libLLVM, never uses it | 7.35 / 7.88 ms | 54 MB |
| The same + `InitNative` + `NewLLJIT` | 8.03 / 8.49 ms | 57 MB |

Linking libLLVM costs about 6 ms and 50 MB RSS (mostly shared file pages) even when `jit = off`. For one long-lived server this
is negligible; for tests that start hundreds of servers it is not free.

**Loader problem of the unpacked LLVM.** `libLLVM.so` needs `libz3.so.4`. Its own RUNPATH is `$ORIGIN/../lib`, so the
executable's rpath is not used for that dependency, and `-Wl,--disable-new-dtags` does not help either. Without
`LD_LIBRARY_PATH` the program exits with 127. Verified fix: add `-Wl,--no-as-needed -l:libz3.so.4` to `CGO_LDFLAGS`. A symlink to
`libz3.so.4` in `usr/lib/llvm-23/lib` also works (`ldd` on a copy of the layout resolves it). `env.sh` was not changed. A normal apt installation has no such problem.

## 2. Cost of entering JITed code

The callee is `i64 id(ptr)`, i.e. empty. ns per call.

| Way | ns | Allocations | `GODEBUG=cgocheck=0` |
|---|---|---|---|
| bare cgo call of an empty C function | 21-23 | 0 | - |
| trampoline, `uintptr` arguments, noescape + nocallback | **25** | 0 | 25 |
| trampoline, `unsafe.Pointer` to C memory, plain | 38 | 0 | 25 |
| the same, noescape + nocallback | 40 | 0 | 28 |
| Go stack struct without pointers, plain | 59 | 1 (64 B) | 40 |
| the same, `noescape` only | 58 | 1 (64 B) | - |
| the same, noescape + nocallback | 46 | 0 | 29 |
| `&page[0]` of an 8 kB Go `[]byte`, noescape + nocallback | 50 | 0 | 28 |
| Go struct holding 2 Go pointers, `runtime.Pinner` per call | 110 | 0 | 88 |
| the same, pinned once outside the loop | 44 | 0 | 28 |
| `jit.LLJIT.Func` (reflect.MakeFunc + IR adapter) | 219 | 3 (56 B) | - |
| Go assembly, private C stack | 3.0 | 0 | - |
| Go assembly, goroutine stack grown to 64 kB | 3.2 | 0 | - |

- The two directives bring no speed by themselves. They remove the heap allocation of arguments, and only together:
  `cmd/cgo` tests `noEscapes && noCallbacks` (`out.go:687`).
- An `unsafe.Pointer` argument costs 13-25 ns for the cgocheck test. `uintptr` avoids it.
- `nocallback` is a promise: the process dies if JITed code then calls back into Go. Use a second trampoline without it
  for kernels that call Go helpers.

### Assembly trampoline: possible, not recommended

`call/tramp/tramp_amd64.s` switches SP to an mmap'ed stack with a guard page and calls the function. A Go assembly file must
live in a package without `import "C"`.

| Risk | Finding |
|---|---|
| Async preemption signal in JITed code | Harmless: `isAsyncSafePoint` returns false when `findfunc(pc)` is not Go code |
| GC stack scan | The goroutine cannot be stopped inside the kernel, so its stack is never scanned there |
| Stop-the-world latency | **Real.** `runtime.GC()` during one long call took 36.8 ms; through cgo 0.9 ms. The kernel blocks the whole server's GC. |
| CPU profiler | Works; samples appear as `runtime._ExternalCode` with no Go caller |
| Fault in JITed code | Fatal in both cases. With assembly the report is `traceback: unexpected SPWRITE function` instead of the fault address |
| `-race` | Runs; JIT memory accesses are not seen (the same as cgo) |
| Stack size | The private stack has a guard page. The goroutine-stack form has none: overflow silently corrupts the Go heap |
| Calls back into Go | Impossible |
| Stress | 24 goroutines, 15 s, GOGC=5, profiler on, growing stacks, every result compared: 218 M (private) and 255 M (goroutine stack) calls, 5900-7300 GCs, no error; private stack also 135 M calls under `-race` |

It works today, but depends on runtime internals that Go does not promise. The gain at 157 rows per call is 0.2-0.25 ns/row.
**Do not use it.** Reconsider only if a per-tuple entry becomes necessary, and then only for short leaf kernels.

## 3. Kernel: deform 4 columns, `a < const AND b >= const`, write selection and values, sum(b)

8 kB pages with PG tuple headers; columns int4, int8, date, short varlena; null bitmap test; constants compiled into the IR.
All versions evaluate the qual on `a`, `b` first and read `c`, `d` only for passing rows. Results of all versions were compared
(192 combinations of route, pipeline, nulls, width, selectivity). ns per input row:

| Rows per call | a-selectivity | Go, bounds checked | Go, unsafe | JIT via cgo¹ | JIT via assembly |
|---|---|---|---|---|---|
| 157 | 10 % | 3.02 | 1.64 | 1.11 | 0.88 |
| 157 | 50 % | 3.13 | 2.32 | 1.74 | 1.48 |
| 157 | 100 % | 4.26 | 3.44 | 2.70 | 2.48 |
| 150, 10 % nulls | 10 % | 2.26 | 1.66 | 1.05 | 0.81 |
| 150, 10 % nulls | 50 % | 2.92 | 2.20 | 1.54 | 1.30 |
| 150, 10 % nulls | 100 % | 3.60 | 2.89 | 2.08 | 1.84 |
| 61 (wide text) | 10 % | 2.37 | 1.68 | 1.50 | 0.90 |
| 61 (wide text) | 50 % | 3.14 | 2.41 | 1.99 | 1.43 |
| 61 (wide text) | 100 % | 4.06 | 3.40 | 2.81 | 2.24 |
| 8 | 50 % | 3.31 | 2.41 | **6.17** | 1.78 |
| 1 | 50 % | 6.19 | 5.90 | **42.7** | 6.34 |

¹ `unsafe.Pointer` trampoline (40 ns). The `uintptr` form saves 15 ns per call: 0.1 ns/row at 157 rows, 0.25 at 61.

- Against careful Go written by hand for this exact query, the JIT gains 1.1-1.6x (unsafe Go) and 1.4-2.7x (checked Go).
  The large gain must come from replacing *interpretation* (per-datum dispatch, boxing). That was not measured here.
- One page holds at most 157 such tuples (24 B header + 20 B data + line pointer), so 200 per call needs a batch over pages.
- The same page is processed repeatedly, so branches are predicted well. Real scans will be slower in every column.

Code quality by level (157 rows, 50 %, assembly entry):

| IR passes | Codegen | ns/row |
|---|---|---|
| none | O0 | 6.80 |
| `default<O2>` | O0 | 6.41 |
| `default<O0>` | O1 | 1.71 |
| none | O2 | **1.47** |
| `default<O2>` | O2 | 1.66 |
| `default<O3>` | O3 | 1.59 |

The builder already emitted SSA with phis, so IR passes gave nothing. IR written the PG way (allocas, inlined helper bitcode)
does need `mem2reg`/SROA, inlining and simplification.

## 4. Compile latency

107 IR instructions, one function. `llvm_release` build, µs, min / median of 60.

| Route and pipeline | Build IR | Verify | Passes | Emit / add | Lookup | Remove | Total |
|---|---|---|---|---|---|---|---|
| AddIRModule, no passes, cg O2 | 83/96 | 20/20 | 0 | 3/4 | 2459/2546 | 8/9 | **2591/2680** |
| AddIRModule, `default<O0>` | 84/97 | 20/21 | 25/26 | 4/4 | 2462/2571 | 8/9 | 2604/2730 |
| AddIRModule, `sroa,instcombine,simplifycfg` | 84/95 | 20/21 | 263/268 | 4/4 | 2458/2533 | 8/9 | 2841/2940 |
| AddIRModule, `default<O1>` | 85/99 | 20/21 | 2005/2090 | 4/5 | 2536/2647 | 8/10 | 4712/4883 |
| AddIRModule, `default<O2>` | 85/101 | 20/21 | 2661/2731 | 4/5 | 2523/2610 | 8/10 | 5351/5490 |
| AddIRModule, `default<O3>` | 82/96 | 20/21 | 2650/2746 | 4/5 | 2565/2637 | 8/11 | 5398/5519 |
| Object, no passes, cg O0 | 79/83 | 18/18 | 0 | 361/375 | 42/43 | 8/8 | **511/543** |
| Object, `default<O2>`, cg O2 | 84/91 | 20/21 | 2655/2728 | 2471/2561 | 50/53 | 8/9 | 5355/5482 |

- With `AddIRModule` the codegen runs inside `Lookup`; its level is always the default (O2).
- Fixed cost: `InitNative` 0.1 ms, `NewLLJIT` 0.6 ms. The first compile in a process takes 4.7 ms (against 2.7).
- The debug build (no `llvm_release`) needs 215 µs in place of 83 µs to build the IR. Everything else is equal.
- Reading the same module as text (6 kB) takes 96 µs, as bitcode 83 µs: no slower than the builder.
- Break-even of a 2.6 ms compile, from section 3: about 4 M rows against unsafe Go, 2 M rows against checked Go.
  A gain of 50 ns/row over an interpreter would need 52 k rows. Hence a `jit_above_cost` gate like PG's, or a kernel cache, is needed.

### Memory over 10,000 compile/release cycles

| Route | RSS at start / 2,000 / 10,000 cycles | Go heap start / end | Time |
|---|---|---|---|
| Object, cg O0, one symbol name | 59 / 70 / 71 MB | 342 / 348 kB | 5.6 s |
| Object, cg O0, unique names | 59 / 70 / 72 MB | 342 / 348 kB | 5.6 s |
| AddIRModule, one name | 59 / 81 / 82 MB | 342 / **1731** kB | 27 s |
| AddIRModule + `ctx.ClearDiagnosticHandler()`, unique names | 59 / 80 / 83 MB | 342 / 354 kB | 30 s |

`ResourceTracker.Remove` frees the code; the number of mappings stays constant (175-185). **Library leak:** `Context.Disown`,
used by every `AddIRModule`, does not delete the entry in the global `diagnosticHandlers` map: 139 bytes and 3.4 objects per
module, forever. Clearing the handler before `AddIRModule` avoids it but restores LLVM's default handler, which can
exit the process on an error diagnostic. The object route closes the context normally and has no leak.

### Concurrency

Every goroutine compiles, runs, checks the result and removes. Compiles per second:

| Route | LLJIT | 1 | 2 | 4 | 8 | 16 goroutines |
|---|---|---|---|---|---|---|
| AddIRModule | one shared | 272 | **crash** | **crash** | **crash** | **crash** |
| AddIRModule | shared, mutex over add + lookup | 285 | 262 | 208 | 278 | 271 |
| AddIRModule | one each | 293 | 571 | 982 | 1531 | 2062 |
| Object cg O0, own TargetMachine | one shared | 1447 | 2799 | 4862 | 10066 | 7611 |
| Object cg O0, own TargetMachine | one each | 1342 | 2573 | 4918 | 7760 | 7166 |

Concurrent compilation through one LLJIT gives SIGSEGV, `double free or corruption`, or `Missing definitions in module`.
The likely cause is that the LLJIT owns a single TargetMachine, which is not thread safe, and the binding cannot ask for a concurrent
compiler. The documentation of `LLJIT` ("Func/MapFunc/Lookup ... protected by a lock") covers only the Go-side
caches and is misleading here. The object route is safe because each goroutine has its own `TargetMachine`; pool these.

## 5. API coverage against PG's llvmjit

Items marked "run" were executed in `cmd/api` or `kern`; the others were read in the source. `ir.ParseIRString` / `ParseBitcodeBytes`
accept everything LLVM accepts and are a fallback for every IR-level gap.

| Need | Public API | Status |
|---|---|---|
| GEP on struct/array, inbounds, flags | `Builder.GEP/InBoundsGEP/GEPWithFlags/PtrAdd` | yes, run |
| switch, phi, br, select, call, tail call | `Switch.AddCase`, `PHI.AddIncoming`, `Call.SetTailCall` | yes, run |
| load/store with align, volatile | `Load/Store.SetAlign/SetVolatile` | yes, run |
| Intrinsics: `sadd.with.overflow`, `expect`, `lifetime.start`, `smax` on vectors | `ir.FindIntrinsic(name).Declaration(m, types)` | yes, run. In LLVM 23 `lifetime.start` takes only a pointer, without a size |
| Function, parameter, call attributes; string attributes; calling convention | `AddAttr`, `EnumAttrName`, `StringAttr`, `SetCallConv` | yes, run (not `SetCallConv`) |
| Copying attributes from a template function (PG `llvm_copy_attributes`) | `Function.Attrs(idx)` + `AddAttr` | yes, read |
| Call to an absolute address | `ConstIntToPtr` + `CallIndirect`, or `LLJIT.MapSymbol` | yes, both run |
| Globals, constants, named structs, arrays | `NewGlobal`, `ConstStruct`, ... | yes, run |
| Vector types and operations | `ctx.Vec`, `InsertElement`, `ExtractElement`, `ShuffleVector` | yes, run (not shuffle) |
| Metadata (`invariant.load`, `prof`, ...) | `ir.AttachMetadata`, `ctx.MDNode` | yes, run |
| Linking helper bitcode for inlining | `ParseBitcode` + `Module.Link` | yes, read. No ThinLTO index, so PG's `llvmjit_inline.cpp` has no counterpart |
| Pass pipeline as a string | `pass.RunPasses` | yes, run; a bad name is returned as an error |
| Codegen level of the LLJIT | none in `NewLLJIT` | **missing**; use `target.NewTargetMachine(opt)` + object route, run |
| Dump IR / bitcode / assembly | `Module.String`, `WriteBitcode`, `TargetMachine.Emit(AsmFile)` | yes, run |
| gdb / perf listeners | none | **missing**; own cgo, see below |
| Choice of the object linking layer, more JITDylibs, transform layers, thread count | none | **missing** |
| Debug info (DIBuilder) | none | **missing**; only through textual IR |
| Verifier | `Module.Verify` | yes, run |
| Process symbols | `LLJIT.AddProcessSymbols` | yes, read |

**Own cgo next to the library works.** `Module.Ref()` returns an internal struct that holds one pointer; reading it with `unsafe` lets
goopg's own C code call any LLVM-C function (run). `cmd/api` also created its own LLJIT in about 25 lines of C with an RTDyld layer and
both the gdb and perf listeners, and ran an object emitted by go-llvm. This LLVM build contains the perf listener; it writes to
`$JITDUMPDIR/.debug/jit`, otherwise below `$HOME`.

### Errors

| Event | Behaviour |
|---|---|
| Syntax error in IR text, unknown pass, missing or duplicate symbol, unresolved external | Go `error` with LLVM's text. ORC also prints `JIT session error: ...` to stderr |
| Wrong use of the builder (type mismatch, closed object) | Go **panic** with a clear text. Wrap code generation in `recover` and fall back to the interpreter |
| Error diagnostics | `Context.SetDiagnosticHandler`; the default handler logs. Remarks are delivered per function too |
| LLVM `report_fatal_error` (tested: AVX-512 intrinsic on a baseline CPU) | `SetFatalErrorHandler` sees the text, then the **process aborts** (SIGABRT). `recover` cannot stop it |
| Fault inside JITed code | The process dies |

PG loses one backend in the last two cases; goopg would lose the server. So verify every module, generate only target-independent
IR, and compile for the host CPU.

## 6. Passing Go memory

| What is passed | Legal | Extra cost |
|---|---|---|
| `&page[0]` of a `[]byte` as `unsafe.Pointer` | yes, during the call; no pinning needed | 10-25 ns check |
| Go struct without pointers | yes | 6 ns; heap allocation without both directives |
| Go struct holding Go pointers | only if each target is pinned (`runtime.Pinner`) | about 65 ns per call for 2 pins, or once per scan |
| Go struct holding pointers to C/mmap memory | yes | as a struct without pointers |
| C/mmap argument block holding Go pointers | only while the targets are pinned | not checked by default cgocheck |
| C/mmap memory everywhere, passed as `uintptr` | yes | **0** |
| Go memory passed as `uintptr` | not covered by the rules unless pinned and kept alive | 0, but no check finds errors |

Design: one mmap/C block per node with the argument struct and the output arrays (viewed in Go through `unsafe.Slice`). If buffer pages are
Go memory, pin the page pool once at start, or pass the page as its own `unsafe.Pointer` argument. JIT output must never contain
Go pointers; return offsets (as the kernel does for the varlena column).

## 7. Integration with the go 1.25 main module

Tested on a mock (`mock/`) with module path `github.com/goopg/goopg`, `go 1.25.0`, an `internal/` package, host Go 1.26.8.

| Option | Default build with Go 1.26 | JIT build | Problems found |
|---|---|---|---|
| (a) require in the main `go.mod`, build tag | **broken**: tidy raises the directive to `go 1.27`; `GOTOOLCHAIN=local` then refuses | works | Build-tagged imports count for `go mod tidy`. Forcing the line back to 1.25 lets the plain build pass, but `go list -m all` fails and every tidy raises it again |
| (b) `-modfile=go.jit.mod` + tag | works | works, needs `GOTOOLCHAIN=go1.27.5` set explicitly (the switch looks only at `go.mod`) | A normal `go mod tidy` adds go-llvm and `go 1.27` to the main `go.mod`. Two complete mod/sum files to keep equal |
| (c) nested module `github.com/goopg/goopg/jit` | works; `build`, `vet`, `mod tidy` ignore the directory | `cd jit && go run ./cmd/srv`; the toolchain switches by itself | `./...` from the root does not test it; it needs its own gate. New root dependencies need `go mod tidy` in `jit/` |
| (d) `go.work` | **broken** if the file is committed as `go.work`. With another name and `GOWORK=...`: works | works | Adds nothing over (c)'s `replace` |
| (e) `-buildmode=plugin` | works, but the host must be built with Go 1.27, cgo and in the nested module | loads in 14 ms | With a root-built host: `plugin was built with a different version of package math/bits`. With a 1.26 host: `fatal error: no plugin module data`, the process dies |

`internal/` access in (c) is **verified**: a module with path `github.com/goopg/goopg/jit` may import `github.com/goopg/goopg/internal/...`;
with path `example.com/jit` the compiler refuses. The root packages keep language version 1.25 in the nested build.

**Recommended: (c).** Shape:

```
internal/<jit interface>/     provider interface + nil default, no cgo (in the root module)
jit/go.mod                    module github.com/goopg/goopg/jit, go 1.27, replace github.com/goopg/goopg => ../
jit/llvmjit/                  provider on go-llvm, registers itself in init()
jit/cmd/goopg/                the server's main plus `import _ ".../jit/llvmjit"`
```

The body of `cmd/goopg` must be callable from a second `main`, so it has to move to an importable package. Unlike PG, the choice is
made at build time (two binaries), not by loading a library at run time. Plugin (e) is the only form with PG's run-time load, and its
exact-build requirement removes the benefit. goopg has no `import "C"` in `cmd/` and `internal/` today; (c) keeps it so.

## 8. Maturity of the library

| Aspect | Finding |
|---|---|
| Project | Created 2023-10, 232 commits, all but one by one author, 0 stars, 1 fork, no tags, last push 2026-10-06 |
| Licence | Apache 2.0 (LLVM: Apache 2.0 with LLVM exception). Vendoring is possible if the licence text and notices are kept |
| Pinning | Pseudo-version resolves through proxy.golang.org; `go.sum` protects it. No dependencies of its own |
| LLVM versions | Exactly major 23, `#error` otherwise. A new LLVM major needs a new library version |
| Comments and commit culture | Code comments mostly Chinese, README also English. Tests are extensive |
| `-tags=llvm_release` | Matters: removes signature recording, implicit verification, goroutine ownership checks. IR building 2.6x faster. Use the debug build in tests |

Problems found by reading and testing:

1. A shared LLJIT with `AddIRModule` corrupts memory when used concurrently (section 4).
2. `Context.Disown` leaks a diagnostics entry per module (section 4).
3. `MapFunc` registers the Go function in a global table and never removes it after success, not even in `LLJIT.Close`.
4. A callback to an unknown index returns 0 silently.
5. `closed` flags are plain booleans: `Close` against other calls is a data race, left to the caller (documented).
6. `SetFatalErrorHandler` and the logger are process-global without a lock.
7. `EnablePrettyStackTrace` breaks Go's stack growth (documented in the library). Never call it.
8. go-llvm API surface needed by goopg is small: builder, `RunPasses`, `Emit`, tracker, lookup. Replacing it by an own
   LLVM-C binding later is realistic if it stays behind one goopg package.

## 9. Not covered

- Gain against goopg's present executor (interpreted path); only hand-written Go was compared.
- PG-size modules with many functions, inlining of helper bitcode, very wide tables.
- Kernels that call back into Go, and their cost.
- perf output with JIT symbols end to end; only the listener's file creation was seen.
- Runs longer than 30 s and memory behaviour under parallel queries.
