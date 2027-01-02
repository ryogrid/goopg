package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// routineCall is a call as it is written.
type routineCall struct {
	pos      int
	name     parser.ObjectName
	args     []parser.Expr
	argNames []string
	variadic bool // the last argument is marked VARIADIC
	call     bool // CALL
}

func funcCallAsWritten(x *parser.FuncCall) routineCall {
	rc := routineCall{pos: x.Pos(), name: x.Name, args: x.Args, argNames: x.ArgNames, variadic: x.ExplicitArray()}
	if x.VariadicArray != nil {
		n := len(x.Args)
		for n > 0 && x.Variadic[n-1] {
			n--
		}
		rc.args = append(x.Args[:n:n], x.VariadicArray)
		rc.variadic = true
	}
	return rc
}

// boundCall is what a routineCall means.
type boundCall struct {
	// routine is nil for a built-in function. Its polymorphic types are
	// replaced by those of this call; types is set when there were any.
	routine *catalog.Routine
	types   *RoutineTypes
	// args are the values of all input parameters. For a built-in function
	// they are builtinArgs.
	args        []Expr
	builtinArgs []parser.Expr
	cast        string // the type that a cast written as a call converts to
	result      uint32
	variadic    bool // VARIADIC array given to a parameter of type "any"
}

// RoutineTypes replaces the declared types of a polymorphic routine in one call.
type RoutineTypes struct {
	Args   []catalog.Type
	Return catalog.Type
}

// Apply returns r with these types.
func (t *RoutineTypes) Apply(r *catalog.Routine) *catalog.Routine {
	if t == nil || len(t.Args) != len(r.ArgTypes) {
		return r
	}
	cp := *r
	cp.ArgTypes, cp.ReturnType = t.Args, t.Return
	cp.PolymorphicResult = r.PolymorphicResult || parsefunc.IsPolymorphic(builtinTypes().TypeOID(r.ReturnType))
	return &cp
}

// unlistedFuncNames are the calls that goopg's parser makes of syntax, and the
// functions of extensions, that the executor knows by name.
var unlistedFuncNames = map[string]bool{
	"array_assign_slice": true, "array_assign_subscript": true, "field_store": true, "array_construct": true, "array_slice": true, "array_subscript": true, "jsonb_assign_subscript": true, HstoreFetchFunc: true, HstoreAssignFunc: true, JSONBFetchFunc: true,
	"coalesce": true, "greatest": true, "least": true, "nullif": true, "row": true, "grouping": true, "merge_action": true,
	"current_catalog": true, "current_date": true, "current_role": true, "current_time": true, "current_timestamp": true,
	"localtime": true, "localtimestamp": true, "user": true,
	"json_array": true, "json_exists": true, "json_object": true, "json_query": true, "json_scalar": true, "json_serialize": true, "json_value": true,
	"xmlconcat": true, "xmlelement": true, "xmlexists": true, "xmlforest": true, "xmlparse": true, "xmlpi": true, "xmlroot": true, "xmlserialize": true,
	"bt_index_check": true, "bt_index_parent_check": true, "verify_heapam": true, "digest": true,
	"injection_points_attach": true, "injection_points_detach": true, "injection_points_wakeup": true,
	"goopg_partition_convert": true, "goopg_partition_state": true, "goopg_partition_stray": true,
	parser.JSONIsPredicateFunc: true, // IS [NOT] JSON (M0150-0085)
}

// functionWatch is SearchPathCatalog.OnFunction, nil if nobody asks.
func functionWatch(cat catalog.Catalog) func(int, uint32, bool) {
	if sp := searchPathOf(cat); sp != nil {
		return sp.OnFunction
	}
	return nil
}

// systemCall is a call that bindRoutineCall left to the dispatch by name, without
// the schema pg_catalog: that only says that no function of a user is meant.
func systemCall(x *parser.FuncCall) *parser.FuncCall {
	if x.Name.Schema != "pg_catalog" {
		return x
	}
	c := *x
	c.Name.Schema = ""
	c.CatalogWritten = true
	return &c
}

// starWatch is SearchPathCatalog.OnStar.
func starWatch(cat catalog.Catalog) func(int, []parser.ResTarget) {
	if sp := searchPathOf(cat); sp != nil {
		return sp.OnStar
	}
	return nil
}

