package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// USAGE on a schema is needed to look something up in it. A schema that a role
// may not use is left out of its search path (recomputeNamespacePath), and
// naming it is an error (LookupExplicitNamespace). What was looked up at
// CREATE, as in a view or in BEGIN ATOMIC, is not checked again.

// SchemaUsable reports whether role, "" for a superuser, may use a schema. One
// that does not exist is left to the caller.
func SchemaUsable(cat catalog.Catalog, role string, dbOid uint32, schema string) bool {
	im, ok := underlyingInMemory(cat)
	if role == "" || !ok || schema == "pg_temp" {
		return true
	}
	if catalog.IsStoredName(schema) {
		return false // only a stored query has them, and that is not checked
	}
	if isTempSchemaName(schema) {
		// pg_namespace_aclmask; that of another session has no ACL
		return schema == im.OwnTempSchema() || im.SchemaOID(schema, catalog.NamespaceDBOid(dbOid)) == 0
	}
	db := catalog.NamespaceDBOid(dbOid)
	roleOID, _ := im.RoleOID(role)
	return im.Rights(catalog.RightsKey{Role: roleOID, Schema: schema, DB: db}, func() uint64 {
		oid := im.SchemaOID(schema, db)
		if oid == 0 {
			return 1
		}
		if aclAnyHeld(im, roleOID, schemaACLObject(im, schema, oid, db), []privWant{{letter: 'U'}}) {
			return 1
		}
		return 0
	}) != 0
}

func schemaInPath(ctx *Context, schema string) bool {
	if owner := sessionTempOwner(ctx); owner != "" && schema == catalog.TempSchemaName(owner) {
		return true // ctx.Catalog need not be the handle of the session
	}
	return ctx.allSchemas || SchemaUsable(ctx.Catalog, ctx.NonSuperuserRole, ctx.CurrentDatabaseOid, schema)
}

func checkSchemaUsage(ctx *Context, schema string, pos int) error {
	if schema == "" || schemaInPath(ctx, schema) {
		return nil
	}
	return &ExecError{Code: "42501", Pos: pos, Message: "permission denied for schema " + schema}
}

func checkSchemaRefs(ctx *Context, refs []parser.ObjectName) error {
	for _, n := range refs {
		if err := checkSchemaUsage(ctx, n.Schema, n.Pos()); err != nil {
			return err
		}
	}
	return nil
}

// A name in a constant, as in 's.q'::regclass, is one of the statement
// (parser.SchemaRefs), or it is in a view or a default, where PostgreSQL has
// the OID. Neither is checked when the constant is evaluated.

func namesSchemaInConstant(x *optimizer.CastExpr, err error) bool {
	e, ok := err.(*ExecError)
	if !ok || e.Code != "42501" || !isRegIdentifierTypeName(strings.TrimSuffix(strings.ToLower(x.TargetType), "[]")) {
		return false
	}
	_, ok = x.Operand.(*optimizer.StringConst)
	return ok
}

func (c *Context) withAllSchemas() *Context {
	all := *c
	all.allSchemas = true
	return &all
}

// checkSequenceArg is regclassin for the text argument of nextval, currval and
// setval.
func checkSequenceArg(ctx *Context, call *optimizer.FuncCall, args []Datum) error {
	if len(args) == 0 || args[0].Kind != KindString || ctx.NonSuperuserRole == "" {
		return nil
	}
	if s, constant := call.Args[0].(*optimizer.StringConst); constant && s.IsUntyped() {
		return nil
	}
	schema, _, _ := splitRegQualifiedName(args[0].StringValue())
	return checkSchemaUsage(ctx, schema, 0)
}

// withSchemaUsage makes the lookups through cat those of the context's role,
// which in a SECURITY DEFINER function is not the session's.
func withSchemaUsage(ctx *Context, cat catalog.Catalog) catalog.Catalog {
	sp, wrapped := cat.(*catalog.SearchPathCatalog)
	if wrapped && sp.Resolved || ctx.NonSuperuserRole == "" && (!wrapped || sp.Usage == nil) {
		return cat
	}
	if wrapped {
		c := *sp
		sp = &c
	} else {
		sp = catalog.WithSearchPath(cat, nil)
		sp.DBOid = ctx.CurrentDatabaseOid
	}
	sp.Usage = nil
	if ctx.NonSuperuserRole != "" {
		sp.Usage = func(schema string) bool { return schemaInPath(ctx, schema) }
	}
	return sp
}

// storedPlanCatalog is ctxPlanCatalog for an expression or a query that is in
// the catalog.
func storedPlanCatalog(ctx *Context) catalog.Catalog {
	c := catalog.SearchPathCatalog{Catalog: ctx.Catalog, DBOid: ctx.CurrentDatabaseOid}
	if sp, ok := ctxPlanCatalogBase(ctx).(*catalog.SearchPathCatalog); ok {
		c = *sp
	}
	c.Usage, c.Resolved = nil, true
	return optimizer.WithFdwSession(&c, ctx)
}

// typedDefault casts the constant of a default to a reg* type, as it is stored
// in PostgreSQL.
func typedDefault(typ catalog.Type, def parser.Expr) parser.Expr {
	if lit, ok := def.(*parser.StringConst); ok && !typ.IsArray && isRegIdentifierTypeName(strings.ToLower(typ.Name)) {
		return parser.NewCastExpr(lit.Pos(), lit, parser.ObjectName{Name: strings.ToLower(typ.Name)}, nil)
	}
	return def
}
