package optimizer

// M0127-P5.2 — the join search's clause bookkeeping: a `restrictInfo` list, the
// connectivity predicates the enumerator gates on, and the equivalence-class
// rule that stops an inferred equality from being counted twice.
//
// PG oracle: `RestrictInfo` (pathnodes.h) carries `clause`, `required_relids`,
// and — for a mergeable/hashable equality — `left_relids`/`right_relids` over
// the two operands. `have_relevant_joinclause` (joininfo.c:39) is the
// enumerator's connectivity gate; `build_joinrel_restrictlist` (relnode.c) is
// what a joinrel's own quals are drawn from; `generate_join_implied_equalities`
// (equivclass.c) is where an equivalence class contributes exactly ONE clause
// per (outer, inner) split. Design: leftdeep-joins 03 §3, 04 §5.
//
// This file generalises `joinEdge` (bushy.go:40). A joinEdge is a PAIR of FROM
// positions and is therefore blind to any qual spanning three relations; a
// restrictInfo carries a `RelSet`, so a three-rel qual is one clause with three
// bits rather than something the graph cannot express. The list also keeps
// non-equality join quals, which the edge list drops entirely — P5.4's qual
// placement (03 §5.4) has to put them somewhere, and "somewhere" has to be a
// clause the search knows about.
//
// P5.3's enumerator is the first consumer, and since M0127-P5.9 (2026-08-06)
// `GOOPG_PGSHAPED_DP` is ON by default — so `planSelect` DOES reach this via the
// search; only `=0` opts out. Validated in isolation by `joinrestrict_test.go`.

