package optimizer

import (

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// planState is one top-level statement's planner dynamic scope (P0-E8).
//
// The planner used to keep this scope in package-level variables — planCTEs
// (the WITH list in scope), planParent (the outer resolveContext a nested
// sub-SELECT inherits) and the analyzer's outerScope — set on entry to a
// nested scope and restored on exit, on the assumption that one statement
// plans on one goroutine at a time. The postmaster runs one goroutine per
// connection and plans with no lock, so two sessions planning at once swapped
// each other's scope: session B's restore of planCTEs (back to nil) landed
// while session A was between registering its WITH list and resolving a
// reference to it, and A's `FROM x` fell through to the catalog — `relation
// "x" does not exist` on a valid `WITH x AS (...) SELECT ... FROM x`. Only a
// cold plan cache plans concurrently, so the failures were the first
// statements of a burst of new connections.
//
// PostgreSQL keeps this scope per query: p_ctenamespace and parentParseState
// on the ParseState (parse_cte.c, parse_node.h), and each backend is a process
// with its own globals. goopg now does the same. The state rides on the
// catalog every planning function already receives, wrapped once per
// top-level statement by withPlanState; re-entrant planning (a view body,
// EXPLAIN's inner statement, COPY (query)) passes the wrapped catalog and so
// shares its statement's state, exactly as it shared the globals.
//
// A global planning mutex was measured first and rejected: it serialises
// planning across sessions (pgbench -S, 32 clients on 16 cores: 58.7k → 16.2k
// tps).
type planState struct {
	// ctes is the WITH list in scope (formerly the package-level planCTEs):
	// nil when no WITH clause is in scope.
	ctes map[string]*plannedCTE
	// named are the transition tables of a trigger function, which ctes has too; the
	// analyzer and the check of privileges ask for them.
	named []catalog.NamedStore
	// declarations are the numbers that declaration has given in the text being
	// planned, lastDeclaration is the last one in the statement.
	declarations    map[*parser.CommonTableExpr]int
	lastDeclaration int
	// parent is the outer resolveContext the next nested sub-SELECT's
	// top-level context is seeded with (formerly planParent).
	parent *resolveContext
	// analyzerOuterScope is the analyzer's lexical-scope slot
	// (analyzer.OuterScopeCarrier) — formerly the analyzer's package-level
	// outerScope.
	analyzerOuterScope any
	// groupedRels keeps each scope's GROUP_AGG rel past its own planning,
	// keyed by the Aggregate createGroupingPaths wrote the winner onto
	// (M0146-0231). PG's set_subquery_pathlist reads the subquery's final
	// rel's whole pathlist; an enclosing join search reads this record to
	// offer a derived leaf the same surviving paths.
	groupedRels map[*Aggregate]groupedRelRecord
	// reducedFrom has the FROM list that reduceBodyJoins made another one of.
	reducedFrom map[*parser.FromExpr]*parser.FromExpr
	// depth is the number of planWithRtableSize calls in progress: the body of
	// a view is planned inside another statement.
	depth int
	// permsTaken says that statementPermissions ran for the statement.
	permsTaken bool
	unlocked   parser.Stmt // has no FOR UPDATE at any level, if set
	// params numbers the PARAM_EXEC slots of the statement.
	params paramAlloc
	// schemaOnly says the plan is made for its row type only (WithSchemaOnly).
	schemaOnly bool
	// analysisOnly says that only the errors of the analysis count (WithoutWrappers).
	analysisOnly bool

	// settings are the planner settings of the statement, for foreign-data
	// wrappers (FdwEnv).
	settings PlannerSettings
	// viewOwner is the role whose privileges apply to the tables of the view
	// body being planned (checkAsUser); viewOwnerSet is false outside a view
	// and in a security_invoker view.
	// noCasts says that userCasts has found the catalog without casts of users.
	noCasts bool
	// overCatalog says that a system catalog was in scope (noteCatalogs).
	overCatalog bool
	// uses records what the statement itself, not the views in it, calls (UsesOf).
	uses         *Uses
	viewOwner    uint32
	viewOwnerSet bool
	// viewBarrier is set inside a security_barrier view.
	viewBarrier bool
	// rowFunctions are the references that analyzeStmt makes calls of.
	rowFunctions map[columnRefKey]bool
	// foreignLeaves says that the statement has a ForeignScan, and fdwErr is
	// the first error of a wrapper: the join search cannot return it, its
	// caller falls back to another plan on any error.
	foreignLeaves bool
	// localFinal is a query whose ORDER BY and LIMIT stay here: build_minmax_path
	// asks no wrapper for upper paths.
	localFinal *parser.SelectStmt
	// virtualMembers says that a projection has virtualMember.
	virtualMembers bool
	fdwErr        error
	// catching says that planSelectWithSettings or planWithRtableSize, further up, makes
	// a wrapperFailed the error of its caller. Without it nobody may raise one.
	catching bool
	// hashedExists is set in planHashedExists, which drops errFullJoinConditions.
	hashedExists bool
	// overlap is the loop over relations of several servers that is running.
	overlap       *overlapping
	fdwMemo       map[any]any
	// draft is FdwEnv.Draft.
	draft *bool
	// change is the UPDATE or DELETE of a foreign table whose subplan is being
	// planned.
	change *foreignChange
	// lock is what locking clauses cover in the query level being planned, and
	// passLock what the level about to be planned inherits.
	lock     lockScope
	passLock inheritedLock
	// passMarks says that the level about to be planned is a subquery that
	// PostgreSQL pulls up into one that locks rows (lockScope.marks).
	passMarks bool
	// passGroup has the clauses themselves if that level is a join in
	// parentheses: its relations are those of this query.
	passGroup []*parser.LockingClause

	prune pruneState

	// regexes says that the statement has a regular expression (checkRegexes).
	regexes bool
	// collateClauses counts the COLLATE clauses that were resolved (checkCollations).
	collateClauses int

	// unshared says that the plan has the result or the body of a function of a user.
	unshared bool

	// schemas are the names with a schema in constants that parse analysis has made
	// values of a reg* type, in addition to parser.SchemaRefs.
	schemas []parser.ObjectName
	// perms are the relations of inlined functions.
	perms []RelPermission
	// inView is set inside the body of a view.
	inView bool

	// statement says that a whole statement is planned, not an expression that the
	// executor may keep for every user.
	statement bool
	inline    inlining
	// parallelUnsafe says that the statement calls a function that is PARALLEL UNSAFE.
	parallelUnsafe bool
	// indexFiles has what is known of the files of indexes.
	indexFiles map[*catalog.Index]indexFile
	// subqueryChecks are the conditions that a subquery in FROM has got from the
	// query above it, which still has them (pushWhereQualsIntoSubqueries).
	subqueryChecks map[*parser.SelectStmt][]pushedQual
	// values are planned sublinks that conditions moved into subqueries read as $-1,
	// $-2 (withoutValueSublinks).
	values []Expr
}

// inheritedLock is the strongest lock that the query levels further out ask for
// on all relations of a level.
type inheritedLock struct {
	strength LockStrength
	parsed   parser.LockStrength // the same in the clause
	wait     parser.LockWaitPolicy
	// filtered says that the level outside has a WHERE clause, which PostgreSQL
	// may use to reduce the outer joins of this one.
	filtered bool
	// marked says that the level outside locks the local relations itself, as it
	// does for a join in parentheses.
	marked bool
}

// lockScope has the locking clauses of a query level, and the strength with
// which those further out cover all of its relations (transformLockingClause
// recurses into subqueries and views).
type lockScope struct {
	inherited inheritedLock
	clauses   []*parser.LockingClause
	filtered  bool // the level has a WHERE clause
	// marks says that this is a pulled up sublink or subquery of a level that locks rows:
	// its tables are not locked, but have row marks.
	marks bool
}

// on is the strongest lock on the relation called name.
func (l lockScope) on(name string) LockStrength { return l.passTo(name).strength }

func (l lockScope) passTo(name string) inheritedLock {
	best := l.inherited
	for _, lc := range l.clauses {
		covers := len(lc.Targets) == 0
		for _, t := range lc.Targets {
			covers = covers || t == name
		}
		if s := lockStrengthFromParser(lc.Strength); covers && lockRank(s) > lockRank(best.strength) {
			best = inheritedLock{strength: s, parsed: lc.Strength, wait: lc.WaitPolicy}
		}
	}
	best.filtered = l.filtered || l.inherited.filtered
	return best
}

// hasForeignLeaves reports whether a scan of a foreign table was made so far.
func (st *planState) hasForeignLeaves() bool { return st != nil && st.foreignLeaves }

func (st *planState) schemaOnlyPlan() bool { return st != nil && st.schemaOnly }

// withoutWrappers says that foreign tables are planned without their wrappers.
func (st *planState) withoutWrappers() bool { return st != nil && (st.schemaOnly || st.analysisOnly) }

// groupedRelRecord is one scope's GROUP_AGG rel and the path that won it.
type groupedRelRecord struct {
	rel  *RelOptInfo
	best *Path
}

// recordGroupedRel files agg's GROUP_AGG rel on cat's statement; a no-op
// when cat carries no planState.
func recordGroupedRel(cat catalog.Catalog, agg *Aggregate, rel *RelOptInfo, best *Path) {
	st := planStateOf(cat)
	if st == nil || agg == nil || rel == nil {
		return
	}
	if st.groupedRels == nil {
		st.groupedRels = make(map[*Aggregate]groupedRelRecord)
	}
	st.groupedRels[agg] = groupedRelRecord{rel: rel, best: best}
}

// groupedRelOf is the record recordGroupedRel filed for agg, if any.
func groupedRelOf(cat catalog.Catalog, agg *Aggregate) (groupedRelRecord, bool) {
	st := planStateOf(cat)
	if st == nil || agg == nil {
		return groupedRelRecord{}, false
	}
	rec, ok := st.groupedRels[agg]
	return rec, ok
}

// stmtCatalog is the per-statement catalog wrapper that carries planState.
// Unwrap lets every wrapper-peeling helper (inMemoryCat, scanToggleDisabled)
// see through it, as they see through catalog.SearchPathCatalog.
type stmtCatalog struct {
	catalog.Catalog
	st *planState
}

func (c *stmtCatalog) Unwrap() catalog.Catalog { return c.Catalog }

// AnalyzerOuterScopeSlot implements analyzer.OuterScopeCarrier.
func (c *stmtCatalog) AnalyzerOuterScopeSlot() *any { return &c.st.analyzerOuterScope }

// NamedStore implements analyzer.NamedStores.
func (c *stmtCatalog) NamedStore(name string) *catalog.Table {
	for _, s := range c.st.named {
		if s.Name == name {
			return &catalog.Table{Name: name, Columns: s.Columns, Virtual: true}
		}
	}
	return nil
}

// withPlanState returns cat carrying a planState: cat itself when it (or a
// wrapper it sits under) already carries one — a re-entrant plan shares its
// statement's scope — else a fresh per-statement wrapper.
func withPlanState(cat catalog.Catalog) catalog.Catalog {
	if cat == nil || planStateOf(cat) != nil {
		return cat
	}
	st := &planState{}
	if sp := searchPathOf(cat); sp != nil && len(sp.Named) > 0 {
		st.named, st.ctes = sp.Named, namedStoreScope(sp.Named)
	}
	return &stmtCatalog{Catalog: cat, st: st}
}

// planStateOf finds the planState cat carries, peeling wrapper catalogs;
// nil when none does.
func planStateOf(cat catalog.Catalog) *planState {
	type unwrapper interface {
		Unwrap() catalog.Catalog
	}
	for i := 0; cat != nil && i < 16; i++ {
		if sc, ok := cat.(*stmtCatalog); ok {
			return sc.st
		}
		u, ok := cat.(unwrapper)
		if !ok {
			return nil
		}
		cat = u.Unwrap()
	}
	return nil
}

// plannedCTEsOf is the WITH list in scope for cat's statement (nil when
// none, or when cat carries no planState).
func plannedCTEsOf(cat catalog.Catalog) map[string]*plannedCTE {
	if st := planStateOf(cat); st != nil {
		return st.ctes
	}
	return nil
}

// planParentOf is the outer resolveContext for cat's statement.
func planParentOf(cat catalog.Catalog) *resolveContext {
	if st := planStateOf(cat); st != nil {
		return st.parent
	}
	return nil
}

// mustPlanState is planStateOf for the scope WRITERS (preplanWithClause,
// planRecursiveCTE, planSelectWithParent, planCTEReferenceAsSubquery). The
// exported entry points wrap their catalog (withPlanState), and so do the
// internal planning functions a caller can enter directly
// (planStmtWithSettings, planSelectWithSettings, planFromClause,
// planSelectWithParent) — idempotently, so a production call shares its
// statement's state and a direct one gets a single scope below it. A writer
// still without state is a path that bypassed all of them; a throwaway state
// keeps it planning with an empty scope.
func mustPlanState(cat catalog.Catalog) *planState {
	if st := planStateOf(cat); st != nil {
		return st
	}
	return &planState{}
}
