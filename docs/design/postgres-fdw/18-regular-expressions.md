# 18 — Regular expressions

Oracle: `postgres/src/backend/regex/` (Henry Spencer's package), `utils/adt/regexp.c`, `replace_text_regexp` in `utils/adt/varlena.c`.

## Why a port

`~`, the `regexp_*` functions, `substring(… from …)` and `SIMILAR TO` ran on Go's `regexp`. The two engines differ in what they find, not only
in what they accept:

| | PostgreSQL | Go `regexp` |
|---|---|---|
| `foo\|foobar` on `foobar` | `foobar`, the longest | `foo`, the first alternative |
| `Y*?([0-9]{1,3})` on `XY1234Z` | `1`: the first quantifier makes the whole expression non-greedy | `123` |
| `(a)\1`, `(?=…)`, `(?!…)`, `(?<=…)` | yes | error |
| `^` and `.` at newlines, `[^a]`, `\w` and `\s` outside ASCII, options `x q b n p w` | own rules | other rules, or an approximation |

No translation of patterns bridges this. For shards it is decisive: a condition that `postgres_fdw` sends to a server must give the rows there
that it would give here, or the result of a query depends on whether it was pushed down. The engine is therefore ported file by file, in
`internal/regex`; the package has no dependency on the rest of goopg.

| File | Original |
|---|---|
| `lex.go`, `comp.go`, `nfa.go`, `color.go`, `locale.go` | `regc_lex.c`, `regcomp.c`, `regc_nfa.c`, `regc_color.c`, `regc_cvec.c`/`regc_locale.c`/`regc_pg_locale.c` |
| `exec.go`, `dfa.go` | `regexec.c`, `rege_dfa.c` |
| `prefix.go` | `regprefix.c` |

`internal/executor/regexp.go` is `regexp.c`: one function for each of the options, the search for all matches, replacing and splitting.
`SIMILAR TO` is `~ similar_to_escape(…)` as in `gram.y`; patterns and escapes may be any expression, and constants are folded by the optimizer.

## Deviations from the C code

- An error inside the engine is a panic that `Compile` and `Exec` turn into an error.
- The C code asks whether its stack is too deep. The port counts levels; the limit is set so that both refuse about the same patterns
  (`(`×10000, `a`×45000, `a?`×2000, `x*y*z*`×700). The limit on the size of the NFA is counted with the sizes that the C structs have.
- Text of ASCII characters only is matched in place; other text becomes an array of characters first, as in C.
- DFAs stay with the compiled expression and are used again; the C code builds them anew for each execution. Several sessions and parallel
  workers can use one expression at the same time, each takes its own DFAs.
- The literal that `regprefix.c` finds for index scans is looked for also if the expression is not anchored. `strings.Index` then skips
  what stands before it, and for a pattern like `furious` or `^PROMO` it decides alone. On a text of 70 bytes the port takes between 8 and
  280 ns; Go's engine took 35 to 2400.
- The cache of compiled expressions is one for the process, of 256 entries and at most 64 MB (32 entries per backend in C). A reader takes no
  lock. A full cache loses half of its entries by chance.

## Character classes

`CtypeUnicode` classifies as the UTF-8 locales of glibc do for a database with `C.UTF-8`: only 0–9 are digits (the digits of other scripts are
letters), every visible character that is neither letter nor digit is punctuation, no-break spaces are not space. This was compared for all
1.1 million characters. What differs are the characters that Unicode added after the version in Go's tables. `upper()`, `lower()` and `~*` map
case alike.

goopg has one ctype for all databases, and an expression does not know its collation when it runs. So `COLLATE "C"` does not restrict `\w` or
`~*` to ASCII, as it does in PostgreSQL. `CtypeC` is there for the day the collation is known.

## What may be sent to a shard

The rule stays that of `postgres_fdw`: built-in immutable operators and functions with the collation of a foreign column. With the port, the
result here and there is the same for any pattern. Two cases remain in which it is not:

- the shard's database has another ctype (`C`, or a locale of ICU). PostgreSQL has the same gap between two servers; the ctype of the shards
  has to be the same.
- a pattern near the limits of size, which one server refuses and the other does not.

## Tests

- `testdata/engine.jsonl`: the 637 cases of `src/test/modules/test_regex` with the output of PostgreSQL 18.3.
- `testdata/random.jsonl`: about 2100 random patterns. The generator made 1.05 million, from an alphabet of a few characters with captures, back
  references, lookaround, bounds, classes, embedded options and all flags; the port gave the answer of PostgreSQL in all of them.
- `testport/testdata/types/regexp_functions.sql`: the functions in SQL. In addition, 15 calls of them were compared for 12000 random
  patterns.

## Open

- `~` has no selectivity of its own and no index condition from its prefix (`regexp_fixed_prefix`); the plan differs from PostgreSQL's, the
  result does not.
