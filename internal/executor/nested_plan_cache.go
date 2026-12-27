package executor

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// catalogGeneration moves with every statement that changes the catalog or the
// statistics. ExclusiveLockEpoch moves only when others may see the change.
var catalogGeneration atomic.Uint64

// CatalogChanged makes the plans of the statements in SQL functions outdated.
func CatalogChanged() { catalogGeneration.Add(1) }

// beginCatalogChange is called when a statement starts to change the catalog, and what
// it returns at the end.
func beginCatalogChange(ctx *Context) func() {
	if p := ctx.SessionPlans; p != nil {
		p.changingCatalog.Add(1)
	}
	return func() {
		catalogGeneration.Add(1)
		if p := ctx.SessionPlans; p != nil {
			p.changingCatalog.Add(-1)
		}
	}
}

// nestedPlan is the CachedPlanSource (plancache.c) of a statement in the body of a
// function: the generic plan and what choose_custom_plan needs. Several calls can use
// it at once, in the workers of a query and if the function calls itself.
type nestedPlan struct {
	mu          sync.Mutex
	generic     *genericPlan
	genericCost float64 // 0 if not known
	customPlans int
	customCost  float64
	private     bool // the plan cannot be kept
}

// genericPlan is a plan with what it was made for. It is not changed any more.
type genericPlan struct {
	node              optimizer.Node
	rels              []optimizer.PlanRelation
	epoch, generation uint64
	path              []string // nil: the function has a path of its own
	user, role        string
}

func (g *genericPlan) valid(ctx *Context, path []string) bool {
	return g != nil && g.epoch == ExclusiveLockEpoch() && g.generation == catalogGeneration.Load() &&
		g.user == ctx.SecurityDefinerUser && g.role == ctx.NonSuperuserRole && slices.Equal(g.path, path)
}

// choose is choose_custom_plan. It returns the generic plan too, if there is one.
func (p *nestedPlan) choose(ctx *Context) (custom bool, _ *genericPlan) {
	mode := ""
	if ctx.GetSetting != nil {
		mode, _ = ctx.GetSetting("plan_cache_mode")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case len(ctx.Params) == 0 || strings.EqualFold(mode, "force_generic_plan"):
	case p.private || p.customPlans < 5 || strings.EqualFold(mode, "force_custom_plan"):
		custom = true
	default:
		custom = p.genericCost > 0 && p.genericCost >= p.customCost/float64(p.customPlans)
	}
	return custom, p.generic
}

// plan is GetCachedPlan. stmt gives the statement for one planning, which rewrites it,
// and finish completes a plan that was made. ctx must be the function call's own.
func (p *nestedPlan) plan(ctx *Context, stmt func() (parser.Stmt, error), finish func(optimizer.Node) (optimizer.Node, error)) (optimizer.Node, error) {
	if err := ctx.takeSnapshot(); err != nil {
		return nil, err
	}
	relations := 0
	plan := func(custom bool) func() (optimizer.Node, error) {
		return func() (optimizer.Node, error) {
			s, err := stmt()
			if err != nil {
				return nil, err
			}
			cat := ctxPlanCatalog(ctx)
			if custom {
				cat = WithParamValues(ctx, cat)
			}
			node, size, err := planWithRelations(ctx, s, cat)
			if err != nil {
				return nil, err
			}
			relations = size
			return finish(node)
		}
	}
	custom, g := p.choose(ctx)
	if !custom {
		var path []string
		if sp, ok := ctxPlanCatalogBase(ctx).(*catalog.SearchPathCatalog); ok && !sp.Resolved && sp.GetSchemas != nil {
			path = sp.GetSchemas()
		}
		if g.valid(ctx, path) && !plansVary(ctx) {
			return lockCachedPlan(ctx, g, plan(false))
		}
		g = &genericPlan{epoch: ExclusiveLockEpoch(), generation: catalogGeneration.Load(), path: slices.Clone(path),
			user: ctx.SecurityDefinerUser, role: ctx.NonSuperuserRole}
		node, err := planLocked(ctx, plan(false))
		if err != nil {
			return nil, err
		}
		private := optimizer.HasForeignScan(node)
		if !private && !plansVary(ctx) {
			g.node, g.rels = node, append([]optimizer.PlanRelation{}, optimizer.PlanRelations(node)...) // not nil
		} else {
			g = nil
		}
		p.mu.Lock()
		p.generic, p.private = g, private
		p.genericCost = optimizer.CachedPlanCost(node, -1, cpuOperatorCost(ctx))
		p.mu.Unlock()
		// A generic plan that loses is not executed.
		if custom, _ = p.choose(ctx); !custom {
			return node, nil
		}
	}
	node, err := planLocked(ctx, plan(true))
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.customPlans++
	p.customCost += optimizer.CachedPlanCost(node, relations, cpuOperatorCost(ctx))
	p.mu.Unlock()
	return node, nil
}

// plansVary reports that a plan can be wrong for another snapshot, or because a
// statement of this session is changing the catalog.
func plansVary(ctx *Context) bool {
	if ctx.SessionPlans == nil || ctx.SessionPlans.changingCatalog.Load() > 0 {
		return true
	}
	im, ok := ctx.Catalog.(*catalog.InMemory)
	return !ok || im.HasPendingPartitionDetach() || im.HasPendingInheritanceChange() || im.IndexesHeldBack()
}

func cpuOperatorCost(ctx *Context) float64 {
	if ctx.PlannerSettings != nil {
		return ctx.PlannerSettings().CPUOperatorCost
	}
	return optimizer.DefaultPlannerSettings().CPUOperatorCost
}

