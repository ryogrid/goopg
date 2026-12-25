package postgresfdw

import (
	"fmt"
	"math"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/fdw"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/rexpr"
)

// Port of the planning part of postgres_fdw.c. This file has base relations and
// what all relations share.

// Routine is the FdwRoutine postgres_fdw_handler returns.
type Routine struct{}

func init() { fdw.Register(moduleName, "postgres_fdw_handler", Routine{}) }

const (
	defaultFdwStartupCost = 100.0 // to start a remote query
	defaultFdwTupleCost   = 0.2   // to transfer a row, beyond cpu_tuple_cost
	// defaultFdwSortMultiplier is what a sort adds to the cost when there are no
	// remote estimates.
	defaultFdwSortMultiplier = 1.2
	defaultFetchSize         = 100
)

// scanSettings are the options of server and table that planning reads.
type scanSettings struct {
	useRemoteEstimate bool
	startupCost       float64
	tupleCost         float64
	fetchSize         int
	asyncCapable      bool
}

// relPrivate is PgFdwRelationInfo with the names of the C fields.
type relPrivate struct {
	scanSettings
	ctx    *executor.Context
	cat    *rexpr.Catalog
	scope  *rexpr.Scope
	rel    *RelInfo
	userID uint32
	conn   *optimizer.UserMapping // only for remote estimates

	// The restrictions checked here, as goopg's expressions.
	localConds     []optimizer.Expr
	localCondsSel  float64
	restrictOps    float64 // to evaluate all conditions, and
	localOps       float64 // localConds, in cpu_operator_cost
	restrictStart  float64 // once, for both: a hashed SubPlan
	localStart     float64
	rows           float64
	width          int
	startup, total float64

	// relName is relation_name, and for a join hidden are the relations inside
	// EXISTS, which nothing outside can refer to.
	relName *relName
	hidden  []int
	// remoteHaving are the conditions of HAVING that the server checks, as
	// goopg's expressions.
	remoteHaving []optimizer.Expr
	// target are the output columns of a join in the order of the query.
	target   []int
	rowMarks []rowMark

	// Costs without those of the transfer, for reuse; negative if unknown.
	retrievedRows        float64
	relStartup, relTotal float64
}

// applyOptions is apply_server_options and apply_table_options. The options
// were validated when they were set.
func (o *scanSettings) apply(ctx *executor.Context, opts []optimizer.ForeignOption, server bool) (extensions []uint32, err error) {
	for _, opt := range opts {
		switch opt.Name {
		case "use_remote_estimate":
			if o.useRemoteEstimate, err = optionBool(opt.Name, opt.Value); err != nil {
				return nil, err
			}
		case "fetch_size":
			if v, ok := parseInt(opt.Value); ok {
				o.fetchSize = v
			}
		case "async_capable":
			if o.asyncCapable, err = optionBool(opt.Name, opt.Value); err != nil {
				return nil, err
			}
		case "fdw_startup_cost":
			if v, ok := parseReal(opt.Value); ok && server {
				o.startupCost = v
			}
		case "fdw_tuple_cost":
			if v, ok := parseReal(opt.Value); ok && server {
				o.tupleCost = v
			}
		case "extensions":
			if server {
				if extensions, err = ExtractExtensionList(ctx, opt.Value, false); err != nil {
					return nil, err
				}
			}
		}
	}
	return extensions, nil
}

