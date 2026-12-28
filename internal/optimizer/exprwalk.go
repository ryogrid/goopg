package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// exprwalk.go — the single child-slot primitive every planner expression
// traversal is meant to be built on, plus three deliberately
// distinctly-typed drivers over it.
//
// M0125-0001 (docs/design/0125-0001-exprwalk-driver-and-exhaustiveness-gate.md,
// from docs/design/tpcds-round2-fixes/README.md §13.5 action 4, phase 1.1).
//
// WHY THIS EXISTS
//
// The planner grew ~10 hand-written type switches over Expr (bushy.go's
// visitColumnRefs / visitColumnRefsForTable / visitColumnRefsByName,
// pushdown.go's walkColumnRefsImpl, local_filters.go's
// conjunctIsLocalEligible / localizeExprToLeaf, nl_index_join.go's
// cloneExprShiftIdx, planner.go's exprSide, bushy.go's remapByPosMap).
// Each enumerates its own subset of the 32 concrete Expr types, and an
// UNENUMERATED type is a silent no-op rather than an error. That is the
// RC-1a defect class: for TPC-DS Q76, `WHERE ss_customer_sk IS NULL` kept
// its pre-rewrite index because remapByPosMap had no *IsNullExpr arm, so
// IS NULL was evaluated against a date_dim column that is never NULL and
// the query returned 0 rows instead of 100 (§2 of the round-2 doc).
//
// The fix is not "add the missing arms" — that is what produced the
// current state. It is to have ONE place that knows the child structure
// of an Expr, and a build-time gate that fails when a 33rd type is added
// without teaching it. See exprwalk_exhaustive_test.go: it compares
// plan.go's `exprNode()` receivers against this file's type switches in
// BOTH directions, so both a missing arm and a stale arm are test
// failures.
//
// NO CALL SITE IS CONVERTED IN THIS COMMIT. Converting the seven
// remaining walkers is M0125-0002, and it is a plan-SHAPE change (see
// that task: `extraInScans` admitted unenumerated conjuncts into
// MultiHashJoin.Filters *by accident*, so completing a walker REMOVES
// predicates — both that consumer and the node went at M0127-P6.2, but the
// hazard is general and still governs every consumer of these walkers).
// This file is inert until a caller opts in.

// exprSlotKind classifies a child slot by its COORDINATE SPACE, which is
// the property callers actually branch on. Classify by kind — never by
// len(slots): a scope-opening node such as *ArraySubqueryExpr reports
// ZERO same-scope slots and is still very much not a leaf.
type exprSlotKind uint8

const (
	// slotSameScope is an *Expr child evaluated in the SAME row
	// coordinate space as its parent. Column indices inside it are
	// directly comparable with the parent's, so a positional remap
	// must descend here.
	slotSameScope exprSlotKind = iota

	// slotInnerPlan is a Node child evaluated in a DIFFERENT coordinate
	// space (a correlated subquery's own plan tree). Indices inside it
	// index the inner plan's schema, NOT the parent's — remapping it
	// positionally corrupts the plan. The one thing that DOES connect
	// the spaces is an OuterColumnRef whose Level names the parent
	// scope; translating those is remapOuterRefsInSubplan's job, which
	// is why scopeDescend hands the Node to the caller rather than
	// walking it here.
	//
	// A Semi/Anti join's inner plan is the canonical "must NOT be
	// remapped" case.
	slotInnerPlan

	// slotSubqRow is *MultiAssignSubqElem.Row. It is statically typed
	// *MultiAssignSubqRow, NOT Expr, so a type switch over Expr can
	// never reach it as a child even though *MultiAssignSubqRow does
	// implement Expr. It is also SHARED: every MultiAssignSubqElem of
	// one `SET (a,b) = (SELECT x,y …)` assignment points at the same
	// MultiAssignSubqRow, and the executor caches the subquery result
	// keyed by that pointer (Context.MultiAssignSubqCache). Cloning or
	// replacing it per-element would break both the sharing and the
	// cache key, so the drivers here treat it as an inner scope and
	// never rewrite through it.
	slotSubqRow
)

