package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// alterBuiltinFunctionOwner is ALTER FUNCTION … OWNER TO on a built-in
// function (LookupFuncWithArgs over pg_catalog, then
// AlterObjectOwner_internal on its pg_proc row; alter.c). handled is false
// when the name is not a built-in function, so the caller reports 42883 as
// before. 002_pg_dump runs `ALTER FUNCTION pg_stat_reset OWNER TO …`.
// M0110-0001b.
func (o *ddlOp) alterBuiltinFunctionOwner(s *parser.AlterFunctionStmt, argTypes []catalog.Type) (handled bool, err error) {
	if s.Name.Schema != "" && !strings.EqualFold(s.Name.Schema, "pg_catalog") {
		return false, nil
	}
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return false, nil
	}
	name := strings.ToLower(s.Name.Name)
	var procOID uint32
	if s.Args == nil {
		oids := catalog.BuiltinProcOIDsByName(name)
		switch len(oids) {
		case 0:
			return false, nil
		case 1:
			procOID = oids[0]
		default:
			// LookupFuncName without an argument list (parse_func.c).
			return true, &ExecError{Code: "42725", Pos: s.Pos(),
				Message: fmt.Sprintf("function name %q is not unique", s.Name.Name),
				Hint:    "Specify the argument list to select the function unambiguously."}
		}
	} else {
		want := make([]uint32, len(argTypes))
		for i, t := range argTypes {
			oid, ok := catalog.BuiltinTypnameOID(t.Name)
			if !ok {
				oid, ok = catalog.BuiltinTypeOIDByFormatName(t.Name)
			}
			if !ok {
				return false, nil
			}
			want[i] = oid
		}
		oid, ok := builtinProcByArgs(name, want)
		if !ok {
			return false, nil
		}
		procOID = oid
	}
	// The current owner is initdb's bootstrap superuser (or a role an earlier
	// OWNER TO chose); only a superuser may re-own a built-in here.
	if !o.currentRoleIsSuperuser() {
		return true, &ExecError{Code: "42501", Pos: s.Pos(),
			Message: fmt.Sprintf("must be owner of function %s", s.Name.Name)}
	}
	ownerOID := o.currentDDLOwnerOID()
	if !strings.EqualFold(s.NewOwner, "current_user") {
		oid, found := im.RoleOID(s.NewOwner)
		if !found {
			return true, &ExecError{Code: "42704", Pos: s.Pos(), Message: fmt.Sprintf("role %q does not exist", s.NewOwner)}
		}
		ownerOID = oid
	}
	im.SetBuiltinProcOwner(catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid), procOID, ownerOID)
	return true, nil
}
