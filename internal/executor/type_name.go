package executor

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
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
	out, oid, err := typeOfColumn(ctx, t.OfColumn)
	if ee, ok := err.(*ExecError); ok && ee.Code == "42703" {
		ee.Pos = t.Pos()
	}
	if err != nil {
		return t, err
	}
	ctx.AddNotice(fmt.Sprintf("type reference %s converted to %s", t.Name, functionCatalog(ctx).FormatTypeBE(oid)))
	return out, nil
}

// typeOfColumn is the type of the column with the name of, after that of its relation.
func typeOfColumn(ctx *Context, of []string) (out parser.ColumnType, oid uint32, err error) {
	n := len(of)
	rel := parser.ObjectName{Name: of[n-2]}
	if n > 2 {
		if rel.Schema = of[n-3]; !schemaExistsForReg(ctx, rel.Schema) {
			return out, 0, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", rel.Schema)}
		}
	}
	tbl, ok := ctxPlanCatalogBase(ctx).LookupTable(rel, ctx.CurrentDatabaseOid)
	if !ok {
		return out, 0, &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" does not exist", rel)}
	}
	at := columnNumber(tbl, of[n-1])
	if at < 0 || tbl.Columns[at].Dropped {
		return out, 0, &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", of[n-1], rel.Name)}
	}
	c := tbl.Columns[at]
	oid = uint32(buildUserPGAttributeRow(ctx.Catalog, tbl, c)[2].Int)
	out = parser.NewColumnType("", c.Type.Name, c.Type.Args, c.Type.IsArray)
	if oid >= catalog.FirstUserOID {
		out = parser.NewColumnType("", functionCatalog(ctx).GoopgTypeName(oid), nil, false)
	}
	return splitTypeName(out), oid, nil
}

func functionArgNames(args []parser.FunctionArg) []string {
	names := make([]string, len(args))
	for i, a := range args {
		names[i] = a.Name
	}
	return names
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

// typeLookupName is the name that the catalog's registries of types know.
func typeLookupName(n parser.ObjectName) string {
	_, name := sqlkeywords.QualifyTypeName(n.Schema, n.Name)
	return name
}

// spelledUserType is how a type of the user in the schema ns is written in
// goopg's catalog entries.
func spelledUserType(im *catalog.InMemory, ns uint32, name string) string {
	return typeLookupName(parser.ObjectName{Schema: cmpOrPublic(im.SchemaNameForOID(ns)), Name: name})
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
			return errorInBody(ctx, body, err)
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
		if !ok || err != nil || isRowTypeOf(ctx.creating, c.Type) {
			return nil, false
		}
		e := parsefunc.TypeNameError(cat, c.Type)
		if e == nil {
			return nil, false
		}
		pos := c.TypeNamePos()
		if pos == 0 {
			pos = c.Pos()
		}
		err = &ExecError{Code: e.Code, Message: e.Message, Pos: pos}
		return nil, false
	}, 0)
	return err
}

func isRowTypeOf(table, typ parser.ObjectName) bool {
	return table.Name != "" && strings.TrimSuffix(typ.Name, "[]") == table.Name && (typ.Schema == "" || typ.Schema == table.Schema)
}

