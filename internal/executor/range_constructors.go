package executor

import (
	"errors"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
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
				r.ArgTypeOIDs[i], r.ArgTypeSchemas[i] = a, c.Type(a).Schema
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
		if f.body == "multirange_constructor1" {
			if err := o.createRangeCast(im, rt, created.OID); err != nil {
				return err
			}
		}
	}
	return nil
}

// createRangeCast makes the cast from a range type to its multirange type.
func (o *ddlOp) createRangeCast(im *catalog.InMemory, rt *catalog.RangeType, constructor uint32) error {
	c := functionCatalog(o.ctx)
	cs := im.RegisterCast(c.GoopgTypeName(rt.OID), c.GoopgTypeName(rt.MultirangeOID), "e", "f", constructor, o.ctx.CurrentDatabaseOid)
	cs.SourceOID, cs.TargetOID = rt.OID, rt.MultirangeOID
	if rt.TempOwner != "" || !catalogHeapSyncAvailable(o.ctx) {
		return nil
	}
	if err := writeCastCatalogRow(o.ctx, cs); err != nil {
		return err
	}
	mirrorCastCatalogFiles(o.ctx)
	return nil
}

// isRangeCast tells a cast that goes with a range type.
func isRangeCast(im *catalog.InMemory, c *catalog.Cast) bool {
	if c.TargetOID < catalog.FirstUserOID {
		return false
	}
	rt, ok := im.LookupRangeTypeByOID(c.SourceOID)
	return ok && rt.MultirangeOID == c.TargetOID
}

// castOf is the cast of the user between two types as a statement names them.
func castOf(ctx *Context, im *catalog.InMemory, source, target string) *catalog.Cast {
	if c := im.CastByTypes(source, target, ctx.CurrentDatabaseOid); c != nil {
		return c
	}
	from, to := operandTypeOID(ctx, source), operandTypeOID(ctx, target)
	for _, c := range im.ListCasts(ctx.CurrentDatabaseOid) {
		if from != 0 && to != 0 && c.SourceOID == from && c.TargetOID == to {
			return c
		}
	}
	return nil
}

func refuseRangeCast(ctx *Context, c *catalog.Cast) error {
	by := "its type"
	if rs := routineRegistry(ctx); rs != nil {
		if r := rs.LookupByOID(c.FuncOID); r != nil {
			by = "function " + (&foreignDDL{ctx: ctx}).visibleRoutine(r)
		}
	}
	return &ExecError{Code: "2BP01", Message: "cannot drop " + castDependencyDesc(ctx, c) + " because " + by + " requires it",
		Hint: "You can drop " + by + " instead."}
}

// multirangeNamespace is the schema of the multirange type that CREATE TYPE
// makes for a range type in schema ns.
func (o *ddlOp) multirangeNamespace(s *parser.CreateTypeStmt, ns uint32) (uint32, error) {
	schema := s.RangeMultirangeSchema
	if schema == "" {
		if s.RangeMultirangeName == "" {
			return ns, nil
		}
		path := searchPathSchemas(o.ctx)
		if len(path) == 0 {
			return 0, &ExecError{Code: "3F000", Message: "no schema has been selected to create in"}
		}
		schema = path[0]
	}
	if oid := o.ctx.Catalog.SchemaOID(schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); oid != 0 {
		return oid, nil
	}
	return 0, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", schema)}
}

// refuseSecondRangeType: range types are registered by name, and one in another
// schema would take the place of the first.
func (o *ddlOp) refuseSecondRangeType(im *catalog.InMemory, name string, ns uint32) error {
	rt, ok := im.LookupRangeType(name, o.ctx.CurrentDatabaseOid)
	if !ok || rt.TempOwner != "" || typeNamespace(rt.NamespaceOID) == ns || im.IsTempNamespace(ns) {
		return nil
	}
	return unsupported("range types with the same name in two schemas are not supported")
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
		return evalRangeConstructor(c.name, args, 0, ctx)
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
