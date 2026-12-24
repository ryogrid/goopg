package executor

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// The input and output of regconfig and regdictionary.

func isTextSearchRegType(name string) bool {
	return strings.EqualFold(name, "regconfig") || strings.EqualFold(name, "regdictionary")
}

type textSearchObject struct {
	oid, schema uint32
	name        string
}

func textSearchObjects(im *catalog.InMemory, typeName string, dbOid uint32) (out []textSearchObject) {
	if strings.EqualFold(typeName, "regconfig") {
		for _, c := range im.TSConfigs(dbOid) {
			out = append(out, textSearchObject{c.OID, c.NamespaceOID, c.Name})
		}
		return out
	}
	for _, d := range im.TSDicts(dbOid) {
		out = append(out, textSearchObject{d.OID, d.NamespaceOID, d.Name})
	}
	return out
}

// textSearchIn is regconfigin and regdictionaryin for a name.
func textSearchIn(ctx *Context, typeName, text string, pos int) (Datum, error) {
	names, ok := splitRegIdentifiers(text)
	if !ok {
		return NullDatum, &ExecError{Code: "42602", Pos: pos, Message: "invalid name syntax"}
	}
	oid, err := lookupTextSearch(ctx, typeName, names, pos, true)
	if err != nil {
		return NullDatum, err
	}
	return NewIntDatum(int64(oid)), nil
}

// lookupTextSearch is get_ts_config_oid and get_ts_dict_oid. The input functions ask with
// missing_ok and then name the object also when its schema is missing.
func lookupTextSearch(ctx *Context, typeName string, names []string, pos int, input bool) (uint32, error) {
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	full := strings.Join(names, ".")
	switch len(names) {
	case 1, 2:
	case 3:
		if names[0] != ctx.CurrentDatabase {
			return 0, &ExecError{Code: "0A000", Pos: pos, Message: "cross-database references are not implemented: " + full}
		}
		names = names[1:]
	default:
		return 0, &ExecError{Code: "42601", Pos: pos, Message: "improper qualified name (too many dotted names): " + full}
	}
	name, schemas := names[len(names)-1], textSearchPath(ctx)
	if len(names) == 2 {
		if err := checkSchemaUsage(ctx, names[0], pos); err != nil {
			return 0, err
		}
		schemas = names[:1]
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if !input && len(names) == 2 && im.SchemaOID(names[0], dbOid) == 0 {
			return 0, &ExecError{Code: "3F000", Pos: pos, Message: fmt.Sprintf("schema \"%s\" does not exist", names[0])}
		}
		all := textSearchObjects(im, typeName, dbOid)
		for _, schema := range schemas {
			ns := im.SchemaOID(schema, dbOid)
			for _, o := range all {
				if ns != 0 && o.schema == ns && o.name == name {
					return o.oid, nil
				}
			}
		}
	}
	kind := "configuration"
	if strings.EqualFold(typeName, "regdictionary") {
		kind = "dictionary"
	}
	return 0, &ExecError{Code: "42704", Pos: pos, Message: fmt.Sprintf("text search %s \"%s\" does not exist", kind, full)}
}

// textSearchPath is the search path with the pg_catalog that is searched first if it is not
// in it.
func textSearchPath(ctx *Context) []string {
	schemas := searchPathSchemas(ctx)
	if !slices.Contains(schemas, "pg_catalog") {
		schemas = append([]string{"pg_catalog"}, schemas...)
	}
	return schemas
}

// textSearchVisible is TSConfigIsVisibleExt and TSDictionaryIsVisibleExt.
func textSearchVisible(ctx *Context, typeName string, oid uint32) (visible, exists bool) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return false, false
	}
	for _, o := range textSearchObjects(im, typeName, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if o.oid == oid {
			found, err := lookupTextSearch(ctx, typeName, []string{o.name}, 0, true)
			return err == nil && found == oid, true
		}
	}
	return false, false
}

// textSearchName finds the name that regconfigout or regdictionaryout writes.
func textSearchName(im *catalog.InMemory, typeName string, oid uint32, qualify func(schema string) bool, dbOid uint32) (string, bool) {
	if im == nil {
		return "", false
	}
	for _, o := range textSearchObjects(im, typeName, dbOid) {
		if o.oid == oid {
			schema := im.SchemaNameForOID(o.schema)
			return regOutQualified(schema, o.name, qualify(schema)), true
		}
	}
	return "", false
}

// regCast casts to t, a reg* type. The value keeps the OID; its name appears when it is
// written.
func regCast(ctx *Context, x *optimizer.CastExpr, t string, v Datum) (Datum, error) {
	source := strings.ToLower(x.SourceType)
	if v.Kind == KindInt && t != "regtype[]" {
		switch source {
		case "int2", "smallint", "int4", "integer", "int":
			return NewIntDatum(int64(uint32(v.Int))), nil
		}
		if v.Int < 0 || v.Int > math.MaxUint32 {
			return NullDatum, &ExecError{Code: "22003", Message: "OID out of range"}
		}
		return v, nil
	}
	if t == "regtype[]" && (v.Kind == KindInt || v.Kind == KindString && !strings.Contains(v.StringValue(), "{")) {
		// An oidvector: its elements are counted from 0.
		oids := strings.Fields(v.Format())
		if len(oids) == 0 {
			return NewStringDatum("{}"), nil
		}
		return NewStringDatum(fmt.Sprintf("[0:%d]={%s}", len(oids)-1, strings.Join(oids, ","))), nil
	}
	pos := 0 // only a literal is known at parse time
	if isLiteral(x.Operand) {
		pos = castErrPos(x)
	}
	if t == "regtype[]" {
		return evalCast(v, t, pos, ctx)
	}
	return regIdentifierInput(v, t, ctx, pos)
}
