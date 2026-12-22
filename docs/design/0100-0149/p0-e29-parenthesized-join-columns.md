# Columns of a parenthesized join map to their own table (P0-E29)

Status: done 2026-12-15.

## Problem

    select t1.a, t2.a, t3.a
      from (q1 t1 left join q2 t2 on t1.c = t2.c) full join q3 t3 on t1.c = t3.c

printed t1's values in t2's columns: rows with no t2 match showed t1.a where PG
shows NULL, and matched rows showed t1.a instead of t2.a. The filed repro had a
WHERE clause, but the WHERE is irrelevant: any parenthesized join followed by
another join was wrong whenever the inner tables share column names. The
unparenthesized chain was correct.

goopg parses an unaliased parenthesized join into a synthetic subquery,
`SELECT * FROM t1 LEFT JOIN t2 …` (`groupedJoinRangeVar`, R104). The outer
scope still sees t1 and t2 through `groupedJoinSourceBindings`. That function
mapped each inner table's columns into the subquery's output by
`SourceTableIdx == source + 1`. A derived leaf, however, publishes its output
columns at SourceTableIdx 0 (M0146-0029), so nothing matched. Every binding
then fell back to `offset + i` with offset 0, and t2.a read column 0, which is
t1.a.

## Change (internal/optimizer/planner.go)

`positionalGroupedJoinOffsets` handles the case where no binding received any
column offset. Without USING / NATURAL, `SELECT *` over a join emits each
table's columns in FROM order, so table k starts at the sum of the earlier
tables' widths. It applies only when those widths add up to the output exactly.

## Verification

- The filed repro, and the same shape with LEFT/FULL, INNER/FULL, LEFT/LEFT,
  `t2.*` and `*`, match PG 18.3.
- `TestPort_ParenthesizedJoinColumns` compares six of these with the PG 18.3
  arm and fails on HEAD's sources.
- Regress against a HEAD binary, 13 cases: partition_join 1871→1779 and join
  2769→2725, measured twice each with a 600 s case timeout (join times out
  intermittently on both binaries); nothing else changed.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep (99/99 plan shapes the same),
  TPC-H acceptance arm (values identical), TPC-DS fire set (99/99 match, no
  plan changed).

## Left open

The synthetic-subquery representation still mishandles these forms (filed):

- M0150-0062: a USING / NATURAL join inside the parentheses. `SELECT *` merges
  the USING columns and drops the right side's copy, so the positional map does
  not apply, and t2.col values are still wrong.
- M0150-0063:
  - a parenthesized join nested in parentheses, or on the right side of a join,
    is rejected (`column "a" does not exist` / `missing FROM-clause entry`);
  - an aliased group with a column list accepts an ambiguous reference that PG
    rejects.

Update 2026-12-22 (postgres_fdw with goopg as the remote server writes every
join in parentheses): M0150-0063's first item is solved. `NewFromExpr` puts a
group that is the base of a join into the chain, since parentheses there mean
nothing, and `groupedJoinBindings` names the tables of a group on the right
side of a join, in UPDATE's FROM and in DELETE's USING, nested ones too; it
replaces `positionalGroupedJoinOffsets`. A right-side group is still planned as
a subquery: conditions are not pushed into it and its joins are not reordered
with the outer ones. A right-side group with USING or NATURAL inside
(M0150-0062) remains open. Tests: `TestPort_OuterJoinScope`,
`TestPort_PostgresFdwRemote`.

PG keeps a JoinExpr in the jointree instead of a subquery; porting that
representation is the full fix. Recorded in the deferral ledger.
