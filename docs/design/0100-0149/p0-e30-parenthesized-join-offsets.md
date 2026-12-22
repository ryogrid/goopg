# A parenthesized join keeps its offsets in the enclosing FROM list (P0-E30)

Status: done 2026-12-16.

## Problem

    select t1.a, t1.c, t2.b, t2.c
      from (r1 t1 join r2 t2 on t1.a = t2.b) left join r3 t3 on (t1.a = (t3.a + t3.b)/2)
     where t1.b = 0

returned t1.b in t2.b's place. P0-E29's positional map, which places each
inner table at its own offset within the parenthesized join's synthetic
subquery, already fixes this repro. Probing the same family turned up two more
defects in how the group's tables (`groupedJoinSourceBindings`) sit in the
enclosing scope:

1. **Source indexes.** The group's tables were numbered 1..n, while the
   enclosing FROM list numbered only the group itself and gave the next item
   the following index. A later table (t3) therefore shared t2's source index,
   and EXPLAIN printed `Hash Cond: (t1.a = ((t2.a + t2.b) / 2))` for t3's
   columns.
2. **Offsets.** `bindingColumnOffset` returned a table's position inside the
   group (`columnOffsets`) without the group's own offset in the enclosing row.
   With another item before the group, every column of the group read the
   wrong cell. For example, `r3 x, (r1 t1 join r2 t2 …) left join r3 t3 …`
   returned `0|0|150` where PG returns `150|150|150`. Whole-row references to a
   group's table used `b.offset + i` and ignored the mapping altogether.

## Changes (internal/optimizer/planner.go)

- `planFromItem`: the group's tables take source indexes starting at the
  group's own, and the next FROM item starts after them.
- `bindingColumnOffset` adds the binding's offset to a mapped position.
- `resolveWholeRowAt` uses `bindingColumnOffset`.

## Verification

- `TestPort_ParenthesizedJoinAfterOtherItems` covers:
  - the filed repro;
  - t2 and t3 columns together;
  - a FULL JOIN aggregate;
  - a comma item before the group;
  - a whole-row reference to a group table;
  - EXPLAIN naming t3's columns.

  It matches the PG 18.3 arm, and its value checks and the EXPLAIN check fail
  on HEAD's sources.
- Regress against a HEAD binary, 11 cases: partition_join 1779→1775; nothing
  else changed.
- Gates: units, tpch-spotcheck, tpcds-sf025 sweep (99/99 plan shapes the same),
  TPC-H acceptance arm (values identical), TPC-DS fire set (99/99 match, no
  plan changed).

## Left open

- The WHERE qual on t1 still stays on the outer join (`Hash Left Join …
  Filter: (t1.b = 0)`); PG pushes it into t1's scan. The synthetic subquery
  fences the qual. The result is right; the plan differs. Recorded in the
  deferral ledger.
- A parenthesized join on the right side of an explicit JOIN is still
  rejected (M0150-0063).