// exprSlot is a POINTER to a child slot, so the same primitive serves
// read-only walks and in-place rewrites. Exactly one of the three
// pointers is non-nil, selected by kind.
type exprSlot struct {
	kind exprSlotKind
	expr *Expr                // kind == slotSameScope
	plan *Node                // kind == slotInnerPlan
	row  **MultiAssignSubqRow // kind == slotSubqRow
}

// exprChildSlots returns the child slots of e, and whether e's concrete
// type is enumerated here.
//
// ok == false means "this type is not known to the planner's traversal
// layer". Every driver below treats that FAIL-CLOSED (abort / veto)
// rather than fail-open, which is the inverse of the historical
// behaviour: walkColumnRefsImpl's missing `default:` means an
// unenumerated node yields no onOuter() veto, so a conjunct wrapping an
// outer reference reads as single-side and can be pushed below an outer
// join (recorded during M0124-0003's re-verification). Silence must mean
// "refuse", not "safe".
//
// The slots are appended to slots, for which a caller that runs often has a buffer,
// in evaluation order where that is observable.
func exprChildSlots(slots []exprSlot, e Expr) ([]exprSlot, bool) {
	switch x := e.(type) {

	// ---- childless leaves (14) -------------------------------------
	// These carry no Expr, Node or MultiAssignSubqRow field at all, so
	// every traversal terminates here. They are listed explicitly, not
	// swept into `default:`, precisely so the exhaustiveness test can
	// tell "known to have no children" from "never taught".
	case *IntegerConst, *StringConst, *NumericConst, *TypedStringLit,
		*IntervalLit, *NullConst, *BooleanConst,
		*ColumnRef, *OuterColumnRef, *ParamRef, *ExecParamRef,
		*TableOidExpr, *CTIDExpr, *MergeActionExpr:
		return slots, true

	// MergeWholeRowRef is a leaf too, but kept on its own line because
	// it reads as a row-valued node and has been mistaken for a
	// container: the composite it yields is materialised by the
	// executor from ctx, not from child expressions.
	case *ReturningExpr:
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Arg}), true
	case *MergeWholeRowRef:
		for i := range x.Computed {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Computed[i]})
		}
		return slots, true

	// ---- single same-scope operand ---------------------------------
	case *ExtractExpr:
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Source}), true
	case *IsNullExpr:
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand}), true
	case *IsBoolExpr:
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand}), true
	case *CollateExpr:
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand}), true
	case *SortUsing:
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand}), true
	case *CastExpr:
		if x.Elem != nil {
			return append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand}, exprSlot{kind: slotSameScope, expr: &x.Elem}), true
		}
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand}), true
	case *CaseTestExpr:
		return slots, true
	case *UnaryOp:
		return append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand}), true

	// ---- two same-scope operands -----------------------------------
	case *BinaryOp:
		return append(slots,
			exprSlot{kind: slotSameScope, expr: &x.Left},
			exprSlot{kind: slotSameScope, expr: &x.Right}), true
	case *IsDistinctFromExpr:
		return append(slots,
			exprSlot{kind: slotSameScope, expr: &x.Left},
			exprSlot{kind: slotSameScope, expr: &x.Right}), true
	case *LikeEscapePattern:
		return append(slots,
			exprSlot{kind: slotSameScope, expr: &x.Pattern},
			exprSlot{kind: slotSameScope, expr: &x.Escape}), true

	// ---- same-scope lists ------------------------------------------
	case *FuncCall:
		for i := range x.Args {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Args[i]})
		}
		return slots, true
	case *RowExpr:
		for i := range x.Elems {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Elems[i]})
		}
		return slots, true

	// CaseExpr's Whens is []CaseWhen — a STRUCT slice, not []Expr — so
	// the slots must point at the fields inside each element
	// (&x.Whens[i].When). Ranging by value and taking &w.When would
	// address the loop copy and drop every rewrite silently.
	case *CaseExpr:
		if x.Operand != nil { // nil for the searched form
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand})
		}
		for i := range x.Whens {
			slots = append(slots,
				exprSlot{kind: slotSameScope, expr: &x.Whens[i].When},
				exprSlot{kind: slotSameScope, expr: &x.Whens[i].Then})
		}
		if x.Else != nil {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Else})
		}
		return slots, true

	// ---- scope-opening nodes ---------------------------------------
	// Args are the PARAM_EXEC-style argument expressions of D4.1's
	// subplan lowering: they are evaluated against the CURRENT OUTER
	// ROW before Plan runs, so despite belonging to a subquery node
	// they live in the PARENT's coordinate space and are same-scope
	// slots. Missing that is what remapByPosMap's InExpr comment
	// records as "previously skipped".
	case *InExpr:
		if x.Operand != nil {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Operand})
		}
		for i := range x.List {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.List[i]})
		}
		for i := range x.Args {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Args[i]})
		}
		// Either Plan or List is populated, never both.
		if x.Plan != nil {
			slots = append(slots, exprSlot{kind: slotInnerPlan, plan: &x.Plan})
		}
		return slots, true

	case *ExistsExpr:
		for i := range x.Args {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Args[i]})
		}
		if x.Plan != nil {
			slots = append(slots, exprSlot{kind: slotInnerPlan, plan: &x.Plan})
		}
		return slots, true

	case *SubqueryExpr:
		for i := range x.Args {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Args[i]})
		}
		if x.Plan != nil {
			slots = append(slots, exprSlot{kind: slotInnerPlan, plan: &x.Plan})
		}
		return slots, true

	case *ArraySubqueryExpr:
		for i := range x.Args {
			slots = append(slots, exprSlot{kind: slotSameScope, expr: &x.Args[i]})
		}
		if x.Plan != nil {
			slots = append(slots, exprSlot{kind: slotInnerPlan, plan: &x.Plan})
		}
		return slots, true

	// MultiAssignSubqRow has NO same-scope slots at all (no Args — it is
	// never lowered to PARAM_EXEC). It is the reason callers must branch on
	// slot kind rather than on len(slots): it would read as a leaf under a
	// count test.
	case *MultiAssignSubqRow:
		if x.Plan == nil {
			return slots, true
		}
		return append(slots, exprSlot{kind: slotInnerPlan, plan: &x.Plan}), true

	// MultiAssignSubqElem reaches its inner plan only THROUGH Row,
	// which is statically *MultiAssignSubqRow. See slotSubqRow.
	case *MultiAssignSubqElem:
		if x.Row == nil {
			return slots, true
		}
		return append(slots, exprSlot{kind: slotSubqRow, row: &x.Row}), true
	}

	return slots, false
}

