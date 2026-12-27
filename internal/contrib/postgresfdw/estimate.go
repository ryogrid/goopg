package postgresfdw

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/rexpr"
)

// Port of the parts of postgres_fdw.c that need use_remote_estimate.

func (p *relPrivate) serverUser(c *optimizer.FdwRelContext) (*optimizer.UserMapping, error) {
	return optimizer.GetUserMapping(c.Env.InMemory(), p.userID, c.Scan.Server.OID)
}

type remoteCosts struct {
	startup, total, rows float64
	width                int
}

type estimateKey struct {
	mapping uint32
	sql     string
}

// remoteEstimate is get_remote_estimate. goopg can plan a relation more than
// once in a statement; the answer is kept for that.
func (p *relPrivate) remoteEstimate(c *optimizer.FdwRelContext, sql string) (remoteCosts, error) {
	key := estimateKey{p.conn.OID, sql}
	if e, ok := c.Env.Memo[key]; ok {
		return e.(remoteCosts), nil
	}
	conn, err := getConnection(p.ctx, p.conn, false, true)
	if err != nil {
		return remoteCosts{}, err
	}
	if begin := conn.PendingAreq; begin != nil {
		c.Env.Wait()
		made, ok := begin.(*pendingConnect)
		ok = ok && conn.PendingAreq == begin
		if err := conn.ProcessPending(p.ctx); err != nil {
			return remoteCosts{}, err
		}
		if ok {
			made.entry.unasked = true
		}
	}
	// Also one that was made before, for an estimate that did not count.
	for _, e := range existingCache(p.ctx).entries {
		if e.umid == p.conn.OID && e.unasked {
			c.Env.Reached(func(reached bool) { e.unasked = e.unasked && !reached })
		}
	}
	if conn.SendQuery(sql) != nil {
		return remoteCosts{}, conn.ReportError(nil, sql)
	}
	req := &pendingEstimate{conn: conn, sql: sql}
	conn.PendingAreq = req
	c.Env.Wait()
	if err := req.Process(p.ctx); err != nil {
		return remoteCosts{}, err
	}
	line := string(req.res.Value(0, 0))
	e, ok := parseEstimate(line)
	if !ok {
		return remoteCosts{}, internalError("could not interpret EXPLAIN output: \"%s\"", line)
	}
	if c.Env.Memo != nil {
		c.Env.Memo[key] = e
	}
	return e, nil
}

// PlanningWaitsFor implements optimizer.FdwWaitRoutine.
func (Routine) PlanningWaitsFor(scan *optimizer.ForeignScan) any {
	o := scanSettings{}
	for _, opts := range [][]string{scan.Server.Options, scan.Table.ForeignOptions} {
		for _, opt := range optimizer.ForeignOptions(opts) {
			if opt.Name == "use_remote_estimate" {
				// GetForeignRelSize reports a bad value.
				o.useRemoteEstimate, _ = optionBool(opt.Name, opt.Value)
			}
		}
	}
	if !o.useRemoteEstimate {
		return nil
	}
	return scan.Server.OID
}

// pendingEstimate is an EXPLAIN as RemoteConn.PendingAreq: while its server answers,
// the planner asks the others (FdwEnv.Wait).
type pendingEstimate struct {
	conn *RemoteConn
	sql  string
	// The answer once it is read, by whoever needed the connection.
	res *client.Result
	err error
}

// Process implements PendingRequest.
func (p *pendingEstimate) Process(ctx *executor.Context) error { return p.end(stmtContext(ctx)) }

func (p *pendingEstimate) end(ctx context.Context) error {
	if p.res != nil || p.err != nil {
		return p.err
	}
	res, err := p.conn.lastResult(ctx)
	if err != nil {
		return err // cancelled; the abort reads the answer
	}
	p.conn.PendingAreq = nil
	if res == nil || res.Status != client.TuplesOK || res.NumRows() == 0 {
		p.err = p.conn.ReportError(res, p.sql)
	}
	p.res = res
	return p.err
}

// parseEstimate reads the numbers of the topmost plan node. The last
// parenthesis is the one, since the line can have others.
func parseEstimate(line string) (e remoteCosts, ok bool) {
	i := strings.LastIndexByte(line, '(')
	if i < 0 {
		return e, false
	}
	rest, ok := strings.CutPrefix(line[i:], "(cost=")
	if !ok {
		return e, false
	}
	var fields [4]float64
	for i, sep := range []string{"..", " rows=", " width=", ")"} {
		num, after, found := strings.Cut(rest, sep)
		v, err := strconv.ParseFloat(num, 64)
		if !found || err != nil {
			return e, false
		}
		fields[i], rest = v, after
	}
	return remoteCosts{fields[0], fields[1], fields[2], int(fields[3])}, true
}

// joinConds are the clauses of a parameterized path, split like the
// restrictions (classifyConditions).
type joinConds struct {
	remote   []rexpr.Node
	local    []optimizer.Expr
	localSel float64
	localOps float64
	// localStart is their cost before the first row.
	localStart float64
}

func (j *joinConds) sent() []rexpr.Node {
	if j == nil {
		return nil
	}
	return j.remote
}

// joinScope resolves join clauses. The tables of other relations have indexes
// that no foreign scan has.
func (p *relPrivate) joinScope(c *optimizer.FdwRelContext) *rexpr.Scope {
	scope := *p.scope
	scope.Rels = []rexpr.Rel{p.scopeRel(c, c.Offset)}
	for i, r := range c.OuterRels() {
		scope.Rels = append(scope.Rels, rexpr.Rel{RTIndex: -1 - i, Table: r.Table, Offset: r.Offset})
	}
	scope.JoinScope = true
	return &scope
}

// joinClause resolves a clause; nil means that it has to be checked here.
func (p *relPrivate) joinClause(scope *rexpr.Scope, jc optimizer.FdwJoinClause) []rexpr.Node {
	nodes, reason := scope.ResolveQual(jc.Expr)
	if reason != "" || slices.ContainsFunc(nodes, func(n rexpr.Node) bool { return !IsForeignExpr(p.cat, p.rel, n) }) {
		return nil
	}
	return nodes
}

// addParamPaths adds a path for each set of outer relations that supplies a
// value for a join clause the server can check.
func (p *relPrivate) addParamPaths(c *optimizer.FdwRelContext) error {
	scope := p.joinScope(c)
	useful := func(jc optimizer.FdwJoinClause) bool { return p.joinClause(scope, jc) != nil }
	for _, info := range c.ParamInfos(useful) {
		joins := &joinConds{localSel: 1}
		var local []optimizer.FdwJoinClause
		for _, jc := range info.Clauses {
			if nodes := p.joinClause(scope, jc); nodes != nil {
				joins.remote = append(joins.remote, nodes...)
				continue
			}
			local = append(local, jc)
			joins.local = append(joins.local, jc.Expr)
			start, cost := c.QualCost([]optimizer.Expr{jc.Expr})
			joins.localStart += start
			if unit := c.Env.Settings.CPUOperatorCost; unit > 0 {
				joins.localOps += cost / unit
			}
		}
		joins.localSel = c.JoinSelectivity(local)
		rows, _, startup, total, err := p.estimatePathCostSize(c, joins, pathExtra{})
		if err != nil {
			return err
		}
		c.AddPath(c.NewParamPath(info, rows, startup, total, &pathPrivate{joins: joins}))
	}
	return nil
}
