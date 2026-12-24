package postmaster

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/utils/misc"
)

// planChoice decides between a custom and a generic plan for a prepared statement, as
// plancache.c does. It belongs to the statement of one session; the generic plan of a
// statement of the extended protocol is in the shared cache.
type planChoice struct {
	mu                  sync.Mutex
	nparams             int
	genericCost         float64 // -1: not known
	totalCustomCost     float64
	numCustom, numPlans int64 // numPlans counts the generic ones
	stmt                parser.Stmt
}

// hasPlannedCost: goopg does not cost UPDATE, DELETE and MERGE.
func hasPlannedCost(n optimizer.Node) bool {
	if x, ok := n.(*optimizer.Explain); ok {
		n = x.Child
	}
	switch n.(type) {
	case *optimizer.Update, *optimizer.Delete, *optimizer.Merge:
		return false
	}
	return true
}

func newPlanChoice(nparams int) *planChoice { return &planChoice{nparams: nparams, genericCost: -1} }

func planCacheMode(sess *misc.SessionRegistry) string {
	if sess == nil {
		return ""
	}
	_, mode, _ := sess.Get("plan_cache_mode")
	return strings.ToLower(mode)
}

// custom is choose_custom_plan.
func (c *planChoice) custom(mode string) bool {
	switch {
	case c.nparams == 0:
		return false
	case mode == "force_generic_plan":
		return false
	case mode == "force_custom_plan":
		return true
	case c.numCustom < 5:
		return true
	}
	return c.genericCost >= c.totalCustomCost/float64(c.numCustom)
}

// plan is GetCachedPlan. matter tells whether the values make a difference to the
// plan, for a statement without a cost to compare.
func (c *planChoice) plan(mode string, settings optimizer.PlannerSettings, matter func() bool, generic, custom func() (optimizer.Node, error)) (optimizer.Node, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cost := func(n optimizer.Node, planning bool) float64 {
		return optimizer.CachedPlanCost(n, executor.PlanTotalCost(n), planning, settings)
	}
	if !c.custom(mode) {
		n, err := generic()
		if err != nil {
			return nil, err
		}
		if c.nparams > 0 {
			c.genericCost = cost(n, false)
			if !hasPlannedCost(n) && matter() {
				c.genericCost = math.Inf(1)
			}
		}
		if !c.custom(mode) {
			c.numPlans++
			return n, nil
		}
	}
	n, err := custom()
	if err != nil {
		return nil, err
	}
	c.totalCustomCost += cost(n, true)
	c.numCustom++
	return n, nil
}

// noteShared counts an execution of a statement whose shared generic plan is used
// without asking.
func (c *planChoice) noteShared(mode string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nparams > 0 && mode != "force_generic_plan" && (c.numCustom < 5 || mode == "force_custom_plan") {
		c.numCustom++
	} else {
		c.numPlans++
	}
}

func (c *planChoice) counts() (generic, custom int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.numPlans, c.numCustom
}

// parsed parses the statement once; planning leaves the tree as it is, except where a
// cursor's position is put into it.
func (c *planChoice) parsed(query string) ([]parser.Stmt, bool, error) {
	if c != nil && c.stmt != nil {
		return []parser.Stmt{c.stmt}, false, nil
	}
	stmts, move, err := parseWithMove(query)
	if c != nil && err == nil && len(stmts) == 1 && analyzableStmt(stmts[0]) == stmts[0] && !isCurrentOfDML(stmts[0]) {
		c.stmt = stmts[0]
	}
	return stmts, move, err
}

// prepared returns the function that makes the plan of an execution. shared, if not
// nil, keeps the generic plan of a statement whose values matter.
func (c *planChoice) prepared(ectx *executor.Context, sess *misc.SessionRegistry, stmt parser.Stmt, sql string, shared func(plan func() (optimizer.Node, error)) (optimizer.Node, error)) func(catalog.Catalog, func(catalog.Catalog) (optimizer.Node, error)) (optimizer.Node, error) {
	values := func(cat catalog.Catalog) catalog.Catalog {
		return optimizer.WithParamValues(cat, executor.ParamValues(ectx, cat))
	}
	if _, ok := stmt.(*parser.ExplainStmt); ok {
		// A utility statement plans its query itself, with the values.
		return func(cat catalog.Catalog, plan func(catalog.Catalog) (optimizer.Node, error)) (optimizer.Node, error) {
			return plan(values(cat))
		}
	}
	var again func(catalog.Catalog) catalog.Catalog // a plan that is out of date is made once more
	return func(cat catalog.Catalog, plan func(catalog.Catalog) (optimizer.Node, error)) (optimizer.Node, error) {
		if again != nil {
			return plan(again(cat))
		}
		return c.plan(planCacheMode(sess), ctxPlannerSettings(ectx),
			func() bool { return shared != nil || !valuesDoNotMatter(stmt, sql, cat) },
			func() (optimizer.Node, error) {
				again = func(cat catalog.Catalog) catalog.Catalog { return cat }
				if shared != nil {
					return shared(func() (optimizer.Node, error) { return plan(cat) })
				}
				return plan(cat)
			},
			func() (optimizer.Node, error) {
				again = values
				return plan(again(cat))
			})
	}
}

