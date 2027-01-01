package optimizer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// Casts made with CREATE CAST. The executor converts values by the names of the types
// and knows nothing of them, so the planner puts a call of the cast's function in the
// place of the CastExpr, as coerce_type does.

// userCasts returns the resolver of the database of cat if it has user casts, else nil.
func userCasts(cat catalog.Catalog) *parsefunc.Catalog {
	st := planStateOf(cat)
	if st != nil && st.noCasts {
		return nil
	}
	if im := catalog.BaseInMemory(cat); im == nil || !im.HasCasts() {
		if st != nil {
			st.noCasts = true
		}
		return nil
	}
	if c := parsefunc.NewCatalog(cat); c.HasUserCasts() {
		return c
	}
	return nil
}

// noteCatalogs notes that a system catalog is in scope. That holds for the rest of the
// statement: the columns can come out of a subquery.
func noteCatalogs(ctx *resolveContext) {
	st := planStateOf(ctx.cat)
	for c := ctx; st != nil && c != nil && !st.overCatalog; c = c.parent {
		st.overCatalog = slices.ContainsFunc(c.bindings, func(b rangeBinding) bool {
			return b.table != nil && (b.table.OID != 0 && b.table.OID < parsefunc.FirstGenbkiObjectID || b.table.Schema == "pg_catalog")
		})
	}
}

// doesNotExist reports whether err says that no function or operator takes the types.
// Some columns of the catalogs have another type than in PostgreSQL, such as text for name
// or oid, so there it is no error; without user casts nobody minds either.
func doesNotExist(cat catalog.Catalog, err error) bool {
	e, ok := err.(*parsefunc.Error)
	if !ok || e.Code != "42883" {
		return false
	}
	st := planStateOf(cat)
	return st == nil || !st.overCatalog
}

// HasUserCasts reports whether the database of cat has a cast made with CREATE CAST.
func HasUserCasts(cat catalog.Catalog) bool { return userCasts(cat) != nil }

// resolveCast is transformTypeCast.
func resolveCast(cat catalog.Catalog, pos int, operand Expr, typeName string, typmod int64) (Expr, error) {
	if elem, isArray := strings.CutSuffix(typeName, "[]"); isArray && typmod != 0 {
		return castArrayTypmod(cat, pos, operand, strings.TrimRight(elem, "[]"), typmod)
	}
	x := &CastExpr{pos: pos, Operand: operand, TargetType: typeName, SourceType: exprType(operand).Name, Typmod: typmod, Explicit: true}
	if row, err := castRecord(cat, x); err != nil || row != Expr(x) {
		return row, err
	}
	if sameTypeCast(cat, x) {
		return operand, nil
	}
	c := userCasts(cat)
	if c == nil {
		if cat == nil {
			return x, nil
		}
		if err := builtinCastError(cat, x); err != nil || !isUserTypeName(typeName) && !isUserTypeName(x.SourceType) {
			return x, err
		}
		c = parsefunc.NewCatalog(cat)
	}
	return ApplyCast(cat, c, x, parsefunc.CoerceExplicit)
}

// sameTypeCast reports a cast to the type that the operand has: coerce_type returns
// the operand, so that an index on it can be used. A cast that takes a type
// modifier away is a RelabelType.
func sameTypeCast(cat catalog.Catalog, x *CastExpr) bool {
	if cat == nil || x.Typmod != encodeTypmod(x.TargetType, exprType(x.Operand).Args) {
		return false
	}
	_, column := x.Operand.(*ColumnRef)
	_, outer := x.Operand.(*OuterColumnRef)
	_, call := x.Operand.(*FuncCall)
	if _, op := x.Operand.(*BinaryOp); !column && !outer && !call && !op {
		return false
	}
	c := parsefunc.NewCatalog(cat)
	from := certainType(c, x.Operand)
	return from != 0 && from != parsefunc.UnknownOID && from == c.TypeOID(catalog.Type{Name: x.TargetType})
}

// builtinCastError is the error of transformTypeCast if no cast between the two built-in
// types exists.
func builtinCastError(cat catalog.Catalog, x *CastExpr) error {
	c := parsefunc.NewCatalog(cat)
	target := c.TypeOID(catalog.Type{Name: x.TargetType})
	if target == 0 {
		return nil
	}
	if x.TargetType == "char" && x.Typmod != 0 {
		target = parsefunc.BpcharOID
	}
	from := certainType(c, x.Operand)
	if from == 0 || from == target || max(from, target) >= parsefunc.FirstGenbkiObjectID || c.CanCoerceType([]uint32{from}, []uint32{target}, parsefunc.CoerceExplicit) {
		return nil
	}
	return &PlanError{Pos: x.pos, Code: "42846", Message: fmt.Sprintf("cannot cast type %s to %s", c.FormatTypeBE(from), c.FormatTypeBE(target))}
}