// pauseWatch stops the reports of functions, operators and stars until the returned
// function is called: what is resolved now is no part of the watched text.
func pauseWatch(cat catalog.Catalog) func() {
	sp := searchPathOf(cat)
	if sp == nil || sp.OnFunction == nil && sp.OnUserOperator == nil {
		return func() {}
	}
	f, o, s := sp.OnFunction, sp.OnUserOperator, sp.OnStar
	sp.OnFunction, sp.OnUserOperator, sp.OnStar = nil, nil, nil
	return func() { sp.OnFunction, sp.OnUserOperator, sp.OnStar = f, o, s }
}

// DispatchesByName reports whether the executor finds the function behind the
// name itself, among PostgreSQL's built-in functions and types and goopg's own.
func DispatchesByName(name string) bool {
	return unlistedFuncNames[name] || parsefunc.IsBuiltinFunction(name) || parsefunc.IsBuiltinType(name)
}

// bindRoutineCall is ParseFuncOrColumn for a name that a routine of the user
// has or nothing, and expand_function_arguments. It returns nil when goopg's
// dispatch by name decides: the name is that of a built-in function only, or
// the call can be `column(row)`. resolve resolves an argument.
func bindRoutineCall(cat catalog.Catalog, rc routineCall, resolve func(parser.Expr) (Expr, error)) (*boundCall, error) {
	if cat == nil {
		return nil, nil
	}
	user, known := false, DispatchesByName(rc.name.Name)
	if rs := cat.Routines(); rs != nil {
		user = rs.HasName(rc.name.Name)
	}
	watch := functionWatch(cat)
	if watch != nil && (catalog.IsStoredName(rc.name.Schema) || !parsefunc.IsBuiltinFunction(rc.name.Name) && !user) {
		watch = nil
	}
	if watch == nil && !user && known && !rc.call && (rc.argNames == nil || unlistedFuncNames[rc.name.Name]) {
		return nil, nil
	}
	c := parsefunc.NewCatalog(cat)
	if rc.argNames == nil && known && !rc.call && !c.HasUserRoutine(rc.name.Schema, rc.name.Name) {
		if watch != nil {
			watch(rc.pos, 0, true) // a built-in function; its arguments are not looked at here
		}
		return nil, nil
	}
	args := make([]Expr, len(rc.args))
	for i, a := range rc.args {
		var err error
		if args[i], err = resolve(a); err != nil {
			return nil, err
		}
	}
	name := parsefunc.FuncName{Schema: rc.name.Schema, Name: rc.name.Name, ArgNames: givenNames(rc.argNames), Variadic: rc.variadic, Call: rc.call}
	return bindFunction(cat, c, rc, name, args, resolve)
}

// resolveRoutineCall resolves a call that bindRoutineCall binds. ok is false
// for the calls that the executor dispatches by name. The arguments are over ctx.
func resolveRoutineCall(cat catalog.Catalog, ctx *resolveContext, x *parser.FuncCall, resolve func(parser.Expr) (Expr, error)) (e Expr, ok bool, err error) {
	if x.Operator != nil {
		return nil, false, nil
	}
	bc, err := bindRoutineCall(cat, funcCallAsWritten(x), resolve)
	if err != nil {
		return nil, false, err
	}
	if bc == nil {
		return columnProjection(cat, x, resolve)
	}
	if bc.builtinArgs != nil {
		y := *x
		y.Args, y.ArgNames, y.Variadic, y.VariadicArray = bc.builtinArgs, nil, nil, nil
		e, err = resolve(&y)
		return e, err == nil, err
	}
	if err := checkPlainFunction(x); err != nil {
		return nil, false, err
	}
	if bc.cast != "" {
		return &CastExpr{pos: x.Pos(), Operand: bc.args[0], TargetType: bc.cast, SourceType: exprType(bc.args[0]).Name, Explicit: true}, true, nil
	}
	if err := bc.collate(ctx, x.Args); err != nil {
		return nil, false, err
	}
	noteRoutine(cat, bc.routine)
	e, err = inlineResolved(cat, bc.call(x.Pos(), x.Name.String()))
	return e, err == nil, err
}

