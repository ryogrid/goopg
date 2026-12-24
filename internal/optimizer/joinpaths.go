package optimizer

// M0127-P5.4a — `add_paths_to_joinrel`, the unparameterised core: which quals a
// join applies for a given input order, and the hash / plain-nested-loop paths
// that go with them.
//
// PG oracle: `add_paths_to_joinrel` (joinpath.c:124), `hash_inner_and_outer`
// (:2220) with its `clause_sides_match_join` operand test (:2205-2231),
// `match_unsorted_outer`'s plain-nestloop arm and the `nestjoinOK` jointype
// gauntlet (:1833-1852), `build_joinrel_restrictlist` (relnode.c). Design:
// leftdeep-joins 03 §5.1, §5.3, §5.4; 05 §5 (multi-column hash keys).
//
// This is the OTHER half of the `joinRelBuilder` seam `makeJoinRel` calls
// (joinsearchlevel.go:52-57): `addPaths`. The interface's remaining method,
// `sizeJoinRel`, is still P5.6's, and the concrete builder that binds the two
// together arrives with it — a stand-in sizer here would be a second cost model
// to unpick later, which is the exact thing the seam exists to avoid. So
// nothing calls this from `planSelect` yet either, and `GOOPG_PGSHAPED_DP`
// stays OFF; it is validated in isolation by `joinpaths_test.go`.
//
// The arms have arrived one slice at a time and each lives beside its oracle:
// hash and plain nested loop here (P5.4a), the parameterised NLI arm in
// `joinpathsnli.go` (P5.4b-ii-b-1), the explicit-sort merge arm in
// `joinpathsmerge.go` (P5.4c-i). What is still deliberately NOT generated, each
// because it needs a mechanism the search does not yet have, and each carrying a
// deferral-ledger row:
//
//   - Memoize paths — P5.4b-ii-b-2. `get_memoize_path` (joinpath.c:562) wraps
//     an NLI inner in a cache when the outer key's distinct count is low
//     enough that the cache pays for itself; goopg has the executor operator
//     (`operators_memoize.go`) but no path-level eligibility or cost for it.
//     It and the 03 §5.2 constructor binding contract both need a built Node
//     rather than a Path, so they attach to P5.5's `createPlan` arms.
//   - `generate_mergejoin_paths` (joinpath.c:1564) — P5.4c-ii, the merge arm
//     that exploits an ALREADY-ordered outer instead of sorting. Dead until
//     some path carries pathkeys, which no path in the search does yet.
//   - the jointype gauntlet and the FULL-without-usable-clause error contract
//     (03 §5.3). 03 §4.4 pins every outer/semi/anti construct OUTSIDE the
//     search as an opaque `PathPrebuilt` initial rel, so the only jointype that
//     can reach this function is INNER — for which `nestjoinOK` is
//     unconditionally true and a path therefore always exists. The gauntlet
//     becomes reachable code the moment `join_is_legal` inference lands, which
//     is the same event that relaxes the pin.

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/parser"
)

// nestJoinOK is match_unsorted_outer's jointype gauntlet (joinpath.c):
// "Nestloop only supports inner, left, semi, and anti joins". JOIN_RIGHT,
// JOIN_RIGHT_ANTI and JOIN_FULL set nestjoinOK = false (and JOIN_RIGHT_SEMI
// returns before any arm), so PG never runs a nested loop with the nullable
// side outer — the LEFT orientation of the same pair carries the nested
// loop instead. goopg's plain and materialised arms used to admit RIGHT, and
// TPC-DS Q72 SF1 elected a `Nested Loop Right Join` (promotion outer over a
// Materialize of the 2-row join) where PG has the LEFT nested loop with a
// Materialized promotion inner (M0146-0144). The parameterised arm
// (addNLIPaths) and the partial one (partialHashJoinTypeOK) already decline
// these types.
func nestJoinOK(jt parser.JoinType) bool {
	switch jt {
	case parser.JoinRight, parser.JoinRightAnti, parser.JoinRightSemi, parser.JoinFull:
		return false
	}
	return true
}

// splitJoinClauses divides a joinrel's restriction list into the clauses a
// keyed operator can KEY on for this pair of input relsets, and the residual
// the operator must evaluate per tuple.
//
// The test is PG's `clause_sides_match_join` (joinpath.c:2205): an equality is
// usable as a hash clause only when one operand is computable entirely on one
// side and the other operand entirely on the other. goopg's `restrictInfo`
// already carries that operand split (`leftRelids`/`rightRelids`, set only for
// an `isEquijoin`), so the test is a containment check rather than a re-walk of
// the expression.
//
// Why the split is per PAIR and not per clause: the same clause can be a key at
// one join and a residual at another. `a.x = b.y + c.z` keys {a} against {b,c},
// so at the pair ({a}, {b,c}) it is a hash clause; at ({a,b}, {c}) its right
// operand straddles both sides and no hash key can be formed, so it must be
// evaluated as an ordinary qual. Both placements are correct and both are
// reachable in the same search — which is why the key set cannot be computed
// once when the clause is built.
//
// Note what this function does NOT decide: WHETHER the clause applies at this
// join at all. That is `clausesFor`'s coverage rule (joinrestrict.go), applied
// by `makeJoinRel` before it ever calls here, and it is what implements 03
// §5.4's "lowest level whose relids it covers" — a clause fully contained in
// one side does not overlap the other and is therefore already gone. The two
// predicates are distinct and neither substitutes for the other, the same way
// `hasRelevantJoinClause` (the pair gate) is distinct from `clausesFor` (the
// placement test).
//
// Order is preserved from the input list, so the key set is deterministic.
func splitJoinClauses(outer, inner RelSet, clauses []*restrictInfo, hash bool) (keys, residual []*restrictInfo) {
	for _, ri := range clauses {
		if ri == nil {
			continue
		}
		// M0146-0224: a pushed-down restriction is never a hash or merge
		// clause (hash_inner_and_outer / select_mergejoin_clauses skip
		// RINFO_IS_PUSHED_DOWN at an outer join).
		if !ri.pushedDown && isKeyableFor(ri, outer, inner) && !unusableKey(ri.clause, hash) {
			keys = append(keys, ri)
			continue
		}
		residual = append(residual, ri)
	}
	return keys, residual
}

