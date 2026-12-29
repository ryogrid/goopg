package executor

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// explainNames is EXPLAIN's range-table name table: the mapping from a
// scan node's statement-unique range-table identity (the planner-stamped
// RTID, PostgreSQL's varno analogue, A-01(ii)) to the name EXPLAIN prints
// in front of that node's columns.
//
// It exists because goopg's plan expressions are *resolved* references — a
// ColumnRef carries only the column's name and its slot index, so two
// distinct columns of a self-join render identically. Before M0125-0039,
// EXPLAIN printed TPC-DS Q30's correlated filter as
// `Filter: (ctr_state = ctr_state)`, which reads as an unsatisfiable
// self-comparison; PostgreSQL prints `(ctr1.ctr_state = ctr_state)`.
// Nothing in the old output distinguished the two readings, which is exactly
// the distinction a triage loop needs.
//
// Upstream analogue: ruleutils.c's deparse_namespace / set_rtable_names.
// PostgreSQL names each RTE by its FROM-clause alias, falling back to the
// relation name, and disambiguates a repeated name with a `_N` suffix while
// leaving the first occurrence bare (`date_dim`, `date_dim_1`, …).
//
// Divergence from upstream worth knowing: PostgreSQL numbers those suffixes
// over the *query's* range table, which includes entries goopg's plan tree
// never materialises as a node (pulled-up subqueries, eliminated joins), so
// goopg's suffix for the N-th duplicate can differ from PG's for the same
// query. The qualification itself — which relation a column came from — is
// what this table is for and is unaffected.
type explainNames struct {
	// planID has the numbers of the plans of sublinks, if they are known.
	planID map[optimizer.Node]int

	// bySource maps statement-unique RTID → printed name. Entry 0 is never
	// populated: RTID 0 means "no identity assigned" (scan kinds whose
	// stamping lands in a later cut, nodes built outside a threaded
	// planning path), and those stay unqualified, exactly as they render
	// today.
	bySource map[int32]string
	// taken is the per-base high-water mark behind printed-name
	// disambiguation (PostgreSQL's RTENameHashEntry.counter): taken[base]
	// is the largest _N suffix handed out for base, and every generated
	// name is itself entered, so a literal alias `x_1` pushes the second
	// `x` to `x_2`. See claimName.
	taken map[string]int
	// seen guards against registering the same RTID twice — a subplan
	// body is collected when its `SubPlan N` subtree is about to render,
	// CTE bodies are *shared* pointers across references (CTEScan.Child
	// aliases one planned body), and NestedLoopIndexJoin.InnerMemo.Child
	// aliases Inner — the same node is reachable twice and must register
	// once.
	seen map[int32]bool
	// cols is the column set the relation registered for an RTID
	// actually exposes, and it is a correctness guard, not a nicety.
	// A ColumnRef naming a derived column can still resolve to an
	// unrelated relation through the bySrc translation below, and
	// EXPLAIN would print a confident, wrong qualifier — strictly worse
	// than the bare name it replaced. Requiring the column name to exist
	// in the claimed relation turns that case back into today's
	// unqualified rendering. (Recorded limit, review F8: on a mixed node
	// whose outputs carry several identities, cols covers every output
	// name, so a later column(src=X, derivedName) lookup can still wrongly
	// qualify. Low-probability; the guard narrows it, it does not close
	// it.)
	cols map[int32]map[string]bool
	// aliases are the names that the query gave columns of a relation; plans
	// have the relation's own.
	aliases map[int32]map[string]string
	// gone are the aliases, by SourceTableIdx, of relations that a Result
	// without a FROM item replaced: they have no node and no name.
	gone map[int16]map[string]string
	// bySrc translates a column reference's per-level SourceTableIdx
	// (the storage type every SchemaColumn and ColumnRef carries,
	// M0071-0009) to the RTID registered for it. The planner's
	// SourceTableIdx counter restarts at 1 for every query level while
	// RTIDs are statement-unique, so one src value can name several
	// relations across levels; the first registration in WALK order wins
	// — root tree before sublink bodies, consumer before CTE body —
	// which is the outer scope, the name a correlated OuterColumnRef,
	// the case this table exists for, needs. (Walk order, not RTID
	// order, deliberately: CTE bodies are allocated before their
	// consumers, so an allocation-order tie-break would resolve an outer
	// reference to the body's inner scan.)
	bySrc map[int16]int32
	// nodeLabels maps each plan node to its EXPLAIN-node-label name,
	// disambiguated per RTID in allocation order so two distinct nodes
	// over the same relation (e.g. a SEMI-join outer and inner side
	// sharing one SourceTableIdx) still get distinguishable labels.
	// Keyed by nodePtr(n). Populated by collect; absent means no
	// disambiguation was needed (bare first occurrence).
	// M0128-P5.1: this is the select_rtable_names_for_explain equivalent
	// for node labels — the existing bySource/taken/seen serve column
	// qualification, which has different collision rules.
	nodeLabels map[string]string
	// labelSeen is the node-label pass's visited set, kept across collect
	// calls: the root pass already labels sublink bodies (they hang off
	// NodeSubplans), and the per-subplan collect operators_explain runs
	// before rendering an `InitPlan N` body must not relabel them from a
	// fresh claim table — two InitPlans over one appendrel printed their
	// members `_1`…`_4` twice where PG continues `_6`…`_9` (M0148-0001c).
	labelSeen map[string]bool
	// parent maps each plan node (nodePtr) to the node it was first
	// reached from in collect's walk, and scopes caches each node's
	// subtree SourceTableIdx → RTID map. Together they let columnIn
	// resolve a column against the rendered node's own level before the
	// statement-wide bySrc.
	parent map[string]optimizer.Node
	scopes map[string]map[int16]int32
	// scopeLists is scopes with every RTID per SourceTableIdx, in walk
	// order. An unpulled subquery whose Subquery Scan is elided leaves no
	// level boundary in the tree, so its relations share SourceTableIdx
	// values with the parent level's (M0146-0042).
	scopeLists map[string]map[int16][]int32
	// nodes maps each registered RTID to its scan node, so a column whose
	// scope resolves to a transparent inlined CTE can be chased into the
	// CTE body (transparentCTEFor). M0146-0021.
	nodes map[int32]optimizer.Node
	// rtableSize is PG's es->rtable_size for the explained statement when
	// the planner reported it (optimizer.Explain.RtableSize), else 0.
	rtableSize int
	// verbose is es->verbose: EXPLAIN (VERBOSE) qualifies every qual and
	// key column (qualify / qualifyScan).
	verbose bool
}

// nodePtr returns a unique string id for a plan node.
func nodePtr(n optimizer.Node) string { return fmt.Sprintf("%p", n) }

// newExplainNames builds the name table for the plan rooted at n, with the
// statement's range-table size unknown.
func newExplainNames(n optimizer.Node) *explainNames {
	return newExplainNamesSized(n, 0, false)
}

// newExplainNamesSized is newExplainNames given the statement's range-table
// size from the planner (optimizer.Explain.RtableSize), 0 when unknown.
func newExplainNamesSized(n optimizer.Node, rtableSize int, verbose bool) *explainNames {
	return newExplainNamesOf(n, rtableSize, verbose, nil)
}

