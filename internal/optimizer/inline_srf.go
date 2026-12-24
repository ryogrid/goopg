package optimizer

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// InlinedQuery is the single SELECT that is the body of a set-returning function.
type InlinedQuery struct {
	Query *parser.SelectStmt // with $n for the parameters
	Cat   catalog.Catalog    // to plan it with, nil without EXECUTE on the function
	// Params are the types of the parameters.
	Params []catalog.Type
	// Subst returns another tree with args in the place of the parameters.
	Subst func(args []parser.Expr) *parser.SelectStmt
}

// InlineQuery is InlineBody for a set-returning function. The executor registers it.
var InlineQuery func(cat catalog.Catalog, r *catalog.Routine) *InlinedQuery

// maxInlinedQueries bounds a function that has itself in FROM: without it the planner
// would not end.
const maxInlinedQueries = 100

// inlineSetReturning is inline_set_returning_function for the FROM items of s, which is
// not changed.
func inlineSetReturning(s *parser.SelectStmt, cat catalog.Catalog) (*parser.SelectStmt, error) {
	st := planStateOf(cat)
	if st == nil || !st.statement || st.schemaOnly || st.inView || InlineQuery == nil || cat.Routines() == nil ||
		st.lock.inherited.strength != 0 || st.lock.clauses != nil {
		return s, nil
	}
	if !slices.ContainsFunc(s.From, func(rv parser.RangeVar) bool { return rv.TableFunc != nil }) {
		return s, nil
	}
	out := s
	done := map[*parser.TableFuncRef]parser.RangeVar{}
	replace := func(rv *parser.RangeVar) error {
		if rv.TableFunc == nil {
			return nil
		}
		in, seen := done[rv.TableFunc]
		if !seen {
			var err error
			if in, err = inlineTableFunc(st, s, *rv, cat); err != nil {
				return err
			}
			done[rv.TableFunc] = in
		}
		*rv = in
		return nil
	}
	cp := *s
	cp.From = slices.Clone(s.From)
	cp.FromExprs = slices.Clone(s.FromExprs)
	for i := range cp.FromExprs {
		if err := replace(&cp.FromExprs[i].Base); err != nil {
			return nil, err
		}
		cp.FromExprs[i].Joins = slices.Clone(cp.FromExprs[i].Joins)
		for j := range cp.FromExprs[i].Joins {
			if err := replace(&cp.FromExprs[i].Joins[j].Right); err != nil {
				return nil, err
			}
		}
	}
	for i := range cp.From {
		if err := replace(&cp.From[i]); err != nil {
			return nil, err
		}
	}
	for _, in := range done {
		if in.Subquery != nil {
			out = &cp
		}
	}
	return out, nil
}

