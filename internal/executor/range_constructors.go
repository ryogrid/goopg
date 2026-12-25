package executor

import (
	"errors"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// createRangeConstructors is makeRangeConstructors and makeMultirangeConstructors
// (typecmds.c). The functions are routines like any other, LANGUAGE internal, that
// belong to the type.
func (o *ddlOp) createRangeConstructors(rt *catalog.RangeType) error {
	rs := routineRegistry(o.ctx)
	if rs == nil {
		return nil
	}
	c := functionCatalog(o.ctx)
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return unsupported("range types require the catalog in memory")
	}
	schema := im.SchemaNameForOID(rt.NamespaceOID)
	for _, f := range []struct {
		name, body string
		ret        uint32
		args       []uint32
		variadic   bool
	}{
		{rt.Name, "range_constructor2", rt.OID, []uint32{rt.SubtypeOID, rt.SubtypeOID}, false},
		{rt.Name, "range_constructor3", rt.OID, []uint32{rt.SubtypeOID, rt.SubtypeOID, catalog.OIDText}, false},
		{rt.MultirangeName, "multirange_constructor0", rt.MultirangeOID, nil, false},
		{rt.MultirangeName, "multirange_constructor1", rt.MultirangeOID, []uint32{rt.OID}, false},
		{rt.MultirangeName, "multirange_constructor2", rt.MultirangeOID, []uint32{rt.ArrayOID}, true},
	} {
		n := len(f.args)
		r := &catalog.Routine{
			DBOid: catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid), Schema: schema, Name: f.name,
			ArgNames: make([]string, n), ArgTypes: make([]catalog.Type, n), ArgTypeSchemas: make([]string, n),
			ArgTypeOIDs: make([]uint32, n), ArgModes: make([]string, n), ArgDefaults: make([]string, n),
			Language: "internal", Body: f.body, Strict: f.ret == rt.MultirangeOID, Volatile: "i", Parallel: "s",
			Owner: o.currentDDLOwnerOID(),
		}
		r.ReturnType = catalog.Type{Name: c.GoopgTypeName(f.ret)}
		r.ReturnTypeOID = f.ret
		for i, a := range f.args {
			r.ArgTypes[i], r.ArgModes[i] = catalog.Type{Name: c.GoopgTypeName(a)}, "i"
			if a >= catalog.FirstUserOID {
				r.ArgTypeOIDs[i] = a
			}
			if f.variadic {
				r.ArgModes[i] = "v"
			}
		}
		created, _, err := o.createRoutine(rs, r, false)
		if errors.Is(err, catalog.ErrRoutineExists) {
			return &ExecError{Code: "42723", Message: "function \"" + f.name + "\" already exists with same argument types"}
		}
		if err != nil {
			return err
		}
		if err := applyRoutineDefaultACL(o.ctx, created); err != nil {
			return err
		}
		if err := o.walLogCreateRoutine(created); err != nil {
			return err
		}
		if err := o.recordRoutineMembership(created, nil); err != nil {
			return err
		}
	}
	return nil
}

var rangeConstructorNames = []string{"range_constructor2", "range_constructor3",
	"multirange_constructor0", "multirange_constructor1", "multirange_constructor2"}

// isRangeConstructor tells a function that goes with its result type.
func isRangeConstructor(r *catalog.Routine) bool {
	return r.Language == "internal" && r.ReturnTypeOID >= catalog.FirstUserOID && slices.Contains(rangeConstructorNames, r.Body)
}

// callRangeConstructor runs such a function.
func callRangeConstructor(ctx *Context, r *catalog.Routine, args []Datum, pos int) (Datum, error) {
	c := newRangeCalc(ctx, functionCatalog(ctx).GoopgTypeName(r.ReturnTypeOID))
	if c == nil {
		return NullDatum, &ExecError{Code: "XX000", Pos: pos, Message: "type " + r.ReturnType.Name + " is not a range type"}
	}
	switch r.Body {
	case "range_constructor2", "range_constructor3":
		return evalRangeConstructor(c.name, args, pos, ctx)
	case "multirange_constructor0":
		return NewStringDatum("{}"), nil
	}
	if slices.ContainsFunc(args, Datum.IsNull) {
		return NullDatum, nil
	}
	if r.Body == "multirange_constructor2" {
		return multirangeOfArray(c, args)
	}
	s, err := c.spansOf(args[0])
	if err != nil {
		return NullDatum, err
	}
	return c.multirange(s), nil
}

// refuseRangeConstructor is what deleting a function that belongs to a type gives.
func refuseRangeConstructor(ctx *Context, desc string, r *catalog.Routine) error {
	typ := "type " + formatTypeWithTypmod(ctx, r.ReturnTypeOID, -1)
	return &ExecError{Code: "2BP01", Message: "cannot drop " + desc + " because " + typ + " requires it",
		Hint: "You can drop " + typ + " instead."}
}
