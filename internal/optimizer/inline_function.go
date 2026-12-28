package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// InlineBody returns the expression that is the whole body of the SQL function r, with
// $n for its parameters, and the catalog to resolve it with; nil if the body is anything
// else. There is no catalog if the current user may not execute r, the call then stays and
// fails when it is reached, or if there is no session. The executor registers it.
var InlineBody func(cat catalog.Catalog, r *catalog.Routine) (parser.Expr, catalog.Catalog)

// InlineError is sql_inline_error_callback.
var InlineError func(err error, r *catalog.Routine) error

const voidOID = 2278

// inlining is what a statement knows about the functions it inlines.
type inlining struct {
	active  []uint32        // active_fns
	refused map[uint32]bool // whatever the arguments are
	// resolving says that a body is being resolved: its own calls wait until the
	// checks on it are done.
	resolving bool
	queries   int // how many set-returning functions are inlined
}

// inlineResolved inlines a call as soon as it is resolved, so that everything that
// compares expressions (sort and group keys, indexes, foreign tables) sees what it
// stands for. Constant arguments are left to the folder: evaluate_function comes
// before inline_function.
func inlineResolved(cat catalog.Catalog, x *FuncCall) (out Expr, err error) {
	st := planStateOf(cat)
	if st == nil || st.inline.resolving || !slices.ContainsFunc(x.Args, func(a Expr) bool { _, ok := isConstForm(a); return !ok }) {
		return x, nil
	}
	f := &folder{cat: cat}
	out, err = f.inline(x, func(e Expr) Expr {
		e, _ = cloneExprRefs(e, scopeIgnore, exprRewriter{Rewrite: func(e Expr) Expr {
			if c, ok := e.(*FuncCall); ok {
				if in, err := inlineResolved(cat, c); err != nil {
					panic(foldEvalPanic{err})
				} else {
					return in
				}
			}
			return e
		}})
		return e
	})
	if out == nil {
		return x, err
	}
	return out, nil
}

func (f *folder) inlineOrKeep(x *FuncCall) Expr {
	out, err := f.inline(x, f.fold)
	if err != nil {
		panic(foldEvalPanic{err})
	}
	if out == nil {
		return x
	}
	return out
}

