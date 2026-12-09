# Harness: item-10 hold and fix_plan task order

Status: accepted
Date: 2026-12-09
Supersedes: none

## Owner decisions

Three owner decisions on 2026-12-09 change the Ralph loop's selection and
plan-file discipline:

1. **M0148 is HELD.** M0148 is removed from the item-10 fallback chain and
   listed under `FROZEN-PREFIXES: M0148` in the `## Current Priority` banner.
   The lineage guard is a commit-time check: it refuses to re-status, give
   children to, or reopen an M0148 task. The banner's HELD rule (S6) is what
   makes M0148 non-selectable. An M0149 task or descendant that names M0148 as
   a prerequisite is parked `[!] blocked-on M0148 (held)` and skipped; the
   dependency never authorizes selecting M0148. While any open M0149 task
   remains, the loop does not advance to M0148 or a later milestone. If
   every open M0149 task is a detour or owner-held, the loop reports BLOCKED
   with the `id(gate)` list instead of falling through.
2. **S9 census is not a per-fix gate.** S9 is a parity-campaign replenishment
   pass. When the loop selects item 10 (M0149 or later), it skips S9 entirely:
   no `scripts/s9-census-due.sh`, no capture, no census note. The selected
   item-10 task's own gates (the G-table gates for a planner change, the
   TAP/inventory gates for an M0149 port) cover the change. S9 resumes only
   when the owner explicitly requests a census or when the item-10 campaign is
   exhausted and the loop is about to return to the parity milestones.
3. **Task families stay in ascending order.** Within each `## Mxxxx` milestone
   section, each contiguous run of top-level task blocks that share one
   milestone family (`M0149`, `M0148`, ...) is kept in ascending natural
   task-id order. A new task is inserted at its sorted position inside its
   run, never appended after a larger id. Nested child bullets stay attached to
   their parent block and move with it. **M0149's non-prefix child exception:**
   a child whose `Parent:` id is not a prefix of its own id is placed
   immediately after that parent, before the next natural-id sibling; this is
   the only exception to ascending order. The M0149 tier list in
   `docs/milestones/0149-replication-tap-port.md` is the dependency rationale,
   not the selection order. An explicit "next task" statement in the banner
   still overrides file order; otherwise file order is the tie-breaker and the
   depth-first order. A task whose entry says "found nearby", "not a proven
   <test> blocker", "not a TAP prerequisite", or names a regress/isolation
   case rather than a TAP test is a detour: it is filed, recorded in
   `Skip-rationale:`, and not selected. The loop never selects a task on the
   assumption that its blocker will be removed.

## Implementation

- `.ralph/fix_plan.md`: the banner carries the M0148 hold, the S9 item-10
  exemption, the task-order rule, `FROZEN-PREFIXES: M0148`, and the M0149
  ID-order note (ascending natural ID, non-prefix child after its parent).
  No family is listed under `QUEUE-ORDER-FAMILIES:`. The old 2026-10-29 and
  2026-11-15 OWNER DECISION blocks carry a 2026-12-09 SUPERSEDED note. The
  M0148 and M0149 section rank notes say HELD / active item-10 respectively.
- `scripts/ralph-fix-plan-order-guard.py`: `--check` reports out-of-order task
  blocks; `--sort` rewrites the file atomically. It handles escaped ids
  (`M0146\-0010a`), multi-line titles, `[X]` status, nested child blocks and
  M0149's non-prefix-child exception. The `QUEUE-ORDER-FAMILIES:` escape hatch
  remains but no family is currently listed. It only inspects `## Mxxxx`
  sections; the banner, `## M-NIGHTLY`, `## Archived ...` and prose sections
  are untouched. The `ralph-*guard*` name makes it an owner-only harness file.
- `Makefile`: new `fix-plan-order-check` target; `ralph-state-guard` runs it
  after the status/progress check.
- `.ralph/PROMPT.md` and `AGENT.md`: the loop is told to insert tasks at their
  sorted position and to skip S9 for item 10.
- `docs/milestones/0148-regress-coverage-closure.md` and
  `docs/milestones/0149-replication-tap-port.md`: the 2026-12-09 hold is
  recorded as superseding the old "enter M0148 when M0149 has no selectable
  task" text.
- One-time data fix: `M0149-0074a` moved from the M0148 section to M0149 and
  flipped to `[!]`; `M0146-0014-s9rename` moved from the M0149 section to
  M0146, immediately after its parent `M0146-0014`. M0149's top-level tasks
  were then sorted by ascending ID, with `0001j`/`0001k` after `0001g`,
  `0104` after `0006`, and `0125` after `0083`.

## Validation

- Task ids, statuses, section headings and section preambles are unchanged;
  the only status change is `M0149-0074a` `[ ]` → `[!]`, and the only section
  moves are `M0149-0074a` and `M0146-0014-s9rename`. The M0149 sort itself is
  a pure permutation: 823 task ids/statuses are unchanged and only the order
  changed.
- The M0149 top-level order is ascending natural ID, with the non-prefix
  children placed immediately after their parents; the nine re-port tasks
  sort after `M0149-0074`. The tier list in the milestone doc is the
  dependency rationale, not the selection order.
- `python3 scripts/ralph-fix-plan-order-guard.py --check .ralph/fix_plan.md`
  passes; an adversarial swap fixture is rejected with a line number.
- `python3 scripts/ralph-lineage-guard.py` passes. With the new file as the
  baseline, flipping an M0148 task or adding a new M0148 child is rejected by
  Rule C (`frozen prefix M0148`).
- The running Ralph loop was stopped before the final edit. The commit is a
  seven-path pathspec commit; it excludes the loop's already-staged WIP
  (`ci/logs/*`, `internal/*`, `scripts/s9-census-due.sh`).

## References

- `.ralph/fix_plan.md` `## Current Priority` banner, selection rules S1/S6/S7/S9
  and item 10.
- `.ralph/PROMPT.md` Key Principles and Working Set Carry.
- `AGENT.md` Loop discipline and Plan-parity harness.
- `scripts/ralph-lineage-guard.py` (Rule C frozen prefixes).
- `docs/milestones/0149-replication-tap-port.md` (tier list is dependency
  rationale).
