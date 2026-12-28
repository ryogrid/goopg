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
	"strings"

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
	// volatile function. Together with refs they are SS_process_ctes'
	// inline_cte gate — see inlinable. M0146-0007.
	materialized string
	volatile     bool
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
// non-recursive SELECT body (its cmdType), referenced exactly once,
// not written MATERIALIZED, with no volatile function. PG then plans the
// reference as an ordinary subquery. goopg keeps the CTEScan so the body's
// single consumer can take pushed-down quals, but runs it without the
// materialisation fence (the executor streams it) and EXPLAIN renders it as
// PG renders the subquery. Final only once the whole statement is planned
// (refs), like pushQualsThroughSingleRefCTEs. M0146-0007.
//
// NOT MATERIALIZED on a multiply-referenced CTE is inlinesEachReference.
func (e *plannedCTE) inlinable() bool {
	return e != nil && e.inlineEligible && e.refs == 1 &&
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
	return e != nil && e.astRefs == 1 && e.inlineEligible &&
		e.materialized != "materialized" && !e.volatile && !e.isDML &&
		e.query != nil && len(e.aliasColumns) == 0 &&
		subqueryChainIsSimpleUnionAll(e.query) && !planHasOuterRef(e.body)
}

// eachReferenceInlineGate computes plannedCTE.eachRef for a non-recursive
// SELECT body as preplanWithClause registers it. owner is the
// statement that the WITH belongs to.
func eachReferenceInlineGate(owner parser.Stmt, cte *parser.CommonTableExpr, body Node, volatile bool) bool {
	if cte.Materialized != "not materialized" || volatile {
		return false
	}
	if ReadsWorkTable(body) || planHasOuterRef(body) {
		return false
	}
	return countCTEReferences(owner, cte.Name) > 1
}

