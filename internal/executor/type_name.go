package executor

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/pl/plpgsql"
)

// typenameType is the check of typenameType (parse_type.c): a type name must mean a
// type that is defined. The error is at pos.
func typenameType(ctx *Context, t parser.ColumnType, pos int) error {
	if ctx.Catalog == nil {
		return nil
	}
	c := functionCatalog(ctx)
	if err := lookupTypeName(c, t, pos); err != nil {
		return err
	}
	if t = splitTypeName(t); c.IsShellType(t) {
		return &ExecError{Code: "42704", Message: fmt.Sprintf("type \"%s\" is only a shell", typeNameText(t)), Pos: pos}
	}
	return nil
}

// lookupTypeName is the error of a name that means no type at all.
func lookupTypeName(c *parsefunc.Catalog, t parser.ColumnType, pos int) error {
	err := c.CheckTypeName(splitTypeName(t))
	if e, ok := err.(*parsefunc.Error); ok {
		return &ExecError{Code: e.Code, Message: e.Message, Pos: pos}
	}
	return err
}

// columnTypeReferences replaces the types of the form t.a%TYPE in args.
func columnTypeReferences(ctx *Context, args []parser.FunctionArg) ([]parser.FunctionArg, error) {
	args = slices.Clone(args)
	for i := range args {
		var err error
		if args[i].Type, err = columnTypeReference(ctx, args[i].Type); err != nil {
			return nil, err
		}
	}
	return args, nil
}

// columnTypeReference is the case pct_type of LookupTypeNameExtended.
func columnTypeReference(ctx *Context, t parser.ColumnType) (parser.ColumnType, error) {
	if t.OfColumn == nil {
		return t, nil
	}
	of := t.OfColumn
	n := len(of)
	rel := parser.ObjectName{Name: of[n-2]}
	if n > 2 {
		rel.Schema = of[n-3]
	}
	tbl, ok := ctxPlanCatalogBase(ctx).LookupTable(rel, ctx.CurrentDatabaseOid)
	if !ok {
		return t, &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" does not exist", rel)}
	}
	at := columnNumber(tbl, of[n-1])
	if at < 0 || tbl.Columns[at].Dropped {
		return t, &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", of[n-1], rel.Name), Pos: t.Pos()}
	}
	c := tbl.Columns[at]
	oid := uint32(buildUserPGAttributeRow(ctx.Catalog, tbl, c)[2].Int)
	types := functionCatalog(ctx)
	ctx.AddNotice(fmt.Sprintf("type reference %s converted to %s", t.Name, types.FormatTypeBE(oid)))
	out := parser.NewColumnType("", c.Type.Name, c.Type.Args, c.Type.IsArray)
	if oid >= catalog.FirstUserOID {
		out = parser.NewColumnType("", types.GoopgTypeName(oid), nil, false)
	}
	return splitTypeName(out), nil
}

// splitTypeName gives the schema and the brackets of a name their own fields.
func splitTypeName(t parser.ColumnType) parser.ColumnType {
	if name, isArray := strings.CutSuffix(t.Name, "[]"); isArray {
		t.Name, t.IsArray = name, true
	}
	if schema, name, qualified := strings.Cut(t.Name, "."); qualified && t.Schema == "" {
		t.Schema, t.Name = schema, name
	}
	return t
}

// typeNameText is TypeNameToString.
func typeNameText(t parser.ColumnType) string {
	if t.Schema != "" {
		return t.Schema + "." + t.Name
	}
	return t.Name
}

// checkColumnType is typenameType for a column. transformColumnDefinition replaces the
// serial types.
func checkColumnType(ctx *Context, t parser.ColumnType) error {
	if t.Schema == "" && catalog.IsSerialTypeName(t.Name) {
		if t.IsArray {
			return &ExecError{Code: "0A000", Message: "array of serial is not implemented", Pos: t.Pos()}
		}
		return nil
	}
	return typenameType(ctx, t, t.Pos())
}

// checkColumnTypes is checkColumnType for the columns of CREATE TABLE. Those of a typed
// table and of a partition name no type.
func checkColumnTypes(ctx *Context, s *parser.CreateTableStmt) error {
	for _, c := range s.Columns {
		if c.Type.Name == "" {
			continue
		}
		if err := checkColumnType(ctx, c.Type); err != nil {
			return err
		}
	}
	return nil
}

// attributeTypeName is typenameType for a type that the statement keeps as a text.
func attributeTypeName(ctx *Context, text string, pos int) error {
	_, _, name, isArray := parseCompositeFieldType(text)
	return typenameType(ctx, parser.ColumnType{Name: name, IsArray: isArray}, pos)
}