// newExplainNamesOf also has the numbers of the sublinks' plans.
func newExplainNamesOf(n optimizer.Node, rtableSize int, verbose bool, planID map[optimizer.Node]int) *explainNames {
	nm := &explainNames{
		rtableSize: rtableSize,
		verbose:    verbose,
		bySource:   map[int32]string{},
		taken:      map[string]int{},
		seen:       map[int32]bool{},
		cols:       map[int32]map[string]bool{},
		bySrc:      map[int16]int32{},
		nodeLabels: map[string]string{},
		parent:     map[string]optimizer.Node{},
		scopes:     map[string]map[int16]int32{},
		planID:     planID,
	}
	nm.collect(n)
	return nm
}

// qualify reports whether column references should be printed with their
// relation name. Mirrors upstream's `useprefix = es->rtable_size > 1`
// (explain.c show_upper_qual / show_sort_group_keys): a single-relation
// query keeps the bare column names PostgreSQL prints for it, so the common
// case of EXPLAIN output is byte-identical to before this table existed.
//
// The plan-visible relation count undercounts PG's range table whenever an
// RTE left no node: a FROM subquery or view pulled up into its parent, a
// Subquery Scan stripped as trivial, a removed join's relation. PG still
// counts those (`SELECT … FROM (SELECT * FROM btg ORDER BY …) q1 GROUP BY …`
// prints `Group Key: btg.x`), so the planner's statement-wide count wins
// when it is known.
//
// VERBOSE forces it too: show_upper_qual, show_sort_group_keys,
// show_grouping_sets, show_window_def/keys and show_memoize_info all use
// `useprefix = es->rtable_size > 1 || es->verbose` (M0148-0001e). The
// per-node Output: list is the exception (show_plan_tlist, rtable_size
// only) and does not come through here.
func (nm *explainNames) qualify() bool {
	return nm != nil && (len(nm.bySource) > 1 || nm.rtableSize > 1 || nm.verbose)
}

// qualifyTlist is show_plan_tlist's rule for the VERBOSE Output: list:
// `useprefix = es->rtable_size > 1` — the statement's relation count alone,
// VERBOSE does not force it (M0148-0001f).
func (nm *explainNames) qualifyTlist() bool {
	return nm != nil && (len(nm.bySource) > 1 || nm.rtableSize > 1)
}

// qualifyScan is show_scan_qual's rule for a scan node's own quals
// (`Filter:`, `Index Cond:`, `Recheck Cond:`): `useprefix =
// IsA(plan, SubqueryScan) || es->verbose` — bare unless VERBOSE, however many
// relations the statement holds.
func (nm *explainNames) qualifyScan() bool {
	return nm != nil && nm.verbose
}

// name returns the printed relation name for a binding, or "" when the
// binding has no name (SourceTableIdx with no RTID registered, or a node
// kind that carries no relation).
func (nm *explainNames) name(src int16) string {
	if nm == nil {
		return ""
	}
	return nm.bySource[nm.bySrc[src]]
}

// column renders one column reference. prefix is upstream's
// context->varprefix, resolved by the caller: false renders the bare column
// name, true renders `<relation>.<column>` whenever the binding is known.
// A binding with no name (SourceTableIdx with no RTID registered, or a node
// kind that carries no relation) always renders bare — there is nothing
// truthful to print.
func (nm *explainNames) column(src int16, colName string, prefix bool) string {
	if nm == nil {
		return explainIdent(colName)
	}
	rtid, ok := nm.bySrc[src]
	if !ok || !nm.cols[rtid][colName] {
		if a := nm.gone[src][colName]; a != "" {
			return explainIdent(a)
		}
	}
	if !prefix {
		return explainIdent(nm.shown(rtid, colName))
	}
	rel := nm.bySource[rtid]
	if !ok || rel == "" || !nm.cols[rtid][colName] {
		return explainIdent(colName)
	}
	return explainIdent(rel) + "." + explainIdent(nm.shown(rtid, colName))
}

// shown is the name to print for a column of the relation rtid.
func (nm *explainNames) shown(rtid int32, colName string) string {
	if a := nm.aliases[rtid][colName]; a != "" {
		return a
	}
	return colName
}

// indexColumnShown is the name to print for a key column of the index that the
// current node scans, its columns with the prefix of indexCondColumnPrefix.
func indexColumnShown(reg *subPlanReg, idx *catalog.Index, i int, prefix string) string {
	name := idx.Columns[i]
	if _, e, ok := pgIndexExprKey(reg.inMemory(), idx, i); ok {
		// A function of it that the query inlines is inlined here too.
		if own := optimizer.InlinedIndexExpr(reg.stored, idx, i); own != nil {
			e = own
		}
		// Its columns are those of the scan, which a Bitmap Index Scan has above it.
		key, ok := optimizer.CloneExprReplacingColumnRefs(e, func(cr *optimizer.ColumnRef) optimizer.Expr {
			return &optimizer.ColumnRef{Index: cr.Index, Name: cr.Name, Type: cr.Type}
		})
		if ok {
			if nm := reg.names(); nm != nil {
				for n := reg.currentNode(); n != nil; n = nm.parent[nodePtr(n)] {
					if _, ok := explainNodeRTID(n); ok {
						defer reg.enter(n)()
						break
					}
				}
			}
			onlyIndex := false
			if n := reg.currentNode(); n != nil {
				_, onlyIndex = n.(*optimizer.IndexOnlyScan)
			}
			shown := formatExprQual(key, reg, prefix != "")
			if onlyIndex { // a column of the index: get_special_variable
				return "(" + shown + ")"
			}
			return shown
		}
	}
	if nm := reg.names(); nm != nil && nm.aliases != nil {
		for n := reg.currentNode(); n != nil; n = nm.parent[nodePtr(n)] {
			if rtid, ok := explainNodeRTID(n); ok {
				name = nm.shown(rtid, name)
				break
			}
		}
	}
	return prefix + explainIdent(name)
}

// explainIdent is quote_identifier. A name that is the text of an expression,
// as goopg gives to some computed columns, is left alone.
func explainIdent(name string) string {
	if name == "" || strings.ContainsAny(name, "(?*") && !strings.HasPrefix(name, "*SELECT* ") {
		return name
	}
	return pgQuoteIdent(name)
}

// columnIn is column resolved against the node being rendered, the way
// PG's ruleutils deparses a Var through the plan node's own namespace
// (set_deparse_plan: the node's outer and inner children). The planner's
// SourceTableIdx restarts at 1 in every query level, so the statement-wide
// bySrc can hand a CTE body's column the consumer query's relation: TPC-DS
// Q14's cross_items printed `store_sales.ss_sold_date_sk =
// date_dim.d_date_sk` (the outer query's date_dim) where PG prints
// `d1.d_date_sk` (M0146-0005t).
//
// The lookup tries the scans under `at`, then under each ancestor in turn
// (a parameterised inner scan names its outer side from the join above
// it), and stops at a CTE body's root. It falls back to column when no
// scope names the column.
func (nm *explainNames) columnIn(at optimizer.Node, src int16, colName string, prefix bool) string {
	if nm == nil || !prefix && nm.aliases == nil && nm.gone == nil {
		return explainIdent(colName)
	}
	if src == 0 && !prefix {
		// a qual of an inheritance child, moved below the reordering of its
		// columns, has no source
		if rtid, ok := explainNodeRTID(at); ok {
			return explainIdent(nm.shown(rtid, colName))
		}
	}
	if rtid, ok := nm.scopeRelation(at, src, colName); ok && prefix {
		return explainIdent(nm.bySource[rtid]) + "." + explainIdent(nm.shown(rtid, colName))
	} else if ok {
		return explainIdent(nm.shown(rtid, colName))
	}
	return nm.column(src, colName, prefix)
}

