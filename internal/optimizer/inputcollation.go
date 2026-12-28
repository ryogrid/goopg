package optimizer

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The collation of functions and operators whose result depends on it: case
// mapping and pattern matching (parse_collate.c for these alone).

// IndeterminateCollation is the input collation of a call whose arguments have
// implicit collations that conflict. PostgreSQL leaves the error to the function.
const IndeterminateCollation = "\x00"

// collState is assign_collations_context: how strong the collation is.
type collState struct {
	strength int
	name     string // "default" for the one of the database
}

const (
	collNone = iota
	collImplicit
	collConflict
	collExplicit
)

const defaultCollationName = "default"

// merge is merge_collation_state.
func (s *collState) merge(o collState) error {
	switch {
	case o.strength > s.strength:
		*s = o
	case o.strength < s.strength || o.name == s.name:
	case o.strength == collImplicit:
		if s.name == defaultCollationName {
			*s = o
		} else if o.name != defaultCollationName {
			*s = collState{strength: collConflict}
		}
	case o.strength == collExplicit:
		return fmt.Errorf("collation mismatch between explicit collations %q and %q", s.name, o.name)
	}
	return nil
}

// patternOp reports whether op matches a pattern in a way that depends on the
// collation. LIKE does not, but its use of an index does.
func patternOp(op parser.OpCode) bool {
	switch op {
	case parser.OpRegexMatch, parser.OpRegexIMatch, parser.OpRegexNoMatch, parser.OpRegexINoMatch,
		parser.OpLike, parser.OpNotLike, parser.OpILike, parser.OpNotILike:
		return true
	}
	return false
}

// collatedFunction reports whether the result of the function depends on the
// character type of its input collation.
func collatedFunction(name string) bool {
	switch strings.TrimPrefix(name, "pg_catalog.") {
	case "lower", "upper", "initcap", "casefold", "substring", "regexp_count", "regexp_instr", "regexp_like", "regexp_match", "regexp_matches",
		"regexp_replace", "regexp_split_to_array", "regexp_split_to_table", "regexp_substr":
		return true
	}
	return false
}

// inputCollation is the collation that a call gets from its arguments, which are
// over the FROM items of ctx: "" for that of the database, or
// IndeterminateCollation.
func (ctx *resolveContext) inputCollation(args ...parser.Expr) (string, error) {
	return ctx.resolvedCollation(args)
}

// resolvedCollation is inputCollation for arguments that are resolved too, so that the
// column of a scalar subquery is known.
func (ctx *resolveContext) resolvedCollation(args []parser.Expr, resolved ...Expr) (string, error) {
	state, err := ctx.collationOfArgs(args)
	for _, e := range resolved {
		if q, ok := e.(*SubqueryExpr); ok && ctx != nil && err == nil {
			err = state.merge(outputCollation(q.Plan, ctx.cat, 0))
		}
	}
	switch {
	case err != nil:
		return "", err
	case state.strength == collConflict:
		return IndeterminateCollation, nil
	case ctx == nil:
		return effectiveCollation(nil, state.name), nil
	}
	return effectiveCollation(ctx.cat, state.name), nil
}

func (ctx *resolveContext) collationOfArgs(args []parser.Expr) (state collState, err error) {
	if ctx.simpleTexts(args) {
		return state, nil
	}
	for _, a := range args {
		if err := ctx.collationOfTree(a, &state); err != nil {
			return state, err
		}
	}
	return state, nil
}

// collationOfTree merges the collations in the tree of an argument. An operator or a
// test with a result that has no collation hides those below it, as a subquery does,
// whose column resolvedCollation adds.
func (ctx *resolveContext) collationOfTree(e parser.Expr, state *collState) (failed error) {
	merge := func(s collState, pos int) {
		if err := state.merge(s); err != nil && failed == nil {
			failed = &PlanError{Pos: pos, Code: "42P21", Message: err.Error()}
		}
	}
	walkParserColumnRefs(reflect.ValueOf(e), func(cr *parser.ColumnRef) {
		if ctx != nil {
			merge(ctx.referenceCollation(cr), cr.Pos())
		}
	}, func(e parser.Expr) bool {
		switch x := e.(type) {
		case *parser.CollateExpr:
			merge(collateClause(x.CollationName, x.Implicit), x.Pos())
			return true
		case *parser.CastExpr:
			if ctx != nil {
				if name := domainCollation(ctx.cat, x.Type.Name); name != "" {
					merge(collState{collImplicit, name}, x.Pos())
					return true
				}
			}
		case *parser.ParamRef:
			if ctx != nil {
				merge(parameterCollation(ctx.cat, paramType(ctx.cat, x.Number)), x.Pos())
			}
		case *parser.BinaryOp:
			return x.Op != parser.OpConcat
		case *parser.FuncCall:
			if isAggregateFunc(x) { // the walk itself stops there
				for _, a := range x.Args {
					if err := ctx.collationOfTree(a, state); err != nil && failed == nil {
						failed = err
					}
				}
				return true
			}
		case *parser.InExpr, *parser.IsNullExpr, *parser.IsBoolExpr, *parser.SubqueryExpr, *parser.ArraySubqueryExpr, *parser.ExistsExpr:
			return true
		}
		return false
	}, 0)
	return failed
}