// checkAttributeType is CheckAttributeType for a pseudo-type.
func checkAttributeType(ctx *Context, column string, t parser.ColumnType) error {
	if name := pseudoTypeOf(ctx, t); name != "" {
		return &ExecError{Code: "42P16", Message: fmt.Sprintf("column \"%s\" has pseudo-type %s", column, name)}
	}
	return nil
}

// pseudoTypeOf is the name of a pseudo-type, "" for another type.
func pseudoTypeOf(ctx *Context, t parser.ColumnType) string {
	if ctx.Catalog == nil {
		return ""
	}
	return functionCatalog(ctx).PseudoTypeName(splitTypeName(t))
}

// checkCastTypes is typenameType for the casts of an expression that is stored without
// being planned.
func checkCastTypes(ctx *Context, e parser.Expr) error {
	if e == nil {
		return nil
	}
	return castTypesIn(ctx, reflect.ValueOf(&e))
}

// checkStatementCasts is checkCastTypes for the queries among stmts, whose text body
// gives the positions.
func checkStatementCasts(ctx *Context, stmts []parser.Stmt, body string) error {
	for _, st := range stmts {
		switch st.(type) {
		case *parser.SelectStmt, *parser.InsertStmt, *parser.UpdateStmt, *parser.DeleteStmt, *parser.MergeStmt:
		default:
			continue // not analyzed before it runs
		}
		if err := castTypesIn(ctx, reflect.ValueOf(st)); err != nil {
			if e, ok := err.(*ExecError); ok {
				e.InternalQuery, e.InternalPos, e.Pos = body, e.Pos, 0
			}
			return err
		}
	}
	return nil
}

func castTypesIn(ctx *Context, v reflect.Value) (err error) {
	if ctx.Catalog == nil {
		return nil
	}
	cat := ctxPlanCatalogBase(ctx)
	rewriteExprValue(v, func(x parser.Expr) (parser.Expr, bool) {
		c, ok := x.(*parser.CastExpr)
		if !ok || err != nil || isRowTypeOf(ctx.creating, c.Type) || analyzer.TypeNameExists == nil || analyzer.TypeNameExists(cat, c.Type.Schema, c.Type.Name) {
			return nil, false
		}
		pos := c.TypeNamePos()
		if pos == 0 {
			pos = c.Pos()
		}
		err = &ExecError{Code: "42704", Message: fmt.Sprintf("type \"%s\" does not exist", typeNameText(parser.ColumnType{Schema: c.Type.Schema, Name: c.Type.Name})), Pos: pos}
		return nil, false
	}, 0)
	return err
}

func isRowTypeOf(table, typ parser.ObjectName) bool {
	return table.Name != "" && strings.TrimSuffix(typ.Name, "[]") == table.Name && (typ.Schema == "" || typ.Schema == table.Schema)
}

// checkDeclaredTypes is the check of the variables' types when PL/pgSQL compiles body.
func checkDeclaredTypes(ctx *Context, b *plpgsql.Block, body string) error {
	for _, d := range b.Declared {
		if err := typenameType(ctx, d.Type, d.TypePos()); err != nil {
			if e, ok := err.(*ExecError); ok {
				e.InternalQuery, e.InternalPos, e.Pos = body, e.Pos, 0
			}
			return err
		}
	}
	return nil
}

// checkPLpgSQLBody is the part of plpgsql_validator that goopg has. A body that goopg's
// parser does not read fails when it is called.
func (o *ddlOp) checkPLpgSQLBody(body string) error {
	if !o.checksFunctionBodies() {
		return nil
	}
	b, err := parsePLpgSQLBody(body)
	if err != nil {
		return nil
	}
	return checkDeclaredTypes(o.ctx, b, body)
}

// checksFunctionBodies is the setting check_function_bodies.
func (o *ddlOp) checksFunctionBodies() bool {
	if o.ctx.GetSetting == nil {
		return true
	}
	v, _ := o.ctx.GetSetting("check_function_bodies")
	switch strings.ToLower(v) {
	case "off", "false", "0", "no":
		return false
	}
	return true
}

// pgTypeofOID is pgTypeofOIDForName, which does not know a name with a schema.
func pgTypeofOID(ctx *Context, cat catalog.Catalog, name string) uint32 {
	if ctx != nil && ctx.Catalog != nil && strings.Contains(name, ".") {
		if oid := functionCatalog(ctx).StoredTypeOID(name); oid != 0 {
			return oid
		}
	}
	return pgTypeofOIDForName(cat, name)
}