// castTypeName is goopg's name of the type that a cast names.
func castTypeName(cat catalog.Catalog, n parser.ObjectName) string {
	name := n.Name
	if cat == nil || n.Schema == "pg_catalog" {
		return name
	}
	c := parsefunc.NewCatalog(cat)
	if n.Schema == "" {
		// A bare domain name is the first domain of that name along
		// search_path (TypenameGetTypid), named so that the executor finds
		// that one: with a.d and public.d under search_path a, public, a
		// cast to d is a.d (M0150-0116).
		if !isUserTypeName(name) {
			return name
		}
		if oid := c.TypeOID(catalog.Type{Name: name}); oid >= parsefunc.FirstGenbkiObjectID {
			if ref := c.DomainReference(oid); ref != "" {
				return ref
			}
		}
		return name
	}
	if oid := c.TypeOID(catalog.Type{Name: n.Schema + "." + name}); oid >= parsefunc.FirstGenbkiObjectID {
		return c.GoopgTypeName(oid)
	}
	return name
}

func isUserTypeName(name string) bool {
	return name != "" && name != UnknownTypeName && name != "record" && !parsefunc.IsBuiltinType(strings.TrimSuffix(name, "[]"))
}

// coerceCast is ApplyCast for a cast that the planner adds.
func coerceCast(cat catalog.Catalog, x *CastExpr, cc parsefunc.CoercionContext) (Expr, error) {
	if c := userCasts(cat); c != nil {
		return ApplyCast(cat, c, x, cc)
	}
	return x, nil
}

// ApplyCast is coerce_to_target_type for the cast x: where a user's cast decides, it
// returns the expression that computes it, else x. An explicit cast that does not exist
// is an error, for built-in types see builtinCastError.
func ApplyCast(cat catalog.Catalog, c *parsefunc.Catalog, x *CastExpr, cc parsefunc.CoercionContext) (out Expr, err error) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			out, err = x, nil
		}
	}()
	t := argTyper{c}
	target := c.TypeOID(catalog.Type{Name: x.TargetType})
	from := t.typeOf(x.Operand)
	if row, ok := x.Operand.(*RowExpr); ok && row.RowTypeOID == 0 {
		from = parsefunc.RecordOID
	}
	if base, domain := c.IsDomain(target); domain && target != 0 {
		typmod := int32(-1)
		c.GetBaseTypeAndTypmod(target, &typmod)
		x.DomainBase, x.DomainTypmod = c.GoopgTypeName(base), typmod
	}
	if target == 0 || from == parsefunc.UnknownOID || from == target && x.Assigned == nil {
		return x, nil
	}
	if from == parsefunc.RecordOID {
		if x, err = castFields(cat, c, x, target, cc); err != nil {
			return nil, err
		}
	}
	path, fn, user := c.UserCastPathway(target, from, cc)
	if !user {
		if cc == parsefunc.CoerceExplicit && isTypeKnown(t, x.Operand) && !c.CastsUncertain() && !c.CanCoerceType([]uint32{from}, []uint32{target}, cc) {
			return nil, &PlanError{Pos: x.pos, Code: "42846", Message: fmt.Sprintf("cannot cast type %s to %s", c.FormatTypeBE(from), c.FormatTypeBE(target))}
		}
		return x, nil
	}

	if st := planStateOf(cat); st != nil && st.uses != nil && !st.inView && !st.inline.resolving && path != parsefunc.PathArrayCoerce {
		st.uses.Casts = append(st.uses.Casts, [2]uint32{c.GetBaseType(from), c.GetBaseType(target)})
	}

	// The function makes the base type of a domain, with the length of the domain.
	base, domain := c.IsDomain(target)
	baseName := c.GoopgTypeName(base)
	typmod := int32(-1)
	if domain {
		c.GetBaseTypeAndTypmod(target, &typmod)
	} else if x.Assigned != nil {
		typmod = c.ColumnTypmod(target, x.Assigned.Type.Args)
	} else {
		typmod = c.ColumnTypmod(target, castTypmodArgs(x.TargetType, x.Typmod))
	}
	outer := domain || typmod >= 0 // a cast that checks the domain or the length follows

	switch path {
	case parsefunc.PathRelabel:
		if !sameDatum(c, from, base) {
			return nil, &PlanError{Pos: x.pos, Code: "0A000", Message: fmt.Sprintf("casts WITHOUT FUNCTION from type %s to type %s are not supported", c.FormatTypeBE(from), c.FormatTypeBE(target))}
		}
		return x, nil
	case parsefunc.PathViaIO:
		in := *x
		in.Operand = &CastExpr{pos: x.pos, Operand: x.Operand, TargetType: "text", SourceType: x.SourceType}
		in.SourceType = "text"
		return &in, nil
	case parsefunc.PathArrayCoerce:
		elem := &CastExpr{pos: x.pos, Operand: &CaseTestExpr{Type: catalog.Type{Name: c.GoopgTypeName(c.GetBaseElementType(from))}},
			TargetType: c.GoopgTypeName(c.GetElementType(base)), Explicit: x.Explicit}
		elem.SourceType = exprType(elem.Operand).Name
		if !domain {
			elem.Typmod = x.Typmod
		}
		in := *x
		if in.Elem, err = ApplyCast(cat, c, elem, cc); err != nil {
			return nil, err
		}
		if in.Assigned = nil; !outer {
			return &in, nil
		}
		in.TargetType, in.Typmod, in.Explicit = baseName, 0, false
		out = &in
	default:
		p := c.Proc(fn)
		if p == nil {
			return nil, &PlanError{Pos: x.pos, Code: "XX000", Message: fmt.Sprintf("cache lookup failed for function %d", fn)}
		}
		outer = domain || typmod >= 0 && len(p.ArgTypes) < 2 // else the function has applied the length
		if out, err = castCall(cat, c, x, p, base, typmod, cc, outer); err != nil {
			return nil, err
		}
	}
	if !outer {
		return out, nil
	}
	return &CastExpr{pos: x.pos, Operand: out, TargetType: x.TargetType, SourceType: baseName, Typmod: x.Typmod, Explicit: x.Explicit, Assigned: x.Assigned}, nil
}