// columnInScope is columnIn without the statement-wide fallback: "" when no
// scope from `at` up to its level's root names the column. The fallback's
// bySrc is first-registration-wins across levels, so a CTE body's column can
// meet the consumer's alias there (TPC-DS Q75's `curr_yr.d_year`); a caller
// with a positional resolution tries that first (M0146-0042).
func (nm *explainNames) columnInScope(at optimizer.Node, src int16, colName string) string {
	if rtid, ok := nm.scopeRelation(at, src, colName); ok {
		return explainIdent(nm.bySource[rtid]) + "." + explainIdent(nm.shown(rtid, colName))
	}
	return ""
}

// scopeRelation is the relation whose column columnInScope prints.
func (nm *explainNames) scopeRelation(at optimizer.Node, src int16, colName string) (int32, bool) {
	if nm == nil {
		return 0, false
	}
	if src == 0 {
		// see columnIn
		switch at.(type) {
		case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan, *optimizer.BitmapHeapScan, *optimizer.ForeignScan:
			if rtid, _ := explainNodeRTID(at); nm.bySource[rtid] != "" && nm.cols[rtid][colName] {
				return rtid, true
			}
		}
	}
	for n := at; n != nil; n = nm.parent[nodePtr(n)] {
		if rtid, ok := nm.scopeSources(n)[src]; ok {
			if rel := nm.bySource[rtid]; rel != "" && (nm.cols[rtid][colName] || colName == "tableoid") {
				return rtid, true
			}
		}
		// M0146-0042: then every other relation the scope binds to src. An
		// unpulled subquery's relations (its Subquery Scan elided, as PG's
		// trivial_subqueryscan removes it) reuse the parent level's
		// SourceTableIdx values, so TPC-DS Q79's `customer.c_customer_sk`
		// met the subquery's date_dim first and printed bare. The first
		// relation that has the column is the one the reference names.
		for _, rtid := range nm.scopeLists[nodePtr(n)][src] {
			if rel := nm.bySource[rtid]; rel != "" && nm.cols[rtid][colName] {
				return rtid, true
			}
		}
		if p := nm.parent[nodePtr(n)]; p != nil && explainLevelBoundary(p) {
			break
		}
	}
	return 0, false
}

// transparentCTEFor returns the inlined CTE reference a column at `at` with
// source index `src` resolves to, when that reference prints transparently —
// PG removed the subquery scan (no qual on it, trivial_subqueryscan) — so
// the column must print as its source inside the body. It returns nil when
// the column resolves to anything else or to a reference kept as a
// `Subquery Scan` (a Filter above it). M0146-0021.
func (nm *explainNames) transparentCTEFor(at optimizer.Node, src int16) *optimizer.CTEScan {
	if nm == nil || src == 0 {
		return nil
	}
	for n := at; n != nil; n = nm.parent[nodePtr(n)] {
		rtid, ok := nm.scopeSources(n)[src]
		if !ok {
			if p := nm.parent[nodePtr(n)]; p != nil && explainLevelBoundary(p) {
				return nil
			}
			continue
		}
		cs, isCTE := nm.nodes[rtid].(*optimizer.CTEScan)
		if !isCTE || !cs.Inlined() {
			return nil
		}
		if f, isFilter := nm.parent[nodePtr(cs)].(*optimizer.Filter); isFilter {
			if b, isTrue := f.Predicate.(*optimizer.BooleanConst); !isTrue || !b.Value {
				return nil
			}
		}
		return cs
	}
	return nil
}

// scopeSources maps SourceTableIdx → RTID for the scans in n's subtree,
// first in walk order, without descending below a query-level boundary
// (explainLevelBoundary) other than n itself.
func (nm *explainNames) scopeSources(n optimizer.Node) map[int16]int32 {
	key := nodePtr(n)
	if m, ok := nm.scopes[key]; ok {
		return m
	}
	if nm.scopes == nil {
		nm.scopes = map[string]map[int16]int32{}
	}
	if nm.scopeLists == nil {
		nm.scopeLists = map[string]map[int16][]int32{}
	}
	m := map[int16]int32{}
	all := map[int16][]int32{}
	// belowSetOp keeps an appendrel's children out of the candidate lists:
	// an Append-level column names the parent there, never one child.
	var walk func(x optimizer.Node, top, belowSetOp bool)
	walk = func(x optimizer.Node, top, belowSetOp bool) {
		if x == nil {
			return
		}
		if so, isSO := x.(*optimizer.SetOp); isSO && so.SubpartitionMerge {
			// See collect: names, never binds (M0148-0001c3a8c).
		} else if _, ok := explainRelBaseName(x); ok {
			if rtid, ok := explainNodeRTID(x); ok {
				if src, ok := explainSingleSourceIdx(x); ok && src != 0 {
					if _, claimed := m[src]; !claimed {
						m[src] = rtid
					}
					if !belowSetOp {
						all[src] = append(all[src], rtid)
					}
				}
			}
		}
		// A partitionwise / child-path Append stands for parent appendrels
		// no plan node carries; they bind their sources in this scope as the
		// parent SetOp would (M0148-0001c3a10).
		if so, ok := x.(*optimizer.SetOp); ok && !so.SubpartitionMerge {
			for _, par := range so.PartitionwiseParents {
				if rtid, ok := explainNodeRTID(par); ok {
					if src := appendRelSourceIdx(par); src != 0 {
						if _, claimed := m[src]; !claimed {
							m[src] = rtid
						}
						if !belowSetOp {
							all[src] = append(all[src], rtid)
						}
					}
				}
			}
		}
		if !top && explainLevelBoundary(x) {
			return
		}
		_, isSetOp := x.(*optimizer.SetOp)
		for _, c := range nameChildren(x) {
			walk(c, false, belowSetOp || isSetOp)
		}
	}
	walk(n, true, false)
	nm.scopes[key] = m
	nm.scopeLists[key] = all
	return m
}

// explainLevelBoundary reports whether n's children belong to another query
// level: a CTE reference (its child is the CTE body) or a set operation
// (each arm is its own SELECT).
func explainLevelBoundary(n optimizer.Node) bool {
	switch n.(type) {
	case *optimizer.CTEScan, *optimizer.MaterializedCTEScan, *optimizer.SetOp:
		return true
	}
	return false
}