// checkDeclaredTypes is the check of the variables' types when PL/pgSQL compiles the body
// of r, which has the names of its parameters.
func checkDeclaredTypes(ctx *Context, b *plpgsql.Block, r *catalog.Routine) error {
	param := func(name string) (catalog.Type, bool) {
		if r.ReturnType.Name == "trigger" && (strings.HasPrefix(name, "tg_") || name == "new" || name == "old") {
			return catalog.Type{Name: "text"}, true
		}
		return catalog.Type{Name: "text"}, slices.Contains(r.ArgNames, name) || strings.HasPrefix(name, "$")
	}
	for _, d := range b.Declared {
		if d.AliasFor != nil {
			continue
		}
		var err error
		if d.TypeOf == nil {
			err = typenameType(ctx, d.Type, d.TypePos())
		} else if name := d.TypeOf[0]; len(d.TypeOf) == 1 && !d.IsRow && r.ReturnType.Name == "trigger" && (name == "new" || name == "old") {
			return compileErrorAtCreate(ctx, &plpgsql.SyntaxError{Pos: d.TypePos() + len(name), Code: "42601",
				Message: "syntax error at or near \"%\"", Context: "invalid type name \"" + name + "%type\""}, r.Name, r.Body)
		} else if _, err := referencedType(ctx, d, param); err != nil {
			return compileErrorAtCreate(ctx, err, r.Name, r.Body)
		}
		if err != nil {
			return errorInBody(ctx, r.Body, err)
		}
		if err := pseudoTypeVariable(ctx, d, catalogTypeFromColumnType(d.Type)); d.TypeOf == nil && err != nil {
			return compileErrorAtCreate(ctx, err, r.Name, r.Body)
		}
		if err := checkDeclaredCollation(ctx, d, r); err != nil {
			return compileErrorAtCreate(ctx, err, r.Name, r.Body)
		}
	}
	return nil
}

// pseudoTypeVariable is the error of plpgsql_build_variable for a pseudo-type.
func pseudoTypeVariable(ctx *Context, d *plpgsql.Declaration, t catalog.Type) *plpgsql.SyntaxError {
	c := functionCatalog(ctx)
	oid := c.TypeOID(t)
	if ti := c.Type(oid); ti == nil || ti.TypType != 'p' || oid == parsefunc.RecordOID {
		return nil
	}
	return &plpgsql.SyntaxError{Code: "0A000", Message: fmt.Sprintf("variable \"%s\" has pseudo-type %s", d.Name, c.FormatTypeBE(oid)), NoPos: true, Near: d.Pos()}
}

// checkPLpgSQLSignature is the check of plpgsql_validator for the types of the arguments and
// of the result.
func checkPLpgSQLSignature(ctx *Context, r *catalog.Routine) error {
	c := functionCatalog(ctx)
	pseudo := func(t catalog.Type) (uint32, bool) {
		oid := c.TypeOID(t)
		ti := c.Type(oid)
		return oid, ti != nil && ti.TypType == 'p' && oid != parsefunc.RecordOID && !parsefunc.IsPolymorphic(oid)
	}
	if oid, ok := pseudo(r.ReturnType); ok && !r.IsProcedure {
		switch r.ReturnType.Name {
		case "void", "trigger", "event_trigger":
		default:
			return &ExecError{Code: "0A000", Message: "PL/pgSQL functions cannot return type " + c.FormatTypeBE(oid)}
		}
	}
	for i, t := range r.ArgTypes {
		if i < len(r.ArgModes) && (r.ArgModes[i] == "o" || r.ArgModes[i] == "t") {
			continue
		}
		if oid, ok := pseudo(t); ok {
			return &ExecError{Code: "0A000", Message: "PL/pgSQL functions cannot accept type " + c.FormatTypeBE(oid)}
		}
	}
	return nil
}

// checkDeclaredCollation checks the COLLATE of a declaration.
func checkDeclaredCollation(ctx *Context, d *plpgsql.Declaration, r *catalog.Routine) *plpgsql.SyntaxError {
	if d.Collate.Name == "" {
		return nil
	}
	fail := func(code, format string, args ...any) *plpgsql.SyntaxError {
		return &plpgsql.SyntaxError{Code: code, Message: fmt.Sprintf(format, args...), NoPos: true, Near: d.Pos()}
	}
	if _, err := collationOID(ctx, 0, d.Collate); err != nil {
		return fail(err.(*ExecError).Code, "%s", err.(*ExecError).Message)
	}
	if d.TypeOf == nil {
		c := parsefunc.NewCatalog(ctxPlanCatalog(ctx))
		oid := c.TypeOID(catalogTypeFromColumnType(d.Type))
		if t := c.Type(oid); t != nil && t.Collation == 0 {
			return &plpgsql.SyntaxError{Code: "42804", Message: "collations are not supported by type " + c.FormatTypeBE(oid), Pos: d.CollatePos}
		}
	}
	return nil
}