// scopePolicy selects what a driver does when it meets a slotInnerPlan
// (or slotSubqRow) child. These four are not hypothetical: each is a
// behaviour some existing walker relies on.
type scopePolicy uint8

const (
	// scopeIgnore steps over inner plans silently. remapByPosMap's
	// InExpr arm does this ("do NOT remap the inner Plan (already
	// remapped)").
	scopeIgnore scopePolicy = iota

	// scopeSignal reports the crossing via OnScope but does not
	// descend. This is the shape a caller wants when the subquery is
	// merely evidence about the enclosing expression.
	scopeSignal

	// scopeVeto reports via OnScope and ABORTS the traversal with a
	// false result. walkColumnRefsImpl's `onOuter()` on
	// SubqueryExpr/ExistsExpr/MultiAssignSubq* is this policy — the
	// conjunct is disqualified from pushdown outright.
	scopeVeto

	// scopeDescend hands the Node to OnScope and expects the CALLER to
	// traverse it. Node traversal is deliberately out of scope for this
	// file: it is a second exhaustiveness problem over the Node type
	// set, and the real call site (remapByPosMap → remapOuterRefsInSubplan)
	// already owns a traversal that knows about scope DEPTH, which a
	// generic walker here could not supply. Recorded in
	// .ralph/deferral_ledger.md as `tpcds-round2 exprwalk-node-side`.
	scopeDescend
)

// exprVisitor is the read-only driver's callback set.
type exprVisitor struct {
	// Visit is called for each Expr node PRE-order. Returning false
	// prunes that node's children without aborting the walk.
	Visit func(Expr) bool
	// OnScope is called for each inner-scope child under scopeSignal,
	// scopeVeto or scopeDescend. May be nil.
	OnScope func(Node)
	// OnUnknown is called when exprChildSlots does not recognise a
	// type. The walk then aborts (fail-closed). May be nil.
	OnUnknown func(Expr)
}

