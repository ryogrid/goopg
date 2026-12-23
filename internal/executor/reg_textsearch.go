package executor

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// The input and output of regconfig and regdictionary. pg_ts_config and pg_ts_dict do
// not show what initdb makes, but its names and OIDs are known.

func isTextSearchRegType(name string) bool {
	return strings.EqualFold(name, "regconfig") || strings.EqualFold(name, "regdictionary")
}

// textSearchObject is one that a user made.
type textSearchObject struct {
	oid, schema uint32
	name        string
}

func textSearchObjects(im *catalog.InMemory, typeName string, dbOid uint32) (out []textSearchObject) {
	if strings.EqualFold(typeName, "regconfig") {
		for _, c := range im.ListUserTSConfigs(dbOid) {
			out = append(out, textSearchObject{c.OID, c.NamespaceOID, c.Name})
		}
		return out
	}
	for _, d := range im.ListUserTSDictsForDBOid(dbOid) {
		out = append(out, textSearchObject{d.OID, d.NamespaceOID, d.Name})
	}
	return out
}

const (
	simpleTSConfigOID = 3748
	simpleTSDictOID   = 3765
)

// builtinTextSearchObject is the OID that initdb of PostgreSQL 18.3 gives this one. The
// snowball script makes a dictionary and a configuration for each language in turn.
func builtinTextSearchObject(typeName, name string) (oid uint32, ok bool) {
	config := strings.EqualFold(typeName, "regconfig")
	if name == "simple" {
		if config {
			return simpleTSConfigOID, true
		}
		return simpleTSDictOID, true
	}
	lang := name
	if !config {
		if lang, ok = strings.CutSuffix(name, "_stem"); !ok {
			return 0, false
		}
	}
	i, ok := slices.BinarySearch(snowballLanguages(), lang)
	if !ok {
		return 0, false
	}
	oid = firstSnowballOID + 2*uint32(i)
	if config {
		oid++
	}
	return oid, true
}

const firstSnowballOID = 13215

var snowballLanguages = sync.OnceValue(func() []string {
	return slices.Sorted(maps.Keys(catalog.BuiltinTSConfigLanguages))
})

// builtinTextSearchName is the reverse of builtinTextSearchObject.
func builtinTextSearchName(typeName string, oid uint32) (string, bool) {
	config, langs := strings.EqualFold(typeName, "regconfig"), snowballLanguages()
	switch n := int(oid) - firstSnowballOID; {
	case config && oid == simpleTSConfigOID, !config && oid == simpleTSDictOID:
		return "simple", true
	case n < 0 || n >= 2*len(langs) || (n%2 == 1) != config:
		return "", false
	case config:
		return langs[n/2], true
	default:
		return langs[n/2] + "_stem", true
	}
}

// textSearchIn is regconfigin and regdictionaryin for a name.
func textSearchIn(ctx *Context, typeName, text string, pos int) (Datum, error) {
	im, _ := ctx.Catalog.(*catalog.InMemory)
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	names, ok := splitRegIdentifiers(text)
	if !ok {
		return NullDatum, &ExecError{Code: "42602", Pos: pos, Message: "invalid name syntax"}
	}
	full := strings.Join(names, ".")
	switch len(names) {
	case 1, 2:
	case 3:
		if names[0] != ctx.CurrentDatabase {
			return NullDatum, &ExecError{Code: "0A000", Pos: pos, Message: "cross-database references are not implemented: " + full}
		}
		names = names[1:]
	default:
		return NullDatum, &ExecError{Code: "42601", Pos: pos, Message: "improper qualified name (too many dotted names): " + full}
	}
	name, schemas := names[len(names)-1], append([]string{"pg_catalog"}, searchPathSchemas(ctx)...)
	if len(names) == 2 {
		if err := checkSchemaUsage(ctx, names[0], pos); err != nil {
			return NullDatum, err
		}
		schemas = names[:1]
	}
	for _, schema := range schemas {
		if schema == "pg_catalog" {
			if oid, ok := builtinTextSearchObject(typeName, name); ok {
				return NewIntDatum(int64(oid)), nil
			}
		}
		if im == nil {
			continue
		}
		ns := im.SchemaOID(schema, dbOid)
		for _, o := range textSearchObjects(im, typeName, dbOid) {
			if ns != 0 && o.schema == ns && o.name == name {
				return NewIntDatum(int64(o.oid)), nil
			}
		}
	}
	kind := "configuration"
	if strings.EqualFold(typeName, "regdictionary") {
		kind = "dictionary"
	}
	return NullDatum, &ExecError{Code: "42704", Pos: pos, Message: fmt.Sprintf("text search %s \"%s\" does not exist", kind, full)}
}

// textSearchName finds the name that regconfigout or regdictionaryout writes.
func textSearchName(im *catalog.InMemory, typeName string, oid uint32, qualify func(schema string) bool, dbOid uint32) (string, bool) {
	if name, ok := builtinTextSearchName(typeName, oid); ok {
		return pgQuoteIdent(name), true
	}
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