// unusableKey says that the operator of an equality is not hashjoinable (hash) or
// not mergejoinable.
func unusableKey(e Expr, hash bool) bool {
	eq, ok := e.(*BinaryOp)
	return ok && (hash && eq.NoHash || !hash && eq.NoMerge || recordEquality(eq) && !(hash && recordTextIsKey(eq)))
}

// recordEquality reports a comparison of whole rows. PostgreSQL merges and
// hashes them; goopg would compare the text of a row, see recordTextIsKey.
func recordEquality(eq *BinaryOp) bool {
	l, lok := eq.Left.(*RowExpr)
	r, rok := eq.Right.(*RowExpr)
	return lok && l.Whole || rok && r.Whole
}

// recordTextIsKey says that equal rows have the same text, as a hash key needs
// it: 1.0 and 1.00 do not.
func recordTextIsKey(eq *BinaryOp) bool {
	for _, side := range []Expr{eq.Left, eq.Right} {
		row, ok := side.(*RowExpr)
		if !ok {
			return false
		}
		for _, t := range row.Types {
			switch commonTypeCanonical(t.Name) {
			case "bool", "int2", "int4", "int8", "oid", "text", "varchar", "name", "date", "timestamp", "timestamptz", "uuid", "bytea":
			default:
				return false
			}
		}
	}
	return true
}

// fullJoinByLoop says that a FULL JOIN runs as a nested loop: a condition is an
// operator that PostgreSQL would merge or hash by the support functions of its
// operator family, which goopg cannot.
func fullJoinByLoop(jt parser.JoinType, clauses []*restrictInfo) bool {
	return jt == parser.JoinFull && slices.ContainsFunc(clauses, func(ri *restrictInfo) bool {
		if eq, ok := ri.clause.(*BinaryOp); ok && !ri.pushedDown && eq.Op == parser.OpEq && recordEquality(eq) {
			return !recordTextIsKey(eq)
		}
		x, ok := ri.clause.(*FuncCall)
		return ok && !ri.pushedDown && joinableCall(x)
	})
}

// mergeableKeys splits the hash-capable keys into the mergeclauses and the
// rest: a SubPlan key (restrictInfo.subplanKey) joins the residual, because a
// merge join would have to sort its inputs on an expression that runs a
// SubPlan (M0146-0207). Without SubPlan keys it returns its inputs unchanged.
func mergeableKeys(keys, residual []*restrictInfo) (mkeys, mres []*restrictInfo) {
	n := 0
	for _, ri := range keys {
		if ri != nil && ri.subplanKey {
			n++
		}
	}
	if n == 0 {
		return keys, residual
	}
	mkeys = make([]*restrictInfo, 0, len(keys)-n)
	mres = make([]*restrictInfo, 0, len(residual)+n)
	for _, ri := range keys {
		if ri != nil && ri.subplanKey {
			mres = append(mres, ri)
		} else {
			mkeys = append(mkeys, ri)
		}
	}
	return mkeys, append(mres, residual...)
}

// mergeAllowed is mergejoin_allowed (select_mergejoin_clauses, joinpath.c): the
// joins that emit unmatched inner rows need every clause to be a merge clause.
// A constant does not count, so FULL JOIN ON true is a merge join without a
// clause.
func mergeAllowed(jt parser.JoinType, residual []*restrictInfo) bool {
	if !useAllMergeClauses(jt) {
		return true
	}
	for _, ri := range residual {
		if ri.pushedDown {
			continue
		}
		if _, isConst := ri.clause.(*BooleanConst); !isConst && !constantFalseConjunct(ri.clause) {
			return false
		}
	}
	return true
}

// useAllMergeClauses is useallclauses of match_unsorted_outer.
func useAllMergeClauses(jt parser.JoinType) bool {
	return jt == parser.JoinRight || jt == parser.JoinRightAnti || jt == parser.JoinFull
}

// isKeyableFor is `clause_sides_match_join` for one clause: the equality's two
// operands must land on opposite sides of this join, in either order.
//
// A non-equality join qual (`a.x < b.y`) and an equality whose operands share a
// relation (`a.x = a.y + b.z`) never set `isEquijoin` and so are never keys —
// correctly, since neither has a two-sided operand split to hash on.
func isKeyableFor(ri *restrictInfo, outer, inner RelSet) bool {
	if !ri.isEquijoin || ri.leftRelids == 0 || ri.rightRelids == 0 {
		return false
	}
	if relsSubset(ri.leftRelids, outer) && relsSubset(ri.rightRelids, inner) {
		return true
	}
	return relsSubset(ri.leftRelids, inner) && relsSubset(ri.rightRelids, outer)
}