// inline is inline_function. It returns nil if the call stays; again simplifies the
// result.
func (f *folder) inline(x *FuncCall, again func(Expr) Expr) (out Expr, err error) {
	if out := f.inlineSubstring(x); out != nil {
		return again(out), nil
	}
	st := planStateOf(f.cat)
	if st == nil || !st.statement || st.schemaOnly || InlineBody == nil || x.Variadic || x.Star {
		return nil, nil
	}
	if slices.ContainsFunc(x.Args, readsCaseOperand) {
		return nil, nil // the body can have a CASE of its own (contain_context_dependent_node)
	}
	oid := x.RoutineOID
	if x.Op != nil {
		if oid = x.Op.Proc; x.Op.ProcSchema == "" || x.Op.Quantifier != "" {
			return nil, nil
		}
	}
	if oid == 0 || x.Recursive || st.inline.refused[oid] || f.cat.Routines() == nil {
		return nil, nil
	}
	if slices.Contains(st.inline.active, oid) {
		c := *x
		c.Recursive = true
		return &c, nil
	}
	r := f.cat.Routines().LookupByOID(oid)
	if r == nil {
		return nil, nil
	}
	refuse := func() (Expr, error) {
		if st.inline.refused == nil {
			st.inline.refused = map[uint32]bool{}
		}
		st.inline.refused[oid] = true
		return nil, nil
	}
	if r.Language != "sql" || r.IsProcedure || r.IsWindow || r.SecurityDefiner || r.ReturnsSet || len(r.Config) > 0 {
		return refuse()
	}
	if x.Op == nil {
		r = x.Types.Apply(r)
	} else {
		r = x.Op.Types.Apply(r)
	}
	r = r.WithInputCollation(x.Collation)
	allConst := true
	for _, a := range x.Args {
		_, ok := isConstForm(a)
		allConst = allConst && ok
	}
	if allConst && r.Volatile == "i" {
		return nil, nil // evaluating it failed; that error comes when it is reached
	}
	defer func() {
		if p := recover(); p != nil {
			switch p := p.(type) {
			case foldEvalPanic:
				out, err = nil, InlineError(p.err, r)
			case parsefunc.Unresolved:
				out, err = nil, nil
			default:
				panic(p)
			}
		}
	}()
	t := f.typer()
	result := f.c.TypeOID(r.ReturnType)
	if result == 0 || result == parsefunc.RecordOID || parsefunc.IsPolymorphic(result) {
		return nil, nil
	}
	src, bodyCat := InlineBody(f.cat, r)
	if src != nil && bodyCat == nil {
		// The plan depends on the rights of the current user, or it was made without a
		// session and is good for its row type only.
		st.unshared = true
		return nil, nil
	}
	if _, columns := src.(*parser.IndirectionStar); columns { // $1.*
		return refuse()
	}
	if src == nil || isAggCall(src, bodyCat) || exprHasAggregate(src) || analyzer.ExprHasSRF(src, bodyCat) {
		return refuse()
	}
	body, err := f.resolveBody(st, src, bodyCat)
	if err != nil {
		return nil, InlineError(err, r)
	}
	if body == nil {
		return refuse()
	}
	if from := t.typeOf(body); from != result {
		if result == voidOID || f.c.IsRowType(result) ||
			from != parsefunc.UnknownOID && !f.c.IsBinaryCoercible(from, result) && !f.assignable(from, result) {
			return refuse()
		}
		body, err = coerceCast(f.cat, &CastExpr{pos: body.Pos(), Operand: body, TargetType: f.c.GoopgTypeName(result), SourceType: exprType(body).Name}, parsefunc.CoerceAssignment)
		if err != nil {
			return nil, InlineError(err, r)
		}
	}
	volatile, strict, collate, known := f.traits(t, body)
	if !known || r.Strict && !strict || r.Volatile == "i" && volatile != 'i' || r.Volatile == "s" && volatile == 'v' {
		return refuse()
	}
	if collate {
		// A COLLATE clause must not reach out of the function, nor one of an
		// argument meet it there.
		if collatable(f.c, result) || slices.ContainsFunc(x.Args, exprHasCollate) {
			return nil, nil
		}
	}

	uses := make([]int, len(x.Args))
	ok := true
	out, done := cloneExprRefs(body, scopeVeto, exprRewriter{Rewrite: func(e Expr) Expr {
		p, isParam := e.(*ParamRef)
		if !isParam {
			return e
		}
		if p.Number < 1 || p.Number > len(x.Args) {
			ok = false
			return e
		}
		uses[p.Number-1]++
		arg := x.Args[p.Number-1]
		if uses[p.Number-1] > 1 {
			var copied bool
			if arg, copied = cloneExprRefs(arg, scopeVeto, exprRewriter{}); !copied {
				ok = false
				return e
			}
		}
		if from := t.typeOf(arg); from != t.typeOf(p) {
			cast, err := coerceCast(f.cat, &CastExpr{pos: arg.Pos(), Operand: arg, TargetType: f.c.GoopgTypeName(t.typeOf(p)), SourceType: exprType(arg).Name}, parsefunc.CoerceImplicit)
			if err != nil {
				ok = false
				return e
			}
			return cast
		}
		return arg
	}})
	if !done || !ok {
		return nil, nil
	}
	for i, n := range uses {
		if n == 0 && r.Strict {
			return refuse()
		}
		if n == 0 && readLater(x.Args[i]) {
			return nil, nil
		}
		if n > 1 {
			arg := x.Args[i : i+1]
			startup, perTuple := conjunctsEvalOps(arg)
			if exprHasSublinkPlan(arg[0]) || startup+perTuple > 10 || exprListHasVolatileBuiltin(arg, f.cat) {
				return nil, nil
			}
		}
	}
	if t, ok := ExprResultType(out); ok && len(t.Args) > 0 {
		// The result of a function has no length.
		out = &CastExpr{pos: out.Pos(), Operand: out, TargetType: f.c.GoopgTypeName(result), SourceType: t.Name}
	}
	st.unshared = true
	st.inline.active = append(st.inline.active, oid)
	defer func() { st.inline.active = st.inline.active[:len(st.inline.active)-1] }()
	return again(out), nil
}