func (ctx *resolveContext) referenceCollation(cr *parser.ColumnRef) collState {
	ref, err := resolveColumnRef(cr, ctx)
	if err != nil {
		return collState{} // reported when the expression is resolved
	}
	scope := ctx
	if o, ok := ref.(*OuterColumnRef); ok {
		for level := o.Level; level > 0 && scope != nil; scope = scope.parent {
			if !scope.lateralSibling {
				level--
			}
		}
		if scope == nil {
			return collState{}
		}
		return scope.columnCollation(&ColumnRef{Index: o.Index, Name: o.Name, Type: o.Type, SourceTableIdx: o.SourceTableIdx})
	}
	return treeCollation(ref, scope.cat, scope.columnCollation)
}

// columnCollation is the collation of a column of a FROM item.
func (ctx *resolveContext) columnCollation(cr *ColumnRef) collState {
	for i := range ctx.bindings {
		b := &ctx.bindings[i]
		if b.table == nil || cr.Index < b.offset || cr.Index >= b.offset+len(b.table.Columns) {
			continue
		}
		at := cr.Index - b.offset
		if b.table.OID != 0 && b.table.View == nil {
			if rel := b.relation(); at < len(rel.Columns) {
				return tableColumnCollation(ctx.cat, rel, &rel.Columns[at])
			}
		} else if b.item != nil {
			return outputCollation(b.item, ctx.cat, at)
		}
		break
	}
	return collationOfType(ctx.cat, cr.Type)
}

func tableColumnCollation(cat catalog.Catalog, tbl *catalog.Table, col *catalog.Column) collState {
	s := typeCollation(col.Type)
	switch {
	case s.strength == collNone:
	case col.Collation != "":
		s.name = col.Collation
	case tbl.Schema == "pg_catalog":
		s.name = "C"
	default:
		if name := domainCollation(cat, col.DeclaredTypeName); name != "" {
			s.name = name
		}
	}
	return s
}

// domainCollation is the collation in the COLLATE clause of a domain, or "".
func domainCollation(cat catalog.Catalog, domain string) string {
	if domain == "" || cat == nil {
		return ""
	}
	d, ok := cat.LookupDomain(domain)
	if !ok || d.Collation == 0 {
		return ""
	}
	im := inMemoryCat(cat)
	if im == nil {
		return ""
	}
	return im.ResolveIndexColumnCollationName(d.Collation)
}

// collationOfType is typeCollation for any type, a domain too.
func collationOfType(cat catalog.Catalog, t catalog.Type) collState {
	s := typeCollation(t)
	if s.strength != collNone || cat == nil || t.Name == "" {
		return s
	}
	name := ""
	for depth := 0; s.strength == collNone && depth < 64; depth++ {
		d, ok := cat.LookupDomain(t.Name)
		if !ok {
			return s
		}
		if name == "" {
			name = domainCollation(cat, t.Name)
		}
		t = d.Base
		s = typeCollation(t)
	}
	if name != "" && s.strength != collNone {
		s.name = name
	}
	return s
}

// typeCollation is the collation that a built-in type gives (typcollation).
func typeCollation(t catalog.Type) collState {
	switch strings.TrimSuffix(t.Name, "[]") {
	case "text", "varchar", "character varying", "bpchar", "char", "character":
		return collState{collImplicit, defaultCollationName}
	case "name":
		return collState{collImplicit, "C"}
	}
	return collState{}
}