// walkExprRefs traverses e read-only under pol.
//
// It returns false when the walk was ABORTED — either by scopeVeto or by
// an unenumerated type. It does NOT return false merely because Visit
// pruned a subtree. Callers that mean "is this conjunct eligible" should
// read the false result as "not eligible".
//
// Distinct signature from the two rewriters below on purpose: passing a
// rewrite intent here cannot compile, so the historical failure mode of
// conflating a walk with a rewrite (and silently dropping the rewrite)
// is a build error.
func walkExprRefs(e Expr, pol scopePolicy, v exprVisitor) bool {
	if e == nil {
		return true
	}
	if v.Visit != nil && !v.Visit(e) {
		return true // pruned, not aborted
	}
	var buf [4]exprSlot
	slots, ok := exprChildSlots(buf[:0], e)
	if !ok {
		if v.OnUnknown != nil {
			v.OnUnknown(e)
		}
		return false
	}
	for _, s := range slots {
		switch s.kind {
		case slotSameScope:
			if !walkExprRefs(*s.expr, pol, v) {
				return false
			}
		case slotInnerPlan:
			if !scopeVisit(*s.plan, pol, v.OnScope) {
				return false
			}
		case slotSubqRow:
			row := *s.row
			if row == nil {
				continue
			}
			if !scopeVisit(row.Plan, pol, v.OnScope) {
				return false
			}
		}
	}
	return true
}

// visitSublinks calls fn for each plan that hangs off an expression of e's scope, with
// that expression, and reports whether all types in e are enumerated. Many passes ask
// each plan node for its sublinks, and most queries have none.
func visitSublinks(e Expr, fn func(Expr, Node)) bool {
	var buf [4]exprSlot
	slots, ok := exprChildSlots(buf[:0], e)
	for _, s := range slots {
		switch {
		case s.kind == slotInnerPlan && *s.plan != nil:
			fn(e, *s.plan)
		case s.kind == slotSubqRow && *s.row != nil && (*s.row).Plan != nil:
			fn(e, (*s.row).Plan)
		}
	}
	for _, s := range slots {
		if s.kind == slotSameScope && *s.expr != nil && !visitSublinks(*s.expr, fn) {
			ok = false
		}
	}
	return ok
}

// scopeVisit applies pol to one inner-scope child. Returns false only
// under scopeVeto.
func scopeVisit(n Node, pol scopePolicy, onScope func(Node)) bool {
	switch pol {
	case scopeIgnore:
		return true
	case scopeSignal, scopeDescend:
		if onScope != nil {
			onScope(n)
		}
		return true
	case scopeVeto:
		if onScope != nil {
			onScope(n)
		}
		return false
	}
	return true
}

// exprRewriter is the callback set shared by the two rewriting drivers.
type exprRewriter struct {
	// Rewrite maps a node to its replacement and is called BOTTOM-UP:
	// when it runs, the node's children have already been rewritten.
	// Returning the argument unchanged is a no-op. May be nil.
	Rewrite func(Expr) Expr
	// OnScope is called for each inner-scope child under scopeSignal,
	// scopeVeto or scopeDescend. Under scopeDescend this is where a
	// caller runs its own Node traversal (e.g. remapOuterRefsInSubplan).
	OnScope func(Node)
	// OnUnknown is called when exprChildSlots does not recognise a
	// type; the rewrite then aborts. May be nil.
	OnUnknown func(Expr)
}