// collect walks the plan subtree rooted at n and registers every scan-like
// node's relation name. Registration is ordered by RTID (the statement-wide
// allocation order, ≈ FROM order across query levels) rather than by tree
// position, so the `_N` suffixes do not depend on which join shape the
// planner picked.
func (nm *explainNames) collect(n optimizer.Node) {
	if nm == nil || n == nil {
		return
	}
	type entry struct {
		rtid int32
		src  int16
		base string
		node optimizer.Node
		plan int // the number of the sublink's plan that it is in
	}
	var found []entry
	plan := 0
	// M0146-0109: multi-row VALUES nodes, in walk order, for their
	// `"*VALUES*"` label numbering.
	var valuesNodes []optimizer.Node
	var foreignJoins []*optimizer.ForeignScan
	cteWalked := map[string]bool{}
	var dropped []*optimizer.CTEScan
	var walk func(optimizer.Node)
	walk = func(node optimizer.Node) {
		if node == nil {
			return
		}
		if fs, ok := node.(*optimizer.ForeignScan); ok && fs.Rels != nil {
			foreignJoins = append(foreignJoins, fs)
		}
		// M0146-0042: a CTE referenced twice can hang a separate copy of
		// its body under each reference, while EXPLAIN prints one
		// `CTE <name>` section — the first reference's body
		// (collectCTEHoist). The other copy is never printed and must
		// not claim names: TPC-DS Q75's second all_sales copy pushed the
		// printed `item` labels to `item_2` and `item_4`.
		if cs, ok := node.(*optimizer.CTEScan); ok && !cs.Inlined() && !isRecursiveSelfRef(cs) {
			key := cs.DeclKey()
			if cteWalked[key] {
				if base, ok := explainRelBaseName(node); ok {
					if rtid, ok := explainNodeRTID(node); ok {
						src, _ := explainSingleSourceIdx(node)
						found = append(found, entry{rtid: rtid, src: src, base: base, node: node})
					}
				}
				return
			}
			cteWalked[key] = true
		}
		if r, ok := node.(*optimizer.Result); ok && r.Child == nil {
			for _, c := range r.Output() {
				if c.Alias == "" {
					continue
				}
				if nm.gone == nil {
					nm.gone = map[int16]map[string]string{}
				}
				if nm.gone[c.SourceTableIdx] == nil {
					nm.gone[c.SourceTableIdx] = map[string]string{}
				}
				nm.gone[c.SourceTableIdx][c.Name] = c.Alias
			}
		}
		if v, ok := node.(*optimizer.Values); ok && v.RowCount() > 1 {
			valuesNodes = append(valuesNodes, node)
		}
		// A partitionwise join's Append names its parent appendrels
		// (apprelids) before the child joins' members, as
		// ExplainPreScanNode adds them to rels_used (M0148-0001c3a9).
		if so, ok := node.(*optimizer.SetOp); ok && !so.SubpartitionMerge {
			for _, par := range so.PartitionwiseParents {
				if base, ok := explainRelBaseName(par); ok {
					if rtid, ok := explainNodeRTID(par); ok {
						src, _ := explainSingleSourceIdx(par)
						found = append(found, entry{rtid: rtid, src: src, base: base, node: par})
					}
				}
			}
		}
		if t := treeOf(node); t != nil && t.Expanded && len(t.List) == 1 && !t.Pruned {
			// The Append that has the name of the target is not in the plan.
			found = append(found, entry{rtid: -1, base: t.Alias, node: node})
		}
		if base, ok := explainRelBaseName(node); ok {
			if rtid, ok := explainNodeRTID(node); ok {
				// The per-level SourceTableIdx rides along for the
				// bySrc translation only; the registration key is
				// the RTID. Nodes whose outputs carry no uniform
				// identity still register — they simply contribute
				// no translation.
				src, _ := explainSingleSourceIdx(node)
				if so, isSO := node.(*optimizer.SetOp); isSO && so.SubpartitionMerge {
					// Named (apprelids) but never a column binding: its
					// keys deparse through its first subplan
					// (M0148-0001c3a8c).
					src = 0
				}
				found = append(found, entry{rtid: rtid, src: src, base: base, node: node})
			}
		}
		for _, c := range nameChildren(node) {
			if c != nil {
				if _, ok := nm.parent[nodePtr(c)]; !ok {
					nm.parent[nodePtr(c)] = node
				}
			}
			walk(c)
		}
		// A-01(ii) cut 2 (F3): sublink bodies hang off Expr fields
		// (SubqueryExpr.Plan, InExpr.Plan, ExistsExpr, ArraySubqueryExpr,
		// MultiAssignSubqRow), not Node children, so the Node walk above
		// never reaches them. Walk each hanging body too, or no
		// sublink-internal scan registers — not just childless-Result
		// InitPlans. Walk order still favours the root tree — children
		// before hanging bodies, consumer before CTE body — and the
		// bySrc pass below keeps the outer name on a per-level
		// SourceTableIdx collision for exactly that reason.
		dropped = append(dropped, optimizer.DroppedCTEScans(node)...)
		for _, sp := range optimizer.NodeSubplans(node) {
			outer, first := plan, len(found)
			if id := nm.planID[sp]; id > 0 {
				plan = id
			}
			walk(sp)
			for i := first; i < len(found); i++ {
				if found[i].plan == 0 {
					found[i].plan = plan
				}
			}
			plan = outer
		}
	}
	walk(n)
	for i := 0; i < len(dropped); i++ {
		scan := dropped[i]
		if key := scan.DeclKey(); !scan.Inlined() && !cteWalked[key] {
			cteWalked[key] = true
			// The scan has no name in the plan, and the relations of the body
			// are not what its columns are of.
			if rtid, ok := explainNodeRTID(scan); ok {
				src, _ := explainSingleSourceIdx(scan)
				found = append(found, entry{rtid: rtid, src: src, node: scan})
			}
			walk(scan.Child)
		}
	}
	// bySrc first-wins in WALK order (not RTID order): this reproduces
	// today's collision preference exactly — root tree before sublink
	// bodies, consumer before CTE body — so a bare SourceTableIdx lookup
	// resolves to the same name it did before the migration. Only suffix
	// assignment (below) moves to allocation order.
	for _, e := range found {
		if _, target := e.node.(*optimizer.Insert); target {
			continue // RETURNING names it by what it is (TargetColumn)
		}
		if e.src != 0 {
			if _, claimed := nm.bySrc[e.src]; !claimed {
				nm.bySrc[e.src] = e.rtid
			}
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].rtid < found[j].rtid })
	// set_plan_references goes through the sublinks' plans by their numbers, which
	// is not the order in which their relations were found.
	var at []int
	var inPlans []entry
	for i, e := range found {
		if e.plan > 0 {
			at, inPlans = append(at, i), append(inPlans, e)
		}
	}
	sort.SliceStable(inPlans, func(i, j int) bool { return inPlans[i].plan < inPlans[j].plan })
	for i, e := range inPlans {
		found[at[i]] = e
	}
	for _, e := range found {
		nm.register(e.rtid, e.base, e.node)
	}
	defer func() {
		for _, fs := range foreignJoins {
			nm.collectLocalJoin(fs)
		}
	}()

	// M0128-P5.1: assign per-node disambiguated labels for the EXPLAIN
	// node label ("Seq Scan on <name>"). This is a separate pass from
	// column qualification (bySource) because two distinct nodes can
	// share a SourceTableIdx (e.g. SEMI-join sides over the same
	// relation) — the column-qualification register() skips the second
	// visit only when it is literally the same node reached twice, but
	// the node label still needs disambiguation per node.
	//
	// Labels follow PG select_rtable_names_for_explain through the same
	// claimName rule as column qualification, over the same RTID-ordered
	// entries with the same first-wins dedup, so label suffixes and
	// column-qualifier suffixes agree with each other.
	labelTaken := map[string]int{}
	if nm.labelSeen == nil {
		nm.labelSeen = map[string]bool{}
	}
	labelSeen := nm.labelSeen
	for _, e := range found {
		if e.base == "" {
			continue
		}
		ptr := nodePtr(e.node)
		if labelSeen[ptr] {
			continue
		}
		labelSeen[ptr] = true
		// A recursive CTE's self-reference sits in the CTE body, which goopg
		// numbers before the outer query; PG names the outer reference first
		// (`CTE Scan on x`, then `WorkTable Scan on x x_1`), so the working
		// table claims its name behind the others (M0146-0005cp).
		if cs, ok := e.node.(*optimizer.CTEScan); ok && isRecursiveSelfRef(cs) {
			defer func(ptr, base string) {
				if name := claimName(labelTaken, base); name != base {
					nm.nodeLabels[ptr] = name
				}
			}(ptr, e.base)
			continue
		}
		if name := claimName(labelTaken, e.base); name != e.base {
			nm.nodeLabels[ptr] = name
		}
	}
	// M0146-0109: every multi-row VALUES is an RTE named "*VALUES*";
	// set_rtable_names numbers the repeats (`"*VALUES*_1"`). goopg's Values
	// node carries no RTID, so walk order stands in for range-table order.
	for _, v := range valuesNodes {
		ptr := nodePtr(v)
		if labelSeen[ptr] {
			continue
		}
		labelSeen[ptr] = true
		if name := claimName(labelTaken, "*VALUES*"); name != "*VALUES*" {
			nm.nodeLabels[ptr] = name
		}
	}
}

