# 01 Architecture

## 1. Goals

1. Port PostgreSQL 18.3's JIT: same settings, same decision rules, same visible output, same scope.
2. Make analytical queries (TPC-H, TPC-DS) faster than goopg without JIT, and never return another result.
3. Leave the default build as it is.

Not goals: compiling whole plans, JIT for scans, visibility checks, hash tables, sorting; other platforms; run-time loading of
the provider.

## 2. What is ported, and what differs

| PostgreSQL | goopg | Same? |
|---|---|---|
| `jit/jit.c`, `include/jit/jit.h` | `internal/jit` | port |
| `JitProviderCallbacks`, `_PG_jit_provider_init` | `jit.Provider`, `jit.Register` from an `init()` | linked, not loaded (D5) |
| `ExprState.steps`, `EEOP_*` | `jit.Program`, `Op*` steps of the same names | subset, §3 of 03 |
| `llvmjit.c` | `jit/llvmjit/llvmjit.go` | port, object route (D4) |
| `llvmjit_emit.h` | `jit/llvmjit/emit.go` | |
| `llvmjit_expr.c` | `jit/llvmjit/expr.go`, `numeric.go`, `string.go`, `list.go`, `agg.go`, `group.go` | port for the supported steps |
| `llvmjit_deform.c` | `jit/llvmjit/deform.go` | port, plus bounds checks (D7) |
| `llvmjit_types.c` | Go constants with compile-time layout checks; `jit/llvmjit/library.go`, functions that all kernels call | no bitcode: goopg has no C structs |
| `llvmjit_inline.cpp` | nothing | goopg has no C functions as bitcode. Operators are emitted in line anyway |
| one function per expression and one for deforming, called per tuple | one function per kernel: a loop over a batch, with both in line | D2 |
| fallback `ExecEval*` helpers, `V1` calls | "redo" status, the row goes to the Go executor | D6 |
| `Datum` in slots | pointer-free column arrays; Go builds `Datum`s of the rows that survive | `Datum` holds a Go slice |
| `jitFlags` in `PlannedStmt` | computed at executor start from the plan's cost and the settings | 02 §2 |
| every worker compiles, in the foreground, for one execution | the server compiles once in the background and keeps the code for all sessions | goroutines share memory; 02 §3, 04 §6 |

## 3. Packages

```
internal/jit/              no cgo, root module
  jit.go                   flags, settings, Provider, Register (port of jit.c)
  context.go, instrument.go  Context, Entry, Kernel; the counters and times
  cache.go                 the kernels of the server, and the compilations in the background
  program.go               KernelProgram, steps, limits, validation, canonical key
  kernel.go                the state block (the ABI), State.Run and RunAgg
  join.go                  blocks of rows from Go (RowBlock), RunJoin and RunBatch
  group.go                 the table of groups in the state block
  interp.go                reference interpreter of programs in Go (what ExecInterpExpr is to PG)
internal/executor/
  jit.go                   the JIT state of a statement, EXPLAIN, pg_jit_available
  jit_compile.go           from quals, projections and aggregates to programs
  scan_jit.go              K1, sequential scan
  agg_jit.go               K2 and K3, aggregate over a sequential scan
  agg_batch_jit.go         aggregate over any other input
  jit_join.go, join_nl_jit.go   K4, join filter of a nested loop
  join_nl_filter.go        hash filter of a nested loop, in every build
  agg_transition.go, group_table.go   grouping in Go, in every build
internal/goopgmain/        the body of cmd/goopg
cmd/goopg/                 main: calls goopgmain
jit/                       nested module github.com/goopg/goopg/jit, go 1.27
  go.mod                   replace github.com/goopg/goopg => ../ ; go-llvm pinned by pseudo-version
  llvmjit/                 the provider; the only place with cgo
  cmd/goopg/               main: imports llvmjit, calls goopgmain
```

`internal/jit` does not import the executor, and `jit/llvmjit` imports only `internal/jit`; the executor checks at compile time that the constants there are those of `internal/storage`.
The Go rule for `internal/` works on import paths, so the nested module may import them.

`internal/jit/interp.go` runs every kernel in Go. It makes the kernels testable without LLVM, is the oracle of the generated
code, and lets the default build test the executor's side. A server uses it only with `GOOPG_JIT_PROVIDER=interp` in its environment (`jit_provider` is not consulted).

## 4. Build

- Default: `go build ./cmd/goopg`. No cgo of ours, no LLVM. `pg_jit_available()` is false.
- JIT: `make build-jit`, or `scripts/build-goopg-jit.sh [-o path]`. The script stops with an error if LLVM 23, a library that it needs, or a compiler is missing. It sources the LLVM prefix, then runs `go build -C jit -tags llvm_release ./cmd/goopg`.
  It sets `GOAMD64=v3` and PGO as `make build` does.
- Both modules have the same `go` and `toolchain` lines (Go 1.27.5; owner decision, 2027-01-01; before, the root module was at Go 1.25). Change them together: otherwise the two binaries have different runtimes and GODEBUG defaults.
- **A new Go version needs a check of the runtime shims.** `internal/port/gls` and `internal/port/runtimeshim` use internals of the runtime and are restricted by build tags to the versions that they have been
  checked with, now up to 1.27. Without them every session sees the temporary enums of all others (`catalog/temp_enum.go`), all WAL insertion uses one stripe, and the activity lookup becomes slow. So they have to be
  checked, and the test suite run, before a newer Go is used here.
- The binary has to start without `LD_LIBRARY_PATH`, and with one that names other libraries, as tests and scripts set it to those of PostgreSQL. So `scripts/lib/llvm-env.sh` has it linked with `libz3.so.4` directly
  (`-Wl,--no-as-needed -l:libz3.so.4`) and with run paths, and the build script starts it in both ways before it puts it in its place.
- LLVM 23: `scripts/setup-llvm23.sh` unpacks the packages of apt.llvm.org into `$GOOPG_LLVM_PREFIX` (default
  `~/.local/opt/llvm-23`) without root, after checking their SHA-256 values pinned in the script. apt.llvm.org deletes old builds; `GOOPG_LLVM_DEBS` names a directory with
  copies of the packages. A system-wide `llvm-23-dev` works too.
- Linking libLLVM costs each process about 6 ms and 50 MB RSS at start, also if the JIT is never used. That is accepted for the
  JIT build. (PG avoids it by loading the provider at first use.)
- `./...` in the root does not see `jit/`. A gate of its own covers it (05 §5), and the commit hooks count it as code.

The body of `cmd/goopg` is in `internal/goopgmain`, so both binaries behave alike, and `go build ./cmd/goopg` works as before. Tests and scripts take the server binary from `internal/testutil/serverbin`: the one that
`GOOPG_TEST_BINARY` names, or else one built from `./cmd/goopg`.

## 5. Dependency risk

go-llvm has one author, no releases, and supports exactly one LLVM major version. Therefore: pinned pseudo-version, used only inside
`jit/llvmjit`, behind `jit.Provider`. The API surface we use is small (builder, `Verify`, `Emit`, `AddObjectFile`, `Lookup`,
`Remove`), so it can be vendored or replaced by our own LLVM-C binding. Licence: Apache 2.0.