// noteRoutine is max_parallel_hazard for a function of a user: the parse tree is
// searched, so a function counts that is inlined later.
func noteRoutine(cat catalog.Catalog, r *catalog.Routine) {
	st := planStateOf(cat)
	if st == nil || r == nil {
		return
	}
	if r.Parallel != "s" && r.Parallel != "r" {
		st.parallelUnsafe = true
	}
	if st.uses != nil && !st.inView && !st.inline.resolving {
		st.uses.Routines = append(st.uses.Routines, r.OID)
	}
}

func (bc *boundCall) call(pos int, name string) *FuncCall {
	return &FuncCall{pos: pos, Name: name, Args: bc.args, Variadic: bc.variadic, ReturnType: typeNameWithArray(bc.routine.ReturnType),
		RoutineOID: bc.routine.OID, ResultOID: bc.result, Types: bc.types, Record: outRecordOf(bc.types.Apply(bc.routine)), Cost: routineProCost(bc.routine), Volatile: scalarVolatility(bc.routine), Collation: bc.routine.InputCollation}
}

// ResolveRoutineCall is resolveRoutineCall for the expressions of PL/pgSQL,
// which are not planned.
func ResolveRoutineCall(cat catalog.Catalog, x *parser.FuncCall, resolve func(parser.Expr) (Expr, error)) (Expr, bool, error) {
	return resolveRoutineCall(cat, &resolveContext{cat: cat}, x, resolve)
}

// BindFuncCall binds a call in an expression that was resolved without a
// catalog. It returns nil when no routine of a user is meant.
func BindFuncCall(cat catalog.Catalog, x *FuncCall) (*FuncCall, error) {
	cat = withPlanState(cat)
	name := parser.ObjectName{Name: x.Name}
	if schema, f, ok := strings.Cut(x.Name, "."); ok {
		name = parser.ObjectName{Schema: schema, Name: f}
	}
	rc := routineCall{pos: x.Pos(), name: name, variadic: x.Variadic}
	ctx := &resolveContext{cat: cat, settings: DefaultPlannerSettings()}
	bc, err := bindFunction(cat, parsefunc.NewCatalog(cat), rc, parsefunc.FuncName{Schema: name.Schema, Name: name.Name, Variadic: x.Variadic},
		slices.Clone(x.Args), func(a parser.Expr) (Expr, error) { return resolveExpr(a, ctx) })
	if err != nil || bc == nil || bc.routine == nil {
		return nil, err
	}
	bc.routine = bc.routine.WithInputCollation(x.Collation)
	return bc.call(x.Pos(), x.Name), nil
}

// Routine returns the user's function that the call is bound to, or nil.
func (x *FuncCall) Routine(cat catalog.Catalog) *catalog.Routine {
	if x.RoutineOID == 0 || cat == nil {
		return nil
	}
	rs := cat.Routines()
	if rs == nil {
		return nil
	}
	r := rs.LookupByOID(x.RoutineOID)
	if r == nil {
		return nil
	}
	return x.Types.Apply(r).WithInputCollation(x.Collation)
}

// givenNames drops the entries of the positional arguments.
func givenNames(names []string) []string {
	for i, n := range names {
		if n != "" {
			return names[i:]
		}
	}
	return nil
}

