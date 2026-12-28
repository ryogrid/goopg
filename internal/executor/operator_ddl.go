package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// creationSchema is QualifiedNameGetCreationNamespace.
func (o *ddlOp) creationSchema(schema string) (string, uint32, error) {
	if schema == "" {
		path := searchPathSchemas(o.ctx)
		if len(path) == 0 {
			return "", 0, &ExecError{Code: "3F000", Message: "no schema has been selected to create in"}
		}
		schema = path[0]
	}
	d, err := o.foreignDDL()
	if err != nil {
		return "", 0, err
	}
	if err := o.lookupCreationNamespace(d, schema); err != nil {
		return "", 0, err
	}
	if o.isOwnTempSchema(schema) {
		schema = o.tempSchema()
	}
	return schema, o.ctx.Catalog.SchemaOID(schema, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)), nil
}

// lookupOperatorFunc is LookupFuncName: the function with exactly these argument
// types, and its result type. 0 when there is none.
func lookupOperatorFunc(ctx *Context, name parser.ObjectName, args []uint32) (oid, result uint32) {
	schemas := []string{name.Schema}
	if name.Schema == "" {
		schemas = append([]string{"pg_catalog"}, functionPath(ctx)...)
	}
	typeOID := func(t catalog.Type, exact []uint32, i int) uint32 {
		if i < len(exact) && exact[i] != 0 {
			return exact[i]
		}
		n := t.Name
		if t.IsArray && !strings.HasSuffix(n, "[]") {
			n += "[]"
		}
		return regTypeOIDOf(ctx, n)
	}
	rs := routineRegistry(ctx)
	for _, schema := range schemas {
		if schema == "pg_catalog" {
			for _, oid := range catalog.BuiltinProcOIDsByName(name.Name) {
				_, _, in, ok := catalog.RegprocedureNameParts(oid, nil)
				same := ok && len(in) == len(args)
				for i := 0; same && i < len(args); i++ {
					same = regTypeOIDOf(ctx, in[i].Name) == args[i]
				}
				if same {
					result, _ = catalog.ProcResultType(oid)
					return oid, result
				}
			}
		}
		if rs == nil {
			continue
		}
	next:
		for _, r := range rs.LookupByName(parser.ObjectName{Schema: schema, Name: name.Name}) {
			var in []uint32
			for i, t := range r.ArgTypes {
				if i < len(r.ArgModes) && (r.ArgModes[i] == "o" || r.ArgModes[i] == "t") {
					continue
				}
				in = append(in, typeOID(t, r.ArgTypeOIDs, i))
			}
			if len(in) != len(args) {
				continue
			}
			for i := range in {
				if in[i] == 0 || in[i] != args[i] {
					continue next
				}
			}
			return r.OID, typeOID(r.ReturnType, []uint32{r.ReturnTypeOID}, 0)
		}
	}
	return 0, 0
}

func funcNotFound(ctx *Context, name parser.ObjectName, args []uint32) error {
	types := make([]string, len(args))
	for i, a := range args {
		types[i] = RegtypeName(ctx.Catalog, a, func(schema string) bool { return !RegObjectSchemaVisible(ctx, schema) })
	}
	return &ExecError{Code: "42883", Message: "function " + name.String() + "(" + strings.Join(types, ", ") + ") does not exist"}
}

// operatorEstimator is ValidateRestrictionEstimator and ValidateJoinEstimator.
func (o *ddlOp) operatorEstimator(name parser.ObjectName, join bool) (uint32, error) {
	if name.Name == "" {
		return 0, nil
	}
	kind, args := "restriction", []uint32{catalog.OIDInternal, catalog.OIDOID, catalog.OIDInternal, catalog.OIDInt4}
	if join {
		kind, args = "join", []uint32{catalog.OIDInternal, catalog.OIDOID, catalog.OIDInternal, catalog.OIDInt2, catalog.OIDInternal}
	}
	oid, result := lookupOperatorFunc(o.ctx, name, args)
	if join {
		// The signature before PostgreSQL 8.4.
		old, oldResult := lookupOperatorFunc(o.ctx, name, args[:4])
		if oid != 0 && old != 0 {
			return 0, &ExecError{Code: "42725", Message: "join estimator function " + name.String() + " has multiple matches"}
		}
		if oid == 0 {
			oid, result = old, oldResult
		}
	}
	if oid == 0 {
		return 0, funcNotFound(o.ctx, name, args)
	}
	if result != catalog.OIDFloat8 {
		return 0, &ExecError{Code: "42P17", Message: kind + " estimator function " + name.String() + " must return type float8"}
	}
	if oid >= catalog.FirstUserOID && !o.currentRoleIsSuperuser() {
		return 0, insufficientPrivilege("", "must be superuser to specify a non-built-in %s estimator function", kind)
	}
	return oid, nil
}

// findUserOperator finds the operator whatever spelling its operand types were
// declared with; left and right are type names, "" or none for NONE. An
// empty schema searches the path.
func (o *ddlOp) findUserOperator(im *catalog.InMemory, schema, name, left, right string) *catalog.UserOperator {
	if schema == "" {
		for _, sc := range functionPath(o.ctx) {
			if op := o.findUserOperator(im, sc, name, left, right); op != nil {
				return op
			}
		}
		return nil
	}
	return userOperatorOf(o.ctx, im, schema, name, left, right)
}

func userOperatorOf(ctx *Context, im *catalog.InMemory, schema, name, left, right string) *catalog.UserOperator {
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	l, r := operandTypeOID(ctx, left), operandTypeOID(ctx, right)
	for _, op := range im.ListUserOperators(db) {
		if opl, opr := op.OperandOIDs(); op.Name == name && opl == l && opr == r &&
			userOperatorSchema(im, op) == schema {
			return op
		}
	}
	return nil
}