// jointypeForDirection is `populate_joinrel_with_paths`' per-jointype switch
// (joinrels.c:906-1029) reduced to the one question `addPathsToJoinrel` must
// answer for a SINGLE (outer, inner) call: which join does this direction
// perform, and may it be performed at all? C-03b
// (docs/design/planner-c03-jointype-search/DESIGN.md §4).
//
// Why ORIENTATION and not jointype alone. PG's switch calls
// `add_paths_to_joinrel` twice per pair and the two calls do not get the same
// jointype: a LEFT sjinfo yields JOIN_LEFT for (rel1, rel2) and JOIN_RIGHT for
// (rel2, rel1) (joinrels.c:932-939); SEMI yields JOIN_SEMI and JOIN_RIGHT_SEMI
// (:983-989); ANTI likewise (:1023-1029). So "is this legal" cannot be decided
// from the jointype — it is decided by whether THIS call's outer is the side
// that covers the SJI's LHS.
//
// `makeJoinRel` has already applied PG's `reversed` swap (joinrels.c:715-717),
// so on the FIRST of its two calls `outer` covers MinLefthand and `inner`
// covers MinRighthand — that is exactly what `joinIsLegal` matched on — and on
// the SECOND the containments fail. The gate is written as the containment test
// rather than as "decline the second call" so it stays correct for any caller,
// including the hand-built fixtures the C-03b/C-03d evidence runs on.
//
// The reversed direction is DECLINED rather than emitted as PG's
// JOIN_RIGHT_SEMI / JOIN_RIGHT_ANTI. That is a deliberate narrowing, not an
// oversight: goopg's executor has no RIGHT-SEMI/RIGHT-ANTI arms, so emitting
// them would produce plans nothing can execute. Withholding a path can only
// lose an optimisation, never produce a wrong answer, and nothing selects
// these paths today in any case. (C-06s ended the corresponding sentence for
// LEFT below: the commuted LEFT direction IS emitted now, because C-04a/C-04b
// put two-table outer joins into the search and Q13 proved the withheld
// direction is the winner there.)
//
// SEMI/ANTI contract. PG runs `hash_inner_and_outer` for JOIN_SEMI
// (joinpath.c:2229) and its executor early-outs on the first inner match.
// goopg's hash-join operator (`join_batch.go:340,363`) already implements the
// same early-exit/dedup semantics natively — it is not a plain INNER hash in
// disguise — (M0142-0008a-1 §5's trace-through). So
// `addPathsToJoinrel` offers a hash path for SEMI/ANTI the same as any other
// jointype (M0142-0008a-3(iii)) — see `mergeDeclined` below for what is
// STILL declined: the merge-join executor (`join_merge_stream.go`) has no
// such handling, so a merge path for SEMI/ANTI would multiply rows exactly
// the way this comment used to warn ALL keyed operators would.
//
// FULL is the same join in both directions (joinrels.c, JOIN_FULL). It has hash
// and merge paths only; if no clause allows one, the joinrel has no path and
// joinSearch raises errFullJoinConditions.
//
// uniqueSide is joinpath.c's private JOIN_UNIQUE_OUTER/JOIN_UNIQUE_INNER
// sentinel (joinpath.c:116-121, quoted in design doc §16.1): PG's own comment
// is explicit that these "are not allowed to propagate outside this module"
// — they ride alongside the real `parser.JoinType` (which stays JoinSemi)
// rather than replacing it, so the parser and executor never see one.
// `addPathsToJoinrel` demotes any non-`uniqueSideNone` result to
// `parser.JoinInner` before calling a builder; M0142-0008c-3b is what
// teaches `addNestLoopPath`/`addNLIPaths` to also substitute the named side's
// path with `createUniquePath`'s result — until it lands, this value names
// which side WOULD be substituted without yet substituting it.
type uniqueSide int

const (
	uniqueSideNone uniqueSide = iota
	uniqueSideOuter
	uniqueSideInner
)

// mergeUnique is a unique-ified side as the arms that read the rels' path
// lists see it: which side, and its `create_unique_path` result. The zero
// value is a plain pair.
type mergeUnique struct {
	side uniqueSide
	path *Path
	// innerUnique is the pair's extra->inner_unique (extraInnerUnique),
	// which get_memoize_path reads for the partial nested loop too.
	innerUnique bool
}

