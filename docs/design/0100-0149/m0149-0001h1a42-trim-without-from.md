# TRIM without a FROM keyword (M0149-0001h1a42)

Status: done (2026-12-23; landed 2026-12-30)

The loop finished this on 2026-12-23 but was cut off while committing; the
work was set aside in a stash for the emb-pfdw merge. Meanwhile the owner's
commit c03b9315a (P15-26) added the same `trim_list` alternative, the
`TestTrimForms` parity pins and the postgres\_fdw `declined` removal. What
this task adds on top is `TestTrimWithoutFromKeyword` (values end to end)
and the M0150-0136 filing.

## Problem

`select trim('a')` and `select trim(ch) from t` failed with `syntax error at
or near ")"`; `trim(both from 'a')` worked. PG accepts both spellings.

## PG behaviour

gram.y `trim_list` (:16876) has three alternatives:

- `a_expr FROM expr_list`: the operands are reversed, so the string to trim
  comes first;
- `FROM expr_list`;
- a bare `expr_list`.

`TRIM '(' trim_list ')'` maps to `btrim`, with the bare list in written
order. `TRIM(x, y)` is therefore `btrim(x, y)`.

## Change

- `grammar/pg_grammar.y` gains the third `trim_list` alternative.
- The old comment said this alternative was left out on purpose: the
  legacy hand parser rejected it, and it was believed to cost a
  shift/reduce conflict. The legacy parser is retired, and the conflict
  count stays at the pinned 61. In LALR(1), after `a_expr` the lookahead
  `FROM` shifts into the first alternative, while `)` and `,` reduce to
  `expr_list`.
- `TestTrimForms` now pins both forms with `assertParity`. The golden
  diff is exactly those two statements, which changed from a syntax error
  to `btrim(f1)` and `btrim(f1, 'x')`.
- `TestTrimWithoutFromKeyword` checks the values end to end.
- postgres\_fdw now pushes `trim(t) = 'foo'` to the remote server as
  `((btrim(t) = 'foo'::text))`, PG's own deparse (testdata/quals.out).
  It had been evaluated locally because the grammar rejected the condition;
  its entry in `quals_test.go`'s `declined` list is removed.

## Verification

- Probes against PG 18.3 match for every TRIM spelling, and `trim()` is a
  syntax error on both.
- Regress A/B over the 10 cases that use trim: identical diffs. Their
  FROM-less uses sit in statements that fail earlier for other reasons.

## Found nearby

btrim / ltrim / rtrim accept any number of arguments (M0150-0136):
`trim('a', 'b', 'c')` returns `a` where PG raises 42883.
