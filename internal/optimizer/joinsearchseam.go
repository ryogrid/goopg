package optimizer

// M0127-P5.9-b — the `planSelect` seam: the one place the PG-shaped join search
// is asked to plan a real statement, and the one place it is decided what the
// search did NOT consume.
//
// PG oracle: `query_planner` (planner.c:1276) assembles the base rels, hands
// `root->parse->jointree->fromlist` to `make_rel_from_joinlist`
// (allpaths.c:3352), and `root->tuple_fraction` — set by `preprocess_limit`
// before any rel exists — travels with it. Design: leftdeep-joins 03 §6.2 (the
// consumer), 03 §10 (the boundary the spliced subtree publishes), 08 §2 (the
// `GOOPG_PGSHAPED_DP` stage) and 08 §3 (the coexistence rules this file's skips
// implement).
//
// # What was missing
//
// P5.9-a gave the joinlist a consumer and P5.1-P5.8 gave that consumer
// everything it searches with, but no production caller existed: every arm of
// the new search was reachable only from a unit test. This file is that caller,
// and it answers the three questions the recursion deliberately does not.
//
// ## 1. Which statements enter the search
//
// The search wants ONE leaf per FROM binding, in binding order, with no
// execution-time dependency between them. `extractSearchLeaves` over the
// pre-search chain supplies exactly that — including the subquery / VALUES /
// function-scan leaves the old DP's whitelist refused (joinsearch.go:20), which
// is the leaf-whitelist gap closing at the seam rather than only in principle.
//
// M0127-P5.9-r: it walks the INNER links too, not only the CROSS ones a
// comma-FROM list produces, and that is what makes an explicit `JOIN … ON`
// reorderable at all. Before it, `extractScans` (bushy.go) descended
// `JoinTypeCross` and nothing else, so an explicit JOIN arrived as ONE node for
// N bindings, the leaf count disagreed with the binding count, and the seam
// declined the whole statement before `ctx.joinlist` was ever consulted — with
// the (now retired, take3 C-06) `GOOPG_PGSHAPED_COLLAPSE` on OR off, which is
// why the collapse flip was measured as a no-go about a flag that could not
// move a plan (09 §3.18).
// Upstream has no such restriction: `deconstruct_recurse` (initsplan.c:1250)
// walks the `JoinExpr` chain and `distribute_qual_to_rels` puts each `ON` qual
// into the enclosing problem's clause list, which is exactly what the walk's
// third return value carries here.
//
// An `ON` qual may be routed that way only because the link is INNER: an inner
// join's qual is semantically a `WHERE` qual, so a conjunct the search does not
// place is still correct in the residual `Filter` above the searched tree. That
// equivalence is the whole licence for this, and it is why the walk descends
// INNER and CROSS and stops at every other join type.
//
// M0127-P5.9-s: an outer link no longer declines the statement — it is PEELED.
// `splitOuterSpine` takes the pinned outer links off the top of the chain, the
// search plans the INNER PREFIX below them, and the links are spliced back above
// the searched subtree unchanged. That is the shape the corpus actually has:
// all 12 of TPC-DS's explicit-JOIN queries contain an outer join and none is
// INNER-only (P5.9-r's `TestNoCorpusQueryHasAnInnerOnlyJoinChain`), so before the
// peel the INNER walk had nothing to walk — Q72's nine-way inner prefix was
// declined for the two `left outer join`s stacked on top of it. The peel is the
// same division `runJoinSearchBelowPinned` (predp.go) makes for the semi/anti
// spine, and it is bounded the same way: only LEFT links may be peeled, because
// the prefix is the link's left side and the seam pushes conjuncts INTO it (see
// `splitOuterSpine`).
//
// C-04a/b/c: an outer link is no longer peeled at all on the shapes those
// slices admit. LEFT (C-04a) and RIGHT (C-04b, recorded as the LEFT join it
// reduces to) enter the flattened chain as LINKS of the search problem, and
// C-04c removed the last positional restriction — a link below an INNER one,
// or on a non-first comma FROM item, is admitted by the same per-link
// machinery. `splitOuterSpine` still exists for what remains pinned — since
// C-06 retired `GOOPG_PGSHAPED_COLLAPSE`, that is FULL and nothing else.
//
// Four shapes are declined and each decline is a correctness statement, not a
// tuning knob:
//
//   - a chain carrying a join type the search has no jointype-aware producer
//     for: FULL. `extractSearchLeaves` stops at it and returns that node as a
//     leaf, so the leaf count disagrees with the prefix's relation count and
//     the statement falls back to the syntactic shape. `makeRelFromJoinlist`
//     declines it a second time, from the joinlist side (P5.9-s), so a shape
//     that slipped past the walk cannot be planned as an inner join by
//     accident;
//   - an outer link inside ANOTHER outer link's nullable side. C-04c admitted
//     this shape, measured it, and put the decline back: `(a LEFT JOIN b)
//     RIGHT JOIN c` returned rows PG does not, because
//     `buildJoinRelRestrictList` re-applied (until P16-5; the shape has not
//     been tried again since) the LOWER link's own `ON` clause at
//     the upper join as an outer-join filter clause — its relids are a subset
//     of the upper SJI's nullable hand, and goopg re-scans one flat clause list
//     per pair where upstream removes an applied clause from the per-rel
//     `joininfo` lists. The clause then filters the rows the upper join exists
//     to null-extend. Ledger `c04c-nested-outer-refilters-lower-on-qual`;
//   - an INNER link's `ON` conjunct that reaches the NULLABLE side of an
//     admitted outer link BELOW it. An inner qual may be placed anywhere at or
//     above its OWN join, and until C-04c every admitted inner link sat below
//     every admitted outer one, so that licence implied "at or above every
//     outer link" for free. It does not once an outer link can sit below an
//     inner one: `partitionConjunctsForJoinPlanning` has no nullable-side
//     guard, so a single-relation conjunct becomes a leaf-local filter
//     evaluated below the join that produces the NULLs, and a spanning one can
//     be placed at a join inside the nullable side. Upstream's answer is
//     `check_outerjoin_delay`'s `required_relids` widening, which goopg's
//     `restrictInfo` has no field for; holding the conjunct above instead
//     would remove the only join clause between two halves of the problem, a
//     cross product where the statement wrote a join. So the shape declines —
//     which is exactly its pre-C-04c verdict — and the widening is ledgered;
//   - an `ON` qual the seam cannot re-base into the statement's coordinates.
//     `planFromItem` resolves a chain's quals in that ITEM's coordinates
//     (`mergedCtx` is built from the item's own `leftCtx`), while
//     `planFromClause` shifts only the BINDINGS when it crosses items, so a
//     non-first comma item's qual is written `base` columns low. C-04c
//     re-bases it with `rebaseChainQual`, and the reason that is safe when
//     the header's earlier judgement said it was not is the REWRITER: the
//     shift is built on `cloneExprRefs`, whose child-slot primitive a
//     build-time gate keeps exhaustive over all 32 Expr types and which
//     ABORTS on one it does not know, where `shiftColumnRefsBy` (13 arms of
//     32) answers `return e` and would leave a ColumnRef reading the wrong
//     column. A qual carrying an inner plan is declined outright — a
//     subquery's coordinate space is not this one;
//   - a LATERAL item, whose rows depend on an item to its left. The search
//     chooses an order, so admitting one would be a wrong answer, not a slow
//     one. The flattened leaf list cannot see the marker — it lives on the
//     chain node — so the chain is walked for it explicitly;
//   - bindings whose offsets do not agree with the concatenation of the leaf
//     widths. Every coordinate in the clause list is written in that one space
//     (03 §6.2), so a disagreement means the caller's map is not the map the
//     search would use.
//
// What the joinlist does with an admitted chain is the deconstruction's
// business, not this walk's: an INNER `JoinExpr` chain flattens into one
// problem and its order is searched (`joinPinned`, collapse.go). Until take3
// C-06 retired `GOOPG_PGSHAPED_COLLAPSE` the flag could instead pin each INNER
// link into its own two-member subproblem, so the written order survived and
// only the PATHS were chosen. Both regimes reached the search, which is what
// makes 03 §6's
// collapse pass a decidable question instead of a dead one.
//
// ## 2. Which conjuncts the search consumed
//
// The residual `Filter` belongs to the pre-search pipeline, so the pipeline has
// to be told what is left. The answer is NOT re-derived here: `searchConsumes`
// asks `buildRestrictInfos` — the search's own producer — whether THIS conjunct
// becomes a clause, and treats anything else as residual. That matters for the
// one shape where re-derivation would silently drop a qual: an OR-of-ANDs
// contributes its common equalities to the clause list and NOT itself
// (joinrestrict.go:171-177), so the full OR must survive in the `Filter` even
// though "it reaches two relations" is true of it. Asking the producer makes
// that fall out instead of having to be remembered.
//
// The question is asked in the FULL per-FROM-item coordinate space, not the
// per-joinlist-item space one problem uses. A conjunct spanning two FROM items
// is placed by whichever problem first has them in different items — that
// problem exists, because two distinct leaves must separate somewhere on the
// way down — so spanning two items anywhere is the same predicate as "some
// problem placed it".
//
// ## 3. What the legacy passes may still do to a searched subtree
//
// 08 §3: the qual-placement and layout passes keep running for non-searched
// shapes and must not double-fire on a searched one. P5.5-f-ii-a made the three
// posmap/reconcile passes skip a tagged root; this task adds the four that
// REWRITE a searched tree rather than renumber it (`pushPredicatesIntoCrossJoins`,
// `rewriteJoinsToNLI`, `rewriteMultiWayChain`,
// `rewriteScanInputsWithSingleTablePredicates`). The reason they cannot be left
// alone is coordinates, not taste: those passes address a join tree in the
// statement's FROM-cumulative space, while a searched tree's INTERNAL joins
// carry the search's own per-joinrel layouts and only its ROOT is republished in
// binding order (03 §10). Pushing a global-coordinate conjunct onto an internal
// searched join therefore evaluates it against the wrong columns.
//
// # The flag
//
// `GOOPG_PGSHAPED_DP` (joinsearch.go) is ON by default (flipped at
// M0127-P5.9) and this is the only production reader of it. With it off
// `tryPGShapedJoinSearch` returns `used == false` on its first line, no tree
// carries the searched tag, and the skips above are unreachable — the
// statement keeps its syntactic FROM order. (Until M0127-P6.3 the off arm
// ran the old subset-bitmask DP instead; that enumerator is deleted, 08 §4.)