func newRelPrivate(c *optimizer.FdwRelContext) (*relPrivate, error) {
	ctx, ok := c.Env.Session.(*executor.Context)
	if !ok {
		return nil, internalError("postgres_fdw cannot plan outside a session")
	}
	p := &relPrivate{ctx: ctx, relStartup: -1, relTotal: -1, retrievedRows: -1, relName: &relName{}}
	p.scanSettings = scanSettings{startupCost: defaultFdwStartupCost, tupleCost: defaultFdwTupleCost, fetchSize: defaultFetchSize}
	server := &ServerInfo{}
	var err error
	if server.ShippableExtensions, err = p.apply(ctx, optimizer.ForeignOptions(c.Scan.Server.Options), true); err != nil {
		return nil, err
	}
	if len(server.ShippableExtensions) > 0 {
		server.ExtensionOf = extensionOf(ctx)
	}
	if _, err = p.apply(ctx, optimizer.ForeignOptions(c.Scan.Table.ForeignOptions), false); err != nil {
		return nil, err
	}
	p.userID = c.Env.Session.FdwUserOID(c.Scan.PrivilegeCheckRole, c.Scan.PrivilegeCheckRoleSet)

	p.rel = &RelInfo{Kind: BaseRel, Server: server, RTIndex: c.Scan.RTIndex, RelationIndex: c.Scan.RTIndex, Table: c.Scan.Table}
	if lock := lockStrengths[c.Scan.RowMark]; lock != LockNone {
		p.rel.RowMarks = map[int]LockStrength{c.Scan.RTIndex: lock}
	}
	p.cat = rexpr.NewCatalog(c.Env.Cat)
	p.scope = &rexpr.Scope{
		Catalog:    p.cat,
		Rels:       []rexpr.Rel{p.scopeRel(c, 0)},
		Settings:   ctx.FdwSetting,
		Now:        ctx.Now,
		ParamTypes: map[int]uint32{},
	}
	return p, nil
}

// scopeRel is the relation for expressions whose coordinates begin at offset.
func (p *relPrivate) scopeRel(c *optimizer.FdwRelContext, offset int) rexpr.Rel {
	return rexpr.Rel{RTIndex: c.Scan.RTIndex, Table: c.Scan.Table, Offset: offset, Ctid: c.Scan.CtidColumn, Tableoid: c.Scan.TableoidColumn}
}

var lockStrengths = map[optimizer.LockStrength]LockStrength{
	optimizer.LockStrengthForKeyShare:    LockForKeyShare,
	optimizer.LockStrengthForShare:       LockForShare,
	optimizer.LockStrengthForNoKeyUpdate: LockForNoKeyUpdate,
	optimizer.LockStrengthForUpdate:      LockForUpdate,
}

// GetForeignRelSize is postgresGetForeignRelSize.
func (Routine) GetForeignRelSize(c *optimizer.FdwRelContext) error {
	// PostgreSQL loads the library when it calls the handler.
	if ctx, ok := c.Env.Session.(*executor.Context); ok {
		if m, ok := extension.FindModule(moduleName); ok {
			ctx.LoadLibrary(m)
		}
	}
	p, err := newRelPrivate(c)
	if err != nil {
		return err
	}
	c.Private = p
	if p.useRemoteEstimate {
		// This checks that the user mapping exists before any use of it.
		if p.conn, err = p.serverUser(c); err != nil {
			return err
		}
		if draft := c.Env.Draft; draft != nil {
			*draft, p.useRemoteEstimate = true, false
		}
	}

	remote, local := p.classify(c)
	p.rel.RemoteConds = remote
	for _, i := range local {
		p.localConds = append(p.localConds, c.Restrict[i])
	}
	if err := p.setAttrsUsed(c); err != nil {
		return err
	}

	p.localCondsSel = 1
	if len(p.localConds) > 0 {
		p.localCondsSel = c.Selectivity(p.localConds)
	}

	if p.useRemoteEstimate {
		p.rows, p.width, p.startup, p.total, err = p.estimatePathCostSize(c, nil, pathExtra{})
		c.Rel.Rows, c.Rel.Width = p.rows, p.width
		return err
	}

	// Statistics of a table that was never analyzed are not used: ten pages is
	// what an ordinary table without statistics is taken for.
	if c.Tuples < 0 {
		c.Pages = 10
		c.Tuples = math.Trunc(10 * blockSize / float64(c.NeededWidth()+24))
	}
	c.SetBaserelSizeEstimates()
	p.rows, p.width, p.startup, p.total, err = p.estimatePathCostSize(c, nil, pathExtra{})
	return err
}

