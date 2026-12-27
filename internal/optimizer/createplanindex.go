package optimizer

// M0127-P5.5-c — `create_indexscan_plan`: the first real `createPlan` arm, and
// the leaf a searched index path must be rebuilt FROM.
//
// PG oracle: `create_indexscan_plan` (createplan.c:3006) and its callers
// `create_scan_plan` / `create_plan_recurse` (createplan.c:337, :558),
// `fix_indexqual_references` (createplan.c:5121), `is_redundant_with_indexclauses`
// (createplan.c:3075), and `IndexPath` (pathnodes.h:1840-1860). Design:
// leftdeep-joins 03 §3, §10; 04 §1.1.
//
// P5.5-a and P5.5-b landed the carrier — WHICH index, in WHICH direction, with
// WHICH clauses pushed into the probe. This slice is the consumer: the arm that
// turns a `PathIndexScan` back into the `*IndexScan` node goopg's executor runs.
// It is the point at which the search stops being bookkeeping and starts being
// a plan, and it is where the one hole the carrier opened has to close — a path
// that names an index no node can be built from is a plan the DP can CHOOSE and
// the builder cannot HONOUR.
//
// The difficulty is not the index; it is everything else the leaf carries.
//
// PG's `create_indexscan_plan` builds its `IndexScan` from `IndexPath` plus the
// `RelOptInfo` behind it, and that RelOptInfo knows the range-table entry: the
// relation, the alias, the target list, and the `baserestrictinfo` quals that
// become the scan's `qpqual` (minus the ones the probe already enforces —
// `is_redundant_with_indexclauses`). goopg's `RelOptInfo` is a search-only
// object: a relset, a row count, a width, and pathlists. It knows nothing about
// the relation it stands for.
//
// The honest answer at this seam is not to teach `RelOptInfo` the range table
// but to record WHAT THE SEARCH WAS HANDED. `buildInitialRels` already receives
// one leaf `Node` per FROM item — a node the pre-search pipeline built, with the
// access method already chosen, the alias already resolved, the output schema
// already fixed, and this relation's local quals already attached. That node is
// the search boundary's half of 03 §10's coordinate map: it is what a base
// relid MEANS. `RelOptInfo.baseLeaf` carries it, and this arm re-emits from it.
//
// Consequences worth stating, because each is a bug that would otherwise be
// silent:
//
//   - **The schema is the leaf's, not a fresh one.** Every `*ColumnRef` in
//     every clause of the search was resolved against the pipeline's coordinates.
//     Synthesising a target list here would renumber the columns underneath the
//     quals that reference them.
//   - **The alias must survive.** Later passes disambiguate a self-joined
//     relation by alias (`FROM nation n1, nation n2`); dropping it makes `n1.col`
//     bind to whichever relation sits at the matching slot base, which returns a
//     neighbouring table's rows rather than failing (the M0062-0002 finding, and
//     the reason `nl_index_join.go:643` carries the same field).
//   - **The local quals must survive.** goopg's `*IndexScan` has no qual field —
//     PG's `qpqual` has no analogue on the node — so a base relation's
//     restriction clauses live in a `*Filter` ABOVE the scan. Re-emitting the
//     leaf therefore means re-emitting that `Filter` too, which is why
//     `scanLeafFor` returns a rewrapper rather than just the scan.
//
// The producers and this consumer share `scanLeafFor` for the eligibility
// test, which is rule #2 in the form it takes here: a leaf that cannot be
// rebuilt as an index scan must not have an index path COSTED over it either,
// or the DP prices a plan the builder then refuses. One predicate — since
// M0127-P5.5-d also the seq-scan arm's resolver (createplansimple.go) — and
// no drift.
//
// Live since M0127-P5.9 (2026-08-06): `GOOPG_PGSHAPED_DP` defaults ON and
// `planSelect` calls the search, so plans and rows DO move here.
// `createplanindex_test.go` is where the invariants are falsifiable, but it is
// no longer the only place they are exercised.

