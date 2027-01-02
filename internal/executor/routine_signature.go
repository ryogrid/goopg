package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// checkRoutineSignature is ProcedureCreate's signature checks (pg_proc.c): a
// polymorphic result — or OUT / INOUT parameter — must be deducible from a
// polymorphic input (check_valid_polymorphic_signature, "cannot determine
// result data type"), and an internal one needs an internal input
// (check_valid_internal_signature). M0150-0162.
func checkRoutineSignature(ctx *Context, args []parser.FunctionArg, ret parser.ColumnType) error {
	c := parsefunc.NewCatalog(ctxPlanCatalogBase(ctx))
	oidOf := func(t parser.ColumnType) uint32 {
		typ, oid := routineType(ctx, t)
		if oid == 0 && typ.Name != "" {
			oid = RoutineTypeOID(ctx.Catalog, typ.Name) // routineType names a built-in only
		}
		return oid
	}
	argOIDs := make([]uint32, len(args))
	for i, a := range args {
		argOIDs[i] = oidOf(a.Type)
	}
	var in []uint32
	for i, a := range args {
		if a.Mode != parser.FuncArgOut && i < len(argOIDs) {
			in = append(in, argOIDs[i])
		}
	}
	check := func(ret uint32) error {
		if ret == 0 {
			return nil
		}
		if detail := c.PolymorphicDetail(ret, in); detail != "" {
			return &ExecError{Code: "42P13", Message: "cannot determine result data type", Detail: detail}
		}
		if ret == parsefunc.InternalOID && !slices.Contains(in, parsefunc.InternalOID) {
			return &ExecError{Code: "42P13", Message: "unsafe use of pseudo-type \"internal\"",
				Detail: "A result of type internal requires at least one input of type internal."}
		}
		return nil
	}
	if ret.Name != "" {
		if err := check(oidOf(ret)); err != nil {
			return err
		}
	}
	for i, a := range args {
		if (a.Mode == parser.FuncArgOut || a.Mode == parser.FuncArgInout) && i < len(argOIDs) {
			if err := check(argOIDs[i]); err != nil {
				return err
			}
		}
	}
	return nil
}