// setAttrsUsed collects the columns to fetch: those something above the scan
// reads, and those of the conditions checked here.
func (p *relPrivate) setAttrsUsed(c *optimizer.FdwRelContext) error {
	cols := append([]bool(nil), c.Needed...)
	optimizer.AddColumns(p.localConds, cols)
	if err := c.FetchedColumns(cols); err != nil {
		return err
	}
	p.rel.AttrsUsed = AttrSet{}
	table := c.Scan.Table.Columns
	for i, used := range cols {
		switch {
		case !used:
		case i < len(table):
			p.rel.AttrsUsed[table[i].Ordinal+1] = true
		case c.Scan.TableoidColumn && i == len(cols)-1: // known here
		default:
			p.rel.AttrsUsed[ctidAttNo] = true
		}
	}
	if (c.Scan.NeedCtid || c.Scan.MarkCtid) && !c.Scan.CtidColumn {
		p.rel.AttrsUsed[ctidAttNo] = true
	}
	return nil
}

// estimatePathCostSize is estimate_path_cost_size. joins are the clauses of a
// parameterized path, which only remote estimates allow.
func (p *relPrivate) estimatePathCostSize(c *optimizer.FdwRelContext, joins *joinConds, x pathExtra) (rows float64, width int, startup, total float64, err error) {
	ps := &c.Env.Settings
	if p.useRemoteEstimate && !x.limitOnly() {
		// A nil parameter list makes the deparser write placeholders.
		stmt, err := p.deparse(c, joins, x, nil)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		e, err := p.remoteEstimate(c, "EXPLAIN "+stmt.SQL)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		sel, ops := p.localCondsSel, p.localOps
		if joins != nil {
			sel *= joins.localSel
			ops += joins.localOps
		}
		total = e.total + ops*ps.CPUOperatorCost*e.rows
		e.startup += p.localStart
		if joins != nil {
			e.startup += joins.localStart
		}
		if joins == nil && x.plain() {
			p.retrievedRows, p.relStartup, p.relTotal = e.rows, e.startup, total
		}
		startup, total = p.addTransferCost(ps, e.startup, total, e.rows)
		return clampRowEst(e.rows * sel), e.width, startup, total, nil
	}
	if p.relStartup < 0 {
		switch p.rel.Kind {
		case BaseRel:
			// Back into an estimate of the number of retrieved rows. Just in
			// case this is nuts, clamp to at most the size of the table.
			p.retrievedRows = math.Min(clampRowEst(c.Rel.Rows/p.localCondsSel), c.Tuples)
			// Cost as though this were a sequential scan. It is in the local
			// costs of evaluating the conditions too, which is fine for a guess.
			qualPerTuple := p.restrictOps * ps.CPUOperatorCost
			p.relStartup = p.restrictStart
			p.relTotal = p.relStartup + ps.SeqPageCost*float64(c.Pages) + (ps.CPUTupleCost+qualPerTuple)*c.Tuples
		case JoinRel:
			p.joinCosts(c, ps)
		case UpperRel:
			p.groupingCosts(c, ps)
		}
	}
	rows, width = c.Rel.Rows, c.Rel.Width
	startup, total = p.relStartup, p.relTotal
	retrieved := p.retrievedRows
	switch {
	case len(x.sortKeys) == 0:
	case p.rel.Kind == UpperRel:
		startup, total = p.sortedGroupingCost(c, x, startup, total, retrieved, width)
	default:
		startup *= defaultFdwSortMultiplier
		total *= defaultFdwSortMultiplier
	}
	if x.limit != nil {
		rows, startup, total = x.limit.AdjustLimit(rows, startup, total)
		retrieved = rows
	}
	startup, total = p.addTransferCost(ps, startup, total, retrieved)
	// Nothing else accounts for the rows that a LIMIT here would fetch in vain.
	// Make sure that the server's is preferred if it is a useful one.
	if x.limit != nil && (!p.useRemoteEstimate || x.limitOnly()) {
		if n := x.limit.LimitTuples(); n > 0 && n < p.rows {
			total -= (total - startup) * 0.05 * (p.rows - n) / p.rows
		}
	}
	return rows, width, startup, total, nil
}

// addTransferCost adds the costs of connecting, of transferring the rows and of
// handling them here.
func (p *relPrivate) addTransferCost(ps *optimizer.PlannerSettings, startup, total, retrieved float64) (float64, float64) {
	return startup + p.startupCost, total + p.startupCost + p.tupleCost*retrieved + ps.CPUTupleCost*retrieved
}

