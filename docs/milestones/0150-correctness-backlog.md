# M0150 — Correctness backlog

**Filed:** 2026-12-12 (owner decision)
**Status:** item-10 milestone, after M0149 and M0095/M0110.

Defects found while porting TAP tests (mostly M0149) that are not proven
blockers of the test. They used to stay open under M0149, where they could be
neither selected nor passed, and the loop stalled.

- New findings: `M0150-NNNN`, `Parent: none`, `Origin: <task-id>`.
- Moved tasks keep their `M0149-` ids. Tasks whose parent did not move were
  re-parented to `none` with `Origin:`; this resets their lineage budget, as an
  owner re-pin does.
- Take the first open task in file order. S2 rules apply as elsewhere.
