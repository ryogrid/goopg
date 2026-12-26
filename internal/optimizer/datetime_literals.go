package optimizer

import (
	"strings"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// CanonicalDateTimeLiteral reads a date, time, timetz, timestamp or
// timestamptz literal under the settings and returns the
// text its output function prints, which reads back as the same value in any
// session. The executor registers it; false leaves the literal unchanged. at is the
// value (TypedStringLit.CachedTime) if fixed, that is if no session reads the text
// as another one.
var CanonicalDateTimeLiteral func(typ, value string, settings PlannerSettings) (text string, at time.Time, fixed, ok bool)

// canonicalizeDateTimeLiterals fixes every date/time literal of a plan when
// the statement is planned. PG converts such a literal into a Const during
// parse analysis, so a prepared statement keeps the session TimeZone it was
// prepared under, and EXPLAIN prints the converted value. Literals naming the
// current time (now, today, tomorrow, yesterday) are left to run time: goopg's
// plan cache reuses a plan across statements, where PG parses again. For a
// prepared statement and a view LiteralClock has the time that they mean.
func canonicalizeDateTimeLiterals(n Node, settings PlannerSettings) {
	if n != nil {
		canonicalizeLiterals(settings, func(visit func(Expr)) { walkStatementExprs(n, visit) })
	}
}

// CanonicalizeExprLiterals is canonicalizeDateTimeLiterals for an expression
// outside of a plan.
func CanonicalizeExprLiterals(e Expr, settings PlannerSettings) {
	canonicalizeLiterals(settings, func(visit func(Expr)) { WalkExprDeep(e, visit) })
}

// WalkStatementExprs visits the expressions of a plan, also of one that changes
// data.
func WalkStatementExprs(n Node, visit func(Expr)) { walkStatementExprs(n, visit) }

// WalkExprDeep visits e and what is below it, in subqueries too.
func WalkExprDeep(e Expr, visit func(Expr)) {
	walkExprTreeDeep(e, 0, func(e Expr, _ int) { visit(e) })
}

func canonicalizeLiterals(settings PlannerSettings, walk func(visit func(Expr))) {
	if CanonicalDateTimeLiteral == nil {
		return
	}
	fix := func(typ string, value *string) (at time.Time, fixed bool) {
		if typ == "interval" {
			*value = settings.pinInterval(*value)
			return at, false
		}
		if !castTargetTakesStringLiteral(typ) || settings.LiteralClock.IsZero() && namesCurrentTime(*value) {
			return at, false
		}
		text, at, fixed, ok := CanonicalDateTimeLiteral(typ, *value, settings)
		if ok {
			*value = text
		}
		return at, ok && fixed
	}
	done := map[*TypedStringLit]bool{}
	walk(func(e Expr) {
		if b, ok := e.(*BinaryOp); ok && isDateTimeComparison(b.Op) {
			// An untyped literal compared with a date/time operand takes the
			// operand's type, as coerce_type does during parse analysis.
			typeLiteral(&b.Left, b.Right, settings, done)
			typeLiteral(&b.Right, b.Left, settings, done)
			return
		}
		if lit, ok := e.(*TypedStringLit); ok && !lit.CacheValid && !done[lit] {
			done[lit] = true
			lit.CachedTime, lit.CacheValid = fix(lit.Type, &lit.Value)
			return
		}
		if c, ok := e.(*CastExpr); ok && isUntypedSource(c.SourceType) {
			if sc, ok := c.Operand.(*StringConst); ok {
				fix(c.TargetType, &sc.Value)
			}
		}
	})
}

// readLiteralSettings takes the settings that the meaning of a literal depends on from
// the session cat belongs to, if it knows one.
func (s *PlannerSettings) readLiteralSettings(cat catalog.Catalog) {
	for cat != nil {
		if sp, ok := cat.(*catalog.SearchPathCatalog); ok && sp.Settings != nil {
			for name, dst := range map[string]*string{"timezone": &s.TimeZone, "datestyle": &s.DateStyle,
				"timezone_abbreviations": &s.TimezoneAbbreviations, "intervalstyle": &s.IntervalStyle} {
				if v, ok := sp.Settings(name); ok {
					*dst = v
				}
			}
			return
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return
		}
		cat = u.Unwrap()
	}
}

// isUntypedSource tells whether a cast of a string literal is one of a literal without
// a type. An explicit cast says text there.
func isUntypedSource(name string) bool {
	return name == "" || name == UnknownTypeName || name == "text"
}

// walkStatementExprs is WalkPlanExprsDeep that also visits the expressions of INSERT,
// UPDATE, DELETE and MERGE.
func walkStatementExprs(n Node, fn func(Expr)) {
	nodes := func(ns ...Node) {
		for _, c := range ns {
			if c != nil {
				walkStatementExprs(c, fn)
			}
		}
	}
	exprs := func(es ...Expr) {
		for _, e := range es {
			if e != nil {
				walkExprTreeDeep(e, 0, func(e Expr, _ int) { fn(e) })
			}
		}
	}
	switch x := n.(type) {
	case *Explain:
		nodes(x.Child)
	case *CTEDMLPrefix:
		nodes(x.DMls...)
		nodes(x.Body)
	case *Insert:
		nodes(x.Source)
		exprs(x.Returning...)
		if c := x.OnConflict; c != nil {
			exprs(c.UpdateSet...)
			exprs(c.UpdateWhere)
		}
	case *Update:
		nodes(x.Child)
		nodes(x.FromScans...)
		exprs(x.Set...)
		exprs(x.FromPred)
		exprs(x.Returning...)
	case *Delete:
		nodes(x.Child)
		nodes(x.UsingScans...)
		exprs(x.UsingPred)
		exprs(x.Returning...)
	case *Merge:
		nodes(x.Source)
		exprs(x.On)
		exprs(x.Returning...)
		for _, c := range x.Clauses {
			exprs(c.Condition)
			exprs(c.UpdateSet...)
			exprs(c.InsertExprs...)
		}
	default:
		WalkPlanExprsDeep(n, fn)
	}
}

// typeLiteral replaces *side, a string literal, with a literal of other's
// date/time type holding the canonical text.
func typeLiteral(side *Expr, other Expr, settings PlannerSettings, done map[*TypedStringLit]bool) {
	sc, ok := (*side).(*StringConst)
	if !ok {
		return
	}
	t := exprType(other)
	if t.IsArray {
		return
	}
	typ := commonTypeCanonical(t.Name)
	if typ == "interval" {
		sc.Value = settings.pinInterval(sc.Value)
		return
	}
	if !castTargetTakesStringLiteral(typ) {
		return
	}
	if settings.LiteralClock.IsZero() && namesCurrentTime(sc.Value) {
		// Typed as the operand, as coerce_type types it, but the value is
		// still read at run time (see canonicalizeDateTimeLiterals).
		// M0149-0001h1a81.
		lit := &TypedStringLit{pos: sc.Pos(), Type: typ, Value: sc.Value}
		done[lit] = true
		*side = lit
		return
	}
	if text, at, fixed, ok := CanonicalDateTimeLiteral(typ, sc.Value, settings); ok {
		lit := &TypedStringLit{pos: sc.Pos(), Type: typ, Value: text, CachedTime: at, CacheValid: fixed}
		done[lit] = true
		*side = lit
	}
}

// pinInterval writes out the signs of an interval that IntervalStyle supplies.
func (s PlannerSettings) pinInterval(value string) string {
	if s.IntervalStyle == "" {
		return value
	}
	return parser.PinIntervalBody(value, strings.EqualFold(s.IntervalStyle, "sql_standard"))
}

func namesCurrentTime(value string) bool {
	v := strings.ToLower(value)
	// allballs is a constant (00:00:00), read like any other literal.
	for _, w := range []string{"now", "today", "tomorrow", "yesterday"} {
		if strings.Contains(v, w) {
			return true
		}
	}
	return false
}

func isDateTimeComparison(op parser.OpCode) bool {
	switch op {
	case parser.OpEq, parser.OpNe, parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		return true
	}
	return false
}

// CurrentTimeLiteral is one literal naming the current time (now, today,
// tomorrow, yesterday) that canonicalizeDateTimeLiterals leaves to run time,
// with the date/time type it is read as. Lit is the *TypedStringLit or the
// *StringConst holding the text.
type CurrentTimeLiteral struct {
	Lit  Expr
	Type string
}

// CurrentTimeLiterals lists the current-time literals of a plan, found the
// way canonicalizeDateTimeLiterals finds the literals it converts: typed
// literals, string casts, and strings compared with a date/time operand.
// EXPLAIN prints them as the instant they denote, as PG's parse-time Const
// does (M0149-0001h1a81).
func CurrentTimeLiterals(n Node) []CurrentTimeLiteral {
	if n == nil {
		return nil
	}
	var out []CurrentTimeLiteral
	seen := map[Expr]bool{}
	add := func(lit Expr, typ, value string) {
		if seen[lit] || !castTargetTakesStringLiteral(typ) || !namesCurrentTime(value) {
			return
		}
		seen[lit] = true
		out = append(out, CurrentTimeLiteral{Lit: lit, Type: typ})
	}
	walkStatementExprs(n, func(e Expr) {
		switch x := e.(type) {
		case *BinaryOp:
			if !isDateTimeComparison(x.Op) {
				return
			}
			for _, pair := range [][2]Expr{{x.Left, x.Right}, {x.Right, x.Left}} {
				if sc, ok := pair[0].(*StringConst); ok {
					t := exprType(pair[1])
					if !t.IsArray {
						add(sc, commonTypeCanonical(t.Name), sc.Value)
					}
				}
			}
		case *TypedStringLit:
			add(x, x.Type, x.Value)
		case *CastExpr:
			if sc, ok := x.Operand.(*StringConst); ok && isUntypedSource(x.SourceType) {
				add(sc, x.TargetType, sc.Value)
			}
		}
	})
	return out
}
