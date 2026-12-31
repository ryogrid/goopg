package postmaster

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/misc"
)

// planSource is what CachedPlanSource (plancache.c) knows of the plans of one
// prepared statement. Generic plans themselves are in the cache of the server.
type planSource struct {
	// tree is the parsed statement until it is planned, which rewrites it.
	tree parser.Stmt
	// paramRows is that of analyzedStmt: such a statement needs no custom plan.
	paramRows                 bool
	customPlans, genericPlans int64
	totalCustomCost           float64
	genericCost               float64
	genericCosted             bool
}

// parse returns the tree of the statement, whose text is query, for one use.
func (p *planSource) parse(query string) ([]parser.Stmt, error) {
	if tree := p.tree; tree != nil {
		p.tree = nil
		return []parser.Stmt{tree}, nil
	}
	return parser.Parse(query)
}

// planOptions are the cursor options that force the choice.
type planOptions uint8

const (
	planCustom planOptions = 1 << iota
	planGeneric
)

// wantsCustom is choose_custom_plan.
func (p *planSource) wantsCustom(params int, mode string, opts planOptions) bool {
	switch {
	case params == 0, mode == "force_generic_plan":
		return false
	case mode == "force_custom_plan":
		return true
	case opts&planGeneric != 0:
		return false
	case opts&planCustom != 0:
		return true
	case p.customPlans < 5:
		return true
	}
	// Without a generic plan yet the generic one is tried.
	return p.genericCosted && p.genericCost >= p.totalCustomCost/float64(p.customPlans)
}

// plannedStmt is a plan with the size of its range table.
type plannedStmt struct {
	node      optimizer.Node
	relations int
	cached    bool // a generic plan made before
}

// get is GetCachedPlan: plan makes a plan with the values of the parameters or
// without them.
func (p *planSource) get(params int, mode string, opts planOptions, cpuOperatorCost float64, plan func(custom bool) (plannedStmt, error)) (optimizer.Node, error) {
	custom := p.wantsCustom(params, mode, opts)
	if !custom {
		s, err := plan(false)
		if err != nil {
			return nil, err
		}
		if !s.cached || !p.genericCosted {
			p.genericCost, p.genericCosted = optimizer.CachedPlanCost(s.node, -1, cpuOperatorCost), true
		}
		// A generic plan that loses is not executed.
		if custom = p.wantsCustom(params, mode, opts); !custom {
			p.genericPlans++
			return s.node, nil
		}
	}
	s, err := plan(true)
	if err != nil {
		return nil, err
	}
	p.totalCustomCost += optimizer.CachedPlanCost(s.node, s.relations, cpuOperatorCost)
	p.customPlans++
	return s.node, nil
}

// planExecute plans the statement of an EXECUTE. The planning catalog of ctx is
// that of the plan chosen, if it has to be made again.
func (s *Server) planExecute(ctx *executor.Context, sess *misc.SessionRegistry, stmt parser.Stmt, src *planSource) (optimizer.Node, error) {
	cat, settings := ctx.PlanCatalog, ctxPlannerSettings(ctx)
	return src.get(len(ctx.Params), planCacheMode(sess), 0, settings.CPUOperatorCost, func(custom bool) (plannedStmt, error) {
		ctx.PlanCatalog = cat
		if custom {
			ctx.PlanCatalog = executor.WithParamValues(ctx, cat)
		}
		node, relations, err := optimizer.PlanWithCost(stmt, ctxPlanCatalog(ctx, s.cfg.Catalog), settings)
		if err != nil {
			return plannedStmt{}, err
		}
		return plannedStmt{node: applyParallelPostPass(ctxApplyParallelPostPass(node, ctx), sess, ctx), relations: relations}, nil
	})
}

// planExtended plans the statement of an Execute with parameters. custom reports a
// plan for these values only, rels are the relations of a plan from the cache.
func (s *Server) planExtended(ctx *executor.Context, sess *misc.SessionRegistry, stmt parser.Stmt, query, key string, epoch uint64, mode string, src *planSource, cat catalog.Catalog) (node optimizer.Node, rels []optimizer.PlanRelation, custom bool, err error) {
	settings := sessionPlannerSettings(sess).WithContext(ctx.Ctx)
	spent := false
	plan := func(withValues bool) (plannedStmt, error) {
		if spent { // planning rewrites the tree
			stmts, err := parser.Parse(query)
			if err != nil {
				return plannedStmt{}, err
			}
			stmt = stmts[0]
		}
		spent = true
		c := cat
		if custom = withValues; custom {
			c = executor.WithParamValues(ctx, cat)
		}
		n, relations, err := optimizer.PlanWithCost(stmt, optimizer.WithFdwSession(c, ctx), settings)
		return plannedStmt{node: n, relations: relations}, err
	}
	switch stmt.(type) {
	case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
	default: // a utility statement plans its query itself, with the values
		p, err := plan(true)
		return p.node, nil, true, err
	}
	caching := s.pc != nil && !sessionTempInheritanceActive(s.cfg.Catalog) && !partitionDetachPending(s.cfg.Catalog) && !inheritanceChangePending(s.cfg.Catalog)
	if caching && mode != "force_custom_plan" && (src.paramRows || s.pc.isValueFree(key)) {
		p, err := plan(false)
		if err != nil {
			return nil, nil, false, err
		}
		if optimizer.PlanIgnoresValues(p.node) && planCacheIsCacheable(p.node) {
			src.genericPlans++
			s.pc.Put(key, p.node, epoch) // a bulk INSERT may never come again
			return p.node, nil, false, nil
		}
	}
	node, err = src.get(len(ctx.Params), mode, 0, settings.CPUOperatorCost, func(withValues bool) (plannedStmt, error) {
		if !withValues && caching {
			if e, ok := s.pc.lookup(key); ok {
				custom, rels, ctx.PlanTotal = false, e.rels, e.total
				return plannedStmt{node: e.node, cached: true}, nil
			}
		}
		rels = nil
		p, err := plan(withValues)
		if err != nil {
			return p, err
		}
		if caching && withValues && optimizer.PlanIgnoresValues(p.node) && planCacheIsCacheable(p.node) {
			s.pc.markValueFree(key)
		} else if caching && !withValues && planCacheIsCacheable(p.node) {
			s.pc.store(key, p.node, epoch)
		}
		return p, nil
	})
	return node, rels, custom, err
}

func planCacheMode(sess *misc.SessionRegistry) string {
	if sess == nil {
		return ""
	}
	_, mode, _ := sess.Get("plan_cache_mode")
	return mode
}
