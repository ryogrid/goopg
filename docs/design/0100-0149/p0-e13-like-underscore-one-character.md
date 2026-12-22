# LIKE's `_` matches one character under UTF-8 (P0-E13)

Status: done 2026-12-15.

## Problem

`'é' LIKE '_'` was false and `'é' LIKE '__'` true; `'aéb' LIKE 'a_b'` was false;
ILIKE likewise. goopg's LIKE walk (`matchSQLLikeWalk`, internal/executor/expr.go)
advanced the text one byte for `_` and moved a `%` retry on by one byte.

PG's `MatchText` (src/backend/utils/adt/like_match.c, UTF8MatchText under a
UTF-8 server encoding) advances the text by `NextChar` (pg_mblen) for `_` and
for each `%` retry, and compares everything else bytewise, which is safe
because text and pattern stay in lockstep on character boundaries.
`bytealike` uses the single-byte variant: `_` is one byte.

## Changes (internal/executor/expr.go)

- `likeCharLen` is pg_mblen for UTF-8 (1 for an ASCII byte or an invalid
  sequence). The walk uses it for `_` and for the `%` retry.
- `matchSQLLikeWalk` takes a `bytes` flag. `matchSQLLikeBytes` (bytealike) sets
  it, and the LIKE operator uses it when the left operand is bytea. ILIKE keeps
  lower-casing both sides and uses the character walk.
- The `%`-only segment fast path (`matchLikeSegments`) is unchanged; it never
  sees `_`.

## Verification

- `TestPort_LikeUnderscoreMatchesOneCharacter` runs on a PG 18.3 arm
  (initdb `--encoding=UTF8`; the test default is SQL_ASCII, where PG is
  bytewise) and on a goopg arm.
  - It covers: `_` and `%_` combinations over 2- and 3-byte characters, NOT
    LIKE, ILIKE, escaped `_`, a column filter, and bytea staying bytewise.
  - Both arms pass; the goopg arm fails on HEAD's expr.go.
- Repro (`analysis/p0e13/like-underscore-multibyte-repro.sql`) gives PG's
  `t f t t`.
- Regress against a HEAD binary, 19 cases (strings, text, char, varchar, name,
  create_index, collate, …): no change. `join` timed out on HEAD and finished
  on the new build.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep, TPC-H acceptance arm
  (values identical to arm-p0e12).

## Left open

ILIKE lower-cases with Go's Unicode rules whatever the database's LC_CTYPE.
PG under the C locale leaves `É` unchanged, so `'ÉCOLE' ILIKE 'é_ole'` is false
there and true in goopg. Recorded in the deferral ledger.