func clampRowEst(rows float64) float64 {
	switch {
	case rows > 1e100 || math.IsNaN(rows):
		return 1e100
	case rows <= 1:
		return 1
	}
	return math.RoundToEven(rows)
}

// pathExtra is what a path does on the server besides the relation itself.
type pathExtra struct {
	sortKeys []SortKey
	// finalSort says that sortKeys are the query's ORDER BY after a grouping or
	// before LIMIT; they can be none if no key makes a difference.
	finalSort bool
	// limit is set for the query's LIMIT and OFFSET.
	limit                   *optimizer.FdwFinal
	limitCount, limitOffset rexpr.Node
}

// limitOnly says that a remote EXPLAIN is not worth it: the costs of the
// relation are known already.
func (x *pathExtra) limitOnly() bool { return x.limit != nil && !x.finalSort }

func (x *pathExtra) plain() bool { return x.limit == nil && !x.finalSort && len(x.sortKeys) == 0 }

// pathPrivate is Path.FdwPrivate.
type pathPrivate struct {
	pathExtra
	joins *joinConds
}

// GetForeignPaths is postgresGetForeignPaths.
func (Routine) GetForeignPaths(c *optimizer.FdwRelContext) error {
	p := c.Private.(*relPrivate)
	c.AddPath(c.NewPath(p.rows, p.startup, p.total, nil, &pathPrivate{}))
	if err := p.addSortedPaths(c); err != nil {
		return err
	}
	// Without remote estimates there is no way to know whether a join clause
	// would be worth sending.
	if !p.useRemoteEstimate {
		return nil
	}
	return p.addParamPaths(c)
}

// addSortedPaths is add_paths_with_pathkeys_for_rel.
func (p *relPrivate) addSortedPaths(c *optimizer.FdwRelContext) error {
	for _, keys := range p.usefulPathkeys(c) {
		rows, _, startup, total, err := p.estimatePathCostSize(c, nil, pathExtra{sortKeys: keys.remote})
		if err != nil {
			return err
		}
		c.AddPath(c.NewPath(rows, startup, total, keys.local, &pathPrivate{pathExtra: pathExtra{sortKeys: keys.remote}}))
	}
	return nil
}

// sortOrder is a list of path keys, and the ORDER BY that makes it.
type sortOrder struct {
	local  []optimizer.PathKey
	remote []SortKey
}

// usefulPathkeys is get_useful_pathkeys_for_relation. Sorting on the server is
// always worth considering for the order the query needs, but only if it takes
// care of all of it.
func (p *relPrivate) usefulPathkeys(c *optimizer.FdwRelContext) []sortOrder {
	var out []sortOrder
	if len(c.QueryPathkeys) > 0 {
		if remote, ok := p.remoteSortKeys(c, c.QueryPathkeys, false); ok {
			out = append(out, sortOrder{c.QueryPathkeys, remote})
		}
	}
	// An order for a merge join is more speculative, and a wrong choice might
	// hurt quite a bit. Each one costs a round trip, so only single keys.
	if !p.useRemoteEstimate {
		return out
	}
	merge, sorted, outer := c.MergeKeys(func(k optimizer.PathKey) bool {
		_, ok := p.remoteSortKeys(c, []optimizer.PathKey{k}, true)
		return ok
	})
	for i, k := range merge {
		keys := []optimizer.PathKey{k}
		if remote, ok := p.remoteSortKeys(c, sorted[i:i+1], outer[i]); ok && len(remote) > 0 {
			out = append(out, sortOrder{keys, remote})
		}
	}
	return out
}

