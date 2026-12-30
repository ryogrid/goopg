# IS [NOT] JSON (M0150-0085)

Status: done 2026-12-31.

## What PostgreSQL does

`gram.y` (about line 15394) parses
`a_expr IS [NOT] JSON [VALUE | ARRAY | OBJECT | SCALAR] [WITH | WITHOUT UNIQUE [KEYS]]`
into a `JsonIsPredicate`. The NOT form is a BoolExpr NOT around the
predicate. The grammar relies on the precedence of KEYS, OBJECT\_P,
SCALAR, VALUE\_P, WITH and WITHOUT against UNBOUNDED to avoid conflicts.

Parse analysis is `transformJsonIsPredicate` / `transformJsonParseArg` in
`parse_expr.c`:

- A string-category or unknown operand is coerced to text.
- A bytea operand is converted from UTF8.
- After that, the operand must be text, json or jsonb. Anything else raises
  42804 `cannot use type %s in IS JSON predicate`, with no position.

Evaluation is `ExecEvalJsonIsPredicate` in `execExprInterp.c`. NULL in gives
NULL out.

- **text and json:** the item type comes from the first token
  (`json_get_first_token`). After that, `json_validate` runs when the operand
  is text or when WITH UNIQUE KEYS is given. A duplicate key in any object
  makes it false.
- **jsonb:** only the root kind is checked. Its keys are already unique.

`ruleutils` prints the predicate as `(x IS JSON[ ARRAY| OBJECT| SCALAR][ WITH UNIQUE KEYS])`.
The parentheses are dropped under PRETTY\_PAREN, as for a NullTest. FigureColname
has no name for the node, so its output column is `?column?`.

## What goopg does

goopg has no JsonIsPredicate node. Every walker, resolver and printer already
handles a keyword-syntax function call, so the predicate becomes one:

- **Grammar:** `grammar/pg_grammar.y` adds the two `a_expr IS [NOT] JSON …`
  alternatives and the nonterminals `json_predicate_type_constraint` and
  `json_key_uniqueness_constraint_opt`. They keep gram.y's `%prec UNBOUNDED`
  and add no conflicts.
- **The call:** the action builds `jsonIsPredicate` (`internal/parser/support.go`).
  This is the call `"is json"(x, suffix)` with SQLSyntax set. The suffix is the
  text that ruleutils prints after IS JSON. VALUE and WITHOUT UNIQUE print
  nothing, and WITH UNIQUE prints WITH UNIQUE KEYS.
- **The name:** the name contains a space, so it cannot be written unquoted.
  When it is written as a call, the analyzer refuses it as a function that
  does not exist.
- **Types:**
  - The analyzer types the call as boolean.
  - The operand check is `optimizer.jsonIsPredicateArg`. It runs in
    `jsonFunctionArgs`, which all three resolver siblings call (plain,
    after-aggregate, after-window), on exact types. The analyzer's types are
    not exact enough here: a cast came back untyped, and `generate_series(1, 2)`
    came back as bigint.
- **Evaluation:** `executor.evalJSONIsPredicate` (`json_is_predicate.go`)
  reads the static type of the operand.
  - jsonb checks the root kind.
  - text, the string types and bytea are validated with `validateJSONText`.
    For bytea, a NUL byte raises `invalid byte sequence for encoding "UTF8": 0x00`.
  - json is not validated again.
  - With WITH UNIQUE KEYS, `jsonKeysUnique` walks the token stream for
    duplicate de-escaped keys.
- **Printing:**
  - The view printer (`ruleutils_expr.go`) builds a `ruleTest` node, so
    parentheses follow PRETTY\_PAREN, and an unknown operand prints as `::text`.
  - EXPLAIN (`operators_explain.go`) prints the same text.
  - The stored-expression printer (`catalog/deparse_expr.go`) is updated too.
- **Labels:** both labelers (`parser.figureColnameInternal` and
  `optimizer.targetMeta`) give `?column?`.

## Differences that remain (M0150-0151, ledger)

- The `"char"` type is accepted as an operand. PG refuses it, because its
  typcategory is Z, not S.
- A key with `\u0000` under WITH UNIQUE KEYS: PG's de-escaping fails and
  json\_validate returns false; goopg compares the decoded key.
- The 42883 message for a quoted `"is json"(…)` call prints the name
  unquoted.

## Tests

- `TestParseJSONIsPredicateParity` and `TestJSONIsPredicateShape` in
  `internal/parser/json_is_predicate_test.go`. They add 12 golden statements:
  every form, precedence against AND and NOT, and two rejected spellings.
- `TestPort_JSONIsPredicate` (`internal/testport/json_is_predicate_test.go`)
  covers evaluation on text, json, jsonb, varchar and bytea; the type errors;
  the column label; the view definition, pretty and not; and EXPLAIN.
- Regress, compared with a HEAD build: sqljson 743→646 (inventory 753→646),
  sqljson\_queryfuncs unchanged. No case gained a mismatch line.