import (
	"fmt"
	"maps"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// scanLeafRewrap rebuilds the wrappers that sat above a base relation's
// scan node, over a replacement scan. It is the identity for a bare leaf.
// Generic over the replacement (M0127-P5.5-d): the index arm passes an
// `*IndexScan`, the seq-scan arm a `*SeqScan`, and the wrappers are the same
// either way.
type scanLeafRewrap func(Node) Node

// scanIdentity is the leaf scan's copied-forward state. `*SeqScan` and
// `*IndexScan` both yield one (`scanIdentityOf`); nothing else does, and that
// is the eligibility test. It exists as a struct
// rather than as six return values so that adding a field to `*SeqScan` that
// must survive the rewrite is a compile-visible edit here, not an omission
// noticed at run time.
type scanIdentity struct {
	pos      int
	table    *catalog.Table
	alias    string
	rtid     int32
	schema   Schema
	smallDim bool
	// uniqueKeys is the leaf's uniqueness evidence (M0127-P5.6-f), carried
	// for the same reason smallDim is: it is a property of the RELATION, so
	// a leaf rebuilt as a different physical scan must not lose it.
	uniqueKeys            [][]string
	exprKeys              []exprKey
	privilegeCheckRole    uint32
	privilegeCheckRoleSet bool

	// The `*SeqScan`-only fields (M0127-P5.5-d). Populated only when the leaf's
	// base scan IS a `*SeqScan`; zero when it is an `*IndexScan`, which never
	// carried them — the pass that promoted the leaf to an index probe dropped
	// them at substitution time, so a seq scan rebuilt from such a leaf loses
	// nothing NEW (`createSeqScanPlan`). `estRelRows` at zero merely re-enables
	// `EstimateRows`' stats fallback; the three inheritance/lock fields exist
	// only on scans produced by inheritance expansion (planner.go:2551, :2602),
	// and any substitution that had replaced such a scan with an `*IndexScan`
	// dropped them then — the loss, if any, predates this seam.
	estRelRows       int64
	lockParentOID    uint32
	skipIfVanished   bool
	inheritParentOID uint32
}

// scanLeafFor resolves the base scan inside a search leaf and returns the
// rewrapper that reproduces the leaf's structure over a replacement scan.
//
// The recognised shapes are exactly the ones the pre-search pipeline produces
// for a base-table FROM item: a bare `*SeqScan` or `*IndexScan`, optionally
// under a chain of `*Filter` wrappers (`attachRelationLocalFilters` adds one,
// M0077-0001). A leaf of any other shape — a subquery, a VALUES list, a
// function scan, an already-built join subtree — is NOT an error: it is a
// relation with no index path to build, and both callers treat the `false`
// return as "decline", never as a failure.
//
// The `*Filter` wrappers are reproduced as new nodes rather than mutated in
// place: the original leaf may still be referenced by the caller's own
// bookkeeping (`attachRelationLocalFilters` matches leaves by POINTER identity),
// so rewriting its child under it would change a node the search does not own.
// `LeafLocal` rides along because it is what tells the post-rewrite posMap
// passes that the predicate is in leaf-local coordinates (plan.go:1064-1071);
// a Filter that loses the flag has its ColumnRefs renumbered by a pass that
// assumes cumulative coordinates.
func scanLeafFor(leaf Node) (*scanIdentity, scanLeafRewrap, bool) {
	if leaf == nil {
		return nil, nil, false
	}
	// Peel the wrappers, remembering them in order so they can be rebuilt
	// outermost-last.
	var wrappers []*Filter
	n := leaf
	for {
		f, ok := n.(*Filter)
		if !ok {
			break
		}
		wrappers = append(wrappers, f)
		n = f.Child
		if n == nil {
			return nil, nil, false
		}
	}
	id := scanIdentityOf(n)
	if id == nil {
		return nil, nil, false
	}
	rewrap := func(scan Node) Node {
		out := scan
		for i := len(wrappers) - 1; i >= 0; i-- {
			w := wrappers[i]
			out = &Filter{
				pos:       w.pos,
				Child:     out,
				Predicate: w.Predicate,
				LeafLocal: w.LeafLocal,
			}
		}
		return out
	}
	return id, rewrap, true
}

// scanLeafIsBare reports whether `leaf` is a base scan with NOTHING above it —
// no `*Filter` wrappers, so `scanLeafFor`'s rewrapper is the identity.
//
// It exists for the one consumer that cannot carry the wrappers
// (M0127-P5.5-e-ii-b): `NestedLoopIndexJoin.Inner` is typed `*IndexScan`, not
// `Node`, because the join driver calls `Rescan` on it directly. A leaf with
// local quals therefore has nowhere to put them, and hoisting them onto the
// join's residual is the D6.3b blowup (`innerUnwrapCostAccepts`,
// nl_index_join.go:345-380) — a qual the path was costed as applying once per
// inner row, re-evaluated once per probed pair instead.
//
// Like `scanLeafFor` itself this is applied at the PRODUCER
// (`addParameterizedIndexPaths`) as well as at the consumer, so the DP never
// prices a parameterised path the NLI arm would then refuse (rule #2). It is
// phrased as "the rewrapper is the identity" rather than as a second walk of the
// wrapper chain for the same reason: a second walk is a second statement of the
// same fact, and a later edit could contradict it.
func scanLeafIsBare(leaf Node) bool {
	_, rewrap, ok := scanLeafFor(leaf)
	if !ok {
		return false
	}
	probe := &SeqScan{}
	return rewrap(probe) == Node(probe)
}

// absorbableLeafCond peels `n`'s `*Filter` wrappers and returns their
// predicates conjoined, for a caller that will put them on `IndexScan.Cond`
// instead of leaving them in nodes above the scan.
//
// This is what replaced `scanLeafIsBare` as the NLI arm's eligibility rule.
// The bare-leaf rule declined every filtered relation outright, which cost
// goopg the parameterised inner on exactly the TPC-H shapes PG uses one for
// (Q19's `lineitem` behind `l_shipmode`/`l_shipinstruct`, Q3's behind
// `l_shipdate`). `IndexScan.Cond` gives those quals a home inside the node, so
// the question stops being "are there wrappers" and becomes "can this node
// evaluate them".
//
// It can, on ONE condition, and the condition is coordinates rather than
// shape: `Cond` is evaluated against the scan's own row, so every wrapper must
// be `LeafLocal` — the flag that says the predicate's `ColumnRef.Index` values
// are leaf-local and were therefore never renumbered into FROM-cumulative
// space by the posMap passes (plan.go:1272-1279). A non-LeafLocal wrapper's
// indexes address the merged row of some join above; evaluating it against the
// scan's row would read the WRONG COLUMNS and silently return wrong rows, not
// fail. Such a leaf is declined, exactly as before.
//
// ok=false means "decline" for every caller, never "error" — same contract as
// `scanLeafFor`.
func absorbableLeafCond(n Node) (Node, Expr, bool) {
	if n == nil {
		return nil, nil, false
	}
	var conds []Expr
	cur := n
	for {
		f, isF := cur.(*Filter)
		if !isF {
			break
		}
		if f.Child == nil || f.Predicate == nil || !f.LeafLocal {
			return nil, nil, false
		}
		conds = append(conds, f.Predicate)
		cur = f.Child
	}
	if len(conds) == 0 {
		return cur, nil, true
	}
	// Innermost-first, so the conjunction reads in the order the wrappers would
	// have been evaluated bottom-up.
	cond := conds[len(conds)-1]
	for i := len(conds) - 2; i >= 0; i-- {
		cond = &BinaryOp{pos: conds[i].Pos(), Op: parser.OpAnd, Left: cond, Right: conds[i]}
	}
	return cur, cond, true
}

// scanIdentityOf reads the copied-forward state off a base scan node, or nil
// when the node is not one.
func scanIdentityOf(n Node) *scanIdentity {
	switch s := n.(type) {
	case *SeqScan:
		if s.TableSample != nil {
			return nil // a sample is read only by its own scan (set_tablesample_rel_pathlist)
		}
		return &scanIdentity{
			pos:                   s.Pos(),
			table:                 s.Table,
			alias:                 s.Alias,
			rtid:                  s.RTID,
			schema:                s.Output(),
			smallDim:              s.SmallDim,
			uniqueKeys:            s.UniqueKeys,
			exprKeys:              s.exprKeys,
			privilegeCheckRole:    s.PrivilegeCheckRole,
			privilegeCheckRoleSet: s.PrivilegeCheckRoleSet,
			estRelRows:            s.EstRelRows,
			lockParentOID:         s.LockParentOID,
			skipIfVanished:        s.SkipIfVanished,
			inheritParentOID:      s.InheritParentOID,
		}
	case *IndexScan:
		// The pipeline had already chosen an index for this leaf. Replacing it
		// with the index the SEARCH chose is the point of the exercise: the
		// search costed both and the pipeline's choice was made without a
		// parameterisation to exploit.
		return &scanIdentity{
			pos:                   s.Pos(),
			table:                 s.Table,
			alias:                 s.Alias,
			rtid:                  s.RTID,
			schema:                s.Output(),
			smallDim:              s.SmallDim,
			uniqueKeys:            s.UniqueKeys,
			exprKeys:              s.exprKeys,
			privilegeCheckRole:    s.PrivilegeCheckRole,
			privilegeCheckRoleSet: s.PrivilegeCheckRoleSet,
			lockParentOID:         s.LockParentOID,
		}
	case *ForeignScan:
		if s.Rels != nil {
			return nil // a planned join of another problem
		}
		// Admits the leaf to the search and names it there. The scan itself
		// is rebuilt by createForeignScanPlan.
		return &scanIdentity{
			pos:                   s.pos,
			table:                 s.Table,
			alias:                 s.Alias,
			rtid:                  s.RTID,
			schema:                s.schema,
			privilegeCheckRole:    s.PrivilegeCheckRole,
			privilegeCheckRoleSet: s.PrivilegeCheckRoleSet,
			estRelRows:            s.EstRelRows,
			lockParentOID:         s.LockParentOID,
			skipIfVanished:        s.SkipIfVanished,
			inheritParentOID:      s.InheritParentOID,
		}
	default:
		return nil
	}
}

// createIndexScanPlan is `create_indexscan_plan` (createplan.c:3006) at goopg's
// fidelity: the `*IndexScan` node that reproduces the probe the search costed.
//
// Every precondition below is checked rather than assumed, and each check has a
// specific wrong answer behind it:
//
//   - a nil `IndexInfo` is a path that named no index (P5.5-a's whole subject);
//   - a non-forward direction is a scan goopg's `*IndexScan` cannot express —
//     it has no direction field, so a backward path would be built as a forward
//     one and silently return the rows in the wrong order (P5.5-a ledgered the
//     producer half: only `ForwardScanDirection` is ever generated);
//   - a clause list that is neither empty nor exactly one clause per index
//     column is a probe the executor cannot run: `IndexScan.Keys[i]` binds
//     `Index.Columns[i]` positionally and a short prefix is rejected outright
//     (plan.go:665-669);
//   - a clause list whose `indexCol` values are not 0,1,2,… is a list that lost
//     P5.5-b's index-column ORDER, which would bind the right values to the
//     wrong columns;
//   - a parameterised path (`RequiredOuter != 0`) with an EMPTY clause list is
//     the dangerous one: empty means "full index scan" (pathnodes.h:1817), so
//     building it would silently turn a costed point probe into a scan of the
//     whole relation — right answer, ruinous plan — and it would also produce a
//     node whose parameterisation nothing discharges.
//
// These are panics and not errors on purpose, and for the reason the file header
// of createplan.go already gives: reaching one means a PRODUCER built a path it
// had no business building, which is a bug in the phase that added it rather
// than a condition the planner can recover from.
func createIndexScanPlan(p *Path) Node {
	if p.Rel == nil {
		panic("createPlan: PathIndexScan with no RelOptInfo")
	}
	id, rewrap, ok := scanLeafFor(p.Rel.baseLeaf)
	if !ok {
		panic(fmt.Sprintf("createPlan: PathIndexScan over relset %#08x whose leaf is not a rebuildable base scan", uint32(p.Rel.Relids)))
	}
	if p.IndexInfo == nil {
		panic(fmt.Sprintf("createPlan: PathIndexScan over relset %#08x names no index", uint32(p.Rel.Relids)))
	}
	backward := p.IndexScanDir == BackwardScanDirection
	if p.IndexScanDir != ForwardScanDirection && !backward {
		panic(fmt.Sprintf("createPlan: PathIndexScan with %s", p.IndexScanDir))
	}
	// M0148-0001c3a4 (i): a trailing array rides the plain range probe, which
	// walks backward.
	_, trailingSAOP := clausesTrailingSAOP(p.IndexClauses)
	if backward && (p.IndexSkipPrefix > 0 || (!p.IndexOnly && !trailingSAOP && indexClausesHaveSAOP(p.IndexClauses))) {
		// M0148-0001c3a3: the executor walks backward only the plain
		// probe path (indexScanOp's nbtree.ReverseScanCursor, and
		// indexOnlyScanOp's reversed materialisation); the producers
		// emit no skip or plain ScalarArrayOp probe backward (an index-only
		// one is reversed with the rest of its materialised rows).
		panic(fmt.Sprintf("createPlan: backward PathIndexScan on %s with a skip or ScalarArrayOp probe", p.IndexInfo.Name))
	}
	// M0134-0187: an index-only path emits only the columns its index covers,
	// so it builds a different node with a NARROWER schema. It carries either
	// no index clauses (a full index scan) or, since M0145-0029 slice 3, an
	// equality-prefix probe that consumed EVERY local qual of the leaf;
	// `baseRelLayout` re-bases the narrowed output by name and the search
	// boundary pads what was pruned — see DESIGN §15/§21.
	if p.IndexOnly {
		if len(p.IndexOnlyCovered) == 0 {
			panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s covers no columns", p.IndexInfo.Name))
		}
		ioKeys := make([]Expr, 0, len(p.IndexClauses))
		ioDrop := map[Expr]bool{}
		maps.Copy(ioDrop, p.IndexOnlyImplied)
		// M0146-0061: a leading-column range (indexOnlyLeafClauses) lowers
		// onto LowKey/HighKey, as the plain range scan below does; a
		// composite index's bounds carry no `local` and stay the Filter.
		var ioLow, ioHigh Expr
		var ioLowOp, ioHighOp parser.OpCode
		ioRange := hasRangeClause(p.IndexClauses)
		// M0148-0001c3a4 (j): a skip scan's range on a later column — the
		// bounds sit on Columns[ioSkipCol], which IndexOnlyScan.SkipPrefix
		// names (no Keys).
		ioSkipCol := clausesSkipRange(p.IndexClauses)
		var ioNullTest IndexNullTest
		ioNullTestAfter := false
		var ioExtraNullTests []ExtraIndexNullTest
		var ioExtraBounds []ExtraIndexBound
		var ioRowCompare *BinaryOp
		ioRowCompareLow := false
		var ioCondOrder []IndexCondItem
		// M0148-0001c3a4 (h): a leading-column ScalarArrayOp, optionally
		// bounded on the second column — IndexOnlyScan.SAOPKeys.
		var ioSAOP []Expr
		ioSAOPOp := parser.OpUnknown
		var ioColQuals []SAOPColQual
		loopClauses := p.IndexClauses
		var ioTrailing *TrailingSAOP
		if at, ok := clausesTrailingSAOP(p.IndexClauses); ok {
			// M0148-0001c3a4 (i): an array on the second column behind the
			// leading range — the range lowers as usual, the array onto
			// TrailingSAOP.
			c := p.IndexClauses[at]
			if at != len(p.IndexClauses)-1 || c.indexCol != 1 || c.saopOp != parser.OpUnknown || c.local == nil ||
				p.RequiredOuter != 0 || p.IndexSkipPrefix != 0 || !columnCovered(p.IndexOnlyCovered, p.IndexInfo.Columns[1]) {
				panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s: the array behind the leading range must be the last clause, a covered second-column `= ANY`", p.IndexInfo.Name))
			}
			ioDrop[c.local] = true
			ioTrailing = &TrailingSAOP{Elems: append([]Expr(nil), c.saop...), ColQuals: trailingClauseColQuals(c, ioDrop)}
			loopClauses = p.IndexClauses[:at]
		} else if at >= 0 {
			// M0148-0001c3a4 (i): an equality prefix ahead of the array
			// lowers onto Keys (the bitmap SAOP carrier's shape).
			for i, r := range p.IndexClauses[:at] {
				if r.indexCol != i || r.key == nil || r.op == parser.OpLt || r.op == parser.OpLe || r.op == parser.OpGt || r.op == parser.OpGe || len(r.saop) > 0 || r.nullTest != IndexNullTestNone || r.local == nil {
					panic(fmt.Sprintf("createPlan: index-only SAOP PathIndexScan on %s: clause %d is not an equality-prefix clause", p.IndexInfo.Name, i))
				}
				ioKeys = append(ioKeys, r.key)
				ioDrop[r.local] = true
			}
			c0 := p.IndexClauses[at]
			if c0.indexCol != at || c0.local == nil || p.RequiredOuter != 0 || p.IndexSkipPrefix != 0 {
				panic(fmt.Sprintf("createPlan: index-only SAOP PathIndexScan on %s must be one array behind its equality prefix on an unparameterised scan", p.IndexInfo.Name))
			}
			ioSAOP, ioSAOPOp = c0.saop, c0.saopOp
			ioDrop[c0.local] = true
			ioColQuals = lowerSAOPColQuals(c0, ioDrop)
			for i, r := range p.IndexClauses[at+1:] {
				if r.indexCol != at+1 || r.key == nil || len(r.saop) > 0 || r.nullTest != IndexNullTestNone {
					panic(fmt.Sprintf("createPlan: index-only SAOP PathIndexScan on %s: clause %d is not a bound on the column after the array", p.IndexInfo.Name, at+1+i))
				}
				if r.redundantBound {
					continue // implied by the tighter bound; its conjunct stays a Filter
				}
				switch r.op {
				case parser.OpGt, parser.OpGe:
					if ioLow != nil {
						panic(fmt.Sprintf("createPlan: index-only SAOP PathIndexScan on %s carries two lower bounds", p.IndexInfo.Name))
					}
					ioLow, ioLowOp = r.key, r.op
				case parser.OpLt, parser.OpLe:
					if ioHigh != nil {
						panic(fmt.Sprintf("createPlan: index-only SAOP PathIndexScan on %s carries two upper bounds", p.IndexInfo.Name))
					}
					ioHigh, ioHighOp = r.key, r.op
				default:
					panic(fmt.Sprintf("createPlan: index-only SAOP PathIndexScan on %s: clause %d is not a range bound", p.IndexInfo.Name, at+1+i))
				}
				if r.local != nil {
					ioDrop[r.local] = true
				}
			}
			loopClauses = nil
		}
		// M0148-0001c3a10 slice 4: an equality prefix followed by one
		// NullTest on the next column (indexOnlyLeafClauses) — the prefix
		// lowers onto Keys, the NullTest onto Cond (a per-entry check the
		// executor already applies, printed in Index Cond after the keys).
		var ioPrefixNullCond Expr
		if n := len(loopClauses); n >= 2 && ioTrailing == nil && ioSAOP == nil && p.RequiredOuter == 0 && p.IndexSkipPrefix == 0 {
			last := loopClauses[n-1]
			shape := last.nullTest != IndexNullTestNone && last.indexCol == n-1 && last.local != nil
			for i, r := range loopClauses[:n-1] {
				if r.indexCol != i || r.key == nil || r.op != parser.OpUnknown || r.nullTest != IndexNullTestNone || len(r.saop) > 0 {
					shape = false
				}
			}
			if shape {
				for _, r := range loopClauses[:n-1] {
					ioKeys = append(ioKeys, r.key)
					if r.local != nil {
						ioDrop[r.local] = true
					}
				}
				ioPrefixNullCond = last.local
				ioDrop[last.local] = true
				loopClauses = nil
				ioRange = false
			}
		}
		for i, c := range loopClauses {
			if ioRange && c.nullTest != IndexNullTestNone {
				ioCondOrder = append(ioCondOrder, IndexCondNullTest)
				// M0148-0001c3a: the leading column's NullTest index qual.
				if c.indexCol != 0 || p.RequiredOuter != 0 || p.IndexSkipPrefix != 0 {
					panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s carries a misplaced NullTest clause", p.IndexInfo.Name))
				}
				if ioNullTest != IndexNullTestNone {
					// M0148-0001c3a2: a further NullTest on the column.
					ioExtraNullTests = append(ioExtraNullTests, ExtraIndexNullTest{Kind: c.nullTest, AfterBounds: ioLow != nil || ioHigh != nil})
				} else {
					ioNullTest, ioNullTestAfter = c.nullTest, ioLow != nil || ioHigh != nil
				}
				if c.local != nil {
					ioDrop[c.local] = true
				}
				continue
			}
			if ioRange {
				if c.indexCol != ioSkipCol || c.key == nil || p.RequiredOuter != 0 || p.IndexSkipPrefix != 0 {
					panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s: clause %d is not a leading-column bound",
						p.IndexInfo.Name, i))
				}
				if c.redundantBound {
					ioExtraBounds = append(ioExtraBounds, ExtraIndexBound{Op: c.op, Key: c.key})
					ioCondOrder = append(ioCondOrder, IndexCondExtraBound)
					if c.local != nil {
						ioDrop[c.local] = true
					}
					continue
				}
				if c.rowCompare {
					bin, ok := c.local.(*BinaryOp)
					if !ok || ioSkipCol != 0 || ioTrailing != nil {
						panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s carries a malformed row comparison", p.IndexInfo.Name))
					}
					if c.op == parser.OpGe {
						ioLow, ioLowOp, ioRowCompareLow = c.key, c.op, true
					} else {
						ioHigh, ioHighOp = c.key, c.op
					}
					ioRowCompare = bin
					ioCondOrder = append(ioCondOrder, IndexCondRowCompare)
					ioDrop[c.local] = true
					continue
				}
				switch c.op {
				case parser.OpGt, parser.OpGe:
					if ioLow != nil {
						panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s carries two lower bounds", p.IndexInfo.Name))
					}
					ioLow, ioLowOp = c.key, c.op
					ioCondOrder = append(ioCondOrder, IndexCondLow)
				case parser.OpLt, parser.OpLe:
					if ioHigh != nil {
						panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s carries two upper bounds", p.IndexInfo.Name))
					}
					ioHigh, ioHighOp = c.key, c.op
					ioCondOrder = append(ioCondOrder, IndexCondHigh)
				default:
					panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s mixes an equality clause into its bounds", p.IndexInfo.Name))
				}
				if c.local != nil {
					ioDrop[c.local] = true
				}
				continue
			}
			// A parameterised probe (M0146-0005bq) binds outer join clauses,
			// which have no leaf-local conjunct; its keys are re-based onto
			// the outer by the NLI builder. A skip probe (M0146-0005bt) binds
			// Columns[IndexSkipPrefix+i].
			if c.indexCol != p.IndexSkipPrefix+i || c.key == nil || (c.local == nil && p.RequiredOuter == 0) {
				panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s: clause %d is not a local equality-prefix clause",
					p.IndexInfo.Name, i))
			}
			ioKeys = append(ioKeys, c.key)
			if c.local != nil {
				ioDrop[c.local] = true
			}
		}
		if p.IndexSkipPrefix < 0 || (p.IndexSkipPrefix > 0 && p.RequiredOuter == 0) ||
			(!ioRange && ioSAOP == nil && p.IndexSkipPrefix+len(p.IndexClauses) > len(p.IndexInfo.Columns)) {
			panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s skips %d columns then binds %d clauses",
				p.IndexInfo.Name, p.IndexSkipPrefix, len(p.IndexClauses)))
		}
		if !ioRange && ioSAOP == nil && len(p.IndexClauses) > len(p.IndexInfo.Columns) {
			panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s binds %d clauses to a %d-column index",
				p.IndexInfo.Name, len(p.IndexClauses), len(p.IndexInfo.Columns)))
		}
		// Schema entries are COPIED from the leaf's own schema rather than
		// synthesised: `SchemaColumn` carries a `SourceTableIdx` the leaf has
		// already resolved, and `baseRelLayout` re-bases these positions by
		// name against that same leaf schema, so the two agree by
		// construction.
		schema := make(Schema, 0, len(p.IndexOnlyCovered))
		for _, c := range p.IndexOnlyCovered {
			at := -1
			for j := range id.schema {
				if id.schema[j].Name == c.Name {
					at = j
					break
				}
			}
			if at < 0 {
				panic(fmt.Sprintf("createPlan: index-only scan on %s covers column %q, which the leaf schema does not have",
					p.IndexInfo.Name, c.Name))
			}
			schema = append(schema, id.schema[at])
		}
		ios := &IndexOnlyScan{
			pos:                   id.pos,
			Table:                 id.table,
			Alias:                 id.alias,
			RTID:                  id.rtid,
			LockParentOID:         id.lockParentOID,
			Index:                 p.IndexInfo,
			Covered:               append([]catalog.Column(nil), p.IndexOnlyCovered...),
			schema:                schema,
			Backward:              backward,
			PrivilegeCheckRole:    id.privilegeCheckRole,
			PrivilegeCheckRoleSet: id.privilegeCheckRoleSet,
		}
		if ioPrefixNullCond != nil {
			// Cond reads the scan's output row: re-point the NullTest's
			// column at the covered column of the same name.
			cond, ok := CloneExprReplacingColumnRefs(ioPrefixNullCond, func(cr *ColumnRef) Expr {
				for i, sc := range schema {
					if sc.Name == cr.Name {
						return &ColumnRef{pos: cr.pos, Index: i, Name: sc.Name, Type: sc.Type, SourceTableIdx: sc.SourceTableIdx}
					}
				}
				return nil
			})
			if !ok || cond == nil {
				panic(fmt.Sprintf("createPlan: index-only scan on %s: NullTest column not covered", p.IndexInfo.Name))
			}
			ios.Cond = cond
		}
		// Key vs Keys as on the plain scan below; the executor pads a short
		// prefix (operators_indexonly.go lookupKeys).
		switch {
		case ioSAOP != nil:
			ios.SAOPKeys = append([]Expr(nil), ioSAOP...)
			ios.SAOPOp, ios.SAOPColQuals = ioSAOPOp, ioColQuals
			if len(ioKeys) > 0 {
				ios.Keys = ioKeys
			}
			ios.LowKey, ios.LowOp, ios.HighKey, ios.HighOp = ioLow, ioLowOp, ioHigh, ioHighOp
		case ioRange:
			ios.LowKey, ios.LowOp, ios.HighKey, ios.HighOp = ioLow, ioLowOp, ioHigh, ioHighOp
			ios.TrailingSAOP = ioTrailing
			ios.SkipPrefix = ioSkipCol
			ios.LeadingNullTest, ios.NullTestAfterBounds = ioNullTest, ioNullTestAfter
			ios.ExtraNullTests = ioExtraNullTests
			ios.ExtraBounds = ioExtraBounds
			ios.RowCompare, ios.RowCompareLow = ioRowCompare, ioRowCompareLow
			if len(ioCondOrder) > 1 {
				ios.IndexCondOrder = ioCondOrder
			}
		case len(ioKeys) == 0:
		case p.IndexSkipPrefix > 0:
			ios.SkipPrefix = p.IndexSkipPrefix
			ios.Keys = ioKeys
		case len(ioKeys) == 1:
			ios.Key = ioKeys[0]
		default:
			ios.Keys = ioKeys
		}
		// The leaf's local quals the index clauses did not consume stay as the
		// Index Only Scan's Filter (M0146-0019a, PG's qpqual). They are
		// written against the FULL leaf schema, so each ColumnRef is re-based
		// onto the covered column it names; the producer admitted only
		// residuals whose columns are covered and whose sublinks are
		// uncorrelated (indexOnlyResidualAdmissible).
		leafToCovered := make(map[int]int, len(schema))
		for k, col := range schema {
			for j := range id.schema {
				if id.schema[j].Name == col.Name {
					leafToCovered[j] = k
					break
				}
			}
		}
		return rewrapLeafDroppingRemapped(p.Rel.baseLeaf, ios, ioDrop, func(e Expr) Expr {
			out, ok := cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(n Expr) Expr {
				if cr, isCol := n.(*ColumnRef); isCol {
					k, found := leafToCovered[cr.Index]
					if !found {
						panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s keeps a Filter on column %d (%s), which the index does not cover",
							p.IndexInfo.Name, cr.Index, cr.Name))
					}
					cr.Index = k
				}
				return n
			}})
			if !ok {
				panic(fmt.Sprintf("createPlan: index-only PathIndexScan on %s: its Filter holds an expression the walker does not enumerate", p.IndexInfo.Name))
			}
			return out
		})
	}

	// M0145-0029 slice 2: a range path's clauses are bounds on the leading
	// column (`op` != equality), lowered onto LowKey/HighKey with the
	// ORIGINAL strictness in LowOp/HighOp — the fields tryRangeIndexScan
	// fills, which the executor and EXPLAIN already read.
	// M0145-0029 slice 4: a ScalarArrayOp path — one clause on the leading
	// column, lowered onto SAOPKeys (the executor's multi-descent arm).
	// M0148-0001c3a4 (b): the array may follow an equality prefix.
	// M0148-0001c3a4 (i): an array behind a leading range is the range
	// scan's TrailingSAOP.
	if _, ok := clausesTrailingSAOP(p.IndexClauses); ok {
		return createRangeIndexScanPlan(p, id, rewrap)
	}
	for _, ic := range p.IndexClauses {
		if len(ic.saop) > 0 {
			return createSAOPIndexScanPlan(p, id, rewrap)
		}
	}
	if hasRangeClause(p.IndexClauses) {
		return createRangeIndexScanPlan(p, id, rewrap)
	}

	ncols := len(p.IndexInfo.Columns)
	switch {
	case len(p.IndexClauses) == 0:
		// "An empty indexclauses list implies a full index scan"
		// (pathnodes.h:1817) — the unparameterised ordered path
		// (pathindexordered.go). A parameterised one cannot mean that.
		if p.RequiredOuter != 0 {
			panic(fmt.Sprintf("createPlan: parameterised PathIndexScan on %s carries no index clauses", p.IndexInfo.Name))
		}
	case len(p.IndexClauses) > ncols:
		panic(fmt.Sprintf("createPlan: PathIndexScan on %s binds %d clauses to a %d-column index",
			p.IndexInfo.Name, len(p.IndexClauses), ncols))
	case p.IndexSkipPrefix < 0 || p.IndexSkipPrefix+len(p.IndexClauses) > ncols:
		panic(fmt.Sprintf("createPlan: PathIndexScan on %s skips %d columns then binds %d clauses on a %d-column index",
			p.IndexInfo.Name, p.IndexSkipPrefix, len(p.IndexClauses), ncols))
	case p.IndexSkipPrefix > 0 && p.RequiredOuter == 0 && !indexClausesAllLocal(p.IndexClauses):
		// An unparameterised skip probe (M0146-0005dg) binds the relation's
		// own `col = const` restrictions; a clause with no local conjunct
		// would be a join clause with no outer to bind it.
		panic(fmt.Sprintf("createPlan: unparameterised skip PathIndexScan on %s binds a non-local clause", p.IndexInfo.Name))
	}

	is := &IndexScan{
		pos:   id.pos,
		Table: id.table,
		// M0148-0001c3a3: the path's scan direction.
		Backward: p.IndexScanDir == BackwardScanDirection,
		// The alias, the schema and the small-dimension answer are the leaf's,
		// not re-derived — see the file header for what each one's loss costs.
		Alias:         id.alias,
		RTID:          id.rtid,
		LockParentOID: id.lockParentOID,
		Index:         p.IndexInfo,
		schema:        id.schema,
		SmallDim:      id.smallDim,
		UniqueKeys:    id.uniqueKeys,
		exprKeys:      id.exprKeys,
		// Carried although `mhj_input_rewrite`'s equivalent substitution does
		// not: the check role is what a view-owner scan is authorised AS
		// (M0122-0008), and a scan that loses it is checked against the wrong
		// role rather than failing to build.
		PrivilegeCheckRole:    id.privilegeCheckRole,
		PrivilegeCheckRoleSet: id.privilegeCheckRoleSet,
	}

	// `fix_indexqual_references` (createplan.c:5121): the probe's keys, one per
	// index column, in index-column order. P5.5-b already put the list in that
	// order structurally; the assertion here is that the order SURVIVED, since
	// a silently reordered list binds the right expressions to the wrong
	// columns and returns wrong rows rather than failing.
	keys := make([]Expr, 0, len(p.IndexClauses))
	for i, c := range p.IndexClauses {
		// With `IndexSkipPrefix` the bound run starts that many key
		// columns in: slot i binds `Columns[IndexSkipPrefix+i]`, the same
		// positional contract `IndexScan.SkipPrefix` documents
		// (M0146-0005v).
		if c.indexCol != p.IndexSkipPrefix+i {
			panic(fmt.Sprintf("createPlan: index clause %d of %s claims index column %d; the index-column order was lost",
				i, p.IndexInfo.Name, c.indexCol))
		}
		if c.key == nil {
			panic(fmt.Sprintf("createPlan: index clause %d of %s has no probe expression", i, p.IndexInfo.Name))
		}
		keys = append(keys, c.key)
	}
	// `Key` vs `Keys` is the executor's distinction, not a new one: a
	// single-column probe uses `Key` (every pre-existing single-column caller
	// does, nl_index_join.go:656-660) and a composite one uses `Keys`, which
	// encodes each bound column in declared order. An empty list sets neither,
	// which is the executor's range-scan branch with both bounds nil — a scan
	// of the whole index in key order (operators_index.go:415-430), exactly
	// what "full index scan" means.
	//
	// A list SHORTER than the index is a prefix probe and needs no special
	// case on this side: both executor branches pad a short key to cover every
	// key sharing the bound prefix, so the choice between them stays purely
	// about how many expressions there are. Note `Key` has always meant that
	// for a composite index (M0053-0001) — the prefix arm did not introduce
	// the padding, it made the planner willing to ASK for it.
	switch len(keys) {
	case 0:
	case 1:
		is.Key = keys[0]
	default:
		is.Keys = keys
	}
	// A skip probe binds `Columns[SkipPrefix+i]`, not `Columns[i]` — a
	// single bound column there is still `Keys` (and never the col-0
	// `Key`), and `SkipPrefix` names how many leading columns the executor
	// enumerates instead.
	if p.IndexSkipPrefix > 0 {
		is.SkipPrefix = p.IndexSkipPrefix
		is.Key = nil
		is.Keys = keys
	}
	// A restriction path's index quals came out of the leaf's own Filter:
	// reinstate the Filter WITHOUT them (PG's qpqual excludes quals redundant
	// with the index quals, createplan.c:3068-3088).
	drop := map[Expr]bool{}
	for _, c := range p.IndexClauses {
		if c.local != nil {
			drop[c.local] = true
		}
	}
	if len(drop) > 0 {
		return rewrapLeafDropping(p.Rel.baseLeaf, is, drop)
	}
	return rewrap(is)
}

