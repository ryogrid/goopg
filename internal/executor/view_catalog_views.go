package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// The system views that list views (system_views.sql pg_views and
// pg_matviews, information_schema.sql views), per database: relations of
// relkind 'v' / 'm' with pg_get_viewdef(c.oid) as their definition. goopg's
// own system views are virtual tables without a stored query; they are
// listed with PG 18.3's definitions (catalog.SystemViewDef). M0150-0075,
// M0110-0001k.

// viewDefinitionText is pg_get_viewdef(view, pretty) for a view or
// materialized view: the stored query deparsed as ruleutils prints it, or the
// captured text outside the deparser's subset. ok is false where PG would
// have a definition goopg cannot give (NULL).
func viewDefinitionText(ctx *Context, im *catalog.InMemory, view *catalog.Table, pretty bool) (string, bool) {
	if view == nil || view.View == nil || view.ViewDef == "" {
		return "", false
	}
	// M0148-0001g: deparse the stored body as ruleutils prints the
	// analysed query (viewdef_deparse.go); outside its subset, fall back
	// to the captured text below.
	if txt, ok := deparseViewDef(ctx, view, im, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), relationVisibleFunc(ctx, im), pretty); ok {
		return displayOperators(ctx, txt), true
	}
	def := view.ViewDef
	if viewDefIsNodeTree(def) {
		// A restored canonical rule the deparser could not print: never
		// hand back the node tree as if it were the query text
		// (M0149-0001h1a81b).
		return "", false
	}
	// A `CREATE VIEW v (c1, c2, …) AS …` explicit column list renames the
	// view's output columns. PG's pg_get_viewdef bakes those names into the
	// SELECT as `expr AS cN`; goopg captures the body verbatim (no deparser),
	// so splice the aliases into the raw select-list text. Skipped (raw text
	// returned) when the view has no explicit column list. M0110-0001 (DU-002).
	if len(view.ViewColumnAliases) > 0 {
		def = applyViewColumnAliases(def, view.ViewColumnAliases)
	}
	return displayOperators(ctx, def) + ";", true
}

// systemViewDefCell is pg_get_viewdef(c.oid) of a system view, PG 18.3's
// text (catalog.SystemViewDef, M0110-0001k).
func systemViewDefCell(sv catalog.SystemView) string {
	if def, ok := catalog.SystemViewDef(sv.Schema, sv.Name, false); ok {
		return def
	}
	return catalog.VirtualNull
}

// viewCatalogViewRows serves the three views for valuesOp.Open.
func viewCatalogViewRows(ctx *Context, tbl *catalog.Table) ([][]string, bool) {
	if ctx == nil || !tbl.Virtual {
		return nil, false
	}
	switch {
	case tbl.Schema == "pg_catalog" && tbl.Name == "pg_views":
		return pgViewsRows(ctx), true
	case tbl.Schema == "pg_catalog" && tbl.Name == "pg_matviews":
		return pgMatviewsRows(ctx), true
	case tbl.Schema == "information_schema" && tbl.Name == "views":
		return informationSchemaViewsRows(ctx), true
	}
	return nil, false
}

func viewCatalogContext(ctx *Context) (*catalog.InMemory, uint32, bool) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, 0, false
	}
	return im, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), true
}

func viewSchemaName(t *catalog.Table) string {
	if t.Schema == "" {
		return "public"
	}
	return t.Schema
}

func viewDefinitionCell(ctx *Context, im *catalog.InMemory, t *catalog.Table) string {
	if def, ok := viewDefinitionText(ctx, im, t, false); ok {
		return def
	}
	return catalog.VirtualNull
}

