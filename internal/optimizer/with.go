package optimizer

// Non-recursive CTE planning (M0016-0002). Builds on the parser
// AST + analyzer scope rules from M0016-0001.
//
// Strategy: inline-substitute per consumer. Each FROM-clause
// reference to a CTE name returns a freshly-cloned plan of that
// CTE's body. Multiple consumers in the same statement each get
// their own copy of the plan tree — correctness-first; the
// "materialise once, feed many" optimisation lands later under
// M0016-0004.
//
// See docs/design/0016-0002-nonrecursive-cte-planner-executor.md.

import (
	"sync/atomic"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// plannedCTE is the planner-side record for one CTE: its planned
// body Node, the synthetic *catalog.Table that downstream
// rangeBinding code needs, and the body's output Schema (with
// alias-renamed column names if the CTE's `(col, ...)` list was
// specified).
type plannedCTE struct {
	name   string
	body   Node
	schema Schema
	table  *catalog.Table
	isDML  bool // data-modifying CTE; body is an INSERT/UPDATE/DELETE/MERGE plan
	// refs counts the CTEScan nodes planned against this entry, i.e. how
	// many times the statement references this CTE. Incremented at the
	// single consumption site (planScanRangeVar), so sublink-subquery
	// references are counted too. Final once the whole statement is
	// planned, which is why pushQualsThroughSingleRefCTEs reads it only
	// from Plan()'s tail. M0125-0035 CTE-body arm.
	refs int
	// inlineEligible marks a plain non-recursive SELECT body — the only
	// kind whose Child a qual may descend into when refs==1. DML bodies
	// (side effects run once, rows replayed) and recursive bodies
	// (WorkTableScan protocol) never qualify.
	inlineEligible bool
	// needsScan: once inlined, is the body a subquery PG's pull-up
	// refuses (is_simple_subquery false and not a simple UNION ALL)? Such
	// a reference stays an RTE_SUBQUERY and plans as a SubqueryScan
	// (wrapInlinedCTEScans), which setrefs keeps unless trivial.
	needsScan bool
	// astRefs is parse analysis' cterefcount: how many times the statement
	// that owns the WITH names this CTE as a relation, counted from the AST
	// before planning (countCTEReferences; shadowing declines — only an
	// overcount). refs above is final only after planning, and the
	// reference-site pull-up (M0146-0007e) must decide while the FROM list
	// is being planned.
	astRefs int
	// bodyRefDeltas records how many references to OTHER CTEs planning this
	// body at the WITH added. When the reference site pulls the body up
	// (M0146-0007e), the preplanned body is never run and the parent
	// re-plans those references, so the deltas are taken back once
	// (pulledUp) — otherwise a CTE the body read once would look doubly
	// referenced and lose its own inlining.
	bodyRefDeltas map[*plannedCTE]int
	pulledUp      bool
	// query and aliasColumns are the CTE's written body and column-alias
	// list, kept for the reference-site pull-up (cteAsDerivedItem).
	query        *parser.SelectStmt
	aliasColumns []string
	// materialized is the declaration's MATERIALIZED / NOT MATERIALIZED
	// keyword ("" when absent), volatile whether the planned body calls a
	// volatile function, and selectOwned whether the WITH belongs to a
	// SELECT (PG's cmdType == CMD_SELECT). Together with refs they are
	// SS_process_ctes' inline_cte gate — see inlinable. M0146-0007.
	materialized string
	volatile     bool
	selectOwned  bool
	// declScope is the CTE-name scope the body was declared in: the outer
	// statements' entries and this WITH list's earlier siblings, but not
	// this CTE or a later sibling. A body re-planned at a reference site
	// (inlinesEachReference) resolves its names here, as PG's body
	// resolves them at the WITH's own level.
	declScope map[string]*plannedCTE
	// eachRef is inline_cte for `NOT MATERIALIZED` on a multiply-referenced
	// CTE — see inlinesEachReference. Computed when the entry is created,
	// so a later sibling's body already inlines its references.
	eachRef bool
	// declLevel is the query level body's outer references are counted from.
	declLevel int
	// declSeq orders CTEs by WITH-list declaration (left to right, and an
	// enclosing statement's list after any list declared inside a body it
	// planned first). EXPLAIN reads it through CTEScan.DeclSeq to print the
	// `CTE <name>` sections in PG's order: upstream walks the top plan
	// node's subplan list, which is built in declaration order
	// (`SS_process_ctes`, optimizer/plan/subselect.c). M0125-0049.
	declSeq int
	// decl numbers the declaration within the statement (planState.declaration): it
	// is what the executor keys the rows by, see CTEScan.DeclKey.
	decl int
	// synth memoizes this CTE's synthesized output statistics
	// (cte_stats_synthesis.go), computed on first consumer access.
	//
	// M0145-0009 slice 1. The B-06 design specifies a registry keyed by
	// `DeclKey()` living on the planning context. The entry
	// POINTER is a strictly stronger identity than that key and has exactly
	// the lifetime the design asks for — per-`Plan()` call, dangling never,
	// because the body is planned inside the same call and every consumer
	// reaches its entry through `CTEScan.cte`. So the map is unnecessary
	// here: the thing the key would look up is already in hand. Keep the
	// design's constraints even so — one synthesis per CTE (both sides of a
	// multi-reference CTE must agree, as they do through one entry), and a
	// miss yields today's defaults rather than a guess.
	synth     *cteOutputStats
	synthDone bool
}

// outputStats returns the entry's synthesized output statistics, computing
// them once on first access. Nil entry yields nil, so callers may chain
// through an unpopulated `CTEScan.cte` (scans built outside
// preplanWithClause — tests) without a guard.
func (e *plannedCTE) outputStats() *cteOutputStats {
	if e == nil {
		return nil
	}
	if !e.synthDone {
		e.synthDone = true
		e.synth = synthesizeCTEStats(e)
	}
	return e.synth
}

// inlinable is SS_process_ctes' inline_cte gate (postgres/src/backend/
// optimizer/plan/subselect.c) for the cases goopg can express: a plain
// non-recursive SELECT body, owned by a SELECT, referenced exactly once,
// not written MATERIALIZED, with no volatile function. PG then plans the
// reference as an ordinary subquery. goopg keeps the CTEScan so the body's
// single consumer can take pushed-down quals, but runs it without the
// materialisation fence (the executor streams it) and EXPLAIN renders it as
// PG renders the subquery. Final only once the whole statement is planned
// (refs), like pushQualsThroughSingleRefCTEs. M0146-0007.
//
// NOT MATERIALIZED on a multiply-referenced CTE is inlinesEachReference.
func (e *plannedCTE) inlinable() bool {
	return e != nil && e.inlineEligible && e.selectOwned && e.refs == 1 &&
		e.materialized != "materialized" && !e.volatile
}

// inlinesEachReference is SS_process_ctes' inline_cte gate for a CTE written
// `NOT MATERIALIZED` and referenced more than once (cterefcount > 1): PG
// copies the body into every reference, each an ordinary RTE_SUBQUERY that
// pull_up_subqueries may flatten. The gate's other terms are the
// single-reference ones plus contain_outer_selfref (a body reading an
// enclosing recursive CTE's worktable stays shared). goopg also keeps a
// correlated body shared: a reference may sit at a deeper query level than
// the WITH, and re-planning the body there would shift its outer-reference
// levels (PG's IncrementVarSublevelsUp). M0146-0007f.
func (e *plannedCTE) inlinesEachReference() bool {
	return e != nil && e.eachRef
}

// inlinesAsUnionAll is inline_cte for a single-reference CTE whose body is
// a simple UNION ALL (M0146-0065). PG plans the reference as the subquery
// inline_cte makes of it, which pull_up_subqueries then flattens into an
// appendrel (pull_up_simple_union_all, prepjointree.c), so the join sees a
// (Parallel) Append. goopg's FROM pull-up splices only a simple SELECT body,
// so this reference is planned as the ordinary subquery instead
// (planCTEReferenceAsSubquery), whose appendrel mark the search consumes.
// The gates are cteAsDerivedItem's single-reference ones; a correlated body
// stays shared for inlinesEachReference's reason.
func (e *plannedCTE) inlinesAsUnionAll() bool {
	return e != nil && e.astRefs == 1 && e.inlineEligible && e.selectOwned &&
		e.materialized != "materialized" && !e.volatile && !e.isDML &&
		e.query != nil && len(e.aliasColumns) == 0 &&
		subqueryChainIsSimpleUnionAll(e.query) && !planHasOuterRef(e.body)
}

// eachReferenceInlineGate computes plannedCTE.eachRef for a non-recursive
// SELECT body as preplanWithClause registers it. owner is the SELECT that
// owns the WITH (nil for INSERT/UPDATE/DELETE/MERGE, whose CTEs PG never
// inlines: cmdType != CMD_SELECT).
func eachReferenceInlineGate(owner *parser.SelectStmt, cte *parser.CommonTableExpr, body Node, volatile bool) bool {
	if owner == nil || cte.Materialized != "not materialized" || volatile {
		return false
	}
	if planHasWorkTableScan(body) || planHasOuterRef(body) {
		return false
	}
	return countCTEReferences(owner, cte.Name) > 1
}

// planHasWorkTableScan is contain_outer_selfref over a non-recursive body:
// any WorkTableScan in it reads an enclosing recursive CTE's worktable.
// A recursive CTE nested inside the body also has one, so this over-reports,
// which only keeps the body shared.
func planHasWorkTableScan(n Node) bool {
	found := false
	forEachPlanNodeDeep(n, func(x Node) {
		if _, ok := x.(*WorkTableScan); ok {
			found = true
		}
	})
	return found
}

// planHasVolatileExpr is contain_volatile_functions over a planned body,
// sublinks included, using the pull-up gate's builtin list and routine
// lookup (exprListHasVolatileBuiltin).
func planHasVolatileExpr(n Node, cat catalog.Catalog) bool {
	var exprs []Expr
	walkPlanExprsDeep(n, 0, func(e Expr, _ int) { exprs = append(exprs, e) })
	return exprListHasVolatileBuiltin(exprs, cat)
}

// markSelectOwnedCTEs flags the entries `with` declared as owned by a
// SELECT, after preplanWithClause registered them.
func markSelectOwnedCTEs(with *parser.WithClause, cat catalog.Catalog) {
	if with == nil || with.Recursive {
		return
	}
	for _, cte := range with.CTEs {
		if e := plannedCTEsOf(cat)[cte.Name]; e != nil && e.decl == planStateOf(cat).declaration(cte) {
			e.selectOwned = true
		}
	}
}

// cteDeclSeq stamps plannedCTE.declSeq. Package-global but atomic: sessions
// plan concurrently (P0-E8), and only the relative order within one plan
// tree is ever read, so a counter shared across statements still orders each
// statement's declarations and never needs resetting.
var cteDeclSeq atomic.Int64

// declaration numbers the WITH queries of the statement. One that is planned again (the
// first operand of a set operation) keeps its number; those of a view or of an inlined
// function have numbers of their own, for each reference to the view.
func (st *planState) declaration(cte *parser.CommonTableExpr) int {
	n, ok := st.declarations[cte]
	if !ok {
		if st.declarations == nil {
			st.declarations = map[*parser.CommonTableExpr]int{}
		}
		st.lastDeclaration++
		n = st.lastDeclaration
		st.declarations[cte] = n
	}
	return n
}

func nextCTEDeclSeq() int {
	return int(cteDeclSeq.Add(1))
}

// The "current WITH-list" scope visible to nested Plan calls lives on the
// statement's planState (planstate.go, P0-E8), read through
// plannedCTEsOf(cat); nil when no WITH clause is in scope. It was the
// package-level planCTEs, which concurrent sessions swapped under each other.
//
// A CTE body's recursive Plan call inherits the scope from its surrounding
// statement so a sibling CTE can reference an earlier declaration
// (left-to-right visibility). When a nested statement (subquery, CTE body)
// declares its own WITH, preplanWithClause copies the existing entries in
// too — name shadowing then mirrors PostgreSQL.

// preplanWithClause planens every CTE in `with` (left-to-right,
// each visible to subsequent siblings) and stamps the resulting
// plannedCTE entries into the statement's WITH-list scope (planState). The
// caller MUST defer the returned restorer to release the scope
// once the WITH-prefixed statement has finished planning.
//
// scope is the statement's rtableScope (A-01(ii) cut 2): every CTE
// body (plain, recursive, and DML) allocates its RTIDs from the same
// scope as the outer statement. Threaded, never created here (F1).
//
// Returns nil restorer when with is nil so the caller can defer
// unconditionally with `defer restore()` and a no-op stub.
// EX3-03 cut 1: ps is the enclosing statement's settings. CTE bodies
// routinely contain the join tree (the Q9 pattern), so these are the
// highest-value conversions — every body below prices under ps.
func preplanWithClause(with *parser.WithClause, owner *parser.SelectStmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (restore func(), dmlPlans []dmlCTEPlan, err error) {
	if with == nil {
		return func() {}, nil, nil
	}
	st := mustPlanState(cat)
	if with.Recursive {
		// WITH RECURSIVE: each CTE body must be a UNION ALL.
		// Second line of defence — the analyzer already rejects
		// non-UNION-ALL forms.
		prev := st.ctes
		cur := make(map[string]*plannedCTE, len(with.CTEs))
		for k, v := range prev {
			cur[k] = v
		}
		st.ctes = cur
		restore = func() { st.ctes = prev }

		for _, cte := range with.CTEs {
			body, err := planRecursiveCTE(cte, cat, ps, scope)
			if err != nil {
				restore()
				return nil, nil, err
			}
			schema := body.Output()
			if len(cte.Columns) > 0 {
				// PG (parse_cte.c analyzeCTE) allows an alias list shorter than
				// the inner query's output — trailing columns keep their query
				// names; only over-aliasing is the 42P10 error.
				if len(cte.Columns) > len(schema) {
					restore()
					return nil, nil, &PlanError{
						Pos:     cte.Pos(),
						Code:    "42P10",
						Message: fmt.Sprintf("CTE %q has %d column aliases but inner query produces %d columns", cte.Name, len(cte.Columns), len(schema)),
					}
				}
				renamed := make(Schema, len(schema))
				for i, c := range schema {
					name := c.Name
					if i < len(cte.Columns) {
						name = cte.Columns[i]
					}
					renamed[i] = SchemaColumn{Name: name, Type: c.Type}
				}
				schema = renamed
			}
			cols := make([]catalog.Column, len(schema))
			for i, c := range schema {
				cols[i] = catalog.Column{Name: c.Name, Type: c.Type}
			}
			cur[cte.Name] = &plannedCTE{
				name:      cte.Name,
				body:      body,
				schema:    schema,
				table:     &catalog.Table{Name: cte.Name, Columns: cols},
				declSeq:   nextCTEDeclSeq(),
				declLevel: queryLevel(st.parent),
				decl:      st.declaration(cte),
			}
		}
		return restore, nil, nil
	}
	prev := st.ctes
	cur := make(map[string]*plannedCTE, len(with.CTEs))
	// Outer-scope CTEs stay visible — a nested WITH inherits but
	// its own names shadow on conflict. Mirrors PG.
	for k, v := range prev {
		cur[k] = v
	}
	st.ctes = cur
	restore = func() { st.ctes = prev }

	for _, cte := range with.CTEs {
		// Data-modifying CTE (INSERT/UPDATE/DELETE/MERGE body).
		if cte.DMLBody != nil {
			body, dmlErr := planDMLCTEBody(cte.DMLBody, cat, ps, scope)
			if dmlErr != nil {
				restore()
				return nil, nil, dmlErr
			}
			schema := body.Output()
			if len(cte.Columns) > 0 && len(cte.Columns) == len(schema) {
				renamed := make(Schema, len(schema))
				for i, c := range schema {
					renamed[i] = SchemaColumn{Name: cte.Columns[i], Type: c.Type}
				}
				schema = renamed
			}
			cols := make([]catalog.Column, len(schema))
			for i, c := range schema {
				cols[i] = catalog.Column{Name: c.Name, Type: c.Type}
			}
			entry := &plannedCTE{
				name:      cte.Name,
				body:      body,
				schema:    schema,
				table:     &catalog.Table{Name: cte.Name, Columns: cols},
				isDML:     true,
				declSeq:   nextCTEDeclSeq(),
				declLevel: queryLevel(st.parent),
				decl:      st.declaration(cte),
			}
			cur[cte.Name] = entry
			dmlPlans = append(dmlPlans, dmlCTEPlan{name: cte.Name, plan: body, schema: schema, declSeq: entry.declSeq})
			continue
		}

		// Bypass Plan() entry's Analyze pass: the outer statement's
		// Plan call already analyzed the whole tree (including this
		// CTE body — analyzer.analyzeWith recurses into each CTE
		// query under the right scope). A second analyzer pass at
		// recursive-Plan time would re-validate WITHOUT the
		// parent's CTE scope and erroneously reject sibling
		// references like `WITH a AS (SELECT 1), b AS (SELECT *
		// FROM a) ...`. Planning the body directly (rather than via
		// the Plan entry) skips Analyze while still seeing the
		// in-progress WITH-list map so an earlier sibling is visible
		// to a later one.
		// A-01(ii) cut 2: the body shares the statement scope.
		// EX3-03 cut 1: under ps — the CTE body holds the join tree.
		refsBefore := make(map[*plannedCTE]int, len(cur))
		for _, e := range cur {
			refsBefore[e] = e.refs
		}
		body, err := planSelectWithSettings(cte.Query, cat, ps, scope)
		if err != nil {
			restore()
			return nil, nil, err
		}
		schema := body.Output()
		if len(cte.Columns) > 0 {
			// PG (parse_cte.c analyzeCTE) allows an alias list shorter than the
			// inner query's output — trailing columns keep their query names;
			// only over-aliasing is the 42P10 error.
			if len(cte.Columns) > len(schema) {
				restore()
				return nil, nil, &PlanError{
					Pos:     cte.Pos(),
					Code:    "42P10",
					Message: fmt.Sprintf("CTE %q has %d column aliases but inner query produces %d columns", cte.Name, len(cte.Columns), len(schema)),
				}
			}
			renamed := make(Schema, len(schema))
			for i, c := range schema {
				name := c.Name
				if i < len(cte.Columns) {
					name = cte.Columns[i]
				}
				renamed[i] = SchemaColumn{Name: name, Type: c.Type}
			}
			schema = renamed
		}
		cols := make([]catalog.Column, len(schema))
		for i, c := range schema {
			cols[i] = catalog.Column{Name: c.Name, Type: c.Type}
		}
		entry := &plannedCTE{
			name:      cte.Name,
			body:      body,
			schema:    schema,
			table:     &catalog.Table{Name: cte.Name, Columns: cols},
			declSeq:   nextCTEDeclSeq(),
			declLevel: queryLevel(st.parent),
			decl:      st.declaration(cte),
			// Plain non-recursive SELECT body: the only shape whose Child
			// a single-reference qual may descend into. The WITH RECURSIVE
			// branch above and the DML branch never set this, and neither
			// does a body holding a locking clause (contain_dml counts
			// row marks as DML, M0146-0007g).
			inlineEligible: !selectTreeHasLocking(cte.Query),
			needsScan: !subqueryChainIsSimpleUnionAll(cte.Query) &&
				derivedSubqueryNeedsScan(cte.Query, body),
			materialized: cte.Materialized,
			volatile:     planHasVolatileExpr(body, cat),
			query:        cte.Query,
			aliasColumns: cte.Columns,
		}
		for e, before := range refsBefore {
			if d := e.refs - before; d > 0 {
				if entry.bodyRefDeltas == nil {
					entry.bodyRefDeltas = map[*plannedCTE]int{}
				}
				entry.bodyRefDeltas[e] = d
			}
		}
		entry.declScope = make(map[string]*plannedCTE, len(cur))
		for k, v := range cur {
			entry.declScope[k] = v
		}
		entry.eachRef = entry.inlineEligible && eachReferenceInlineGate(owner, cte, body, entry.volatile)
		// M0146-0065: the single-reference gate's inputs are stamped here
		// too, not only after the whole list is preplanned
		// (markSelectOwnedCTEs / stampCTEReferenceCounts), so a later
		// sibling's body already inlines its reference to this CTE — PG's
		// inline_cte runs on the whole WITH list before any body is planned.
		// owner is non-nil exactly when the WITH belongs to a SELECT.
		if owner != nil {
			entry.selectOwned = true
			entry.astRefs = countCTEReferences(owner, cte.Name)
		}
		cur[cte.Name] = entry
	}
	return restore, dmlPlans, nil
}

// planRecursiveCTE plans a WITH RECURSIVE CTE body as a RecursiveUnion.
// The CTE must have a UNION ALL body; the left side is the anchor
// and the right side is the recursive member.
//
// scope is the statement's rtableScope (A-01(ii) cut 2): anchor and
// recursive member allocate from it like any other nested SELECT.
// EX3-03 cut 1: ps is the enclosing statement's settings — anchor and
// recursive member both price under it.
func planRecursiveCTE(cte *parser.CommonTableExpr, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	st := mustPlanState(cat)
	key := cte.Name

	// PostgreSQL allows WITH RECURSIVE CTEs whose bodies don't actually
	// recurse (no UNION self-reference). In that case, treat the CTE as a
	// regular non-recursive CTE — plan it directly and register it.
	if cte.Query.SetOp == nil || countCTEReferences(cte.Query, cte.Name) == 0 {
		body, err := planSelectWithSettings(cte.Query, cat, ps, scope)
		if err != nil {
			return nil, err
		}
		schema := body.Output()
		if len(cte.Columns) > 0 {
			// Under-aliasing is allowed (PG parse_cte.c); only over-aliasing
			// is the 42P10 error. Trailing columns keep their query names.
			if len(cte.Columns) > len(schema) {
				return nil, &PlanError{
					Pos:     cte.Pos(),
					Code:    "42P10",
					Message: fmt.Sprintf("CTE %q has %d column aliases but inner query produces %d columns", cte.Name, len(cte.Columns), len(schema)),
				}
			}
			renamed := make(Schema, len(schema))
			for i, c := range schema {
				name := c.Name
				if i < len(cte.Columns) {
					name = cte.Columns[i]
				}
				renamed[i] = SchemaColumn{Name: name, Type: c.Type}
			}
			schema = renamed
		}
		cols := make([]catalog.Column, len(schema))
		for i, c := range schema {
			cols[i] = catalog.Column{Name: c.Name, Type: c.Type}
		}
		st.ctes[key] = &plannedCTE{
			declLevel: queryLevel(st.parent),
			name:      cte.Name,
			body:      body,
			schema:    schema,
			table:     &catalog.Table{Name: cte.Name, Columns: cols},
		}
		return body, nil
	}
	// PostgreSQL rejects several constructs in the CTE body of a WITH RECURSIVE.
	if len(cte.Query.OrderBy) > 0 {
		return nil, &PlanError{
			Pos:     cte.Pos(),
			Code:    "0A000",
			Message: "ORDER BY in a recursive query is not implemented",
		}
	}
	if cte.Query.Offset != nil {
		return nil, &PlanError{
			Pos:     cte.Pos(),
			Code:    "0A000",
			Message: "OFFSET in a recursive query is not implemented",
		}
	}
	if len(cte.Query.Locking) > 0 {
		return nil, &PlanError{
			Pos:     cte.Pos(),
			Code:    "0A000",
			Message: "FOR UPDATE/SHARE in a recursive query is not implemented",
		}
	}
	unionAll := cte.Query.SetOp.All // false = UNION (dedup), true = UNION ALL

	// Save and clear SetOp so planSelect for the anchor does NOT
	// enter the UNION ALL handler (which would try to plan the
	// recursive member before the WorkTableScan is registered).
	savedEntry, hadEntry := st.ctes[key]
	if hadEntry {
		delete(st.ctes, key)
	}
	savedSetOp := cte.Query.SetOp
	cte.Query.SetOp = nil
	// A-01(ii) cut 2: the anchor shares the statement scope.
	// EX3-03 cut 1: anchor prices under ps.
	anchor, err := planSelectWithSettings(cte.Query, cat, ps, scope)
	cte.Query.SetOp = savedSetOp
	if err != nil {
		if hadEntry {
			st.ctes[key] = savedEntry
		}
		return nil, err
	}

	anchorSchema := anchor.Output()
	// Apply explicit column alias list (the `(col, ...)` after the CTE name).
	// Without this, the WorkTableScan and the CTE catalog entry use the raw
	// planner output names (e.g. "?column?1"), causing the recursive member to
	// fail with "column n does not exist" when the query uses aliases like
	// `WITH RECURSIVE t(n) AS (SELECT 1 UNION ALL ...)`. Mirror the renaming
	// that the non-recursive CTE path does at lines 165-178.
	if len(cte.Columns) > 0 {
		// Under-aliasing is allowed (PG parse_cte.c); only over-aliasing is the
		// 42P10 error. Trailing columns keep their query-derived names.
		if len(cte.Columns) > len(anchorSchema) {
			if hadEntry {
				st.ctes[key] = savedEntry
			}
			return nil, &PlanError{
				Pos:     cte.Pos(),
				Code:    "42P10",
				Message: fmt.Sprintf("CTE %q has %d column aliases but inner query produces %d columns", cte.Name, len(cte.Columns), len(anchorSchema)),
			}
		}
		renamed := make(Schema, len(anchorSchema))
		for i, c := range anchorSchema {
			name := c.Name
			if i < len(cte.Columns) {
				name = cte.Columns[i]
			}
			renamed[i] = SchemaColumn{Name: name, Type: c.Type}
		}
		anchorSchema = renamed
	}
	wts := &WorkTableScan{pos: cte.Pos(), schema: anchorSchema}
	wtCols := make([]catalog.Column, len(anchorSchema))
	for i, c := range anchorSchema {
		wtCols[i] = catalog.Column{Name: c.Name, Type: c.Type}
	}
	st.ctes[key] = &plannedCTE{
		declLevel: queryLevel(st.parent),
		name:      cte.Name,
		body:      wts,
		schema:    anchorSchema,
		table:     &catalog.Table{Name: cte.Name, Columns: wtCols},
	}

	// Validate the recursive member for structural constraints before planning.
	if err := validateRecursiveMember(key, cte.Name, cte.Pos(), cte.Query.SetOp.Right); err != nil {
		if hadEntry {
			st.ctes[key] = savedEntry
		} else {
			delete(st.ctes, key)
		}
		return nil, err
	}

	// EX3-03 cut 1: recursive member prices under ps.
	rec, err := planSelectWithSettings(cte.Query.SetOp.Right, cat, ps, scope)
	if err != nil {
		if hadEntry {
			st.ctes[key] = savedEntry
		} else {
			delete(st.ctes, key)
		}
		return nil, err
	}

	castAnchor, castRec, err := setOpUnifyBranches(cat, "UNION", cte.Pos(), anchor, rec)
	if err == nil {
		err = checkRecursiveTypes(cat, cte.Name, anchor, rec)
	}
	if err != nil {
		if hadEntry {
			st.ctes[key] = savedEntry
		} else {
			delete(st.ctes, key)
		}
		return nil, err
	}
	anchor, rec = castAnchor, wrapSetOpBranchWithCasts(cte.Pos(), castAnchor.Output(), castRec)

	return &RecursiveUnion{
		pos:       cte.Pos(),
		Anchor:    anchor,
		Recursive: rec,
		schema:    anchorSchema,
		UnionAll:  unionAll,
	}, nil
}

// checkRecursiveTypes is the check of analyzeCTE: the recursive term must not change the
// type of a column, which the non-recursive term alone has determined.
func checkRecursiveTypes(cat catalog.Catalog, name string, anchor, rec Node) error {
	c := parsefunc.NewCatalog(cat)
	as, rs := anchor.Output(), rec.Output()
	for i := range min(len(as), len(rs)) {
		if setOpLiteral(anchor, i) != nil {
			continue // text, as the column that the recursive term reads
		}
		types := []uint32{setOpColumnType(c, anchor, i), setOpColumnType(c, rec, i)}
		if types[0] == 0 || types[1] == 0 {
			continue
		}
		if setOpLiteral(rec, i) != nil {
			types[1] = parsefunc.UnknownOID
		}
		typmod := catalog.AttTypmodForOID(types[0], as[i].Type.Args)
		common, commonTypmod := c.SelectCommonType(types), int32(-1)
		if types[0] == types[1] && slices.Equal(as[i].Type.Args, rs[i].Type.Args) {
			commonTypmod = typmod
		}
		if common == 0 || common == types[0] && commonTypmod == typmod {
			continue
		}
		return &PlanError{Pos: setOpColumnPos(anchor, i), Code: "42804",
			Message: fmt.Sprintf("recursive query \"%s\" column %d has type %s in non-recursive term but type %s overall",
				name, i+1, c.FormatType(types[0], typmod), c.FormatType(common, commonTypmod)),
			Hint: "Cast the output of the non-recursive term to the correct type."}
	}
	return nil
}

// lookupPlannedCTE consults the WITH list in scope for an unschemed name. CTE
// names are unschemed in upstream so a `pg_catalog.foo` reference
// always falls through to the catalog. Returns nil when no CTE
// matches.
func lookupPlannedCTE(cat catalog.Catalog, name string) *plannedCTE {
	ctes := plannedCTEsOf(cat)
	if ctes == nil || name == "" {
		return nil
	}
	return ctes[name]
}

// validateRecursiveMember checks that the recursive member of a WITH RECURSIVE
// CTE satisfies PostgreSQL's structural constraints (PostgreSQL 14+ checks).
// Returns a PlanError with SQLSTATE 0A000 if any constraint is violated.
// cteNameLower is the lowercase CTE name; ctePos is used for error position.
func validateRecursiveMember(cteNameLower string, cteName string, ctePos int, rec *parser.SelectStmt) error {
	w := &recRefWalker{name: cteNameLower, origName: cteName, pos: ctePos}
	w.walkSelect(rec, false, false, false)
	if w.err != nil {
		return w.err
	}
	return validateNoAggregatesInRecursiveMember(rec, ctePos)
}

// validateNoAggregatesInRecursiveMember walks the SELECT targets and SetOp chain
// of the recursive member for aggregate function calls. PostgreSQL rejects these
// with "aggregate functions are not allowed in a recursive query's recursive term".
func validateNoAggregatesInRecursiveMember(sel *parser.SelectStmt, ctePos int) error {
	if sel == nil {
		return nil
	}
	for _, tgt := range sel.Targets {
		if _, ok := tgt.Expr.(*parser.FuncCall); ok {
			fc := tgt.Expr.(*parser.FuncCall)
			if isAggregateFunc(fc) {
				return &PlanError{Pos: ctePos, Code: "0A000",
					Message: "aggregate functions are not allowed in a recursive query's recursive term"}
			}
		}
	}
	if sel.SetOp != nil {
		return validateNoAggregatesInRecursiveMember(sel.SetOp.Right, ctePos)
	}
	// A grouping node holds its parenthesised operand below itself. M0125-0020.
	if sel.SetOpOperand != nil {
		return validateNoAggregatesInRecursiveMember(sel.SetOpOperand, ctePos)
	}
	return nil
}

// recRefWalker walks a recursive member's AST counting references to the
// recursive CTE name and detecting structural constraint violations.
type recRefWalker struct {
	name     string // lowercase CTE name
	origName string // original (display) name
	pos      int    // position for error reporting
	refs     int    // total references found so far
	err      error  // first error found
}

func (w *recRefWalker) setErr(err error) {
	if w.err == nil {
		w.err = err
	}
}

func (w *recRefWalker) walkSelect(sel *parser.SelectStmt, inSub, inExceptRight, inOuter bool) {
	if sel == nil || w.err != nil {
		return
	}
	if sel.SetOp != nil {
		if sel.SetOp.Type == parser.SetOpExcept {
			sub := &recRefWalker{name: w.name, origName: w.origName, pos: w.pos}
			sub.walkSelect(sel.SetOp.Right, inSub, true, false)
			if sub.refs > 0 {
				w.setErr(&PlanError{Pos: w.pos, Code: "0A000",
					Message: fmt.Sprintf("recursive reference to query %q must not appear within EXCEPT", w.origName)})
				return
			}
		} else {
			w.walkSelect(sel.SetOp.Right, inSub, inExceptRight, inOuter)
		}
	}
	// A grouping node's parenthesised operand is its left branch, and inherits
	// the same EXCEPT / subquery context as the node itself. M0125-0020.
	if sel.SetOpOperand != nil {
		w.walkSelect(sel.SetOpOperand, inSub, inExceptRight, inOuter)
	}
	if len(sel.FromExprs) > 0 {
		for _, fexpr := range sel.FromExprs {
			w.walkFromExpr(fexpr, inSub, inExceptRight)
			if w.err != nil {
				return
			}
		}
	} else {
		for _, rv := range sel.From {
			w.walkRangeVar(rv, inSub, inExceptRight, inOuter)
			if w.err != nil {
				return
			}
		}
	}
}

func (w *recRefWalker) walkRangeVar(rv parser.RangeVar, inSub, inExceptRight, inOuter bool) {
	if w.err != nil {
		return
	}
	if rv.Subquery != nil {
		sub := &recRefWalker{name: w.name, origName: w.origName, pos: w.pos}
		sub.walkSelect(rv.Subquery, true, inExceptRight, false)
		if sub.refs > 0 {
			w.setErr(&PlanError{Pos: w.pos, Code: "0A000",
				Message: fmt.Sprintf("recursive reference to query %q must not appear within a subquery", w.origName)})
		}
		w.refs += sub.refs
		return
	}
	if rv.Name != w.name {
		return
	}
	w.refs++
	if inExceptRight {
		w.setErr(&PlanError{Pos: w.pos, Code: "0A000",
			Message: fmt.Sprintf("recursive reference to query %q must not appear within EXCEPT", w.origName)})
	} else if inSub {
		w.setErr(&PlanError{Pos: w.pos, Code: "0A000",
			Message: fmt.Sprintf("recursive reference to query %q must not appear within a subquery", w.origName)})
	} else if inOuter {
		w.setErr(&PlanError{Pos: w.pos, Code: "0A000",
			Message: fmt.Sprintf("recursive reference to query %q must not appear within an outer join", w.origName)})
	} else if w.refs > 1 {
		w.setErr(&PlanError{Pos: w.pos, Code: "0A000",
			Message: fmt.Sprintf("recursive reference to query %q must not appear more than once", w.origName)})
	}
}

func (w *recRefWalker) walkFromExpr(fexpr parser.FromExpr, inSub, inExceptRight bool) {
	if w.err != nil {
		return
	}
	w.walkRangeVar(fexpr.Base, inSub, inExceptRight, false)
	for _, j := range fexpr.Joins {
		if w.err != nil {
			return
		}
		isOuter := j.Type == parser.JoinLeft || j.Type == parser.JoinRight || j.Type == parser.JoinFull
		w.walkRangeVar(j.Right, inSub, inExceptRight, isOuter)
	}
}

// dmlCTEPlan holds a single data-modifying CTE plan and its output schema.
type dmlCTEPlan struct {
	name    string
	plan    Node
	schema  Schema
	declSeq int
}

// planDMLCTEBody plans an INSERT/UPDATE/DELETE/MERGE statement that
// appears as a CTE body. The plan's Output() schema reflects the
// RETURNING columns (empty if no RETURNING clause).
//
// scope is the statement's rtableScope (A-01(ii) cut 2): DML bodies
// allocate from the enclosing statement like any other nested query.
// EX3-03 cut 1: the DML body receives the enclosing statement's settings.
func planDMLCTEBody(stmt parser.Stmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	switch s := stmt.(type) {
	case *parser.InsertStmt:
		return planInsert(s, cat, ps, scope)
	case *parser.UpdateStmt:
		// EX3-03 cut 1: preplanWithClause now carries the enclosing
		// statement's settings, so the CTE-body UPDATE prices under
		// them instead of the hard-wired defaults (B-12f's note).
		return planUpdate(s, cat, ps, scope)
	case *parser.DeleteStmt:
		return planDelete(s, cat, ps, scope)
	case *parser.MergeStmt:
		return planMerge(s, cat, ps, scope)
	default:
		return nil, &PlanError{Code: "0A000", Message: "unsupported DML statement in CTE body"}
	}
}

// returnedRows is the estimate of the rows that RETURNING gives
// (create_modifytable_path).
func returnedRows(n Node) int64 {
	switch x := n.(type) {
	case *Insert:
		return EstimateRows(x.Source)
	case *Update:
		return EstimateRows(x.Child)
	case *Delete:
		return EstimateRows(x.Child)
	case *Merge:
		return EstimateRows(x.Source)
	}
	return 0
}

// wrapDMLCTEPrefix wraps outerPlan in a CTEDMLPrefix node when there
// are data-modifying CTEs. If dmlPlans is empty the outer plan is
// returned unchanged.
func wrapDMLCTEPrefix(outerPlan Node, dmlPlans []dmlCTEPlan) Node {
	if len(dmlPlans) == 0 {
		return outerPlan
	}
	names := make([]string, len(dmlPlans))
	plans := make([]Node, len(dmlPlans))
	seqs := make([]int, len(dmlPlans))
	for i, d := range dmlPlans {
		names[i] = d.name
		plans[i] = d.plan
		seqs[i] = d.declSeq
	}
	return &CTEDMLPrefix{Names: names, DMls: plans, declSeqs: seqs, Body: outerPlan}
}

// queryLevel counts the levels a query with the outer scope parent is nested in.
func queryLevel(parent *resolveContext) int {
	n := 0
	for ; parent != nil; parent = parent.parent {
		n++
	}
	return n
}

// bodyAtLevel is the CTE's plan for a reference at a query level further in
// than the WITH: PostgreSQL finds it with ctelevelsup and runs it at its own
// level, here the reference runs it, so its outer references count from there.
func (ce *plannedCTE) bodyAtLevel(level int) Node {
	body := ce.body
	for ; level > ce.declLevel; level-- {
		body = moveBelowParamLoop("CTE", body)
	}
	return body
}