func bindFunction(cat catalog.Catalog, c *parsefunc.Catalog, rc routineCall, name parsefunc.FuncName, args []Expr, resolve func(parser.Expr) (Expr, error)) (bc *boundCall, err error) {
	defer func() {
		if p := recover(); p != nil {
			u, ok := p.(parsefunc.Unresolved)
			if !ok {
				panic(p)
			}
			bc, err = nil, &PlanError{Pos: rc.pos, Code: "0A000", Message: "cannot resolve function " + name.String() + ": " + u.Reason}
		}
	}()
	t := argTyper{c}
	given := t.args(args)
	fn, err := c.ResolveFunction(name, given)
	if err != nil {
		if e, ok := err.(*parsefunc.Error); ok && e.Code == "42883" && !rc.call && len(args) == 1 && name.Schema == "" && !rc.variadic &&
			name.ArgNames == nil && c.IsRowType(given[0].Type) && c.HasField(given[0].Type, name.Name) {
			return nil, nil
		}
		return nil, analysisError(rc.pos, err)
	}
	if fn.Coercion != nil {
		return &boundCall{args: args, cast: c.GoopgTypeName(fn.Result), result: fn.Result}, nil
	}
	if watch := functionWatch(cat); watch != nil {
		watch(rc.pos, fn.OID, fn.OID < parsefunc.FirstGenbkiObjectID)
		defer pauseWatch(cat)() // the defaults have positions of another text
	}
	defaults, err := parseDefaults(fn, rc.call)
	if err != nil {
		return nil, err
	}
	if fn.OID < parsefunc.FirstGenbkiObjectID || fn.Kind == 'a' {
		if name.ArgNames == nil {
			return nil, nil
		}
		in := make([]parser.Expr, len(fn.Params))
		for i, p := range fn.Params {
			if i < len(rc.args) {
				in[p] = rc.args[i]
			} else {
				in[p] = defaults[p]
			}
		}
		return &boundCall{builtinArgs: in}, nil
	}
	r := c.Routine(fn.OID)
	if r == nil {
		parsefunc.Fail("its catalog entry is gone")
	}
	actual := make([]uint32, len(fn.Params))
	for i, g := range given {
		actual[i] = g.Type
	}
	for i := len(args); i < len(fn.Params); i++ {
		d, err := resolve(defaults[fn.Params[i]])
		if err != nil {
			return nil, err
		}
		args = append(args, d)
		actual[i] = t.typeOf(d)
	}
	declared := slices.Clone(fn.Declared)
	if err := c.Enforce(fn, actual); err != nil {
		return nil, analysisError(0, err)
	}
	in := make([]Expr, len(args))
	for i, p := range fn.Params {
		if actual[i] == parsefunc.UnknownOID {
			if err := checkConstant(cat, args[i], c.GoopgTypeName(fn.Declared[i])); err != nil {
				return nil, err
			}
		}
		if in[p], err = coerceArgument(cat, c, args[i], actual[i], fn.Declared[i]); err != nil {
			return nil, err
		}
		if t := paramTyper(cat); t != nil {
			deduceNode(t, in[p])
		}
	}
	types := concreteTypes(c, r, actual, declared)
	bc = &boundCall{routine: types.Apply(r), types: types, args: in, result: fn.Result}
	switch {
	case fn.NVArgs > 0 && fn.Variadic != parsefunc.AnyOID:
		n := len(in) - fn.NVArgs
		elem := fn.Declared[n]
		if parsefunc.IsPolymorphic(elem) {
			elem = actual[n]
		}
		if e := c.Type(elem); e == nil || e.Array == 0 {
			return nil, &PlanError{Pos: args[n].Pos(), Code: "42704", Message: "could not find array type for data type " + c.FormatTypeBE(elem)}
		}
		arr := &FuncCall{pos: args[n].Pos(), Name: "array_construct", Args: in[n:], ReturnType: c.GoopgTypeName(c.Type(elem).Array)}
		bc.args = append(in[:n:n], arr)
	case fn.Variadic == parsefunc.AnyOID:
		bc.variadic = rc.variadic
		if n := len(given) - 1; rc.variadic && c.GetBaseElementType(actual[n]) == 0 {
			return nil, &PlanError{Pos: args[n].Pos(), Code: "42804", Message: "VARIADIC argument must be an array"}
		}
	}
	return bc, nil
}

// concreteTypes resolves the polymorphic types of a routine's parameters, of
// output parameters too (resolve_polymorphic_argtypes), and result, and names
// its domains and table types so that they are found under any search_path; nil
// when no name changes.
func concreteTypes(c *parsefunc.Catalog, r *catalog.Routine, actual, declared []uint32) *RoutineTypes {
	resolve := func(t catalog.Type, known uint32) catalog.Type {
		if known >= parsefunc.FirstGenbkiObjectID && c.Type(known) != nil {
			if name := c.GoopgTypeName(known); name != t.Name && (strings.Contains(name, ".") || c.DomainReference(known) != "") {
				return catalog.Type{Name: name}
			}
		}
		if !strings.HasPrefix(t.Name, "any") {
			return t
		}
		oid := c.TypeOID(t)
		if !parsefunc.IsPolymorphic(oid) {
			return t
		}
		return catalog.Type{Name: c.GoopgTypeName(c.EnforceGenericTypeConsistency(slices.Clone(actual), slices.Clone(declared), oid))}
	}
	out := &RoutineTypes{Args: make([]catalog.Type, len(r.ArgTypes)), Return: resolve(r.ReturnType, r.ReturnTypeOID)}
	changed := out.Return.Name != r.ReturnType.Name
	for i, t := range r.ArgTypes {
		known := uint32(0)
		if i < len(r.ArgTypeOIDs) {
			known = r.ArgTypeOIDs[i]
		}
		out.Args[i] = resolve(t, known)
		changed = changed || out.Args[i].Name != t.Name
	}
	if !changed {
		return nil
	}
	return out
}

