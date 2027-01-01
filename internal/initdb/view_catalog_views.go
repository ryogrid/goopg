package initdb

import (
	"github.com/goopg/goopg/internal/catalog"
)

// registerViewCatalogViews installs pg_catalog.pg_views, pg_catalog.pg_matviews
// and information_schema.views (system_views.sql, information_schema.sql).
// Their rows depend on the connecting database and on pg_get_viewdef, so
// internal/executor/operators.go's valuesOp.Open builds them
// (viewCatalogViewRows); the VirtualRows fallback, reached only without a
// session, is empty. M0150-0075.
func registerViewCatalogViews(cat *catalog.InMemory) error {
	col := func(ord int, name, typ string) catalog.Column {
		return catalog.Column{Name: name, Type: catalog.Type{Name: typ}, Ordinal: ord}
	}
	empty := func() [][]string { return nil }
	views := []*catalog.Table{
		{Schema: "pg_catalog", Name: "pg_views", Virtual: true, VirtualRows: empty, Columns: []catalog.Column{
			col(0, "schemaname", "name"), col(1, "viewname", "name"), col(2, "viewowner", "name"),
			col(3, "definition", "text"),
		}},
		{Schema: "pg_catalog", Name: "pg_matviews", Virtual: true, VirtualRows: empty, Columns: []catalog.Column{
			col(0, "schemaname", "name"), col(1, "matviewname", "name"), col(2, "matviewowner", "name"),
			col(3, "tablespace", "name"), col(4, "hasindexes", "bool"), col(5, "ispopulated", "bool"),
			col(6, "definition", "text"),
		}},
		// The columns are of information_schema's domains in PG
		// (sql_identifier, character_data, yes_or_no); text here as in the
		// other information_schema virtual tables.
		{Schema: "information_schema", Name: "views", Virtual: true, VirtualRows: empty, Columns: []catalog.Column{
			col(0, "table_catalog", "text"), col(1, "table_schema", "text"), col(2, "table_name", "text"),
			col(3, "view_definition", "text"), col(4, "check_option", "text"), col(5, "is_updatable", "text"),
			col(6, "is_insertable_into", "text"), col(7, "is_trigger_updatable", "text"),
			col(8, "is_trigger_deletable", "text"), col(9, "is_trigger_insertable_into", "text"),
		}},
	}
	for _, t := range views {
		if err := cat.RegisterVirtualTable(t); err != nil {
			return err
		}
	}
	return nil
}