// outputCollation is the collation of an output column of a plan.
func outputCollation(n Node, cat catalog.Catalog, i int) collState {
	if n == nil || i < 0 || i >= len(n.Output()) {
		return collState{}
	}
	if ref, ok := resolveBaseColumn(i, n); ok && ref.table != nil {
		if at := slices.IndexFunc(ref.table.Columns, func(c catalog.Column) bool { return c.Name == ref.col }); at >= 0 {
			return tableColumnCollation(cat, ref.table, &ref.table.Columns[at])
		}
	}
	child := n.Output()[i].Type
	switch x := n.(type) {
	case *UserSrfScan:
		if !x.Row { // the columns of a row have those of their types
			return resultCollation(cat, child, x.Routine.InputCollation)
		}
	case *ScalarFuncScan:
		if fc, ok := x.Func.(*FuncCall); ok && fc.RoutineOID != 0 && !x.Row {
			return resultCollation(cat, child, fc.Collation)
		}
	case *Project:
		return implicit(treeCollation(x.Targets[i], cat, func(cr *ColumnRef) collState { return outputCollation(x.Child, cat, cr.Index) }))
	case *Filter:
		return outputCollation(x.Child, cat, i)
	case *Sort:
		return outputCollation(x.Child, cat, i)
	case *IncrementalSort:
		return outputCollation(x.Child, cat, i)
	case *Limit:
		return outputCollation(x.Child, cat, i)
	case *Materialize:
		return outputCollation(x.Child, cat, i)
	case *SubqueryScan:
		return outputCollation(x.Child, cat, i)
	case *CTEScan:
		return outputCollation(x.Child, cat, i)
	case *Distinct:
		return outputCollation(x.Child, cat, i)
	case *DistinctOn:
		return outputCollation(x.Child, cat, i)
	case *LockRows:
		return outputCollation(x.Child, cat, i)
	case *Gather:
		return outputCollation(x.Child, cat, i)
	case *GatherMerge:
		return outputCollation(x.Child, cat, i)
	case *SetOp:
		s := outputCollation(x.Left, cat, i)
		_ = s.merge(outputCollation(x.Right, cat, i)) // both are implicit
		return s
	case *Aggregate:
		over := func(cr *ColumnRef) collState { return outputCollation(x.Child, cat, cr.Index) }
		if i < len(x.GroupExprs) {
			return implicit(treeCollation(x.GroupExprs[i], cat, over))
		}
		if at := i - len(x.GroupExprs); at < len(x.Aggs) {
			a := &x.Aggs[at]
			return callResultCollation(cat, child, append([]Expr{a.Arg, a.Arg2}, a.ExtraArgs...), over)
		}
	case *WindowAgg:
		below := len(x.Child.Output())
		if i < below {
			return outputCollation(x.Child, cat, i)
		}
		if at := i - below; at < len(x.Funcs) {
			return callResultCollation(cat, child, x.Funcs[at].Args, func(cr *ColumnRef) collState { return outputCollation(x.Child, cat, cr.Index) })
		}
	case *Values:
		var column []Expr
		for _, row := range x.Rows {
			if i < len(row) {
				column = append(column, row[i])
			}
		}
		return callResultCollation(cat, child, column, func(cr *ColumnRef) collState { return collationOfType(cat, cr.Type) })
	case *FromUnnest:
		if x.ArrExprs == nil {
			return callResultCollation(cat, child, []Expr{x.ArrExpr}, func(cr *ColumnRef) collState { return collationOfType(cat, cr.Type) })
		}
	}
	return collationOfType(cat, child)
}

// callResultCollation is the collation that a column of type t has from the expressions
// that it is made of.
func callResultCollation(cat catalog.Catalog, t catalog.Type, args []Expr, column func(*ColumnRef) collState) collState {
	own := collationOfType(cat, t)
	if own.strength == collNone {
		return own
	}
	var s collState
	for _, a := range args {
		if a != nil {
			_ = s.merge(treeCollation(a, cat, column))
		}
	}
	// The constant of a domain does not say so.
	if s.strength == collNone || s.name == defaultCollationName && own.name != defaultCollationName {
		return own
	}
	return implicit(s)
}

// implicit is a collation as the column of a subquery has it.
func implicit(s collState) collState {
	if s.strength == collExplicit {
		s.strength = collImplicit
	}
	return s
}

