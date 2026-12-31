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
| `llvmjit.c` | `jit/llvmjit/session.go`, `emit.go` | port, object route (D4) |
| `llvmjit_expr.c` | `jit/llvmjit/expr.go` | port for the supported steps |
| `llvmjit_deform.c` | `jit/llvmjit/deform.go` | port, plus bounds checks (D7) |
| `llvmjit_types.c` | Go constants with compile-time layout checks | no bitcode needed: goopg has no C structs |
| `llvmjit_inline.cpp` | nothing | goopg has no C functions as bitcode. Operators are emitted in line anyway |
| one function per expression, called per tuple | the same functions, called by a generated loop over a batch, inlined into it | D2 |
| fallback `ExecEval*` helpers, `V1` calls | "redo" status, the row goes to the Go executor | D6 |
| `Datum` in slots | pointer-free column arrays; Go builds `Datum`s of the rows that survive | `Datum` holds a Go slice |
| `jitFlags` in `PlannedStmt` | computed at executor start from the plan's cost and the settings | 02 §2 |
| every worker compiles | one compilation per statement, shared by the workers | goroutines share memory |

## 3. Packages

```
internal/jit/              no cgo, root module
  jit.go                   flags, settings, Provider, Register, Context, Instrumentation (port of jit.c)
  program.go               Program, Step, column layout, validation, canonical key
  kernel.go                kernel kinds, argument block layout (the ABI)
  interp.go                reference interpreter of programs in Go (what ExecInterpExpr is to PG)
internal/executor/
  jit_compile.go           from compiled quals/expressions/aggregates to jit.Program
  jit_scan.go, jit_agg.go, jit_nestloop.go   the batch operators' side
internal/goopgmain/        the former body of cmd/goopg
cmd/goopg/                 main: calls goopgmain
jit/                       nested module github.com/goopg/goopg/jit, go 1.27
  go.mod                   replace github.com/goopg/goopg => ../ ; go-llvm pinned by pseudo-version
  llvmjit/                 the provider; the only place with cgo
  cmd/goopg/               main: imports llvmjit, calls goopgmain
```

`internal/jit` does not import the executor, and `jit/llvmjit` imports only `internal/jit` and `internal/storage` constants.
The Go rule for `internal/` works on import paths, so the nested module may import them (verified in the spike).

`internal/jit/interp.go` runs every kernel in Go. It makes the kernels testable without LLVM, is the oracle of the generated
code, and lets the default build test the executor's side. It is a test provider (`jit_provider` is not consulted); a server
uses it only if a test asks for it through the environment variable `GOOPG_JIT_PROVIDER=interp`.

## 4. Build

- Default: `go build ./cmd/goopg`. Nothing changes: host Go, no cgo, no LLVM. `pg_jit_available()` is false.
- JIT: `scripts/build-goopg-jit.sh [-o path]`. It sources the LLVM prefix, then runs `go build -C jit -tags llvm_release ./cmd/goopg`.
  The Go command switches to Go 1.27 by itself (`go` line of `jit/go.mod`). It sets `GOAMD64=v3` and PGO as `make build` does.
- **Go 1.27 must first be made equal to the default build.** `internal/port/gls` and `internal/port/runtimeshim` use internals of the runtime and are switched off by
  their build tags from 1.27 on. Without them every session sees the temporary enums of all others (`catalog/temp_enum.go:64`), all WAL insertion uses one stripe,
  and the activity lookup becomes slow. The shims are checked against and extended to 1.27, and the test suite runs under 1.27, before anything else (06, P1).
- The binary must start without `LD_LIBRARY_PATH`: the build script links `libz3.so.4` directly (`-Wl,--no-as-needed -l:libz3.so.4`) and sets the rpaths. Tests and scripts set that
  variable to the libraries of PostgreSQL.
- LLVM 23: `scripts/setup-llvm23.sh` unpacks the packages of apt.llvm.org into `$GOOPG_LLVM_PREFIX` (default
  `~/.local/opt/llvm-23`) without root, after checking their SHA-256 values pinned in the script. A system-wide `llvm-23-dev` works too.
- Linking libLLVM costs each process about 6 ms and 50 MB RSS at start, also if the JIT is never used. That is accepted for the
  JIT build. (PG avoids it by loading the provider at first use.)
- `./...` in the root does not see `jit/`. A gate of its own covers it (05 §5). The commit hooks count only `internal/` and `cmd/` as code and must learn `jit/`.

Moving the body of `cmd/goopg` keeps `go build ./cmd/goopg` working; the scripts and about 50 references to that path do not change.
Process names, `os.Args[0]` and the lookup of sibling binaries must stay as they are.

## 5. Dependency risk

go-llvm has one author, no releases, and supports exactly one LLVM major version. Therefore: pinned pseudo-version, used only inside
`jit/llvmjit`, behind `jit.Provider`. The API surface we use is small (builder, `Verify`, `Emit`, `AddObjectFile`, `Lookup`,
`Remove`), so it can be vendored or replaced by our own LLVM-C binding. Licence: Apache 2.0.