// inlineTableFunc returns the subquery that the function rv stands for, or rv. Beyond
// PostgreSQL's conditions, the arguments read no column: what the items to the left
// have is not known yet, and in the subquery the names could mean something else.
func inlineTableFunc(st *planState, s *parser.SelectStmt, rv parser.RangeVar, cat catalog.Catalog) (_ parser.RangeVar, err error) {
	tf := rv.TableFunc
	if tf.WithOrdinality || tf.RowsFuncs != nil || tf.ColDefs != nil || tf.Variadic || len(tf.ArgNames) > 0 || rv.OfTarget || rv.TableSample != nil ||
		parserExprHasNode(reflect.ValueOf(tf.Args), 0, func(x any) bool {
			switch x.(type) {
			case *parser.ColumnRef, *parser.StarExpr, *parser.SelectStmt:
				return true
			}
			return false
		}) {
		return rv, nil
	}
	c := parsefunc.NewCatalog(cat)
	if !c.HasUserRoutine(rv.Schema, tf.Name) {
		return rv, nil
	}
	bound, err := bindTableFunc(cat, rv.Schema, tf, tf.Name, tf.Args, nil, false, nil)
	if err != nil || bound == nil || bound.routine == nil || len(bound.args) != len(tf.Args) {
		return rv, nil // planning the function reports the error
	}
	r := bound.routine
	if r.Language != "sql" || r.IsProcedure || !r.ReturnsSet || r.Strict || r.Volatile != "i" && r.Volatile != "s" || r.SecurityDefiner ||
		len(r.Config) > 0 || len(r.BodyPath) > 0 || r.NumInputArgs() != len(tf.Args) || exprListHasVolatileBuiltin(bound.args, cat) ||
		st.inline.queries >= maxInlinedQueries {
		return rv, nil
	}
	if c.TypeOID(r.ReturnType) == voidOID {
		return rv, nil
	}
	body := InlineQuery(cat, r)
	if body == nil {
		return rv, nil
	}
	if body.Cat == nil {
		st.unshared = true
		return rv, nil
	}
	query, bodyCat := body.Query, body.Cat
	if len(query.Locking) > 0 || namesCTE(st, query) {
		return rv, nil
	}
	defer func() {
		if err != nil {
			err = InlineError(err, r)
		}
	}()
	plan, err := Plan(query, WithSchemaOnly(bodyCat))
	if err != nil {
		return rv, err
	}
	alias := rv.Alias
	if alias == "" {
		alias = strings.ToLower(tf.Name)
	}
	cols, have := userRoutineColumnSchema(cat, r, alias, rv.Columns), plan.Output()
	if len(rv.Columns) > len(cols) || len(have) != len(cols) || catalog.RoutineReturnsRow(cat, r) && usesWholeRow(s, alias) {
		return rv, nil
	}
	for i, col := range cols {
		want, got := c.TypeOID(col.Type), c.TypeOID(have[i].Type)
		if want == 0 || got != want || len(have[i].Type.Args) > 0 && !slices.Equal(have[i].Type.Args, col.Type.Args) || col.DeclaredTypeName != "" {
			return rv, nil // it needs a cast, or it says more than the function
		}
	}
	args := make([]parser.Expr, len(tf.Args))
	t := argTyper{c}
	for i, a := range tf.Args {
		want := c.TypeOID(body.Params[i])
		if want == 0 {
			return rv, nil
		}
		_, text := a.(*parser.StringConst)
		_, null := a.(*parser.NullConst)
		if args[i] = a; text || null || t.typeOf(bound.args[i]) != want {
			args[i] = parser.NewCastExpr(a.Pos(), a, parser.ObjectName{Name: c.GoopgTypeName(want)}, nil)
		}
	}
	sub := body.Subst(args)
	if sub == nil {
		return rv, nil
	}
	st.inline.queries++
	st.unshared = true
	perms, err := statementPermissions(query, bodyCat)
	if err != nil {
		return rv, err
	}
	st.perms = append(st.perms, perms...)
	refs := parser.SchemaRefs(query)
	st.schemas = append(st.schemas, refs...)
	if err := checkSchemaUsage(refs, cat); err != nil {
		return rv, err
	}

	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}
	in := rv
	in.TableFunc, in.Schema, in.Name, in.Alias, in.Lateral, in.Subquery = nil, "", "", alias, false, sub
	if !renameTargets(sub, names, cat) {
		in.Columns = names
	} else {
		in.Columns = nil
	}
	return in, nil
}

// renameTargets gives the output columns of s their names in s itself, which leaves it
// simple enough to be pulled up.
func renameTargets(s *parser.SelectStmt, names []string, cat catalog.Catalog) bool {
	if s.SetOp != nil || s.SetOpOperand != nil || len(s.ValuesRows) > 0 || len(s.OrderBy) > 0 || len(s.GroupBy) > 0 || len(s.DistinctOn) > 0 {
		return false
	}
	targets, ok := expandPullupBodyStars(s, cat)
	if !ok {
		return false
	}
	if targets == nil {
		targets = slices.Clone(s.Targets)
	}
	if len(targets) != len(names) {
		return false
	}
	for i := range targets {
		targets[i].Alias = names[i]
	}
	s.Targets = targets
	return true
}

// namesCTE reports whether a relation of query has the name of a WITH query of the
// statement around the function, which it must not see.
func namesCTE(st *planState, query *parser.SelectStmt) bool {
	if len(st.ctes) == 0 {
		return false
	}
	for name := range parser.BareNames(query) {
		if _, ok := st.ctes[strings.ToLower(name)]; ok {
			return true
		}
	}
	return false
}

// usesWholeRow reports whether s has the name of the relation where a column can stand:
// the row of a function has a type, that of a subquery has none.
func usesWholeRow(s *parser.SelectStmt, alias string) bool {
	return parserExprHasNode(reflect.ValueOf(s), 0, func(x any) bool {
		c, ok := x.(*parser.ColumnRef)
		return ok && c.Table == "" && strings.EqualFold(c.Column, alias)
	})
}