// valuesDoNotMatter reports a statement whose plan is the same for all values of its
// parameters, so that sessions share it whatever choose_custom_plan says: it reads or
// changes one plain table, and each $n is either compared with a column of a unique
// index of which all columns are given, or a value to return or to store.
func valuesDoNotMatter(stmt parser.Stmt, query string, cat catalog.Catalog) bool {
	var target parser.RangeVar
	var where parser.Expr
	var values []parser.Expr
	lists := func(l []parser.ResTarget) {
		for _, t := range l {
			values = append(values, t.Expr)
		}
	}
	switch x := stmt.(type) {
	case *parser.SelectStmt:
		if x.With != nil || x.SetOp != nil || x.SetOpOperand != nil || len(x.From) != 1 || x.ValuesRows != nil {
			return false
		}
		target, where = x.From[0], x.Where
		lists(x.Targets)
	case *parser.InsertStmt:
		if x.With != nil || x.Select != nil || x.OnConflict != nil {
			return false
		}
		target = x.Target
		for _, row := range x.Rows {
			values = append(values, row...)
		}
		lists(x.Returning)
	case *parser.UpdateStmt:
		if x.With != nil || len(x.From) > 0 || x.CurrentOf != "" {
			return false
		}
		target, where = x.Target, x.Where
		for _, a := range x.Set {
			values = append(values, a.Expr)
		}
		lists(x.Returning)
	case *parser.DeleteStmt:
		if x.With != nil || len(x.Using) > 0 || x.CurrentOf != "" {
			return false
		}
		target, where = x.Target, x.Where
		lists(x.Returning)
	default:
		return false
	}
	if target.Subquery != nil || target.Name == "" {
		return false
	}
	tbl, found := cat.LookupTable(parser.ObjectName{Schema: target.Schema, Name: target.Name})
	if !found || tbl.ForeignServerName != "" || tbl.PartitionMethod != "" {
		return false
	}
	if im, ok := executor.UnderlyingInMemory(cat); !ok || len(im.InheritanceChildren(tbl.OID, catalog.NamespaceDBOid(tbl.DBOid))) > 0 {
		return false
	}
	known := 0
	for _, e := range values {
		n, ok := countParams(reflect.ValueOf(e))
		if !ok {
			return false
		}
		known += n
	}
	types := parsefunc.NewCatalog(cat)
	var given []string
	var conjuncts func(e parser.Expr)
	conjuncts = func(e parser.Expr) {
		b, ok := e.(*parser.BinaryOp)
		if !ok {
			return
		}
		if b.Op == parser.OpAnd {
			conjuncts(b.Left)
			conjuncts(b.Right)
			return
		}
		col, isCol := b.Left.(*parser.ColumnRef)
		p, isParam := b.Right.(*parser.ParamRef)
		if !isCol {
			col, isCol = b.Right.(*parser.ColumnRef)
			p, isParam = b.Left.(*parser.ParamRef)
		}
		if b.Op != parser.OpEq || !isCol || !isParam {
			return
		}
		c, ok := cat.LookupColumn(tbl, col.Column)
		if ok && types.TypeOID(c.Type) != 0 && types.TypeOID(c.Type) == types.TypeOID(optimizer.DeclaredParamType(cat, p.Number)) {
			given = append(given, strings.ToLower(c.Name))
			known++
		}
	}
	conjuncts(where)
	if known != countParamRefs(query) {
		return false
	}
	return len(given) == 0 || slices.ContainsFunc(cat.IndexesOnTable(tbl), func(i *catalog.Index) bool {
		return i.Unique && i.IsImmediate() && !i.HasPredicate && len(i.Columns) > 0 &&
			!slices.ContainsFunc(i.Columns, func(c string) bool { return c == "" || !slices.Contains(given, strings.ToLower(c)) })
	})
}

// countParams counts the parameters in an expression; ok is false if it has a
// subquery.
func countParams(v reflect.Value) (n int, ok bool) {
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface:
		if v.IsNil() {
			return 0, true
		}
		switch v.Interface().(type) {
		case *parser.ParamRef:
			return 1, true
		case *parser.SelectStmt:
			return 0, false
		}
		return countParams(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				m, ok := countParams(v.Field(i))
				if !ok {
					return 0, false
				}
				n += m
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			m, ok := countParams(v.Index(i))
			if !ok {
				return 0, false
			}
			n += m
		}
	}
	return n, true
}

// countParamRefs counts the $n in the text of a statement.
func countParamRefs(query string) int {
	count := 0
	for i := 0; i < len(query); i++ {
		if end := skipQuoted(query, i); end > i {
			i = end - 1
		} else if query[i] == '$' && (i == 0 || !isIdentByte(query[i-1])) && i+1 < len(query) && query[i+1] >= '0' && query[i+1] <= '9' {
			count++
		}
	}
	return count
}
