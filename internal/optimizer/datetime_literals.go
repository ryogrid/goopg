package optimizer

import (
	"cmp"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// CanonicalDateTimeLiteral reads a date, time, timetz, timestamp or
// timestamptz literal under the settings and returns the
// text its output function prints, which reads back as the same value in any
// session. The executor registers it; false leaves the literal unchanged.
var CanonicalDateTimeLiteral func(typ, value string, settings PlannerSettings) (string, bool)

// canonicalizeDateTimeLiterals fixes every date/time literal of a plan when
// the statement is planned. PG converts such a literal into a Const during
// parse analysis, so a prepared statement keeps the session TimeZone it was
// prepared under, and EXPLAIN prints the converted value. Literals naming the
// current time (now, today, tomorrow, yesterday) are left to run time: goopg's
// plan cache reuses a plan across statements, where PG parses again. For a
// prepared statement and a view LiteralClock has the time that they mean.
func canonicalizeDateTimeLiterals(n Node, settings PlannerSettings) {
	if CanonicalDateTimeLiteral == nil || n == nil {
		return
	}
	walkStatementExprs(n, literalFixer(settings))
}

// StoredLiterals calls note for the literals of date/time types that walk visits, with
// their position and their value under settings. The text of an object that is stored
// keeps the values that its literals had when it was made. convert reads a literal of an
// array or a range type.
func StoredLiterals(cat catalog.Catalog, settings PlannerSettings, walk func(func(Expr)), convert func(typ, value string) (string, bool), note func(pos int, value string)) {
	if CanonicalDateTimeLiteral == nil {
		return
	}
	types := argTyper{parsefunc.NewCatalog(cat)}
	fix := literalFixer(settings)
	literal := func(sc *StringConst, typ string) {
		name, scalar := types.dateTimeType(typ)
		switch {
		case name == "":
		case scalar:
			c := &CastExpr{Operand: &StringConst{pos: sc.pos, Value: sc.Value}, TargetType: name}
			fix(c)
			note(sc.pos, c.Operand.(*StringConst).Value)
		default:
			if value, ok := convert(name, sc.Value); ok {
				note(sc.pos, value)
			}
		}
	}
	walk(func(e Expr) {
		fix(e)
		switch x := e.(type) {
		case *TypedStringLit:
			if isDateTimeType(x.Type) {
				note(x.Pos(), x.Value)
			}
		case *CastExpr:
			if sc, ok := x.Operand.(*StringConst); ok && isUntypedSource(x.SourceType) {
				literal(sc, x.TargetType)
			}
		}
		for _, group := range unifiedArgs(e) {
			typ := types.commonType(group)
			for _, a := range group {
				if sc, ok := a.(*StringConst); ok && typ != "" {
					literal(sc, typ)
				}
			}
		}
	})
}

// dateTimeType is the type that a literal of the type named typ is read as, if its
// meaning depends on the settings for date/time: the base type of a domain. scalar is
// false for an array or a range.
func (a argTyper) dateTimeType(typ string) (name string, scalar bool) {
	oid := a.c.GetBaseType(a.c.TypeOID(catalog.Type{Name: typ}))
	if oid == 0 {
		return "", false
	}
	elem := cmp.Or(a.c.GetBaseElementType(oid), oid)
	elem = a.c.GetBaseType(cmp.Or(a.c.RangeSubtype(elem), elem))
	if elem == 0 || !isDateTimeType(a.c.GoopgTypeName(elem)) {
		return "", false
	}
	return a.c.GoopgTypeName(oid), elem == oid
}

// WalkExprDeep calls fn for e and every expression in it, those of subqueries too.
func WalkExprDeep(e Expr, fn func(Expr)) {
	walkExprTreeDeep(e, 0, func(e Expr, _ int) { fn(e) })
}

// WalkStatementExprs calls fn for every expression of a statement of any kind.
func WalkStatementExprs(n Node, fn func(Expr)) { walkStatementExprs(n, fn) }

// unifiedArgs are the operands of e that get one type together.
func unifiedArgs(e Expr) [][]Expr {
	switch x := e.(type) {
	case *BinaryOp:
		if isDateTimeComparison(x.Op) {
			return [][]Expr{{x.Left, x.Right}}
		}
	case *InExpr:
		if x.Plan == nil && !x.Quantified {
			return [][]Expr{append([]Expr{x.Operand}, x.List...)}
		}
	case *CaseExpr:
		results, whens := []Expr{}, []Expr{}
		if x.Else != nil {
			results = append(results, x.Else)
		}
		for _, w := range x.Whens {
			results, whens = append(results, w.Then), append(whens, w.When)
		}
		if x.Operand == nil {
			return [][]Expr{results}
		}
		return [][]Expr{results, append(whens, x.Operand)}
	case *FuncCall:
		switch x.Name {
		case "coalesce", "greatest", "least", "nullif", "array_construct":
			return [][]Expr{x.Args}
		}
	}
	return nil
}

// commonType is the name of the type that es get together, "" if it is not known.
func (a argTyper) commonType(es []Expr) (name string) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			name = ""
		}
	}()
	types := make([]uint32, len(es))
	for i, e := range es {
		types[i] = a.typeOf(e)
		if sc, ok := e.(*StringConst); ok && !sc.BitString && types[i] == parsefunc.TextOID {
			types[i] = parsefunc.UnknownOID
		}
	}
	if oid := a.c.SelectCommonType(types); oid != 0 {
		return a.c.GoopgTypeName(oid)
	}
	return ""
}

func isDateTimeType(name string) bool {
	typ := commonTypeCanonical(strings.ToLower(name))
	return typ == "interval" || castTargetTakesStringLiteral(typ)
}

func literalFixer(settings PlannerSettings) func(Expr) {
	fix := func(typ string, value *string) {
		if typ == "interval" {
			*value = settings.pinInterval(*value)
			return
		}
		if !castTargetTakesStringLiteral(typ) || settings.LiteralClock.IsZero() && namesCurrentTime(*value) {
			return
		}
		if text, ok := CanonicalDateTimeLiteral(typ, *value, settings); ok {
			*value = text
		}
	}
	done := map[*TypedStringLit]bool{}
	return func(e Expr) {
		if b, ok := e.(*BinaryOp); ok && isDateTimeComparison(b.Op) {
			// An untyped literal compared with a date/time operand takes the
			// operand's type, as coerce_type does during parse analysis.
			typeLiteral(&b.Left, b.Right, settings, done)
			typeLiteral(&b.Right, b.Left, settings, done)
			return
		}
		if lit, ok := e.(*TypedStringLit); ok && !lit.CacheValid && !done[lit] {
			done[lit] = true
			fix(lit.Type, &lit.Value)
			return
		}
		if c, ok := e.(*CastExpr); ok && isUntypedSource(c.SourceType) {
			if sc, ok := c.Operand.(*StringConst); ok {
				fix(strings.ToLower(c.TargetType), &sc.Value)
			}
		}
	}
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
	if text, ok := CanonicalDateTimeLiteral(typ, sc.Value, settings); ok {
		lit := &TypedStringLit{pos: sc.Pos(), Type: typ, Value: text}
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
		typ = strings.ToLower(typ)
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