// hasRangeClause reports whether any clause is a range bound — or a
// NullTest, which bounds the same leading column (M0148-0001c3a) and lowers
// through the same range arm.
func hasRangeClause(clauses []indexPathClause) bool {
	for _, c := range clauses {
		if c.op != parser.OpUnknown || c.nullTest != IndexNullTestNone {
			return true
		}
	}
	return false
}

// createRangeIndexScanPlan lowers a leading-column range path
// (restrictionLeadingRange): at most one lower and one upper bound, every
// clause on index column 0, none of them equality — anything else is a
// producer bug, like the equality arm's panics.
func createRangeIndexScanPlan(p *Path, id *scanIdentity, rewrap scanLeafRewrap) Node {
	if p.IndexOnly || p.RequiredOuter != 0 {
		panic(fmt.Sprintf("createPlan: range PathIndexScan on %s must be a plain unparameterised scan", p.IndexInfo.Name))
	}
	is := &IndexScan{
		pos:                   id.pos,
		Table:                 id.table,
		Alias:                 id.alias,
		RTID:                  id.rtid,
		LockParentOID:         id.lockParentOID,
		Index:                 p.IndexInfo,
		Backward:              p.IndexScanDir == BackwardScanDirection,
		schema:                id.schema,
		SmallDim:              id.smallDim,
		UniqueKeys:            id.uniqueKeys,
		exprKeys:              id.exprKeys,
		PrivilegeCheckRole:    id.privilegeCheckRole,
		PrivilegeCheckRoleSet: id.privilegeCheckRoleSet,
	}
	drop := map[Expr]bool{}
	rangeClauses := p.IndexClauses
	if at, ok := clausesTrailingSAOP(p.IndexClauses); ok {
		// M0148-0001c3a4 (i): the array on the second column behind the
		// leading range, checked per entry by the scan.
		c := p.IndexClauses[at]
		if at != len(p.IndexClauses)-1 || c.indexCol != 1 || c.saopOp != parser.OpUnknown || c.local == nil {
			panic(fmt.Sprintf("createPlan: range PathIndexScan on %s: the array behind the leading range must be the last clause, a second-column `= ANY`", p.IndexInfo.Name))
		}
		drop[c.local] = true
		is.TrailingSAOP = &TrailingSAOP{Elems: append([]Expr(nil), c.saop...), ColQuals: trailingClauseColQuals(c, drop)}
		rangeClauses = p.IndexClauses[:at]
	}
	// Slice 2b: equality clauses first (index columns 0..n-1, in order) form
	// RangePrefix; every bound then sits on column n.
	var prefix []Expr
	for _, c := range rangeClauses {
		if c.op != parser.OpUnknown || c.nullTest != IndexNullTestNone {
			break
		}
		if c.indexCol != len(prefix) || c.key == nil || len(c.saop) > 0 {
			panic(fmt.Sprintf("createPlan: range PathIndexScan on %s has a malformed equality prefix", p.IndexInfo.Name))
		}
		prefix = append(prefix, c.key)
		if c.local != nil {
			drop[c.local] = true
		}
	}
	if len(prefix) > 0 {
		is.RangePrefix = prefix
	}
	var condOrder []IndexCondItem
	// M0148-0001c3a4 (j): a skip scan's bounds sit on a later column,
	// which IndexScan.SkipPrefix names (no Keys).
	rangeCol := len(prefix)
	if sc := clausesSkipRange(rangeClauses); sc > 0 && len(prefix) == 0 {
		rangeCol, is.SkipPrefix = sc, sc
	}
	for i, c := range rangeClauses[len(prefix):] {
		if c.nullTest != IndexNullTestNone {
			condOrder = append(condOrder, IndexCondNullTest)
			// M0148-0001c3a: the NullTest index qual on the range column —
			// the leading one, or (slice 3) the column after the equality
			// prefix. It is exact either way, so its conjunct leaves the
			// Filter.
			if c.indexCol != len(prefix) {
				panic(fmt.Sprintf("createPlan: range PathIndexScan on %s carries a misplaced NullTest clause", p.IndexInfo.Name))
			}
			afterBounds := is.LowKey != nil || is.HighKey != nil
			if is.LeadingNullTest != IndexNullTestNone {
				// M0148-0001c3a2: a further NullTest on the column.
				is.ExtraNullTests = append(is.ExtraNullTests, ExtraIndexNullTest{Kind: c.nullTest, AfterBounds: afterBounds})
			} else {
				is.LeadingNullTest = c.nullTest
				is.NullTestAfterBounds = afterBounds
			}
			if c.local != nil {
				drop[c.local] = true
			}
			continue
		}
		if c.indexCol != rangeCol || c.key == nil {
			panic(fmt.Sprintf("createPlan: range clause %d of %s does not bound index column %d", i, p.IndexInfo.Name, rangeCol))
		}
		if c.redundantBound {
			is.ExtraBounds = append(is.ExtraBounds, ExtraIndexBound{Op: c.op, Key: c.key})
			condOrder = append(condOrder, IndexCondExtraBound)
			if c.local != nil {
				drop[c.local] = true
			}
			continue
		}
		if c.rowCompare {
			// M0148-0001c3a12: the comparison's lossy leading bound, the
			// comparison itself checked per entry and printed whole.
			bin, ok := c.local.(*BinaryOp)
			if !ok || rangeCol != 0 || is.TrailingSAOP != nil {
				panic(fmt.Sprintf("createPlan: range PathIndexScan on %s carries a malformed row comparison", p.IndexInfo.Name))
			}
			if c.op == parser.OpGe {
				if is.LowKey != nil {
					panic(fmt.Sprintf("createPlan: range PathIndexScan on %s carries two lower bounds", p.IndexInfo.Name))
				}
				is.LowKey, is.LowOp, is.RowCompareLow = c.key, c.op, true
			} else {
				if is.HighKey != nil {
					panic(fmt.Sprintf("createPlan: range PathIndexScan on %s carries two upper bounds", p.IndexInfo.Name))
				}
				is.HighKey, is.HighOp = c.key, c.op
			}
			is.RowCompare = bin
			condOrder = append(condOrder, IndexCondRowCompare)
			drop[c.local] = true
			continue
		}
		switch c.op {
		case parser.OpGt, parser.OpGe:
			if is.LowKey != nil {
				panic(fmt.Sprintf("createPlan: range PathIndexScan on %s carries two lower bounds", p.IndexInfo.Name))
			}
			is.LowKey, is.LowOp = c.key, c.op
			condOrder = append(condOrder, IndexCondLow)
		case parser.OpLt, parser.OpLe:
			if is.HighKey != nil {
				panic(fmt.Sprintf("createPlan: range PathIndexScan on %s carries two upper bounds", p.IndexInfo.Name))
			}
			is.HighKey, is.HighOp = c.key, c.op
			condOrder = append(condOrder, IndexCondHigh)
		default:
			panic(fmt.Sprintf("createPlan: range PathIndexScan on %s mixes an equality clause into its bounds", p.IndexInfo.Name))
		}
		if c.local != nil {
			drop[c.local] = true
		}
	}
	if len(condOrder) > 1 {
		is.IndexCondOrder = condOrder
	}
	if len(drop) > 0 {
		return rewrapLeafDropping(p.Rel.baseLeaf, is, drop)
	}
	return rewrap(is)
}