// ActualTypes are the types of a routine that is not called by its name, but by an
// operator, a cast or an aggregate, for arguments of the given types. nil means that
// they are the declared ones.
func ActualTypes(c *parsefunc.Catalog, oid uint32, actual []uint32) (out *RoutineTypes) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			out = nil
		}
	}()
	p, r := c.Proc(oid), c.Routine(oid)
	if p == nil || r == nil || len(p.ArgTypes) != len(actual) || !slices.ContainsFunc(p.ArgTypes, parsefunc.IsPolymorphic) {
		return nil
	}
	return concreteTypes(c, r, actual, p.ArgTypes)
}

// parseDefaults returns the default expressions by parameter.
func parseDefaults(fn *parsefunc.Function, call bool) (map[int]parser.Expr, error) {
	if len(fn.Declared) == 0 || len(fn.DefaultSQL) == 0 {
		return nil, nil
	}
	stmts, err := parser.Parse("SELECT " + strings.Join(fn.DefaultSQL, ", "))
	if err != nil {
		return nil, err
	}
	targets := stmts[0].(*parser.SelectStmt).Targets
	out := make(map[int]parser.Expr, len(targets))
	first := len(fn.ArgTypes) - len(targets)
	if call { // no OUT parameter follows one with a default
		first = len(fn.OutTypes) - len(targets)
	}
	for i, t := range targets {
		out[first+i] = t.Expr
	}
	return out, nil
}

// coerceArgument is make_fn_arguments for one argument.
func coerceArgument(cat catalog.Catalog, c *parsefunc.Catalog, e Expr, from, to uint32) (Expr, error) {
	if from == to || to == parsefunc.AnyOID || to == parsefunc.RecordOID || parsefunc.IsPolymorphic(to) {
		return e, nil
	}
	name := c.GoopgTypeName(to)
	if _, _, user := c.UserCastPathway(to, from, parsefunc.CoerceImplicit); user {
		return ApplyCast(cat, c, &CastExpr{pos: e.Pos(), Operand: e, TargetType: name, SourceType: exprType(e).Name}, parsefunc.CoerceImplicit)
	}
	if _, domain := c.IsDomain(to); domain {
		return &CastExpr{pos: e.Pos(), Operand: e, TargetType: name, SourceType: exprType(e).Name}, nil
	}
	if c.IsRowType(from) && !c.IsRowType(to) || from != parsefunc.UnknownOID && c.IsBinaryCoercible(from, to) {
		if name == "inet" {
			return cidrAsInet(e), nil
		}
		return e, nil
	}
	if n, ok := e.(*NullConst); ok {
		return &NullConst{pos: n.pos, Type: catalog.Type{Name: name}}, nil
	}
	if openLiteral(e) != nil && !strings.HasPrefix(name, "reg") {
		lit := e
		if err := newLiteralTyper(cat).coerce(&lit, to); err != nil || lit != e {
			return lit, err
		}
	}
	return &CastExpr{pos: e.Pos(), Operand: e, TargetType: name, SourceType: exprType(e).Name}, nil
}

// checkPlainFunction refuses what only aggregate and window functions take.
func checkPlainFunction(x *parser.FuncCall) error {
	name := x.Name.String()
	what := ""
	switch {
	case x.Star:
		what = name + "(*)"
	case x.Distinct:
		what = "DISTINCT"
	case len(x.WithinGroup) > 0:
		what = "WITHIN GROUP"
	case len(x.OrderBy) > 0:
		what = "ORDER BY"
	case x.Filter != nil:
		what = "FILTER"
	default:
		return nil
	}
	return &PlanError{Pos: x.Pos(), Code: "42809", Message: what + " specified, but " + name + " is not an aggregate function"}
}

// scalarVolatility is FuncCall.Volatile.
func scalarVolatility(r *catalog.Routine) byte {
	switch {
	case r.ReturnsSet:
		return 0
	case r.Volatile == "":
		return 'v'
	}
	return r.Volatile[0]
}
