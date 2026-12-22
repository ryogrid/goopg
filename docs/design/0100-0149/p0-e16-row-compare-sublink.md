# A row compared with a multi-column sub-SELECT (P0-E16)

Status: done 2026-12-16.

## Problem

`(a, b) OP (SELECT x, y …)` failed on goopg. The planner resolved the
sub-SELECT as an ordinary scalar subquery, so execution stopped with
`scalar subquery returned 2 columns, expected 1` (42601). The older special
case for `ROW(a, b) = (SELECT …)` (M0097-0020) built and ran the inner plan
itself with the pre-lowering outer-row push. A correlated sub-SELECT is now
lowered to PARAM_EXEC slots, so that form failed with
`SubPlan parameter $0 read before assignment`. EXPLAIN printed
`(ROW(k, (pad * 100)) = (SubPlan 1))` where PG prints the element-wise test.

## What PG does

- `transformAExprOp` (parse_expr.c) turns an EXPR sublink on the right of an
  operator into a ROWCOMPARE_SUBLINK when the left side is a RowExpr.
- `transformSubLink` checks the widths: "subquery has too many columns" /
  "subquery has too few columns" (42601, at the operator).
- It also builds the test expression with `make_row_comparison_op` against
  the sub-SELECT's output Params:
  - `=` is the AND of the element `=`s;
  - `<>` is the OR of the element `<>`s;
  - `<`, `<=`, `>`, `>=` build a RowCompareExpr;
  - a one-element row builds a plain operator.
- `make_subplan` (subselect.c) plans it as an InitPlan when it is
  uncorrelated and as a SubPlan otherwise.
- `ExecScanSubPlan` (nodeSubplan.c): no row gives NULL, and a second row
  raises 21000 "more than one row returned by a subquery used as an
  expression".

## Design

- **Planner** (`internal/optimizer/rowcomparesublink.go`):
  `markRowCompareSublink` runs in the three BinaryOp arms of resolveExpr,
  resolveExprAfterAggregate and resolveExprAfterWindow. It runs right after
  the operands resolve and before any operand coercion.
  - It checks the width against the sub-SELECT's non-resjunk output columns.
  - It sets `SubqueryExpr.RowCompare`.
  - The operands are returned uncoerced, because the comparison is per
    element. The name/money/enum coercions would otherwise wrap the
    sub-SELECT in a cast to the row's type.
- **Parallel**: `InitPlanEvaluatedByLeader` refuses a RowCompare sublink. The
  leader's initplan hand-off carries one Datum per sublink, not a row, so the
  qual stays parallel-restricted.
- **Executor** (`internal/executor/rowcompare_sublink.go`):
  - `evalRowSublinkRow` is evalSubquery's row twin. It uses the same
    `bindSubPlanParams` for a lowered sublink, the same outer-row push
    otherwise, the same Stage-9 operator handle (`acquireSubPlanOp`), and the
    same result cache, with the whole row stored (an empty row means "no
    row"). The row's values are copied off the scan arena (`ownComputedValue`).
  - `evalRowCompareSublink` applies `make_row_comparison_op` semantics:
    - `=` / `<>`: a decided pair wins over a NULL pair;
    - ordering operators: the first unequal pair decides, and a NULL pair
      met first gives NULL.
  - The compiled-expression fast path hands the node to the interpreted
    evaluator (ExprAdapter), as it does for the other row-comparison forms.
- **EXPLAIN** (`formatRowCompareSublink`): prints the test expression over
  `(SubPlan N).colI` / `(InitPlan N).colI`. A correlated SubPlan's test is
  wrapped in one more pair of parentheses (ruleutils.c, T_SubPlan).

## Verification

- `TestPort_RowCompareSublink` (PG 18.3 arm; fails on HEAD) covers:
  - all six operators, correlated and uncorrelated;
  - the `ROW()` spelling;
  - NULL elements and the empty result;
  - a sub-SELECT with an ORDER BY resjunk column;
  - text elements;
  - the 21000 and width errors;
  - four EXPLAIN shapes.
- Regress subselect 839 → 824, measured after test\_setup and create\_index.
  The other 10 cases checked against a HEAD build did not move.

## Not done

- A ROWCOMPARE sublink under a Gather stays above it. PG passes the
  initplan's output Params to the workers.
- The reversed spelling `(SELECT …) = ROW(…)` still uses the M0097-0020
  path. PG rejects it ("subquery must return only one column").
- A row constructor in HAVING is rejected before it reaches this code
  (`unsupported expression *parser.RowExpr`, M0150-0080).