// remoteSortKeys translates path keys, which are in the coordinates of the join
// search. A key whose column can have only one value is left out, as in
// PostgreSQL's canonical path keys, except with constants.
func (p *relPrivate) remoteSortKeys(c *optimizer.FdwRelContext, keys []optimizer.PathKey, constants bool) ([]SortKey, bool) {
	scope := *p.scope
	if c.Join == nil {
		scope.Rels = []rexpr.Rel{p.scopeRel(c, c.Offset)}
	}
	var out []SortKey
	for _, k := range keys {
		n, reason := scope.Resolve(optimizer.SortOperand(k.Expr))
		if _, isConst := n.(*rexpr.Const); isConst && reason == "" {
			continue // what a member of UNION ALL has for the column
		}
		if reason != "" || !p.hasVar(n) || containVolatileFunctions(p.cat, n) {
			return nil, false
		}
		op, family, ok := p.sortOperator(k, n)
		if !ok || !IsForeignSortKey(p.cat, p.rel, n, family) {
			return nil, false
		}
		if !constants && p.isConstant(n) || slices.ContainsFunc(out, func(o SortKey) bool { return rexpr.Equal(o.Expr, n) }) {
			continue
		}
		out = append(out, SortKey{Expr: n, SortOp: op, NullsFirst: k.NullsFirst})
	}
	return out, true
}

// sortOperator returns the operator of a pathkey and its operator family.
func (p *relPrivate) sortOperator(k optimizer.PathKey, n rexpr.Node) (op, family uint32, ok bool) {
	if u, ok := k.Expr.(*optimizer.SortUsing); ok {
		return u.Op, u.Family, true
	}
	lt, _, gt, ok := p.cat.SortOperators(n.Type())
	if !k.SortAsc {
		lt = gt
	}
	return lt, btreeFamily, ok
}

// btreeFamily stands for the operator family of a default sort order. Only
// built-in ones are known here, and which it is does not matter then.
const btreeFamily = 1976 // integer_ops

// isConstant reports whether a restriction equates n with a constant.
func (p *relPrivate) isConstant(n rexpr.Node) bool {
	conds := p.rel.RemoteConds
	if p.rel.JoinType == JoinInner || p.rel.JoinType == JoinSemi {
		conds = slices.Concat(conds, p.rel.JoinClauses)
	}
	return slices.ContainsFunc(conds, func(r rexpr.Node) bool {
		op := p.mergeClause(r)
		return op != nil && (rexpr.Equal(op.Args[0], n) && !p.hasVar(op.Args[1]) || rexpr.Equal(op.Args[1], n) && !p.hasVar(op.Args[0]))
	})
}

// scanPrivate is ForeignScan.FdwPrivate.
type scanPrivate struct {
	sql            string
	retrievedAttrs []int
	fetchSize      int
	paramTypes     []catalog.Type // of FdwExprs

	// What PlanDirectModify needs to make another statement of the scan: the
	// relation, and its conditions in the order they are sent.
	rel         *relPrivate
	remoteConds []rexpr.Node

	relations *relName // of a join or an upper relation
	rowMarks  []rowMark
	// rowCopies are the range table indexes of the relations whose rows the
	// wholeRowAttNo in retrievedAttrs stand for, in the same order.
	rowCopies []int
	// rowColumns are the columns that take the fields of these rows, if the query
	// uses the row itself.
	rowColumns map[int][]int
}

const wholeRowAttNo = 0 // InvalidAttrNumber

// deparse writes the query of a path. The query for the remote EXPLAIN has the
// conditions of a base relation in another order than the one that runs.
func (p *relPrivate) deparse(c *optimizer.FdwRelContext, joins *joinConds, x pathExtra, params *Params) (SelectStmt, error) {
	conds, rel := p.rel.RemoteConds, p.rel
	var tlist []rexpr.TargetEntry
	if p.rel.Kind == UpperRel {
		tlist = p.rel.GroupedTlist
	} else if p.rel.Kind == BaseRel {
		// The join clauses come first, before the stable sort by cost.
		conds = slices.Concat(joins.sent(), conds)
		if params != nil {
			conds = orderQuals(p.cat, conds)
		}
	} else {
		var err error
		if tlist, err = p.joinTarget(c); err != nil {
			return SelectStmt{}, err
		}
	}
	if x.limit != nil {
		limited := *rel
		limited.LimitCount, limited.LimitOffset = x.limitCount, x.limitOffset
		rel = &limited
	}
	return DeparseSelectStmtForRel(p.cat, rel, tlist, conds, x.sortKeys, x.limit != nil, params)
}

