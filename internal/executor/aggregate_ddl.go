package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

func badAggregate(format string, args ...any) error {
	return &ExecError{Code: "42P13", Message: fmt.Sprintf(format, args...)}
}

// execCreateAggregate is DefineAggregate and AggregateCreate.
func (o *ddlOp) execCreateAggregate(s *parser.CreateAggregateStmt) error {
	schema, nsOID, err := o.creationSchema(s.Name.Schema)
	if err != nil {
		return err
	}
	agg := &catalog.UserAggregate{
		Name:             s.Name.Name,
		NamespaceOID:     nsOID,
		Owner:            o.currentDDLOwnerOID(),
		NumDirectArgs:    s.NumDirect,
		SFunc:            s.SFunc,
		FinalFunc:        s.FinalFunc,
		CombineFunc:      s.CombineFunc,
		SerialFunc:       s.SerialFunc,
		InitCond:         s.InitCond,
		FinalFuncModify:  s.FinalFuncModify,
		FinalFuncExtra:   s.FinalFuncExtra,
		SSpace:           s.SSpace,
		MFinalFuncModify: s.Moving.FinalFuncModify,
		MFinalFuncExtra:  s.Moving.FinalFuncExtra,
		MSSpace:          s.Moving.SSpace,
		MInitCond:        s.Moving.InitCond,
		Parallel:         s.Parallel,
	}
	if s.OrderedSet {
		agg.Kind = "o"
	}
	if s.Hypothetical {
		if !s.OrderedSet {
			return badAggregate("only ordered-set aggregates can be hypothetical")
		}
		agg.Kind = "h"
	}
	for _, name := range s.Unknown {
		o.ctx.AddWarningFields("42601", fmt.Sprintf("aggregate attribute \"%s\" not recognized", name), "", "", "")
	}
	m := s.Moving
	switch {
	case s.SType == nil:
		return badAggregate("aggregate stype must be specified")
	case s.SFunc == "":
		return badAggregate("aggregate sfunc must be specified")
	case m.SType != nil && m.SFunc == "":
		return badAggregate("aggregate msfunc must be specified when mstype is specified")
	case m.SType != nil && m.InvFunc == "":
		return badAggregate("aggregate minvfunc must be specified when mstype is specified")
	case m.SType != nil:
	case m.SFunc != "":
		return badAggregate("aggregate msfunc must not be specified without mstype")
	case m.InvFunc != "":
		return badAggregate("aggregate minvfunc must not be specified without mstype")
	case m.FinalFunc != "":
		return badAggregate("aggregate mfinalfunc must not be specified without mstype")
	case m.SSpace != 0:
		return badAggregate("aggregate msspace must not be specified without mstype")
	case m.InitCond != nil:
		return badAggregate("aggregate minitcond must not be specified without mstype")
	}
	if agg.Kind != "" {
		for _, modify := range []*string{&agg.FinalFuncModify, &agg.MFinalFuncModify} {
			if *modify == "" {
				*modify = "read_write"
			}
		}
	}
	switch {
	case s.Args == nil:
		return badAggregate("aggregate input type must be specified")
	case s.NewStyle && s.BaseType != nil:
		return badAggregate("basetype is redundant with aggregate input type specification")
	}

	types := functionCatalog(o.ctx)
	typeOf := func(t parser.ColumnType) (name string, oid uint32, err error) {
		// USAGE on the types (M0148-0001j3).
		if err := o.checkTypeFor(isTempSchemaName(s.Name.Schema), t.Name); err != nil {
			return "", 0, err
		}
		if name, err = types.StoredTypeName(t); err != nil {
			return "", 0, parseFuncError(err)
		}
		if oid = types.StoredTypeOID(name); oid == 0 {
			return "", 0, &ExecError{Code: "42704", Message: fmt.Sprintf("type \"%s\" does not exist", name)}
		}
		return name, oid, nil
	}
	var args []uint32
	for i, a := range s.Args {
		if a.Mode == parser.FuncArgOut || a.Mode == parser.FuncArgInout {
			return &ExecError{Code: "42P13", Pos: a.Pos(), Message: "aggregates cannot have output arguments"}
		}
		name, oid, err := typeOf(a.Type)
		if e, ok := err.(*ExecError); ok && e.Code == "42704" && a.Type.Schema == "" {
			return &ExecError{Code: e.Code, Pos: a.Pos(), Message: fmt.Sprintf("type %s does not exist", a.Type.Name)}
		} else if err != nil {
			return err
		}
		agg.Variadic = agg.Variadic || a.Mode == parser.FuncArgVariadic
		agg.ArgTypes, args = append(agg.ArgTypes, name), append(args, oid)
		if a.Name != "" {
			if agg.ArgNames == nil {
				agg.ArgNames = make([]string, len(s.Args))
			}
			agg.ArgNames[i] = a.Name
		}
	}

	transitionType := func(t parser.ColumnType) (string, uint32, error) {
		name, oid, err := typeOf(t)
		if err == nil && types.TypType(oid) == 'p' && !parsefunc.IsPolymorphic(oid) && !(oid == parsefunc.InternalOID && o.ctx.NonSuperuserRole == "") {
			err = badAggregate("aggregate transition data type cannot be %s", types.FormatTypeBE(oid))
		}
		return name, oid, err
	}
	stype := uint32(0)
	if agg.SType, stype, err = transitionType(*s.SType); err != nil {
		return err
	}
	if (s.SerialFunc == "") != (s.DeserialFunc == "") {
		return badAggregate("must specify both or neither of serialization and deserialization functions")
	}
	if s.SerialFunc != "" && stype != parsefunc.InternalOID {
		return badAggregate("serialization functions may be specified only when the aggregate transition data type is internal")
	}
	mstype := uint32(0)
	if m.SType != nil {
		if agg.MSType, mstype, err = transitionType(*m.SType); err != nil {
			return err
		}
	}
	for _, init := range []struct {
		text *string
		typ  uint32
	}{{s.InitCond, stype}, {m.InitCond, mstype}} {
		if init.text != nil && types.TypType(init.typ) != 'p' {
			if _, err := evalCast(NewStringDatum(*init.text), types.GoopgTypeName(init.typ), 0, o.ctx); err != nil {
				return err
			}
		}
	}

	if err := o.aggregateFunctions(types, s, agg, args, stype, mstype); err != nil {
		return err
	}
	for _, fn := range []string{s.SFunc, s.FinalFunc, s.CombineFunc, s.SerialFunc, s.DeserialFunc, m.SFunc, m.InvFunc, m.FinalFunc} {
		if err := o.refuseTempFunction("aggregate", s.Name.Schema, parseRoutineName(fn)); err != nil {
			return err
		}
	}
	created := RoutineForAggregate(o.ctx.Catalog, agg, schema)
	created.DBOid = catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	if old := o.sameSignature(o.ctx.Catalog.Routines(), created); old != nil {
		if err := o.checkReplacement(old, created, s.Replace); err != nil {
			return err
		}
		if err := checkReplacedAggregate(old.Aggregate, agg); err != nil {
			return err
		}
		if d, err := o.foreignDDL(); err != nil {
			return err
		} else if m := d.aggregateMember(old.Aggregate); o.ctx.CurrentExtension != 0 {
			if err := checkReplacedMember(o.ctx, d.im, m.addr, m.desc); err != nil {
				return err
			}
		}
		agg.OID, agg.Owner = old.OID, old.Aggregate.Owner
		deleteAggregateCatalogRows(o.ctx, agg.OID)
	} else if im, ok := underlyingInMemory(o.ctx.Catalog); ok {
		// The registry holds one aggregate of a name.
		if _, found := im.LookupUserAggregateByName(catalog.AggregateLookupName(s.Name)); found {
			return unsupported("a second aggregate with the name \"%s\" is not supported", s.Name.Name)
		}
	}
	o.ctx.Catalog.RegisterUserAggregate(agg)
	// B2.2 slice 2 (doc 02d §1): the aggregate journals PG-style — a
	// prokind='a' pg_proc row (routine funnel: heap + 2690/2691) plus the
	// pg_aggregate row with its 2650 entry; the startup reload joins both
	// heaps (kind 46 retired, aggregate_ddl_recovery.go deleted).
	if err := writeAggregateCatalogRows(o.ctx, agg, schema); err != nil {
		return fmt.Errorf("pg_aggregate journal: %w", err)
	}
	return nil
}