// referencedType is the type of a variable declared with %TYPE or %ROWTYPE (the functions
// plpgsql_parse_*type). param finds the parameters and other variables outside the body.
func referencedType(ctx *Context, d *plpgsql.Declaration, param func(name string) (catalog.Type, bool)) (t catalog.Type, _ *plpgsql.SyntaxError) {
	fail := func(code, format string, args ...any) (catalog.Type, *plpgsql.SyntaxError) {
		return t, &plpgsql.SyntaxError{Code: code, Message: fmt.Sprintf(format, args...), NoPos: true, Near: d.Pos()}
	}
	n := len(d.TypeOf)
	switch {
	case d.IsRow:
		rel := parser.ObjectName{Name: d.TypeOf[n-1]}
		if n > 1 {
			rel.Schema = d.TypeOf[n-2]
		}
		if n > 2 && d.TypeOf[0] != ctx.CurrentDatabase {
			return fail("0A000", "cross-database references are not implemented: \"%s\"", strings.Join(d.TypeOf, "."))
		}
		if n > 1 && !schemaExistsForReg(ctx, rel.Schema) {
			return fail("3F000", "schema \"%s\" does not exist", rel.Schema)
		}
		tbl, ok := ctxPlanCatalogBase(ctx).LookupTable(rel, ctx.CurrentDatabaseOid)
		if !ok {
			return fail("42P01", "relation \"%s\" does not exist", rel)
		}
		t.Name = rowTypeName(tbl)
	case n == 1:
		var ok bool
		if t, ok = param(d.TypeOf[0]); !ok {
			return fail("42704", "variable \"%s\" does not exist", d.TypeOf[0])
		}
	default:
		col, _, err := typeOfColumn(ctx, d.TypeOf)
		if ee, ok := err.(*ExecError); ok {
			return fail(ee.Code, "%s", ee.Message)
		}
		if t = catalogTypeFromColumnType(col); col.Schema != "" {
			t.Name = col.Schema + "." + col.Name
		}
	}
	if d.Type.IsArray {
		elem := t
		if t.IsArray = true; functionCatalog(ctx).TypeOID(t) == 0 {
			return fail("42704", "could not find array type for data type %s", functionCatalog(ctx).FormatTypeBE(functionCatalog(ctx).TypeOID(elem)))
		}
		if err := pseudoTypeVariable(ctx, d, t); err != nil && elem.Name == "record" {
			return t, err
		}
	}
	return t, nil
}

// pgTypeofOID is pgTypeofOIDForName, which does not know a name with a schema nor a table.
func pgTypeofOID(ctx *Context, cat catalog.Catalog, name string) uint32 {
	if ctx != nil && ctx.Catalog != nil && strings.Contains(name, ".") {
		if oid := functionCatalog(ctx).StoredTypeOID(name); oid != 0 {
			return oid
		}
	}
	oid := pgTypeofOIDForName(cat, name)
	if oid == catalog.OIDText && name != "text" && ctx != nil && ctx.Catalog != nil {
		// The row type of a table is none of the registries there.
		if row := functionCatalog(ctx).StoredTypeOID(name); row != 0 {
			return row
		}
	}
	return oid
}

// formatTypeName is format_type_be for a user type: its name, qualified when
// its schema is not on the search path (the resolver's spelling), or name
// when the OID does not resolve. M0150-0152.
func formatTypeName(ctx *Context, oid uint32, name string) string {
	if ctx == nil || oid == 0 {
		return name
	}
	if n := parsefunc.NewCatalog(ctxPlanCatalogBase(ctx)).GoopgTypeName(oid); n != "" {
		return n
	}
	return name
}