// treeCollation is the collation of a resolved expression over columns that column
// knows.
func treeCollation(e Expr, cat catalog.Catalog, column func(*ColumnRef) collState) collState {
	if e == nil {
		return collState{}
	}
	switch x := e.(type) {
	case *ColumnRef:
		return column(x)
	case *CollateExpr:
		return collateClause(x.CollationName, x.Implicit)
	case *ParamRef:
		return parameterCollation(cat, exprType(x))
	case *OuterColumnRef:
		if x.Column != nil && x.Column.Collation != "" {
			return collState{collImplicit, x.Column.Collation}
		}
	case *SubqueryExpr:
		return outputCollation(x.Plan, cat, 0)
	}
	own := collationOfType(cat, exprType(e))
	if own.strength == collNone {
		return own
	}
	var buf [4]exprSlot
	slots, known := exprChildSlots(buf[:0], e)
	if !known {
		return own
	}
	var s collState
	for _, slot := range slots {
		if slot.kind == slotSameScope {
			_ = s.merge(treeCollation(*slot.expr, cat, column)) // reported when e was resolved
		}
	}
	if s.strength == collNone {
		return own
	}
	return s
}

// effectiveCollation names a collation by the built-in one that orders and maps
// characters as it does, "" for the default one.
func effectiveCollation(cat catalog.Catalog, name string) string {
	switch name {
	case "", defaultCollationName:
		return databaseCharacterTypes(cat)
	case "POSIX", "ucs_basic":
		return "C"
	case "C", "unicode", "pg_c_utf8", "pg_unicode_fast":
		return name
	}
	im := inMemoryCat(cat)
	if im == nil {
		return ""
	}
	i := slices.IndexFunc(im.ListUserCollations(), func(c *catalog.UserCollation) bool { return c.Name == name })
	if i < 0 {
		return ""
	}
	c := im.ListUserCollations()[i]
	switch {
	case c.Provider == 'i':
		return "unicode"
	case c.Provider == 'b' && c.Locale == "C.UTF-8":
		return "pg_c_utf8"
	case c.Provider == 'b' && c.Locale == "PG_UNICODE_FAST":
		return "pg_unicode_fast"
	case c.Provider == 'b', c.Ctype == "C", c.Ctype == "POSIX":
		return "C"
	}
	return ""
}

// databaseCharacterTypes is the collation of a value that has no other.
func databaseCharacterTypes(cat catalog.Catalog) string {
	im := inMemoryCat(cat)
	if im == nil {
		return ""
	}
	type session interface{ CurrentDBOid() uint32 }
	type unwrapper interface{ Unwrap() catalog.Catalog }
	var db uint32
	for c := cat; db == 0; {
		if s, ok := c.(session); ok {
			db = s.CurrentDBOid()
		}
		u, ok := c.(unwrapper)
		if !ok {
			break
		}
		c = u.Unwrap()
	}
	if l, ok := im.DatabaseLocale(db); ok {
		return l.CharacterTypes()
	}
	return ""
}

// collateCall sets the input collation of a call.
func (ctx *resolveContext) collateCall(fc *FuncCall, x *parser.FuncCall) error {
	if ctx != nil && !isRowCall(fc) {
		if err := checkCollations(ctx.cat, fc.Args...); err != nil {
			return err
		}
	}
	if ctx != nil && ctx.cat == nil && !DispatchesByName(x.Name.Name) {
		var err error // BindFuncCall
		fc.Collation, err = ctx.callCollation(x.Args)
		return err
	}
	if !collatedFunction(fc.Name) || fc.RoutineOID != 0 {
		return nil
	}
	coll, err := ctx.resolvedCollation(x.Args, fc.Args...)
	fc.Collation = coll
	return err
}

// SetInputCollation sets the input collation of e, which PL/pgSQL made of x without a
// plan. Its variables have the collation of the database.
func SetInputCollation(e Expr, x parser.Expr, cat catalog.Catalog) error {
	ctx := &resolveContext{cat: cat}
	if fc, ok := e.(*FuncCall); ok {
		if call, ok := x.(*parser.FuncCall); ok {
			return ctx.collateCall(fc, call)
		}
	}
	if op, ok := e.(*BinaryOp); ok {
		if b, ok := x.(*parser.BinaryOp); ok {
			return ctx.collateOperator(op, b.Left, b.Right)
		}
	}
	return nil
}

// collateOperator sets the input collation of an operator.
func (ctx *resolveContext) collateOperator(op *BinaryOp, args ...parser.Expr) error {
	ctx.noteRegex(op.Op)
	if ctx != nil {
		if err := checkCollations(ctx.cat, op.Left, op.Right); err != nil {
			return err
		}
	}
	if !patternOp(op.Op) {
		return nil
	}
	coll, err := ctx.resolvedCollation(args, op.Left, op.Right)
	op.Collation = coll
	return err
}

