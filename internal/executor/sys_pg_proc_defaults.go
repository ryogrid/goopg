package executor

import (
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/parser"
)

// Argument defaults of functions, as text and as pg_proc.proargdefaults.

// argDefaultSQL is the text of a default expression after
// interpret_function_parameter_list has coerced it to the parameter's type.
func argDefaultSQL(e parser.Expr, typeName string, typeOID uint32) string {
	sql := defaultExprToSQL(e)
	switch e.(type) {
	case *parser.StringConst, *parser.NullConst:
		switch t := canonicalTypeName(typeName, typeOID); t {
		case "boolean", "integer", "smallint", "bigint", "numeric", "real", "double precision":
			if _, isNull := e.(*parser.NullConst); !isNull {
				return sql // the constant would have to be converted, not labelled
			}
			return sql + "::" + t
		default:
			return sql + "::" + t
		}
	}
	return sql
}

// argDefaultText is the default of parameter i as pg_get_functiondef shows it.
func argDefaultText(ctx *Context, r *catalog.Routine, i int) string {
	sql := r.ArgDefaults[i]
	e, err := parser.ParseExpr(sql)
	if err != nil {
		return displayOperators(ctx, sql)
	}
	if c, ok := e.(*parser.CastExpr); ok && i < len(r.ArgTypeOIDs) {
		// The constant is one of the base type of a domain.
		funcs := functionCatalog(ctx)
		if _, constant := c.Operand.(*parser.StringConst); constant && funcs.GetBaseType(r.ArgTypeOIDs[i]) != r.ArgTypeOIDs[i] {
			cp := *c
			cp.Type = parser.ObjectName{Name: funcs.GoopgTypeName(funcs.GetBaseType(r.ArgTypeOIDs[i]))}
			e = &cp
		}
	}
	if text, _, ok := tableExprPrinter(ctx, nil, false).print(e); ok {
		sql = text
	}
	return displayOperators(ctx, sql)
}

// argDefaultsDatum is proargdefaults. A C function's defaults are stored as
// PostgreSQL stores them when they are simple constants, so that a PostgreSQL
// standby can call it; anything else is goopg's own record of the routine.
func argDefaultsDatum(cat catalog.Catalog, r *catalog.Routine) Datum {
	if r.Language == "c" {
		if list, ok := argDefaultNodes(r); ok {
			return NewStringDatum(nodes.OutList(list))
		}
	}
	return argMetaDatum(r)
}

func argDefaultNodes(r *catalog.Routine) ([]nodes.Node, bool) {
	var list []nodes.Node
	for i, d := range r.ArgDefaults {
		if d == "" {
			continue
		}
		stmts, err := parser.Parse("SELECT " + d)
		if err != nil {
			return nil, false
		}
		e := stmts[0].(*parser.SelectStmt).Targets[0].Expr
		if c, ok := e.(*parser.CastExpr); ok {
			e = c.Operand
		}
		c, ok := argDefaultConst(e, catalog.TypeNameToOID(r.ArgTypes[i].Name))
		if !ok {
			return nil, false
		}
		list = append(list, c)
	}
	return list, len(list) > 0
}

func argDefaultConst(e parser.Expr, typ uint32) (*nodes.Const, bool) {
	zero := map[uint32]func() *nodes.Const{
		catalog.OIDText: func() *nodes.Const { return nodes.NewTextConst("") },
		catalog.OIDBool: func() *nodes.Const { return nodes.NewBoolConst(false) },
		catalog.OIDInt2: func() *nodes.Const { return nodes.NewInt2Const(0) },
		catalog.OIDInt4: func() *nodes.Const { return nodes.NewInt4Const(0) },
		catalog.OIDInt8: func() *nodes.Const { return nodes.NewInt8Const(0) },
	}[typ]
	if zero == nil {
		return nil, false
	}
	switch v := e.(type) {
	case *parser.NullConst:
		c := zero()
		c.ConstIsNull, c.Datum = true, nil
		return c, true
	case *parser.StringConst:
		return nodes.NewTextConst(v.Value), typ == catalog.OIDText
	case *parser.BooleanConst:
		return nodes.NewBoolConst(v.Value), typ == catalog.OIDBool
	case *parser.IntegerConst:
		// Another integer type would be a cast of the int4 constant.
		return nodes.NewInt4Const(int32(v.Value)), typ == catalog.OIDInt4 && int64(int32(v.Value)) == v.Value
	}
	return nil, false
}

// DecodeArgDefaults reads a proargdefaults in PostgreSQL's layout into the form
// of Routine.ArgDefaults, for the parameters r has. ok is false for a list with
// anything but simple constants.
func DecodeArgDefaults(tree string, r *catalog.Routine) (defaults []string, ok bool) {
	list, err := nodes.ReadList(tree)
	if err != nil {
		return nil, false
	}
	defaults = make([]string, len(r.ArgTypes))
	for i := len(r.ArgTypes) - 1; i >= 0 && len(list) > 0; i-- {
		if i < len(r.ArgModes) && r.ArgModes[i] == "o" {
			continue
		}
		c, isConst := list[len(list)-1].(*nodes.Const)
		if !isConst {
			return nil, false
		}
		list = list[:len(list)-1]
		if defaults[i], ok = constSQL(c, canonicalTypeName(r.ArgTypes[i].Name, 0)); !ok {
			return nil, false
		}
	}
	return defaults, len(list) == 0
}

func constSQL(c *nodes.Const, typeName string) (string, bool) {
	if c.ConstIsNull {
		return "NULL::" + typeName, true
	}
	switch c.ConstType {
	case catalog.OIDText:
		if len(c.Datum) < 4 {
			return "", false
		}
		return "'" + strings.ReplaceAll(string(c.Datum[4:]), "'", "''") + "'::text", true
	case catalog.OIDBool, catalog.OIDInt2, catalog.OIDInt4, catalog.OIDInt8:
		if len(c.Datum) != 8 {
			return "", false
		}
		v := int64(binary.LittleEndian.Uint64(c.Datum))
		if c.ConstType == catalog.OIDBool {
			return strconv.FormatBool(v != 0), true
		}
		return strconv.FormatInt(v, 10), true
	}
	return "", false
}