// inlineSubstring does what inline does for a built-in function, whose body is not
// in the catalog of goopg: substring(text, text, text) is
// substring($1, similar_to_escape($2, $3)).
func (f *folder) inlineSubstring(x *FuncCall) Expr {
	if x.Name != "substring" || len(x.Args) != 3 || x.RoutineOID != 0 || x.Op != nil {
		return nil
	}
	t := f.typer()
	for _, a := range x.Args[1:] {
		if o := t.typeOf(a); o != parsefunc.TextOID && o != parsefunc.UnknownOID {
			return nil
		}
	}
	escape := &FuncCall{pos: x.pos, Name: "similar_to_escape", Args: x.Args[1:]}
	return &FuncCall{pos: x.pos, Name: "substring", Args: []Expr{x.Args[0], escape}}
}

// resolveBody resolves the body of a function in the statement of st. It returns nil
// for a body with a subquery.
func (f *folder) resolveBody(st *planState, src parser.Expr, cat catalog.Catalog) (Expr, error) {
	defer func(was bool) { st.inline.resolving = was }(st.inline.resolving)
	st.inline.resolving = true
	cat = &stmtCatalog{Catalog: cat, st: st}
	body, err := resolveExpr(src, &resolveContext{cat: cat, settings: st.settings})
	if err != nil || body == nil || exprHasSublinkPlan(body) {
		return nil, err
	}
	(&folder{cat: cat}).readLiterals(body)
	return body, nil
}

func (f *folder) assignable(from, to uint32) bool {
	path, _ := f.c.FindCoercionPathway(to, from, parsefunc.CoerceAssignment)
	return path != parsefunc.PathNone
}

func collatable(c *parsefunc.Catalog, t uint32) bool {
	if elem := c.GetElementType(t); elem != 0 {
		t = elem
	}
	if base, ok := c.IsDomain(t); ok {
		t = base
	}
	info := c.Type(t)
	return info == nil || info.Category == 'S'
}

func isUntypedString(e Expr) bool {
	s, ok := e.(*StringConst)
	return ok && s.IsUntyped()
}

// readLater reports whether e is a literal that parse analysis should have read, but
// that is read when it is evaluated here.
func readLater(e Expr) bool {
	for {
		c, ok := e.(*CastExpr)
		if !ok {
			return false
		}
		if _, ok := c.Operand.(*StringConst); ok {
			return true
		}
		e = c.Operand
	}
}

// callsRoutine reports whether e is, below any casts, a call that goopg has no function
// of its own for.
func callsRoutine(e parser.Expr) bool {
	for {
		c, ok := e.(*parser.CastExpr)
		if !ok {
			break
		}
		e = c.Operand
	}
	fc, ok := e.(*parser.FuncCall)
	return ok && (fc.Operator != nil || !DispatchesByName(fc.Name.Name))
}

func exprHasCollate(e Expr) (found bool) {
	walkExprTree(e, func(e Expr) {
		_, ok := e.(*CollateExpr)
		found = found || ok
	})
	return found
}

// traits says what contain_volatile_functions, contain_mutable_functions and
// contain_nonstrict_functions find in the body of a function. known is false if it has
// something that is not known here.
func (f *folder) traits(t argTyper, e Expr) (volatile byte, strict, collate, known bool) {
	volatile, strict = 'i', true
	known = walkExprRefs(e, scopeVeto, exprVisitor{Visit: func(n Expr) bool {
		p := f.nodeProc(t, n)
		if p == nil {
			volatile, strict = 'v', false
			return false
		}
		if p.volatile == 'v' || p.volatile == 's' && volatile == 'i' {
			volatile = p.volatile
		}
		strict = strict && p.strict
		if _, ok := n.(*CollateExpr); ok {
			collate = true
		}
		// The operand of such a cast is a literal, and the whole a Const.
		c, ok := n.(*CastExpr)
		return !ok || !isUntypedString(c.Operand)
	}})
	return volatile, strict, collate, known
}