// cloneExprRefs returns a NEW tree, leaving e untouched.
//
// Returns (nil, false) when the rewrite was aborted (scopeVeto or an
// unenumerated type). Callers must check the bool — cloneExprShiftIdx,
// the existing driver of this shape, is a fail-closed admission test
// whose false result means "this conjunct cannot be shifted".
//
// Two semantic notes for whoever converts a call site:
//
//   - Every node is shallow-cloned, INCLUDING leaves. cloneExprShiftIdx
//     shares literal nodes ("literals are immutable — share"); this does
//     not. Sharing is unsafe in general here because the rewriter may
//     legitimately want to replace a leaf — indeed ColumnRef, the whole
//     point of a positional shift, IS a leaf. The cost is a few extra
//     allocations per conjunct on a plan-time path.
//   - Inner plans are NOT cloned. The clone's Plan field aliases the
//     original's Node, matching every existing driver: no walker in this
//     package deep-copies a subplan.
func cloneExprRefs(e Expr, pol scopePolicy, r exprRewriter) (Expr, bool) {
	if e == nil {
		return nil, true
	}
	c, ok := shallowCloneExpr(e)
	if !ok {
		if r.OnUnknown != nil {
			r.OnUnknown(e)
		}
		return nil, false
	}
	// Slots are taken from the CLONE, so writing through them cannot
	// touch the original. shallowCloneExpr copies every slice for the
	// same reason: a plain struct copy would alias the backing array
	// and a rewrite of x.Args[0] would be visible through the original.
	var buf [4]exprSlot
	slots, ok := exprChildSlots(buf[:0], c)
	if !ok {
		if r.OnUnknown != nil {
			r.OnUnknown(c)
		}
		return nil, false
	}
	for _, s := range slots {
		switch s.kind {
		case slotSameScope:
			nv, ok := cloneExprRefs(*s.expr, pol, r)
			if !ok {
				return nil, false
			}
			*s.expr = nv
		case slotInnerPlan:
			if !scopeVisit(*s.plan, pol, r.OnScope) {
				return nil, false
			}
		case slotSubqRow:
			row := *s.row
			if row == nil {
				continue
			}
			if !scopeVisit(row.Plan, pol, r.OnScope) {
				return nil, false
			}
		}
	}
	if r.Rewrite != nil {
		c = r.Rewrite(c)
	}
	return c, true
}

// ---------------------------------------------------------------------
// Identity driver (M0125-0024)
//
// docs/design/0125-0024-expression-identity-collisions.md
//
// The three drivers above answer "what are this expression's children?".
// exprIdentityKey answers a different question — "are these two
// expressions the SAME expression?" — and it is the question whose
// fail-open form is worst. A traversal that meets an unenumerated type
// and does nothing LOSES information; an identity function that does the
// same INVENTS it, asserting two unrelated expressions are one. Both
// former sites did exactly that: planExprContentKey's `default:` returned
// `fmt.Sprintf("%T", e)` — the type name alone — as an aggregate
// state-sharing key, and exprEqual's fell back to comparing `%T%v`, which
// prints nested pointers as addresses.
//
// See §2 of the design doc for the consumers and for M0097-0032, the
// shipped wrong answer of this exact shape one level up.
// ---------------------------------------------------------------------

// exprIdentityKey returns a content-based identity key for e: two
// expressions are interchangeable for evaluation iff their keys are
// equal. ok == false means "I cannot decide this structurally", never
// "they differ" — every caller must translate that into ITS OWN
// fail-closed direction, and the two current callers translate it in
// OPPOSITE directions (design §3.1), which is why this returns a
// decidability flag rather than a bool.
//
// pol MUST be scopeVeto for an identity question. An inner plan has no
// identity function (Node traversal is deliberately outside this file —
// ledger row `tpcds-round2 exprwalk-node-side`), so scopeIgnore would
// step over it silently and two different subqueries with identical Args
// would key EQUAL. The parameter is kept rather than hardcoded because
// the policy is the caller's correctness argument to make; a driver that
// chose silently on the caller's behalf is the shape this milestone is
// removing.
func exprIdentityKey(e Expr, pol scopePolicy) (string, bool) {
	var b strings.Builder
	if !appendExprIdentityKey(&b, e, pol) {
		return "", false
	}
	return b.String(), true
}

// appendExprIdentityKey writes e's key into b. The parentheses are not
// decoration: without them `f(g(x))` and `f(g,x)` would flatten to the
// same byte sequence, and arity would stop being part of the identity.
func appendExprIdentityKey(b *strings.Builder, e Expr, pol scopePolicy) bool {
	if e == nil {
		b.WriteString("<nil>")
		return true
	}
	self, ok := exprSelfKey(e)
	if !ok {
		return false
	}
	var buf [4]exprSlot
	slots, ok := exprChildSlots(buf[:0], e)
	if !ok {
		return false
	}
	b.WriteByte('(')
	b.WriteString(self)
	for _, s := range slots {
		switch s.kind {
		case slotSameScope:
			b.WriteByte(' ')
			if !appendExprIdentityKey(b, *s.expr, pol) {
				return false
			}
		case slotInnerPlan:
			// Under scopeVeto this aborts, which is the point.
			if !scopeVisit(*s.plan, pol, nil) {
				return false
			}
		case slotSubqRow:
			row := *s.row
			if row == nil {
				continue
			}
			if !scopeVisit(row.Plan, pol, nil) {
				return false
			}
		}
	}
	b.WriteByte(')')
	return true
}

