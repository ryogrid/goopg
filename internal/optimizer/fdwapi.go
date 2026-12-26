package optimizer

import (
	"errors"
	"fmt"
	"math"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/fdw"
)

// FdwPlanRoutine holds the planning callbacks of an FdwRoutine (fdwapi.h). The
// object that implements it also implements executor.FdwExecRoutine; it is
// registered in package fdw under the library and symbol of the handler
// function. Callbacks can run more than once for a relation, for plans that are
// then thrown away.
type FdwPlanRoutine interface {
	// GetForeignRelSize sets the rows, and if it can the width, of c.Rel. It
	// may keep its state in c.Private.
	GetForeignRelSize(c *FdwRelContext) error
	// GetForeignPaths adds at least one path with c.AddPath.
	GetForeignPaths(c *FdwRelContext) error
	// GetForeignPlan turns the chosen path into the scan's plan. What it
	// returns must not change afterwards.
	GetForeignPlan(c *FdwRelContext, best *Path) (*ForeignPlan, error)
}

// FdwSession is the session a statement with foreign tables is planned for.
// *executor.Context implements it; a wrapper that connects while planning
// asserts to that type to reach its connection cache.
type FdwSession interface {
	// FdwSetting reads a configuration parameter.
	FdwSetting(name string) (string, bool)
	// FdwUserOID is the role that accesses a relation: checkAsUser if a view
	// set one, or else the current user.
	FdwUserOID(checkAsUser uint32, set bool) uint32
}

// FdwEnv is what planning callbacks can use besides the relation.
type FdwEnv struct {
	Cat      catalog.Catalog
	Session  FdwSession
	Settings PlannerSettings
	// Draft is set while a subquery is planned that is likely to become a join, for which
	// this plan is not used. A wrapper estimates then without its server and sets *Draft, so
	// that the subquery is planned again if it stays one.
	Draft *bool
	// Memo is the wrapper's for as long as the statement is being planned.
	Memo map[any]any
}

// InMemory is the catalog the Get functions of foreign_get.go take.
func (e *FdwEnv) InMemory() *catalog.InMemory { return inMemoryCat(e.Cat) }

// FdwRelContext is a foreign base relation while it is being planned: the
// parts of PlannerInfo and RelOptInfo that belong to foreign tables.
type FdwRelContext struct {
	Env *FdwEnv
	Rel *RelOptInfo
	// Scan is the leaf: table, server, alias, range-table index, row mark and
	// user. Its output is the columns of the table, then ctid if Scan.CtidColumn,
	// then tableoid if Scan.TableoidColumn.
	Scan *ForeignScan
	// Offset is what the search's coordinates (QueryPathkeys) add to a column
	// index of the relation. Restrict is in the relation's own coordinates.
	Offset int
	// Restrict is baserestrictinfo: the conjuncts on this relation alone.
	Restrict []Expr
	// Needed is attr_needed: which output columns something above the relation
	// reads. As upstream, the wrapper adds what the quals it leaves to goopg
	// read (AddColumns); other columns may be returned as NULL.
	Needed []bool
	// read is Needed without the columns that are fetched only as a part of the
	// row's copy, or nil if that is the same.
	read []bool
	// joined are the columns that conditions of the join search on this and other
	// relations read. They are not all in the statement.
	joined []int
	// costing is set while the paths of a join are made: only later the target of
	// the whole query's join becomes the select list
	// (apply_scanjoin_target_to_paths).
	costing bool
	// QueryPathkeys is root->query_pathkeys.
	QueryPathkeys []PathKey
	// Pages and Tuples are relpages and reltuples; Tuples is -1 for a table
	// that was never analyzed.
	Pages  int64
	Tuples float64
	// Private is fdw_private of the relation.
	Private any

	// Join is set for a join and Upper for a grouping; then Scan describes the
	// output, and Restrict, Pages and Tuples are not used.
	Join  *FdwJoin
	Upper *FdwUpper

	search   *searchCtx // nil outside a join search
	wholeRow bool       // a copy of the row is needed: a row mark, an old row
	// columns are the coordinates of the output columns of a join.
	columns []int
	// joinNumber is the position of the join, if there is no search.
	joinNumber int
	// localPath computes a join here, for EvalPlanQual.
	localPath *Path
	// joinPath is localPath with the conditions that are also checked above it: they
	// stay below a Sort (postgresGetForeignPlan).
	joinPath *Path
}

