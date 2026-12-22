package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// regFieldsAsNames returns row with each reg*-typed field (regclass,
// regtype, regproc, …) holding a catalog OID replaced by the name that
// type's output function prints, so a record built from the row reads as
// PG's record_out writes it: record_out (rowtypes.c) calls every column's
// own output function, and regclassout prints the relation name, not the
// OID. typeNames is parallel to row; a field with no type, another type or a
// non-OID value is left as it is. The input row is not modified.
//
// A function with several output parameters returns such a record, and a
// `SELECT * FROM f()` splits it back into columns; without this the
// regclass column of truncate.sql's tp_chk_data() printed the bare OID once
// `oid::regclass` kept the OID for the wire formatter to render
// (cdb3a4fe5).
func regFieldsAsNames(ctx *Context, typeNames []string, row Row) Row {
	if ctx == nil || ctx.Catalog == nil {
		return row
	}
	var out Row
	for i, d := range row {
		if i >= len(typeNames) || d.IsNull() || d.Kind != KindInt || !isRegTypeName(typeNames[i]) {
			continue
		}
		if out == nil {
			out = append(Row(nil), row...)
		}
		visible := func(sc string) bool { return RegObjectSchemaVisible(ctx, sc) }
		if ctx.GetSetting == nil {
			visible = func(string) bool { return true }
		}
		render := RegOutRendererVisible(ctx.Catalog, visible, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
		out[i] = NewStringDatum(render(strings.ToLower(typeNames[i]), uint32(d.Int)))
	}
	if out == nil {
		return row
	}
	return out
}

// isRegTypeName reports whether name is one of the OID alias types whose
// output function prints an object name.
func isRegTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "regclass", "regtype", "regproc", "regprocedure", "regoper", "regoperator",
		"regrole", "regnamespace", "regcollation", "regconfig", "regdictionary":
		return true
	}
	return false
}

// schemaTypeNames lists a plan schema's column type names.
func schemaTypeNames(sch optimizer.Schema) []string {
	out := make([]string, len(sch))
	for i, c := range sch {
		out[i] = c.Type.Name
	}
	return out
}

// routineOutTypeNames lists the type names of a routine's output parameters
// (OUT and INOUT) in declaration order — the columns of its result record.
func routineOutTypeNames(r *catalog.Routine) []string {
	var out []string
	for i, m := range r.ArgModes {
		if m != "o" && m != "b" {
			continue
		}
		name := ""
		if i < len(r.ArgTypes) {
			name = r.ArgTypes[i].Name
		}
		out = append(out, name)
	}
	return out
}