func jointypeForDirection(sjinfo *SpecialJoinInfo, outer, inner *RelOptInfo, cp costParams) (parser.JoinType, uniqueSide, bool) {
	// No SpecialJoinInfo: a plain inner join, which is what `joinIsLegal`
	// returns for every pair in a query with no outer/semi/anti join at all
	// (its `len(s.joinInfoList) == 0` fast path). Both directions are legal —
	// PG's JOIN_INNER arm, joinrels.c:908-921.
	if sjinfo == nil {
		return parser.JoinInner, uniqueSideNone, true
	}
	switch sjinfo.Jointype {
	case parser.JoinInner, parser.JoinCross:
		// A SpecialJoinInfo is never built for these, but a caller that
		// synthesises one must not accidentally take the outer-join path.
		return parser.JoinInner, uniqueSideNone, true
	case parser.JoinFull:
		return parser.JoinFull, uniqueSideNone, true
	case parser.JoinLeft:
		// Forward: the outer covers MinLefthand, the inner MinRighthand —
		// PG's JOIN_LEFT arm (joinrels.c:932-935).
		if relsSubset(sjinfo.MinLefthand, outer.Relids) && relsSubset(sjinfo.MinRighthand, inner.Relids) {
			return parser.JoinLeft, uniqueSideNone, true
		}
		// C-06s — the commuted direction: the outer covers MinRighthand,
		// the inner MinLefthand. PG's JOIN_LEFT arm calls
		// `add_paths_to_joinrel` a second time with JOIN_RIGHT
		// (joinrels.c:936-939), and `addPathsToJoinrel` builds hash and
		// merge paths for it. Without this arm the only hash path the
		// search can price must build the PRESERVED side (Q13: the 1.5M-row
		// `orders` build spills and loses to merge at 336 448 vs 316 090);
		// with it the search prices hashing the nullable side (124 999 —
		// PG's `Hash Right Join` shape, byte-identical values, ~30% faster
		// measured). Scope is LEFT ONLY and fail-closed: SEMI/ANTI keep
		// declining below (no executor arms), FULL above.
		if relsSubset(sjinfo.MinRighthand, outer.Relids) && relsSubset(sjinfo.MinLefthand, inner.Relids) {
			return parser.JoinRight, uniqueSideNone, true
		}
		return parser.JoinLeft, uniqueSideNone, false
	case parser.JoinRight, parser.JoinSemi, parser.JoinAnti:
		// JoinRight keeps forward-only containment: a surviving JoinRight
		// SJI names a deep-nested RIGHT link (S9.4 flips first-position
		// RIGHTs to LEFT at the jointree), whose commuted admission needs
		// the nested-AST work ledgered there — out of scope for C-06s,
		// which withholds one direction, never a wrong answer.
		if relsSubset(sjinfo.MinLefthand, outer.Relids) && relsSubset(sjinfo.MinRighthand, inner.Relids) {
			return sjinfo.Jointype, uniqueSideNone, true
		}
		// M0142-0008c-3a — the symmetric unique-ify fallback, SEMI only.
		// PG's admission for JOIN_UNIQUE_OUTER/INNER (joinpath.c, quoted in
		// design doc §16.1/19.3) does not require MinLefthand/MinRighthand
		// containment at all: it fires whenever the candidate rel is
		// EXACTLY the semijoin's syntactic RHS (bit-EQUALITY against
		// SynRighthand, not subset — the ordinary check above already
		// covers subset containment) and `create_unique_path` can actually
		// unique-ify it. Declines (returns false) rather than guesses when
		// createUniquePath itself declines (e.g. SemiCanBtree false, or a
		// non-ColumnRef uniq expr — see createUniquePath's own comments).
		if sjinfo.Jointype == parser.JoinSemi {
			if sjinfo.SynRighthand == inner.Relids && createUniquePath(inner, inner.CheapestTotal, sjinfo, cp) != nil {
				return sjinfo.Jointype, uniqueSideInner, true
			}
			if sjinfo.SynRighthand == outer.Relids && createUniquePath(outer, outer.CheapestTotal, sjinfo, cp) != nil {
				return sjinfo.Jointype, uniqueSideOuter, true
			}
		}
		return sjinfo.Jointype, uniqueSideNone, false
	default:
		// An unrecognised jointype is PG's `elog(ERROR)` (joinrels.c:1031).
		// goopg cannot raise from path generation, so it declines the
		// direction — the fail-closed equivalent.
		return sjinfo.Jointype, uniqueSideNone, false
	}
}

// addPathsToJoinrel is `add_paths_to_joinrel` (joinpath.c:124) for ONE input
// order: `outer` drives, `inner` is probed or built. `clauses` is the joinrel's
// own restriction list — what `build_joinrel_restrictlist` produced, which for
// goopg is `clausesFor(outer.Relids, inner.Relids)`.
//
// It generates, for this direction:
//
//   - a hash join building `inner`, whenever the pair has at least one usable
//     equality (the multi-column key set is ALL of them, 05 §5); and
//   - a plain nested loop, always.
//
// The nested loop is not a formality. A pair with no usable equality — a
// cartesian product from phase 1's clauseless branch or phase 3's last-ditch
// pass, or a join whose only qual is `a.x < b.y` — has no hash path at all, and
// `joinSearch` treats a joinrel with an empty pathlist as a hard failure
// (joinsearchlevel.go:110-112). Generating NL unconditionally for the jointypes
// that support it is what makes that failure unreachable, and is exactly why PG
// does the same (:1833-1852). Being usually dominated, it is then pruned by
// `addPath` and costs nothing.
//
// A missing cheapest path on either input is a LOUD error rather than a silent
// skip. Every rel the search offers has been through `setCheapest` — level 1 in
// `buildInitialRels`, every higher level at the end of its own level pass — so
// a nil here means the search's own invariant broke, and swallowing it would
// surface much later as an unexplained empty pathlist at the top level.
// `s` is the search context, and it is threaded here for exactly one reason:
// the Memoize arm (`getMemoizePath`, M0127-P5.4b-ii-b-2) has to read a base
// relation's `stadistinct` to know whether a cache would hit, and `relInfos` is
// the only map from a relset bit to the `catalog.Table` behind it (P5.6-a's
// `examineJoinVar` goes through the same door). A nil `s` is legal and means
// "no statistics reachable" — every cache key then fails to resolve and no
// Memoize path is offered, which is the correct degradation and what the
// path-generation unit tests run with.
func addPathsToJoinrel(s *searchCtx, joinrel, outer, inner *RelOptInfo, clauses []*restrictInfo, cp costParams, sjinfo *SpecialJoinInfo) error {
	if joinrel == nil || outer == nil || inner == nil {
		return fmt.Errorf("join paths: nil input rel")
	}
	if outer.CheapestTotal == nil {
		return fmt.Errorf("join paths: outer rel %#08x has no cheapest path", uint32(outer.Relids))
	}
	if inner.CheapestTotal == nil {
		return fmt.Errorf("join paths: inner rel %#08x has no cheapest path", uint32(inner.Relids))
	}

	// C-03b — which join does THIS direction perform, and may it be performed
	// at all. See jointypeForDirection.
	// M0146-0005dj: PG 18's make_join_rel follows JOIN_SEMI / JOIN_ANTI
	// with add_paths_to_joinrel(rel2, rel1, JOIN_RIGHT_SEMI / RIGHT_ANTI)
	// (joinrels.c): the same join with the RHS probing a hash of the LHS.
	// This is that commuted direction — which jointypeForDirection itself
	// declines unless it can unique-ify a side — and only its serial hash
	// path is built (see addRightSemiAntiHashPath).
	if rjt, ok := rightSemiAntiForDirection(sjinfo, outer, inner); ok {
		addRightSemiAntiHashPath(s, joinrel, outer, inner, clauses, cp, sjinfo, rjt)
	}
	jt, uniq, legal := jointypeForDirection(sjinfo, outer, inner, cp)
	if !legal {
		return nil
	}
	if err := addPathsForJointype(s, joinrel, outer, inner, clauses, cp, sjinfo, jt, uniq); err != nil {
		return err
	}
	// M0145-0008ab: PG's JOIN_SEMI arm of populate_joinrel_with_paths
	// (postgres/src/backend/optimizer/path/joinrels.c:991-1014) does not
	// stop at the plain SEMI paths. When the inner rel IS the semijoin's RHS
	// and create_unique_path can unique-ify it, it also adds the
	// JOIN_UNIQUE_INNER paths — a regular inner join over the unique-ified
	// RHS — for the same direction. (Its JOIN_UNIQUE_OUTER twin is the swapped
	// direction, which jointypeForDirection's fallback already admits.)
	// Before this, goopg offered the unique-ified inner only when the plain
	// SEMI direction was illegal, so a free NOOP unique path — the derived
	// ANY_subquery's — could never compete with the semi join it replaces.
	if jt == parser.JoinSemi && uniq == uniqueSideNone && sjinfo != nil &&
		sjinfo.SynRighthand == inner.Relids &&
		createUniquePath(inner, inner.CheapestTotal, sjinfo, cp) != nil {
		return addPathsForJointype(s, joinrel, outer, inner, clauses, cp, sjinfo, jt, uniqueSideInner)
	}
	return nil
}

