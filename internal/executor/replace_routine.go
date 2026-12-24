package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// sameSignature finds the function, procedure or aggregate that has the schema, the
// name and the input types of r. An aggregate has its UserAggregate set.
func (o *ddlOp) sameSignature(rs *catalog.Routines, r *catalog.Routine) *catalog.Routine {
	if old, ok := rs.LookupWithArgModes(parser.ObjectName{Schema: r.Schema, Name: r.Name}, r.ArgTypes, r.ArgModes, r.DBOid); ok {
		return old
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	agg, ok := im.LookupUserAggregateByName(catalog.AggregateLookupName(parser.ObjectName{Schema: r.Schema, Name: r.Name}))
	if !ok || im.SchemaNameForOID(agg.NamespaceOIDOrDefault()) != r.Schema {
		return nil
	}
	old := RoutineForAggregate(o.ctx.Catalog, agg, r.Schema)
	if !slices.Equal(pgProcInputArgOIDs(o.ctx.Catalog, old), pgProcInputArgOIDs(o.ctx.Catalog, r)) {
		return nil
	}
	return old
}

// checkReplacement is what ProcedureCreate checks if there is a function with the
// signature of r already.
func (o *ddlOp) checkReplacement(old, r *catalog.Routine, orReplace bool) error {
	if !orReplace {
		return &ExecError{Code: "42723", Message: fmt.Sprintf("function \"%s\" already exists with same argument types", r.Name)}
	}
	if im, ok := underlyingInMemory(o.ctx.Catalog); ok && !im.HasPrivsOfRole(currentRoleOID(im, o.ctx), old.OwnerOrDefault()) {
		return notOwner("function", r.Name)
	}
	kind := func(r *catalog.Routine) (is, drop string) {
		switch {
		case r.Aggregate != nil:
			return "an aggregate function", "DROP AGGREGATE"
		case r.IsProcedure:
			return "a procedure", "DROP PROCEDURE"
		case r.IsWindow:
			return "a window function", "DROP FUNCTION"
		}
		return "a function", "DROP FUNCTION"
	}
	oldKind, _ := kind(old)
	newKind, drop := kind(r)
	if oldKind != newKind {
		return &ExecError{Code: "42809", Message: "cannot change routine kind", Detail: fmt.Sprintf("\"%s\" is %s.", r.Name, oldKind)}
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	refuse := func(message, detail string) error {
		return &ExecError{Code: "42P13", Message: message, Detail: detail, Hint: fmt.Sprintf("Use %s %s first.", drop, d.visibleRoutine(old))}
	}
	const result = "cannot change return type of existing function"
	oldOut, newOut := d.outputColumns(old), d.outputColumns(r)
	switch {
	case r.IsProcedure:
		if (len(oldOut) > 0) != (len(newOut) > 0) {
			return refuse("cannot change whether a procedure has output parameters", "")
		}
	case d.resultType(old) != d.resultType(r) || old.ReturnsSet != r.ReturnsSet:
		return refuse(result, "")
	}
	if (r.IsProcedure || d.resultType(r) == parsefunc.RecordOID) && !slices.Equal(oldOut, newOut) {
		return refuse(result, "Row type defined by OUT parameters is different.")
	}
	_, oldNames := routineInputParams(old)
	_, newNames := routineInputParams(r)
	for i, name := range oldNames {
		if name != "" && (i >= len(newNames) || newNames[i] != name) {
			return refuse(fmt.Sprintf("cannot change name of input parameter \"%s\"", name), "")
		}
	}
	defaults := func(r *catalog.Routine) (n int) {
		for _, d := range r.ArgDefaults {
			if d != "" {
				n++
			}
		}
		return n
	}
	if defaults(r) < defaults(old) {
		return refuse("cannot remove parameter defaults from existing function", "")
	}
	return nil
}

type outputColumn struct {
	name string
	typ  uint32
}

// outputColumns is build_function_result_tupdesc_d. Unnamed columns are "column<n>".
func (d *foreignDDL) outputColumns(r *catalog.Routine) (out []outputColumn) {
	types := pgProcArgOIDs(d.ctx.Catalog, r)
	for i, mode := range r.ArgModes {
		if i >= len(types) || mode != "o" && mode != "b" && mode != "t" {
			continue
		}
		c := outputColumn{typ: types[i]}
		if i < len(r.ArgNames) {
			c.name = r.ArgNames[i]
		}
		if c.name == "" {
			c.name = fmt.Sprintf("column%d", len(out)+1)
		}
		out = append(out, c)
	}
	return out
}

// resultType is pg_proc.prorettype.
func (d *foreignDDL) resultType(r *catalog.Routine) uint32 {
	if r.ReturnTypeOID != 0 {
		return r.ReturnTypeOID
	}
	name := r.ReturnType.Name
	if r.ReturnType.IsArray {
		name += "[]"
	}
	return PGProcTypeOID(d.ctx.Catalog, name, r.DBOid)
}