// castCall is build_coercion_expression for COERCION_PATH_FUNC.
func castCall(cat catalog.Catalog, c *parsefunc.Catalog, x *CastExpr, p *parsefunc.ProcInfo, result uint32, typmod int32, cc parsefunc.CoercionContext, hide bool) (Expr, error) {
	args := []Expr{x.Operand}
	if len(p.ArgTypes) > 1 {
		args = append(args, foldNegative(x.pos, int64(typmod)))
	}
	if len(p.ArgTypes) > 2 {
		args = append(args, &BooleanConst{pos: x.pos, Value: cc == parsefunc.CoerceExplicit})
	}
	name := c.GoopgTypeName(result)
	call := &FuncCall{pos: x.pos, Name: p.Name, Args: args, ReturnType: name, ResultOID: result, Cast: &CastForm{TargetType: name, Explicit: x.Explicit && !hide}}
	r := c.Routine(p.OID)
	if r == nil {
		return call, nil // a built-in function
	}
	if p.Schema != "" {
		call.Name = p.Schema + "." + p.Name
	}
	call.RoutineOID, call.Cost = r.OID, routineProCost(r)
	call.Types = ActualTypes(c, r.OID, []uint32{typeOrZero(c, x.Operand), parsefunc.Int4OID, parsefunc.BoolOID}[:len(args)])
	noteRoutine(cat, r)
	return inlineResolved(cat, call)
}

func foldNegative(pos int, v int64) Expr {
	if v < 0 {
		return &UnaryOp{pos: pos, Op: parser.OpUnaryNeg, Operand: &IntegerConst{pos: pos, Value: -v}}
	}
	return &IntegerConst{pos: pos, Value: v}
}

// isTypeKnown is false for a call whose type is a guess of the planner.
func isTypeKnown(t argTyper, e Expr) bool {
	call, ok := e.(*FuncCall)
	return !ok || call.ReturnType != "" || t.expr(call) != 0
}

// sameDatum reports whether the values of two binary-coercible types are the same to
// the executor. PostgreSQL only compares their length and alignment.
func sameDatum(c *parsefunc.Catalog, a, b uint32) bool {
	kind := func(oid uint32) byte {
		t := c.Type(oid)
		if t == nil {
			return 0
		}
		switch t.TypType {
		case 'c':
			return 'c'
		case 'r', 'm':
			return t.TypType
		}
		switch oid {
		case parsefunc.Int2OID, parsefunc.Int4OID, parsefunc.Int8OID, parsefunc.OIDOID:
			return 'i'
		}
		if t.Category == 'S' || oid >= parsefunc.FirstGenbkiObjectID && t.TypType == 'b' && t.Elem == 0 {
			return 's'
		}
		return 0
	}
	k := kind(a)
	return k != 0 && k == kind(b) || readsLike(c, a, b) || readsLike(c, b, a)
}

// readsLike reports whether the input function of the user's base type t is that of
// the built-in type b, as int8in. goopg stores a value of t as its text, which the
// executor converts to b and back.
func readsLike(c *parsefunc.Catalog, t, b uint32) bool {
	user, builtin := c.Type(t), c.Type(b)
	if user == nil || builtin == nil || t < parsefunc.FirstGenbkiObjectID || user.TypType != 'b' || user.Elem != 0 || b >= parsefunc.FirstGenbkiObjectID {
		return false
	}
	return slices.ContainsFunc(c.InternalInputFunctions(t), func(body string) bool {
		return body == builtin.Name+"in" || body == builtin.Name+"_in"
	})
}

// CastOfValue returns the expression that converts a value of type from, a CaseTestExpr
// in it, to the type target. user is false if no user's cast does that.
func CastOfValue(cat catalog.Catalog, from catalog.Type, target string, args []int64, cc parsefunc.CoercionContext) (e Expr, user bool, err error) {
	c := userCasts(cat)
	if c == nil {
		return nil, false, nil
	}
	src, dst := c.TypeOID(from), c.TypeOID(catalog.Type{Name: target})
	if src == 0 || dst == 0 {
		return nil, false, nil
	}
	if _, _, user = c.UserCastPathway(dst, src, cc); !user {
		return nil, false, nil
	}
	x := &CastExpr{Operand: &CaseTestExpr{Type: from}, TargetType: target, SourceType: from.Name, Typmod: encodeTypmod(target, args)}
	e, err = ApplyCast(cat, c, x, cc)
	return e, true, err
}

// implicitUserCasts is userCasts if one of the expressions has a type from which an
// implicit user cast starts: only then built-in functions and operators can need one.
func implicitUserCasts(cat catalog.Catalog, es ...Expr) (c *parsefunc.Catalog) {
	if c = userCasts(cat); c == nil {
		return nil
	}
	for _, e := range es {
		if e != nil && c.HasImplicitUserCast(typeOrZero(c, e)) {
			return c
		}
	}
	return nil
}