// createSAOPIndexScanPlan lowers a leading-column ScalarArrayOp path
// (restrictionLeadingSAOP) onto IndexScan.SAOPKeys — exclusive of every other
// probe shape, as the executor requires.
func createSAOPIndexScanPlan(p *Path, id *scanIdentity, rewrap scanLeafRewrap) Node {
	// M0148-0001c3a4 (b): an equality prefix may come first; the array then
	// binds Columns[len(prefix)] and the bounds the column after it.
	np := 0
	for np < len(p.IndexClauses) && len(p.IndexClauses[np].saop) == 0 {
		np++
	}
	if np >= len(p.IndexClauses) {
		panic(fmt.Sprintf("createPlan: SAOP PathIndexScan on %s carries no ScalarArrayOp clause", p.IndexInfo.Name))
	}
	c := p.IndexClauses[np]
	if p.IndexOnly || p.RequiredOuter != 0 || c.indexCol != np || c.key != nil || c.op != parser.OpUnknown {
		panic(fmt.Sprintf("createPlan: SAOP PathIndexScan on %s must be an equality prefix and one ScalarArrayOp clause on a plain unparameterised scan", p.IndexInfo.Name))
	}
	drop := map[Expr]bool{}
	var prefix []Expr
	for i, e := range p.IndexClauses[:np] {
		if e.indexCol != i || e.key == nil || e.op != parser.OpUnknown || e.nullTest != IndexNullTestNone || e.local == nil {
			panic(fmt.Sprintf("createPlan: SAOP PathIndexScan on %s: prefix clause %d is not a local equality on column %d", p.IndexInfo.Name, i, i))
		}
		prefix = append(prefix, e.key)
		drop[e.local] = true
	}
	if c.local != nil {
		drop[c.local] = true
	}
	colQuals := lowerSAOPColQuals(c, drop)
	var low, high Expr
	var lowOp, highOp parser.OpCode
	for i, r := range p.IndexClauses[np+1:] {
		// Bounds on the column after the array (restrictionRangeBehindPrefix):
		// exact index quals since M0148-0001c3a4 (c), so a bound's own
		// conjunct leaves the Filter.
		if r.local != nil {
			drop[r.local] = true
		}
		if r.indexCol != np+1 || r.key == nil || len(r.saop) > 0 {
			panic(fmt.Sprintf("createPlan: SAOP PathIndexScan on %s: clause %d is not a bound on the column after the array", p.IndexInfo.Name, np+1+i))
		}
		if r.redundantBound {
			continue // implied by the tighter bound; its conjunct stays a Filter
		}
		switch r.op {
		case parser.OpGt, parser.OpGe:
			if low != nil {
				panic(fmt.Sprintf("createPlan: SAOP PathIndexScan on %s carries two lower bounds", p.IndexInfo.Name))
			}
			low, lowOp = r.key, r.op
		case parser.OpLt, parser.OpLe:
			if high != nil {
				panic(fmt.Sprintf("createPlan: SAOP PathIndexScan on %s carries two upper bounds", p.IndexInfo.Name))
			}
			high, highOp = r.key, r.op
		default:
			panic(fmt.Sprintf("createPlan: SAOP PathIndexScan on %s: clause %d is not a range bound", p.IndexInfo.Name, np+1+i))
		}
	}
	is := &IndexScan{
		pos:                   id.pos,
		Table:                 id.table,
		Alias:                 id.alias,
		RTID:                  id.rtid,
		LockParentOID:         id.lockParentOID,
		Index:                 p.IndexInfo,
		SAOPKeys:              append([]Expr(nil), c.saop...),
		SAOPOp:                c.saopOp,
		SAOPColQuals:          colQuals,
		RangePrefix:           prefix,
		LowKey:                low,
		LowOp:                 lowOp,
		HighKey:               high,
		HighOp:                highOp,
		schema:                id.schema,
		SmallDim:              id.smallDim,
		UniqueKeys:            id.uniqueKeys,
		exprKeys:              id.exprKeys,
		PrivilegeCheckRole:    id.privilegeCheckRole,
		PrivilegeCheckRoleSet: id.privilegeCheckRoleSet,
	}
	if len(drop) > 0 {
		return rewrapLeafDropping(p.Rel.baseLeaf, is, drop)
	}
	return rewrap(is)
}