// addPathsForJointype is the body of `add_paths_to_joinrel` for one
// (direction, jointype) pair — split out of addPathsToJoinrel so a SEMI
// direction can be offered twice, once as SEMI and once unique-ified
// (M0145-0008ab).
func addPathsForJointype(s *searchCtx, joinrel, outer, inner *RelOptInfo, clauses []*restrictInfo, cp costParams, sjinfo *SpecialJoinInfo, jt parser.JoinType, uniq uniqueSide) error {
	// M0142-0008c-3a: fully resolve the sentinel before calling ANY builder.
	// `uniq` names which side jointypeForDirection found unique-ifiable, but
	// no builder yet knows to substitute that side's path with
	// `createUniquePath`'s result (M0142-0008c-3b) — until then, demote to a
	// plain inner join, which is exactly the PG-side shape a caller sees
	// once `create_unique_path` succeeds and the jointype is demoted to
	// JOIN_INNER before any Path is built (joinpath.c:116-121).
	if uniq != uniqueSideNone {
		jt = parser.JoinInner
	}
	// M0142-0008a-3(iii): SEMI/ANTI remain MERGE-declined — goopg's merge-join
	// executor (join_merge_stream.go) has no early-exit/dedup handling for
	// Semi/Anti (grep-confirmed zero references), so a merge path built for
	// either would multiply rows exactly the way this file used to warn ALL
	// keyed operators would. HASH is no longer declined: the design doc's §5
	// trace-through (docs/design/0100-0149/m0142-0008a-1-semi-anti-sji-design.md)
	// confirms `createHashJoinPlan`/`planJoinTypeFor` lower Semi/Anti on the
	// same footing as INNER/LEFT, the executor's hash-join operator
	// (`join_batch.go:340,363`) already implements Semi/Anti semantics, and
	// `hashJoinFinalCostInputFor` fails closed for non-INNER (skips one
	// PG-specific refinement, never wrong). See jointypeForDirection's
	// contract note above.
	mergeDeclined := jt == parser.JoinSemi || jt == parser.JoinAnti
	// M0146-0224: the unique-inner and semi/anti factor tests read the join
	// quals only; the pushed-down restrictions stay in `clauses` for the
	// producers to price.
	joinQuals := joinQualsOnly(clauses)
	// M0145-0008l: PG computes the semi/anti factors once per pair
	// (add_paths_to_joinrel → compute_semi_anti_join_factors) and every
	// nested-loop candidate for the pair reads them. `jt` is already
	// demoted to INNER when a side is unique-ified, as in PG.
	semi := s.semiAntiJoinFactorsFor(outer, inner, jt, joinQuals)
	// M0146-0005dk: add_paths_to_joinrel's JOIN_UNIQUE_INNER arm —
	// `extra.inner_unique = bms_is_subset(sjinfo->min_lefthand,
	// outerrel->relids)`: the unique-ified RHS is unique relative to an LHS
	// that covers the semijoin's whole min_lefthand, and only then. Its
	// factors are the semijoin's own (compute_semi_anti_join_factors under
	// JOIN_SEMI, over the un-unique-ified inner rel's rows).
	uniqInnerUnique := uniq == uniqueSideInner && sjinfo != nil &&
		relsSubset(sjinfo.MinLefthand, outer.Relids)
	if uniqInnerUnique {
		semi = s.semiAntiJoinFactorsFor(outer, inner, parser.JoinSemi, joinQuals)
	}
	// M0146-0005dy: the unique-ified side's path, for the arms that take
	// their inputs from the rels' path lists rather than through
	// nestLoopOuterPaths — the merge arms and the partial nested loop. PG
	// replaces the side by create_unique_path before any of them builds a
	// path (sort_inner_and_outer :1406-1418, match_unsorted_outer
	// :1881-1890, consider_parallel_nestloop :2171-2178). Reading the raw
	// side instead joins every duplicate of the semi join's RHS.
	mu := mergeUnique{side: uniq, innerUnique: s.extraInnerUnique(outer, inner, jt, joinQuals, uniq, sjinfo)}
	cp.innerUnique = mu.innerUnique
	switch uniq {
	case uniqueSideOuter:
		mu.path = createUniquePath(outer, outer.CheapestTotal, sjinfo, cp)
	case uniqueSideInner:
		mu.path = createUniquePath(inner, inner.CheapestTotal, sjinfo, cp)
	}
	// M0146-0005f: final_cost_nestloop takes the same early-exit branch for
	// a pair whose inner rel is proven unique (extra->inner_unique; INNER and,
	// since M0146-0183, the outer joins — innerUniqueJoinType),
	// with the inner-join factors (outer_match_frac = the clause selectivity,
	// match_count = the inner's rows). A unique-ified pair is left alone: PG
	// computes its factors with the SEMI SpecialJoinInfo.
	if !semi.apply && innerUniqueJoinType(jt) && uniq == uniqueSideNone &&
		s.innerRelProvenUnique(outer, inner, joinQuals, true) {
		frac, matchCount := s.innerUniqueMatchFactors(inner, joinQuals)
		semi = semiAntiJoinFactors{apply: true, outerMatchFrac: frac, matchCount: matchCount}
	}

	// 03 §9 rule 2 — PATH_PARAM_BY_REL (joinpath.c:43-47). The two directions
	// are refused for genuinely different reasons, so they are named
	// separately rather than folded into one predicate:
	//
	//   - An OUTER parameterised by the inner is impossible in any join order.
	//     The outer is evaluated first, so the inner has produced nothing that
	//     could bind it. PG refuses it for every method (:1398 merge, :1911
	//     nestloop, :2297 hash), and it is also the precondition
	//     `calc_nestloop_required_outer` asserts rather than corrects.
	//   - An INNER parameterised by the outer is refused only by the methods
	//     that cannot supply the parameter. A hash build is materialised in
	//     full before the probe begins, so there is no per-outer-row binding
	//     available and the hash arm is skipped whole (:2297) — PG does not
	//     look for a substitute input, since the cheapest-total path is
	//     already the least-parameterised one available. A plain nested loop
	//     could bind it but would cost it wrongly, rescanning the inner from
	//     scratch as though the parameter were free, so PG drops it from THIS
	//     arm (:1874) and reconsiders it through `cheapest_parameterized_paths`
	//     in the NLI arm — `addNLIPaths` (joinpathsnli.go), landed in
	//     P5.4b-ii-b-1.
	//
	// The two refusals therefore have DIFFERENT scopes, which is why PG writes
	// them as an early `return` and a nulled-out variable rather than as one
	// condition: an outer parameterised by the inner kills this direction
	// outright, while an inner parameterised by the outer kills only the hash
	// and plain-NL arms and is precisely what the NLI arm is for.
	// C-08: PG's per-joinrel param_source_rels, computed ONCE per
	// add_paths_to_joinrel call (joinpath.c:242-276) and passed down to
	// the NLI + merge arms — see paramSourceRelsForProblem. Nil search
	// context (unit fixtures) carries no joinInfoList: 0, the legacy
	// constant.
	var paramSrc RelSet
	if s != nil {
		paramSrc = paramSourceRelsForProblem(joinrel.Relids, s.joinInfoList, s.problemItems)
	}
	o, i := outer.CheapestTotal, inner.CheapestTotal
	if pathParamByRel(o, inner) {
		return nil
	}
	if !pathParamByRel(i, outer) {
		keys, residual := splitJoinClauses(outer.Relids, inner.Relids, clauses, false)
		// PG's order inside `add_paths_to_joinrel`: `sort_inner_and_outer`
		// (:180) before `hash_inner_and_outer` (:212). It is followed here
		// because `addPath` keeps the INCUMBENT on an exact cost tie, so the
		// order arms are offered in IS the tie-break, and a tie between a merge
		// and a hash path must resolve the way PG resolves it.
		//
		// C-03b: the keyed arms are split into two independently-gated
		// groups. MERGE (both arms + its partial twin) stays gated on
		// mergeDeclined — untraced for SEMI/ANTI, see above. HASH (the
		// serial arm and its partial twin) is now unconditional: M0142-0008a-3(iii)
		// lifted its SEMI/ANTI decline once the design doc's §5 trace-through
		// confirmed the lowering/execution path is generic (see mergeDeclined's
		// comment above for the citation).
		// M0146-0207: a SubPlan key is a hash clause only; the merge arms
		// evaluate it with the residual.
		mkeys, mres := mergeableKeys(keys, residual)
		if mergeAllowed(jt, mres) && (len(mkeys) > 0 || jt == parser.JoinFull) {
			if !mergeDeclined {
				// extra->inner_unique (joinpath.c:152-179): false for SEMI
				// and ANTI, true for a unique-ified inner, else whether the
				// inner rel is proven unique for the restriction list. A
				// merge whose every join clause is a merge clause then never
				// rewinds its inner (skip_mark_restore).
				innerUnique := mu.innerUnique
				// mergejointuples: what the merge operator emits, before the
				// residual filters it to joinrel.Rows. Computed ONCE here, where
				// the searchCtx (and so the selectivity model) is in scope, and
				// threaded into both merge arms as a scalar rather than widening
				// their coupling to the search.
				// A closure, not a scalar: the match_unsorted_outer arm TRIMS its
				// merge-clause list per trial and demotes the dropped clauses into
				// the residual, so its mergejointuples differs per call. Passing
				// the rule lets each site apply it to its own merge clauses
				// (approx_tuple_count), while the searchCtx stays out of the
				// merge helpers' signatures.
				mergeTuplesFor := func(mc []*restrictInfo) float64 {
					return s.mergeJoinTuples(mc, outer.Rows, inner.Rows)
				}
				scanSelFor := func(mc []*restrictInfo) mergeScanSel {
					return s.mergeJoinScanSel(mc, outer.Relids).forJoin(jt)
				}
				sortInnerAndOuter(s, joinrel, outer, inner, cp, jt, innerUnique, mkeys, mres, mergeTuplesFor, scanSelFor, paramSrc, mu)
				// PG's arm 2, `match_unsorted_outer` (:290), sits between arm 1
				// and arm 4 — so a merge over an already-ordered outer is offered
				// to `addPath` BEFORE the hash path, and wins an exact tie against
				// it exactly as it does in PG. Only the merge half of that arm is
				// here; goopg's nested-loop halves (`addNestLoopPath` /
				// `addNLIPaths` / `addPartialNestLoopPaths`) follow this block,
				// still ahead of the hash arm (M0146-0005bk).
				matchUnsortedOuterMerge(joinrel, outer, inner, cp, jt, innerUnique, mkeys, mres, mergeTuplesFor, scanSelFor, paramSrc, mu)
				// E-20 Cut 3: PG's `consider_parallel_mergejoin`
				// (joinpath.c:2071-2097) beside the serial arm above — every
				// already-ordered partial outer (the cheapest is almost never
				// the ordered one) against the cheapest parallel-safe complete
				// inner. First candidate per outer only; the truncation search
				// is a follow-up the A/B can motivate.
				matchUnsortedOuterMergePartial(s, joinrel, outer, inner, cp, jt, innerUnique, mkeys, mres, mergeTuplesFor, scanSelFor, paramSrc, mu)
			}
		}
		// The nested loop keys on nothing, so the key set rejoins the
		// residual: it evaluates every clause, on every pair. Passing
		// `clauses` whole rather than `append(keys, residual...)` also keeps
		// the input order.
		if nestJoinOK(jt) || fullJoinByLoop(jt, clauses) {
			addNestLoopPath(joinrel, outer, inner, cp, jt, clauses, uniq, sjinfo, semi)
		}
	}
	// PG runs this inside the same `outerrel->pathlist` loop as the arms above
	// (joinpath.c:1949), unconditionally for every jointype `nestjoinOK`
	// admits — which under 03 §4.4's INNER-only pin is all of them.
	addNLIPaths(s, joinrel, outer, inner, cp, jt, clauses, paramSrc, uniq, sjinfo, semi)
	// The materialised inner comes after the parameterised probes, as in
	// match_unsorted_outer's per-outer order (addMaterialNestLoopPath).
	if !pathParamByRel(i, outer) && nestJoinOK(jt) {
		addMaterialNestLoopPath(joinrel, outer, inner, cp, jt, clauses, uniq, sjinfo, semi)
	}
	// R60 (plan-parity-fix take2): PG's post-serial-arms parallel block runs
	// `consider_parallel_nestloop` over the same pair irrespective of inner
	// parameterisation — that is the producer's point — so it sits here
	// beside the NLI arm, outside the `!pathParamByRel` block, with its own
	// dispatch gate and the already-computed `paramSrc` unused (partial
	// results must be fully unparameterised; there is no star-schema
	// exception to test).
	addPartialNestLoopPaths(s, joinrel, outer, inner, cp, jt, clauses, semi, mu)
	// M0146-0005bk: `hash_inner_and_outer` (joinpath.c:212) runs AFTER
	// match_unsorted_outer's nested loops (:290 and consider_parallel_
	// nestloop). addPath keeps the incumbent when two paths tie within
	// STD_FUZZ_FACTOR and nothing else separates them (add_path's "keep
	// just one ... arbitrarily keep only the old path"), so the arm order
	// decides such ties: TPC-DS Q8's nested loop (28512.75) and hash join
	// (28305.93) are 0.7% apart and PG keeps the nested loop, filed first.
	if !pathParamByRel(i, outer) {
		keys, residual := splitJoinClauses(outer.Relids, inner.Relids, clauses, true)
		if len(keys) > 0 {
			final := s.hashJoinFinalCostInputFor(joinrel, outer, inner, jt, keys, clauses)
			if uniqInnerUnique && semi.apply {
				final.innerUnique = true
				final.outerMatchFrac, final.matchCount = semi.outerMatchFrac, semi.matchCount
			}
			final.uniquePathInner = uniq == uniqueSideInner
			// take2 P2-11: the inner side is the BUILD side here, so the
			// bucket fraction is measured on its keys. Computed at this site
			// because the searchCtx — and so the statistics — is in scope,
			// exactly as mergeTuplesFor is.
			bucket := s.estimateHashBucketSize(keys, inner.Relids)
			addHashJoinPath(joinrel, outer, inner, cp, jt, keys, residual, bucket, final, uniq, sjinfo)
			// C-19f: `hash_inner_and_outer`'s parallel block (joinpath.c:2418)
			// sits immediately after the serial `try_hashjoin_path` loop
			// (:2398), and is passed the SAME hashclauses — so the partial
			// path and its serial twin are priced from identical inputs and
			// can differ only in the parallel terms. It files into the
			// joinrel's PartialPathlist, which nothing but
			// generateUsefulGatherPaths and the next level's own partial
			// producer reads (joinpathsparallel.go).
			addPartialHashJoinPath(s, joinrel, outer, inner, cp, jt, keys, residual, bucket, final, uniq, sjinfo)
		}
	}
	// M0146-0049d3: hash_inner_and_outer's parameterised pairing
	// (paramjoin.go), admitted by this joinrel's param_source_rels.
	addParameterizedHashJoinPaths(s, joinrel, outer, inner, cp, jt, clauses, paramSrc, uniq, sjinfo)
	// M0145-0008 follow-up census (nlicensus.go): the full candidate set for a
	// semi/anti joinrel, after every arm has filed. Off unless
	// GOOPG_NLI_CENSUS=1.
	noteSemiJoinrelPaths(joinrel, jt)
	return nil
}