// nodeProc is the function that a node calls itself, in the terms of traits; nil for a
// node that is not known.
func (f *folder) nodeProc(t argTyper, e Expr) *foldProc {
	quiet, nonstrict := &foldProc{volatile: 'i', strict: true}, &foldProc{volatile: 'i'}
	switch x := e.(type) {
	case *IntegerConst, *NumericConst, *BooleanConst, *IntervalLit, *NullConst, *ParamRef, *CollateExpr, *CTIDExpr, *TableOidExpr:
		return quiet
	case *StringConst, *TypedStringLit:
		if _, ok := isConstForm(e); !ok {
			return &foldProc{volatile: 's', strict: true}
		}
		return quiet
	case *IsNullExpr, *IsBoolExpr, *CaseExpr, *RowExpr:
		return nonstrict
	case *BinaryOp:
		if x.Op == parser.OpAnd || x.Op == parser.OpOr {
			return nonstrict
		}
		if x.Op == parser.OpConcat {
			return f.concatProc(t, x)
		}
		plain := *x
		plain.Left, plain.Right = uncompared(x.Left), uncompared(x.Right)
		p, _ := f.procOf(t, &plain, foldOperands(&plain))
		return p
	case *IsDistinctFromExpr:
		plain := *x
		plain.Left, plain.Right = uncompared(x.Left), uncompared(x.Right)
		p, _ := f.procOf(t, &plain, foldOperands(&plain))
		return p
	case *InExpr:
		if slices.ContainsFunc(append([]Expr{x.Operand}, x.List...), func(e Expr) bool { return uncompared(e) != e }) {
			return nil
		}
	case *UnaryOp:
		if x.Op == parser.OpNot {
			return quiet
		}
	case *CastExpr:
		if x.Compared {
			return quiet
		}
		if isUntypedString(x.Operand) {
			if _, ok := isConstForm(x); !ok {
				return &foldProc{volatile: 's', strict: true}
			}
			return quiet
		}
		target := f.c.TypeOID(catalog.Type{Name: x.TargetType})
		if _, domain := f.c.IsDomain(target); target != 0 && (domain || target == t.typeOf(x.Operand)) {
			return quiet
		}
		// castProc calls more stable than is so, as it computes the values.
		if from := t.typeOf(x.Operand); target != 0 {
			if path, _ := f.c.FindCoercionPathway(target, from, parsefunc.CoerceExplicit); path == parsefunc.PathViaIO {
				if volatile := f.c.IOVolatility(from, target); volatile != 0 {
					return &foldProc{volatile: volatile, strict: true}
				}
			}
		}
		plain := *x
		plain.Typmod, plain.Assigned = 0, nil
		p, _ := f.castProc(t, &plain)
		return p
	case *FuncCall:
		switch {
		case x.Op != nil:
			return &foldProc{volatile: x.Op.Volatile, strict: x.Op.Strict}
		case x.RoutineOID != 0:
			return procForFold(t.c.Proc(x.RoutineOID))
		case x.Name == FieldSelectFuncName:
			return quiet
		}
		switch strings.TrimPrefix(strings.ToLower(x.Name), "pg_catalog.") {
		case "coalesce", "least", "greatest", "nullif", "array_construct", "row":
			return nonstrict
		case "array_subscript", "array_slice", HstoreFetchFunc, JSONBFetchFunc:
			return quiet
		case "current_catalog", "current_date", "current_role", "current_schema", "current_time", "current_timestamp",
			"current_user", "localtime", "localtimestamp", "session_user", "user":
			return &foldProc{volatile: 's', strict: true}
		}
	}
	p, _ := f.procOf(t, e, foldOperands(e))
	return p
}

// concatProc is nodeProc of ||. Those with one side of any type are stable, but SQL
// functions that are inlined: what is left is the output function of that type.
func (f *folder) concatProc(t argTyper, x *BinaryOp) *foldProc {
	p, _ := f.procOf(t, x, foldOperands(x))
	if p == nil || p.volatile != 's' {
		return p
	}
	out := &foldProc{volatile: 'i', strict: p.strict}
	for _, side := range []Expr{x.Left, x.Right} {
		if typ := t.typeOf(side); typ == parsefunc.TextOID || typ == parsefunc.UnknownOID {
			continue
		}
		c := f.nodeProc(t, &CastExpr{Operand: side, TargetType: "text"})
		if c == nil {
			return nil
		}
		if c.volatile != 'i' {
			out.volatile = c.volatile
		}
	}
	return out
}

// uncompared is the operand that an operator of two types has.
func uncompared(e Expr) Expr {
	if c, ok := e.(*CastExpr); ok && c.Compared {
		return c.Operand
	}
	return e
}