// exprSelfKey returns the identity-bearing fields e carries ITSELF,
// excluding its Expr/Node children (appendExprIdentityKey supplies
// those). ok == false for an unenumerated type, the same fail-closed
// contract as exprChildSlots and shallowCloneExpr; the exhaustiveness
// test asserts all three switches cover exactly the same 32 types.
//
// The key must distinguish everything that changes the VALUE and nothing
// else. Excluded across the board, with the argument for each in design
// §3.2:
//
//   - `pos` — source location. PG's equal() excludes it too
//     (COMPARE_LOCATION_FIELD is a no-op in equalfuncs.c), and seeing
//     through it is the entire purpose of a content key.
//   - cache fields (TypedStringLit.Cached*, IntervalLit.Cached*) —
//     memoised from Value/Unit, which ARE keyed.
//   - resolved type metadata (ColumnRef.Type, ExecParamRef.Type,
//     RowExpr.Types, FuncCall.ReturnType, ExtractExpr.SourceTypeName) —
//     derived by the resolver from what is keyed; including it would add
//     only false negatives when one side came from a path that leaves it
//     empty.
//   - ColumnRef.Name / OuterColumnRef.Name — "for diagnostics" per their
//     own struct comments, and empty on some construction paths.
//   - IsNonCorrelated / ParParam — subplan-lowering bookkeeping on the
//     four plan-bearing types, which are undecidable anyway whenever
//     Plan is set. Their Args children ARE keyed.
//   - SourceTableIdx (ColumnRef, OuterColumnRef) — the sibling
//     divergence M0125-0024 was filed for: planExprContentKey keyed it,
//     exprEqual did not. Resolved in favour of Index alone, because
//     SchemaColumn.SourceTableIdx documents zero as "unknown / derived"
//     (plan.go:27-37) and both callers compare expressions resolved
//     against the SAME coordinate space, where Index already IS the
//     identity. Including it can therefore only split one column into
//     two.
func exprSelfKey(e Expr) (string, bool) {
	switch x := e.(type) {

	// ---- literals: the value, and only the value ------------------
	case *IntegerConst:
		return fmt.Sprintf("int:%d", x.Value), true
	case *StringConst:
		if !x.IsUntyped() {
			// 'ab '::text and an untyped 'ab ' compare differently with bpchar.
			return "str(" + x.Type.Name + "):" + x.Value, true
		}
		return "str:" + x.Value, true
	case *NumericConst:
		// Value is the literal's text form. Two spellings of one
		// number ('1.0' vs '1.00') stay distinct: they are distinct
		// Consts to PG as well until const-folding types them.
		return "num:" + x.Value, true
	case *TypedStringLit:
		return "tstr:" + x.Type + ":" + x.Value, true
	case *IntervalLit:
		if x.PreComputed {
			// Value/Unit/Qualified are unused in this form (see the
			// struct comment), so keying them would compare noise.
			return fmt.Sprintf("ivalpre:%d/%d/%d", x.PreMonths, x.PreDays, x.PreMicros), true
		}
		return fmt.Sprintf("ival:%s/%s/%t/%t/%d", x.Value, x.Unit, x.Qualified, x.HasPrec, x.Prec), true
	case *NullConst:
		return "null", true
	case *BooleanConst:
		return fmt.Sprintf("bool:%t", x.Value), true

	// ---- references ------------------------------------------------
	case *ColumnRef:
		return fmt.Sprintf("col:%d", x.Index), true
	case *OuterColumnRef:
		// Level is part of the identity: the same Index one scope up
		// is a different column.
		return fmt.Sprintf("outer:%d/%d", x.Level, x.Index), true
	case *ParamRef:
		return fmt.Sprintf("param:%d", x.Number), true
	case *ExecParamRef:
		return fmt.Sprintf("execparam:%d", x.ID), true
	case *TableOidExpr:
		return fmt.Sprintf("tableoid:%d/%d/%d", x.TableOID, x.OldNew, x.Level), true
	case *CTIDExpr:
		return "ctid", true
	case *MergeActionExpr:
		return "mergeaction", true
	case *ReturningExpr:
		return fmt.Sprintf("returning:%t", x.IsOld), true
	case *MergeWholeRowRef:
		return fmt.Sprintf("mergerow:%t", x.IsOld), true

	// ---- single-operand operators ----------------------------------
	case *ExtractExpr:
		return "extract:" + x.Field, true
	case *IsNullExpr:
		return fmt.Sprintf("isnull:%t", x.Negated), true
	case *IsBoolExpr:
		return fmt.Sprintf("isbool:%t/%t/%t", x.TestTrue, x.TestFalse, x.Negated), true
	case *CollateExpr:
		return "collate:" + x.CollationName, true
	case *SortUsing:
		return fmt.Sprintf("using:%d", x.Op), true
	case *CastExpr:
		// SourceType selects the executor's rounding mode, so it is
		// semantic, not metadata; it is also implied by the operand,
		// which makes keying it free of false negatives.
		return fmt.Sprintf("cast:%s/%s/%d", x.TargetType, x.SourceType, x.Typmod), true
	case *CaseTestExpr:
		return fmt.Sprintf("casetest:%s/%d/%t", typeNameWithArray(x.Type), x.TypeOID, x.Second), true
	case *UnaryOp:
		return fmt.Sprintf("unary:%d", x.Op), true

	// ---- two-operand operators -------------------------------------
	case *BinaryOp:
		// ResultType is derived from Op and the operand types.
		return fmt.Sprintf("binary:%d", x.Op) + collationKey(x.Collation), true
	case *IsDistinctFromExpr:
		return fmt.Sprintf("isdistinct:%t", x.Negated), true
	case *LikeEscapePattern:
		return "likeescape", true

	// ---- containers -------------------------------------------------
	case *FuncCall:
		// Lower-cased: unquoted identifiers are case-insensitive in
		// PG. planExprContentKey folded already; exprEqual did not,
		// and that was the laxer-vs-stricter half of the divergence.
		//
		// Star must be keyed even though it adds no child: count(*)
		// and a zero-arg count() are different calls.
		if x.Op != nil {
			return fmt.Sprintf("op:%d/%s", x.Op.OID, x.Op.Quantifier) + collationKey(x.Collation), true
		}
		if x.RoutineOID != 0 { // its name is as written, with a schema or without
			return fmt.Sprintf("fn:%t/%d", x.Variadic, x.RoutineOID) + collationKey(x.Collation), true
		}
		return fmt.Sprintf("fn:%s/%t/%t/%d", strings.ToLower(x.Name), x.Star, x.Variadic, x.RoutineOID) + collationKey(x.Collation), true
	case *RowExpr:
		return "row", true
	case *CaseExpr:
		// The child keys are delimited, so arity is already visible —
		// but WHICH slot is which is not: a searched CASE with one
		// WHEN and no ELSE presents the same slot count as a simple
		// CASE with an operand. Key the shape explicitly.
		return fmt.Sprintf("case:%t/%d/%t/%t/%t/%t", x.Operand != nil, len(x.Whens), x.Else != nil, x.PlaceHolder, x.Tests, x.Second), true

	// ---- scope-opening nodes ---------------------------------------
	// All four are undecidable (ok == false from the driver, via
	// scopeVeto) whenever Plan is set. These arms serve the Plan == nil
	// shapes — an IN-list, or a node built before lowering.
	case *InExpr:
		return fmt.Sprintf("in:%t/%t/%d/%t/%d/%t",
			x.Negated, x.NotEqualAny, x.AnyOp, x.AllOp, len(x.List), x.Plan != nil) + collationKey(x.Collation), true
	case *ExistsExpr:
		return fmt.Sprintf("exists:%t", x.Negated), true
	case *SubqueryExpr:
		return "subquery", true
	case *ArraySubqueryExpr:
		return "arraysubquery", true
	case *MultiAssignSubqRow:
		return fmt.Sprintf("masubqrow:%d", x.NCols), true
	case *MultiAssignSubqElem:
		return fmt.Sprintf("masubqelem:%d", x.ColIdx), true
	}

	return "", false
}