// ForeignPlan is what GetForeignPlan decides about a ForeignScan.
type ForeignPlan struct {
	// LocalQuals are the conjuncts of Restrict to check after the scan.
	LocalQuals []Expr
	// LocalJoinQuals are the clauses of the path's FdwParamInfo to check
	// after the scan.
	LocalJoinQuals []Expr
	// FdwExprs are expressions the wrapper evaluates while it runs the scan.
	// Later passes rewrite them like any expression of the plan.
	FdwExprs []Expr
	// FdwPrivate is for the wrapper alone.
	FdwPrivate any
	// AsyncCapable is IsForeignPathAsyncCapable: the state that
	// BeginForeignScan returns is an executor.ForeignAsyncScanState.
	AsyncCapable bool
}

// ErrFdwSessionRequired says that a statement reads a foreign table and has to
// be planned again with a catalog from WithFdwSession.
var ErrFdwSessionRequired = errors.New("a foreign table can only be planned in a session")

// WithFdwSession returns cat for planning on behalf of sess, which the functions of
// users need too: they are inlined or evaluated with its rights and settings.
func WithFdwSession(cat catalog.Catalog, sess FdwSession) catalog.Catalog {
	if inMemoryCat(cat) == nil || sess == nil || fdwSessionOf(cat) == sess {
		return cat
	}
	if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
		cp := *sp
		cp.FdwSession = sess
		return &cp
	}
	return &fdwSessionCatalog{Catalog: cat, sess: sess}
}

// HasForeignServers reports whether any foreign server is defined.
func HasForeignServers(cat catalog.Catalog) bool {
	im := inMemoryCat(cat)
	return im != nil && im.HasForeignServers()
}

type fdwSessionCatalog struct {
	catalog.Catalog
	sess FdwSession
}

func (c *fdwSessionCatalog) Unwrap() catalog.Catalog { return c.Catalog }
func (c *fdwSessionCatalog) ForeignDataSession() any { return c.sess }

func fdwSessionOf(cat catalog.Catalog) FdwSession {
	for cat != nil {
		if c, ok := cat.(interface{ ForeignDataSession() any }); ok {
			if s, ok := c.ForeignDataSession().(FdwSession); ok {
				return s
			}
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			break
		}
		cat = u.Unwrap()
	}
	return nil
}

// ServerRoutine is GetFdwRoutineByServerId: the object registered for the
// handler function of the server's wrapper. It is an FdwPlanRoutine.
func ServerRoutine(im *catalog.InMemory, srv *catalog.ForeignServer) (FdwPlanRoutine, error) {
	w, ok := im.LookupForeignDataWrapper(srv.FdwName, srv.DBOid)
	if !ok || w == nil {
		return nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for foreign-data wrapper %q", srv.FdwName)}
	}
	if w.HandlerOID == 0 {
		return nil, &PlanError{Code: "55000", Message: fmt.Sprintf("foreign-data wrapper \"%s\" has no handler", w.Name)}
	}
	if fn := im.Routines().InDB(srv.DBOid).LookupByOID(w.HandlerOID); fn != nil {
		if r, ok := fdw.Lookup(fn.Probin, fn.Symbol()).(FdwPlanRoutine); ok {
			return r, nil
		}
	}
	return nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("foreign-data wrapper handler function %d did not return an FdwRoutine struct", w.HandlerOID)}
}

// AddPath is add_path.
func (c *FdwRelContext) AddPath(p *Path) { addPath(c.Rel, p, "foreign") }

// NewPath is create_foreignscan_path for a base relation. private is
// Path.FdwPrivate.
func (c *FdwRelContext) NewPath(rows, startup, total float64, pathkeys []PathKey, private any) *Path {
	return &Path{
		Kind:       PathForeign,
		Rel:        c.Rel,
		Rows:       rows,
		Cost:       Cost{Startup: startup, Total: total},
		Pathkeys:   pathkeys,
		FdwPrivate: private,
	}
}

// Selectivity is clauselist_selectivity for conjuncts in the relation's
// coordinates, or for a join in those of the join search.
func (c *FdwRelContext) Selectivity(clauses []Expr) float64 {
	if c.Join == nil {
		return clauseSelectivity(combineAnd(clauses), c.Scan)
	}
	sel := 1.0
	var single []Expr
	for _, e := range clauses {
		if c.search != nil { // a join of UPDATE or DELETE has none
			if joins := buildRestrictInfos([]Expr{e}, 0, c.search.itemSpans).all; len(joins) == 1 {
				sel *= c.search.joinClauseSelectivity(joins[0])
				continue
			}
		}
		single = append(single, e)
	}
	moved, err := c.allToOutput(single)
	if err != nil || len(moved) == 0 {
		return sel
	}
	return sel * clauseSelectivity(combineAnd(moved), c.Scan)
}

// QualCost is cost_qual_eval.
func (c *FdwRelContext) QualCost(clauses []Expr) (startup, perTuple float64) {
	s, p := conjunctsEvalOps(clauses)
	op := c.Env.Settings.CPUOperatorCost
	return s * op, p * op
}