// typeOrZero is the type of e, or 0 if goopg cannot tell.
func typeOrZero(c *parsefunc.Catalog, e Expr) (oid uint32) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			oid = 0
		}
	}()
	return argTyper{c}.typeOf(e)
}

// castTo converts e to the type to, by a user's cast or by one the executor knows.
func castTo(cat catalog.Catalog, c *parsefunc.Catalog, e Expr, to uint32, cc parsefunc.CoercionContext) (Expr, error) {
	from := typeOrZero(c, e)
	if from == to || to == 0 || parsefunc.IsPolymorphic(to) || to == parsefunc.AnyOID || from != parsefunc.UnknownOID && c.IsBinaryCoercible(from, to) {
		return e, nil
	}
	x := &CastExpr{pos: e.Pos(), Operand: e, TargetType: c.GoopgTypeName(to), SourceType: exprType(e).Name}
	if from == parsefunc.UnknownOID {
		x.SourceType = UnknownTypeName
	}
	return ApplyCast(cat, c, x, cc)
}

// castsByUser says whether out, which castTo made of e, is a conversion by a user's cast.
func castsByUser(cat catalog.Catalog, out, e Expr) bool {
	if out == e {
		return false
	}
	x, ok := out.(*CastExpr)
	if !ok || x.Operand != e || x.Elem != nil {
		return true
	}
	c := parsefunc.NewCatalog(cat)
	_, _, user := c.UserCastPathway(c.TypeOID(catalog.Type{Name: x.TargetType}), typeOrZero(c, e), parsefunc.CoerceImplicit)
	return user
}

// castOperands makes the coercions of make_op where an implicit user cast can take part.
// builtin is false if it did nothing: the operands or the operator are not of that kind.
func castOperands(cat catalog.Catalog, pos int, name string, args ...Expr) (out []Expr, builtin bool, err error) {
	c := implicitUserCasts(cat, args...)
	if c == nil {
		// The analyzer has left the check to the planner.
		if c = userCasts(cat); c == nil || !slices.ContainsFunc(args, func(e Expr) bool {
			t := typeOrZero(c, e)
			return t >= parsefunc.FirstGenbkiObjectID && c.HasUserCastFrom(t)
		}) {
			return args, false, nil
		}
		if _, err = c.ResolveOperator(parser.OperatorName{Name: name}, argTyper{c}.args(args)); err != nil {
			if doesNotExist(cat, err) {
				return nil, false, analysisError(pos, err)
			}
		}
		return args, false, nil
	}
	o, err := c.ResolveOperator(parser.OperatorName{Name: name}, argTyper{c}.args(args))
	if err != nil {
		if e, ok := err.(*parsefunc.Error); ok && e.Code != "0A000" && (e.Code != "42883" || doesNotExist(cat, err)) {
			return nil, false, analysisError(pos, err)
		}
		return args, false, nil
	}
	if !o.Builtin || o.OperInfo == nil {
		return args, false, nil
	}
	declared := []uint32{o.Left, o.Right}[2-len(args):]
	out = make([]Expr, len(args))
	for i, a := range args {
		if out[i], err = castTo(cat, c, a, declared[i], parsefunc.CoerceImplicit); err != nil {
			return nil, false, err
		}
		builtin = builtin || castsByUser(cat, out[i], a)
	}
	if !builtin {
		return args, false, nil // the analyzer makes the conversions of built-in casts
	}
	return out, true, nil
}

// castBuiltinOperator is make_op for a built-in operator with an operand that a user's
// cast converts; nil if there is none.
func castBuiltinOperator(cat catalog.Catalog, pos int, code parser.OpCode, args []Expr) (Expr, error) {
	if code == parser.OpLike || code == parser.OpNotLike {
		if _, ok := args[len(args)-1].(*LikeEscapePattern); ok {
			return nil, nil
		}
	}
	name := parsefunc.BinaryOpNames[code]
	if len(args) == 1 {
		name = map[parser.OpCode]string{parser.OpUnaryNeg: "-", parser.OpUnaryPos: "+", parser.OpBitNot: "~"}[code]
	}
	if name == "" {
		return nil, nil
	}
	in, builtin, err := castOperands(cat, pos, name, args...)
	if !builtin || err != nil {
		return nil, err
	}
	if len(in) == 1 {
		return &UnaryOp{pos: pos, Op: code, Operand: in[0]}, nil
	}
	if e := builtinOperatorImpl(cat, pos, code, in[0], in[1]); e != nil {
		return e, nil
	}
	b := &BinaryOp{pos: pos, Op: code, Left: in[0], Right: in[1]}
	switch code {
	case parser.OpAdd, parser.OpSub, parser.OpMul, parser.OpDiv, parser.OpMod:
		b.ResultType = exprType(b).Name
	}
	return b, nil
}

