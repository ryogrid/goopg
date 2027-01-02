# Working Set — loop end 2027-01-02 (82)

- Task: M0150-0165 — DONE 3a828a2fc (pushed): WITH RECURSIVE … SEARCH DEPTH/BREADTH FIRST + CYCLE.
- Files: grammar/pg_grammar.y (opt_search_clause/opt_cycle_clause; with_clause actions call RewriteSearchCycle),
  internal/parser/search_cycle.go (new), internal/parser/ast.go (CTESearchClause/CTECycleClause),
  internal/parser/dispatch.go withFollowerRouted (skips the clauses — they had sent WITH to the legacy parser),
  internal/testport/cte_search_cycle_test.go.
- Key symbols: RewriteSearchCycle, rewriteSearchCycleCTE, expandCTEStars, topLevelRangeVars, literalTypeName.
- Findings: goopg chains A UNION B UNION C to the RIGHT (Right=B, B.SetOp=C); Parenthesized tells PG's
  left-side vs right-side set op. A rewritten AST must also fill FromExprs (not just From) or the CTE
  self-reference is not found ("relation r does not exist").
- Anomaly-free; but note: tmp/pg44 (real PG on :5535, pid 3592793, 7h old, not started by this loop) got a
  stray regress test_setup + 8 cases run against it by mistake (port clash). Scratch only; left running.
- Next step: TAP-close priority (banner item 10). M0149 has no selectable task (11 held on owner
  architecture / held M0148); M0110-0001 is re-opened — take its open children in order:
  M0110-0001j, then 0001k, then 0001m, then the 0001 close-out (002_pg_dump). Nearby findings
  that are not proven necessary to close the ancestor task go only to .ralph/deferral_ledger.md.
  After no selectable TAP task remains: M0147, then M0134 regress digestion in file order.
- Check ci/logs/action-items.md for a new nightly run first (current one is 20270102-000001, all items closed).
- Top-residual: M0150-0193 (view deparse of SEARCH/CYCLE), M0150-0194 (EXPLAIN const folding / "*DEPTH*").
- Skip-rationale: items 0-9 open tasks — M0146-0014(channel), M0146-0042(below-item-10),
  M0146-0012b(below-item-10), M0146-0067(below-item-10), M0146-0175(below-item-10),
  M0146-0243(below-item-10), M0146-0007(below-item-10), M0146-0010a(owner-held),
  M0146-0035(owner-held), M0140-0007(owner-held), M0142-0005(owner-held),
  M0142-0008a-3/0008c-*(owner-parked), M0146-0162a/b(owner-placement).
- Gates run: regress A/B (with 605->190, 7 other cases unchanged); TestPort_CTESearchCycle PASS; parser pkg PASS;
  units PASS; tpch-spotcheck PASS; tpcds-sf025 PASS; pgbench smoke PASS (hook). Inventory updated (with 190).
- In-flight: none. Servers stopped (p65, rb65, ra65, scratch pg46).