// planHasVolatileExpr is contain_volatile_functions over a planned body,
// sublinks included, using the pull-up gate's builtin list and routine
// lookup (exprListHasVolatileBuiltin).
func planHasVolatileExpr(n Node, cat catalog.Catalog) bool {
	var exprs []Expr
	walkPlanExprsDeep(n, 0, func(e Expr, _ int) { exprs = append(exprs, e) })
	return exprListHasVolatileBuiltin(exprs, cat)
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
func preplanWithClause(with *parser.WithClause, owner parser.Stmt, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (restore func(), dmlPlans []dmlCTEPlan, err error) {
	if with == nil {
		return func() {}, nil, nil
	}
	st := mustPlanState(cat)
	items, err := with.Items()
	if err != nil { // the analyzer has said it already
		we := err.(*parser.WithError)
		return nil, nil, &PlanError{Pos: we.Pos, Code: we.Code, Message: we.Message}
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

	for _, item := range items {
		cte := item.CommonTableExpr
		if item.Recursive {
			body, err := planRecursiveCTE(item, cat, ps, scope)
			if err != nil {
				restore()
				return nil, nil, err
			}
			schema := body.Output()
			cols := make([]catalog.Column, len(schema))
			for i, c := range schema {
				cols[i] = catalog.Column{Name: c.Name, Type: c.Type, Domain: c.Domain}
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
			continue
		}
		// Data-modifying CTE (INSERT/UPDATE/DELETE/MERGE body).
		if cte.DMLBody != nil {
			body, dmlErr := planDMLCTEBody(cte.DMLBody, cat, ps, scope)
			if dmlErr != nil {
				restore()
				return nil, nil, dmlErr
			}
			schema := body.Output()
			if schema, dmlErr = renameCTEColumns(cte, schema); dmlErr != nil {
				restore()
				return nil, nil, dmlErr
			}
			cols := make([]catalog.Column, len(schema))
			for i, c := range schema {
				cols[i] = catalog.Column{Name: c.Name, Type: c.Type, Domain: c.Domain}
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
		unplannable := false
		if err != nil {
			if body, unplannable = cteBodyToInline(owner, cte, err, refsBefore, cat, ps, scope); !unplannable {
				restore()
				return nil, nil, err
			}
		}
		schema := body.Output()
		if schema, err = renameCTEColumns(cte, schema); err != nil {
			restore()
			return nil, nil, err
		}
		cols := make([]catalog.Column, len(schema))
		for i, c := range schema {
			cols[i] = catalog.Column{Name: c.Name, Type: c.Type, Domain: c.Domain}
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
		entry.eachRef = unplannable || entry.inlineEligible && eachReferenceInlineGate(owner, cte, body, entry.volatile)
		// M0146-0065: counted before the later siblings are planned, so that
		// their bodies already inline their reference to this CTE — PG's
		// inline_cte runs on the whole WITH list before any body is planned.
		entry.astRefs = countCTEReferences(owner, cte.Name)
		cur[cte.Name] = entry
	}
	return restore, dmlPlans, nil
}

// cteBodyToInline is the plan of a WITH query of which a constant cannot be computed, for
// its columns only. PostgreSQL does not plan a query that nobody reads, and one that it
// inlines is planned as a subquery where it is read, without the outputs that are not. It
// fails if PostgreSQL plans the query by itself, which reports err.
func cteBodyToInline(owner parser.Stmt, cte *parser.CommonTableExpr, err error, refs map[*plannedCTE]int, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, bool) {
	if pe, ok := err.(*PlanError); !ok || !strings.HasPrefix(pe.Code, "22") {
		return nil, false
	}
	n := countCTEReferences(owner, cte.Name)
	if n > 0 && (cte.Materialized == "materialized" || n > 1 && cte.Materialized != "not materialized" || selectTreeHasLocking(cte.Query)) {
		return nil, false
	}
	for e, before := range refs {
		e.refs = before // the plan that failed read nothing
	}
	st := mustPlanState(cat)
	saved := st.analysisOnly
	st.analysisOnly = true
	body, failed := planSelectWithSettings(cte.Query, cat, ps, scope)
	st.analysisOnly = saved
	if failed != nil || n > 0 && (planHasVolatileExpr(body, cat) || ReadsWorkTable(body) || planHasOuterRef(body)) {
		return nil, false
	}
	return body, true
}

// planRecursiveCTE plans a query that refers to itself as a RecursiveUnion.
//
// scope is the statement's rtableScope (A-01(ii) cut 2): both terms allocate from it like
// any other nested SELECT. EX3-03 cut 1: ps is the enclosing statement's settings.
func planRecursiveCTE(cte parser.WithItem, cat catalog.Catalog, ps PlannerSettings, scope *rtableScope) (Node, error) {
	st := mustPlanState(cat)
	// Its own WITH clause is of both terms.
	restore, dml, err := preplanWithClause(cte.With, cte.Query, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	defer restore()
	if len(dml) > 0 {
		return nil, &PlanError{Pos: cte.Pos(), Code: "0A000", Message: "WITH clause containing a data-modifying statement must be at the top level"}
	}
	anchor, err := planSelectWithSettings(cte.Left, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	schema, err := renameCTEColumns(cte.CommonTableExpr, anchor.Output())
	if err != nil {
		return nil, err
	}
	table := &WorkTable{Name: cte.Name}
	cols := make([]catalog.Column, len(schema))
	for i, c := range schema {
		cols[i] = catalog.Column{Name: c.Name, Type: c.Type, Domain: c.Domain}
	}
	outer, hidden := st.ctes[cte.Name]
	ctes := st.ctes
	ctes[cte.Name] = &plannedCTE{
		declLevel: queryLevel(st.parent),
		name:      cte.Name,
		body:      &WorkTableScan{pos: cte.Pos(), schema: schema, Table: table, rows: recursiveWorktableFactor * max(EstimateRows(anchor), 1)},
		schema:    schema,
		table:     &catalog.Table{Name: cte.Name, Columns: cols},
	}
	defer func() {
		if delete(ctes, cte.Name); hidden {
			ctes[cte.Name] = outer
		}
	}()
	if err := checkRecursiveAggregates(cte.Level, cat); err != nil {
		return nil, err
	}
	rec, err := planSelectWithSettings(cte.Right, cat, ps, scope)
	if err != nil {
		return nil, err
	}
	castAnchor, castRec, err := setOpUnifyBranches(cat, "UNION", cte.UnionPos, anchor, rec)
	if err != nil {
		return nil, err
	}
	if err := checkRecursiveTypes(cat, cte.Name, anchor, rec); err != nil {
		return nil, err
	}
	anchor, rec = castAnchor, wrapSetOpBranchWithCasts(cte.Pos(), castAnchor.Output(), castRec)
	if !cte.UnionAll { // generate_recursion_path
		for _, c := range schema {
			if groupingUnhashableTypes[strings.TrimPrefix(strings.TrimSuffix(groupingTypeName(c.Type), "[]"), "_")] {
				return nil, &PlanError{Pos: -1, Code: "0A000", Message: "could not implement recursive UNION", Detail: "All column datatypes must be hashable."}
			}
		}
	}

	return &RecursiveUnion{
		pos:       cte.Pos(),
		Anchor:    anchor,
		Recursive: rec,
		schema:    schema,
		UnionAll:  cte.UnionAll,
		Table:     table,
	}, nil
}

// renameCTEColumns gives the columns of a WITH query the names in its list, which can be
// shorter (analyzeCTETargetList).
func renameCTEColumns(cte *parser.CommonTableExpr, schema Schema) (Schema, error) {
	if len(cte.Columns) == 0 {
		return schema, nil
	}
	if len(cte.Columns) > len(schema) {
		return nil, &PlanError{
			Pos:     cte.Pos(),
			Code:    "42P10",
			Message: fmt.Sprintf("WITH query %q has %d columns available but %d columns specified", cte.Name, len(schema), len(cte.Columns)),
		}
	}
	renamed := make(Schema, len(schema))
	for i, c := range schema {
		name := c.Name
		if i < len(cte.Columns) {
			name = cte.Columns[i]
		}
		renamed[i] = SchemaColumn{Name: name, Type: c.Type, Domain: c.Domain}
	}
	return renamed, nil
}

// checkRecursiveAggregates is the last check of parseCheckAggregates, for the query s that
// has the reference to itself in FROM.
func checkRecursiveAggregates(s *parser.SelectStmt, cat catalog.Catalog) error {
	w := &aggWalker{cat: cat}
	w.call = func(e parser.Expr) error {
		if _, grouping := e.(*parser.GroupingCall); grouping || len(w.scopes) > 0 {
			return nil
		}
		return &PlanError{Pos: e.Pos(), Code: "42P19", Message: "aggregate functions are not allowed in a recursive query's recursive term"}
	}
	for _, t := range s.Targets {
		if err := w.expr(t.Expr); err != nil {
			return err
		}
	}
	for _, sb := range s.OrderBy {
		if err := w.expr(sb.Expr); err != nil {
			return err
		}
	}
	return w.expr(s.Having)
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
				name, i+1, c.FormatTypeVisible(types[0], typmod), c.FormatTypeVisible(common, commonTypmod)),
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
		s, err := withInsertDefaults(s, cat)
		if err != nil {
			return nil, err
		}
		return planInsert(s, cat, ps, scope)
	case *parser.UpdateStmt:
		// EX3-03 cut 1: preplanWithClause now carries the enclosing
		// statement's settings, so the CTE-body UPDATE prices under
		// them instead of the hard-wired defaults (B-12f's note).
		s, err := withUpdateDefaults(s, cat)
		if err != nil {
			return nil, err
		}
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