// claimName returns the printed name for one more occurrence of base and
// records the claim in taken, following PostgreSQL's set_rtable_names
// (ruleutils.c): the first occurrence keeps base bare; each later one takes
// base_N for the smallest N not already used as a name, and every generated
// name is itself entered as a base — so with relations named `x`, `x_1`,
// `x`, the third claims `x_2`, not a second `x_1`.
//
// Parent-namespace preload (take2 P0-A §5 point 2) is deliberately NOT part
// of this rule: global uniqueness does not subsume it. If the outer entry
// holding a name produces no node (eliminated/pulled-up), goopg consumes
// nothing while PG's preload still suffixes the inner first occurrence —
// the same family as the stated §6 divergence, listed there.
func claimName(taken map[string]int, base string) string {
	if _, used := taken[base]; !used {
		taken[base] = 0
		return base
	}
	n := taken[base]
	var cand string
	for {
		n++
		cand = base + "_" + strconv.Itoa(n)
		if _, used := taken[cand]; !used {
			break
		}
	}
	taken[base] = n
	taken[cand] = 0
	return cand
}

// register claims a printed name for one range-table identity. First
// occurrence of a base name keeps it bare; later ones go through claimName
// (`_1`, `_2`, … with collision re-check, set_rtable_names).
//
// First registration wins for a given RTID. The same node can be reached
// twice (shared CTE bodies, InnerMemo aliasing Inner), and the second visit
// is skipped — which is the node's own identity, never a cross-level tie to
// break. Cross-level SourceTableIdx collisions no longer meet here at all:
// each level's scan carries its own RTID and registers its own name, while
// the bySrc translation (first in walk order wins) plus the cols guard
// decide what a bare SourceTableIdx lookup resolves to.
func (nm *explainNames) register(rtid int32, base string, node optimizer.Node) {
	if rtid == 0 || base == "" || nm.seen[rtid] {
		return
	}
	nm.seen[rtid] = true
	cols := map[string]bool{}
	if in, ok := node.(*optimizer.Insert); ok {
		for _, c := range in.Table.Columns {
			cols[c.Name] = true
		}
	}
	ios, _ := node.(*optimizer.IndexOnlyScan)
	for i, c := range node.Output() {
		cols[c.Name] = true
		if ios != nil && i < len(ios.Covered) {
			c.Name = ios.Covered[i].Name // the output can have that of a target
		}
		if c.Alias != "" && c.Alias != c.Name {
			if nm.aliases == nil {
				nm.aliases = map[int32]map[string]string{}
			}
			if nm.aliases[rtid] == nil {
				nm.aliases[rtid] = map[string]string{}
			}
			nm.aliases[rtid][c.Name] = c.Alias
		}
	}
	nm.cols[rtid] = cols
	if nm.nodes == nil {
		nm.nodes = map[int32]optimizer.Node{}
	}
	nm.nodes[rtid] = node
	nm.bySource[rtid] = claimName(nm.taken, base)
}

// explainRelBaseName returns the un-disambiguated name a scan-like node
// contributes to the range table — its FROM-clause alias when one was
// written, else the relation's own name, matching what describePlan already
// prints after `Seq Scan on` / `CTE Scan on`.
func targetBaseName(t *catalog.Table, alias string, f *optimizer.ForeignTarget) string {
	if alias == "" && f != nil {
		alias = f.Alias
	}
	if alias == "" {
		alias = t.Name
	}
	return alias
}

func explainRelBaseName(n optimizer.Node) (string, bool) {
	if o, ok := n.(*optimizer.OrdinalityWrap); ok {
		if n = functionWithOrdinality(o); n == nil {
			return "", false
		}
	}
	switch p := n.(type) {
	case *optimizer.Values:
		if !p.IsCatalogScan() {
			return "", false
		}
		if p.Alias != "" {
			return p.Alias, true
		}
		return p.VirtualSource.Name, true
	case *optimizer.Insert:
		return targetBaseName(p.Table, p.Alias, p.Foreign), true
	case *optimizer.Update:
		return targetBaseName(p.Table, p.Alias, p.Foreign), true
	case *optimizer.Delete:
		return targetBaseName(p.Table, p.Alias, p.Foreign), true
	case *optimizer.Merge:
		if p.Tree == nil {
			return p.Target.Name, true
		}
		return targetBaseName(p.Target, p.Tree.Alias, nil), true
	case *optimizer.GenerateSeries:
		// A function RTE's refname is its alias, else the function name
		// (set_rtable_names / get_rte_alias).
		if p.Alias != "" {
			return p.Alias, true
		}
		return "generate_series", true
	case *optimizer.UserSrfScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		return p.Routine.Name, true
	case *optimizer.ForeignScan:
		if p.Rels != nil {
			return "", false // its relations have the names
		}
		if p.Alias != "" {
			return p.Alias, true
		}
		return p.Table.Name, true
	case *optimizer.SeqScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		if p.Table != nil {
			return p.Table.Name, true
		}
	case *optimizer.IndexScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		if p.Table != nil {
			return p.Table.Name, true
		}
	case *optimizer.IndexOnlyScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		if p.Table != nil {
			return p.Table.Name, true
		}
	case *optimizer.CTEScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		return p.Name, true
	case *optimizer.MaterializedCTEScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		return p.Name, true
	case *optimizer.TidScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		return p.Table.Name, true
	case *optimizer.BitmapHeapScan:
		if p.Alias != "" {
			return p.Alias, true
		}
		if p.Table != nil {
			return p.Table.Name, true
		}
	case *optimizer.SetOp:
		// An appendrel's parent RTE (Append/MergeAppend apprelids, which
		// ExplainPreScanNode adds to rels_used): the parent claims its
		// name before the children (M0148-0001c).
		if p.RTID != 0 && p.AppendRelName != "" {
			return p.AppendRelName, true
		}
	}
	return "", false
}