// GetForeignPlan is postgresGetForeignPlan.
func (Routine) GetForeignPlan(c *optimizer.FdwRelContext, best *optimizer.Path) (*optimizer.ForeignPlan, error) {
	p := c.Private.(*relPrivate)
	pp := best.FdwPrivate.(*pathPrivate)
	params := &Params{}
	stmt, err := p.deparse(c, pp.joins, pp.pathExtra, params)
	if err != nil {
		return nil, err
	}
	priv := &scanPrivate{sql: stmt.SQL, retrievedAttrs: stmt.RetrievedAttrs, fetchSize: p.fetchSize, rel: p}
	if p.rel.Kind == BaseRel {
		priv.remoteConds = orderQuals(p.cat, slices.Concat(pp.joins.sent(), p.rel.RemoteConds))
	}
	if p.rel.Kind == UpperRel {
		priv.relations = p.relName
	} else if p.rel.Kind == JoinRel {
		priv.relations = p.relName
		priv.retrievedAttrs, priv.rowMarks = nil, p.rowMarks
		for _, i := range p.target {
			if i < 0 {
				for _, r := range c.RowValues() {
					if r.Rel.Scan.RTIndex == -i {
						if priv.rowColumns == nil {
							priv.rowColumns = map[int][]int{}
						}
						priv.rowColumns[-i] = r.Columns
					}
				}
				priv.rowCopies = append(priv.rowCopies, -i)
				i = wholeRowAttNo - 1
			}
			priv.retrievedAttrs = append(priv.retrievedAttrs, i+1)
		}
	}
	plan := &optimizer.ForeignPlan{LocalQuals: p.localConds, FdwPrivate: priv, AsyncCapable: p.asyncCapable}
	if pp.joins != nil {
		plan.LocalJoinQuals = pp.joins.local
	}
	if plan.FdwExprs, priv.paramTypes, err = p.paramExprs(params); err != nil {
		return nil, err
	}
	return plan, nil
}

// paramExprs returns the expressions that supply the parameters of a remote
// statement, and the types they are written as.
func (p *relPrivate) paramExprs(params *Params) (exprs []optimizer.Expr, types []catalog.Type, err error) {
	for _, n := range params.List {
		var src optimizer.Expr
		switch x := n.(type) {
		case *rexpr.Var:
			src = x.Source
		case *rexpr.Param:
			src = x.Source
		}
		if src == nil {
			return nil, nil, internalError("a remote parameter has no expression")
		}
		exprs = append(exprs, src)
		types = append(types, p.paramType(src, n.Type()))
	}
	return exprs, types, nil
}

// paramType is the type whose output function writes a parameter.
func (p *relPrivate) paramType(e optimizer.Expr, oid uint32) catalog.Type {
	if oid >= parsefunc.FirstGenbkiObjectID {
		return optimizer.ExprType(e)
	}
	if t := p.cat.Type(oid); t != nil && t.Elem != 0 && t.Len == -1 {
		return catalog.Type{Name: catalog.OIDToTypeName(t.Elem), IsArray: true}
	}
	return catalog.Type{Name: catalog.OIDToTypeName(oid)}
}

// extensionOf is getExtensionOfObject.
func extensionOf(ctx *executor.Context) func(class, oid uint32) uint32 {
	known := map[[2]uint32]uint32{}
	return func(class, oid uint32) uint32 {
		k := [2]uint32{class, oid}
		ext, ok := known[k]
		if !ok {
			ext = executor.ExtensionOfObject(ctx, class, oid)
			known[k] = ext
		}
		return ext
	}
}

// ExplainForeignScan is postgresExplainForeignScan.
func (Routine) ExplainForeignScan(scan *optimizer.ForeignScan, es *executor.ForeignExplain) error {
	var sql string
	switch priv := scan.FdwPrivate.(type) {
	case *scanPrivate:
		sql = priv.sql
		if priv.relations != nil {
			es.Text("Relations", priv.relations.text(scan, es))
		}
	case *directPrivate:
		sql = priv.sql
	default:
		return fmt.Errorf("the scan was not planned by postgres_fdw")
	}
	if es.Verbose {
		es.Text("Remote SQL", sql)
	}
	return nil
}