// castNode makes the coercions of the arguments of e, which is resolved otherwise, where
// a user's cast takes part: what goopg evaluates by itself knows only built-in types.
func castNode(cat catalog.Catalog, e Expr) (Expr, error) {
	if e == nil || cat == nil {
		return e, nil
	}
	switch x := e.(type) {
	case *FuncCall:
		if x.RoutineOID != 0 || x.Op != nil || x.Operator != "" || x.Star || x.Variadic || x.Cast != nil || len(x.Args) == 0 {
			return e, nil
		}
		what := ""
		switch x.Name {
		case "coalesce", "greatest", "least":
			what = strings.ToUpper(x.Name)
		case "array_construct":
			what = "ARRAY"
		case "nullif":
			if e, err := userNullIf(cat, x); e != nil || err != nil {
				return e, err
			}
			in, ok, err := castOperands(cat, x.pos, "=", x.Args...)
			if !ok || err != nil {
				return e, err
			}
			return x.withArgs(in), nil
		default:
			return castBuiltinCall(cat, x)
		}
		in, err := castToCommon(cat, what, x.Args)
		if in == nil || err != nil {
			return e, err
		}
		return x.withArgs(in), nil
	case *CaseExpr:
		return castCase(cat, x)
	case *IsDistinctFromExpr:
		if e, err := userDistinct(cat, x); e != nil || err != nil {
			return e, err
		}
		in, ok, err := castOperands(cat, x.pos, "=", x.Left, x.Right)
		if !ok || err != nil {
			return e, err
		}
		c := *x
		c.Left, c.Right = in[0], in[1]
		return &c, nil
	case *InExpr:
		return castIn(cat, x)
	}
	return e, nil
}

// castBuiltinCall is make_fn_arguments for a function that the executor finds by name.
func castBuiltinCall(cat catalog.Catalog, x *FuncCall) (Expr, error) {
	schema, name := "", x.Name
	if s, n, ok := strings.Cut(name, "."); ok {
		schema, name = s, n
	}
	if unlistedFuncNames[name] || strings.HasPrefix(name, "__goopg") || schema != "" && schema != "pg_catalog" {
		return x, nil
	}
	switch {
	case name == "unnest" && len(x.Args) > 1: // is several calls, transformRangeFunction
		return x, nil
	case name == "satisfies_hash_partition": // the array of VARIADIC may have been empty
		return x, nil
	}
	c := userCasts(cat)
	if c == nil || !slices.ContainsFunc(x.Args, func(a Expr) bool { return c.HasUserCastFrom(typeOrZero(c, a)) }) {
		return x, nil
	}
	in, err := castArguments(cat, c, x.pos, parsefunc.FuncName{Schema: schema, Name: name}, x.Args)
	if in == nil || err != nil {
		return x, err
	}
	return x.withArgs(in), nil
}