// explainSingleSourceIdx returns the per-level binding id every column of
// n's output carries, when there is exactly one. It is the storage-type
// fallback for column resolution: a ColumnRef arrives carrying only its
// SourceTableIdx, and collect records this value in the bySrc translation
// alongside the RTID-keyed registration.
func explainSingleSourceIdx(n optimizer.Node) (int16, bool) {
	// A CTE reference's output schema is the body's; the consumer's own
	// binding index rides on the node (M0146-0021).
	switch x := n.(type) {
	case *optimizer.CTEScan:
		if x.SourceIdx != 0 {
			return x.SourceIdx, true
		}
	case *optimizer.MaterializedCTEScan:
		if x.SourceIdx != 0 {
			return x.SourceIdx, true
		}
	}
	var src int16
	for _, c := range n.Output() {
		if c.SourceTableIdx == 0 || c.Resjunk {
			continue
		}
		if src == 0 {
			src = c.SourceTableIdx
			continue
		}
		if src != c.SourceTableIdx {
			return 0, false
		}
	}
	return src, src != 0
}

// explainNodeRTID returns the statement-unique range-table identity stamped
// on n's scan node (A-01(ii)), when it has one. It is explainSingleSourceIdx
// reshaped: where that helper derives a per-level SourceTableIdx from the
// node's output columns, this one reads the planner-stamped RTID field
// directly. RTID 0 ("no identity": legacy callers, derived-only columns,
// scan kinds whose stamping lands in a later cut) is reported as absent, so
// those nodes keep today's unqualified rendering.
func explainNodeRTID(n optimizer.Node) (int32, bool) {
	if o, ok := n.(*optimizer.OrdinalityWrap); ok {
		if n = functionWithOrdinality(o); n == nil {
			return 0, false
		}
	}
	var rtid int32
	switch p := n.(type) {
	case *optimizer.SeqScan:
		rtid = p.RTID
	case *optimizer.Values:
		if p.IsCatalogScan() {
			rtid = p.RTID
		}
	case *optimizer.Insert:
		rtid = p.RTID
	case *optimizer.ForeignScan:
		rtid = p.RTID
	case *optimizer.IndexScan:
		rtid = p.RTID
	case *optimizer.IndexOnlyScan:
		rtid = p.RTID
	case *optimizer.CTEScan:
		rtid = p.RTID
	case *optimizer.MaterializedCTEScan:
		rtid = p.RTID
	case *optimizer.BitmapHeapScan:
		rtid = p.RTID
	case *optimizer.TidScan:
		rtid = p.RTID
	case *optimizer.GenerateSeries:
		rtid = p.RTID
	case *optimizer.UserSrfScan:
		rtid = p.RTID
	case *optimizer.SetOp:
		rtid = p.RTID
	default:
		return 0, false
	}
	if rtid == 0 {
		return 0, false
	}
	return rtid, true
}

// nodeHasSrc reports whether scan node n's outputs carry binding id src.
func nodeHasSrc(n optimizer.Node, src int16) bool {
	s, ok := explainSingleSourceIdx(n)
	return ok && s == src
}

// resolveInAncestor names the relation an outer (correlated) column
// reference comes from by searching an ancestor plan subtree for the one
// scan-like node that exposes that column name.
//
// It exists because SourceTableIdx alone cannot answer the question for the
// shape that motivated this work. TPC-DS Q30/Q81 correlate through a CTE
// whose body ends in an aggregate, and an aggregate's output columns carry
// SourceTableIdx 0 — "no identity assigned" — so both sides of
// `ctr1.ctr_state = ctr2.ctr_state` arrive with nothing to look up.
//
// Upstream answers the same question the same way: get_parameter calls
// push_ancestor_plan and deparses the Param's expansion against the ANCESTOR
// plan node's namespace rather than the scanned relation's. anc here is that
// ancestor — the plan node the `SubPlan N` subtree hangs off.
//
// Returns "" unless exactly one relation in the ancestor subtree exposes the
// name. An ambiguous match is left unqualified on purpose: a confidently
// wrong relation name is worse than the bare column this replaced.
//
// Recorded limit (review F8): this keys on bare base names, unsuffixed and
// id-free, so it can disagree with bySource's suffixed names. Safe
// direction — ambiguous degrades to "" — but not id-keyed.
// resolveLabelInAncestor is resolveInAncestor with each relation named by
// its printed label — the set_rtable_names `_N` suffix when the relation's
// name repeats — so a NestLoop param resolved against the loop's outer
// input names the same relation its scan line prints (`web_sales_1`). ""
// unless exactly one relation in anc exposes colName.
func (nm *explainNames) resolveLabelInAncestor(anc optimizer.Node, colName string) string {
	return nm.resolveLabelInAncestorSrc(anc, colName, 0)
}

// resolveLabelInAncestorSrc is resolveLabelInAncestor counting only the
// relations whose binding id is src (0: every relation). A caller whose
// name lookup was ambiguous narrows it with the reference's own binding id
// (M0146-0042): TPC-DS Q56's loop outer side holds both its own `item` and
// the IN subquery's pulled-up `item`, and the NestLoop param names the
// former (`item_2.i_item_sk`), where the statement-wide fallback named the
// first UNION branch's `item`.
func (nm *explainNames) resolveLabelInAncestorSrc(anc optimizer.Node, colName string, src int16) string {
	if nm == nil || anc == nil || colName == "" {
		return ""
	}
	var hit string
	n := 0
	var walk func(optimizer.Node)
	walk = func(node optimizer.Node) {
		if node == nil || n > 1 {
			return
		}
		if ap, ok := node.(*optimizer.SetOp); ok && len(ap.PartitionwiseParents) > 0 {
			// Its columns are those of the parents, not of their members.
			for _, c := range ap.Output() {
				if c.Name != colName || src != 0 && c.SourceTableIdx != src {
					continue
				}
				for _, par := range ap.PartitionwiseParents {
					if name := nm.bySource[par.RTID]; name != "" && appendRelSourceIdx(par) == c.SourceTableIdx && name != hit {
						n++
						hit = name
					}
				}
			}
			return
		}
		if base, ok := explainRelBaseName(node); ok && (src == 0 || nodeHasSrc(node, src)) {
			if d := nm.disambiguatedName(node); d != "" {
				base = d
			}
			for _, c := range node.Output() {
				if c.Name == colName {
					if base != hit {
						n++
						hit = base
					}
					break
				}
			}
		}
		if ap, ok := node.(*optimizer.SetOp); ok && ap.RTID != 0 && ap.AppendRelName != "" && !ap.IsUnionAllAppendRel() {
			return // a reference to a member is printed as one to the parent
		}
		for _, c := range nameChildren(node) {
			walk(c)
		}
	}
	walk(anc)
	if n != 1 {
		return ""
	}
	return hit
}

