package optimizer

// Join-tree LAYOUT and SEARCH-BOUNDARY translation.
//
// This file was `bushy.go` until M0127-P6.3 (2026-08-07), when the old
// subset-bitmask join DP it was named for was deleted (leftdeep-joins 08 §4).
// What survived the deletion is not the enumerator but the coordinate
// machinery that sat beside it: the pos-map family that translates a rewritten
// join tree's column indices back into the coordinates its parents were
// resolved in, and the by-NAME re-resolvers that repair a layout no index can
// address any more.
//
// The rename is the point. Everything here answers ONE question — "the tree
// below me is not the tree my ColumnRefs were numbered against; what is the
// map?" — and none of it enumerates a join order. The enumerator is
// `joinSearchOneLevel` (joinsearchlevel.go) behind the seam in
// joinsearchseam.go.
//
// # Why this family is still here at all
//
// 08 §4 splits the layout/remap machinery in two and deletes only one half.
// The per-subset half (`dpEntry.layout`, `remapKeyToLayout`,
// `mergeSubsetLayouts`) died with the DP: under the canonical relid-ordered
// layout of 02 §3 a joinrel's column order is a pure function of its relset,
// so no enumeration-time layout state survives to be merged.
//
// The SEARCH-BOUNDARY half — `buildBindingsPosMap` and `applyJoinTreePosMap` —
// was held back until the 03 §10 boundary map was proven in production. C-20b
// took that measurement (take3 08 §9.2, 2026-09-07) and the pair is GONE: over
// TPC-H (22 queries) and TPC-DS (99), on both `GOOPG_PGSHAPED_DP` arms, the
// three passes that drove it were reached up to 408 times and moved ZERO
// ColumnRefs, and `EXPLAIN` text is byte-identical without them. The tombstone
// above `remapByPosMap` carries the table.
//
// What is left is `remapByPosMap` / `remapOuterRefsInSubplan`, a posMap APPLIER
// with no posMap builder of its own: `predp.go`'s pinned-spine re-resolution
// brings its own map. The by-NAME re-resolvers went with P16-3: derived tables
// may repeat a name, so a name cannot say which column is meant.

import "fmt"

// `scanKey` — the (table pointer, alias) pair that keyed `buildBindingsPosMap`'s
// pre/post-rewrite leaf correspondence, so that a self-join's two instances
// (`nation n1, nation n2`) did not collapse onto one entry — went with that
// function in C-20b.

// `collectMultiHashTables` + `isCanonicalKeyEquality` lived here until
// M0127-P6.2 (08 §4). They were the MultiHashJoin packer's chain detector:
// walk a left-deep all-inner hash cascade, resolve each edge's keys by column
// NAME (DFS collection order and FROM order disagree for a restructured tree),
// fail closed unless the N scans are joined by exactly N-1 keys forming a
// simple chain, then pick the widest scan as the probe. All of it died with
// the node it packed. `join_hash_keys.go` carries the surviving statement of
// the canonical-equality convention the detector relied on.

// `extraInScans` lived here until M0127-P6.2. It was the packer's admission
// guard for residual conjuncts destined for `MultiHashJoin.Filters`, and the
// fail-open that M0125-0002 commit 7 was scoped around: `allMatched` starts
// true and is only falsified from inside the callback, so a conjunct built
// entirely from kinds the pre-conversion 7-arm walker did not enumerate
// produced ZERO callbacks and was admitted on a vacuous true. The second
// result of `visitColumnRefsByName` closed it — and that inversion outlives
// this caller: `pushdown.go`'s two consumers still seed `true` and still rely
// on "the name test did not cover c" reading as NOT MATCHED.