// SetBaserelSizeEstimates is set_baserel_size_estimates: rows and width from
// Tuples and the selectivity of Restrict.
func (c *FdwRelContext) SetBaserelSizeEstimates() {
	c.Rel.Rows = clampRowEst(c.Tuples * c.Selectivity(c.Restrict))
	c.Rel.Width = max(c.NeededWidth(), 1)
}

// AddColumns marks the columns that exprs, in the relation's coordinates, read
// (pull_varattnos), those that a sublink reads too.
func AddColumns(exprs []Expr, columns []bool) {
	mark := func(i int) {
		if i >= 0 && i < len(columns) {
			columns[i] = true
		}
	}
	for _, e := range exprs {
		known := WalkExprHostScope(e, func(x Expr) {
			if cr, ok := x.(*ColumnRef); ok {
				mark(cr.Index)
			}
		})
		if known && exprHasSublinkPlan(e) {
			known = !sublinkReadsParams(e)
			walkSameScopeExprs(e, func(x Expr) {
				pad := 0
				if h := handleFor(x); h != nil {
					pad = h.pad // its references count from the first table of the join
				}
				outerRefEscapes(x, 0, func(o *OuterColumnRef, depth int) bool {
					if o.Level == depth {
						mark(o.Index - pad)
					}
					return false
				})
			})
		}
		if !known {
			for i := range columns {
				columns[i] = true
			}
			return
		}
	}
}

// sublinkReadsParams reports a sublink in e that reads parameters and does not say
// what they stand for. A lowered one does: its arguments are expressions of e.
func sublinkReadsParams(e Expr) (found bool) {
	walkForeignExpr(e, func(sub Expr) {
		if h := handleFor(sub); h != nil && len(h.params()) > 0 {
			return
		}
		var buf [4]exprSlot
		slots, _ := exprChildSlots(buf[:0], sub)
		for _, sl := range slots {
			switch {
			case sl.kind == slotInnerPlan && sl.plan != nil && *sl.plan != nil:
				found = found || planReadsParams(*sl.plan)
			case sl.kind == slotSubqRow && sl.row != nil && *sl.row != nil && (*sl.row).Plan != nil:
				found = found || planReadsParams((*sl.row).Plan)
			}
		}
	})
	return found
}

// rowHeaderWidth is MAXALIGN(SizeofHeapTupleHeader).
const rowHeaderWidth = 24

// identityWidth is the width of the rows that are read as one value and of the
// columns that only identify rows, besides a ctid that is a needed column.
func (c *FdwRelContext) identityWidth() int {
	switch {
	case c.Upper != nil:
		return 0
	case c.Join != nil:
		return c.Join.Outer.identityWidth() + c.Join.Inner.identityWidth()
	}
	width := 0
	copied, member := c.Scan.copiesRow(), c.Scan.member || c.Scan.tree != nil
	if copied && member && c.Scan.tree == nil {
		width = varlenaDefaultWidth // converted to the parent's row type
	} else if _, named := c.Scan.need.rowValue(c.Scan); copied || named {
		width = rowHeaderWidth + tableDataWidth(c.Scan.Table)
	}
	if member && (copied || c.Scan.tree != nil) {
		width += 4 + 6 // tableoid and ctid
	}
	return width
}

// NeededWidth is the width of the needed columns and of the copies of rows
// (set_rel_width).
func (c *FdwRelContext) NeededWidth() int {
	width := c.identityWidth()
	needed := c.Needed
	if c.read != nil {
		needed = c.read
	}
	for i, n := range needed {
		if !n {
			continue
		}
		w := 0
		if st := c.Scan.Table.Stats; st != nil && i < len(st.Columns) {
			w = int(st.Columns[i].AvgWidth + 0.5) // get_attavgwidth
		}
		if w <= 0 {
			w = typeWidth(c.Scan.schema[i].Type)
		}
		width += w
	}
	return width
}

// foreignRelStats is what get_relation_info leaves in rel->pages and
// rel->tuples: pg_class as it is, never the size of a file.
func foreignRelStats(tbl *catalog.Table) (pages int64, tuples float64) {
	if tbl.Stats == nil || !tbl.Stats.Analyzed && tbl.Stats.RowCount <= 0 {
		return 0, -1
	}
	return int64(tbl.Stats.Pages), float64(tbl.Stats.RowCount)
}

// foreignRowsGuess is the row count of a foreign table for estimates made
// before its wrapper is asked: reltuples, or what postgres_fdw assumes for a
// table never analyzed, ten pages of average tuples.
func foreignRowsGuess(tbl *catalog.Table) int64 {
	if _, tuples := foreignRelStats(tbl); tuples >= 0 {
		return int64(tuples)
	}
	return int64(math.Trunc(float64(10*blockSizeBytes) / float64(tableDataWidth(tbl)+24)))
}