// rightSemiAntiForDirection reports whether this (outer, inner) direction is
// the commuted one of a SEMI or ANTI SpecialJoinInfo — the outer covers the
// RHS (MinRighthand), the inner the LHS (MinLefthand) — and the PG 18
// jointype make_join_rel performs there.
func rightSemiAntiForDirection(sjinfo *SpecialJoinInfo, outer, inner *RelOptInfo) (parser.JoinType, bool) {
	if sjinfo == nil || outer == nil || inner == nil {
		return 0, false
	}
	var rjt parser.JoinType
	switch sjinfo.Jointype {
	case parser.JoinSemi:
		rjt = parser.JoinRightSemi
	case parser.JoinAnti:
		// A NOT IN anti join's NULL semantics (NullAware) live in the
		// executor's probe-side short-circuits; the right form has no such
		// arm, and PG never plans NOT IN as an anti join at all.
		if sjinfo.NullAware {
			return 0, false
		}
		rjt = parser.JoinRightAnti
	default:
		return 0, false
	}
	if !relsSubset(sjinfo.MinRighthand, outer.Relids) || !relsSubset(sjinfo.MinLefthand, inner.Relids) {
		return 0, false
	}
	return rjt, true
}

// addRightSemiAntiHashPath files the JOIN_RIGHT_SEMI / JOIN_RIGHT_ANTI hash
// path for the commuted direction (M0146-0005dj): the LHS (`inner`) is
// hashed, the RHS (`outer`) probes, and the executor emits LHS rows —
// once per first match (RIGHT SEMI), or the unmatched ones from the
// post-probe sweep (RIGHT ANTI).
//
// Scope against PG's hash_inner_and_outer / add_paths_to_joinrel:
//   - hash only. PG builds no merge or nested loop for RIGHT_SEMI
//     (joinpath.c), and goopg's merge executor has no RIGHT ANTI arm (PG
//     does build a merge right anti — ledgered);
//   - RIGHT_SEMI is serial only (PG refuses a partial RIGHT_SEMI hash);
//     RIGHT_ANTI also files a Parallel Hash partial path, whose participants
//     merge their match bits before one of them sweeps (slice 3);
//   - final_cost_hashjoin's generic branch, unless the inner side is unique:
//     the right jointypes are neither JOIN_SEMI nor JOIN_ANTI there.
func addRightSemiAntiHashPath(s *searchCtx, joinrel, outer, inner *RelOptInfo, clauses []*restrictInfo, cp costParams, sjinfo *SpecialJoinInfo, rjt parser.JoinType) {
	o, i := outer.CheapestTotal, inner.CheapestTotal
	if o == nil || i == nil || pathParamByRel(o, inner) || pathParamByRel(i, outer) {
		return
	}
	keys, residual := splitJoinClauses(outer.Relids, inner.Relids, clauses, true)
	if len(keys) == 0 {
		return
	}
	final := s.hashJoinFinalCostInputFor(joinrel, outer, inner, rjt, keys, clauses)
	joinQuals := joinQualsOnly(clauses)
	cp.innerUnique = s.innerRelProvenUnique(outer, inner, joinQuals, true)
	if cp.innerUnique {
		// compute_semi_anti_join_factors with the special join's selectivity,
		// whose left side is the inner relation here.
		f := s.semiAntiJoinFactorsFor(inner, outer, sjinfo.Jointype, joinQuals)
		final.innerUnique, final.outerMatchFrac, final.matchCount = true, f.outerMatchFrac, 1
		if f.outerMatchFrac > 0 {
			sel, _ := s.innerUniqueMatchFactors(inner, joinQuals)
			final.matchCount = max(1, sel*inner.Rows/f.outerMatchFrac)
		}
	}
	bucket := s.estimateHashBucketSize(keys, inner.Relids)
	addHashJoinPath(joinrel, outer, inner, cp, rjt, keys, residual, bucket, final, uniqueSideNone, sjinfo)
	// hash_inner_and_outer's parallel block admits JOIN_RIGHT_ANTI as a
	// Parallel Hash (shared table) only, and never JOIN_RIGHT_SEMI; the
	// partial producer enforces both (partialHashJoinTypeOK).
	if rjt == parser.JoinRightAnti {
		addPartialHashJoinPath(s, joinrel, outer, inner, cp, rjt, keys, residual, bucket, final, uniqueSideNone, sjinfo)
	}
}