// collateList is collateOperator for op ANY and op ALL.
func (ctx *resolveContext) collateList(in *InExpr, x *parser.InExpr) error {
	if ctx != nil {
		if err := checkCollations(ctx.cat, append([]Expr{in.Operand}, in.List...)...); err != nil {
			return err
		}
	}
	if !patternOp(in.AnyOp) {
		return nil
	}
	ctx.noteRegex(in.AnyOp)
	coll, err := ctx.resolvedCollation(append([]parser.Expr{x.Operand}, x.List...), append([]Expr{in.Operand}, in.List...)...)
	in.Collation = coll
	return err
}

func (ctx *resolveContext) noteRegex(op parser.OpCode) {
	if m, ok := patternMatchOf(op); ok && m.regex {
		if st := planStateOf(ctx.cat); st != nil {
			st.regexes = true
		}
	}
}

// operands are the arguments of an operator, over the FROM items of ctx.
type operands struct {
	ctx  *resolveContext
	args []parser.Expr
}

func (o operands) collation() (string, error) {
	if o.ctx == nil {
		return "", nil
	}
	return o.ctx.callCollation(o.args)
}

// callCollation is the input collation for a function of a user, "" for the default one. One that is
// indeterminate leaves the parameters the collation of their types
// (sql_fn_make_param, plpgsql_build_datatype).
func (ctx *resolveContext) callCollation(args []parser.Expr) (string, error) {
	state, err := ctx.collationOfArgs(args)
	if err != nil || state.strength == collConflict || state.name == "" || state.name == defaultCollationName {
		return "", err
	}
	return ctx.passedCollation(state.name), nil
}

// passedCollation is effectiveCollation for the body of a function. There "" stands for
// the collation of the database, so one that is not as it is keeps its name.
func (ctx *resolveContext) passedCollation(name string) string {
	coll := effectiveCollation(ctx.cat, name)
	if coll == "" && databaseCharacterTypes(ctx.cat) != "" {
		return name
	}
	return coll
}

// collate sets the input collation of a call with args.
func (bc *boundCall) collate(ctx *resolveContext, args []parser.Expr) error {
	if bc.routine == nil || bc.routine.OID == 0 {
		return nil
	}
	coll, err := ctx.callCollation(args)
	if coll == "" {
		// The arguments are coerced to the parameters' types, of which a domain can have
		// a collation.
		for _, t := range bc.routine.ArgTypes {
			if name := domainCollation(ctx.cat, t.Name); name != "" {
				coll = ctx.passedCollation(name)
				break
			}
		}
	}
	bc.routine = bc.routine.WithInputCollation(coll)
	return err
}

func (ctx *resolveContext) collateAggregate(ua *catalog.UserAggregate, fc *parser.FuncCall) (*catalog.UserAggregate, error) {
	coll, err := ctx.callCollation(fc.Args)
	if coll == "" || err != nil {
		return ua, err
	}
	cp := *ua
	cp.InputCollation = coll
	return &cp, nil
}

func collateClause(name string, implicit bool) collState {
	if implicit {
		return collState{collImplicit, name}
	}
	return collState{collExplicit, name}
}

// resultCollation is the collation of the result of a call.
func resultCollation(cat catalog.Catalog, t catalog.Type, input string) collState {
	s := collationOfType(cat, t)
	if s.strength != collNone && input != "" {
		s.name = input
	}
	return s
}

// parameterCollation is the collation of a parameter of type t.
func parameterCollation(cat catalog.Catalog, t catalog.Type) collState {
	name, _ := bodyCollation(cat)
	return resultCollation(cat, t, name)
}

// bodyCollation is the collation of the call whose body is planned with cat.
func bodyCollation(cat catalog.Catalog) (string, bool) {
	for cat != nil {
		if c, ok := cat.(interface{ ParameterCollation() (string, bool) }); ok {
			if name, ok := c.ParameterCollation(); ok {
				return name, true
			}
		}
		u, ok := cat.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			break
		}
		cat = u.Unwrap()
	}
	return "", false
}

// Collatable reports whether values of type t have a collation.
func Collatable(cat catalog.Catalog, t catalog.Type) bool {
	return collationOfType(cat, t).strength != collNone
}

// simpleTexts reports that args have no collation but the default one.
func (ctx *resolveContext) simpleTexts(args []parser.Expr) bool {
	return !slices.ContainsFunc(args, func(a parser.Expr) bool {
		switch a.(type) {
		case *parser.StringConst, *parser.IntegerConst, *parser.NullConst:
			return false
		case *parser.ParamRef:
			if ctx == nil {
				return false
			}
			name, _ := bodyCollation(ctx.cat)
			return name != ""
		}
		return true
	})
}
