package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// makeRangeConstructors is typecmds.c's: the functions that make a range of the bounds,
// under the name of the type and in its schema.
func (o *ddlOp) makeRangeConstructors(rt *catalog.RangeType, schema string) error {
	rs := routineRegistry(o.ctx)
	if rs == nil {
		return nil
	}
	subtype, subtypeOID := routineType(o.ctx, splitTypeName(parser.ColumnType{Name: rt.SubtypeName}))
	for n := 2; n <= 3; n++ {
		r := &catalog.Routine{
			DBOid:         catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid),
			Schema:        schema,
			Name:          rt.Name,
			ArgTypes:      []catalog.Type{subtype, subtype, {Name: "text"}}[:n],
			ArgTypeOIDs:   []uint32{subtypeOID, subtypeOID, 0}[:n],
			ReturnType:    catalog.Type{Name: rt.Name},
			ReturnTypeOID: rt.OID,
			Language:      "internal",
			Body:          fmt.Sprintf("%s%d", catalog.RangeConstructor, n),
			Volatile:      "i",
			Parallel:      "s",
			Owner:         catalog.BootstrapSuperuserOID,
		}
		created, _, err := o.createRoutine(rs, r, false)
		if err != nil {
			return err
		}
		if err := o.walLogCreateRoutine(created); err != nil {
			return err
		}
		if err := writeDependRow(o.ctx, catalog.ObjectAddress{Class: depClassProc, OID: created.OID}, catalog.ObjectAddress{Class: depClassType, OID: rt.OID}, "i"); err != nil {
			return err
		}
	}
	return nil
}

// rangeFunctionOf is LookupFuncName for an option of CREATE TYPE ... AS RANGE.
func rangeFunctionOf(types *parsefunc.Catalog, option string, args ...uint32) (*parsefunc.ProcInfo, string, error) {
	t := splitTypeName(parser.ColumnType{Name: option})
	oid, signature, err := types.LookupFuncOIDs(parser.ObjectName{Schema: t.Schema, Name: t.Name}, args)
	if err != nil {
		return nil, "", &ExecError{Code: "42883", Message: fmt.Sprintf("function %s does not exist", signature)}
	}
	return types.Proc(oid), signature, nil
}

// rangeSubtypeDiff is findRangeSubtypeDiffFunction.
func rangeSubtypeDiff(types *parsefunc.Catalog, option string, subtype uint32) (uint32, error) {
	p, signature, err := rangeFunctionOf(types, option, subtype, subtype)
	switch {
	case err != nil:
		return 0, err
	case p.RetType != catalog.OIDFloat8:
		return 0, &ExecError{Code: "42P17", Message: fmt.Sprintf("range subtype diff function %s must return type double precision", signature)}
	case p.Volatile != 'i':
		return 0, &ExecError{Code: "42P17", Message: fmt.Sprintf("range subtype diff function %s must be immutable", signature)}
	}
	return p.OID, nil
}

// checkRangeCanonical refuses the option canonical. Only functions written in C can take
// the type before it is complete.
func checkRangeCanonical(im *catalog.InMemory, name string, dbOid uint32) error {
	if ct := im.LookupCompositeType(name, dbOid); ct == nil || ct.Base == nil || ct.Base.Defined {
		return &ExecError{Code: "42P17", Message: "cannot specify a canonical function without a pre-created shell type",
			Hint: "Create the type as a shell type, then create its canonicalization function, then do a full CREATE TYPE."}
	}
	return &ExecError{Code: "0A000", Message: "canonical functions of range types are not supported"}
}