// shallowCloneExpr copies one node, duplicating any slice field so the
// copy's child slots are independent of the original's. It does NOT
// recurse: the returned node's Expr children still point at the
// original's children until cloneExprRefs overwrites them.
//
// ok == false for an unenumerated type, same fail-closed contract as
// exprChildSlots. The exhaustiveness test asserts this switch covers
// exactly the same 32 types.
func shallowCloneExpr(e Expr) (Expr, bool) {
	switch x := e.(type) {

	// ---- no slice fields: a plain struct copy suffices -------------
	case *IntegerConst:
		c := *x
		return &c, true
	case *StringConst:
		c := *x
		return &c, true
	case *NumericConst:
		c := *x
		return &c, true
	case *TypedStringLit:
		c := *x
		return &c, true
	case *IntervalLit:
		c := *x
		return &c, true
	case *NullConst:
		c := *x
		return &c, true
	case *BooleanConst:
		c := *x
		return &c, true
	case *ColumnRef:
		c := *x
		return &c, true
	case *OuterColumnRef:
		c := *x
		return &c, true
	case *ParamRef:
		c := *x
		return &c, true
	case *ExecParamRef:
		c := *x
		return &c, true
	case *TableOidExpr:
		c := *x
		return &c, true
	case *CTIDExpr:
		c := *x
		return &c, true
	case *MergeActionExpr:
		c := *x
		return &c, true
	case *ReturningExpr:
		c := *x
		return &c, true
	case *MergeWholeRowRef:
		c := *x
		c.Computed = append([]Expr(nil), x.Computed...)
		return &c, true
	case *ExtractExpr:
		c := *x
		return &c, true
	case *IsNullExpr:
		c := *x
		return &c, true
	case *IsBoolExpr:
		c := *x
		return &c, true
	case *CollateExpr:
		c := *x
		return &c, true
	case *SortUsing:
		c := *x
		return &c, true
	case *CastExpr:
		c := *x
		return &c, true
	case *CaseTestExpr:
		c := *x
		return &c, true
	case *UnaryOp:
		c := *x
		return &c, true
	case *BinaryOp:
		c := *x
		return &c, true
	case *IsDistinctFromExpr:
		c := *x
		return &c, true
	case *LikeEscapePattern:
		c := *x
		return &c, true
	case *ArraySubqueryExpr:
		c := *x
		c.Args = append([]Expr(nil), x.Args...)
		c.ParParam = append([]int(nil), x.ParParam...)
		return &c, true

	// MultiAssignSubqRow is shared by construction (see slotSubqRow).
	// It is cloneable in isolation, but cloneExprRefs never reaches
	// it as a child — only as a root, which is what this arm serves.
	case *MultiAssignSubqRow:
		c := *x
		return &c, true

	// The Row pointer is copied, NOT deep-copied: the sharing and the
	// executor's pointer-keyed cache both depend on it staying the
	// same object.
	case *MultiAssignSubqElem:
		c := *x
		return &c, true

	// ---- slice fields: must be duplicated --------------------------
	case *FuncCall:
		c := *x
		c.Args = append([]Expr(nil), x.Args...)
		return &c, true
	case *RowExpr:
		c := *x
		c.Elems = append([]Expr(nil), x.Elems...)
		c.Types = append([]catalog.Type(nil), x.Types...)
		return &c, true
	case *CaseExpr:
		c := *x
		c.Whens = append([]CaseWhen(nil), x.Whens...)
		return &c, true
	case *InExpr:
		c := *x
		c.List = append([]Expr(nil), x.List...)
		c.Args = append([]Expr(nil), x.Args...)
		c.ParParam = append([]int(nil), x.ParParam...)
		return &c, true
	case *ExistsExpr:
		c := *x
		c.Args = append([]Expr(nil), x.Args...)
		c.ParParam = append([]int(nil), x.ParParam...)
		return &c, true
	case *SubqueryExpr:
		c := *x
		c.Args = append([]Expr(nil), x.Args...)
		c.ParParam = append([]int(nil), x.ParParam...)
		return &c, true
	}

	return nil, false
}

// collationKey tells apart what a body that was inlined does with the collation of its
// call from the same expression outside of it.
func collationKey(name string) string {
	if name == "" {
		return ""
	}
	return "/" + name
}