// checkReplacedAggregate refuses changes that matter to the parse analysis of a call.
func checkReplacedAggregate(old, agg *catalog.UserAggregate) error {
	if was := old.KindChar(); was != agg.KindChar() {
		kind := map[string]string{"n": "an ordinary aggregate function", "o": "an ordered-set aggregate", "h": "a hypothetical-set aggregate"}[was]
		return &ExecError{Code: "42809", Message: "cannot change routine kind", Detail: fmt.Sprintf("\"%s\" is %s.", agg.Name, kind)}
	}
	if old.NumDirectArgs != agg.NumDirectArgs {
		return badAggregate("cannot change number of direct arguments of an aggregate function")
	}
	return nil
}

// aggregateFunctions finds and checks the functions of an aggregate over args.
func (o *ddlOp) aggregateFunctions(c *parsefunc.Catalog, s *parser.CreateAggregateStmt, agg *catalog.UserAggregate, args []uint32, stype, mstype uint32) error {
	variadicAny := agg.Variadic && args[len(args)-1] == parsefunc.AnyOID
	lookup := func(name string, types []uint32, variadicAny bool) (*parsefunc.Function, error) {
		fn := parseRoutineName(name)
		f, err := c.AggregateFunction(parsefunc.FuncName{Schema: fn.Schema, Name: fn.Name}, types, variadicAny)
		if err != nil {
			return nil, parseFuncError(err)
		}
		return f, checkRoutineExecute(o.ctx, c.Routine(f.OID), f.Name)
	}
	mismatch := func(format, name string, typ uint32) error {
		return &ExecError{Code: "42804", Message: fmt.Sprintf(format, parseRoutineName(name).String(), c.FormatTypeBE(typ))}
	}

	for _, t := range []uint32{stype, mstype} {
		if detail := c.PolymorphicDetail(t, args); detail != "" {
			return &ExecError{Code: "42P13", Message: "cannot determine transition data type", Detail: detail}
		}
	}
	if s.OrderedSet && agg.Variadic && !variadicAny {
		return &ExecError{Code: "0A000", Message: "a variadic ordered-set aggregate must use VARIADIC type ANY"}
	}
	if direct := agg.NumDirectArgs; s.Hypothetical && direct < len(args) {
		if n := len(args) - direct; agg.Variadic || direct < n || !slices.Equal(args[direct-n:direct], args[direct:]) {
			return badAggregate("a hypothetical-set aggregate must have direct arguments matching its aggregated arguments")
		}
	}
	// An ordered-set aggregate hands its direct arguments to the final function only.
	input := args
	if s.OrderedSet {
		if agg.NumDirectArgs < len(args) {
			input = args[agg.NumDirectArgs:]
		} else {
			input = args[len(args)-1:]
		}
	}
	transition := func(name string, state uint32, init *string, returns string) (*parsefunc.Function, error) {
		f, err := lookup(name, append([]uint32{state}, input...), variadicAny)
		if err != nil {
			return nil, err
		}
		if f.Result != state {
			return nil, mismatch(returns, name, state)
		}
		return f, nil
	}
	startable := func(f *parsefunc.Function, state uint32, init *string) error {
		if f.Strict && init == nil && (len(args) == 0 || !c.IsBinaryCoercible(args[0], state)) {
			return badAggregate("must not omit initial value when transition function is strict and transition type is not compatible with input type")
		}
		return nil
	}
	final := func(name string, state uint32, extra bool) (*parsefunc.Function, error) {
		types, any := append([]uint32{state}, args...), variadicAny
		if !extra {
			types = types[:1+agg.NumDirectArgs]
			any = any && agg.NumDirectArgs == len(args)
		}
		f, err := lookup(name, types, any)
		if err == nil && extra && f.Strict {
			err = badAggregate("final function with extra arguments must not be declared STRICT")
		}
		return f, err
	}

	f, err := transition(s.SFunc, stype, s.InitCond, "return type of transition function %s is not %s")
	if err == nil {
		err = startable(f, stype, s.InitCond)
	}
	if err != nil {
		return err
	}
	agg.SFuncOID, agg.SFuncStrict = f.OID, f.Strict
	m := s.Moving
	if m.SFunc != "" {
		f, err := transition(m.SFunc, mstype, m.InitCond, "return type of transition function %s is not %s")
		if err == nil {
			err = startable(f, mstype, m.InitCond)
		}
		if err != nil {
			return err
		}
		inv, err := transition(m.InvFunc, mstype, m.InitCond, "return type of inverse transition function %s is not %s")
		if err != nil {
			return err
		}
		if inv.Strict != f.Strict {
			return badAggregate("strictness of aggregate's forward and inverse transition functions must match")
		}
		agg.MSFuncOID, agg.MInvFuncOID = f.OID, inv.OID
	}
	result := stype
	if s.FinalFunc != "" {
		if f, err = final(s.FinalFunc, stype, s.FinalFuncExtra); err != nil {
			return err
		}
		agg.FinalFuncOID, result = f.OID, f.Result
		if f.OID < catalog.FirstUserOID {
			agg.FinalFunc = f.Name
		}
	}
	if s.CombineFunc != "" {
		if f, err = lookup(s.CombineFunc, []uint32{stype, stype}, false); err != nil {
			return err
		}
		if f.Result != stype {
			return mismatch("return type of combine function %s is not %s", s.CombineFunc, stype)
		}
		if stype == parsefunc.InternalOID && f.Strict {
			return badAggregate("combine function with transition type internal must not be declared STRICT")
		}
		agg.CombineFuncOID, agg.CombineFuncStrict = f.OID, f.Strict
	}
	if s.SerialFunc != "" {
		if f, err = lookup(s.SerialFunc, []uint32{parsefunc.InternalOID}, false); err != nil {
			return err
		}
		if f.Result != catalog.OIDBytea {
			return mismatch("return type of serialization function %s is not %s", s.SerialFunc, catalog.OIDBytea)
		}
		agg.SerialFuncOID = f.OID
		if f, err = lookup(s.DeserialFunc, []uint32{catalog.OIDBytea, parsefunc.InternalOID}, false); err != nil {
			return err
		}
		if f.Result != parsefunc.InternalOID {
			return mismatch("return type of deserialization function %s is not %s", s.DeserialFunc, parsefunc.InternalOID)
		}
		agg.DeserialFuncOID = f.OID
	}
	if detail := c.PolymorphicDetail(result, args); detail != "" {
		return &ExecError{Code: "42804", Message: "cannot determine result data type", Detail: detail}
	}
	if result == parsefunc.InternalOID && !slices.Contains(args, result) {
		return &ExecError{Code: "42P13", Message: "unsafe use of pseudo-type \"internal\"",
			Detail: "A result of type internal requires at least one input of type internal."}
	}
	if mstype != 0 {
		moving := mstype
		if m.FinalFunc != "" {
			if f, err = final(m.FinalFunc, mstype, m.FinalFuncExtra); err != nil {
				return err
			}
			agg.MFinalFuncOID, moving = f.OID, f.Result
		}
		if moving != result {
			return badAggregate("moving-aggregate implementation returns type %s, but plain implementation returns type %s", c.FormatTypeBE(moving), c.FormatTypeBE(result))
		}
	}
	if s.SortOp != nil {
		if len(args) != 1 {
			return badAggregate("sort operator can only be specified for single-argument aggregates")
		}
		op, err := c.ExactOperator(*s.SortOp, args[0], args[0])
		if err != nil {
			return parseFuncError(err)
		}
		agg.SortOp = op.OID
	}
	agg.ResultType = c.GoopgTypeName(result)
	return nil
}
