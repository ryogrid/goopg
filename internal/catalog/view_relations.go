package catalog

import (
	"sort"
	"sync"
)

// ViewRelations returns the live handles of dbOid's views and materialized
// views (pg_class relkind 'v' and 'm'), in OID order: the relations that
// pg_views, pg_matviews and information_schema.views list. The system views
// initdb makes are not among them; see SeedSystemViews. M0150-0075.
func (c *InMemory) ViewRelations(dbOid uint32) []*Table {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []*Table
	for _, t := range c.ns(dbOid).tables {
		if t.View != nil || t.IsMatView {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OID < out[j].OID })
	return out
}

// SystemView is a view of PG 18.3's initdb (a seeded pg_class row of relkind
// 'v'), in pg_catalog or information_schema, owned by the bootstrap superuser.
type SystemView struct {
	OID          uint32
	Schema, Name string
}

// SeedSystemViews lists the system views of the seeded pg_class rows, in OID
// order. goopg computes them as virtual tables without a stored query, so
// they have no definition here. M0150-0075.
// The slice is shared: callers must not change it.
func SeedSystemViews() []SystemView { return seedSystemViews() }

var seedSystemViews = sync.OnceValue(func() []SystemView {
	loadSystemRels()
	var out []SystemView
	for oid, r := range systemRelByOID {
		if seedViewNames()[r.name] && (r.schema == "pg_catalog" || r.schema == "information_schema") {
			if _, kind, _, ok := SeedRelationStorage(oid); ok && kind == "v" {
				out = append(out, SystemView{OID: oid, Schema: r.schema, Name: r.name})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OID < out[j].OID })
	return out
})