func (nm *explainNames) resolveInAncestor(anc optimizer.Node, colName string) string {
	if nm == nil || anc == nil || colName == "" {
		return ""
	}
	var hit string
	n := 0
	var walk func(optimizer.Node)
	walk = func(node optimizer.Node) {
		if node == nil || n > 1 {
			return
		}
		if base, ok := explainRelBaseName(node); ok {
			for _, c := range node.Output() {
				if c.Name == colName {
					if base != hit {
						n++
						hit = base
					}
					break
				}
			}
		}
		if ap, ok := node.(*optimizer.SetOp); ok && ap.RTID != 0 && ap.AppendRelName != "" && !ap.IsUnionAllAppendRel() {
			return // a reference to a member is printed as one to the parent
		}
		for _, c := range nameChildren(node) {
			walk(c)
		}
		// A-01(ii) cut 2 (F3): same Expr-hanging bodies as collect —
		// the exposing scan may sit inside a sibling sublink.
		for _, sp := range optimizer.NodeSubplans(node) {
			walk(sp)
		}
	}
	walk(anc)
	if n != 1 {
		return ""
	}
	return hit
}

// disambiguatedName returns the per-node label for EXPLAIN node headers
// (e.g. "Seq Scan on <name>"), disambiguated when the same base relation
// name appears on multiple plan nodes. An empty string means "no
// disambiguation needed" — this node already has a distinct alias or is the
// first occurrence.
//
// This is PG's select_rtable_names_for_explain (ruleutils.c) applied to
// plan node labels. It reads from nodeLabels, which collect builds in a
// separate pass from the column-qualification bySource table, because two
// distinct nodes need distinguishable node labels even where column
// qualification resolves both through one bySrc translation entry (e.g.
// SEMI-join sides over the same relation with the same SourceTableIdx).
func (nm *explainNames) disambiguatedName(n optimizer.Node) string {
	if nm == nil || n == nil {
		return ""
	}
	return nm.nodeLabels[nodePtr(n)]
}

// explainIsScanNode reports whether n is a scan-like node, i.e. one whose
// qual PostgreSQL renders through show_scan_qual rather than
// show_upper_qual. The distinction is a real one upstream: a scan's
// `Filter:` prints bare column names (`useprefix = IsA(plan, SubqueryScan)
// || es->verbose`), while a join/aggregate/result qual prints qualified ones
// (`useprefix = es->rtable_size > 1 || es->verbose`). Q30's CTE Scan filter
// is the case that makes the difference visible.
func explainIsScanNode(n optimizer.Node) bool {
	switch n.(type) {
	case *optimizer.SeqScan, *optimizer.IndexScan, *optimizer.IndexOnlyScan,
		*optimizer.CTEScan, *optimizer.MaterializedCTEScan,
		*optimizer.BitmapHeapScan, *optimizer.TidScan, *optimizer.ForeignScan,
		*optimizer.GenerateSeries, *optimizer.GenerateSubscripts, *optimizer.FromUnnest, *optimizer.UserSrfScan:
		return true
	}
	return false
}

// setOpResolvedColumn is ruleutils.c's resolve_special_varno for a column
// that leaves a set operation (M0146-0005h). PG deparses an OUTER/INNER Var
// by following it into the child plan's target list, and a SetOp or Append
// deparses through its FIRST child (set_deparse_plan), so a join key read
// from a set-operation subquery prints as the leftmost branch's column —
// TPC-DS Q14's `iss.i_brand_id`, where goopg printed the subquery's own
// column name `brand_id`.
//
// It walks output column idx of n down through set operations (first
// input), identity Project columns and schema-preserving wrappers, and
// returns "<relation>.<column>" once it reaches a named scan. It returns ""
// unless the walk crossed a set operation, so every other column keeps its
// existing rendering, and "" whenever a step is not a plain column reference
// (PG would deparse the expression; goopg keeps the bare name).
func (nm *explainNames) setOpResolvedColumn(n optimizer.Node, idx int) string {
	return nm.resolvedColumn(n, idx, true)
}

// joinResidualColumn is resolve_special_varno for a column of a join's
// residual (M0146-0005as). The residual indexes the join's concatenated input
// row, and PG deparses such a Var by following it into the child plan that
// produced it, down to the scan — so a column a grouped subquery republishes
// under an alias prints as its source (TPC-DS Q46/Q68's `bought_city` →
// `customer_address.ca_city`), and a column whose binding id no longer names
// a relation still prints qualified (`current_addr.ca_city`). "" when the
// walk does not reach a named scan through plain column references.
func (nm *explainNames) joinResidualColumn(join optimizer.Node, idx int) string {
	// M0146-0107: a semi or anti join publishes one side only, but its keys
	// and residual still index both inputs side by side, so the walk's
	// output-row arm (concatJoinSide) declined at the join itself and a
	// key over the inner side printed bare. TPC-DS Q23's `IN (select
	// c_customer_sk from best_ss_customer)` prints PG's
	// `best_ss_customer.c_customer_sk` once the first step maps the
	// position onto the input that holds it.
	if j, ok := join.(*optimizer.Join); ok && j.Left != nil && j.Right != nil {
		switch j.Type {
		case optimizer.JoinTypeSemi, optimizer.JoinTypeAnti, optimizer.JoinTypeRightSemi, optimizer.JoinTypeRightAnti:
			lw := len(j.Left.Output())
			if idx < lw {
				return nm.resolvedColumn(j.Left, idx, false)
			}
			return nm.resolvedColumn(j.Right, idx-lw, false)
		}
	}
	return nm.resolvedColumn(join, idx, false)
}