// rewrapLeafDropping rebuilds `leaf`'s Filter chain over `scan`, as
// scanLeafFor's rewrapper does, but with the conjuncts in `drop` removed; a
// wrapper left with no conjunct is omitted. Conjuncts are matched by pointer
// identity against flattenExprAnd of each wrapper's predicate — the same
// decomposition extractFilterConjuncts gave the producer.
func rewrapLeafDropping(leaf Node, scan Node, drop map[Expr]bool) Node {
	return rewrapLeafDroppingRemapped(leaf, scan, drop, nil)
}

// rewrapLeafDroppingRemapped is rewrapLeafDropping with each kept conjunct
// passed through remap (nil = unchanged): an index-only scan's residual
// Filter re-based onto the covered columns (M0146-0019a).
func rewrapLeafDroppingRemapped(leaf Node, scan Node, drop map[Expr]bool, remap func(Expr) Expr) Node {
	for e := range maps.Clone(drop) {
		if t := testedByIndex(e); t != nil {
			drop[t] = true
		}
	}
	var wrappers []*Filter
	for n := leaf; ; {
		f, ok := n.(*Filter)
		if !ok {
			break
		}
		wrappers = append(wrappers, f)
		n = f.Child
	}
	out := scan
	for i := len(wrappers) - 1; i >= 0; i-- {
		w := wrappers[i]
		var keep []Expr
		for _, c := range flattenExprAnd(w.Predicate) {
			if !drop[c] {
				if remap != nil {
					c = remap(c)
				}
				keep = append(keep, c)
			}
		}
		if len(keep) == 0 {
			continue
		}
		pred := keep[0]
		for _, c := range keep[1:] {
			pred = &BinaryOp{pos: pred.Pos(), Op: parser.OpAnd, Left: pred, Right: c}
		}
		out = &Filter{pos: w.pos, Child: out, Predicate: pred, LeafLocal: w.LeafLocal}
	}
	return out
}

