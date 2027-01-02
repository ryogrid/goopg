package catalog

import (
	_ "embed"
	"encoding/json"
	"sync"
)

// system_viewdefs.json holds PostgreSQL 18.3's pg_get_viewdef(oid, false) and
// pg_get_viewdef(oid, true) of the 145 initdb system views, keyed by
// "schema.name", as scripts/capture-system-viewdefs.sh records them from a
// scratch PG 18.3 cluster. goopg computes these views as virtual tables with
// no stored query, so their definitions are PG's own deparsed rules: pg_dump
// --schema pg_catalog refuses a view whose definition is empty (002_pg_dump,
// M0110-0001k). Captured with the default search_path, so objects outside
// pg_catalog (information_schema's) are schema-qualified.
//
//go:embed system_viewdefs.json
var systemViewDefsJSON []byte

var systemViewDefs = sync.OnceValue(func() map[string][2]string {
	var m map[string][2]string
	if err := json.Unmarshal(systemViewDefsJSON, &m); err != nil {
		panic("catalog: system_viewdefs.json: " + err.Error())
	}
	return m
})

// SystemViewDef is pg_get_viewdef(view, pretty) of the system view
// schema.name; ok is false for a relation that is not one.
func SystemViewDef(schema, name string, pretty bool) (string, bool) {
	d, ok := systemViewDefs()[schema+"."+name]
	if !ok {
		return "", false
	}
	if pretty {
		return d[1], true
	}
	return d[0], true
}

// SystemViewByOID is the system view with that OID.
func SystemViewByOID(oid uint32) (SystemView, bool) {
	for _, sv := range SeedSystemViews() {
		if sv.OID == oid {
			return sv, true
		}
	}
	return SystemView{}, false
}