import (
	"slices"
	"fmt"
	"sort"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// noEquivClass is the ecID of a clause that belongs to no equivalence class:
// every such clause contributes its own selectivity, since there is no other
// member that could already have applied it.
const noEquivClass = -1

// restrictInfo is one qual the join search reasons about — PG's RestrictInfo
// reduced to the fields this search reads.
type restrictInfo struct {
	// origin is what forMembers has copied. The parameterized paths of the
	// members know that one.
	origin *restrictInfo
	// clause is the predicate itself, carried whole so P5.4 can attach it to
	// the join node it places the qual at.
	clause Expr

	// relids is PG's `required_relids`: every base relation the clause
	// references. Its member count is what makes a clause a join clause
	// (>= 2) rather than a baserel restriction (<= 1); the latter are not in
	// this list at all, because P5.1 already pushed them inside the leaf node
	// (joinsearch.go:174-183) and their selectivity is already inside the
	// initial rel's row count.
	relids RelSet

	// leftKey / rightKey and their relids are PG's operand split for a
	// canonical cross-rel equality — the operands a hash or merge join keys
	// on. Set only when `isEquijoin`; nil/0 otherwise.
	leftKey, rightKey       Expr
	leftRelids, rightRelids RelSet

	// isEquijoin marks the clause as `l = r` with each operand computable at
	// one side and the two sides disjoint — PG's precondition for a
	// hashclause/mergeclause (`clause_sides_match_join`, and the
	// `left_relids`/`right_relids` disjointness `restrict_infos` rely on).
	// A non-equality join qual (`a.x < b.y`) and an equality whose operands
	// share a relation (`a.x = a.y + b.z`) are join clauses but NOT
	// equijoins: neither has a two-sided key split. A three-rel equality
	// `a.x = b.y + c.z` DOES have one — it keys {a} against {b,c} — which is
	// why the split is stored as relsets rather than as two FROM positions.
	isEquijoin bool

	// subplanKey marks an equijoin with a PARAM_EXEC SubPlan in an operand
	// (M0146-0207, TPC-H Q2's `ps_supplycost = (SubPlan 1)`). It is a hash
	// clause only: the merge and parameterised-index arms skip it, because
	// neither sorts on nor probes with an expression that evaluates a SubPlan
	// (PG's check_mergejoinable would also admit it; ledgered).
	subplanKey bool

	// opLeftRelids / opRightRelids are the relids of a comparison clause's two
	// operands whatever its operator — what `get_join_variables`
	// (selfuncs.c) hands examine_variable for `neqjoinsel` and friends. For
	// an equijoin they equal leftRelids/rightRelids; zero when the clause is
	// not a binary comparison or an operand's relids do not resolve.
	// M0146-0005bo.
	opLeftRelids, opRightRelids RelSet

	// ojHeld marks an outer join's ON conjunct that references only the
	// join's PRESERVED side (M0147-0053). PG's distribute_qual_to_rels
	// (initsplan.c) does not push such a qual down — it is not
	// is_pushed_down, so pushing it into the preserved scan would drop rows
	// the join must null-extend — and gives it the outer join's scope as its
	// required_relids, which places it in that join's restrictlist and
	// nowhere lower. `relids` here is that widened scope, not the clause's
	// own references; selectivity prices the clause as the single-relation
	// restriction it is (clause_selectivity's NumRelids == 1 arm).
	ojHeld bool

	// inferred marks a clause synthesised by `inferAnchoredEqualities`
	// (equiv_class.go:236) rather than written by the user. Per 04 §5 this is
	// NOT an admissibility penalty — an inferred clause connects its two rels
	// exactly as a written one does, and the old ×2.0 `inferredEdgePenalty`
	// (bushy.go:67) has no counterpart here. It matters only as the
	// tie-break when an equivalence class has to choose which of its members
	// carries the selectivity.
	inferred bool

	// ecID is the equivalence class this clause belongs to, or noEquivClass.
	// Two clauses with the same ecID are transitively the same restriction:
	// `a.x = b.x` and (inferred) `a.x = c.x` and `b.x = c.x` are one class,
	// and a join may apply only ONE of them (see selectivityClauses).
	ecID int

	// --- P6-08 caches (take3 08 §9), all three of them upstream's own:
	// `norm_selec`, the operand resolution behind `left_relids`/`right_relids`,
	// and `MergeScanSelCache`. Planning-SPEED only —
	// every field below is a memo of a pure function of this clause and the
	// search's base-relation statistics, so the plan is byte-identical with
	// the caches cold or warm. They are safe because the two inputs are both
	// immutable for the lifetime of a `restrictInfo`:
	//
	//   - the clause list is built ONCE per search problem
	//     (`relfromjoinlist.go`: `s.clauses = buildRestrictInfos(...)`) and
	//     the only context that inherits it, GEQO's `freshEvalCtx`, shares
	//     the SAME `relInfos` slice — same coordinate space, same statistics;
	//   - `baseRelInfo.baseRows`/`filteredRows` and the catalog statistics
	//     `examineJoinVar` reads are computed in `buildInitialRels`, before
	//     the clause list exists, and are read-only from then on.
	//
	// All three would be wrong if either fact changed; see the assertions in
	// `joinrestrict_cache_test.go`, which pin cold == warm on each.

	// normSelec is PG's `RestrictInfo.norm_selec` (pathnodes.h): the
	// selectivity of this clause for a NORMAL (non-SEMI/ANTI) join, cached
	// across the O(joinrel pairs) times the DP asks for it. `normSelecValid`
	// is upstream's `norm_selec >= 0` sentinel spelled out, because goopg's
	// value can legitimately be 0.
	//
	// Deliberately NOT extended to the SEMI/ANTI arms: their selectivity is a
	// function of the (outer, inner) split as well as the clause, which is
	// why upstream keeps a SECOND field (`outer_selec`) for them rather than
	// reusing this one. goopg leaves that arm uncached.
	normSelec        float64
	normSelecDefault bool
	normSelecValid   bool

	// keyPair caches `resolveJoinVarColumn` over the equijoin's two canonical
	// operands — the (relation, column) resolution `joinKeyPairOf` performs
	// once per (clause, joinrel pair) while the answer depends on neither the
	// pair nor anything else that moves. The side test (which operand lands
	// on the outer) stays per-call, because THAT does depend on the pair.
	keyPairValid                    bool
	keyPairLeftRel, keyPairRightRel int
	keyPairLeftCol, keyPairRightCol string
	keyPairLeftOK, keyPairRightOK   bool

	// scanSel is PG's `MergeScanSelCache` (costsize.c: `cached_scansel`): the
	// merge join's start and end selectivities, held in the clause's OWN
	// left/right orientation and rotated by `mergeJoinScanSel` for the join
	// being costed. One entry rather than upstream's per-(opfamily, collation,
	// strategy, nulls_first) list: goopg's merge sorts ascending, nulls last,
	// with the default collation, so only one key ever occurs.
	scanSelValid bool
	scanSel      clauseScanSel

	// onlyBesideRel, when set, is the relation (a SEMI join's RHS) this
	// clause reads columns of that no semi/anti join above it emits: the
	// clause applies only at joins whose inputs still have them (keepsRHS;
	// M0146-0127, semiecderive.go).
	onlyBesideRel RelSet
	// semiLeft are the relations that must be there before that semijoin can be
	// done as one: an input with only a part of them has joined the unique rows of
	// onlyBesideRel, and has its columns.
	semiLeft RelSet
	// flipOf is the clause that this one is written the other way round.
	flipOf *restrictInfo

	// delayed marks a condition written above an outer join whose nullable side
	// it reads (delayedquals.go): relids has both sides of that join, reads
	// only the relations whose columns the condition has. asFilter is the
	// condition at an outer join, with pushedDown.
	delayed  bool
	reads    RelSet
	asFilter *restrictInfo

	// pushedDown is RINFO_IS_PUSHED_DOWN for a delayed condition at an outer
	// join (M0146-0224): it is a
	// restriction of the joinrel that completes them, applied AFTER the
	// outer join's null-extension. It sizes that joinrel through pselec and
	// is charged as qp_qual by every join method, but it is never a hash,
	// merge or index clause, never a join qual, and never part of the
	// unique-inner or semi/anti factor tests (innerrel_is_unique,
	// compute_semi_anti_join_factors skip it).
	pushedDown bool
}

// connects are the relations that the clause relates to each other: the relations
// in the required_relids, which have only the number of an outer join besides.
func (ri *restrictInfo) connects() RelSet {
	if ri.delayed {
		return ri.reads
	}
	return ri.relids
}

// atOuterJoin replaces the delayed conditions by their asFilter.
func atOuterJoin(clauses []*restrictInfo) []*restrictInfo {
	for i, ri := range clauses {
		if ri == nil || !ri.delayed {
			continue
		}
		if ri.asFilter == nil {
			f := *ri
			f.pushedDown = true
			ri.asFilter = &f
		}
		clauses[i] = ri.asFilter
	}
	return clauses
}

// joinQualsOnly drops the pushed-down restrictions from a joinrel's clause
// list: the join quals PG's helpers read (they skip RINFO_IS_PUSHED_DOWN).
// The input is returned as is when it holds none.
func joinQualsOnly(clauses []*restrictInfo) []*restrictInfo {
	n := 0
	for _, ri := range clauses {
		if ri != nil && ri.pushedDown {
			n++
		}
	}
	if n == 0 {
		return clauses
	}
	out := make([]*restrictInfo, 0, len(clauses)-n)
	for _, ri := range clauses {
		if ri == nil || !ri.pushedDown {
			out = append(out, ri)
		}
	}
	return out
}

// restrictInfoList is every join clause in one join problem, in a stable order
// (conjunct order, then the order equalities were pulled out of an OR). PG
// distributes these into per-rel `joininfo` lists; goopg scans the flat list,
// which is the same answer at this size — a join problem the search accepts has
// at most 16 relations (joinsearch.go:38) and a handful of quals per relation.
type restrictInfoList struct {
	all []*restrictInfo

	// nclasses is the number of equivalence classes discovered; ecIDs are
	// dense in [0, nclasses).
	nclasses int

	// ecMembers is each class's `ec_members` list in PG's order: the
	// order `process_equivalence` (equivclass.c) adds members while it
	// walks the equalities in qual order — a new pair opens a class, a
	// new member appends, and a merge appends the right operand's class
	// after the left's. `generate_join_implied_equalities_normal` picks
	// its clause by this order (M0146-0022).
	ecMembers map[int][]columnIdent
	// ecPairs holds every member pair some clause in the list equates.
	ecPairs map[[2]columnIdent]bool
	// ecReduce enables reduceEquivClassJoinClauses. The search sets it
	// only for a problem with no special joins: an outer join's nullable
	// member is not equal to its class-mates once null-extended, so
	// "each side's members are already equal" does not hold there.
	ecReduce bool
	// flips caches reduceEquivClassJoinClauses' outer = inner copies of
	// clauses written inner = outer, so a clause keeps one identity
	// across the joinrel pairs that choose it (PG's ec_derives reuse).
	flips map[*restrictInfo]*restrictInfo
}

// relsOverlap reports whether two relsets share a base relation (bms_overlap).
func relsOverlap(a, b RelSet) bool { return a&b != 0 }

// relsSubset reports whether sub is contained in super (bms_is_subset).
func relsSubset(sub, super RelSet) bool { return sub&^super == 0 }

// buildRestrictInfos turns the DP's conjunct list into the search's clause
// list. `conjuncts` and `inferredCount` are exactly what `buildJoinGraph`
// receives (bushy.go:271): the last `inferredCount` entries are the ones
// `inferAnchoredEqualities` synthesised. `spans` maps a ColumnRef's schema
// index to its FROM position, the same coordinate space `tableForCol` uses.
//
// A conjunct becomes a clause when it references two or more FROM items.
// Single-rel and constant conjuncts are deliberately absent: they are already
// inside the leaf nodes P5.1 wrapped, so admitting them here would let P5.6
// charge their selectivity a second time. A clause whose sublink still reads the
// statement's row (sublinkReadsRow) is evaluated above the tree.
func buildRestrictInfos(conjuncts []Expr, inferredCount int, spans []leafSpan) *restrictInfoList {
	return buildRestrictInfosExcluding(conjuncts, inferredCount, spans, 0)
}

// withScanEqualities is joins, those of all that are no conditions of one relation,
// with the equalities between two columns of one relation at their places: these
// make members of an equivalence class too.
func withScanEqualities(all, joins []Expr) []Expr {
	isJoin := make(map[Expr]bool, len(joins))
	for _, e := range joins {
		isJoin[e] = true
	}
	out := make([]Expr, 0, len(joins))
	for _, e := range all {
		if isJoin[e] {
			delete(isJoin, e)
			out = append(out, e)
		} else if _, _, ok := ecEqualityIdents(e); ok {
			out = append(out, e)
		}
	}
	for _, e := range joins {
		if isJoin[e] {
			out = append(out, e)
		}
	}
	return out
}

// buildRestrictInfosExcluding is buildRestrictInfos with `noEC` naming the
// relations whose clauses are never equivalence-class sources: the RHS of an
// ANTI join (M0146-0200). PG's distribute_qual_to_rels hands an outer join's
// ON clause to process_equivalence only when it is not outerjoin-delayed, and
// an ANTI join's qual is always delayed — TPC-H Q21's `l3.l_orderkey =
// l1.l_orderkey` is a plain join clause, not a member of {o_orderkey,
// l1.l_orderkey, l2.l_orderkey}. Nothing outside an ANTI join can name its
// RHS, so every clause touching the RHS is that join's own qual.
//
// nullable are the sides of the outer joins that they fill up with NULLs. A clause
// between such a side and other relations is that of the outer join, which keeps a
// row that does not fulfil it: it makes nothing equal. In
// `a LEFT JOIN b ON a.x = b.k AND a.y = b.k`, a.x and a.y are not equal.
func buildRestrictInfosExcluding(conjuncts []Expr, inferredCount int, spans []leafSpan, noEC RelSet, nullable ...RelSet) *restrictInfoList {
	l := &restrictInfoList{}
	isMember := func(relids RelSet) bool {
		return !relsOverlap(relids, noEC) && !slices.ContainsFunc(nullable, func(side RelSet) bool {
			return relsOverlap(relids, side) && !relsSubset(relids, side)
		})
	}

	// explicitEnd mirrors buildJoinGraph's split: conjuncts at or after it are
	// the synthesised tail.
	explicitEnd := len(conjuncts) - inferredCount
	if explicitEnd < 0 {
		explicitEnd = 0
	}

	// ec accumulates the equivalence classes across every canonical
	// member equality (ColumnRef = ColumnRef, or a single-relation expression
	// member — M0146-0005do), explicit and inferred alike — the whole
	// point of 04 §5 is that an inferred member is a full member of its class.
	ec := newEquivClasses()
	// order replays process_equivalence to record PG's member order;
	// orderOf maps a member to its list in `order`.
	var order [][]columnIdent
	orderOf := map[columnIdent]int{}
	l.ecPairs = map[[2]columnIdent]bool{}
	// classKey remembers, per clause, the ident to look the class up by after
	// all unions are done (a root chosen mid-build can be superseded).
	classKey := make([]*columnIdent, 0, len(conjuncts))

	equate := func(li, rid columnIdent) {
		l.ecPairs[orderedPair(li, rid)] = true
		i, lin := orderOf[li]
		j, rin := orderOf[rid]
		switch {
		case !lin && !rin:
			orderOf[li], orderOf[rid] = len(order), len(order)
			order = append(order, []columnIdent{li, rid})
		case lin && !rin:
			orderOf[rid] = i
			order[i] = append(order[i], rid)
		case !lin && rin:
			orderOf[li] = j
			order[j] = append(order[j], li)
		case i != j:
			for _, m := range order[j] {
				orderOf[m] = i
			}
			order[i] = append(order[i], order[j]...)
			order[j] = nil
		}
	}
	add := func(e Expr, inferred bool) {
		relids, ok := relidsOfExpr(e, spans)
		if !ok || sublinkReadsRow(e) {
			return
		}
		if relLevel(relids) < 2 {
			// The scan checks it, so these members are equal in every join.
			if li, rid, isECEq := ecEqualityIdents(e); isECEq && li != rid && isMember(relids) {
				equate(li, rid)
			}
			return
		}
		ri := &restrictInfo{clause: e, relids: relids, inferred: inferred, ecID: noEquivClass}
		if bin, isBin := e.(*BinaryOp); isBin {
			switch bin.Op {
			case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
				lr, lok := relidsOfExpr(bin.Left, spans)
				rr, rok := relidsOfExpr(bin.Right, spans)
				if lok && rok {
					ri.opLeftRelids, ri.opRightRelids = lr, rr
				}
			}
		}
		if bin, isBin := e.(*BinaryOp); isBin && bin.Op == parser.OpEq {
			lr, lok := relidsOfExpr(bin.Left, spans)
			rr, rok := relidsOfExpr(bin.Right, spans)
			// M0146-0012a: a sublink-bearing equality is a residual, never a
			// hash/merge key (exprCarriesSublink) — unless every sublink is a
			// SubPlan in PARAM_EXEC form, whose correlation is the operand's
			// own Args (M0146-0207): check_hashjoinable (initsplan.c:3833)
			// rejects only a volatile clause, and a SubPlan is not one.
			subplanKey := exprCarriesSublink(e)
			if lok && rok && lr != 0 && rr != 0 && !relsOverlap(lr, rr) &&
				(!subplanKey || paramExecScalarSublinksOnly(e)) {
				ri.isEquijoin = true
				ri.subplanKey = subplanKey
				ri.leftKey, ri.rightKey = bin.Left, bin.Right
				ri.leftRelids, ri.rightRelids = lr, rr
			}
		}
		l.all = append(l.all, ri)

		var key *columnIdent
		if li, rid, isECEq := ecEqualityIdents(e); isECEq && ri.isEquijoin && isMember(relids) {
			ec.union(li, rid)
			equate(li, rid)
			k := li
			key = &k
		}
		classKey = append(classKey, key)
	}

	for i, c := range conjuncts {
		inferred := i >= explicitEnd
		if bin, ok := c.(*BinaryOp); ok && bin.Op == parser.OpEq {
			add(bin, inferred)
			continue
		}
		// An OR-of-ANDs contributes the equalities common to every branch —
		// the same widening buildJoinGraph does (bushy.go:316-325), so the two
		// clause views agree about Q19-shaped predicates. The full OR is also
		// admitted when it spans rels, because it is a real join qual that has
		// to be placed even though it keys nothing.
		eqs := plannerCommonEquijoinsAcrossOr(c)
		for _, eq := range eqs {
			add(eq, inferred)
		}
		if len(eqs) == 0 {
			add(c, inferred)
		}
	}

	l.assignEquivClasses(ec, classKey)
	l.ecMembers = map[int][]columnIdent{}
	for _, ri := range l.all {
		if ri.ecID == noEquivClass {
			continue
		}
		if _, done := l.ecMembers[ri.ecID]; done {
			continue
		}
		if li, _, ok := ecEqualityIdents(ri.clause); ok {
			if i, in := orderOf[li]; in {
				l.ecMembers[ri.ecID] = order[i]
			}
		}
	}
	return l
}

// dropVolatileKeys makes an equality with a volatile function an ordinary
// condition: check_mergejoinable and check_hashjoinable (initsplan.c). As a key
// it would be computed once for each input row, not for each pair. Such a
// clause is in no equivalence class (ecMemberIdent takes no volatile function).
func (l *restrictInfoList) dropVolatileKeys(cat catalog.Catalog) {
	for _, ri := range l.all {
		if ri.isEquijoin && exprListHasVolatileBuiltin([]Expr{ri.clause}, cat) {
			ri.isEquijoin, ri.subplanKey = false, false
			ri.leftKey, ri.rightKey = nil, nil
			ri.leftRelids, ri.rightRelids = 0, 0
		}
	}
}

// assignEquivClasses gives every EC-member clause a dense, deterministic class
// id. Determinism matters directly: the class id decides which member carries
// a join's selectivity, so a map-iteration-ordered id would make the plan
// depend on Go's randomised map order.
func (l *restrictInfoList) assignEquivClasses(ec *equivClasses, classKey []*columnIdent) {
	roots := make([]columnIdent, 0, len(classKey))
	seen := make(map[columnIdent]bool)
	for _, k := range classKey {
		if k == nil {
			continue
		}
		root := ec.find(*k)
		if !seen[root] {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	sort.SliceStable(roots, func(i, j int) bool {
		return compareColumnIdent(roots[i], roots[j]) < 0
	})
	id := make(map[columnIdent]int, len(roots))
	for i, r := range roots {
		id[r] = i
	}
	for i, k := range classKey {
		if k == nil {
			continue
		}
		l.all[i].ecID = id[ec.find(*k)]
	}
	l.nclasses = len(roots)
}

// hasRelevantJoinClause is PG's `have_relevant_joinclause` (joininfo.c:39): is
// there a clause referencing both rels? Note what it does NOT require — that
// the clause be COVERED by the two rels. PG's test is a pair of overlaps
// (membership in rel1's joininfo means the clause references rel1;
// `bms_overlap(other_relids, required_relids)` is the second half), so a
// three-rel qual `a.x = b.y + c.z` makes a⋈b relevant even though the qual
// cannot be evaluated there yet. That is deliberate upstream: it is the
// enumerator's "are these two worth joining" heuristic, not a placement test.
// The placement test — which does require coverage — is `clausesFor` below.
func (l *restrictInfoList) hasRelevantJoinClause(a, b *RelOptInfo) bool {
	if l == nil || a == nil || b == nil {
		return false
	}
	return l.hasRelevantJoinClauseRelids(a.Relids, b.Relids)
}

// hasRelevantJoinClauseRelids is hasRelevantJoinClause over bare relsets, for
// callers that have not built the RelOptInfo yet.
func (l *restrictInfoList) hasRelevantJoinClauseRelids(a, b RelSet) bool {
	if l == nil {
		return false
	}
	for _, ri := range l.all {
		if rels := ri.connects(); relsOverlap(rels, a) && relsOverlap(rels, b) {
			return true
		}
	}
	return false
}

// hasNoJoinClauseAtAll reports whether the rel is connected to nothing — PG's
// `old_rel->joininfo == NIL && !old_rel->has_eclass_joins` (joinrels.c:120).
// It is the gate on phase 1's clauseless else-branch: such a rel is crossed in
// eagerly at every level rather than waiting for the last-ditch pass, so a
// 1-row disconnected dimension can join at level 2. P5.3 is its consumer.
func (l *restrictInfoList) hasNoJoinClauseAtAll(rel *RelOptInfo) bool {
	if rel == nil {
		return true
	}
	if l == nil {
		return true
	}
	for _, ri := range l.all {
		// One inside the relation is already applied (build_joinrel_joinlist,
		// has_relevant_eclass_joinclause).
		if rels := ri.connects(); relsOverlap(rels, rel.Relids) && !relsSubset(rels, rel.Relids) {
			return false
		}
	}
	return true
}

// clausesFor returns the clauses that become the joinrel's own restriction
// list when `outer` and `inner` are joined — PG's
// `build_joinrel_restrictlist` (relnode.c) rule: `required_relids` must be a
// SUBSET of the join's relids (the qual is computable here) and must touch
// both sides (it was not already applied below). Order is list order.
//
// Unlike hasRelevantJoinClause this DOES require coverage, because a clause is
// applied at the lowest level that can evaluate it (03 §5.4) and evaluating a
// clause whose third relation is not present is not possible.
func (l *restrictInfoList) clausesFor(outer, inner RelSet) []*restrictInfo {
	return dropRedundantSemiDerived(l.clausesForAll(outer, inner))
}

// clausesForAll is clausesFor before dropRedundantSemiDerived: every clause
// applicable at this split, semijoin-derived ones included, for the
// reduction that picks one per class by member order.
func (l *restrictInfoList) clausesForAll(outer, inner RelSet) []*restrictInfo {
	if l == nil || outer == 0 || inner == 0 || relsOverlap(outer, inner) {
		return nil
	}
	join := outer | inner
	var out []*restrictInfo
	for _, ri := range l.all {
		if !relsSubset(ri.relids, join) {
			continue
		}
		if !relsOverlap(ri.relids, outer) || !relsOverlap(ri.relids, inner) {
			continue
		}
		if !ri.keepsRHS(outer) || !ri.keepsRHS(inner) {
			continue
		}
		out = append(out, ri)
	}
	return out
}

// keepsRHS reports whether every path of the join input rels, if it has
// onlyBesideRel, still has its columns.
func (ri *restrictInfo) keepsRHS(rels RelSet) bool {
	return !relsOverlap(rels, ri.onlyBesideRel) || rels == ri.onlyBesideRel || !relsSubset(ri.semiLeft, rels)
}

// dropRedundantSemiDerived keeps a semijoin-derived clause (M0146-0127) only
// where it is the one clause of its equivalence class at this join: PG's
// generate_join_implied_equalities emits one clause per class, so at the
// semijoin itself — where the semijoin's own qual already equates the RHS to
// the class — the derived clause is not applied a second time (TPC-H Q21's
// `l2.l_orderkey = orders.o_orderkey` beside `l2.l_orderkey =
// l1.l_orderkey`).
func dropRedundantSemiDerived(ris []*restrictInfo) []*restrictInfo {
	tagged := false
	for _, ri := range ris {
		if ri.onlyBesideRel != 0 {
			tagged = true
			break
		}
	}
	if !tagged {
		return ris
	}
	explicit := map[int]bool{}
	for _, ri := range ris {
		if ri.onlyBesideRel == 0 && ri.ecID != noEquivClass {
			explicit[ri.ecID] = true
		}
	}
	out := ris[:0:0]
	kept := map[int]bool{}
	for _, ri := range ris {
		if ri.onlyBesideRel != 0 && ri.ecID != noEquivClass {
			if explicit[ri.ecID] || kept[ri.ecID] {
				continue
			}
			kept[ri.ecID] = true
		}
		out = append(out, ri)
	}
	return out
}

// buildJoinRelRestrictList is PG's build_joinrel_restrictlist (relnode.c:1285):
// the clauses that become the joinrel's restriction list for a specific outer/
// inner pair. A clause on one side only was applied when that side was made.
//
// Dedup is by pointer equality (PG's list_append_unique_ptr: the same
// RestrictInfo is linked into multiple input rels' joininfo lists, so two
// per-input scans see duplicates). M0128-P1.3.
func (l *restrictInfoList) buildJoinRelRestrictList(outer, inner RelSet, sjinfo *SpecialJoinInfo) []*restrictInfo {
	// Core set: clauses computable here that touch both sides.
	if sjinfo == nil || sjinfo.Jointype == parser.JoinSemi {
		// An inner join — and a SEMI join, whose qual is an ordinary class
		// member (M0146-0200): build_joinrel_restrictlist takes
		// generate_join_implied_equalities' one clause per class for every
		// join type. The class's chosen clause may be a semijoin-derived one
		// (TPC-H Q21's `orders.o_orderkey = l2.l_orderkey`, its first outer
		// member against the RHS), so the reduction runs before
		// dropRedundantSemiDerived, which then only removes a derived clause
		// the reduction left beside a written one.
		base := l.clausesForAll(outer, inner)
		if l != nil {
			base = l.reduceEquivClassJoinClauses(outer, inner, base)
		}
		base = dropRedundantSemiDerived(base)
		if sjinfo == nil {
			return base
		}
		return dedupRestrictInfoPtrs(base)
	}
	return atOuterJoin(slices.Clone(dedupRestrictInfoPtrs(l.clausesFor(outer, inner))))
}

// reduceEquivClassJoinClauses is `generate_join_implied_equalities_normal`
// (equivclass.c) for an inner join (M0146-0022): of an equivalence class's
// clauses applicable at this join, PG applies ONE, equating the first
// outer member to the first inner member in `ec_members` order, written
// outer = inner. The others are redundant because the members within
// each side are already equal. goopg applied every written and inferred
// clause (TPC-DS Q74's Join Filter carried three equalities where PG's
// has one).
//
// Fail-closed: a class keeps all its clauses unless every pair of same-side
// members is equated by some clause in the list (so a lower join or the scan
// already applied it; the seam's transitive closure supplies these), and a
// clause for the chosen pair exists. Classes with a single applicable
// clause are left as written.
func (l *restrictInfoList) reduceEquivClassJoinClauses(outer, inner RelSet, base []*restrictInfo) []*restrictInfo {
	if !l.ecReduce || len(base) < 2 {
		return base
	}
	count := map[int]int{}
	for _, ri := range base {
		if ri.ecID != noEquivClass && ri.isEquijoin {
			count[ri.ecID]++
		}
	}
	chosen := map[int]*restrictInfo{}
	for id, n := range count {
		if n < 2 {
			continue
		}
		if ri := l.equivClassJoinClause(id, outer, inner, base); ri != nil {
			chosen[id] = ri
		}
	}
	if len(chosen) == 0 {
		return base
	}
	out := make([]*restrictInfo, 0, len(base))
	emitted := map[int]bool{}
	for _, ri := range base {
		c, reduced := chosen[ri.ecID]
		if ri.ecID == noEquivClass || !reduced {
			out = append(out, ri)
			continue
		}
		if !emitted[ri.ecID] {
			emitted[ri.ecID] = true
			out = append(out, c)
		}
	}
	return out
}

// equivClassJoinClause returns the class's clause for this (outer, inner)
// split in PG's choice and orientation, or nil when the reduction is not
// provably safe (see reduceEquivClassJoinClauses).
func (l *restrictInfoList) equivClassJoinClause(id int, outer, inner RelSet, base []*restrictInfo) *restrictInfo {
	members := l.ecMembers[id]
	if len(members) == 0 {
		return nil
	}
	// Each member's input rel, read off the class's clauses.
	relOf := map[columnIdent]RelSet{}
	for _, ri := range l.all {
		if ri.ecID != id || !ri.isEquijoin {
			continue
		}
		li, rid, ok := ecEqualityIdents(ri.clause)
		if !ok {
			continue
		}
		relOf[li] = ri.leftRelids
		relOf[rid] = ri.rightRelids
	}
	var om, im []columnIdent
	for _, m := range members {
		r, ok := relOf[m]
		if !ok || relLevel(r) != 1 {
			return nil
		}
		if !relsSubset(r, outer|inner) {
			continue
		}
		if relsSubset(r, outer) {
			om = append(om, m)
		} else {
			im = append(im, m)
		}
	}
	if len(om) == 0 || len(im) == 0 || !l.allEquated(om) || !l.allEquated(im) {
		return nil
	}
	// A column goes before an expression on each side: best_score of
	// generate_join_implied_equalities_normal.
	o, i := preferredMember(om), preferredMember(im)
	for _, ri := range base {
		if ri.ecID != id || !ri.isEquijoin {
			continue
		}
		li, rid, ok := ecEqualityIdents(ri.clause)
		if !ok {
			continue
		}
		switch {
		case li == o && rid == i:
			return ri
		case li == i && rid == o:
			return l.flipped(ri)
		}
	}
	return nil
}

// preferredMember is the first column among ms, or the first member.
func preferredMember(ms []columnIdent) columnIdent {
	if i := slices.IndexFunc(ms, func(m columnIdent) bool { return !m.isExpr() }); i > 0 {
		return ms[i]
	}
	return ms[0]
}

// written is ri, or the clause that it is another way to write or a copy of.
func (ri *restrictInfo) written() *restrictInfo {
	if ri.flipOf != nil {
		ri = ri.flipOf
	}
	if ri.origin != nil {
		ri = ri.origin
	}
	return ri
}

// allEquated reports whether every pair of ms is equated by a clause.
func (l *restrictInfoList) allEquated(ms []columnIdent) bool {
	for i := range ms {
		for j := i + 1; j < len(ms); j++ {
			if !l.ecPairs[orderedPair(ms[i], ms[j])] {
				return false
			}
		}
	}
	return true
}

// oneClausePerEquatedClass is oneClausePerEquivClass for clauses that a join
// checks: one clause says as much as the others of its class only if the members
// on each side of the join are equal. Those of the condition of an IN are not
// always: in `x.a + 1 IN (SELECT k.a FROM k WHERE k.a = x.a)` nothing below the
// join equates x.a + 1 and x.a. Then all clauses of the class stay.
func (l *restrictInfoList) oneClausePerEquatedClass(clauses []*restrictInfo, inner RelSet) []*restrictInfo {
	kept := oneClausePerEquivClass(clauses)
	if l == nil || len(kept) == len(clauses) {
		return kept
	}
	sides := map[int]*[2][]columnIdent{}
	for _, ri := range clauses {
		if ri == nil || ri.ecID == noEquivClass {
			continue
		}
		left, right, ok := ecEqualityIdents(ri.clause)
		if !ok {
			continue
		}
		if relsOverlap(ri.leftRelids, inner) {
			left, right = right, left
		}
		s := sides[ri.ecID]
		if s == nil {
			s = &[2][]columnIdent{}
			sides[ri.ecID] = s
		}
		s[0], s[1] = append(s[0], left), append(s[1], right)
	}
	var out []*restrictInfo
	for _, ri := range clauses {
		if ri == nil {
			continue
		}
		s := sides[ri.ecID]
		if slices.Contains(kept, ri) || s != nil && !(l.connected(s[0]) && l.connected(s[1])) {
			out = append(out, ri)
		}
	}
	return out
}

// connected reports whether clauses in the list make all of ms equal.
func (l *restrictInfoList) connected(ms []columnIdent) bool {
	reached := ms[:1:1]
	for i := 0; i < len(reached); i++ {
		for _, m := range ms {
			if !slices.Contains(reached, m) && l.ecPairs[orderedPair(reached[i], m)] {
				reached = append(reached, m)
			}
		}
	}
	return !slices.ContainsFunc(ms, func(m columnIdent) bool { return !slices.Contains(reached, m) })
}

// flipped returns ri written the other way round (`r = l`), cached so the
// copy keeps one identity. Equality over one type is symmetric, so the
// operator is unchanged.
func (l *restrictInfoList) flipped(ri *restrictInfo) *restrictInfo {
	if f, ok := l.flips[ri]; ok {
		return f
	}
	bin := ri.clause.(*BinaryOp)
	nb := *bin
	nb.Left, nb.Right = bin.Right, bin.Left
	f := &restrictInfo{
		clause:      &nb,
		relids:      ri.relids,
		isEquijoin:  true,
		leftKey:     ri.rightKey,
		rightKey:    ri.leftKey,
		leftRelids:    ri.rightRelids,
		rightRelids:   ri.leftRelids,
		opLeftRelids:  ri.opRightRelids,
		opRightRelids: ri.opLeftRelids,
		inferred:    ri.inferred,
		ecID:        ri.ecID,
		// M0146-0127: the flipped clause reads the same RHS columns.
		onlyBesideRel: ri.onlyBesideRel,
		semiLeft:      ri.semiLeft,
		flipOf:        ri,
	}
	if l.flips == nil {
		l.flips = map[*restrictInfo]*restrictInfo{}
	}
	l.flips[ri] = f
	return f
}

// dedupRestrictInfoPtrs removes duplicate *restrictInfo entries by pointer
// equality, preserving order (PG's list_append_unique_ptr). The same
// RestrictInfo is linked into multiple input rels' joininfo lists in PG;
// goopg's flat-list scan can produce the same clause from both sides when
// two different input pairs can form the same joinrel — which only happens
// when join-order restrictions are present. M0128-P1.3.
func dedupRestrictInfoPtrs(clauses []*restrictInfo) []*restrictInfo {
	if len(clauses) <= 1 {
		return clauses
	}
	seen := make(map[*restrictInfo]bool, len(clauses))
	out := clauses[:0]
	for _, ri := range clauses {
		if seen[ri] {
			continue
		}
		seen[ri] = true
		out = append(out, ri)
	}
	return out
}

// selectivityClauses is `clausesFor` reduced to the clauses that may
// CONTRIBUTE SELECTIVITY at this join — 04 §5's equivalence-class rule, and
// P5.6's input to `calcJoinrelSize`.
//
// The rule, and why it is not a heuristic: PG's
// `generate_join_implied_equalities_normal` (equivclass.c) splits an EC's
// members into those computable at the outer rel and those computable at the
// inner rel, and emits exactly ONE clause equating one outer member to one
// inner member ("we can equate any one outer member to any one inner member").
// The members within each side are already equal — enforced below. So an EC
// with n members yields n-1 clauses over a whole join tree, never C(n,2). A
// join that applied `a.x = b.x` and then also charged for the inferred
// `a.x = c.x` AND `b.x = c.x` when c arrives would multiply one restriction's
// selectivity twice; that double-count is exactly what the old ×2.0
// `inferredEdgePenalty` (bushy.go:67) was papering over, in the cost dimension
// instead of the cardinality one where the error lives.
//
// Which member survives: PG scores candidate pairs by operand Var-ness and
// hashjoinability (`select_equality_operator`, best_score up to 3). Every EC
// member goopg builds is already Var = Var of one type (isColumnRefEquality
// rejects the rest), so the only dimension that discriminates here is written
// versus synthesised — and the written clause is the one the estimator has
// statistics for and the user's own predicate. Explicit therefore beats
// inferred; ties go to list order, so the answer does not move between runs.
//
// The reduction itself lives in `oneClausePerEquivClass` (joinrelsize.go),
// because `calcJoinrelSize` is handed the joinrel's FULL restriction list —
// what the path generators must evaluate — and has to apply the same rule from
// the other direction.
func (l *restrictInfoList) selectivityClauses(outer, inner RelSet) []*restrictInfo {
	return oneClausePerEquivClass(l.clausesFor(outer, inner))
}

// leafSpan is one leaf's column-index range in the per-leaf table that
// replaced the bare `cumOffsets []int` (M0142-0008a-3i-plumbing-b2 design
// doc §25.3/§26): a REAL leaf's span is exactly what `ctx.bindings` already
// assigned it; a SYNTHETIC (Semi/Anti RHS) leaf's span is appended after the
// total real width instead of inline at its walk position, because the two
// coordinate spaces (leaf/RelSet-bit "walk order" vs. column-index space)
// stop coinciding the moment a synthetic leaf sits ahead of a real one in
// walk order (§25.1's traced `qualAC` misattribution). Unlike the old
// `cumOffsets`, a `[]leafSpan` need not be monotonic across leaves.
type leafSpan struct {
	lo, hi int
}

// spansFromCumulative adapts a plain monotonic prefix-sum array into the
// `[]leafSpan` shape `relidsOfExpr`/`tableForCol` now share across both
// layers. Its last production caller went away when P0-H11 made
// `joinlistProblem` carry `[]leafSpan` directly (the bushy/joinlist layer's
// own "flavor 2" coordinate space, §26.1, which has no synthetic leaves and
// so was always contiguous); it survives as the test-fixture convenience the
// per-leaf span tests build their contiguous tables with.
func spansFromCumulative(cum []int) []leafSpan {
	if len(cum) < 2 {
		return nil
	}
	spans := make([]leafSpan, len(cum)-1)
	for i := range spans {
		spans[i] = leafSpan{lo: cum[i], hi: cum[i+1]}
	}
	return spans
}

// relidsOfExpr is the set of FROM positions an expression references, in the
// coordinate space `spans` describes (the same one `tableForCol` reads).
// ok is false when a referenced column falls outside every relation's slice of
// the schema, which means the caller's offsets do not describe this expression
// and any relset derived from it would be a guess. tableForCol collapses that
// case and the multi-rel case into the same -1; a clause list cannot, since
// spanning several relations is the normal state of a join clause.
func relidsOfExpr(e Expr, spans []leafSpan) (RelSet, bool) {
	if e == nil || len(spans) < 1 {
		return 0, false
	}
	var set RelSet
	ok := true
	visitColumnRefsForTable(e, func(colIdx int) {
		for t, sp := range spans {
			if colIdx >= sp.lo && colIdx < sp.hi {
				if t >= maxSearchRels {
					ok = false
					return
				}
				set |= RelSet(1) << uint(t)
				return
			}
		}
		ok = false
	})
	if !ok {
		return 0, false
	}
	return set, true
}

// ---------------------------------------------------------------------------
// M0127-P6.3 — the three coordinate/edge helpers that outlived `bushy.go`.
//
// They were written for the old subset-bitmask DP's edge extraction and were
// deleted from under it with the rest of that file (08 §4), but each has a
// live consumer in the clause-producing path: `plannerCommonEquijoinsAcrossOr`
// feeds `buildRestrictInfos` below and `pushdown.go`'s cross-join promotion,
// and `tableForCol` / `visitColumnRefsForTable` are how BOTH this file's
// `relSetOf` and `local_filters.go`'s conjunct partition attribute an
// expression to a FROM position. They move here rather than dying because the
// question they answer — "which relation does this conjunct read?" — is this
// file's question, not the enumerator's.

// plannerCommonEquijoinsAcrossOr is the planner-Expr counterpart of
// commonEquijoinsAcrossOr in joinorder.go. Returns equality
// expressions of the form `t1.col = t2.col` that appear in every
// branch of an OR predicate.
func plannerCommonEquijoinsAcrossOr(e Expr) []*BinaryOp {
	bin, ok := e.(*BinaryOp)
	if !ok || bin.Op != parser.OpOr {
		return nil
	}
	branches := flattenPlannerOr(bin)
	if len(branches) < 2 {
		return nil
	}
	branchEqs := make([]map[string]*BinaryOp, len(branches))
	for i, br := range branches {
		branchEqs[i] = map[string]*BinaryOp{}
		for _, c := range splitAnd(br) {
			b, ok := c.(*BinaryOp)
			if !ok || b.Op != parser.OpEq {
				continue
			}
			lc, lok := b.Left.(*ColumnRef)
			rc, rok := b.Right.(*ColumnRef)
			if !lok || !rok {
				continue
			}
			branchEqs[i][colRefIndexPairKey(lc, rc)] = b
		}
	}
	var common []*BinaryOp
	for k, v := range branchEqs[0] {
		ok := true
		for j := 1; j < len(branchEqs); j++ {
			if _, present := branchEqs[j][k]; !present {
				ok = false
				break
			}
		}
		if ok {
			common = append(common, v)
		}
	}
	return common
}

func flattenPlannerOr(e Expr) []Expr {
	bin, ok := e.(*BinaryOp)
	if !ok || bin.Op != parser.OpOr {
		return []Expr{e}
	}
	out := flattenPlannerOr(bin.Left)
	out = append(out, flattenPlannerOr(bin.Right)...)
	return out
}

// colRefIndexPairKey produces an order-independent key for two
// planner ColumnRef nodes via their resolved column indices.
func colRefIndexPairKey(a, b *ColumnRef) string {
	li, ri := a.Index, b.Index
	if li > ri {
		li, ri = ri, li
	}
	return fmt.Sprintf("%d==%d", li, ri)
}

// tableForCol returns the FROM-table index that all ColumnRef nodes
// in e belong to, or -1 if columns span multiple tables.
func tableForCol(e Expr, spans []leafSpan) int {
	result := -1
	visitColumnRefsForTable(e, func(colIdx int) {
		for t, sp := range spans {
			if colIdx >= sp.lo && colIdx < sp.hi {
				if result == -1 {
					result = t
				} else if result != t {
					result = -2 // spans multiple tables
				}
				return
			}
		}
		result = -2 // column not in any table
	})
	if result < 0 {
		return -1
	}
	return result
}

// visitColumnRefsForTable invokes onIdx with the Index of every
// same-scope *ColumnRef in e. Its one live consumer is tableForCol.
//
// M0125-0002 commit 4: built on walkExprRefs / exprChildSlots instead
// of its own 12-of-32 type switch. Child structure comes from the
// primitive, so a ColumnRef under IS NULL, a cast, a row constructor
// or IS DISTINCT FROM — all silently skipped by the old arms — now
// contributes its index, and tableForCol attributes the conjunct
// correctly instead of answering -1 from a partial reference set.
//
// Scope policy: scopeIgnore. tableForCol's cumOffsets attribution is
// only meaningful for indices in THIS scope's coordinate space: an
// inner plan's ColumnRefs index the subplan's own schema and an
// *OuterColumnRef names a scope above, so neither reaches onIdx (the
// old walker's documented declines, preserved — see
// visit_refs_for_table_arms_test.go). A subquery node's PARAM_EXEC
// Args are same-scope slots and ARE visited now, as is the Operand of
// a Plan-carrying InExpr — the old arm returned before visiting
// anything when Plan != nil, so `col IN (subquery)` read as "no
// table" even though col is an ordinary same-scope reference.
//
// An unenumerated type panics, matching PG's
// expression_tree_walker_impl (nodeFuncs.c:2667); a silent skip means
// tableForCol partitions on an incomplete reference set (RC-1a).
func visitColumnRefsForTable(e Expr, onIdx func(int)) {
	walkExprRefs(e, scopeIgnore, exprVisitor{
		Visit: func(x Expr) bool {
			if cr, ok := x.(*ColumnRef); ok {
				onIdx(cr.Index)
			}
			return true
		},
		OnUnknown: func(x Expr) {
			panic(fmt.Sprintf("visitColumnRefsForTable: unrecognized expression type %T — "+
				"teach exprChildSlots (exprwalk.go) about it; a silent skip makes "+
				"tableForCol partition on an incomplete reference set", x))
		},
	})
}

// ojHeldQual is an outer join's preserved-side-only ON conjunct together with
// the join's scope, given as one representative column per scope leaf so each
// joinlist problem can re-express it in its own item coordinates (M0147-0053).
type ojHeldQual struct {
	clause    Expr
	scopeCols []int
}

// appendOJHeld adds the held outer-join conjuncts this problem owns: those
// whose whole scope resolves to two or more of its items. A scope that falls
// inside one item belongs to the sub-problem that splits it, and a scope that
// does not resolve here belongs to another problem; exactly one problem — the
// lowest whose items separate the join's two sides — takes each qual.
func (l *restrictInfoList) appendOJHeld(held []ojHeldQual, spans []leafSpan) {
	if l == nil {
		return
	}
	for _, h := range held {
		var scope RelSet
		ok := len(h.scopeCols) > 0
		for _, col := range h.scopeCols {
			rs, resolved := relidsOfExpr(&ColumnRef{Index: col}, spans)
			if !resolved || rs == 0 {
				ok = false
				break
			}
			scope |= rs
		}
		if !ok || relLevel(scope) < 2 {
			continue
		}
		own, resolved := relidsOfExpr(h.clause, spans)
		if !resolved || !relsSubset(own, scope) {
			continue
		}
		l.all = append(l.all, &restrictInfo{clause: h.clause, relids: scope, ecID: noEquivClass, ojHeld: true})
	}
}

// placeHeldClauses gives a condition of an outer join on its preserved side the
// relids of the join that adds the nullable side (required_relids). With the
// whole syntactic scope as relids it went to a later join if the search changed
// the order.
func (l *restrictInfoList) placeHeldClauses(sjis []*SpecialJoinInfo, spans []leafSpan) {
	for _, ri := range l.all {
		if !ri.ojHeld {
			continue
		}
		own, ok := relidsOfExpr(ri.clause, spans)
		if !ok {
			continue
		}
		for _, sj := range sjis {
			if (sj.Jointype == parser.JoinLeft || sj.Jointype == parser.JoinAnti) && sj.SynLefthand|sj.SynRighthand == ri.relids {
				ri.relids = own | sj.MinLefthand | sj.MinRighthand
				break
			}
		}
	}
}

// mergeKeys are the two sides as a merge join sorts them.
func (ri *restrictInfo) mergeKeys() (left, right Expr) {
	return orderedAs(ri.leftKey), orderedAs(ri.rightKey)
}
