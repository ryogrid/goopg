package optimizer

import (
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// M0075-0001: equivalence-class inference for transitive
// equality predicates. PostgreSQL's planner identifies
// `a = b AND b = c` and synthesises `a = c` so the join-
// order DP gets the additional edge in its search graph.
// goopg's planner did NOT have this; Q5's
// `c.nationkey = s.nationkey AND s.nationkey = n.nationkey`
// missed the implied `c.nationkey = n.nationkey` and the
// bushy DP couldn't consider the alternative join orders
// it enables.
//
// This file lives at the planner-side hook point (called
// by tryBushyDP after splitAnd, before buildJoinGraph).
// See docs/design/0075-0001-q5-equivalence-class-inference.md.

// columnIdent uniquely identifies a column for
// equivalence-class tracking. Source-table-aware so
// `a.id` and `b.id` (different aliases of the same table
// or same name across tables) don't get incorrectly merged.
//
// Type-aware (typeName) so cross-type equalities don't
// merge classes — int4 = int8 with implicit cast stays
// as a literal predicate.
type columnIdent struct {
	name           string
	sourceTableIdx int16
	schemaIndex    int
	typeName       string
}

// equivClasses is a union-find structure tracking which
// columnIdents are in the same equivalence class via
// observed equality predicates. Used only for
// inferTransitiveEqualities — not retained.
type equivClasses struct {
	parent map[columnIdent]columnIdent
	rank   map[columnIdent]int
}

func newEquivClasses() *equivClasses {
	return &equivClasses{
		parent: make(map[columnIdent]columnIdent),
		rank:   make(map[columnIdent]int),
	}
}

func (ec *equivClasses) find(c columnIdent) columnIdent {
	if _, ok := ec.parent[c]; !ok {
		ec.parent[c] = c
		return c
	}
	if ec.parent[c] != c {
		ec.parent[c] = ec.find(ec.parent[c])
	}
	return ec.parent[c]
}

func (ec *equivClasses) union(a, b columnIdent) {
	ra := ec.find(a)
	rb := ec.find(b)
	if ra == rb {
		return
	}
	if ec.rank[ra] < ec.rank[rb] {
		ra, rb = rb, ra
	}
	ec.parent[rb] = ra
	if ec.rank[ra] == ec.rank[rb] {
		ec.rank[ra]++
	}
}

// classes returns each equivalence class as a slice of
// its members. Classes with only one member are skipped
// (no closure to synthesise from a singleton).
//
// M0076-0004: each class's member slice is sorted by
// `compareColumnIdent` so the synthesised conjunct
// sequence in `inferTransitiveEqualities` is
// reproducible across runs (essential for plan-snapshot
// diff stability — Go's map iteration is intentionally
// nondeterministic).
func (ec *equivClasses) classes() map[columnIdent][]columnIdent {
	result := make(map[columnIdent][]columnIdent)
	for k := range ec.parent {
		root := ec.find(k)
		result[root] = append(result[root], k)
	}
	// Filter out singletons + sort each class.
	for root, members := range result {
		if len(members) < 2 {
			delete(result, root)
			continue
		}
		sort.SliceStable(members, func(i, j int) bool {
			return compareColumnIdent(members[i], members[j]) < 0
		})
		result[root] = members
	}
	return result
}

// inferTransitiveEqualities walks the WHERE conjuncts,
// identifies ColumnRef = ColumnRef equalities, builds
// equivalence classes, and returns synthesised closure
// predicates that are NOT already present in the input.
//
// E.g. given `[a=b, b=c]`, returns `[a=c]`. Given
// `[a=b, b=c, c=d]`, returns `[a=c, a=d, b=d]`.
//
// Type-aware: ColumnRef pairs of different types are NOT
// merged. SourceTableIdx-aware (M0071-0009): same-name
// columns from different aliases stay in different
// classes via the columnIdent disambiguation.
//
// The returned slice contains fresh `*BinaryOp{Op: OpEq}`
// nodes; the caller appends them to its conjunct list
// before buildJoinGraph / enumerateBushyPlans.
// inferEquivClassConstants is `inferTransitiveEqualities` restricted to its
// CONSTANT-propagation half — take2 P1-20.
//
// The two halves are separated because their blast radii differ by an order of
// magnitude. Propagating `a = 42` to every member of a's class only ADDS
// restrictions, so a relation can be filtered earlier and no join order is
// re-opened. Synthesising the transitive `a = c` from `a = b, b = c` hands the
// search new JOIN CLAUSES, which changes which orders are legal and reshapes
// plans broadly — measured: it broke the pinned-semi-join layout
// TestPreDPPinnedSemiKeysResolveAfterDP asserts, on a query with no constants
// in it at all.
//
// The search therefore takes the constant half only. The transitive half keeps
// its single legacy caller (pushPredicatesIntoCrossJoins) until it is evaluated
// on its own, which is a separate item.
func inferEquivClassConstants(conjuncts []Expr) []Expr {
	return inferEqualitiesClosure(conjuncts, false)
}

func inferTransitiveEqualities(conjuncts []Expr) []Expr {
	return inferEqualitiesClosure(conjuncts, true)
}

func inferEqualitiesClosure(conjuncts []Expr, emitTransitive bool) []Expr {
	if len(conjuncts) == 0 {
		return nil
	}

	ec := newEquivClasses()
	order := memberOrder{}
	seenPairs := make(map[[2]columnIdent]bool)
	columnRefByIdent := make(map[columnIdent]Expr)
	// take2 P1-20: constants seen against a class member, and the members a
	// constant has already been stated for. See constant propagation below.
	constByIdent := make(map[columnIdent]Expr)
	seenConst := make(map[columnIdent]bool)

	// Pass 1: build equivalence classes from explicit member equalities —
	// `ColumnRef = ColumnRef`, and since M0146-0005do a single-relation
	// expression member on either side (ecEquality); record explicit pairs
	// to avoid re-synthesising them.
	for _, c := range conjuncts {
		la, lb, ok := ecEquality(c)
		if !ok {
			continue
		}
		ia, _ := ecMemberIdent(la)
		ib, _ := ecMemberIdent(lb)
		if ia == ib {
			continue
		}
		ec.union(ia, ib)
		order.equate(ia, ib)
		seenPairs[orderedPair(ia, ib)] = true
		columnRefByIdent[ia] = la
		columnRefByIdent[ib] = lb
	}

	// Pass 1b: record `member = const` restrictions — take2 P1-20.
	//
	// PostgreSQL's equivalence classes carry constants, and equivclass.c
	// generates a `var = const` restriction for EVERY member of a class that
	// has one. goopg's closure synthesised only column-to-column equalities,
	// so a constant stated against one member never reached the others.
	//
	// Measured on the TPC-H bench clusters,
	// `customer, orders WHERE c_custkey = o_custkey AND c_custkey = 42`:
	//
	//	PG     Index Cond: (o_custkey = '42') -> 16 rows, total cost 13.30
	//	goopg  Parallel Index Only Scan on orders, rows=1500000, cost 32249.25
	//
	// A 2400x cost difference, and in execution the whole `orders` relation
	// scanned instead of one key's worth. This is one of the transformations
	// equivalence classes exist for.
	for _, c := range conjuncts {
		cr, konst, ok := isColumnRefConstEquality(c)
		if !ok {
			continue
		}
		id := identOf(cr)
		columnRefByIdent[id] = cr
		if _, dup := constByIdent[id]; !dup {
			constByIdent[id] = konst
		}
		// The restriction is already stated for this member; only the OTHER
		// members need one synthesised.
		seenConst[id] = true
	}

	// Pass 2: synthesise the closure — for each
	// equivalence class with ≥ 2 members, emit
	// `member[i] = member[j]` for every pair NOT in
	// seenPairs.
	//
	// M0076-0004: iterate classes in a deterministic
	// order (sorted by root columnIdent). Without this,
	// Go's map iteration order varies per run and the
	// synthesised conjunct sequence appended to the DP's
	// conjunct list shifts between runs, causing
	// non-reproducible plan choices.
	var added []Expr
	classMap := ec.classes()
	roots := make([]columnIdent, 0, len(classMap))
	for root := range classMap {
		roots = append(roots, root)
	}
	sort.SliceStable(roots, func(i, j int) bool {
		return compareColumnIdent(roots[i], roots[j]) < 0
	})
	for _, root := range roots {
		members := classMap[root]
		if emitTransitive {
			added = append(added, scanEqualities(order[members[0]].members, columnIdent.relation, seenPairs, columnRefByIdent)...)
		}
		for i := 0; emitTransitive && i < len(members); i++ {
			for j := i + 1; j < len(members); j++ {
				p := orderedPair(members[i], members[j])
				if r := members[i].relation(); seenPairs[p] || r != 0 && r == members[j].relation() {
					continue
				}
				a := columnRefByIdent[members[i]]
				b := columnRefByIdent[members[j]]
				if a == nil || b == nil {
					continue
				}
				added = append(added, &BinaryOp{
					Op:    parser.OpEq,
					Left:  a,
					Right: b,
				})
				seenPairs[p] = true
			}
		}

		// Constant propagation for this class. If ANY member is equated to a
		// constant, every other member is too — that is what makes the class
		// an equivalence class. Emitted in the members' own deterministic
		// order for the same reproducibility reason the pair loop above is
		// (M0076-0004).
		var konst Expr
		for _, m := range members {
			if k, ok := constByIdent[m]; ok {
				konst = k
				break
			}
		}
		if konst == nil {
			continue
		}
		for _, m := range members {
			if seenConst[m] {
				continue
			}
			ref := columnRefByIdent[m]
			if ref == nil {
				continue
			}
			added = append(added, &BinaryOp{
				Op:    parser.OpEq,
				Left:  ref,
				Right: konst,
			})
			seenConst[m] = true
		}
	}
	return added
}

// relation tells the member's relation, or is 0.
func (id columnIdent) relation() int { return int(id.sourceTableIdx) }

// memberOrder has for each member its equivalence class.
type memberOrder map[columnIdent]*orderedClass

// orderedClass is a class with ec_members in PostgreSQL's order: as
// process_equivalence adds them while it walks the equalities.
type orderedClass struct{ members []columnIdent }

func (o memberOrder) equate(l, r columnIdent) {
	lc, rc := o[l], o[r]
	switch {
	case lc == nil && rc == nil:
		lc = &orderedClass{[]columnIdent{l, r}}
		o[l], o[r] = lc, lc
	case rc == nil:
		lc.members = append(lc.members, r)
		o[r] = lc
	case lc == nil:
		rc.members = append(rc.members, l)
		o[l] = rc
	case lc != rc:
		lc.members = append(lc.members, rc.members...)
		for _, m := range rc.members {
			o[m] = lc
		}
	}
}

// scanEqualities are generate_base_implied_equalities_no_const for one class: each
// member is equal to the one before it of the same relation. Those that are equal by
// the pairs in stated already get no condition. The new pairs go into stated.
func scanEqualities(members []columnIdent, relation func(columnIdent) int, stated map[[2]columnIdent]bool, exprs map[columnIdent]Expr) []Expr {
	var out []Expr
	group := map[columnIdent]int{} // members that are equal have the same number
	for i, m := range members {
		group[m] = i
		for _, o := range members[:i] {
			if relation(m) != 0 && relation(m) == relation(o) && stated[orderedPair(m, o)] {
				mergeGroups(group, group[o], group[m])
			}
		}
	}
	prev := map[int]columnIdent{}
	for _, m := range members {
		r := relation(m)
		if r == 0 || exprs[m] == nil {
			continue
		}
		if p, ok := prev[r]; ok && group[p] != group[m] {
			out = append(out, &BinaryOp{Op: parser.OpEq, Left: exprs[p], Right: exprs[m]})
			stated[orderedPair(p, m)] = true
			mergeGroups(group, group[p], group[m])
		}
		prev[r] = m
	}
	return out
}

func mergeGroups(group map[columnIdent]int, to, from int) {
	for m, g := range group {
		if g == from {
			group[m] = to
		}
	}
}

// isColumnRefConstEquality recognises `col = const` and `const = col`, the
// shape that makes an equivalence class `ec_has_const` upstream.
//
// Only a literal or a parameter of the statement is propagated: a volatile
// expression must not be evaluated a second time for another relation, where it
// might not agree with itself.
func isColumnRefConstEquality(e Expr) (*ColumnRef, Expr, bool) {
	bo, ok := e.(*BinaryOp)
	if !ok || bo.Op != parser.OpEq {
		return nil, nil, false
	}
	if cr, isCol := bo.Left.(*ColumnRef); isCol && isEquivalenceConst(bo.Right) {
		return cr, bo.Right, true
	}
	if cr, isCol := bo.Right.(*ColumnRef); isCol && isEquivalenceConst(bo.Left) {
		return cr, bo.Left, true
	}
	return nil, nil, false
}


// smallAnchorRowsThreshold is the design 02 §5 small-anchor
// row-count limit. A relation whose post-filter rowcount fits
// in this many rows qualifies as an "anchor" — the bushy DP
// is allowed to synthesise equality edges from it to any
// non-anchor relation in its equivalence class. The initial
// value of 1024 is intentionally permissive; raising the bar
// (e.g., 256) is a safe regression-tightening knob for future
// tuning. (M0077-0004 / Slice D.)
const smallAnchorRowsThreshold = 1024

// R36 NOTE (inert today, load-bearing if this is ever wired up): anchoring
// rule (2) below tests `filteredRows*2 <= baseRows`. Since R36 removed the
// reliability gate, EVERY relation carrying an unreliable filter now scales by
// a DEFAULT_* constant (0.005 or 1/3), both below 1/2 — so the rule became
// VACUOUSLY TRUE for them and would make every filtered relation an anchor,
// synthesising inferred join edges. That is an ENUMERATION change, and
// over-firing here is what produced the M0075/M0076 Q9 380-600 s hang this rule
// was written to prevent. `inferAnchoredEqualities` has no non-test caller at
// present, which is the only reason R36 did not have to address it. Re-derive
// the threshold before giving it one.
// inferAnchoredEqualities is the M0077-0004 (Slice D)
// selective alternative to `inferTransitiveEqualities`.
// Instead of the full transitive closure, it synthesises
// only edges that go FROM an anchor relation TO a
// non-anchor relation in the same equivalence class, where
// "anchor" means at least one of:
//
//  1. the relation is `SmallDimension`-flagged
//     (catalog hint — region / nation in TPC-H);
//  2. its local filter halved the relation
//     (`filteredRows*2 ≤ baseRows`);
//  3. its post-filter rowcount fits inside
//     `smallAnchorRowsThreshold`.
//
// The output edges are tagged inferred via
// `buildJoinGraph`'s `inferredCount` parameter, so
// M0076-0004's `inferredEdgePenalty` keeps them as a final
// tiebreaker against an explicit equivalent.
//
// Why this avoids the M0075-0001 / M0076-0001 Q9 regression
// mode: large-fact equivalence classes whose members are
// neither SmallDimension nor selectively filtered get NO
// synthesised edges. The Q9 hang at 380-600 s with 0 rows
// was caused by the global hook firing on exactly that
// shape; the anchored rule structurally excludes it.
//
// (M0077-0004 / Slice D per design 02 §5.)
func inferAnchoredEqualities(conjuncts []Expr, rels []baseRelInfo) []Expr {
	if len(conjuncts) == 0 || len(rels) == 0 {
		return nil
	}

	// Mark each relation as anchor / non-anchor and build a
	// SourceTableIdx → bindingIdx lookup (so ColumnRefs can
	// be mapped back to their relation when checking
	// anchor-ness during class iteration).
	isAnchor := make(map[int]bool, len(rels))
	srcToBinding := make(map[int16]int, len(rels))
	for _, ri := range rels {
		if ri.bindingIdx < 0 || ri.sourceIdx == 0 {
			continue
		}
		srcToBinding[ri.sourceIdx] = ri.bindingIdx
		switch {
		case ri.isSmallDimension:
			isAnchor[ri.bindingIdx] = true
		case ri.hasLocalFilter && ri.baseRows > 0 && ri.filteredRows > 0 &&
			ri.filteredRows*2 <= ri.baseRows:
			isAnchor[ri.bindingIdx] = true
		case ri.filteredRows > 0 && ri.filteredRows <= smallAnchorRowsThreshold:
			isAnchor[ri.bindingIdx] = true
		}
	}
	if len(isAnchor) == 0 {
		// No anchor exists in any class → nothing to
		// synthesise from.
		return nil
	}

	// Pass 1: build equivalence classes from explicit
	// `ColumnRef = ColumnRef` predicates (mirrors
	// inferTransitiveEqualities). Record explicit pairs to
	// avoid re-emitting them.
	ec := newEquivClasses()
	seenPairs := make(map[[2]columnIdent]bool)
	columnRefByIdent := make(map[columnIdent]*ColumnRef)
	for _, c := range conjuncts {
		la, lb, ok := isColumnRefEquality(c)
		if !ok {
			continue
		}
		ia := identOf(la)
		ib := identOf(lb)
		if ia == ib {
			continue
		}
		ec.union(ia, ib)
		seenPairs[orderedPair(ia, ib)] = true
		columnRefByIdent[ia] = la
		columnRefByIdent[ib] = lb
	}

	// Pass 2: for each class, partition members into
	// anchors and non-anchors. Synthesise anchor →
	// non-anchor edges only. Skip pairs already seen
	// (explicit predicates). Cap synthesised edges per
	// (target, class) to one — the anchor brings the
	// non-anchor under selective control once, additional
	// edges to the same target add no new selectivity.
	//
	// Iterate classes in the same deterministic order as
	// inferTransitiveEqualities so synthesised conjunct
	// sequence is reproducible (M0076-0004 carry).
	classMap := ec.classes()
	roots := make([]columnIdent, 0, len(classMap))
	for root := range classMap {
		roots = append(roots, root)
	}
	sort.SliceStable(roots, func(i, j int) bool {
		return compareColumnIdent(roots[i], roots[j]) < 0
	})

	var added []Expr
	for _, root := range roots {
		members := classMap[root]
		// Split into anchors / non-anchors via SourceTableIdx → bindingIdx → isAnchor.
		anchors := make([]columnIdent, 0, len(members))
		nonAnchors := make([]columnIdent, 0, len(members))
		for _, m := range members {
			cr := columnRefByIdent[m]
			if cr == nil {
				continue
			}
			bIdx, ok := srcToBinding[cr.SourceTableIdx]
			if !ok {
				// SourceTableIdx unknown — treat as non-anchor.
				nonAnchors = append(nonAnchors, m)
				continue
			}
			if isAnchor[bIdx] {
				anchors = append(anchors, m)
			} else {
				nonAnchors = append(nonAnchors, m)
			}
		}
		if len(anchors) == 0 || len(nonAnchors) == 0 {
			continue
		}
		// One synthesised edge per non-anchor target. Prefer
		// the first anchor (already in deterministic order
		// from `classes()`).
		for _, target := range nonAnchors {
			source := anchors[0]
			pair := orderedPair(source, target)
			if seenPairs[pair] {
				continue
			}
			a := columnRefByIdent[source]
			b := columnRefByIdent[target]
			if a == nil || b == nil {
				continue
			}
			added = append(added, &BinaryOp{
				Op:    parser.OpEq,
				Left:  a,
				Right: b,
			})
			seenPairs[pair] = true
		}
	}
	return added
}

// isColumnRefEquality returns the (left, right) ColumnRefs
// when expr is `ColRef = ColRef` with types of one operator
// family (sameEqualityFamily). Otherwise (_, _, false).
func isColumnRefEquality(e Expr) (*ColumnRef, *ColumnRef, bool) {
	bo, ok := e.(*BinaryOp)
	if !ok || bo.Op != parser.OpEq || bo.NoMerge {
		return nil, nil, false
	}
	l, lok := bo.Left.(*ColumnRef)
	r, rok := bo.Right.(*ColumnRef)
	if !lok || !rok {
		return nil, nil, false
	}
	if !sameEqualityFamily(l.Type.Name, r.Type.Name) {
		return nil, nil, false
	}
	return l, r, true
}

// equalityType is commonTypeCanonical, with text for varchar: PostgreSQL has no
// other = for it than that of text.
func equalityType(name string) string {
	if t := commonTypeCanonical(name); t != "varchar" {
		return t
	}
	return "text"
}

// sameEqualityFamily reports whether = between the two types, and between each of
// them and a third of the kind, is of one btree family without a cast: then
// process_equivalence takes both sides into one class.
func sameEqualityFamily(l, r string) bool {
	if equalityType(l) == equalityType(r) {
		return true
	}
	return isIntegerLikeType(l) && isIntegerLikeType(r)
}

// ecEquality is isColumnRefEquality widened to the members PG's
// equivalence classes take (M0146-0005do). process_equivalence
// (equivclass.c) accepts any non-volatile expression on either side of a
// mergejoinable equality, so in TPC-DS Q59
// `wss.d_week_seq = wss_1.d_week_seq - 52` puts the expression
// `wss_1.d_week_seq - 52` in wss.d_week_seq's class, and
// generate_join_implied_equalities derives
// `(wss_1.d_week_seq - 52) = d.d_week_seq` from it.
//
// A side is a member when ecMemberIdent accepts it and both sides are of one
// btree family.
func ecEquality(e Expr) (Expr, Expr, bool) {
	bo, ok := e.(*BinaryOp)
	if !ok || bo.Op != parser.OpEq || bo.NoMerge {
		return nil, nil, false
	}
	if _, ok := ecMemberIdent(bo.Left); !ok {
		return nil, nil, false
	}
	if _, ok := ecMemberIdent(bo.Right); !ok {
		return nil, nil, false
	}
	lt, rt := ecMemberType(bo.Left), ecMemberType(bo.Right)
	if lt == "" || rt == "" || !sameEqualityFamily(lt, rt) {
		return nil, nil, false
	}
	return bo.Left, bo.Right, true
}

// ecMemberType is a member's type: a column's own, or the type the
// resolver stamped on an operator's result (BinaryOp.ResultType), else
// exprType's.
func ecMemberType(e Expr) string {
	if bo, ok := e.(*BinaryOp); ok && bo.ResultType != "" {
		return bo.ResultType
	}
	return exprType(e).Name
}

// ecEqualityIdents is ecEquality returning the two members' keys.
func ecEqualityIdents(e Expr) (columnIdent, columnIdent, bool) {
	l, r, ok := ecEquality(e)
	if !ok {
		return columnIdent{}, columnIdent{}, false
	}
	li, _ := ecMemberIdent(l)
	ri, _ := ecMemberIdent(r)
	return li, ri, true
}

// exprMemberPrefix starts the name of a member that is not a column.
const exprMemberPrefix = "\x00expr\x00"

// isExpr reports whether the member is not a column.
func (id columnIdent) isExpr() bool { return strings.HasPrefix(id.name, exprMemberPrefix) }

// ecMemberIdent keys an equivalence-class member. A ColumnRef keys as
// identOf does. Any other expression is a member only when it is built
// from this level's columns of ONE relation, constants, operators, casts
// and built-in functions that are not volatile — no user's function (which
// needs a catalog to tell), no sublink, no outer reference — and reads at
// least one column (a column-free expression is a constant, which the class takes
// through its const arm instead). It keys on its identity key.
func ecMemberIdent(e Expr) (columnIdent, bool) {
	if cr, ok := e.(*ColumnRef); ok {
		return identOf(cr), true
	}
	src := int16(0)
	cols := 0
	ok := true
	// The recursion is walkExprRefs's (scopeVeto: a sublink aborts it);
	// the closure only classifies each node.
	walked := walkExprRefs(e, scopeVeto, exprVisitor{
		Visit: func(x Expr) bool {
			if !ok {
				return false
			}
			switch v := x.(type) {
			case *ColumnRef:
				if v.SourceTableIdx == 0 || (src != 0 && v.SourceTableIdx != src) {
					ok = false
					return false
				}
				src = v.SourceTableIdx
				cols++
			case *BinaryOp, *UnaryOp, *CastExpr, *ExtractExpr:
			case *FuncCall:
				// ReturnType marks a user's function.
				if v.ReturnType != "" || v.Op != nil || v.Star || catalog.FuncNameIsVolatile(strings.ToLower(v.Name)) || !parsefunc.IsBuiltinFunction(v.Name) {
					ok = false
					return false
				}
			default:
				if !isConstExpr(x) {
					ok = false
					return false
				}
			}
			return true
		},
	})
	ok = ok && walked
	if !ok || cols == 0 {
		return columnIdent{}, false
	}
	key, keyed := exprIdentityKey(e, scopeVeto)
	if !keyed {
		return columnIdent{}, false
	}
	return columnIdent{
		name:           exprMemberPrefix + key,
		sourceTableIdx: src,
		schemaIndex:    -1,
		typeName:       ecMemberType(e),
	}, true
}

// identOf builds a stable columnIdent key from a
// ColumnRef. SourceTableIdx is the M0071-0009
// disambiguation primitive; without it, self-joins
// (Q9 lineitem self-join) would collapse into a single
// equivalence class spuriously.
func identOf(c *ColumnRef) columnIdent {
	return columnIdent{
		name:           c.Name,
		sourceTableIdx: c.SourceTableIdx,
		schemaIndex:    c.Index,
		typeName:       c.Type.Name,
	}
}

// orderedPair returns (a, b) sorted by name then by
// sourceTableIdx so the seenPairs map keys are
// canonical regardless of which order the original
// predicate had its operands.
func orderedPair(a, b columnIdent) [2]columnIdent {
	if compareColumnIdent(a, b) <= 0 {
		return [2]columnIdent{a, b}
	}
	return [2]columnIdent{b, a}
}

func compareColumnIdent(a, b columnIdent) int {
	if a.name != b.name {
		if a.name < b.name {
			return -1
		}
		return 1
	}
	if a.sourceTableIdx != b.sourceTableIdx {
		if a.sourceTableIdx < b.sourceTableIdx {
			return -1
		}
		return 1
	}
	if a.schemaIndex != b.schemaIndex {
		if a.schemaIndex < b.schemaIndex {
			return -1
		}
		return 1
	}
	if a.typeName != b.typeName {
		if a.typeName < b.typeName {
			return -1
		}
		return 1
	}
	return 0
}
