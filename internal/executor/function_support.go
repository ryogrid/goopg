package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// functionSupport is interpret_func_support (functioncmds.c): the OID of the
// SUPPORT function of CREATE FUNCTION, which takes one internal argument and
// returns internal; only a superuser may name one. 0 without a SUPPORT clause.
// M0110-0001v.
func (o *ddlOp) functionSupport(name *parser.ObjectName) (uint32, error) {
	if name == nil {
		return 0, nil
	}
	const internalOID = 2281
	var oid, ret uint32
	for _, r := range routineRegistry(o.ctx).LookupByName(*name, o.ctx.CurrentDatabaseOid) {
		if len(r.ArgTypes) == 1 && operandTypeOID(o.ctx, r.ArgTypes[0].Name) == internalOID {
			oid, ret = r.OID, r.ReturnTypeOID
			if ret == 0 {
				ret = operandTypeOID(o.ctx, r.ReturnType.Name)
			}
			break
		}
	}
	if oid == 0 && (name.Schema == "" || name.Schema == "pg_catalog") {
		for _, b := range catalog.BuiltinProcOIDsByName(strings.ToLower(name.Name)) {
			if args, _ := catalog.BuiltinProcArgTypeNames(b); len(args) == 1 && args[0] == "internal" {
				oid = b
				ret, _ = catalog.BuiltinProcReturnTypeOID(b)
				break
			}
		}
	}
	if oid == 0 {
		return 0, &ExecError{Code: "42883", Message: fmt.Sprintf("function %s(internal) does not exist", name.String())}
	}
	if ret != internalOID {
		return 0, &ExecError{Code: "42P17", Message: fmt.Sprintf("support function %s must return type internal", name.String())}
	}
	if o.ctx.NonSuperuserRole != "" {
		return 0, insufficientPrivilege("", "must be superuser to specify a support function")
	}
	return oid, nil
}