// visitColumnRefsByName invokes fn on each named ColumnRef in e and
// reports whether the name test COVERED e — i.e. every node of e was
// enumerated, no inner-scope plan was crossed, and nothing in e reads
// row data without naming the column it reads.
//
// M0125-0002 commit 7 (the last of the series): re-based onto
// walkExprRefs, so the arm set is exprChildSlots' 32 types rather than
// this walker's historical 7. Every consumer seeds its verdict `true`
// and falsifies it only from the callback, which made an unenumerated
// kind read as "all names matched" — hence the second result. It is not
// an error signal: a caller that gets false has learned the test is not
// applicable, and each of the three call sites is a fail-CLOSED
// admission guard, so false costs an optimisation and never a wrong row.
//
// Scope policy is scopeSignal, per D3: an inner plan is neither walked
// (its indices live in another coordinate space, and its correlations
// name the parent scope) nor silently stepped over (that is exactly the
// vacuous true being removed) — it is reported, and reporting it clears
// `total`.
//
// The Visit switch names three kinds that ARE enumerated and still
// cannot be certified by a name test, because each reads row data
// without naming a column:
//
//   - a *ColumnRef whose Name is empty. Name is "for diagnostics" per
//     its own struct comment and IS empty on some construction paths;
//     the old body skipped those silently, which is the vacuous true in
//     miniature — an unnamed ref is precisely a ref the test cannot
//     check.
//   - *OuterColumnRef — names a column of a DIFFERENT scope, so
//     matching it against this subtree's scan names would be a
//     coincidence, not evidence. (Commit 2 vetoed it for the same
//     reason on the rewriting side.)
//   - *MergeWholeRowRef — the composite is materialised from ctx over
//     the whole row; no single name is testable.
//
// *CTIDExpr joins them: seqScanOp injects the scanned row's
// block/offset into its slot, so it reads the row of whichever side is
// being scanned and carries no name at all.
//
// Deliberately NOT vetoed, because they read no row column:
// *ParamRef / *ExecParamRef (bound outside the row), *TableOidExpr (a
// constant per table) and *MergeActionExpr (MERGE action state, not a
// column).
func visitColumnRefsByName(e Expr, fn func(string)) bool {
	return walkColumnRefsByName(e, fn, func(Node) bool { return false })
}

// walkColumnRefsByName is visitColumnRefsByName's body with the scope
// decision handed to the caller: scopeOK reports whether an inner plan may be
// stepped over without clearing `total`. visitColumnRefsByName never accepts
// one; the seam's residual pad check accepts an uncorrelated one
// (residualColumnRefsByName, narrowoutput.go — M0145-0008e).
func walkColumnRefsByName(e Expr, fn func(string), scopeOK func(Node) bool) bool {
	total := true
	walkExprRefs(e, scopeSignal, exprVisitor{
		Visit: func(n Expr) bool {
			switch x := n.(type) {
			case *ColumnRef:
				if x.Name == "" {
					total = false
					return true
				}
				fn(x.Name)
			case *OuterColumnRef, *CTIDExpr, *MergeWholeRowRef:
				total = false
			}
			return true
		},
		OnScope: func(plan Node) {
			if !scopeOK(plan) {
				total = false
			}
		},
		OnUnknown: func(Expr) { total = false },
	})
	return total
}

// `findScanByColName` and `rewriteMultiWayChain` lived here until M0127-P6.2
// (08 §4). `rewriteMultiWayChain` was the packing pass planSelect ran after
// join-order search: detect a chain, build the `MultiHashJoin`, OID-sort its
// tables so the packed schema matched the FROM order of the binary tree it
// replaced, then hand the node to `rewriteMHJInputsWithSingleTablePredicates`
// to promote SeqScan inputs to IndexScan. Its own guard already refused to
// pack a searched tree (`isSearchedTree`, M0127-P5.9-b) because the packer
// re-sorted the leaf layout the search had costed — the order-then-rewrite
// mismatch that regressed Q9. With the PG-shaped search as the only search,
// that guard covered every production call, so the pass was already a no-op
// before it was deleted.

// `remapColumnRefsAfterRewrite` and `remapPosMapAfterRewrite` lived here until
// C-20b (take3 08 §9.2, 2026-09-07). They were the first of the three
// post-rewrite remap passes `planSelect` ran, and by the end they mutated
// NOTHING: `remapPosMapAfterRewrite` took a `posMap func(int) int`, never read
// it, and its ~110-line body contained no assignment to any `Index` field —
// every recursive call passed `nil`. The mutation it once performed was the
// MHJ posmap, deleted with the node by M0127-P6.2; what survived the deletion
// was the tree walk around it.
//
// This is the one deletion in C-20b that needed no census: "the parameter is
// never read and the body assigns nothing" is a proof, not a measurement.
// The measured half is `buildBindingsPosMap`'s family below.