// resolvedColumn walks output column idx of n down to a named scan and returns
// "<relation>.<column>". With requireSetOp it answers only for walks that
// crossed a set operation (setOpResolvedColumn's contract).
func (nm *explainNames) resolvedColumn(n optimizer.Node, idx int, requireSetOp bool) string {
	if nm == nil {
		return ""
	}
	crossed := !requireSetOp
	for n != nil && idx >= 0 {
		switch p := n.(type) {
		case *optimizer.SetOp:
			// get_variable names the column of the topmost parent, if that is
			// one of this Append (appendparents), else that of the first child.
			if p.SubpartitionMerge {
				crossed, n = true, p.Left
				continue
			}
			if partial := partialAggregateBelow(p); partial != nil {
				crossed, n = true, partial // groups, not rows, of the partitions
				continue
			}
			// A join residual stops here: an appendrel (inheritance or
			// partition) Var deparses with the PARENT's alias
			// (`tuplesest_parted.b`, regress inherit), which the
			// first-branch walk cannot produce — it would print the first
			// child relation instead. An INTERSECT or EXCEPT, or the input
			// a UNION (distinct) dedupes, is never an appendrel: PG deparses
			// through its first input (set_deparse_plan), as TPC-DS Q8's
			// `a1.ca_zip` and Q75's `date_dim.d_year` (M0146-0042).
			// A UNION ALL appendrel built from a FROM-clause set operation is
			// the third kind: its parent is a subquery RTE, setrefs turns the
			// Var into an OUTER_VAR of the Append, and ruleutils deparses it
			// through the first child — `"*SELECT* 2".wsr_web_site_sk` when
			// that member stays a Subquery Scan, the scan's own column when
			// it was pulled up (TPC-DS Q5's wsr arm, M0146-0042).
			// An inheritance / partition appendrel's parent RTE is the
			// Append itself (planScanRangeVar stamps its RTID): a Var of
			// the parent deparses with the PARENT's refname — `t1.a`
			// over `Seq Scan on t1 t1_1` — never the first member's
			// (M0148-0001k, aggregates.out `Group Key: t1.a`).
			// A partitionwise join's Append: the column belongs to one of
			// the two parent appendrels, by its binding of origin, and
			// deparses with that parent's name (M0148-0001c3a9).
			if len(p.PartitionwiseParents) > 0 {
				if out := p.Output(); idx < len(out) {
					for _, par := range p.PartitionwiseParents {
						if src := appendRelSourceIdx(par); src != 0 && src == out[idx].SourceTableIdx {
							if name, ok := nm.bySource[par.RTID]; ok && name != "" {
								return pgQuoteIdent(name) + "." + pgQuoteIdent(out[idx].Name)
							}
						}
					}
				}
			}
			if p.RTID != 0 && p.AppendRelName != "" && !p.IsUnionAllAppendRel() {
				if name, ok := nm.bySource[p.RTID]; ok && name != "" {
					if out := p.Output(); idx < len(out) {
						return pgQuoteIdent(name) + "." + pgQuoteIdent(out[idx].Name)
					}
				}
			}
			if !requireSetOp && p.Op != parser.SetOpIntersect && p.Op != parser.SetOpExcept && !p.UnionDistinctInput &&
				!p.IsUnionAllAppendRel() {
				return ""
			}
			crossed = true
			n = p.Left
		case *optimizer.Project:
			if idx >= len(p.Targets) {
				return ""
			}
			cr, ok := p.Targets[idx].(*optimizer.ColumnRef)
			if !ok {
				return ""
			}
			n, idx = p.Child, cr.Index
		case *optimizer.Filter:
			n = p.Child
		case *optimizer.Sort:
			n = p.Child
		case *optimizer.IncrementalSort:
			n = p.Child
		case *optimizer.Gather:
			n = p.Child
		case *optimizer.GatherMerge:
			n = p.Child
		case *optimizer.SubqueryScan:
			// M0146-0005w: the label is position-for-position
			// transparent — the set operation's first-branch deparse
			// continues into the subplan exactly as it did unwrapped.
			// A join residual stops at it: the Subquery Scan PG keeps
			// is a scan of the subquery RTE, and get_variable prints the
			// Var with that RTE's alias (`a1.ca_zip`, M0146-0042).
			// A UNION ALL member PG keeps as a subquery RTE stops the
			// set-operation walk too: it is the Append's child, and the Var
			// prints with its `"*SELECT* n"` alias (TPC-DS Q5's wsr arm,
			// M0146-0042), where a branch scan PG's trivial_subqueryscan
			// removed is transparent.
			if (!requireSetOp || p.IsAppendRelMember()) && p.Alias != "" {
				if out := p.Output(); idx < len(out) {
					// get_variable quotes both halves (quote_identifier):
					// an appendrel member's alias is `"*SELECT* 2"`.
					return pgQuoteIdent(p.Alias) + "." + pgQuoteIdent(out[idx].Name)
				}
				return ""
			}
			n = p.Child
		case *optimizer.Materialize:
			// M0146-0010: same transparency — a buffer renames nothing.
			n = p.Child
		case *optimizer.DistinctOn:
			// M0146-0107: a semi join's unique-ified inner (printed
			// HashAggregate / Unique) republishes its input position for
			// position; a key over it deparses to the column below, as
			// `(m107s.k = c.k)` over a unique-ified CTE scan.
			if requireSetOp || p.Child == nil || len(p.Output()) != len(p.Child.Output()) {
				return ""
			}
			n = p.Child
		case *optimizer.Distinct:
			// A UNION's dedupe (printed HashAggregate / Unique) republishes
			// its input position for position; PG deparses the group key
			// through it to the first branch (TPC-DS Q75, M0146-0042). The
			// set-operation walk keeps its original arms.
			if requireSetOp {
				return ""
			}
			n = p.Child
		case *optimizer.Join:
			n, idx = joinOutputSide(p, p.Type, p.Left, p.Right, idx)
		case *optimizer.NestedLoopIndexJoin:
			n, idx = joinOutputSide(p, p.Type, p.Outer, p.Inner, idx)
		case *optimizer.Memoize:
			if requireSetOp {
				return ""
			}
			n = p.Child
		case *optimizer.Aggregate:
			// A group key is republished as-is: PG deparses the Var through
			// the Agg's target list to the grouped column. Anything else
			// (an aggregate result, grouping sets) ends the walk. The
			// set-operation walk keeps its original arms (an aggregate
			// there ends it: past one, an appendrel's Var prints with the
			// parent's alias, not the first branch's — regress inherit).
			if requireSetOp || p.GroupingSets != nil || idx >= len(p.GroupExprs) {
				return ""
			}
			cr, ok := p.GroupExprs[idx].(*optimizer.ColumnRef)
			if !ok {
				return ""
			}
			if p.Mode == optimizer.AggModeFinal && p.PartialSource != nil {
				n = p.Child // the partial groups have the key at the same place
				continue
			}
			n, idx = p.Child, cr.Index
		case *optimizer.Values:
			if !crossed || idx >= len(p.Output()) || p.Output()[idx].Resjunk {
				return ""
			}
			return relOutputNames([]optimizer.RelOutput{{Rel: p, Column: fmt.Sprintf("column%d", idx+1)}}, nm)[0]
		default:
			if !crossed {
				return ""
			}
			if scan, ok := n.(*optimizer.ForeignScan); ok && scan.Rels != nil {
				rel, col := scan.RelColumn(idx)
				if rel == nil {
					return ""
				}
				n, idx = rel, col
			}
			rtid, ok := explainNodeRTID(n)
			if !ok {
				return ""
			}
			out := n.Output()
			if idx >= len(out) {
				return ""
			}
			rel, col := nm.bySource[rtid], out[idx].Name
			if rel == "" || !nm.cols[rtid][col] {
				return ""
			}
			return explainIdent(rel) + "." + explainIdent(nm.shown(rtid, col))
		}
	}
	return ""
}

// joinOutputSide is concatJoinSide extended to the joins that publish one
// side: a semi or anti join emits its left input position for position, so
// its output column idx is that input's (M0146-0224: TPC-DS Q78's
// `web_sales.ws_item_sk` key over the `ws LEFT JOIN web_returns ... IS NULL`
// anti join, which printed bare).
func joinOutputSide(j optimizer.Node, jt optimizer.JoinType, left, right optimizer.Node, idx int) (optimizer.Node, int) {
	switch jt {
	case optimizer.JoinTypeSemi, optimizer.JoinTypeAnti:
		if left != nil && idx < len(left.Output()) {
			return left, idx
		}
		return nil, -1
	}
	return concatJoinSide(j, left, right, idx)
}

// concatJoinSide maps output column idx of a join whose output is exactly
// its two inputs' columns side by side onto the input that produced it. Any
// other output shape answers nil, which ends the walk.
func concatJoinSide(j, left, right optimizer.Node, idx int) (optimizer.Node, int) {
	if left == nil || right == nil {
		return nil, -1
	}
	lw, rw := len(left.Output()), len(right.Output())
	if len(j.Output()) != lw+rw {
		return nil, -1
	}
	if idx < lw {
		return left, idx
	}
	return right, idx - lw
}

// appendRelSourceIdx is the binding id an appendrel's columns carry (its
// tableoid column may carry none), or 0.
func appendRelSourceIdx(par *optimizer.SetOp) int16 {
	for _, c := range par.Output() {
		if c.SourceTableIdx != 0 {
			return c.SourceTableIdx
		}
	}
	return 0
}