// lockCachedPlan is AcquireExecutorLocks for g, which was made at another time than that
// of ctx.LockEpoch.
func lockCachedPlan(ctx *Context, g *genericPlan, replan func() (optimizer.Node, error)) (optimizer.Node, error) {
	refresh := snapshotRefresh(ctx)
	if ctx.LockEpoch != g.epoch {
		if err := refresh(); err != nil {
			return nil, err
		}
		ctx.LockEpoch = g.epoch
	}
	return LockPlan(ctx, g.node, g.rels, refresh, replan)
}

// sqlBody is the body of an SQL routine for one call (SQLFunctionCache).
type sqlBody struct {
	routine *catalog.Routine
	names   []string // of the parameters
	fn      *sqlFunction
	trees   []parser.Stmt // not planned yet
}

// sqlFunction is what the calls of an SQL routine in a session have in common
// (SQLFunctionHashEntry).
type sqlFunction struct {
	body    string
	queries []sqlQuery
}

type sqlQuery struct {
	nestedPlan
	keep, changes bool
}

// maxSQLFunctions limits SessionPlans.functions.
const maxSQLFunctions = 1000

// SessionPlans are the plans that a connection keeps for the SQL functions it has called.
type SessionPlans struct {
	mu        sync.Mutex
	functions map[string]*sqlFunction
	// changingCatalog is above 0 while a statement changes the catalog.
	changingCatalog atomic.Int32
}

// newSQLBody parses the body of r, or finds what an earlier call has kept. use tells
// apart ways to complete the plans, "" if they are made for this call only.
func newSQLBody(ctx *Context, r *catalog.Routine, names []string, use string) (*sqlBody, error) {
	b := &sqlBody{routine: r, names: names}
	key, cache := "", (*SessionPlans)(nil)
	if ctx != nil && ctx.SessionPlans != nil && use != "" {
		if key = sqlFunctionKey(r, use); key != "" {
			cache = ctx.SessionPlans
			cache.mu.Lock()
			b.fn = cache.functions[key]
			cache.mu.Unlock()
			if b.fn != nil && b.fn.body == r.Body {
				return b, nil
			}
		}
	}
	if err := b.parse(); err != nil {
		return nil, err
	}
	b.fn = &sqlFunction{body: r.Body, queries: make([]sqlQuery, len(b.trees))}
	for i, t := range b.trees {
		q := &b.fn.queries[i]
		q.changes = ChangesRows(t)
		switch t.(type) {
		case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
			q.keep = cache != nil
		}
	}
	if cache != nil {
		cache.mu.Lock()
		if cache.functions == nil || len(cache.functions) >= maxSQLFunctions {
			cache.functions = map[string]*sqlFunction{}
		}
		cache.functions[key] = b.fn
		cache.mu.Unlock()
	}
	return b, nil
}

// sqlFunctionKey names r with its types, "" if the plans depend on the fields of a record.
func sqlFunctionKey(r *catalog.Routine, use string) string {
	if r.OID == 0 {
		return ""
	}
	key := make([]byte, 0, 64)
	key = append(strconv.AppendUint(key, uint64(r.OID), 10), use...)
	add := func(t catalog.Type) bool {
		key = append(append(key, 0), t.Name...)
		if t.IsArray {
			key = append(key, '[')
		}
		for _, a := range t.Args {
			key = strconv.AppendInt(append(key, ','), a, 10)
		}
		if t.RowTypeOID != 0 {
			key = strconv.AppendUint(append(key, ':'), uint64(t.RowTypeOID), 10)
		}
		return !strings.HasPrefix(t.Name, "any") && !strings.HasPrefix(t.Name, "record")
	}
	for _, t := range r.ArgTypes {
		if !add(t) {
			return ""
		}
	}
	add(r.ReturnType)
	return string(key)
}

func (b *sqlBody) parse() (err error) {
	b.trees, err = parser.Parse(b.routine.Body)
	return err
}

func (b *sqlBody) len() int { return len(b.fn.queries) }

// changesRows is ChangesRows for statement i.
func (b *sqlBody) changesRows(i int) bool { return b.fn.queries[i].changes }

// plan plans statement i for the call child. finish completes a plan, if set.
func (b *sqlBody) plan(child *Context, i int, finish func(optimizer.Node) (optimizer.Node, error)) (optimizer.Node, error) {
	stmt := func() (parser.Stmt, error) {
		if b.trees == nil || b.trees[i] == nil {
			if err := b.parse(); err != nil {
				return nil, err
			}
		}
		t := b.trees[i]
		b.trees[i] = nil
		return bindSQLFuncParams(child, t, b.routine.Name, b.names), nil
	}
	if finish == nil {
		finish = func(n optimizer.Node) (optimizer.Node, error) { return n, nil }
	}
	// What is kept by the nodes of the plan is of one execution.
	child.InitPlanValues, child.CorrSubqHashMaps, child.MultiAssignSubqCache = nil, nil, nil
	child.begunScans, child.directTargets, child.workTables = nil, nil, nil
	child.SharedHashBuilds, child.ParallelHashBuilds, child.PartialAggStates = nil, nil, nil
	if q := &b.fn.queries[i]; q.keep {
		return q.plan(child, stmt, finish)
	}
	t, err := stmt()
	if err != nil {
		return nil, err
	}
	node, err := planNested(child, t)
	if err != nil {
		return nil, err
	}
	return finish(node)
}
