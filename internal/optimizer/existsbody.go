package optimizer

import (
	"errors"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// simplifyExists is simplify_EXISTS_query (subselect.c): whether EXISTS finds
// a row does not depend on the select list, GROUP BY, DISTINCT, ORDER BY, WINDOW
// or a LIMIT of at least one row, so none of them is computed and
// `EXISTS (SELECT 1/0)` is true. A list of plain columns, `*` or constants stays
// as it is.
func simplifyExists(s *parser.SelectStmt, parent *resolveContext) (*parser.SelectStmt, error) {
	cat := parent.cat
	if s != nil && len(s.ValuesRows) == 1 && s.SetOp == nil && len(s.Targets) == 0 {
		c := *s
		c.ValuesRows = nil
		for _, e := range s.ValuesRows[0] {
			c.Targets = append(c.Targets, parser.ResTarget{Expr: e})
		}
		s = &c
	}
	if s == nil || s.SetOp != nil || s.SetOpOperand != nil || s.ValuesRows != nil ||
		s.GroupingSets != nil || s.Having != nil || s.Offset != nil || len(s.Locking) > 0 {
		return s, nil
	}
	if s.With != nil {
		for _, c := range s.With.CTEs {
			if c.DMLBody != nil {
				return s, nil
			}
		}
	}
	if s.Limit != nil {
		ctx := newResolveContext(nil, nil, parent.settings)
		ctx.cat, ctx.parent = cat, parent
		e, err := resolveLimit(s.Limit, ctx, cat, "LIMIT")
		if err != nil {
			return s, nil // planning the body reports it
		}
		if e, err = foldQualConstants(e, cat); err != nil {
			return s, nil
		}
		if _, null := e.(*NullConst); !null {
			if n, ok := constInt(e); !ok || n <= 0 {
				return s, nil
			}
		}
	}
	// The columns of a subquery may be computed when they are read.
	computed := s.With != nil || slices.ContainsFunc(s.From, func(rv parser.RangeVar) bool { return rv.Subquery != nil })
	for _, t := range s.Targets {
		switch t.Expr.(type) {
		case *parser.ColumnRef, *parser.StarExpr, *parser.IntegerConst, *parser.StringConst, *parser.NumericConst, *parser.BooleanConst, *parser.NullConst:
		default:
			computed = true
		}
	}
	if !computed && !s.Distinct && len(s.DistinctOn) == 0 && len(s.GroupBy) == 0 && len(s.OrderBy) == 0 && len(s.WindowClause) == 0 && s.Limit == nil {
		return s, nil
	}
	if needsWindowStage(s) || selectHasOwnAgg(s, cat) || mayNeedAggregateStage(&parser.SelectStmt{OrderBy: s.OrderBy, WindowClause: s.WindowClause}, cat) {
		return s, nil
	}
	for _, t := range s.Targets {
		if returnsSet(t.Expr, cat) {
			return s, nil
		}
	}
	for _, o := range s.OrderBy {
		if returnsSet(o.Expr, cat) {
			return s, nil
		}
	}
	for _, g := range s.GroupBy {
		if returnsSet(g, cat) {
			return s, nil
		}
	}
	// What is dropped has to be valid. Planning it also folds constants; an error
	// in a value (class 22) is not one of the statement.
	if _, err := planSelectWithParent(s, cat, parent, parent.settings, &rtableScope{}); err != nil {
		if pe := (*PlanError)(nil); !errors.As(err, &pe) || !strings.HasPrefix(pe.Code, "22") {
			return nil, err
		}
	}
	c := *s
	c.Distinct, c.DistinctOn, c.GroupBy, c.OrderBy, c.WindowClause, c.Limit, c.WithTies = false, nil, nil, nil, nil, nil, false
	if computed && !slices.ContainsFunc(s.Targets, func(t parser.ResTarget) bool { return castsLiteral(t.Expr) }) {
		c.Targets = []parser.ResTarget{{Expr: parser.NewIntegerConst(s.Pos(), 1)}}
	}
	return &c, nil
}

// castsLiteral reports a literal with a cast in e. Parse analysis converts it, so
// that 'x'::int is an error even where nothing computes it; here the executor
// does.
func castsLiteral(e parser.Expr) bool {
	switch x := e.(type) {
	case *parser.CastExpr:
		if _, lit := x.Operand.(*parser.StringConst); lit {
			switch strings.ToLower(x.Type.Name) {
			case "text", "varchar", "character varying":
				return false
			}
			return true
		}
		return castsLiteral(x.Operand)
	case *parser.BinaryOp:
		return castsLiteral(x.Left) || castsLiteral(x.Right)
	case *parser.UnaryOp:
		return castsLiteral(x.Operand)
	case *parser.FuncCall:
		return slices.ContainsFunc(x.Args, castsLiteral)
	}
	return false
}