// `binaryTreePosMapOf` (dead — nothing had called it for several milestones)
// and `remapExprRefsToMHJ` (a one-line alias for `remapColumnRefsAfterRewrite`,
// kept only because callers predated the rename) were deleted by M0127-P6.2
// along with the `buildMHJPosMap` they fed.

// `remapWithBindings`, `remapTopProjection` and `remapAggExprsWithBindings`
// — the three bindings-keyed posmap passes `planSelect` ran after the legacy
// rewrites — were deleted by C-20b (take3 08 §9.2, 2026-09-07), together with
// the `buildBindingsPosMap` / `applyJoinTreePosMap` pair below that built and
// applied their map, and the `mhjPosMapOf` tombstone that named them as its
// successor.
//
// They were deleted on MEASUREMENT, to the gate C-20c failed. A census over
// TPC-H (22 queries) and TPC-DS (99), on both `GOOPG_PGSHAPED_DP` arms,
// counted every pass ENTRY, every application of a non-nil map, and every
// `ColumnRef.Index` / `OuterColumnRef.Index` the map actually MOVED:
//
//	corpus  DP  withBindings  topProjection  aggExprs  MOVES
//	TPC-H    1     46 / 38        14 / 13     32 / 25    0
//	TPC-H    0     46 / 19        11 /  7     32 / 12    0
//	TPC-DS   1    408 / 101      134 / 47    214 / 54    0
//	TPC-DS   0    408 / 292      194 / 106   214 / 186   0
//
// (entries / applications). The passes ran constantly and moved nothing, and
// `EXPLAIN` text over both corpora is BYTE-IDENTICAL with them removed on all
// four arms. The single move observed anywhere was one index under
// `TestSAOPMultiTableRewriteMoves`, a test that explicitly selects the legacy
// enumerator; it passes unchanged without the pass.
//
// Why they were still running at all: each existed to repair a tree that a
// LATER pass had reordered in place — the subset-bitmask DP and the MHJ
// packer. Both were deleted at M0127-P6.2/P6.3, and the PG-shaped search that
// replaced them answers the question in the opposite direction: every
// `createPlan` arm translates its own clauses onto its own merged row as it
// builds it (P5.5-e-i), and the boundary republishes the root in pre-search
// binding order (P5.5-f-i), so there is nothing left behind to correct. The
// searched subtree was already opaque to all three (`isSearchedTree`,
// searchedtree.go). What the census adds is that the LEGACY arm has nothing
// to correct either.
//
// What did NOT go: `remapByPosMap` and `remapOuterRefsInSubplan` below stay —
// `predp.go`'s pinned-spine re-resolution is a live caller with a map of its
// own.

// visitColumnRefs invokes fn on every same-scope *ColumnRef in e.
//
// M0125-0002 commit 3: built on walkExprRefs / exprChildSlots instead
// of its own 7-of-32 type switch. Child structure comes from the
// primitive, so a ColumnRef under IS NULL, a cast, a row constructor,
// an IN-list element or a subquery node's PARAM_EXEC Args — all
// silently skipped by the old arms — is now visited (RC-1a).
//
// Scope policy: scopeIgnore. The callers ask for SAME-SCOPE
// indices; an inner plan's ColumnRefs live in the subplan's own
// coordinate space and an *OuterColumnRef names a scope above this
// one, so neither is handed to fn (both were the old walker's
// documented declines, preserved — see visit_refs_arms_test.go). A
// subquery node's Args are same-scope slots (evaluated against the
// current outer row) and ARE visited.
//
// An unenumerated type panics, matching PG's
// expression_tree_walker_impl (nodeFuncs.c:2667); a silent skip is the
// RC-1a defect this conversion exists to remove.
func visitColumnRefs(e Expr, fn func(Expr)) {
	walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(x Expr) bool {
			if cr, ok := x.(*ColumnRef); ok {
				fn(cr)
			}
			return true
		},
		OnUnknown: func(x Expr) {
			panic(fmt.Sprintf("visitColumnRefs: unrecognized expression type %T — teach "+
				"exprChildSlots (exprwalk.go) about it; a silent skip "+
				"loses a column reference", x))
		},
	})
}