// pgViewsRows is pg_catalog.pg_views: schemaname, viewname, viewowner,
// definition for every relation of relkind 'v'.
func pgViewsRows(ctx *Context) [][]string {
	im, db, ok := viewCatalogContext(ctx)
	if !ok {
		return nil
	}
	var rows [][]string
	for _, sv := range catalog.SeedSystemViews() {
		rows = append(rows, []string{sv.Schema, sv.Name, im.RoleNameForOID(catalog.BootstrapSuperuserOID), systemViewDefCell(sv)})
	}
	for _, t := range im.ViewRelations(db) {
		if catalog.TableRelkind(t) != "v" {
			continue
		}
		rows = append(rows, []string{viewSchemaName(t), t.Name, im.RoleNameForOID(t.OwnerOID()), viewDefinitionCell(ctx, im, t)})
	}
	return rows
}

// pgMatviewsRows is pg_catalog.pg_matviews: schemaname, matviewname,
// matviewowner, tablespace, hasindexes, ispopulated, definition.
func pgMatviewsRows(ctx *Context) [][]string {
	im, db, ok := viewCatalogContext(ctx)
	if !ok {
		return nil
	}
	var rows [][]string
	for _, t := range im.ViewRelations(db) {
		if !t.IsMatView {
			continue
		}
		tablespace := catalog.VirtualNull
		if t.Tablespace != 0 {
			if name, ok := im.TablespaceNameByOID(t.Tablespace); ok {
				tablespace = name
			}
		}
		rows = append(rows, []string{
			viewSchemaName(t), t.Name, im.RoleNameForOID(t.OwnerOID()), tablespace,
			boolTextSeq(len(im.IndexesOnTable(t, db)) > 0), boolTextSeq(t.IsPopulated),
			viewDefinitionCell(ctx, im, t),
		})
	}
	return rows
}

// informationSchemaViewsRows is information_schema.views: table_catalog,
// table_schema, table_name, view_definition, check_option, is_updatable,
// is_insertable_into, is_trigger_updatable, is_trigger_deletable,
// is_trigger_insertable_into.
func informationSchemaViewsRows(ctx *Context) [][]string {
	im, db, ok := viewCatalogContext(ctx)
	if !ok {
		return nil
	}
	dbName := currentDatabaseName(ctx)
	me := currentRoleOID(im, ctx)
	// pg_has_role(c.relowner, 'USAGE'): a superuser, the owner, or a member
	// that inherits its rights.
	usage := func(owner uint32) bool {
		return im.IsSuperuser(me) || im.RoleIsMemberOf(me, owner)
	}
	var rows [][]string
	for _, sv := range catalog.SeedSystemViews() {
		def := catalog.VirtualNull
		if usage(catalog.BootstrapSuperuserOID) {
			def = systemViewDefCell(sv)
		}
		rows = append(rows, []string{dbName, sv.Schema, sv.Name, def, "NONE", "NO", "NO", "NO", "NO", "NO"})
	}
	tempOwner := sessionTempOwner(ctx)
	for _, t := range im.ViewRelations(db) {
		if catalog.TableRelkind(t) != "v" || t.TempOwner != "" && t.TempOwner != tempOwner {
			continue // pg_is_other_temp_schema
		}
		def := catalog.VirtualNull
		if usage(t.OwnerOID()) {
			def = viewDefinitionCell(ctx, im, t)
		}
		check := "NONE"
		switch t.CheckOption {
		case "cascaded":
			check = "CASCADED"
		case "local":
			check = "LOCAL"
		}
		events := optimizer.RelationIsUpdatable(t, ctx.Catalog, nil)
		upd := events&(optimizer.RelUpdatableUpdate|optimizer.RelUpdatableDelete) == optimizer.RelUpdatableUpdate|optimizer.RelUpdatableDelete
		rows = append(rows, []string{
			dbName, viewSchemaName(t), t.Name, def, check,
			yesOrNo(upd), yesOrNo(events&optimizer.RelUpdatableInsert != 0),
			yesOrNo(optimizer.HasRowTrigger(t, catalog.TriggerInsteadOf, "update")),
			yesOrNo(optimizer.HasRowTrigger(t, catalog.TriggerInsteadOf, "delete")),
			yesOrNo(optimizer.HasRowTrigger(t, catalog.TriggerInsteadOf, "insert")),
		})
	}
	return rows
}

func yesOrNo(b bool) string {
	if b {
		return "YES"
	}
	return "NO"
}