// indexClausesAllLocal reports whether every clause came from the
// relation's own restrictions (a local conjunct the lowering drops from the
// reinstated Filter).
func indexClausesAllLocal(clauses []indexPathClause) bool {
	for _, c := range clauses {
		if c.local == nil {
			return false
		}
	}
	return true
}

// indexClausesSAOPAt is the position of the ScalarArrayOp clause among
// clauses, or -1 when there is none.
func indexClausesSAOPAt(clauses []indexPathClause) int {
	for i, c := range clauses {
		if len(c.saop) > 0 {
			return i
		}
	}
	return -1
}

// indexClausesHaveSAOP reports whether any index clause is a ScalarArrayOp
// (an array may follow an equality prefix, M0148-0001c3a4 (b)).
func indexClausesHaveSAOP(clauses []indexPathClause) bool {
	for _, c := range clauses {
		if len(c.saop) > 0 {
			return true
		}
	}
	return false
}

// lowerSAOPColQuals is a ScalarArrayOp clause's column quals as plan
// SAOPColQuals (M0148-0001c3a4 (i)); each one's conjunct joins drop, since
// the probe applies it.
func lowerSAOPColQuals(c indexPathClause, drop map[Expr]bool) []SAOPColQual {
	if len(c.saopColQuals) == 0 {
		return nil
	}
	out := make([]SAOPColQual, 0, len(c.saopColQuals))
	for _, q := range c.saopColQuals {
		out = append(out, SAOPColQual{Op: q.op, Key: q.key, Array: q.array, BeforeArray: q.before, ArrayText: q.arrayText})
		if q.local != nil {
			drop[q.local] = true
		}
	}
	return out
}