import (
	"fmt"
	"os"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// tryJoinSearch is the pipeline's join-order entry point: `planSelect`
// (planner.go) and — on the legacy arm only, since M0145-0005 slice 7 —
// `runJoinSearchBelowPinned` (predp.go) call it with the
// pre-search CROSS/INNER chain and the `WHERE` predicate above it, and get back
// the tree to plan plus whatever predicate is left.
//
// It was `tryBushyDP` (bushy.go) until M0127-P6.3 deleted the old
// subset-bitmask DP (08 §4). Between M0127-P5.9 and P6.3 the function had two
// arms — the PG-shaped search first, that DP as the `GOOPG_PGSHAPED_DP=0`
// fallback — and the kill-switch's rollback story was "restores the current
// `tryBushyDP` enumerator, which is not deleted until S7". S7 is here, so the
// second arm is gone and the flag now only decides whether a join order is
// SEARCHED at all: with it off, or on a shape the seam declines, the statement
// keeps the syntactic order the FROM clause was written in (permuted at parse
// level by `reorderCommaFromByCardinality`, joinorder.go) and the downstream
// rewrites — `pushPredicatesIntoCrossJoins`, `rewriteJoinsToNLI` — do what they
// have always done to such a tree.
//
// Returning `(node, pred)` unchanged is therefore the whole fallback, and it is
// 03 §4.2's rule: a search that did not run falls back to the syntactic shape
// rather than failing the statement.
func tryJoinSearch(node Node, pred Expr, ctx *resolveContext, cat catalog.Catalog) (Node, Expr) {
	if searched, residual, used := tryPGShapedJoinSearch(node, pred, ctx, cat); used {
		return searched, residual
	}
	return node, pred
}

// tryPGShapedJoinSearch plans `node`'s FROM items with the PG-shaped join
// search and returns the searched tree plus the conjuncts of `pred` the search
// did not consume (nil when it consumed all of them).
//
// `used` is false when the search did not run or did not finish, and then
// `node`/`pred` come back untouched — which is 03 §4.2's rule that a failed
// search falls back to the syntactic shape rather than failing the statement.
func tryPGShapedJoinSearch(node Node, pred Expr, ctx *resolveContext, cat catalog.Catalog) (out Node, residual Expr, used bool) {
	// `pred == nil` is NOT a decline (M0134-0188): a FROM tree with no WHERE
	// still deserves the search — its access methods are chosen there, and
	// TPC-H Q13's `customer LEFT JOIN orders` subquery is precisely a
	// filterless statement whose customer scan must become PG's
	// `Index Only Scan using customer_pk`. `splitAnd(nil)` is an empty
	// conjunct list and every consumer below already handles it.
	if node == nil || ctx == nil {
		return node, pred, false
	}
	nrels := len(ctx.bindings)
	// The floor is one relation (E-21 Cut 1 / M0145-0005 slice 4, the only
	// value since the M0145-0008 legacy deletion). "One relation is not a
	// search" is true of the join ORDER and false of everything else:
	// upstream runs `set_base_rel_pathlists` (allpaths.c:221) BEFORE
	// `make_rel_from_joinlist` (allpaths.c:226), so the rel its
	// `levels_needed == 1` branch returns already carries its `pathlist` AND
	// its `partial_pathlist`. Declining here would leave a single-table
	// statement with no `RelOptInfo` at all — no access-method comparison
	// and no partial path for `generateUsefulGatherPaths` to read (a UNION
	// ALL appendrel member, M0145-0004, needs exactly that partial path).
	//
	// Past `maxSearchRels` the RelSet cannot address the problem at all, and
	// the joinlist's own leaf indices would exceed the clause list's bit width.
	const floor = 1
	if nrels < floor || nrels > maxSearchRels || len(ctx.joinlist) == 0 {
		traceSeamDecline("size-or-no-joinlist", nrels, len(ctx.joinlist))
		return node, pred, false
	}
	// M0145-0005 slice 1 (m0145-0005 design doc §"Slice 1"): the search
	// consumes the whole node tree and the unpeeled joinlist in one pass —
	// no outer spine is peeled. Since C-04a/b relaxed LEFT and RIGHT to
	// collapse-dependent, `joinPinned` pins only FULL (plus a LEFT/RIGHT
	// stacked over a FULL pin), and a pin the search cannot build declines
	// at `extractSearchLeaves`' leaf-count check or at
	// `makeRelFromJoinlist`'s `pinnedUnsearchable` arm — the `used=false`
	// fall-back to the syntactic tree. (The legacy pipeline's outer-spine
	// peel and splice were deleted in M0145-0008.)
	chain, jl := node, ctx.joinlist
	var ok bool
	// The prefix's own width, in FROM items. Everything below is written against
	// it rather than against `nrels`, because the spine's relations are outside
	// the problem: their columns lie beyond the prefix window, so every conjunct
	// touching one is declined by the clause producer and survives in the
	// residual `Filter` above the spine.
	nprefix := jl.nrels()
	// M0145-0005 slice 2: when the WHERE-clause pull-up ran, `jl`'s
	// trailing leaf items are the pulled bodies' own relations —
	// numbered into the joinlist by pullUpSublinksIntoJointree in
	// binding order, not walk-derived. `nReal` counts the EMITTING
	// (ctx.bindings-backed) leaf items; the pulled leaves occupy the
	// problem's LAST band [nprefix-nPulled, nprefix) — real searched
	// items with no bindings entry — and chain-extracted synthetic
	// leaves still land at-or-above nprefix in the tail. `nPulled` is
	// that trailing count.
	//
	// M0145-0005 slice 6 (jointree arm): the joinlist may ALSO carry
	// deferred chain semi/anti leaf items — real searched items that
	// emit no columns — in the band between the emitting items and the
	// pulled tail. `ctx.bindings` counts emitting leaves only, so the
	// deferred count is `nprefix - nPulled - nrels` and the
	// bindings-backed ("real") count is then exactly nrels.
	nReal := nprefix
	if pu := ctx.jtPullup; pu != nil {
		nReal -= pu.nLeaves
	}
	nPulled := nprefix - nReal
	nChain := nprefix - nPulled - nrels
	if nChain < 0 {
		traceSeamDecline("prefix-exceeds-bindings", nrels, nprefix)
		return node, pred, false
	}
	nReal = nrels
	// R41/K75: fail closed when the joinlist claims MORE relations than the
	// statement has bindings. `ctx.bindings[:nReal]` below would be an
	// index-out-of-range PANIC, and until R41 the `leaf-count` check was the
	// only thing that happened to prevent it (measured on TPC-DS Q78:
	// len(bindings)=2, nprefix=3).
	//
	// The two numbers come from SEPARATE computations — `reduceOuterJoins`
	// decides the plan tree's join types while the in-place
	// `reduceOuterJoins(s.FromExprs, …)` decides the joinlist's — so a future
	// divergence about which links became SEMI/ANTI would desynchronise the
	// numbering again. This turns that into a decline instead of a crash.
	//
	// NOT an equality check: a peeled outer spine legitimately leaves the
	// prefix narrower than the full binding list, which is the normal
	// admitted case. Pulled leaf items likewise sit past the binding
	// count — they emit no columns — so the comparison runs on `nReal`,
	// the bindings-backed count, not `nprefix`.
	if nReal < 0 || nReal > nrels {
		traceSeamDecline("prefix-exceeds-bindings", nrels, nprefix)
		return node, pred, false
	}
	if nprefix < floor {
		// An empty prefix: nothing to search. A one-relation prefix IS
		// searched (floor 1) — base-rel path generation runs and `add_path`
		// picks among seq / index / index-only, as upstream's
		// `set_base_rel_pathlists` does for every base rel (allpaths.c:221,
		// called unconditionally from `make_one_rel`).
		traceSeamDecline("prefix-size", nrels, nprefix)
		return node, pred, false
	}
	if lo, hi, okRange := jl.leafRange(); !okRange || lo != 0 || hi != nprefix {
		traceSeamDecline("prefix-not-a-prefix", nrels, nprefix)
		return node, pred, false
	}
	// Semi/Anti chain admission is unconditional (M0142-0008a-3i-plumbing-b2
	// step (iii), design doc §33.4/§34; M0145-0005 slice 2 retired the
	// `admitSemiAnti` flag — safe unconditionally at this ONE call site
	// (§32.1's finding) since the other 3 `tryJoinSearch` callers' chains
	// are always captured pre-unnest and can never contain a Semi/Anti
	// node — only Phase B's second call (`predp.go`, `chain ==
	// spineJoins[0]`, reached post-unnest) can ever hand this a tree that
	// actually has one. Phase A's own call (`chain == origChain`, captured
	// before `unnestSubqueriesInPlan` runs) stays structurally unable to
	// contain one, per §28.3's finding.
	//
	// M0145-0005 slice 3 (jointreescope.go): the
	// leaf/link record planFromItem emitted at construction time is the
	// extraction source — `extractScopeLeaves` rebuilds the identical
	// tuple from it. The `root == chain` pin keeps the node walk for any
	// chain the table was not built beside (the S5a post-unnest Phase B
	// chain, or a pre-search rewrite that grafted a different root).
	var scans []Node
	var widths []int
	var onQuals []chainOnQual
	var outerLinks []outerChainLink
	var semiAnti []semiAntiChainLink
	if ctx.jtScope != nil && ctx.jtScope.root == chain {
		scans, widths, onQuals, outerLinks, semiAnti, ok = extractScopeLeaves(ctx.jtScope, ctx.joinInfoList)
	} else {
		scans, widths, onQuals, outerLinks, semiAnti, ok = extractSearchLeaves(chain)
	}
	if !ok {
		traceSeamDecline("chain-not-flattenable", nrels, len(scans))
		return node, pred, false
	}
	// walkWidths is the walk-order leaf-width table BEFORE the pulled
	// splice — the coordinate space the walk rebased the extracted links'
	// preds and body quals into. `widths` below gains the pulled leaves
	// spliced in at [nReal, nprefix), so the chain-qual remap further down
	// must read this pre-splice table and translate leaf indexes across
	// the insertion (`remapWalkOrderFlatToSpans`'s nReal/nPulled args).
	walkWidths := append([]int(nil), widths...)
	// M0145-0005 slice 2: the jointree pipeline's pulled sublink bodies
	// are REAL leaf items — numbered into `jl` by
	// pullUpSublinksIntoJointree, occupying [nReal, nprefix) — so their
	// scans splice into the same positions here, ahead of the
	// chain-extracted synthetic tail, and every extracted leaf index
	// shifts up by nPulled. No semiAntiChainLink is built for them: the
	// joinlist carries the items, classifyPulledQuals threads the quals
	// and SJInfos once `spans` exists. On the legacy pipeline
	// ctx.jtPullup is always nil and this is a no-op.
	if ctx.jtPullup != nil && ctx.jtPullup.nLeaves > 0 {
		if !splicePulledLeaves(ctx.jtPullup, nReal, nprefix, ctx, &scans, &widths, &semiAnti, &outerLinks, &onQuals) {
			traceSeamDecline("pullup-splice", nrels, len(scans))
			return node, pred, false
		}
	}
	// §31.3 item 1 (design doc §31): with synthetic (Semi/Anti RHS) leaves
	// mixed into `scans`, the leaf count is real-FROM-items-plus-synthetic,
	// not just real-FROM-items — `nprefix` itself stays unchanged, since a
	// synthetic leaf is never a real FROM item. `semiAnti` is empty for
	// every Phase A call (`chain == origChain`, never has a Semi/Anti node)
	// and populated only for a Phase B call that actually admits one, per
	// step (iii)'s flip above.
	// M0142-0008a-3i-route-a step 2: a FLATTENED link contributes one
	// synthetic leaf per decomposed body relation, so the expected count
	// is the popcount of every link's `rhs` — not `len(semiAnti)`, which
	// counted one per link back when every RHS was one opaque leaf.
	nSynthetic := 0
	realLeafBits := RelSet(0)
	for _, lk := range semiAnti {
		if lk.realLeaf {
			// A chain-extracted link whose RHS is a real joinlist leaf
			// item (jointree arm, M0145-0005 slice 6): `nprefix` already
			// counts it — it contributes no synthetic tail leaf.
			realLeafBits |= lk.rhs
			continue
		}
		for r := lk.rhs; r != 0; r >>= 1 {
			nSynthetic += int(r & 1)
		}
	}
	// The deferred chain leaves the joinlist numbered and the ones the
	// scope extraction produced must agree leaf for leaf — the two come
	// from separate passes over the same links (deconstructJointreeScopedSJI
	// vs extractScopeLeaves), so a mismatch is a desync, never a shape.
	if realLeafBits != 0 && relLevel(realLeafBits) != nChain {
		traceSeamDecline("chain-leaf-desync", nrels, len(scans))
		return node, pred, false
	}
	if len(scans) != nprefix+nSynthetic {
		traceSeamDecline("leaf-count", nrels, len(scans))
		return node, pred, false
	}
	// c2's construction contract: every synthetic leaf occupies a TAIL
	// slot — `scans[nprefix:]` IS the synthetic set — so `jl`'s leaf
	// items (which name exactly [0,nprefix)) always resolve to real
	// leaves, `ctx.bindings[:nprefix]` pairs with them, and each
	// synthetic slot gets its own span-offset binding below. A chain
	// where a REAL leaf follows a synthetic one in walk order —
	// `web_sales ANTI web_returns JOIN date_dim`, the demoted-ANTI
	// shape — violates that: the real leaf would land in the
	// synthetic tail and take an out-of-band span binding while a
	// `jl` leaf item resolves to the synthetic leaf, and a join
	// clause referencing the synthetic leaf's span coordinate then
	// reaches createPlan on a real-only layout (Q78's panic). The
	// on-qual gates used to decline such chains before construction;
	// admitting them is real future work (leaf reorder + relset
	// remap), not a guard to relax — filed as M0145-0016 (owner
	// directive 2026-09-21); check M0145-0005 slice (a) subsumption
	// first. Unnest-produced Semi/Anti links
	// always sit at the TOP of the FROM chain, so their synthetic
	// leaves are always the tail — this declines nothing the splice
	// emits.
	syntheticBits := RelSet(0)
	for _, lk := range semiAnti {
		if lk.realLeaf {
			// Deferred-band link: `rhs` is a real joinlist leaf index —
			// already in canonical (non-synthetic) position.
			continue
		}
		syntheticBits |= lk.rhs
	}
	// M0145-0016: a chain whose synthetic leaves are NOT already the tail is
	// repaired by a stable partition rather than declined.
	leafPerm := identityLeafPerm(len(scans))
	if syntheticBits != leafRangeRelSet(nprefix, len(scans)) {
		traceSeamNotTail(syntheticBits, nprefix, len(scans))
		if nPulled != 0 {
			// Scope bound: with pulled leaves ALSO spliced in, the
			// non-synthetic set is itself two populations (emitting FROM
			// items and non-emitting pulled bodies) whose relative order the
			// splice established at `nReal`. A single stable partition does
			// not preserve that three-way split, and no corpus shape
			// exercises the combination, so it stays declined rather than
			// guessed at.
			traceSeamDecline("semianti-not-tail-with-pulled", nrels, len(scans))
			return node, pred, false
		}
		leafPerm = stableSyntheticTailPerm(syntheticBits, len(scans))
		applyLeafPerm(leafPerm, &scans, &widths, semiAnti, outerLinks, onQuals)
		syntheticBits = permuteRelSet(syntheticBits, leafPerm)
		if syntheticBits != leafRangeRelSet(nprefix, len(scans)) {
			// The partition is total by construction; a mismatch here means
			// the synthetic set and `nprefix` disagree about how many leaves
			// are real, which is a numbering desync, not a shape to plan
			// around.
			traceSeamDecline("semianti-perm-desync", nrels, len(scans))
			return node, pred, false
		}
	}
	// A flattened body can push the problem past the relset bit width even
	// when the statement's own FROM list fits — `RelSet` bits are leaf
	// indexes, so a synthetic leaf at index ≥ maxSearchRels would be
	// unrepresentable in joinIsLegal's masks.
	if len(scans) > maxSearchRels {
		traceSeamDecline("leaf-count-overflow", nrels, len(scans))
		return node, pred, false
	}
	if chainCarriesLateral(chain) {
		traceSeamDecline("lateral", nrels, len(scans))
		return node, pred, false
	}
	for i := range scans {
		if scans[i] == nil {
			traceSeamDecline("nil-leaf", nrels, len(scans))
			return node, pred, false
		}
	}
	// §31.3 items 2-3: `pgShapedOffsetChecksOK`'s synthetic-aware arithmetic
	// reduces to the old plain per-index comparison and REAL-total-width
	// spine check whenever `semiAnti` is empty (every Phase A call), and
	// exercises the numSynthetic>0 case for a Phase B call that admits one.
	// See the function's own doc comment for details.
	spans := buildLeafSpans(widths, semiAnti)
	// M0142-0008a-3i-plumbing-c20 (design doc §56): each `semiAnti[i].pred`
	// left `extractSearchLeaves`'s walk already rebased into WALK-ORDER flat
	// column offsets (leaf i's columns start at the sum of `widths[0:i]`,
	// visit order) — correct as its own coordinate space, but not the one
	// `relidsOfExpr`/`searchConsumes` read: those consult `spans`, which
	// `buildLeafSpans` just built in a DIFFERENT space that relocates every
	// synthetic (Semi/Anti RHS) leaf's span out-of-band, after the total
	// width of every REAL leaf (that function's own doc comment, item 3).
	// The two coincide only when no real leaf follows a semiAnti link's
	// opaque RHS in walk order. Q78 (TPC-DS) breaks that: the demoted ANTI
	// join (`web_sales`/`web_returns`) is immediately followed by a plain
	// `JOIN date_dim`, so `date_dim` (real, leaf 2) lands in walk order
	// between the ANTI join's own two leaves and the tree's total-real-width
	// boundary — `buildLeafSpans` gives `date_dim` the walk-order-flat span
	// the ANTI join's synthetic RHS leaf (`web_returns`) actually occupies in
	// walk-order-flat terms, so a folded `LeftKey=RightKey` conjunct whose
	// RHS operand was rebased to that walk-order-flat position resolves, via
	// `spans`, to `date_dim`'s relid instead of `web_returns`'s —
	// `semiAntiOnQualsOK` then declines it as spanning a THIRD, unrelated
	// leaf. Caught live via `GOOPG_C20DEBUG=1` on TPC-DS SF0.25 Q78 (this
	// task's own trace: `rs` for the folded eq conjunct came back spanning
	// leaves {0,2} instead of {0,1}).
	for i := range semiAnti {
		if semiAnti[i].realLeaf {
			// Scope-extracted links are rebased into leaf-span space
			// directly — the canonical emission puts every deferred leaf
			// at its joinlist position, so there is no walk-order flat
			// space to translate out of.
			continue
		}
		remapped, okRemap := remapWalkOrderFlatToSpans(semiAnti[i].pred, walkWidths, spans, nReal, nPulled, leafPerm)
		if !okRemap {
			traceSeamDecline("semianti-pred-remap", nrels, len(scans))
			return node, pred, false
		}
		semiAnti[i].pred = remapped
		// Step 2: pooled body quals ride the same walk-order-flat → spans
		// remap — they were shifted `+rightBase` into walk order beside
		// the link's own RHS leaves, which are exactly the positions the
		// remap relocates out-of-band.
		for k, q := range semiAnti[i].bodyQuals {
			rq, okQ := remapWalkOrderFlatToSpans(q, walkWidths, spans, nReal, nPulled, leafPerm)
			if !okQ {
				traceSeamDecline("semianti-bodyqual-remap", nrels, len(scans))
				return node, pred, false
			}
			semiAnti[i].bodyQuals[k] = rq
		}
	}
	// The offset oracle covers the EMITTING leaves only — pulled leaf
	// items have no ctx.bindings entry, so `pgShapedOffsetChecksOK` skips
	// everything at-or-above nReal (its `nonEmitting` argument covers
	// both pulled leaves and the extracted synthetic tail).
	bindingOffsets := make([]int, nReal)
	for i := range nReal {
		bindingOffsets[i] = ctx.bindings[i].offset
	}
	if reason, checksOK := pgShapedOffsetChecksOK(spans, leafRangeRelSet(nReal, len(scans)), bindingOffsets); !checksOK {
		if reason == "offset-disagreement" {
			traceSeamDecline(reason, nrels, len(scans))
		} else {
			traceSeamDecline(reason, nrels, nprefix)
		}
		return node, pred, false
	}

	// Same preparation the bushy DP does (bushy.go:162-196), for the same
	// reason: a relation's cardinality has to be its POST-local-filter one or
	// every join order above it is ranked on a fiction. The difference is where
	// the local quals end up — attached to the leaf BEFORE the search rather
	// than to the winning tree after it. The search's index producers already
	// expect that shape (`scanLeafFor`, createplanindex.go), and attaching
	// first removes the pointer-identity dependency `attachRelationLocalFilters`
	// has, which a searched tree cannot honour: the index arm REBUILDS a leaf
	// (P5.5-c), so a leaf matched by identity afterwards could be missed and its
	// qual lost.
	// M0127-P5.9-r: the `ON` quals of the INNER links the walk descended join
	// the `WHERE` conjuncts in ONE list, split with the same `splitAnd` and
	// partitioned by the same rule. That is upstream's shape, not a shortcut:
	// `distribute_qual_to_rels` places a qual by the relids it reads, and an
	// inner join's qual has no other property to distinguish it — which is why
	// a single-relation `ON` qual becomes a leaf-local filter here exactly as a
	// single-relation `WHERE` qual does.
	//
	// M0127-P5.9-t: unless the prefix is NULLABLE. A RIGHT link nullifies its
	// left input — the prefix — so a `WHERE` conjunct reading a prefix relation
	// is a test on null-extended rows and may not be evaluated below the join
	// that produces the NULLs. That is `check_outerjoin_delay` (initsplan.c):
	// a qual from ABOVE an outer join whose relids reach the nullable side is
	// delayed to the join itself, and here "delayed" is spelled as "held in the
	// residual `Filter` the caller puts above the spine". The prefix's OWN `ON`
	// quals are unaffected — they originate BELOW the outer join, so upstream
	// distributes them normally, and suppressing them would cost a cross
	// product rather than a wrong answer.
	//
	// C-04a §3.5: the whole-`WHERE` hold above is the SPINE's rule and only
	// ever fired on a nullable spine, which after LEFT admission means a
	// RIGHT/FULL one. The LEFT links are now INSIDE the flattened chain, so
	// their nullable sides are inside the search's coordinate window, and the
	// hold is replaced there by a PER-QUAL delay proof: a `WHERE` conjunct
	// whose relids reach the nullable side of any admitted link is delayed to
	// above the whole searched tree (upstream's `check_outerjoin_delay` rule,
	// as `delayedAboveOJ` states it — one delay verdict anywhere stops the
	// descent). Everything else distributes exactly as before.
	//
	// Without this, `partitionConjunctsForJoinPlanning` — which has no
	// nullable-side guard — would make `WHERE p.y > 5` a leaf-local filter on
	// `p` and evaluate it BELOW `t LEFT JOIN p`, keeping rows that must be
	// dropped. That is the finding-1 shape and it is load-bearing, not a
	// follow-up.
	// M0145-0003: pulled sublink conjuncts never reach this pool — their
	// semantics live in the semi/anti SJInfos and pooled quals
	// `classifyPulledQuals` emits below, so feeding them to the
	// partition would evaluate the sublink a second time beside the
	// join. On the legacy pipeline `predConjuncts` is exactly
	// `splitAnd(pred)`.
	predConjuncts := lowerClauseSublinks(splitAndExcludingPulled(pred, ctx.jtPullup), true, scans, spans, ctx)
	for i := range onQuals {
		onQuals[i].pred = combineAnd(lowerClauseSublinks(splitAnd(onQuals[i].pred), false, scans, spans, ctx))
	}
	for i := range outerLinks {
		outerLinks[i].pred = combineAnd(lowerClauseSublinks(splitAnd(outerLinks[i].pred), false, scans, spans, ctx))
	}
	var conjuncts, heldAbovePrefix []Expr
	switch {
	case len(outerLinks) == 0:
		conjuncts = predConjuncts
	default:
		var nullable RelSet
		for _, lk := range outerLinks {
			nullable |= lk.nullable
		}
		for _, c := range predConjuncts {
			rs, attributable := relidsWithSublinks(c, spans)
			// Unattributable is DELAYED, not distributed: a conjunct whose
			// relids the seam cannot see exactly is one it cannot prove does
			// not reach a nullable side. Holding it above is always correct
			// (the residual `Filter` sits above every admitted link) and only
			// ever costs a pushdown.
			if !attributable || relsOverlap(rs, nullable) {
				heldAbovePrefix = append(heldAbovePrefix, c)
				continue
			}
			conjuncts = append(conjuncts, c)
		}
	}
	// C-04c: an INNER link's `ON` conjunct that reaches the NULLABLE side of an
	// admitted outer link BELOW it declines the statement.
	//
	// The licence the file header states for an inner qual — "anywhere at or
	// above its join" — is about the qual's OWN join, and until C-04c every
	// admitted inner link sat below every admitted outer one, so that licence
	// implied "at or above every outer link" for free. It does not any more.
	// `partitionConjunctsForJoinPlanning` has no nullable-side guard, so a
	// single-relation conjunct on the nullable side becomes a leaf-local filter
	// evaluated BELOW the join that produces the NULLs (`… JOIN c ON b.y IS
	// NULL` over `a LEFT JOIN b` then selects `b` rows instead of unmatched
	// `a` rows), and a spanning one can be placed at a join inside the nullable
	// side when the search is free to build one.
	//
	// The correct answer is upstream's `required_relids` widening: the qual is
	// delayed to the lowest join covering the outer link's own hands. goopg's
	// `restrictInfo` has no such field, and holding the conjunct in the residual
	// `Filter` instead is correct but removes the only join clause between two
	// halves of the problem — a cross product where the statement wrote a join.
	// So the shape DECLINES, which is exactly the behaviour it had before C-04c
	// (the whole statement fell back to the syntactic tree), and the widening is
	// ledgered as the resume point.
	for _, q := range onQuals {
		for _, c := range splitAnd(q.pred) {
			if q.belowNullable != 0 {
				rs, attributable := relidsWithSublinks(c, spans)
				if !attributable || relsOverlap(rs, q.belowNullable) {
					traceSeamDecline("inner-on-qual-above-outer", nrels, nprefix)
					return node, pred, false
				}
			}
			conjuncts = append(conjuncts, c)
		}
	}
	// take2 P1-20: give the SEARCH the equivalence class's CONSTANTS.
	//
	// The closure had one caller — `pushPredicatesIntoCrossJoins` (pushdown.go)
	// — on the legacy path, so with GOOPG_PGSHAPED_DP on by default the
	// searched plan never saw it. Applying it here, BEFORE the conjuncts are
	// partitioned into join clauses and per-relation locals, is what lets a
	// propagated `var = const` become a relation-local restriction the search
	// pushes into a leaf.
	//
	// R51: the search takes the FULL closure, constants plus transitive
	// `a = c` (PG's `generate_join_implied_equalities`, equivclass.c) —
	// the derived clauses re-open join orders the DP otherwise cannot
	// reach (K26: `{part}|{partsupp}` on TPC-H Q9). The old deferral
	// ("reshapes plans broadly", via TestPreDPPinnedSemiKeysResolveAfterDP)
	// was re-measured in K26 §§7–9: the failure was a type-pinning test
	// helper (fixed via `nliProbeKeys`, kept), and the remaining blast
	// radius was 2 keep-assertions adjudicated against PG. Join-order may
	// still not fall — the DP must also CHOOSE PG's order (costing half,
	// K26 §9.2) — but the candidate half is now open.
	if synth := inferTransitiveEqualities(conjuncts); len(synth) > 0 {
		conjuncts = append(conjuncts, synth...)
	}
	foreign := planStateOf(cat).hasForeignLeaves()
	if foreign {
		conjuncts = foreignConstantClasses(conjuncts, scans)
	}
	// M0146-0127: the closure's own input, kept for the semijoin pass below
	// (outer ON quals join the list after this point and must stay out).
	ecInner := append([]Expr(nil), conjuncts...)
	// M0146-0005de: decide the operand order PG's equivalence classes
	// derive each inner-join equality in (before the outer ON conjuncts join
	// the list — those are not EC clauses in PG either); applied to the
	// searched tree below.
	ecWant := orientECJoinClauses(conjuncts, scans, spans, cat)
	// C-04a: an admitted outer link's `ON` conjuncts join the list only HERE,
	// after the equivalence-class constant inference has run, so the closure
	// never merges a nullable-side column into a preserved-side class (that
	// would let a WHERE constant on the preserved side be stated as a
	// PRESERVED-side restriction derived through a nullable member, or a
	// transitive equality reorder across the link).
	//
	// What IS propagated across the link is PG's `reconsider_outer_join_clauses`
	// (equivclass.c): for an ON conjunct `pres = null` whose preserved-side
	// column is equated to a constant, the nullable side gains `null = const`
	// — `deriveOuterLinkConstants` below. C-04a first withheld this as "an
	// optimisation", and the SF0.5 gate showed it is the optimisation the
	// pre-admission tree already performed (`deriveConstAcrossJoinEquality`,
	// inner_join_qual_pushdown.go, on the syntactic LEFT node the seam used to
	// peel): TPC-DS Q78's `ss LEFT JOIN ws ON ws_sold_year = ss_sold_year …
	// WHERE ss_sold_year = 1998` lost `ws_sold_year = 1998` on the nullable
	// CTE reference and, through it, `d_year = 1998` inside the CTE body —
	// `date_dim` fed the channel unfiltered, 490x larger, 15 s → timeout.
	//
	// Each conjunct must then reach a place that is AT or BELOW its link's
	// join in a way that preserves outer-join semantics, and `outerOnQualsOK`
	// proves that per conjunct before any of them is admitted (see there for
	// the two admissible destinations and why a third would be a wrong
	// answer). A failed proof declines the statement.
	var ojHeld []ojHeldQual
	if len(outerLinks) > 0 {
		// FAIL-CLOSED, and this is the guard the whole slice rests on. A
		// flattened outer link is only safe because `join_is_legal` refuses
		// every pairing that would reorder across it, and `join_is_legal`
		// knows nothing except what `ctx.joinInfoList` tells it: with an empty
		// or mismatched list every pairing looks like a plain inner join and
		// the search would emit an INNER join where the statement wrote an
		// outer one — unmatched rows silently dropped. That the production
		// caller populates the list (planner.go, `deconstructJointreeScopedSJI`)
		// is not something this seam should have to assume, so it is checked.
		if !outerLinksHaveSJInfos(outerLinks, ctx.joinInfoList) {
			traceSeamDecline("outer-link-no-sjinfo", nrels, nprefix)
			return node, pred, false
		}
		if !outerOnQualsOK(outerLinks, spans) {
			traceSeamDecline("outer-on-qual", nrels, nprefix)
			return node, pred, false
		}
		// C-04b: an INNER link's `ON` qual is normally free to land anywhere
		// at or above its join, and the residual `Filter` above the whole
		// tree is one of those places. Under a RIGHT link's nullable side it
		// is not — see `innerOnQualsBelowNullableOK`.
		if !innerOnQualsBelowNullableOK(onQuals, outerLinks, spans) {
			traceSeamDecline("inner-on-qual-under-nullable", nrels, nprefix)
			return node, pred, false
		}
		// Derived BEFORE the ON conjuncts join the list: the constants it reads
		// are then exactly the ones the closure above could see, none of which
		// sits on a nullable side (a WHERE conjunct reaching one was held
		// above, and the ON conjuncts are not in the list yet).
		derived, redundant := deriveOuterLinkConstants(outerLinks, conjuncts, spans)
		for _, lk := range outerLinks {
			for _, c := range splitAnd(lk.pred) {
				if redundant[c] {
					continue
				}
				// M0147-0053: a preserved-side-only conjunct must not join
				// `conjuncts` — `partitionConjunctsForJoinPlanningScoped`
				// would push it into the preserved scan, dropping rows the
				// join null-extends. It travels as a held outer-join qual, as
				// does one that must not go into the nullable side.
				if rs, ok := relidsOfExpr(c, spans); ok && rs != 0 && (relsSubset(rs, lk.preserved) ||
					relsSubset(rs, lk.nullable) && heldNullable(c, rs, lk, outerLinks, spans)) {
					// The search performs the link where its minimum hands meet,
					// which may be below the join of its whole sides.
					sj := outerLinkSJInfo(lk, ctx.joinInfoList)
					if sublinkReadsRow(c) || !relsSubset(rs, sj.MinLefthand|sj.MinRighthand) {
						traceSeamDecline("outer-on-qual-hand", nrels, nprefix)
						return node, pred, false
					}
					ojHeld = append(ojHeld, ojHeldQual{clause: c, scopeCols: linkScopeCols(sj.MinLefthand|sj.MinRighthand, spans)})
					continue
				}
				conjuncts = append(conjuncts, c)
			}
		}
		conjuncts = append(conjuncts, derived...)
	}
	// M0142-0008a-3i-plumbing-c5 (design doc §36, gap 5): mirrors the
	// `outerLinks` FAIL-CLOSED gate above, now that c2-c4 give the search a
	// real leaf and a real SpecialJoinInfo for every semiAnti link.
	// `semiAntiLinksHaveSJInfos` is the same safety argument as
	// `outerLinksHaveSJInfos`: `joinIsLegal` only refuses to reorder across
	// the synthetic leaf if `ctx.joinInfoList` actually carries its
	// SpecialJoinInfo (c4's contribution), so this checks the production
	// caller did populate it rather than assuming so. `semiAntiOnQualsOK`
	// is `outerOnQualsOK`'s narrower SEMI/ANTI analogue (no preserved/
	// nullable placement question, see its own doc comment) and declines
	// any link whose ON predicate the search cannot fully attribute and
	// place. Both run BEFORE the link's conjuncts join `conjuncts` below,
	// so a decline here never lets an un-placeable semiAnti clause reach
	// the search at all.
	if len(semiAnti) > 0 {
		// M0142-0008a-3i-plumbing-c6 (design doc §41, gap named by c5's §40.3/
		// §40.5): threads each semiAnti link's `*SpecialJoinInfo` into
		// `ctx.joinInfoList` itself, from the one point in the pipeline that
		// runs AFTER `unnestExistsExpr`/`existsUnnestSJInfo` builds it AND
		// after `extractSearchLeaves`'s walk (line ~1323 above) has already
		// renumbered it from the synthetic synL=1/synR=2 placeholder to real
		// leaf-index bits — `deconstructJointreeScopedSJI` (planner.go:3051)
		// cannot do this itself, since it runs on `s.FromExprs` before
		// unnesting exists (§40.3). This mirrors upstream PG's own ordering:
		// `deconstruct_jointree` (which builds `root->join_info_list`) always
		// runs AFTER `pull_up_sublinks` has already rewritten EXISTS/NOT
		// EXISTS into the jointree's semi/anti JoinExpr nodes, so PG's list
		// is populated from the SAME already-unnested tree its legality
		// checks consult — there is no second, independent pipeline to
		// desynchronise from. `joinInfoListHas` (relfromjoinlist.go:408, by
		// pointer identity) guards against a duplicate append if this seam
		// ever runs more than once against the same `ctx` for one statement.
		// A link whose source `*Join` never carried an SJInfo contributes
		// nothing here and so still correctly fails the gate below — the
		// EXISTS and both IN/NOT-IN unnesting paths all set `.SJInfo` now
		// (existsUnnestSJInfo; M0142-0008-producer's inUnnestSJInfo on
		// unnestInExpr/unnestNonCorrelatedInExpr), so the only joins left
		// without one are `JoinTypeInner` splices that never enter the
		// semiAnti arm anyway: this is real production population, not the
		// rejected "check against a list built from itself" pattern §40.3
		// already ruled out.
		for _, lk := range semiAnti {
			if lk.sjinfo != nil && !joinInfoListHas(ctx.joinInfoList, lk.sjinfo) {
				ctx.joinInfoList = append(ctx.joinInfoList, lk.sjinfo)
			}
		}
		if !semiAntiLinksHaveSJInfos(semiAnti, ctx.joinInfoList) {
			traceSeamDecline("semianti-link-no-sjinfo", nrels, nprefix)
			return node, pred, false
		}
		if !semiAntiOnQualsOK(semiAnti, spans) {
			traceSeamDecline("semianti-on-qual", nrels, nprefix)
			return node, pred, false
		}
		// Step 2: a flattened link's pooled body quals must be placeable —
		// every conjunct attributable to leaves strictly inside `rhs` and
		// consumable by the search (a body-local restriction or an
		// intra-RHS join clause). Anything else stays an opaque body, the
		// same posture `semiAntiOnQualsOK` takes for the link pred.
		for _, lk := range semiAnti {
			for _, c := range lk.bodyQuals {
				rs, attributable := relidsOfExpr(c, spans)
				if !attributable || rs == 0 || !relsSubset(rs, lk.rhs) || !searchConsumes(c, spans) {
					traceSeamDecline("semianti-body-qual", nrels, nprefix)
					return node, pred, false
				}
			}
		}
	}
	// M0142-0008a-3i-plumbing-c1 (design doc §36, gap 1): a semiAnti link's
	// correlation predicate joins `conjuncts` only HERE, mirroring `onOuter`
	// above. Every split conjunct's relids necessarily span both `lk.lhs`
	// (real leaves) and `lk.rhs` (the synthetic RHS leaf) — c2-c4 now give
	// the search a real leaf, a real SJInfo and coverage in `joinInfoList`
	// for the position, and c5's gate above has already confirmed every
	// conjunct is placeable, so this loop is no longer inert as of c5: the
	// search can now actually visit the synthetic leaf and satisfy relid
	// sets that include it.
	semiTail := len(conjuncts)
	for _, lk := range semiAnti {
		conjuncts = append(conjuncts, splitAnd(lk.pred)...)
		// Step 2: the flattened body's own quals join the same stream —
		// relids ⊆ `rhs` (checked above), so they land either as
		// leaf-local filters or as intra-RHS join clauses, exactly what
		// `distribute_qual_to_rels` does inside PG's pulled-up RHS.
		conjuncts = append(conjuncts, lk.bodyQuals...)
	}
	// M0145-0005 slice 2: the pulled bodies' quals join the pool here —
	// the same point the extracted links' predicates did above.
	// classifyPulledQuals rebases each pulled body's bound quals into
	// problem space and classifies them exactly distribute_qual_to_rels
	// would: spanning correlation conjuncts and body-local conjuncts
	// into `conjuncts` itself, SEMI-only outer-local hoists into
	// `pu.outerQuals` (appended below — the partition lands them on the
	// emitting leaves they read, exactly like a WHERE conjunct of the
	// parent itself). It also appends each body's SpecialJoinInfo to
	// `ctx.joinInfoList` — the pulled leaves are real joinlist members
	// constrained by a real hand, so no link record survives. Already
	// in problem space, so no remap.
	if pu := ctx.jtPullup; pu != nil && pu.nLeaves > 0 {
		if !classifyPulledQuals(pu, nReal, spans, ctx, &conjuncts) {
			traceSeamDecline("pullup-classify", nrels, len(scans))
			return node, pred, false
		}
		// check_outerjoin_delay holds for them as for the WHERE conjuncts.
		var nullable RelSet
		for _, lk := range outerLinks {
			nullable |= lk.nullable
		}
		for _, c := range pu.outerQuals {
			if rs, ok := relidsWithSublinks(c, spans); !ok || relsOverlap(rs, nullable) {
				heldAbovePrefix = append(heldAbovePrefix, c)
			} else {
				conjuncts = append(conjuncts, c)
			}
		}
	}
	// M0146-0127: a semijoin's equalities are equivalence-class members in
	// PG (distribute_qual_to_rels: no nullable side, so maybe_equivalence),
	// so the class also equates the RHS to the LHS's other members. See
	// semiecderive.go for where the derived clauses may apply.
	var outerNullable RelSet
	for _, lk := range outerLinks {
		outerNullable |= lk.nullable
	}
	semiDerivedList, semiDerived := semiRHSImpliedEqualities(ecInner, conjuncts[semiTail:], spans, ctx.joinInfoList, outerNullable)
	conjuncts = append(conjuncts, semiDerivedList...)
	searchConjuncts, locals := partitionConjunctsForJoinPlanningScoped(conjuncts, spans, ctx.scalarSublinkBody)
	// M0146-0005 slice 4: PG's extract_restriction_or_clauses — redundant
	// base restrictions derived from join OR clauses, before the leaves are
	// sized below (orclauses.go).
	orClauseSelDivisor := extractRestrictionOrClauses(searchConjuncts, spans, ctx.bindings[:nReal], scans[:nReal], immovableRels(outerLinks, ctx.joinInfoList), &locals, cat)
	// M0142-0008a-3i-plumbing-c2 (design doc §36, gaps 2-3): `leaves`/
	// `relInfos`/the bindings handed to the search all grow from `nprefix` to
	// `nprefix+len(semiAnti)` — one extra slot per synthetic Semi/Anti RHS
	// leaf, at the SAME walk position `extractSearchLeaves` gave it
	// (`scans[nprefix:]`, in `semiAnti` order — both are appended in the same
	// walk step, so position `nprefix+k` is `semiAnti[k]`'s own leaf).
	// M0142-0008a-3i-route-a step 2: a flattened link contributes one
	// synthetic leaf per decomposed body relation — `nSynthetic` above —
	// so the count is `nprefix+nSynthetic` (== `len(scans)`), not
	// `nprefix+len(semiAnti)`.
	nleaves := nprefix + nSynthetic
	leaves := make([]Node, nleaves)
	relInfos := make([]baseRelInfo, nleaves)
	bindings := make([]rangeBinding, nleaves)
	copy(bindings, ctx.bindings[:nReal])
	for i, preds := range locals.byBinding {
		at := rangeBinding{offset: spans[i].lo}
		local := make([]Expr, len(preds))
		for n, p := range preds {
			local[n] = localizeExprToLeaf(p, at)
		}
		scans[i] = pruneAppendRel(scans[i], local, cat, ctx.settings)
	}
	for i := range nReal {
		scans[i] = excludeLeaf(scans[i], locals.byBinding[i], rangeBinding{offset: spans[i].lo}, cat, ctx.settings.ConstraintExclusion)
	}
	for i, b := range ctx.bindings[:nReal] {
		leaves[i] = scans[i]
		var local Expr
		if preds := locals.byBinding[i]; len(preds) > 0 {
			// M0146-0005x — the HAVING arm of PG's subquery_push_qual
			// (allpaths.c): restriction conjuncts on a derived-table leaf
			// sink below the SubqueryScan label into a Filter on its
			// aggregate, so a fully-pushed leaf renders the bare aggregate
			// (the M0146-0005w strip then applies) instead of
			// `Subquery Scan on <alias> + Filter` (TPC-DS Q34/Q73). Leaves
			// under an outer link's nullable side are declined: their leaf
			// locals can be ON-qual-derived, which upstream keeps in
			// joininfo, never in baserestrictinfo. Whatever does not push
			// keeps the ordinary leaf Filter — nothing is dropped.
			if ss, isSub := scans[i].(*SubqueryScan); isSub {
				nullable := false
				for _, lk := range outerLinks {
					if relsSubset(leafRangeRelSet(i, i+1), lk.nullable) {
						nullable = true
						break
					}
				}
				if !nullable {
					if wrapped, kept, pushed := pushQualsIntoSubqueryLeaf(ss, preds, b, cat); pushed {
						if dpTraceEnabled() {
							fmt.Fprintf(os.Stderr, "%s subqpush leaf=%d pushed=%d kept=%d\n", traceTag, i, len(preds)-len(kept), len(kept))
						}
						scans[i] = wrapped
						leaves[i] = wrapped
						preds = kept
						if len(kept) == 0 {
							delete(locals.byBinding, i)
						} else {
							locals.byBinding[i] = kept
						}
					}
				}
			}
			if len(preds) > 0 {
				local = combineAnd(preds)
				localized := make([]Expr, 0, len(preds))
				for _, p := range preds {
					localized = append(localized, localizeExprToLeaf(p, b))
				}
				leaves[i] = &Filter{Child: scans[i], Predicate: combineAnd(localized), LeafLocal: true}
			}
		}
		relInfos[i] = estimateBaseRelInfo(b, scans[i], local)
		relInfos[i].bindingIdx = i
		// Tier 3 of `bushySeedRowCounts`' ladder (bushy.go), which
		// `estimateBaseRelInfo` does not apply for itself — and, since
		// M0127-P5.6's re-evaluation of M0125-0003 stage 3, in upstream's own
		// order: the block-derived count is the PRE-filter `tuples` and the
		// local-filter selectivity is re-applied on top of it, exactly as
		// `estimate_rel_size` feeds `set_baserel_size_estimates`. It reads the
		// same reliability gate `estimateBaseRelInfo` does, so the earlier
		// "scaling a fallback invents precision" concern is enforced by the
		// gate rather than by refusing to scale. See `applyRelSizeFallback`.
		applyRelSizeFallback(&relInfos[i], b, scans[i], local, cat)
		// M0146-0009e: a DERIVED leaf (CTE scan, subquery scan, set-op, …)
		// still gets `vardata->rel = find_base_rel(varno)` upstream
		// (selfuncs.c:5331), so a Var operand on it reads the leaf's own row
		// estimate — the binding's synthetic catalog.Table leaves baseRows
		// at 0 — and a lone GROUP BY / DISTINCT output column is marked
		// isunique (:5865-5883). leafBaseScan strips a leaf-local *Filter
		// wrapper without touching the classification.
		if isSubplanLeaf(scans[i]) {
			if t := EstimateRows(scans[i]); t > 0 {
				relInfos[i].leafTuples = float64(t)
				if r := EstimateRows(leaves[i]); r > 0 {
					relInfos[i].leafRows = float64(r)
				}
			}
			relInfos[i].uniqueOutCols = derivedLeafUniqueCols(scans[i])
		}
	}
	// M0145-0005 slice 2: the pulled leaves at [nReal, nprefix) are REAL
	// joinlist items — numbered in binding order by the pull-up — but
	// emit no columns, so they get span-offset bindings like a flattened
	// chain leaf and the same `estimateBaseRelInfo` +
	// `applyRelSizeFallback` catalog-stats path (flattenPulledBodyTree
	// guarantees each one is a bare `*SeqScan`, so this is a verify, not
	// a discovery — anything else means the body's own planning rewrote
	// it after the marker ran, which is a desync to decline on, not a
	// shape to price).
	//
	// M0145-0011 scope (c) measured the OTHER reading of "anything else":
	// a producer admitting `*CTEScan` leaves made every one of them die
	// HERE instead, so the two sites are one invariant and are relaxed
	// together in `seamLeafBinding` (M0145-0013): a `*CTEScan` leaf (the
	// producer admits one unconditionally since M0145-0008ac), or a
	// derived ANY body's single leaf (M0145-0008aa), binds with no catalog
	// table and prices from its plan.
	//
	// M0145-0005 slice 6: the non-emitting band is TWO populations —
	// deferred chain semi/anti leaves at [nReal, pulledBase) and pulled
	// sublink leaves at [pulledBase, nprefix). The deferred leaves take
	// the same SeqScan-vs-opaque dispatch the synthetic tail uses: a
	// base-relation RHS gets catalog stats, a derived RHS (subquery,
	// tablefunc) gets `EstimateRows` over its plan subtree.
	pulledBase := nprefix - nPulled
	for i := nReal; i < nprefix; i++ {
		scan := scans[i]
		if i < pulledBase {
			// Deferred chain semi/anti leaf — a real joinlist item,
			// non-emitting. Same dispatch as the synthetic tail arm
			// below.
			_, isScan := scan.(*SeqScan)
			_, isForeign := scan.(*ForeignScan)
			if isScan || isForeign {
				b, ok := seamLeafBinding(scan, spans[i].lo, nil, 0)
				if !ok {
					traceSeamDecline("chain-leaf-not-scan", nrels, len(scans))
					return node, pred, false
				}
				bindings[i] = b
				var local Expr
				if preds := locals.byBinding[i]; len(preds) > 0 {
					local = combineAnd(preds)
					localized := make([]Expr, 0, len(preds))
					for _, p := range preds {
						localized = append(localized, localizeExprToLeaf(p, b))
					}
					leaves[i] = &Filter{Child: scan, Predicate: combineAnd(localized), LeafLocal: true}
				} else {
					leaves[i] = scan
				}
				relInfos[i] = seamLeafRelInfo(i, b, scan, local, cat)
				relInfos[i].isSemiAntiSyntheticLeaf = true
				continue
			}
			b := rangeBinding{offset: spans[i].lo}
			bindings[i] = b
			var local Expr
			if preds := locals.byBinding[i]; len(preds) > 0 {
				local = combineAnd(preds)
				localized := make([]Expr, 0, len(preds))
				for _, p := range preds {
					localized = append(localized, localizeExprToLeaf(p, b))
				}
				leaves[i] = &Filter{Child: scan, Predicate: combineAnd(localized), LeafLocal: true}
			} else {
				leaves[i] = scan
			}
			baseRows := EstimateRows(scan)
			relInfos[i] = baseRelInfo{
				bindingIdx:              i,
				baseRows:                baseRows,
				filteredRows:            applyLocalFilterSelectivity(baseRows, b, scan, local),
				isSemiAntiSyntheticLeaf: true,
			}
			continue
		}
		b, ok := seamLeafBinding(scan, spans[i].lo, ctx, i-pulledBase)
		if !ok {
			traceSeamDecline("pulled-leaf-not-scan", nrels, len(scans))
			return node, pred, false
		}
		bindings[i] = b
		var local Expr
		if preds := locals.byBinding[i]; len(preds) > 0 {
			local = combineAnd(preds)
			localized := make([]Expr, 0, len(preds))
			for _, p := range preds {
				localized = append(localized, localizeExprToLeaf(p, b))
			}
			leaves[i] = &Filter{Child: scan, Predicate: combineAnd(localized), LeafLocal: true}
		} else {
			leaves[i] = scan
		}
		relInfos[i] = seamLeafRelInfo(i, b, scan, local, cat)
		relInfos[i].subqueryUniqueOutput = pulledLeafUniqueOutput(ctx, i-pulledBase)
		// M0146-0229: a pulled sublink body's FROM item that is itself a
		// derived rel — `x IN (SELECT k FROM cte)`, where pull_up_subqueries
		// flattens the simple sub-select and leaves the CTE's own RTE in the
		// semi join — is examined as that rel: examine_simple_variable's
		// RTE_CTE / RTE_SUBQUERY arm marks the CTE body's lone GROUP BY or
		// DISTINCT key isunique (selfuncs.c), exactly as for a FROM-clause
		// derived leaf above (TPC-DS Q23's best_ss_customer).
		if isSubplanLeaf(scan) {
			relInfos[i].uniqueOutCols = derivedLeafUniqueCols(scan)
		}
		// The leaf's own coordinates are non-emitting (a SEMI/ANTI join
		// never projects its RHS), so the boundary filler must mark them
		// fillable exactly like the extracted leaves' — which is what the
		// flag now carries (c11). Its c8 reader, `leafIsDerivedInput`,
		// left with the `outer-over-derived` firewall at M0145-0018; a
		// DERIVED pulled leaf still has `table == nil` on purpose.
		relInfos[i].isSemiAntiSyntheticLeaf = true
	}
	// A synthetic leaf has no `*catalog.Table` — it is an opaque, already-
	// planned subtree (the Semi/Anti join's RHS), not a base relation — so
	// `estimateBaseRelInfo`/`applyRelSizeFallback`'s catalog-stats path is
	// the wrong tool: both read `binding.table`, and with it nil,
	// `estimateTableRowsFallback` returns 0 outright (relsize.go), flooring
	// the leaf at a ZERO row estimate rather than a sane fallback. `scan`
	// itself is a real, already-sized plan subtree, so it is priced with
	// `EstimateRows` — the same general-purpose estimator every other
	// non-base-relation node (Join, Filter, Aggregate, …) already goes
	// through — instead.
	//
	// M0142-0008a-3i-route-a step 2: a FLATTENED link's synthetic leaves are
	// the body's own `*SeqScan`s — real base relations. They get the same
	// `estimateBaseRelInfo` + `applyRelSizeFallback` path as prefix leaves
	// (catalog stats, leaf-local-filter selectivity), which is the whole
	// point of the splice: the search prices them like PG's pulled-up
	// relations instead of an opaque subtree estimate.
	flatLeaf := func(i int) bool {
		bit := RelSet(1) << uint(i)
		for _, lk := range semiAnti {
			if lk.flattened && lk.rhs&bit != 0 {
				return true
			}
		}
		return false
	}
	for i := nprefix; i < nleaves; i++ {
		b := rangeBinding{offset: spans[i].lo}
		scan := scans[i]
		preds := locals.byBinding[i]
		var local Expr
		if len(preds) > 0 {
			local = combineAnd(preds)
		}
		if flatLeaf(i) {
			// The third site of the same invariant (M0145-0013): a
			// flattened link's synthetic leaves come from the SAME
			// `flattenPulledBodyTree` decomposition, so whatever leaf kinds
			// that function admits have to be priceable here too. `ctx` is
			// not consulted for the binding: these leaves are numbered in
			// walk order at [nprefix, nleaves), not in the pull-up's body
			// order, so there is no `bodyBindings` index to hand through.
			var ok bool
			if b, ok = seamLeafBinding(scan, spans[i].lo, nil, 0); !ok {
				traceSeamDecline("flat-leaf-not-scan", nrels, len(scans))
				return node, pred, false
			}
			bindings[i] = b
			leaves[i] = scan
			if local != nil {
				localized := make([]Expr, 0, len(preds))
				for _, p := range preds {
					localized = append(localized, localizeExprToLeaf(p, b))
				}
				leaves[i] = &Filter{Child: scan, Predicate: combineAnd(localized), LeafLocal: true}
			}
			relInfos[i] = seamLeafRelInfo(i, b, scan, local, cat)
			// The leaf's own coordinates are synthetic (a SEMI/ANTI join
			// never projects its RHS), so the boundary filler must mark
			// them fillable exactly like the opaque leaf's — which is
			// what the flag now carries (c11; its c8 reader left with
			// the firewall at M0145-0018).
			relInfos[i].isSemiAntiSyntheticLeaf = true
			continue
		}
		bindings[i] = b
		leaves[i] = scan
		if local != nil {
			localized := make([]Expr, 0, len(preds))
			for _, p := range preds {
				localized = append(localized, localizeExprToLeaf(p, b))
			}
			leaves[i] = &Filter{Child: scan, Predicate: combineAnd(localized), LeafLocal: true}
		}
		baseRows := EstimateRows(scan)
		relInfos[i] = baseRelInfo{
			bindingIdx:   i,
			baseRows:     baseRows,
			filteredRows: applyLocalFilterSelectivity(baseRows, b, scan, local),
			// c8 (design doc §42.4): this leaf's `table == nil` reflects
			// "not a single base relation," not "no real stats" —
			// `baseRows` above already came from `EstimateRows` over a
			// real, already-cost-estimated join subtree. The mark is also
			// what makes the leaf's own (non-emitting) coordinates
			// fillable at the boundary filler (c11).
			isSemiAntiSyntheticLeaf: true,
		}
	}

	// R21 slice 1 (plan-parity-fix-take2, K24): the search's own RelOptInfo
	// now comes back instead of being discarded. Slice 1 CARRIES it only —
	// `_` here is deliberate and temporary, and its replacement is what lets
	// partial aggregation see `PartialPathlist` (K23) and the grouping/window
	// stages see `Pathkeys` (K12 slice B).
	// M0142-0008a-3i-plumbing-c3 (design doc §36, gap 4): `jl` (== `prefix`
	// from `splitOuterSpine`, checked above at [0,nprefix)) has no leaf items
	// for the synthetic Semi/Anti RHS leaves c2 added to `bindings`/`leaves`/
	// `relInfos` at [nprefix,nleaves). `validateJoinlistProblem` hard-requires
	// `jl.leafRange() == (0,len(prob.bindings))`, so search with a copy that
	// appends one `leafItem(nprefix+k)` per `semiAnti[k]` — same walk-position
	// correspondence c2 already established — rather than mutating `jl` itself
	// (it may alias `ctx.joinlist` directly per the P5.9-r comment above).
	// (c3, cont.) M0142-0008a-3i-route-a step 2: a flattened link's `rhs`
	// spans MULTIPLE consecutive leaf slots, so the leaf items are appended
	// per synthetic LEAF (`nprefix` through `nleaves`), not per LINK.
	// M0145-0005 slice 2: pulled leaves need no append — they are real
	// `jl` members already (the pull-up numbered them into the joinlist
	// itself), so this workaround survives only for chain-extracted
	// synthetic leaves.
	searchJl := jl
	if len(semiAnti) > 0 {
		searchJl = make(joinlist, 0, len(jl)+(nleaves-nprefix))
		searchJl = append(searchJl, jl...)
		for i := nprefix; i < nleaves; i++ {
			searchJl = append(searchJl, leafItem(i))
		}
	}
	// M0146-0224: check_outerjoin_delay places a held WHERE conjunct at the
	// lowest join that completes every outer join whose nullable side it
	// reads. When that is the join of all the search's leaves, the conjunct
	// is a pushed-down restriction of the search's top joinrel: PG sizes the
	// joinrel with it and charges it per join tuple, which decides between
	// orders that tie without it (TPC-DS Q78's commuted LEFT JOINs).
	pushedQuals := topDelayedConjuncts(heldAbovePrefix, outerLinks, spans, leafRangeRelSet(0, nleaves))
	searched, _, err := planJoinlistSearch(searchJl, &joinlistProblem{
		bindings:  bindings,
		scans:     leaves,
		relInfos:  relInfos,
		conjuncts: searchConjuncts,
		// M0147-0053: outer-join ON conjuncts on the preserved side only.
		ojHeldQuals: ojHeld,
		// M0146-0224: priced at the root problem's full joinrel.
		pushedDownQuals: pushedQuals,
		// M0146-0127: the semijoin-derived equalities and their RHS operands.
		semiRHSOperand: semiDerived,
		// M0146-0005 slice 4: PG's norm_selec compensation for the join OR
		// clauses extractRestrictionOrClauses derived restrictions from.
		orClauseSelDivisor: orClauseSelDivisor,
		// P0-H11: the problem carries the leaf spans THEMSELVES, not a
		// cumulative boundary array — a synthetic leaf's out-of-band span
		// survives the hand-off (a cumulative boundary array flattened it
		// into the following leaf's inferred window, and
		// validateJoinlistProblem's monotonicity check then declined the
		// whole problem anyway).
		leafSpans: spans,
		// take2 P2-01: the search prices with the STATEMENT's settings, not a
		// hard-wired constant list. tryJoinSearch is reached only from inside
		// planSelect (predp.go and two sites in planner.go), so this ctx is
		// always the one planSelect stamped — no parent walk is needed, and
		// none is safe (see resolveContext.settings).
		cp:  ctx.settings.costParams(),
		cat: cat,
		// M0146-0132: the member scope's one relation is an appendrel
		// member (RELOPT_OTHER_MEMBER_REL), not a base rel.
		otherMemberRel: ctx.appendrelOtherMember,
		// `root->tuple_fraction`, carried on the context because the `*Limit`
		// node does not exist yet at this point in `planSelect` (see
		// `searchTupleFraction`).
		tupleFraction: ctx.tupleFraction,
		// M0146-0150: an aggregate stage above takes the cheapest-total path.
		rootCheapestTotal: ctx.rootCheapestTotal,
		// C-07: `root->query_pathkeys`, derived by `standard_qp_callback`
		// (deriveQueryPathkeys) at the same point in `planSelect` the
		// fraction is, and in the SAME binding coordinates the conjuncts
		// above are written in.
		queryPathkeys: ctx.queryPathkeys,
		// M0146-0223: `root->group_pathkeys` / `distinct_pathkeys`, for
		// truncate_useless_pathkeys' grouping and distinct arms.
		groupPathkeys:    ctx.groupPathkeys,
		distinctPathkeys: ctx.distinctPathkeys,
		// The statement's needed-column set (pathindexonlyneed.go), computed
		// once in `planSelect` — the only frame holding the
		// *parser.SelectStmt; the search boundary sees resolved nodes only.
		neededCols:      ctx.neededCols,
		neededColsKnown: ctx.neededColsKnown,
		// Take2 P4-01 Slice 3: the above-tree set, plus the pinned-spine
		// gates and the correlated-statement gate. A non-empty outer spine
		// reads the prefix output from above (its ON quals); a pinned
		// semi/anti spine does the same (predp). A current-scope outer
		// reference in the searched predicate or ON quals marks a
		// correlated statement, whose unnest group/probe keys read
		// body-local columns above the tree that no collector sees
		// (corrAbove): parent-aware narrowing is declined there, while the
		// Slice-2 arms still run. Subquery interiors are stepped over, so
		// only the body's own correlation declines it.
		outputCols:      ctx.outputCols,
		outputColsKnown: ctx.outputColsKnown,
		pinAbove:        ctx.pinAbove,
		// M0145-0003: the correlation check reads the POOLED conjuncts,
		// not `pred` — on the jointree arm the pulled sublinks' rebased
		// quals (which may still carry outer refs above this scope)
		// live in `conjuncts`/`heldAbovePrefix`, while the consumed
		// sublink exprs themselves stay in `pred` and must not count.
		corrAbove: exprHasOuterRefList(append(append([]Expr{}, conjuncts...), heldAbovePrefix...)) ||
			exprHasOuterRefList(chainOnQualPreds(onQuals)),
		// joinInfoList is root->join_info_list from jointree deconstruction,
		// consumed by join_is_legal/joinOrderRestricted/hasJoinRestriction
		// inside the search (M0128-P1.2).
		// M0142-0008a-3i-plumbing-c4 (design doc §36, gap 4): without each
		// semiAnti link's SJInfo, `joinIsLegal` (joinsearchlevel.go:198) has
		// no SpecialJoinInfo constraint on the synthetic RHS leaf's relid and
		// treats it as an ordinary INNER-joinable rel — c3's Q21 unit-test
		// regression (AntiJoin silently disappearing) traced to exactly this
		// gap, so c3 and c4 must land together, not "independent" as
		// originally filed.
		// M0142-0008a-3i-plumbing-c16: ctx.joinInfoList already carries
		// every semiAnti link's SJInfo by this point (the DEDUPING append
		// above, joinInfoListHas guard, landed by c4). Re-running
		// semiAntiJoinInfoList here appended a SECOND, undeduped copy of
		// each entry on top; deleted as a confirmed duplicate-list bug.
		joinInfoList: ctx.joinInfoList,
	})
	if err != nil || searched == nil {
		return node, pred, false
	}

	// The held-back `WHERE` conjuncts lead, so a statement whose whole `WHERE`
	// is held comes back with `residual == pred` by identity (`combineAnd` of
	// one element is that element) rather than a re-associated copy.
	//
	// M0146-0224: when the search priced the pushed-down conjuncts into its
	// top joinrel, they are applied by a Filter that carries the searched
	// root's cost and rows — PG's one join node with its otherquals — and
	// only the rest stays in the residual.
	var priced []Expr
	if rel := searchedRelOf(searched); rel != nil && rel.pricedPushedDown && len(pushedQuals) > 0 {
		priced = pushedQuals
	}
	isPriced := func(c Expr) bool {
		for _, q := range priced {
			if q == c {
				return true
			}
		}
		return false
	}
	var left []Expr
	for _, c := range heldAbovePrefix {
		if !isPriced(c) {
			left = append(left, c)
		}
	}
	for _, c := range searchConjuncts {
		if !searchConsumes(c, spans) {
			left = append(left, c)
		}
	}
	residual = nil
	if len(left) > 0 {
		residual = combineAnd(left)
	}
	// Take2 P4-01 Slice 3: the above-root residual is evaluated ABOVE the
	// searched subtree, positionally in binding coordinates, so every column
	// it names must have survived narrowing — a padded (dropped) column
	// would read back a NULL. When the residual references a padded
	// coordinate, fall back to the syntactic shape (03 §4.2) rather than
	// plan a query that runs: Slice-2 pads (statement-unneeded columns) can
	// never trip this, so the check only fires on the narrower Slice-3
	// keeps. Name-keyed, erring toward fallback.
	if residual != nil && searchedResidualHitsPad(residual, searched, ctx.neededCols) {
		traceSeamDecline("residual-hits-pad", nrels, nprefix)
		return node, pred, false
	}
	if len(priced) > 0 && searchedResidualHitsPad(combineAnd(priced), searched, ctx.neededCols) {
		traceSeamDecline("residual-hits-pad", nrels, nprefix)
		return node, pred, false
	}
	// Applied to both: the searched tree's own clause copies, and the
	// conjuncts themselves, which the restrict infos hold by pointer and
	// later lowering re-reads (TPC-DS Q91's Join Filter). Only now, after
	// the search, so the search saw the written orientation.
	if foreign {
		ecWant = foreignOrientation(searched, ecWant)
	}
	applyECOrientation(searched, ecWant)
	for _, c := range conjuncts {
		orientECExpr(c, ecWant)
	}
	// M0146-0042a: a non-winning candidate of this search rebuilt later
	// (searchedBoundaryRebuild) is lowered after this point, with clause
	// copies the line above never saw.
	if rel := searchedRelOf(searched); rel != nil {
		rel.ecWant = ecWant
	}
	if len(priced) > 0 && !foreignTookPushed(searched) {
		searched = pricedPushedDownFilter(searched, priced)
	}
	return searched, residual, true
}

// topDelayedConjuncts returns the held WHERE conjuncts whose
// check_outerjoin_delay placement is the join of every leaf in `all`: closing
// a conjunct's relids over every outer link whose nullable side they reach
// (that join must be complete before the conjunct can be evaluated) covers
// the whole search. The closure uses the links' syntactic sides, which is
// exact for a chain whose ON clauses each name one preserved relation and
// otherwise can only widen the placement.
func topDelayedConjuncts(held []Expr, links []outerChainLink, spans []leafSpan, all RelSet) []Expr {
	if len(held) == 0 || len(links) == 0 {
		return nil
	}
	var out []Expr
	for _, c := range held {
		req, ok := relidsOfExpr(c, spans)
		if !ok || req == 0 {
			continue
		}
		for changed := true; changed; {
			changed = false
			for _, lk := range links {
				hands := lk.preserved | lk.nullable
				if relsOverlap(req, lk.nullable) && !relsSubset(hands, req) {
					req |= hands
					changed = true
				}
			}
		}
		if req == all {
			out = append(out, c)
		}
	}
	return out
}

// pricedPushedDownFilter applies the conjuncts the search priced into its
// top joinrel above the searched root. The Filter carries the root's cost
// and rows, which already include them: PG's join node with its otherquals
// prints one cost and the post-qual rows.
func pricedPushedDownFilter(searched Node, priced []Expr) Node {
	f := &Filter{pos: searched.Pos(), Child: searched, Predicate: combineAnd(priced)}
	// The searched root sits beneath the boundary's pass-through wrappers
	// (searchedRelOf walks the same chain), and is itself a Project over the
	// node the winning path stamped: take the first stamp at or below it.
	n := searched
	root := false
	for depth := 0; n != nil && depth < 32; depth++ {
		if s, ok := n.(searchRootNode); ok && s.isFromJoinSearch() {
			root = true
		}
		if root {
			if c, ok := n.(PlanCostCarrier); ok {
				if pc, set := c.PlanCostInfo(); set {
					f.setPlanCost(pc)
					break
				}
			}
		}
		kids := boundaryWalkChildren(n)
		if len(kids) != 1 {
			break
		}
		n = kids[0]
	}
	return f
}

// outerLinksHaveSJInfos reports whether every admitted outer link is described
// by a SpecialJoinInfo in the statement's `root->join_info_list`.
//
// The match is on the SYNTACTIC hands and the jointype, which is exactly what
// `deconstructJointreeScopedSJI` builds them from: the link's own two sides in
// leaf-index space. `MinLefthand`/`MinRighthand` are deliberately not compared —
// they are the SJI's own narrowing (C-01) and may legitimately be smaller.
//
// A caller that builds a joinlist without its SpecialJoinInfos — a hand-made
// fixture, or any future producer that forgets — declines the statement here
// rather than getting an inner join for its outer one.
func outerLinksHaveSJInfos(links []outerChainLink, list []*SpecialJoinInfo) bool {
	for _, lk := range links {
		if outerLinkSJInfo(lk, list) == nil {
			return false
		}
	}
	return true
}

func outerLinkSJInfo(lk outerChainLink, list []*SpecialJoinInfo) *SpecialJoinInfo {
	for _, sj := range list {
		if sj != nil && sj.Jointype == lk.jointype &&
			sj.SynLefthand == lk.preserved && sj.SynRighthand == lk.nullable {
			return sj
		}
	}
	return nil
}

// deriveOuterLinkConstants is `reconsider_outer_join_clauses` (equivclass.c)
// for the admitted LEFT links: for each ON conjunct `pres = null` — bare
// column references of one type, one on the link's preserved side and one on
// its nullable side — whose preserved column is equated to a constant by the
// searched conjunct list, it synthesises `null = const` for the nullable side.
//
// Soundness (the same argument `deriveConstAcrossJoinEquality` makes for the
// syntactic tree, restated for the seam): a nullable-side row can only MATCH a
// preserved row on which `pres = null` holds, and every preserved row that
// survives to the join satisfies `pres = const`, so a nullable row with
// `null <> const` was headed for no match at all. Filtering it out before the
// join removes only rows that produced nothing, and the preserved rows they
// would not have matched are null-extended exactly as before. That is why the
// derived conjunct may sit BELOW the outer join where the original constant may
// not.
//
// Two placements are fail-closed here, because the conjunct's only correct
// destination is the nullable LEAF:
//
//   - it is produced only when `partitionConjunctsForJoinPlanning` will make it
//     leaf-local (`conjunctIsLocalEligible` and a single attributable table —
//     the same two tests `outerOnQualsOK` applies to a nullable-side-only ON
//     conjunct). A conjunct the partition would hand to the join list could
//     end in the residual `Filter` above the tree, where it would drop the
//     null-extended rows — so it is simply not derived;
//   - the preserved column must not reach ANY admitted link's nullable side
//     (stacked LEFT links: the upper link's preserved side contains the lower
//     link's nullable one). The constants in `conjuncts` cannot name such a
//     column today (a WHERE conjunct reaching a nullable side is held above),
//     but the derivation states its own precondition rather than relying on
//     the caller's.
//
// Like the closure it extends it is deterministic in the link and conjunct
// order it was given, so the synthesised list is reproducible run to run.
//
// The second result is the ON conjuncts the derivation made redundant
// (M0146-0005dz). reconsider_outer_join_clauses removes an outer-join clause
// once it has pushed `null = const` into the nullable side: every row pair
// that can still meet has `pres = const` (the preserved leaf's restriction)
// and `null = const` (the derived one), so `pres = null` holds for it
// already. PG throws back a constant-TRUE clause with the removed clause's
// required_relids only so the join is not seen as clauseless; here a clause
// is reported redundant only when its link keeps another spanning conjunct,
// which does that job. TPC-DS Q78's `ss_sold_year = ws_sold_year` is the
// case: PG merges on item and customer alone, and the year no longer
// multiplies into the join's selectivity.
func deriveOuterLinkConstants(links []outerChainLink, conjuncts []Expr, spans []leafSpan) ([]Expr, map[Expr]bool) {
	if len(links) == 0 {
		return nil, nil
	}
	constByIdent := make(map[columnIdent]Expr)
	for _, c := range conjuncts {
		cr, konst, ok := isColumnRefConstEquality(c)
		if !ok {
			continue
		}
		if _, dup := constByIdent[identOf(cr)]; !dup {
			constByIdent[identOf(cr)] = konst
		}
	}
	if len(constByIdent) == 0 {
		return nil, nil
	}
	var anyNullable RelSet
	for _, lk := range links {
		anyNullable |= lk.nullable
	}
	var out []Expr
	redundant := make(map[Expr]bool)
	seen := make(map[columnIdent]bool)
	for _, lk := range links {
		ons := splitAnd(lk.pred)
		spanning := 0
		for _, c := range ons {
			if rs, ok := relidsOfExpr(c, spans); ok && relsOverlap(rs, lk.preserved) && relsOverlap(rs, lk.nullable) {
				spanning++
			}
		}
		for _, c := range ons {
			a, b, ok := isColumnRefEquality(c) // same-type bare refs only
			if !ok {
				continue
			}
			ra, okA := relidsOfExpr(a, spans)
			rb, okB := relidsOfExpr(b, spans)
			if !okA || !okB || ra == 0 || rb == 0 {
				continue
			}
			var pres, null *ColumnRef
			var rpres, rnull RelSet
			switch {
			case relsSubset(ra, lk.preserved) && relsSubset(rb, lk.nullable):
				pres, null, rpres, rnull = a, b, ra, rb
			case relsSubset(rb, lk.preserved) && relsSubset(ra, lk.nullable):
				pres, null, rpres, rnull = b, a, rb, ra
			default:
				continue
			}
			// Below an outer join in the nullable side the constant would only
			// make its rows NULL.
			if relsOverlap(rpres, anyNullable) || relsOverlap(rnull, lowerNullable(lk, links)) {
				continue
			}
			konst, ok := constByIdent[identOf(pres)]
			if !ok || seen[identOf(null)] {
				continue
			}
			d := &BinaryOp{Op: parser.OpEq, Left: null, Right: konst}
			if !conjunctIsLocalEligible(d) || tableForCol(d, spans) < 0 {
				continue
			}
			out = append(out, d)
			seen[identOf(null)] = true
			if spanning > 1 {
				redundant[c] = true
				spanning--
			}
		}
	}
	return out, redundant
}

// outerOnQualsOK proves, per conjunct, that every admitted outer link's `ON`
// qual will reach a destination that keeps the link's outer-join semantics.
//
// An INNER link's qual may be placed anywhere at or above its join, which is
// the whole licence the seam relies on for `onQuals` (file header). An OUTER
// link's may not: it decides which rows MATCH, so evaluating it above the join
// filters null-extended rows that the join exists to keep (too few rows), and
// evaluating a PRESERVED-side test below the join drops preserved rows that
// should have been null-extended instead (also too few). There are therefore
// exactly two admissible destinations, and each conjunct must land in one:
//
//   - SPANNING (it reaches both sides). It becomes a `restrictInfo` and
//     `clausesFor` applies it at the LOWEST join covering it and touching both
//     sides. That join is the outer join itself and cannot be anything else:
//     `join_is_legal` refuses to unite a nullable-side rel with anything
//     outside the SJ's RHS before the SJ's LHS is complete (joinrels.c:519-529
//     and the `must_be_leftjoin` post-scan at :542-546), so the first join that
//     covers a preserved AND a nullable relation IS the link. The proof that
//     the search will emit it as a clause at all is put to the producer
//     (`searchConsumes`) rather than re-derived — an OR-of-ANDs contributes its
//     common equalities and NOT itself (joinrestrict.go:171-177), and such a
//     conjunct would otherwise fall into the residual `Filter` above the tree,
//     which is precisely the too-few-rows failure above.
//   - NULLABLE-SIDE-ONLY. `t LEFT JOIN p ON p.y > 5` is `t LEFT JOIN (σ p.y>5)
//     p`, so pushing it into `p`'s scan is exact — and that is what
//     `partitionConjunctsForJoinPlanning` does with a single-relation conjunct.
//     It only does so for a LOCAL-ELIGIBLE conjunct that attributes to one
//     binding, so both halves are checked here rather than assumed.
//   - NULLABLE SIDE ONLY, but not to be evaluated there (`heldNullable`). Like
//     a preserved-side-only test it is held at the link.
//
// Anything else — a preserved-side-only test, a constant, a qual reaching a
// relation outside the link, an attribution the seam cannot make — declines the
// statement. Each of those is a shape whose correct placement is AT the link,
// and the searched tree has no way to say "at this link and nowhere else".
func outerOnQualsOK(links []outerChainLink, spans []leafSpan) bool {
	for _, lk := range links {
		if lk.pred == nil {
			// A qual-less outer link is a cartesian LEFT join; nothing to
			// place. `planJoinPredicate` does not build one for a parsed
			// `LEFT JOIN … ON`, so this is a shape from some later rewrite,
			// and it is admitted rather than declined only because there is
			// no qual whose placement could be wrong.
			continue
		}
		for _, c := range splitAnd(lk.pred) {
			rs, ok := relidsOfExpr(c, spans)
			if !ok || rs == 0 || !relsSubset(rs, lk.preserved|lk.nullable) {
				return false
			}
			switch {
			case relsOverlap(rs, lk.preserved) && relsOverlap(rs, lk.nullable):
				if !searchConsumes(c, spans) {
					return false
				}
			case relsSubset(rs, lk.nullable) && !heldNullable(c, rs, lk, links, spans):
			default:
				// Preserved-side-only: `t LEFT JOIN p ON t.x > 5` keeps every
				// `t` row and null-extends the ones failing the test. PG keeps
				// such a qual as a join clause of the outer join
				// (distribute_qual_to_rels, initsplan.c: not is_pushed_down,
				// required_relids = the join's scope), and so does the seam
				// since M0147-0053: it is carried as an `ojHeldQual` whose
				// restrict info is applied at the link and nowhere lower. Its
				// scope must be expressible as one column per leaf, so a
				// zero-width leaf on either side still declines.
				if !linkScopeHasColumns(lk, spans) {
					return false
				}
			}
		}
	}
	return true
}

// lowerNullable are the relations that outer joins on the nullable side of lk
// make NULL.
func lowerNullable(lk outerChainLink, links []outerChainLink) RelSet {
	var rels RelSet
	for _, m := range links {
		if m.nullable != lk.nullable && relsSubset(m.preserved|m.nullable, lk.nullable) {
			rels |= m.nullable
		}
	}
	return rels
}

// heldNullable reports whether a conjunct of lk's condition that reads only its
// nullable side must be evaluated at the link: it reads what an outer join in
// that side makes NULL, or it is no clause that the search places.
func heldNullable(c Expr, rs RelSet, lk outerChainLink, links []outerChainLink, spans []leafSpan) bool {
	if relsOverlap(rs, lowerNullable(lk, links)) {
		return true
	}
	return !(conjunctIsLocalEligible(c) && tableForCol(c, spans) >= 0) && !searchConsumes(c, spans)
}

// innerOnQualsBelowNullableOK proves, per conjunct, that every INNER link's
// `ON` qual lying under an admitted outer link's nullable side will be
// evaluated BELOW that link — C-04b.
//
// C-04a never needed this: a LEFT link's nullable side is its right input,
// which in goopg's left-deep chain is one leaf, so no inner link sits under
// it. A RIGHT link null-extends its whole left prefix, and the prefix IS an
// inner chain. Its `ON` quals join the search's conjunct list on the licence
// the file header states for inner links — "anywhere at or above the join" —
// and one of those places is the residual `Filter` above the entire searched
// tree, which `tryPGShapedJoinSearch` builds from every search conjunct
// `searchConsumes` reports unplaced. Above the tree is above the outer link,
// and there such a qual tests null-extended rows: `(a JOIN b ON a.x = b.x)
// RIGHT JOIN c` evaluated as `Filter(a.x = b.x) over (… RIGHT JOIN c)` drops
// every `c` row that matched nothing. Too few rows, and no row count on the
// preserved side alone would notice.
//
// A conjunct that the search DOES consume is safe: `clausesFor` applies it at
// the lowest join covering its relids, and legality (`joinIsLegal` against the
// reduced SpecialJoinInfo, whose MinRighthand is the whole prefix) forbids the
// preserved leaf from joining before the prefix is complete, so the lowest
// covering join is inside the prefix and below the link. A single-relation
// conjunct becomes a leaf local, which is below everything. Anything else —
// an OR-of-ANDs the producer only mines for equalities (joinrestrict.go), a
// non-equality the search declines, a conjunct the seam cannot attribute —
// declines the statement. That is the decline `searchConsumes` documents as
// the cost of an unplaced conjunct, made a wrong-answer guard rather than a
// pessimisation on exactly the side where it would be one.
//
// Only multi-leaf nullable sides are tested, so C-04a's shapes take exactly
// the path they took before: a single-leaf nullable side holds no inner link.
func innerOnQualsBelowNullableOK(onQuals []chainOnQual, links []outerChainLink, spans []leafSpan) bool {
	var nullable RelSet
	for _, lk := range links {
		if lk.nullable != 0 && lk.nullable&(lk.nullable-1) != 0 {
			nullable |= lk.nullable
		}
	}
	if nullable == 0 {
		return true
	}
	for _, q := range onQuals {
		for _, c := range splitAnd(q.pred) {
			rs, ok := relidsOfExpr(c, spans)
			if !ok {
				// Unattributable: the seam cannot say which side it reads,
				// so it cannot say the residual would be a safe place.
				return false
			}
			if rs == 0 {
				// It names no relation, so it would become a gate above the
				// outer join and remove the preserved rows too.
				return false
			}
			if !relsOverlap(rs, nullable) {
				continue
			}
			if conjunctIsLocalEligible(c) && tableForCol(c, spans) >= 0 {
				continue
			}
			if !searchConsumes(c, spans) {
				return false
			}
		}
	}
	return true
}

// relidsWithSublinks is relidsOfExpr with the relations that sublinks in e read
// as outer references: pull_varnos counts them, since they are arguments of the
// SubPlan. A condition may not go below an outer join that makes them NULL.
func relidsWithSublinks(e Expr, spans []leafSpan) (RelSet, bool) {
	rs, ok := relidsOfExpr(e, spans)
	if !ok {
		return 0, false
	}
	walkExprTreeDeep(e, 0, func(x Expr, depth int) {
		if o, isOuter := x.(*OuterColumnRef); isOuter && depth > 0 && o.Level == depth {
			r, good := relidsOfExpr(&ColumnRef{Index: o.Index}, spans)
			ok = ok && good
			rs |= r
		}
	})
	return rs, ok
}

// searchConsumes reports whether the join search placed `c` somewhere in the
// tree it built, i.e. whether the residual `Filter` may drop it.
//
// It is deliberately a QUESTION PUT TO THE PRODUCER rather than a second
// implementation of the admission rule: `buildRestrictInfos` is what the search
// runs, and a clause it emits is applied at exactly one join (the lowest that
// covers it and touches both sides — `clausesFor`, joinrestrict.go:276), so
// "the producer emitted THIS conjunct as a clause" is precisely "the search
// applies it". The identity test on `clause` is the load-bearing part: an
// OR-of-ANDs makes the producer emit the equalities COMMON to its branches, and
// those are implied by the OR rather than equal to it, so the OR itself stays
// residual and is evaluated above the join exactly as it is today.
func searchConsumes(c Expr, spans []leafSpan) bool {
	for _, ri := range buildRestrictInfos([]Expr{c}, 0, spans).all {
		if ri.clause == c {
			return true
		}
	}
	return false
}

// extractSearchLeaves flattens the pre-search join chain into the one-leaf-per-
// FROM-binding list the search takes, and returns the `ON` quals of the links it
// flattened, re-expressed in the statement's binding coordinates.
//
// It is the seam's own walk rather than `extractScans` (bushy.go) because the
// two answer different questions. `extractScans` feeds the legacy bushy DP,
// which reads its predicates from the `WHERE` `*Filter` alone and rebuilds a
// tree over the leaves it is given; flattening an INNER link for THAT consumer
// would drop the link's qual on the floor. This walk hands the qual back, so the
// caller can place it — see the file header for why an INNER link's qual may be
// placed anywhere at or above the join and an outer link's may not.
//
// `ok` is false when the chain cannot be flattened without moving a qual the
// walk cannot re-base (the non-first-item case of the file header) or when a
// CROSS link carries a qual — which `planFromClause`/`planFromItem` never build
// (a `CROSS JOIN` has no `ON` clause and `planJoinPredicate` answers nil), so it
// is a shape from some later rewrite and not one this walk may reinterpret.
// A false `ok` is a decline, never a partial answer: the caller falls back to
// the syntactic tree, which still carries every qual on its own nodes.
//
// Leaves are appended in chain order, which is binding order — `planFromItem`
// numbers a chain's bindings left to right and `planFromClause` appends items
// in FROM order (03 §6.1's leaf-numbering guarantee), and this walk visits Left
// before Right at every level.
// The Semi/Anti-admission arm (M0142-0008a-3i-plumbing-b1's
// `admitSemiAnti`, design doc §22.4) is unconditional — the ONE
// production call site passed literal `true` since b2 step (iii)
// landed, and M0145-0005 slice 2 retired the parameter: the off arm
// was dead flexibility, not a tested path.
func extractSearchLeaves(node Node) (scans []Node, widths []int, onQuals []chainOnQual, outer []outerChainLink, semiAnti []semiAntiChainLink, ok bool) {
	width := 0
	// realWidth counts only NON-synthetic leaf widths — the running
	// "span space" origin `buildLeafSpans` later reproduces (real leaves
	// contiguous, synthetic leaves relocated out-of-band). An inner/outer
	// link's `ON`/`Predicate` is written in its subtree's `Output()`
	// coordinates, which omit synthetic columns exactly like the span
	// space does, so the correct rebase delta for those quals is
	// realWidth — not width, which counts synthetic widths the predicate
	// never saw. The two coincide on every chain without a semiAnti link
	// (the pre-flattening production shape), so this changes nothing
	// there and fixes the misattribution a synthetic leaf introduces for
	// any inner/outer link sitting after one in walk order.
	realWidth := 0
	// `preserved` marks a subtree NO admitted outer link null-extends, and it
	// is C-04a/b's `onSpine` flag WIDENED rather than deleted.
	//
	// C-04a cleared the flag for both inputs of an INNER link, so a LEFT link
	// below an inner one — `a LEFT JOIN b ON … JOIN c ON …` — was declined
	// together with the genuinely hazardous shapes. That was one restriction
	// doing two jobs. An inner join PRESERVES both its inputs, so descending
	// one carries the flag through unchanged (C-04c); what clears it is
	// descending into a side some link null-extends: a LEFT link's right input,
	// a RIGHT link's left input.
	//
	// A SEMI or ANTI link met on a cleared path is declined. An outer link is
	// not: its own ON clause is applied where it is performed and nowhere above
	// (buildJoinRelRestrictList), and heldNullable keeps the conditions of the
	// link above from being evaluated below it.
	//
	// The walk's return value is the union of the NULLABLE sides of every
	// admitted outer link at or below `n`, which is what an INNER link ABOVE
	// such a link needs in order to state where its own `ON` qual may go
	// (`chainOnQual`). It is non-zero only for C-04c's shapes: before them an
	// admitted inner link always sat below every admitted outer one.
	var walk func(n Node, preserved bool) (RelSet, bool)
	walk = func(n Node, preserved bool) (RelSet, bool) {
		if n == nil {
			return 0, false
		}
		j, isJoin := n.(*Join)
		if isJoin && (j.Type == JoinTypeSemi || j.Type == JoinTypeAnti) {
			// M0142-0008a-3i-plumbing-b1 (design doc §22.2's settled
			// semantics; unconditional since b2 — M0145-0005 slice 2 retired
			// the `admitSemiAnti` flag that used to gate this branch):
			// SEMI/ANTI null-extends neither side, so it is declined exactly
			// like an outer link when it sits on a subtree an admitted outer
			// link above it already null-extends (mirrors the Left/Right
			// `!preserved` decline immediately below), but unlike an outer
			// link its RHS stays ONE opaque leaf rather than being split
			// into preserved/nullable leaf ranges — making the RHS itself a
			// real DP-reorderable participant is the separate S5b mechanism
			// (§11-§13, §22.2), in flight under the unfrozen M0142-0008 chain.
			if !preserved {
				return 0, false
			}
			base := width
			loLeft := len(scans)
			nullLeft, okLeft := walk(j.Left, preserved)
			if !okLeft {
				return 0, false
			}
			loRight := len(scans)
			// c7 (design doc §41.3): `rightBase` is the flat-space position
			// where j.Right's own opaque leaf starts, and `outerWidth` is
			// the SEMANTIC width unnestExistsExpr used to build LeftKey/
			// RightKey/Predicate (unnest.go:4694, len(j.Left.Output()) at
			// synthesis time). The two diverge whenever j.Left already has
			// an earlier chained semiAnti link's opaque RHS leaf spliced
			// into it: `width` (the walk's flat leaf count) then counts
			// that extra leaf too, so `rightBase > base + outerWidth`.
			// `rebaseSemiAntiChainQual` needs both to shift the outer and
			// inner operands by different deltas; a single `rebaseChainQual`
			// call (one additive `base`) is only correct when they coincide.
			outerWidth := len(j.Left.Output())
			rightBase := width
			// M0142-0008a-3i-route-a step 2: a `FlattenedRHS` marker (set
			// by unnestExistsExpr/unnestInExpr only after
			// `sublinkBodyIsSimple` + `decomposeFlatBodyTree` both pass)
			// splices the body's own FROM items in as REAL leaves — the
			// seam's version of PG's `pull_up_subqueries`. The link's `rhs`
			// then spans every decomposed leaf (`leafRangeRelSet` over the
			// appended range), `buildLeafSpans` already marks each one
			// synthetic, and `semiAntiChainLink.bodyQuals` carries the
			// pooled body conjuncts rebased into this walk's flat space.
			var bodyQuals []Expr
			flattened := false
			if j.FlattenedRHS {
				flatLeaves, flatQuals, _, _, okFlat := decomposeFlatBodyTree(j.Right, false)
				if !okFlat {
					return 0, false
				}
				for _, lf := range flatLeaves {
					scans = append(scans, lf)
					leafW := len(lf.Output())
					widths = append(widths, leafW)
					// width is the walk's `sum(widths)` accumulator, and the
					// body-concat coordinate space `bodyQuals`/the link pred
					// are written in is the LEAF-concatenation — a body
					// Project may narrow `j.Right.Output()` to a different
					// width, so the advance is the appended leaves' sum,
					// not the opaque subtree's output width.
					width += leafW
				}
				// Pooled conjuncts are in the body's own leaf-concat
				// coordinates — `+rightBase` lands them in this walk's
				// flat space (the same space `rebaseSemiAntiChainQual`
				// gives the link pred); the post-walk
				// `remapWalkOrderFlatToSpans` pass then relocates them
				// into `spans` space alongside it.
				for _, q := range flatQuals {
					shifted, okShift := rebaseChainQual(q, rightBase)
					if !okShift {
						return 0, false
					}
					bodyQuals = append(bodyQuals, shifted)
				}
				flattened = true
			} else {
				// j.Right as ONE opaque leaf — the same append path the
				// "not an admitted join type" branch below uses for any other
				// non-reorderable node.
				scans = append(scans, j.Right)
				widths = append(widths, len(j.Right.Output()))
				width += len(j.Right.Output())
			}
			hiRight := len(scans)
			pred := j.Predicate
			if j.LeftKey != nil && j.RightKey != nil {
				// Design doc §28.4: unnestExistsExpr (this walk's only
				// producer of a keyed Semi/Anti join) deliberately excludes
				// its own primary equijoin condition from Predicate — the
				// hash match enforces it directly via LeftKey/RightKey, the
				// same convention fillOneJoinHashKeys relies on rather than
				// deriving HashKeys[0] from Predicate
				// (join_hash_keys.go:198). A semiAntiChainLink is consumed
				// by future code as if `pred` were the join's WHOLE
				// condition, so fold the key equality in here too,
				// mirroring joinInputs.joinPredicate's idiom
				// (createplanjoin.go:492-504) — otherwise a plan built from
				// `pred` alone would silently become an unconditional
				// (Cartesian-like) Semi/Anti.
				// M0145-0026a: only when `pred` lacks it. A LEFT->ANTI
				// reduction built by planFromItem keeps the equality in
				// Predicate as well, and folding it again handed the search
				// two restrictinfos for one clause (see semiAntiPredHasKeyEq).
				if !semiAntiPredHasKeyEq(pred, j.LeftKey, j.RightKey) {
					eq := &BinaryOp{pos: j.LeftKey.Pos(), Op: parser.OpEq, Left: j.LeftKey, Right: j.RightKey}
					conjuncts := []Expr{eq}
					if pred != nil {
						conjuncts = append(conjuncts, pred)
					}
					pred = combineAnd(conjuncts)
				}
			}
			if pred != nil {
				shifted, okShift := rebaseSemiAntiChainQual(pred, outerWidth, base, rightBase)
				if !okShift {
					return 0, false
				}
				pred = shifted
			}
			pjt := parser.JoinSemi
			if j.Type == JoinTypeAnti {
				pjt = parser.JoinAnti
			}
			lhs := leafRangeRelSet(loLeft, loRight)
			rhs := leafRangeRelSet(loRight, hiRight)
			semiAnti = append(semiAnti, semiAntiChainLink{jointype: pjt, lhs: lhs, rhs: rhs, pred: pred, sjinfo: j.SJInfo, flattened: flattened, bodyQuals: bodyQuals})
			// Item 4: rebuild the placeholder SJInfo `unnestExistsExpr`
			// attached at synthesis time (`existsUnnestSJInfo`'s
			// throwaway synL=1/synR=2 — unnest.go:4390-4397, the only
			// self-contained numbering available before this walk ever
			// runs) with the real leaf-index bits just derived.
			// `SynLefthand`/`SynRighthand` stay the WHOLE atomic lhs/rhs —
			// that breadth is `existsUnnestSJInfo`'s deliberate convention
			// for the syntactic sides (unnest.go:4405-4409) and is still
			// correct here, real numbering or not.
			//
			// M0142-0008a-3i-plumbing-c10 (design doc §44.3-44.4, filed by
			// c9): `MinLefthand`/`MinRighthand` do NOT inherit that same
			// breadth. `existsUnnestSJInfo` sets `MinLefthand==SynLefthand`
			// unconditionally (unnest.go:4419-4430) only because at
			// construction time it has no real leaf numbering to narrow
			// against — the synthetic synL=1 bit IS "the whole outer side,"
			// full stop. Now that this walk has real numbering, PG's own
			// `min_lefthand` computation (`pull_varnos(clause)` intersected
			// with the syntactic side — see `sjiClauseRelids`'s doc comment,
			// specialjoin.go) narrows to just the relations the correlation
			// clause actually touches. Skipping that narrowing pins every
			// real DP admission check to "wait for the entire outer
			// composite," which is fatal for ANTI (no unique-ify escape
			// valve unlike SEMI): an ANTI link could then never be admitted
			// below the full outer join order.
			//
			// `pred` was just rebased (above) into THIS walk's own running
			// cumulative column-index space — `base`/`rightBase` advance in
			// walk order and count every leaf's width, synthetic or not.
			// `buildLeafSpans(widths, nil)` with a nil semiAnti list forces
			// its "no semiAnti links" branch (its own doc comment: reduces
			// to a plain cumulative sum), reconstructing that EXACT same
			// space for the leaves appended so far — NOT the canonical
			// post-walk "real-then-synthetic-out-of-band" space the finished
			// `semiAnti` list would otherwise trigger. `relidsOfExpr` then
			// resolves each of `pred`'s ColumnRefs back to its real leaf.
			// An unresolvable clause, or a computed set that misses either
			// side entirely, falls back to the old un-narrowed bit — the
			// same safe default `existsUnnestSJInfo` uses when it cannot see
			// real numbering at all.
			minL, minR := lhs, rhs
			if pred != nil {
				if relids, ok := relidsOfExpr(pred, buildLeafSpans(widths, nil)); ok {
					if nl := relids & lhs; nl != 0 {
						minL = nl
					}
					if nr := relids & rhs; nr != 0 {
						minR = nr
					}
				}
			}
			if j.SJInfo != nil {
				j.SJInfo.SynLefthand, j.SJInfo.MinLefthand = lhs, minL
				j.SJInfo.SynRighthand, j.SJInfo.MinRighthand = rhs, minR
			}
			// Semi/Anti contributes nothing to the NULL-extended union an
			// INNER link above it needs (§22.2) — `below` is `nullLeft`
			// unchanged, exactly like the existing INNER-link arm.
			return nullLeft, true
		}
		if !isJoin || (j.Type != JoinTypeCross && j.Type != JoinTypeInner && j.Type != JoinTypeLeft && j.Type != JoinTypeRight) {
			scans = append(scans, n)
			widths = append(widths, len(n.Output()))
			width += len(n.Output())
			realWidth += len(n.Output())
			return 0, true
		}
		// The link's own coordinate origin: the leaves to its left have already
		// been counted, and its qual was resolved against a schema that starts
		// at its leftmost leaf, so this is the delta between the two spaces.
		// realWidth (not width): the predicate's native space is the subtree's
		// Output(), which omits synthetic columns — matching realWidth and the
		// post-walk `spans` span space exactly (see the realWidth comment).
		base := realWidth
		loLeft := len(scans)
		nullLeft, ok := walk(j.Left, preserved && j.Type != JoinTypeRight)
		if !ok {
			return 0, false
		}
		loRight := len(scans)
		nullRight, ok := walk(j.Right, preserved && j.Type != JoinTypeLeft)
		if !ok {
			return 0, false
		}
		hiRight := len(scans)
		below := nullLeft | nullRight
		if j.Type == JoinTypeLeft || j.Type == JoinTypeRight {
			// C-04c: a non-zero base is no longer a decline. It is the
			// NON-FIRST COMMA FROM ITEM case of the file header, and the
			// re-basing it calls unsafe is unsafe only in the spelling it had
			// in mind (`shiftColumnRefsBy`, which answers `return e` for an
			// expression kind it does not know and would leave a ColumnRef
			// reading the wrong column). `rebaseChainQual` is built on
			// `cloneExprRefs`, whose child-slot primitive is exhaustive over
			// every Expr type by a build-time gate and which ABORTS on an
			// unknown one — so an unshiftable qual declines the statement
			// instead of being silently half-shifted.
			pred := j.Predicate
			if pred != nil && base != 0 {
				shifted, okShift := rebaseChainQual(pred, base)
				if !okShift {
					return 0, false
				}
				pred = shifted
			}
			lk := outerChainLink{
				jointype:  parser.JoinLeft,
				preserved: leafRangeRelSet(loLeft, loRight),
				nullable:  leafRangeRelSet(loRight, hiRight),
				pred:      pred,
			}
			if j.Type == JoinTypeRight {
				// C-04b: the link is recorded as the LEFT join it reduces to
				// — the same reduction `makeSpecialJoinInfoScoped` applied to
				// its SpecialJoinInfo, through the same function, so the two
				// descriptions match hand for hand in `outerLinksHaveSJInfos`.
				// The leaves keep their FROM order; only which side is
				// null-extended is restated.
				lk.jointype, lk.preserved, lk.nullable = reduceRightLink(lk.preserved, lk.nullable)
			}
			outer = append(outer, lk)
			return below | lk.nullable, true
		}
		if j.Predicate == nil {
			return below, true
		}
		if j.Type != JoinTypeInner {
			// A CROSS link carrying a qual is a shape `planFromClause` /
			// `planFromItem` never build, so it is not one this walk may
			// reinterpret.
			return 0, false
		}
		pred := j.Predicate
		if base != 0 {
			shifted, okShift := rebaseChainQual(pred, base)
			if !okShift {
				return 0, false
			}
			pred = shifted
		}
		onQuals = append(onQuals, chainOnQual{pred: pred, belowNullable: below})
		return below, true
	}
	if _, okWalk := walk(node, true); !okWalk {
		return nil, nil, nil, nil, nil, false
	}
	return scans, widths, onQuals, outer, semiAnti, true
}

// extractScopeLeaves builds the SAME (scans, widths, onQuals, outer,
// semiAnti) tuple extractSearchLeaves derives by walking the node chain,
// reading the leaf/link records planFromItem emitted at construction time
// (jtScopeTable, jointreescope.go — M0145-0005 slice 3). This is a
// transcription of the walk's arithmetic onto table reads, not a
// reimplementation of its semantics:
//
//   - the walk's `width`/`realWidth` accumulators are prefix sums over
//     the leaf table, `realWidth` skipping the synthetic (semi/anti RHS)
//     leaves the same way the walk's opaque-append arm does;
//   - `base`/`rightBase`/`belowNullable` come out of the recorded leaf
//     ranges: a link's subtree spans [loLeft, hiRight) and its left
//     subtree is [loLeft, loRight), so the `below` union a node's
//     recursive walk returns is the containment test over already-
//     processed outer links' subtree ranges;
//   - `preserved` is the same descendant test the walk's flag computes:
//     every link sits in its ancestors' LEFT subtree (a right subtree is
//     always one leaf), so a link is unpreserved exactly when a RIGHT-
//     typed link's range encloses it — an outer or semi/anti link then
//     declines, matching the walk's `!preserved` arms;
//   - the rebases (`rebaseChainQual`, `rebaseSemiAntiChainQual`) run
//     unchanged on jn.Predicate — the table changes WHERE the structure
//     comes from, not what the quals say. A Join's Predicate is written
//     in its own concat coordinates whatever path reads it.
//
// A FlattenedRHS semi/anti link expands its single recorded leaf into
// the body's decomposed leaves exactly like the walk's arm (that shape
// is only built by the unnest rewrite, whose grafted chain has a
// different root and never reaches this path — the arm is reproduced
// for parity, not reachability); later leaf indices shift by the
// expansion, tracked through `leafEff`/`len(scans)`.
func extractScopeLeaves(tab *jtScopeTable, sjis []*SpecialJoinInfo) (scans []Node, widths []int, onQuals []chainOnQual, outer []outerChainLink, semiAnti []semiAntiChainLink, ok bool) {
	if tab == nil || tab.poisoned || len(tab.leaves) == 0 {
		return nil, nil, nil, nil, nil, false
	}
	// preserved[i]: the walk's flag ANDs `jn.Type != JoinTypeRight` over
	// every enclosing join met on the left-descent path to link i. In
	// the table those enclosers are exactly the links whose leaf range
	// strictly contains link i's whole range.
	preserved := make([]bool, len(tab.links))
	for i := range tab.links {
		preserved[i] = true
		for j := range tab.links {
			up := &tab.links[j]
			if j == i || up.jn == nil {
				continue
			}
			lo, hi := up.loLeft, up.loRight // the nullable side
			switch up.jn.Type {
			case JoinTypeRight:
			case JoinTypeLeft:
				lo, hi = up.loRight, up.hiRight
			default:
				continue
			}
			if lo <= tab.links[i].loLeft && hi >= tab.links[i].hiRight {
				preserved[i] = false
				break
			}
		}
	}
	// M0145-0005 slice 6 — canonical emission. The walk emits leaves in
	// chain DFS order; this extraction instead emits them in JOINLIST
	// order: every emitting (non-synthetic) leaf first in table order,
	// then every deferred (synthetic — a SEMI/ANTI link's right side)
	// leaf in table order. That is exactly the numbering
	// deconstructJointreeScopedSJI gives the joinlist's leaf items
	// (deferred band after the emitting band), so a deferred leaf's
	// emitted index IS its joinlist item index and `rhs` in the link
	// record below is a real item index, not a synthetic tail slot —
	// the `realLeaf` marker carries that distinction to the seam.
	//
	// Because the emitting band is contiguous, `emitBase` — the
	// canonical flat column offset — is also the leaf's problem-space
	// span.lo, so every rebase below lands directly in span space and
	// the seam's walk-order→span remap is skipped for these links.
	canonLo := make([]int, len(tab.leaves))
	canonHi := make([]int, len(tab.leaves))
	emitBase := make([]int, len(tab.leaves))
	emitW := 0
	for ti := range tab.leaves {
		lf := tab.leaves[ti]
		if lf.synthetic {
			continue
		}
		if lf.node == nil {
			return nil, nil, nil, nil, nil, false
		}
		if j, isJ := lf.node.(*Join); isJ && j.Type != JoinTypeFull {
			return nil, nil, nil, nil, nil, false
		}
		canonLo[ti], canonHi[ti] = len(scans), len(scans)+1
		emitBase[ti] = emitW
		w := len(lf.node.Output())
		scans = append(scans, lf.node)
		widths = append(widths, w)
		emitW += w
	}
	// leafLink maps a synthetic leaf to the semi/anti link that produced
	// it (the link's loRight) — needed to find FlattenedRHS expansions.
	leafLink := make([]int, len(tab.leaves))
	for i := range leafLink {
		leafLink[i] = -1
	}
	for li := range tab.links {
		lk := &tab.links[li]
		if lk.kind == jtLinkSemiAnti && lk.loRight >= 0 && lk.loRight < len(tab.leaves) {
			leafLink[lk.loRight] = li
		}
	}
	// flatBodyQuals carries a flattened link's rebased body quals, keyed
	// by the table leaf the link's right side occupied. The shape is
	// unreachable on this path today (only the unnest rewrite builds
	// FlattenedRHS, and its grafted chain has a different root) — kept
	// for parity with the walk arm; a real occurrence declines at the
	// seam's leaf-count gate, since no joinlist items exist for the
	// expansion's extra leaves.
	flatBodyQuals := make(map[int][]Expr)
	for ti := range tab.leaves {
		lf := tab.leaves[ti]
		if !lf.synthetic {
			continue
		}
		if lf.node == nil {
			return nil, nil, nil, nil, nil, false
		}
		canonLo[ti] = len(scans)
		emitBase[ti] = emitW
		li := leafLink[ti]
		if li >= 0 && tab.links[li].jn != nil && tab.links[li].jn.FlattenedRHS {
			flatLeaves, flatQuals, _, _, okFlat := decomposeFlatBodyTree(lf.node, false)
			if !okFlat {
				return nil, nil, nil, nil, nil, false
			}
			for _, fl := range flatLeaves {
				w := len(fl.Output())
				scans = append(scans, fl)
				widths = append(widths, w)
				emitW += w
			}
			for _, q := range flatQuals {
				shifted, okShift := rebaseChainQual(q, emitBase[ti])
				if !okShift {
					return nil, nil, nil, nil, nil, false
				}
				flatBodyQuals[ti] = append(flatBodyQuals[ti], shifted)
			}
		} else {
			w := len(lf.node.Output())
			scans = append(scans, lf.node)
			widths = append(widths, w)
			emitW += w
		}
		canonHi[ti] = len(scans)
	}
	// members maps a table-leaf range to the relset of canonical leaf
	// indices it covers — contiguous for ordinary ranges, with the
	// deferred bits mixed in when the subtree contains a semijoin right.
	members := func(lo, hi int) RelSet {
		var m RelSet
		for t := lo; t < hi; t++ {
			m |= leafRangeRelSet(canonLo[t], canonHi[t])
		}
		return m
	}
	// outerSubs records each processed outer link's subtree member set
	// and nullable set; a link's `below` is the union over entries whose
	// subtree is contained in this link's left subtree — the quantity
	// the walk's nullLeft|nullRight recursion returns.
	type outerSub struct {
		members, nullable RelSet
	}
	var outerSubs []outerSub
	below := func(leftMembers RelSet) RelSet {
		var b RelSet
		for _, os := range outerSubs {
			if os.members&^leftMembers == 0 {
				b |= os.nullable
			}
		}
		return b
	}
	for li := range tab.links {
		lk := &tab.links[li]
		if lk.jn == nil || lk.loLeft < 0 || lk.loLeft >= lk.loRight || lk.loRight >= lk.hiRight || lk.hiRight > len(tab.leaves) {
			return nil, nil, nil, nil, nil, false
		}
		// A link's left subtree always starts at a non-synthetic leaf
		// (the item's base), so emitBase[loLeft] is an emitting-space
		// offset — the base every qual rebase below reads.
		if tab.leaves[lk.loLeft].synthetic {
			return nil, nil, nil, nil, nil, false
		}
		switch lk.kind {
		case jtLinkSemiAnti:
			if !preserved[li] {
				return nil, nil, nil, nil, nil, false
			}
			base := emitBase[lk.loLeft]
			rightBase := emitBase[lk.loRight]
			outerWidth := len(lk.jn.Left.Output())
			pred := lk.jn.Predicate
			if lk.jn.LeftKey != nil && lk.jn.RightKey != nil {
				// M0145-0026a: same guard as extractSearchLeaves' fold.
				if !semiAntiPredHasKeyEq(pred, lk.jn.LeftKey, lk.jn.RightKey) {
					eq := &BinaryOp{pos: lk.jn.LeftKey.Pos(), Op: parser.OpEq, Left: lk.jn.LeftKey, Right: lk.jn.RightKey}
					conjuncts := []Expr{eq}
					if pred != nil {
						conjuncts = append(conjuncts, pred)
					}
					pred = combineAnd(conjuncts)
				}
			}
			if pred != nil {
				shifted, okShift := rebaseSemiAntiChainQual(pred, outerWidth, base, rightBase)
				if !okShift {
					return nil, nil, nil, nil, nil, false
				}
				pred = shifted
			}
			pjt := parser.JoinSemi
			if lk.jn.Type == JoinTypeAnti {
				pjt = parser.JoinAnti
			}
			lhs := members(lk.loLeft, lk.loRight)
			rhs := members(lk.loRight, lk.hiRight)
			// The link's SpecialJoinInfo is the one deconstruction
			// published on ctx.joinInfoList — match it by jointype and
			// syntactic sides (the same match semiAntiLinksHaveSJInfos
			// performs), so the search constrains the leaf with the SJI
			// `lower`-scan narrowing deconstruction computed. Only when
			// no list entry matches — a numbering desync the leaf-count
			// gate will also catch — fall back to the plan node's
			// placeholder, renumbered in place exactly as the walk does.
			sjinfo := lk.jn.SJInfo
			matched := false
			for _, sj := range sjis {
				if sj != nil && sj.Jointype == pjt && sj.SynLefthand == lhs && sj.SynRighthand == rhs {
					sjinfo = sj
					matched = true
					break
				}
			}
			semiAnti = append(semiAnti, semiAntiChainLink{jointype: pjt, lhs: lhs, rhs: rhs, pred: pred, sjinfo: sjinfo, flattened: lk.jn.FlattenedRHS, bodyQuals: flatBodyQuals[lk.loRight], realLeaf: true})
			if !matched && sjinfo != nil {
				minL, minR := lhs, rhs
				if pred != nil {
					if relids, okRel := relidsOfExpr(pred, buildLeafSpans(widths, nil)); okRel {
						if nl := relids & lhs; nl != 0 {
							minL = nl
						}
						if nr := relids & rhs; nr != 0 {
							minR = nr
						}
					}
				}
				sjinfo.SynLefthand, sjinfo.MinLefthand = lhs, minL
				sjinfo.SynRighthand, sjinfo.MinRighthand = rhs, minR
			}
		case jtLinkOuter:
			if lk.jn.Type != JoinTypeLeft && lk.jn.Type != JoinTypeRight {
				return nil, nil, nil, nil, nil, false
			}
			base := emitBase[lk.loLeft]
			pred := lk.jn.Predicate
			if pred != nil && base != 0 {
				shifted, okShift := rebaseChainQual(pred, base)
				if !okShift {
					return nil, nil, nil, nil, nil, false
				}
				pred = shifted
			}
			lk2 := outerChainLink{
				jointype:  parser.JoinLeft,
				preserved: members(lk.loLeft, lk.loRight),
				nullable:  members(lk.loRight, lk.hiRight),
				pred:      pred,
			}
			if lk.jn.Type == JoinTypeRight {
				lk2.jointype, lk2.preserved, lk2.nullable = reduceRightLink(lk2.preserved, lk2.nullable)
			}
			outer = append(outer, lk2)
			outerSubs = append(outerSubs, outerSub{members: members(lk.loLeft, lk.hiRight), nullable: lk2.nullable})
		case jtLinkInner:
			if lk.jn.Type != JoinTypeInner || lk.jn.Predicate == nil {
				return nil, nil, nil, nil, nil, false
			}
			base := emitBase[lk.loLeft]
			pred := lk.jn.Predicate
			if base != 0 {
				shifted, okShift := rebaseChainQual(pred, base)
				if !okShift {
					return nil, nil, nil, nil, nil, false
				}
				pred = shifted
			}
			onQuals = append(onQuals, chainOnQual{pred: pred, belowNullable: below(members(lk.loLeft, lk.hiRight))})
		default:
			return nil, nil, nil, nil, nil, false
		}
	}
	return scans, widths, onQuals, outer, semiAnti, true
}

// buildLeafSpans builds extractSearchLeaves's per-leaf (lo, hi) table
// (M0142-0008a-3i-plumbing-b2 design doc §25.3/§26): every REAL leaf keeps
// exactly the column-index range a plain walk-order cumulative sum would
// give it, computed while SKIPPING synthetic leaves' widths, so a later real
// leaf's range is never shifted by an earlier synthetic one — §25.1's traced
// `qualAC` misattribution, where a real leaf following an admitted Semi/Anti
// link inherited that link's RHS leaf's stolen column range. Every SYNTHETIC
// (Semi/Anti RHS) leaf's range is instead appended AFTER the total real
// width, in walk order among themselves. `semiAnti[*].rhs` marks which walk
// positions are synthetic; every other leaf is real. With no semiAnti links
// — still the only production shape today, since every corpus chain that
// could carry one declines earlier at the leaf-count gate — this reduces to
// the old plain cumulative sum.
func buildLeafSpans(widths []int, semiAnti []semiAntiChainLink) []leafSpan {
	var synthetic RelSet
	for _, lk := range semiAnti {
		synthetic |= lk.rhs
	}
	spans := make([]leafSpan, len(widths))
	realOffset := 0
	for i, w := range widths {
		if synthetic&leafRangeRelSet(i, i+1) != 0 {
			continue
		}
		spans[i] = leafSpan{lo: realOffset, hi: realOffset + w}
		realOffset += w
	}
	syntheticOffset := realOffset
	for i, w := range widths {
		if synthetic&leafRangeRelSet(i, i+1) == 0 {
			continue
		}
		spans[i] = leafSpan{lo: syntheticOffset, hi: syntheticOffset + w}
		syntheticOffset += w
	}
	return spans
}

// remapWalkOrderFlatToSpans re-expresses `e`'s `ColumnRef.Index` values from
// `extractSearchLeaves`'s own WALK-ORDER flat column space — leaf i's columns
// occupy `[sum(widths[:i]), sum(widths[:i])+widths[i])`, the order the walk
// visited leaves in — into `buildLeafSpans`'s output space, `spans`.
// M0142-0008a-3i-plumbing-c20 (design doc §56): the two spaces coincide only
// when no REAL leaf follows a semiAnti link's opaque RHS leaf in walk
// order — `buildLeafSpans` relocates every synthetic leaf's span out-of-band,
// after the total width of every real leaf, so a later real leaf inherits
// the walk-order-flat range a synthetic leaf actually occupies. A `semiAnti`
// link's `pred` — rebased into walk-order-flat terms by
// `rebaseSemiAntiChainQual` while the walk still had it in hand, before any
// LATER leaf's width was knowable — must therefore be re-targeted here, once
// `widths` is complete and `spans` exists, before `relidsOfExpr`
// (which reads `spans`, not walk order) ever sees it.
func remapWalkOrderFlatToSpans(e Expr, widths []int, spans []leafSpan, pulledBase, pulledLeaves int, leafPerm []int) (Expr, bool) {
	if e == nil {
		return nil, true
	}
	prefix := make([]int, len(widths)+1)
	for i, w := range widths {
		prefix[i+1] = prefix[i] + w
	}
	// `widths` is the PRE-SPLICE walk table; `spans` is the problem's own
	// (post-splice) table. The pulled leaves were inserted at walk
	// position `pulledBase`, so a walk leaf at-or-above it lands at
	// problem index `+ pulledLeaves`. With `pulledLeaves` == 0 this is
	// the identity — the pre-slice-2 shape.
	// M0145-0016 composes a SECOND translation on top: after the splice, a
	// chain whose synthetic leaves were not already the tail is stably
	// partitioned, and `leafPerm` maps the post-splice position to its final
	// one. The permutation is column-NEUTRAL — `buildLeafSpans` assigns real
	// spans in position order and synthetic spans out-of-band after them, and
	// a stable partition preserves both relative orders, so every span's `lo`
	// is unchanged and only the index holding it moves. That is precisely
	// what makes composing the two translations safe.
	problemIndex := func(walkLeaf int) int {
		spliced := walkLeaf
		if walkLeaf >= pulledBase {
			spliced = walkLeaf + pulledLeaves
		}
		if spliced >= 0 && spliced < len(leafPerm) {
			return leafPerm[spliced]
		}
		return spliced
	}
	leafOf := func(walkOrderFlat int) (int, bool) {
		for i := range widths {
			if walkOrderFlat >= prefix[i] && walkOrderFlat < prefix[i+1] {
				return i, true
			}
		}
		return 0, false
	}
	failed := false
	out, ok := cloneExprRefs(e, scopeVeto, exprRewriter{
		Rewrite: func(x Expr) Expr {
			cr, isCol := x.(*ColumnRef)
			if !isCol {
				return x
			}
			leaf, found := leafOf(cr.Index)
			if !found || problemIndex(leaf) >= len(spans) {
				failed = true
				return x
			}
			pi := problemIndex(leaf)
			cr.Index = spans[pi].lo + (cr.Index - prefix[leaf])
			return x
		},
	})
	if !ok || failed {
		return nil, false
	}
	return out, true
}

// pgShapedOffsetChecksOK implements design doc §31.3 item 2:
// `tryPGShapedJoinSearch`'s per-leaf offset-agreement check, widened to
// skip the NON-EMITTING leaves — M0145-0005 slice 2 widened the set a
// second time: where it used to cover only synthetic (Semi/Anti RHS)
// leaves, it now covers every leaf at-or-above `nReal`: the pulled
// bodies' real leaf items (no ctx.bindings entry — nothing to check
// against) and the extracted synthetic tail alike. The caller passes the
// set directly (`leafRangeRelSet(nReal, len(scans))` — the tail
// invariant makes that exactly pulled ∪ extracted) rather than a link
// list.
//
// A plain index-for-index comparison of `spans[i]` against
// `bindingOffsets[i]` (real, FROM-clause-derived offsets, one per real
// leaf) breaks the moment a non-emitting leaf precedes a real one —
// every real leaf at-or-after it shifts by however many non-emitting
// leaves came first. This walks `spans` with `i` and `bindingOffsets`
// with a SEPARATE counter that only advances past emitting leaves
// (there is no real-FROM oracle to check a non-emitting leaf against,
// so it is simply skipped).
//
// (Item 3, the spine-offset check, went with the legacy outer-spine peel
// in M0145-0008.) With `nonEmitting` zero this reduces exactly to the
// plain per-index check. Direct unit-test calls exercise the non-empty
// arithmetic.
func pgShapedOffsetChecksOK(spans []leafSpan, nonEmitting RelSet, bindingOffsets []int) (declineReason string, ok bool) {
	j := 0
	for i := range spans {
		if nonEmitting&leafRangeRelSet(i, i+1) != 0 {
			continue
		}
		if j >= len(bindingOffsets) || bindingOffsets[j] != spans[i].lo {
			return "offset-disagreement", false
		}
		j++
	}
	return "", true
}

// chainOnQual is one INNER link's `ON` qual as the walk flattened it, plus the
// union of the nullable sides of every admitted outer link STRICTLY BELOW that
// link — C-04c.
//
// The set is the whole reason the field exists. An inner link's qual may be
// placed anywhere at or above its own join (file header), and until C-04c every
// admitted inner link sat BELOW every admitted outer one, so "at or above its
// own join" was automatically "at or above every outer link" and the licence
// was unconditional. Admitting an outer link below an inner one breaks that:
// `a LEFT JOIN b ON a.x = b.x JOIN c ON b.y IS NULL` has an inner `ON` conjunct
// reading the LEFT link's NULLABLE side, and
// `partitionConjunctsForJoinPlanning` — which has no nullable-side guard —
// would make it a leaf-local filter on `b`, evaluated BELOW the join that
// produces the NULLs. `IS NULL` then selects `b` rows rather than unmatched `a`
// rows and the statement returns different rows, which is finding-1's shape
// one level up.
//
// `belowNullable` is in leaf-index space, like `outerChainLink`'s sides, so the
// consumer can test it against `relidsOfExpr(…, spans)` directly.
type chainOnQual struct {
	pred          Expr
	belowNullable RelSet
}

// rebaseChainQual re-expresses a chain qual written in ONE FROM item's own
// coordinates (`planFromItem` resolves a chain's quals against that item's
// `leftCtx`, which starts at column 0) in the STATEMENT's coordinates, which
// is what every leaf-index and `spans` computation below the seam speaks.
// `delta` is the column offset of the link's leftmost leaf — the item's own
// start, since a FROM item's chain is left-deep.
//
// It is `cloneExprRefs` and not `shiftColumnRefsBy`, and the difference is the
// one the file header calls a correctness statement. `shiftColumnRefsBy` is a
// hand-written type switch over a SUBSET of the Expr types (13 of 32, pinned by
// `exprwalk_inventory_test.go`) that answers `return e` for the rest, so a
// ColumnRef nested inside an unenumerated node would come back UNSHIFTED —
// reading a different relation's column, a wrong answer rather than a lost
// plan. `cloneExprRefs` is built on `exprChildSlots`, which a build-time gate
// (`exprwalk_exhaustive_test.go`) keeps exhaustive over all 32 types in both
// directions, and it ABORTS instead of no-opping when it meets one it does not
// know. So the unsafe half of the header's decline is answered by the driver,
// not by the caller's diligence.
//
// `scopeVeto` declines any qual containing a sublink or other inner plan: the
// inner plan's own coordinate space is not this one, its correlated references
// are `OuterColumnRef`s resolved against a scope this shift knows nothing
// about, and no driver in this package descends a subplan. Declining is the
// conservative answer — the statement falls back to the syntactic tree, which
// carries the qual on its own node in its own coordinates.
func rebaseChainQual(e Expr, delta int) (Expr, bool) {
	if e == nil {
		return nil, true
	}
	if delta == 0 {
		return e, true
	}
	out, ok := cloneExprRefs(e, scopeVeto, exprRewriter{
		// The node handed to Rewrite is already the fresh shallow clone
		// `cloneExprRefs` made, so mutating it cannot touch the tree the
		// pre-search pipeline still holds (the seam may yet DECLINE, and a
		// decline must return `node`/`pred` untouched).
		Rewrite: func(x Expr) Expr {
			if cr, isCol := x.(*ColumnRef); isCol {
				cr.Index += delta
			}
			return x
		},
	})
	if !ok {
		return nil, false
	}
	return out, true
}

// rebaseSemiAntiChainQual re-expresses a semi/anti chain link's qual (the
// folded LeftKey=RightKey equality plus any lifted Predicate residual) from
// unnestExistsExpr's own MIXED convention into the walk's flat leaf-index
// space. unnestExistsExpr writes the outer operand of every ColumnRef
// 0-based in the outer's OWN schema and the inner operand as
// `outerWidth + subcol` (unnest.go:4694, `outerWidth = len(j.Left.Output())`
// at synthesis time) — a single hash-joined padded row convention, not a
// flat-leaf one.
//
// `rebaseChainQual`'s single additive `delta` is only a correct translation
// of that convention when `j.Left` contributes exactly `outerWidth` flat
// leaves to the walk, i.e. an UNCHAINED link. For a chained link — a later
// semiAnti link whose `j.Left` already has an earlier link's opaque RHS leaf
// spliced into it (c7, design doc §41.3) — the walk counts MORE flat leaves
// under `j.Left` than `outerWidth` (the extra sibling leaf), so the outer
// operand must still shift by `base` (the true original outer's leaves are
// always the FIRST leaves the walk appends under `j.Left`, chained or not)
// while the inner operand must shift to `rightBase + (cr.Index - outerWidth)`
// instead — `rightBase` is the flat-space position where `j.Right`'s own
// opaque leaf starts, which already absorbs any extra sibling leaves via
// the walk's own leaf count.
func rebaseSemiAntiChainQual(e Expr, outerWidth, base, rightBase int) (Expr, bool) {
	if e == nil {
		return nil, true
	}
	if base == 0 && rightBase == outerWidth {
		return e, true
	}
	out, ok := cloneExprRefs(e, scopeVeto, exprRewriter{
		Rewrite: func(x Expr) Expr {
			if cr, isCol := x.(*ColumnRef); isCol {
				if cr.Index < outerWidth {
					cr.Index += base
				} else {
					cr.Index = rightBase + (cr.Index - outerWidth)
				}
			}
			return x
		},
	})
	if !ok {
		return nil, false
	}
	return out, true
}

// outerChainLink is one OUTER link `extractSearchLeaves` admitted into the
// flattened chain: which leaves it preserves, which it null-extends, and the
// `ON` qual it was written with. C-04a builds these for LEFT links; C-04b adds
// RIGHT links, recorded AS the LEFT join they reduce to (`reduceRightLink`),
// so `jointype` is always `parser.JoinLeft` and `nullable` may be a
// multi-leaf range (a RIGHT link's whole left prefix).
//
// The sides are LEAF-INDEX relsets — bit i is the i'th leaf the walk appended,
// which is the FROM-binding index (03 §6.1's leaf-numbering guarantee) and
// therefore the same space `relidsOfExpr(…, spans)` answers in. That is
// what lets the seam decide, per conjunct, whether a qual reaches a nullable
// side without re-deriving the chain.
type outerChainLink struct {
	jointype             parser.JoinType
	preserved, nullable  RelSet
	pred                 Expr
}

// semiAntiChainLink is the SEMI/ANTI analogue of outerChainLink, kept as its
// own type rather than a `jointype`-discriminated arm of outerChainLink
// (M0142-0008a-3i-plumbing, design doc §15 item 2): SEMI/ANTI never
// null-extends in either direction (they emit the outer row only), so `outerChainLink`'s
// preserved/nullable fields, and every consumer built on that NULL-extension
// contract (`outerOnQualsOK`, `deriveOuterLinkConstants`), do not apply and
// must not be reused by encoding one side as "nullable" purely to satisfy
// their arithmetic — §15 found that trap live. `lhs`/`rhs` are the two
// disjoint LEAF-INDEX relsets `extractSearchLeaves` would flatten a SEMI/ANTI
// join's syntactic sides into, mirroring `SpecialJoinInfo.SynLefthand`/
// `SynRighthand` for the same join (`existsUnnestSJInfo`, unnest.go).
//
// NOT YET PRODUCED by `extractSearchLeaves` — landed here, with its
// consumers below, as inert/unit-tested-only infrastructure ahead of the
// walk-extension step, which is coupled to a separate, larger change
// (planner.go's pre-unnest `origChain` snapshot and predp.go's pinned-spine
// descend loop both currently prevent any SEMI/ANTI node from ever reaching
// `extractSearchLeaves`, so extending the walk alone would be dead code —
// see design doc §21).
type semiAntiChainLink struct {
	jointype parser.JoinType
	lhs, rhs RelSet
	pred     Expr
	// M0142-0008a-3i-plumbing-c4 (design doc §36, gap 4's own dependency):
	// the same `*SpecialJoinInfo` the walk already renumbers in place at the
	// append site below (`j.SJInfo`, real leaf-index `SynLefthand`/
	// `SynRighthand`/`MinLefthand`/`MinRighthand`) — nil if the source
	// `*Join` never carried one. `semiAntiLinksHaveSJInfos` matches against
	// this pointer's fields, not a freshly built one, so the two must never
	// drift apart.
	sjinfo *SpecialJoinInfo
	// flattened is set when the source `*Join` carried `FlattenedRHS` —
	// the body's own FROM items were spliced in as real scan leaves rather
	// than one opaque subtree (M0142-0008a-3i-route-a step 2). `rhs` then
	// spans every decomposed leaf (multi-bit), and each leaf gets the real
	// base-relInfo path (catalog stats + leaf-local filters) instead of the
	// opaque `EstimateRows` treatment.
	flattened bool
	// bodyQuals are the flattened body's own conjuncts (non-correlation
	// WHERE / inner-join quals), rebased into the walk's flat column space
	// beside `pred` and remapped to leaf-span space with it after the
	// walk. They join `conjuncts` at the same point `pred` does, so a
	// body-local restriction becomes a leaf-local filter and a body
	// spanning qual becomes an intra-RHS join clause — exactly
	// `distribute_qual_to_rels`'s shape inside PG's pulled-up RHS. Empty
	// for opaque links.
	bodyQuals []Expr
	// realLeaf is set when `rhs` names REAL joinlist leaf items — the
	// deferred-band numbering `extractScopeLeaves` emits for a
	// chain-extracted SEMI/ANTI link under the jointree pipeline
	// (M0145-0005 slice 6). Such a link's `pred`/`bodyQuals` are already
	// in leaf-span space (the canonical emission makes the walk-order →
	// span remap unnecessary) and its `sjinfo` is the deconstruction's own
	// `*SpecialJoinInfo` from `ctx.joinInfoList`, not a renumbered
	// placeholder. When false, `rhs` names synthetic tail leaves and the
	// legacy remap/renumber machinery applies.
	realLeaf bool
}

// semiAntiLinksHaveSJInfos is `outerLinksHaveSJInfos`'s SEMI/ANTI analogue:
// every admitted link must be backed by a real `SpecialJoinInfo` the search's
// legality machinery already knows about, matched by jointype and by the two
// syntactic sides (no preserved/nullable distinction to match).
func semiAntiLinksHaveSJInfos(links []semiAntiChainLink, list []*SpecialJoinInfo) bool {
	for _, lk := range links {
		found := false
		for _, sj := range list {
			if sj != nil && sj.Jointype == lk.jointype &&
				sj.SynLefthand == lk.lhs && sj.SynRighthand == lk.rhs {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// semiAntiOnQualsOK is `outerOnQualsOK`'s SEMI/ANTI analogue, simplified per
// design doc §15's finding that SEMI/ANTI's contract is strictly narrower
// than an outer join's: "a valid equi-correlation between two disjoint
// RelSets," with no preserved-side-only or nullable-side-only placement
// question to answer (a RHS-only conjunct would already have been pushed
// into the EXISTS body's own opaque leaf by the unnest rewrite, before this
// link is ever built). Every conjunct of the link's predicate must therefore
// span BOTH `lhs` and `rhs` and be one the search itself will place
// (`searchConsumes`); anything else — a conjunct confined to one side, or one
// the search cannot attribute — declines, mirroring `outerOnQualsOK`'s own
// conservative default for a shape it does not recognize.
func semiAntiOnQualsOK(links []semiAntiChainLink, spans []leafSpan) bool {
	for _, lk := range links {
		if lk.pred == nil {
			return false
		}
		for _, c := range splitAnd(lk.pred) {
			rs, ok := relidsOfExpr(c, spans)
			if !ok || rs == 0 || !relsSubset(rs, lk.lhs|lk.rhs) {
				return false
			}
			if !relsOverlap(rs, lk.lhs) || !relsOverlap(rs, lk.rhs) {
				return false
			}
			if !searchConsumes(c, spans) {
				return false
			}
		}
	}
	return true
}

// chainOnQualPreds is the bare predicate list of a `chainOnQual` slice, for the
// two consumers that ask a question about the EXPRESSIONS alone (outer-reference
// detection) rather than about where they sit in the chain.
func chainOnQualPreds(qs []chainOnQual) []Expr {
	if len(qs) == 0 {
		return nil
	}
	out := make([]Expr, len(qs))
	for i, q := range qs {
		out[i] = q.pred
	}
	return out
}

// leafRangeRelSet is the relset of the half-open leaf range [lo, hi).
func leafRangeRelSet(lo, hi int) RelSet {
	var rs RelSet
	for i := lo; i < hi; i++ {
		rs |= 1 << uint(i)
	}
	return rs
}

// chainCarriesLateral reports whether the pre-search join chain contains a
// LATERAL dependency — an item whose rows are computed per row of an item to
// its left.
//
// The join search chooses an order, so a LATERAL item may not enter it: the
// dependency is not expressible as a clause and reordering across it produces
// wrong rows rather than slow ones. Both spellings are checked because
// `planFromClause`/`planFromItem` mark the join they build (`Join.Lateral`)
// while a FROM-clause SRF's outer references live on the leaf itself
// (`nodeReferencesOuter`), and `extractSearchLeaves` — which flattens the chain
// — discards the first of those.
//
// M0127-P5.9-r: it descends exactly the links that walk flattens. A LATERAL on
// the right of an explicit `JOIN` is marked on the INNER node
// (planner.go:2261-2270), so checking only CROSS links would have let the one
// shape the search must never reorder in through the new door.
func chainCarriesLateral(n Node) bool {
	if n == nil {
		return false
	}
	// C-04a/b: it descends exactly the links `extractSearchLeaves` flattens,
	// which now includes LEFT and RIGHT. An admitted LATERAL outer link must
	// not reorder across its dependency any more than an inner one may, and
	// the marker lives on the chain node the flattening discards.
	if j, ok := n.(*Join); ok && (j.Type == JoinTypeCross || j.Type == JoinTypeInner || j.Type == JoinTypeLeft || j.Type == JoinTypeRight) {
		return j.Lateral || chainCarriesLateral(j.Left) || chainCarriesLateral(j.Right)
	}
	// M0142-0008a-3i-plumbing-c14 (design doc §48/§49): `extractSearchLeaves`
	// (with `admitSemiAnti` now unconditionally true in production, b2 step
	// (iii)) ALSO descends into a Semi/Anti join's `Left` — its own semiAnti
	// arm's `walk(j.Left, preserved)` — while its `Right` stays one opaque,
	// never-decomposed leaf regardless of what it contains. Before this fix
	// this function had no matching arm: a Semi/Anti join fell straight to
	// the `nodeReferencesOuter` fallback below, which asks a DIFFERENT
	// question ("does an OuterColumnRef here escape unbound") rather than
	// this function's own coarse "is a Lateral join reachable here at all" —
	// a Lateral join nested inside a Semi/Anti's `Left` (the exact shape a
	// pre-DP-unnest join-order search, predp.go's Phase A, splices in when
	// its own winning tree contains a parameterized index probe) has its
	// `OuterColumnRef` correctly bound by its own immediate parent, so it
	// never reads as "escaping" — the decline never fired, and
	// `extractSearchLeaves` went on to flatten the Lateral join's `Left`/
	// `Right` into two independent leaves, corrupting the outer-parameterized
	// probe into a plain per-relation leaf (§48's live-traced crash). `Right`
	// is excluded from this recursion because it mirrors the walk exactly:
	// the walk never decomposes it, so a Lateral join buried inside it is
	// never at risk of being split.
	if j, ok := n.(*Join); ok && (j.Type == JoinTypeSemi || j.Type == JoinTypeAnti) {
		return chainCarriesLateral(j.Left)
	}
	return nodeReferencesOuter(n)
}

// searchTupleFraction is `preprocess_limit`'s answer (planner.c:2577) for a
// statement whose LIMIT/OFFSET have not been resolved yet.
//
// The join search runs long before `planSelect` builds its `*Limit` node, and
// `root->tuple_fraction` must be fixed BEFORE the first rel exists
// (`build_simple_rel` reads it while constructing one, relnode.c:211 — see
// `buildInitialRels`). Resolving the clauses early instead is not a free
// reordering: `resolveExpr` on a `LIMIT (SELECT …)` plans a subquery, and doing
// that twice would plan it twice. So the clause is read at the PARSE level and
// only a literal is treated as known.
//
// That is upstream's own division, one const-fold short of it: PG runs
// `estimate_expression_value` first, so `LIMIT 5 + 5` and a bound `LIMIT $1`
// are constants to PG and are the 10 % punt here — the same gap
// `limitClauseEstimate` already carries (ledger row 2026-08-05), now reachable
// from production rather than only from a test.
func searchTupleFraction(limit, offset parser.Expr) float64 {
	l, o := limitParseConst(limit), limitParseConst(offset)
	if l == nil && o == nil {
		return 0
	}
	tf, _ := preprocessLimit(&Limit{Limit: l, Offset: o}, 0)
	return tf
}

// limitParseConst renders an unresolved LIMIT/OFFSET clause as the resolved
// node `limitClauseEstimate` reads: nil for an absent clause, the literal for a
// constant one, and a `*ParamRef` — which `constInt` declines — for anything
// else, so a present-but-unknown clause takes the 10 % punt rather than reading
// as absent.
func limitParseConst(p parser.Expr) Expr {
	if p == nil {
		return nil
	}
	if _, isNull := p.(*parser.NullConst); isNull {
		return &NullConst{}
	}
	if ic, isInt := p.(*parser.IntegerConst); isInt {
		return &IntegerConst{Value: ic.Value}
	}
	return &ParamRef{}
}

// seamLeafBinding builds the `rangeBinding` for a seam leaf that the pull-up
// spliced in, and reports whether the leaf kind is one the search can price at
// all. It is the single admission point for what used to be two copies of
// `scan.(*SeqScan)` — the `pulled-leaf-not-scan` and `flat-leaf-not-scan`
// checks, which M0145-0011's scope (c) measured to be ONE invariant held at
// two sites (relaxing only `flattenPulledBodyTree`, the producer, merely moved
// 30 TPC-DS declines from the pull-up census to the seam census).
//
// Two leaf kinds are admissible, and the difference between them is the whole
// point:
//
//   - `*SeqScan` — a real base relation. `table`/`alias` come off the scan and
//     the leaf is priced from catalog statistics.
//   - `*CTEScan` — a DERIVED input. `table` stays nil deliberately: a CTE
//     scan carries no catalog statistics, and a nil `table` is how the leaf
//     expresses that downstream (the cardinality fallback in
//     `initialRelRows`, not the catalog-stats path). M0145-0013 admitted the
//     leaf ahead of M0145-0018's firewall removal — the ordering was
//     "admission machinery first, relaxation last", and both have landed.
//
// `pullCtx`/`k` are the body-order hand-through the task asks for: the pull-up
// already recorded each body's own `rangeBinding` (`jtPulledBody.bodyBindings`,
// whose comment reserves them for exactly this), so a pulled leaf takes its
// alias from the body's binding rather than from a re-derived guess. Only the
// OFFSET is re-stamped, because the problem's span — not the body-local
// numbering — is the coordinate space the search works in. Pass `nil` when the
// caller has no body-order index (the flattened-link leaves are numbered in
// walk order, not body order).
func seamLeafBinding(scan Node, offset int, pullCtx *resolveContext, k int) (rangeBinding, bool) {
	b := rangeBinding{offset: offset}
	if pullCtx != nil {
		if pb, ok := pulledBodyBinding(pullCtx, k); ok {
			b = pb
			b.offset = offset
		}
	}
	switch x := scan.(type) {
	case *SeqScan:
		b.table = x.Table
		if b.alias == "" {
			b.alias = x.Alias
		}
	case *ForeignScan:
		b.table = x.Table
		if b.alias == "" {
			b.alias = x.Alias
		}
	case *CTEScan:
		// No catalog table, by construction. `seamLeafRelInfo` routes on
		// exactly this nil to the statistics-free pricing path.
		b.table = nil
		if b.alias == "" {
			b.alias = x.Alias
		}
	default:
		// M0145-0008aa: a pulled ANY body that is not simple is ONE leaf
		// holding the body's whole plan — PG's un-flattened subquery RTE.
		// The body binding carries the derived table's synthetic
		// `*catalog.Table` (column names only, no statistics); drop it so
		// the leaf prices from its plan like a CTE leaf does.
		if pullCtx == nil || !pulledLeafIsDerived(pullCtx, k) {
			return rangeBinding{}, false
		}
		b.table = nil
	}
	return b, true
}

// pulledBodyBinding returns the k-th pulled leaf's body-side binding, counting
// across bodies in the order `splicePulledLeaves` laid them into the problem.
func pulledBodyBinding(ctx *resolveContext, k int) (rangeBinding, bool) {
	pu := ctx.jtPullup
	if pu == nil || k < 0 {
		return rangeBinding{}, false
	}
	for _, body := range pu.bodies {
		if k < len(body.bodyBindings) {
			return body.bodyBindings[k], true
		}
		k -= len(body.bodyBindings)
	}
	return rangeBinding{}, false
}

// pulledLeafIsDerived reports whether the k-th pulled leaf (the same body-order
// count `pulledBodyBinding` uses) is a derived body's single opaque leaf.
func pulledLeafIsDerived(ctx *resolveContext, k int) bool {
	pu := ctx.jtPullup
	if pu == nil || k < 0 {
		return false
	}
	for _, body := range pu.bodies {
		if k < len(body.bodyBindings) {
			return body.derived
		}
		k -= len(body.bodyBindings)
	}
	return false
}

// pulledLeafUniqueOutput reports whether the k-th pulled leaf is a derived
// body whose output column PG's estimator treats as unique (M0145-0008ab).
func pulledLeafUniqueOutput(ctx *resolveContext, k int) bool {
	pu := ctx.jtPullup
	if pu == nil || k < 0 {
		return false
	}
	for _, body := range pu.bodies {
		if k < len(body.bodyBindings) {
			return body.derived && body.uniqueOutput
		}
		k -= len(body.bodyBindings)
	}
	return false
}

// seamLeafRelInfo prices a spliced seam leaf, routing on whether the binding
// names a real catalog relation.
//
// The derived arm is not new machinery: it is the same pricing the seam
// already applies to an opaque Semi/Anti RHS leaf a few lines below — read the
// subtree with `EstimateRows` and apply the local filter's selectivity on top.
// That is the right tool here for the reason the opaque arm states: both
// `estimateBaseRelInfo` and `applyRelSizeFallback` read `binding.table`, and
// with it nil `estimateTableRowsFallback` returns 0 outright, flooring the leaf
// at a ZERO row estimate instead of a sane one.
//
// `EstimateRows(*CTEScan)` recurses the body, which is goopg's equivalent of
// `set_cte_size_estimates` propagating the subplan's `plan_rows`
// (postgres/src/backend/optimizer/path/allpaths.c). No per-column statistics
// are synthesised for the derived leaf, deliberately: M0145-0009's census
// established that the remaining CTE-output column asks are columns PG itself
// leaves unknown, so inventing them would be precision the oracle does not have
// either.
func seamLeafRelInfo(i int, b rangeBinding, scan Node, local Expr, cat catalog.Catalog) baseRelInfo {
	if b.table != nil {
		info := estimateBaseRelInfo(b, scan, local)
		info.bindingIdx = i
		applyRelSizeFallback(&info, b, scan, local, cat)
		return info
	}
	baseRows := EstimateRows(scan)
	return baseRelInfo{
		bindingIdx:   i,
		baseRows:     baseRows,
		filteredRows: applyLocalFilterSelectivity(baseRows, b, scan, local),
		// M0146-0049g: a derived leaf whose body is a simple UNION ALL
		// (a pulled ANY sublink's `(<body>) AS ANY_subquery`) keeps its
		// appendrel mark, as estimateBaseRelInfo's catalog branch does.
		// Without it addParameterizedAppendPaths skipped the leaf, and
		// `x IN (SELECT … UNION ALL SELECT …)` never got the
		// parameterised Append PG's Nested Loop Semi Join probes.
		appendrel: b.appendrel,
	}
}

// identityLeafPerm is the no-op leaf permutation: position i stays at i. It is
// what every chain whose synthetic leaves already occupy the tail uses, so the
// permutation machinery costs those chains nothing and cannot change them.
func identityLeafPerm(n int) []int {
	perm := make([]int, n)
	for i := range perm {
		perm[i] = i
	}
	return perm
}

// stableSyntheticTailPerm builds the permutation that restores the seam's
// construction contract: every synthetic (Semi/Anti RHS) leaf in a tail slot.
//
// It is a STABLE partition, and the stability is load-bearing rather than
// cosmetic. Real leaves carry the emitting column space: `buildLeafSpans`
// assigns their spans in position order, so preserving their relative order
// preserves every column offset exactly. Synthetic leaves are assigned
// out-of-band after the real total, so preserving THEIR relative order does
// the same for them. The result is that only position masks move — no column
// coordinate is renumbered — which is the property `remapWalkOrderFlatToSpans`
// relies on when it composes this translation with the pulled-splice one.
//
// The shape this exists for is the demoted-ANTI mid-chain walk
// `[real, synthetic, real]` (`web_sales ANTI web_returns JOIN date_dim`,
// TPC-DS Q78), which maps to [0, 2, 1].
func stableSyntheticTailPerm(synthetic RelSet, n int) []int {
	perm := make([]int, n)
	next := 0
	for i := 0; i < n; i++ {
		if synthetic&leafRangeRelSet(i, i+1) == 0 {
			perm[i] = next
			next++
		}
	}
	for i := 0; i < n; i++ {
		if synthetic&leafRangeRelSet(i, i+1) != 0 {
			perm[i] = next
			next++
		}
	}
	return perm
}

// permuteRelSet re-expresses a leaf-index mask under `perm`.
func permuteRelSet(rs RelSet, perm []int) RelSet {
	out := RelSet(0)
	for i := 0; i < len(perm); i++ {
		if rs&(RelSet(1)<<uint(i)) != 0 {
			out |= RelSet(1) << uint(perm[i])
		}
	}
	return out
}

// applyLeafPerm moves every position-indexed piece of seam state onto the
// permuted numbering. The inventory is exhaustive on purpose — a mask left
// behind does not fail loudly, it silently names a different leaf, which is
// the class of fault that produced Q78's historical `translateToLayout` panic.
//
// `semiAnti[i].sjinfo` is a SHARED pointer whose own doc comment forbids it
// from drifting apart from the link's `lhs`/`rhs`, so it is mutated in place
// rather than rebuilt.
func applyLeafPerm(perm []int, scans *[]Node, widths *[]int, semiAnti []semiAntiChainLink, outer []outerChainLink, onQuals []chainOnQual) {
	n := len(perm)
	newScans := make([]Node, n)
	newWidths := make([]int, n)
	for i := 0; i < n && i < len(*scans); i++ {
		newScans[perm[i]] = (*scans)[i]
		newWidths[perm[i]] = (*widths)[i]
	}
	*scans = newScans
	*widths = newWidths
	for i := range semiAnti {
		semiAnti[i].lhs = permuteRelSet(semiAnti[i].lhs, perm)
		semiAnti[i].rhs = permuteRelSet(semiAnti[i].rhs, perm)
		if sj := semiAnti[i].sjinfo; sj != nil {
			sj.SynLefthand = permuteRelSet(sj.SynLefthand, perm)
			sj.SynRighthand = permuteRelSet(sj.SynRighthand, perm)
			sj.MinLefthand = permuteRelSet(sj.MinLefthand, perm)
			sj.MinRighthand = permuteRelSet(sj.MinRighthand, perm)
		}
	}
	for i := range outer {
		outer[i].preserved = permuteRelSet(outer[i].preserved, perm)
		outer[i].nullable = permuteRelSet(outer[i].nullable, perm)
	}
	for i := range onQuals {
		onQuals[i].belowNullable = permuteRelSet(onQuals[i].belowNullable, perm)
	}
}

// semiAntiPredHasKeyEq reports whether some AND-conjunct of pred is the
// equality `lk = rk`, in either orientation. The semi/anti link folds call it
// before adding the join's key equality to its predicate (M0145-0026a).
//
// The folds were written for the unnest rewrite, which keeps its primary
// equijoin out of Predicate. The LEFT->ANTI outer-join reduction that
// planFromItem builds keeps the ON equality in Predicate AND copies it into
// LeftKey/RightKey. Folding unconditionally therefore gave the search two
// restrictinfos for one clause (TPC-DS Q78: `wr_order_number =
// ws_order_number` and its commuted twin), and hashJoinCost charged one
// hash clause too many. PG holds one RestrictInfo per clause
// (hash_inner_and_outer, joinpath.c).
//
// exprEqual is fail-closed: an operand it cannot decide reads unequal, so an
// undecidable case folds as before rather than dropping a needed key.
func semiAntiPredHasKeyEq(pred, lk, rk Expr) bool {
	if pred == nil || lk == nil || rk == nil {
		return false
	}
	for _, c := range splitAnd(pred) {
		b, ok := c.(*BinaryOp)
		if !ok || b.Op != parser.OpEq {
			continue
		}
		if (exprEqual(b.Left, lk) && exprEqual(b.Right, rk)) ||
			(exprEqual(b.Left, rk) && exprEqual(b.Right, lk)) {
			return true
		}
	}
	return false
}

// linkScopeCols is an outer link's scope — the leaves of its two hands —
// as one representative column per leaf (the leaf's first column), the form
// `appendOJHeld` re-expresses in each joinlist problem's item coordinates.
func linkScopeCols(scope RelSet, spans []leafSpan) []int {
	var cols []int
	for t, sp := range spans {
		if t < maxSearchRels && scope&(RelSet(1)<<uint(t)) != 0 {
			cols = append(cols, sp.lo)
		}
	}
	return cols
}

// linkScopeHasColumns reports whether every leaf in the link's scope has at
// least one column, so `linkScopeCols` names each of them.
func linkScopeHasColumns(lk outerChainLink, spans []leafSpan) bool {
	scope := lk.preserved | lk.nullable
	for t, sp := range spans {
		if t < maxSearchRels && scope&(RelSet(1)<<uint(t)) != 0 && sp.hi <= sp.lo {
			return false
		}
	}
	return true
}