func castArguments(cat catalog.Catalog, c *parsefunc.Catalog, pos int, name parsefunc.FuncName, args []Expr) ([]Expr, error) {
	given := argTyper{c}.args(args)
	fn, err := c.ResolveFunction(name, given)
	if err != nil {
		if e, ok := err.(*parsefunc.Error); ok && (e.Code == "42725" || doesNotExist(cat, err)) {
			return nil, analysisError(pos, err)
		}
		return nil, nil
	}
	if fn.Coercion != nil || fn.NVArgs > 0 {
		return nil, nil
	}
	out := make([]Expr, len(args))
	for i, a := range args {
		out[i] = a
		if _, _, user := c.UserCastPathway(fn.Declared[i], given[i].Type, parsefunc.CoerceImplicit); user {
			if out[i], err = castTo(cat, c, a, fn.Declared[i], parsefunc.CoerceImplicit); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// castAggregateArgs is castBuiltinCall for the arguments of an aggregate or a window
// function; nil arguments follow the others.
func castAggregateArgs(cat catalog.Catalog, pos int, name parser.ObjectName, args ...*Expr) error {
	var in []Expr
	for _, a := range args {
		if *a != nil {
			in = append(in, *a)
		}
	}
	c := implicitUserCasts(cat, in...)
	if c == nil {
		fc := &FuncCall{pos: pos, Args: in}
		if err := checkBuiltinCall(fc, name, false, cat); err != nil || fc.Math != nil {
			return err
		}
		for i, a := range fc.Args {
			*args[i] = a // a literal has the type of the parameter now
		}
		return nil
	}
	out, err := castArguments(cat, c, pos, parsefunc.FuncName{Schema: name.Schema, Name: name.Name}, in)
	if out == nil || err != nil {
		return err
	}
	for i := range out {
		*args[i] = out[i]
	}
	return nil
}

// castToCommon is select_common_type and coerce_to_common_type. It returns nil if no
// user cast is concerned and selectCommonType knows the types.
func castToCommon(cat catalog.Catalog, context string, es []Expr) ([]Expr, error) {
	c := implicitUserCasts(cat, es...)
	builtin := c == nil
	if builtin {
		if cat == nil || allModelled(es) {
			return nil, nil
		}
		c = parsefunc.NewCatalog(cat)
	}
	types := make([]uint32, len(es))
	same := true
	for i, e := range es {
		if types[i] = typeOrZero(c, e); types[i] == 0 {
			return nil, nil
		}
		same = same && types[i] == types[0]
	}
	if same {
		return nil, nil
	}
	common := c.SelectCommonType(types)
	if common == 0 {
		for i := range types {
			if i == 0 || c.SelectCommonType(types[:i+1]) != 0 {
				continue
			}
			return nil, &PlanError{Pos: exprStartPos(es[i]), Code: "42804", Message: fmt.Sprintf("%s types %s and %s cannot be matched",
				context, c.FormatTypeBE(c.SelectCommonType(types[:i])), c.FormatTypeBE(types[i]))}
		}
	}
	out := make([]Expr, len(es))
	user := false
	for i, e := range es {
		if !c.CanCoerceType(types[i:i+1], []uint32{common}, parsefunc.CoerceImplicit) {
			if context == "CASE" {
				context = "CASE/WHEN"
				if i == 0 {
					context = "CASE/ELSE"
				}
			}
			return nil, &PlanError{Pos: exprStartPos(e), Code: "42846", Message: fmt.Sprintf("%s could not convert type %s to %s",
				context, c.FormatTypeBE(types[i]), c.FormatTypeBE(common))}
		}
		var err error
		if out[i], err = castTo(cat, c, e, common, parsefunc.CoerceImplicit); err != nil {
			return nil, err
		}
		user = user || castsByUser(cat, out[i], e)
		if builtin && out[i] == e && types[i] != common && c.GetElementType(common) == 0 && !isOpenParam(e) {
			out[i] = &CastExpr{pos: e.Pos(), Operand: e, TargetType: c.GoopgTypeName(common), SourceType: exprType(e).Name}
		}
	}
	if !user && !builtin {
		return nil, nil
	}
	return out, nil
}

func castCase(cat catalog.Catalog, x *CaseExpr) (Expr, error) {
	if x.PlaceHolder {
		return x, nil
	}
	if c, err := userCase(cat, x); err != nil {
		return nil, err
	} else if c != nil {
		x = c
	}
	results := make([]Expr, 0, len(x.Whens)+1) // ELSE comes first in transformCaseExpr
	if x.Else != nil {
		results = append(results, x.Else)
	} else {
		results = append(results, &NullConst{pos: x.pos, Type: unknownType()})
	}
	for _, w := range x.Whens {
		results = append(results, w.Then)
	}
	common, err := castToCommon(cat, "CASE", results)
	if err != nil {
		return nil, err
	}
	c := *x
	c.Whens = append([]CaseWhen(nil), x.Whens...)
	changed := common != nil
	if changed {
		if x.Else != nil {
			c.Else = common[0]
		}
		for i := range c.Whens {
			c.Whens[i].Then = common[i+1]
		}
	}
	if x.Operand != nil && !x.Tests {
		// Every WHEN has its own operator, so the operand can have to be converted to
		// several types.
		operands, whens := make([]Expr, len(x.Whens)), make([]Expr, len(x.Whens))
		cast, same := false, true
		for i, w := range x.Whens {
			in, ok, err := castOperands(cat, w.When.Pos(), "=", x.Operand, w.When)
			if err != nil {
				return nil, err
			}
			cast = cast || ok
			operands[i], whens[i] = in[0], in[1]
			same = same && (in[0] == operands[0] || exprEqual(in[0], operands[0]))
		}
		switch {
		case cast && same:
			changed = true
			c.Operand = operands[0]
			for i := range c.Whens {
				c.Whens[i].When = whens[i]
			}
		case cast:
			// The operand is evaluated once, and each WHEN converts its value.
			value := caseOperand(cat, x.Operand, false)
			if _, constant := isConstForm(x.Operand); constant || value == nil {
				c.Operand = nil
			} else {
				c.Tests = true
				for i, w := range x.Whens {
					in, _, err := castOperands(cat, w.When.Pos(), "=", value, w.When)
					if err != nil {
						return nil, err
					}
					operands[i], whens[i] = in[0], in[1]
				}
			}
			changed = true
			for i := range c.Whens {
				c.Whens[i].When = &BinaryOp{pos: whens[i].Pos(), Op: parser.OpEq, Left: operands[i], Right: whens[i]}
			}
		}
	}
	if !changed {
		return x, nil
	}
	return &c, nil
}

// castIn is transformAExprIn and make_scalar_array_op.
func castIn(cat catalog.Catalog, x *InExpr) (Expr, error) {
	op := parser.OpEq
	switch {
	case x.AnyOp != 0:
		op = x.AnyOp
	case x.NotEqualAny || x.Negated && !x.Quantified:
		op = parser.OpNe
	}
	name := parsefunc.BinaryOpNames[op]
	if x.Plan != nil {
		columns := visibleColumns(x.Plan)
		if _, row := x.Operand.(*RowExpr); row || len(columns) != 1 || name == "" {
			return x, nil
		}
		column := &CaseTestExpr{Type: columns[0].Type}
		in, ok, err := castOperands(cat, x.pos, name, x.Operand, column)
		if !ok || err != nil {
			return x, err
		}
		if castsByUser(cat, in[1], column) {
			return nil, &PlanError{Pos: x.pos, Code: "0A000", Message: "a user-defined cast of the result of a subquery in IN, ANY or ALL is not supported",
				Hint: "Write the cast in the subquery."}
		}
		c := *x
		c.Operand = in[0]
		return &c, nil
	}
	if x.Quantified && !x.SplicedArray && len(x.List) == 1 && name != "" {
		c := implicitUserCasts(cat, x.Operand, arrayElement(cat, x.List[0]))
		if c == nil {
			return x, nil
		}
		o, err := c.ResolveOperator(parser.OperatorName{Name: name, Quantifier: "ANY"}, argTyper{c}.args([]Expr{x.Operand, x.List[0]}))
		if err != nil {
			return nil, analysisError(x.pos, err)
		}
		if !o.Builtin || o.OperInfo == nil {
			return x, nil
		}
		y := *x
		if y.Operand, err = castTo(cat, c, x.Operand, o.Left, parsefunc.CoerceImplicit); err != nil {
			return nil, err
		}
		if t := c.Type(o.Right); t != nil && t.Array != 0 && !parsefunc.IsPolymorphic(o.Right) {
			var arr Expr
			if arr, err = castTo(cat, c, x.List[0], t.Array, parsefunc.CoerceImplicit); err != nil {
				return nil, err
			}
			y.List = []Expr{arr}
		}
		if !castsByUser(cat, y.Operand, x.Operand) && !castsByUser(cat, y.List[0], x.List[0]) {
			return x, nil
		}
		return &y, nil
	}
	all := append([]Expr{x.Operand}, x.List...)
	c := implicitUserCasts(cat, all...)
	if c == nil || name == "" {
		return x, nil
	}
	types := make([]uint32, len(all))
	for i, e := range all {
		if types[i] = typeOrZero(c, e); types[i] == 0 {
			return x, nil
		}
	}
	if common := c.SelectCommonType(types); common != 0 && common != parsefunc.RecordOID && c.VerifyCommonType(common, types) {
		y := *x
		in := make([]Expr, len(all))
		user := false
		for i, e := range all {
			var err error
			if in[i], err = castTo(cat, c, e, common, parsefunc.CoerceImplicit); err != nil {
				return nil, err
			}
			user = user || castsByUser(cat, in[i], e)
		}
		if !user {
			return x, nil
		}
		y.Operand, y.List = in[0], in[1:]
		return &y, nil
	}
	// Each item is compared by an operator of its own, and has the operand for itself,
	// like in transformAExprIn.
	join := parser.OpOr
	if x.Negated != x.AllOp {
		join = parser.OpAnd
	}
	var out Expr
	for _, item := range x.List {
		in, _, err := castOperands(cat, x.pos, name, x.Operand, item)
		if err != nil {
			return nil, err
		}
		var test Expr = &BinaryOp{pos: x.pos, Op: op, Left: in[0], Right: in[1]}
		if out == nil {
			out = test
		} else {
			out = &BinaryOp{pos: x.pos, Op: join, Left: out, Right: test}
		}
	}
	return out, nil
}

// arrayElement stands for an element of the array e.
func arrayElement(cat catalog.Catalog, e Expr) Expr {
	c := parsefunc.NewCatalog(cat)
	t := c.GetBaseElementType(typeOrZero(c, e))
	if t == 0 {
		return nil
	}
	return &CaseTestExpr{Type: catalog.Type{Name: c.GoopgTypeName(t)}}
}

// setOpUserCasts is setOpUnifyBranches for the columns that a user's cast concerns. It
// returns the types that the branches have to be converted to, "" for the others.
func setOpUserCasts(cat catalog.Catalog, what string, left, right Node) (Node, Node, error) {
	if userCasts(cat) == nil {
		return left, right, nil
	}
	ls, rs := left.Output(), right.Output()
	lt, rt := columnRefs(ls), columnRefs(rs)
	for _, side := range []struct {
		n    Node
		refs []Expr
	}{{left, lt}, {right, rt}} {
		if p, ok := side.n.(*Project); ok {
			for i, e := range p.Targets {
				side.refs[i].(*ColumnRef).pos = exprStartPos(e)
			}
		}
	}
	untyped := func(n Node, i int) bool { // a literal takes the type of the other side
		p, ok := n.(*Project)
		return ok && i < len(p.Targets) && isUnknownTypedArg(p.Targets[i])
	}
	changed := false
	for i := range min(len(ls), len(rs)) {
		if untyped(left, i) || untyped(right, i) {
			continue
		}
		in, err := castToCommon(cat, what, []Expr{lt[i], rt[i]})
		if err != nil {
			return nil, nil, err
		}
		if in != nil {
			lt[i], rt[i], changed = in[0], in[1], true
		}
	}
	if !changed {
		return left, right, nil
	}
	project := func(n Node, targets []Expr) Node {
		schema := append(Schema(nil), n.Output()...)
		for i, e := range targets {
			if _, plain := e.(*ColumnRef); !plain {
				schema[i].Type = exprType(e)
			}
		}
		return &Project{pos: n.Pos(), Child: n, Targets: targets, schema: schema}
	}
	return project(left, lt), project(right, rt), nil
}

func columnRefs(s Schema) []Expr {
	out := make([]Expr, len(s))
	for i, c := range s {
		out[i] = &ColumnRef{Index: i, Name: c.Name, Type: c.Type, SourceTableIdx: c.SourceTableIdx}
	}
	return out
}

// castValuesColumn is coerceValuesColumn for a column that a user's cast concerns.
func castValuesColumn(cat catalog.Catalog, rows [][]Expr, col int) error {
	cells := make([]Expr, len(rows))
	for r := range rows {
		cells[r] = rows[r][col]
	}
	if userCasts(cat) == nil && allModelled(cells) {
		return nil
	}
	in, err := castToCommon(cat, "VALUES", cells)
	for r := range in {
		rows[r][col] = in[r]
	}
	return err
}

// castFields is coerce_record_to_complex: a row constructor that becomes a value of a
// composite type has its fields cast as the row is.
func castFields(cat catalog.Catalog, c *parsefunc.Catalog, x *CastExpr, target uint32, cc parsefunc.CoercionContext) (*CastExpr, error) {
	elems, ok := anonymousRowElems(x.Operand)
	if !ok || !c.HasUserCasts() {
		return x, nil
	}
	base, _ := c.IsDomain(target)
	fields, ok := compositeTypeFields(cat, catalog.Type{Name: c.GoopgTypeName(base)})
	if !ok || len(fields) != len(elems) {
		return x, nil
	}
	in := append([]Expr(nil), elems...)
	changed := false
	for i, e := range elems {
		to := c.TypeOID(fields[i].typ)
		if _, _, user := c.UserCastPathway(to, typeOrZero(c, e), cc); !user {
			continue
		}
		var err error
		f := &CastExpr{pos: e.Pos(), Operand: e, TargetType: c.GoopgTypeName(to), SourceType: exprType(e).Name, Explicit: cc == parsefunc.CoerceExplicit}
		if in[i], err = ApplyCast(cat, c, f, cc); err != nil {
			return nil, err
		}
		changed = true
	}
	if !changed {
		return x, nil
	}
	out := *x
	switch row := x.Operand.(type) {
	case *RowExpr:
		r := *row
		r.Elems, r.Types = in, make([]catalog.Type, len(in))
		for i, e := range in {
			r.Types[i] = exprType(e)
		}
		out.Operand = &r
	case *FuncCall:
		out.Operand = row.withArgs(in)
	}
	return &out, nil
}

// SelectField is the field that x takes from arg.
func SelectField(cat catalog.Catalog, x *parser.FieldSelect, arg Expr) (Expr, error) {
	return fieldSelectOnArg(x, arg, &resolveContext{cat: cat})
}

// ApplyUserCasts applies the user's casts at the root of e, which was not made by the
// planner.
func ApplyUserCasts(cat catalog.Catalog, e Expr) (Expr, error) {
	switch x := e.(type) {
	case *CastExpr:
		return resolveCast(cat, x.pos, x.Operand, x.TargetType, x.Typmod)
	case *UnaryOp:
		return castOperator(cat, x.pos, x.Op, []Expr{x.Operand}, e)
	case *BinaryOp:
		return castOperator(cat, x.pos, x.Op, []Expr{x.Left, x.Right}, e)
	}
	return castNode(cat, e)
}

func castOperator(cat catalog.Catalog, pos int, code parser.OpCode, args []Expr, e Expr) (Expr, error) {
	switch code {
	case parser.OpAnd, parser.OpOr, parser.OpNot:
		out, changed, err := resolveOverloadedOperator(cat, operands{}, pos, code, args...)
		if changed || err != nil {
			return out, err
		}
		return e, nil
	}
	out, err := castBuiltinOperator(cat, pos, code, args)
	if out == nil {
		out = e
	}
	return out, err
}

// Uses says which functions and casts (source and target) of users a query needs.
type Uses struct {
	Routines []uint32
	Casts    [][2]uint32
}

// UsesOf plans s to find them. The views in s have their own.
func UsesOf(s *parser.SelectStmt, cat catalog.Catalog) (Uses, error) {
	cat = withPlanState(cat)
	u := &Uses{}
	planStateOf(cat).uses = u
	_, err := PlanSchemaOnly(s, cat)
	return *u, err
}

// castCallArgs casts the arguments of a call of a built-in function where that takes a
// user's cast, before the call is planned.
func castCallArgs(cat catalog.Catalog, pos int, name parser.ObjectName, args []parser.Expr, resolve func(parser.Expr) (Expr, error)) ([]parser.Expr, error) {
	if strings.EqualFold(name.Name, "unnest") && len(args) > 1 { // is several calls
		return args, nil
	}
	c := userCasts(cat)
	if c == nil || len(args) == 0 || !parsefunc.IsBuiltinFunction(name.Name) {
		return args, nil
	}
	in := make([]Expr, len(args))
	concerned := false
	for i, a := range args {
		e, err := resolve(a)
		if err != nil {
			return args, nil // reported by the planning of the call
		}
		in[i] = e
		concerned = concerned || c.HasUserCastFrom(typeOrZero(c, e))
	}
	if !concerned {
		return args, nil
	}
	given := argTyper{c}.args(in)
	fn, err := c.ResolveFunction(parsefunc.FuncName{Schema: name.Schema, Name: name.Name}, given)
	if err != nil {
		if e, ok := err.(*parsefunc.Error); ok && (e.Code == "42725" || doesNotExist(cat, err)) {
			return nil, analysisError(pos, err)
		}
		return args, nil
	}
	out := slices.Clone(args)
	for i, a := range args {
		if i >= len(fn.Declared) {
			break
		}
		if _, _, user := c.UserCastPathway(fn.Declared[i], given[i].Type, parsefunc.CoerceImplicit); user {
			out[i] = parser.NewCastExpr(a.Pos(), a, parser.ObjectName{Name: c.GoopgTypeName(fn.Declared[i])}, nil)
		}
	}
	return out, nil
}

// AnonymousRow is the elements of a ROW constructor.
func AnonymousRow(e Expr) ([]Expr, bool) {
	if r, ok := e.(*RowExpr); ok && r.RowTypeOID != 0 {
		return nil, false
	}
	return anonymousRowElems(e)
}
