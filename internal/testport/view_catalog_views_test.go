package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ViewCatalogViews: pg_views, pg_matviews and information_schema.views
// list the connecting database's views (system_views.sql,
// information_schema.sql) with pg_get_viewdef as the definition, and
// information_schema.views reports the check option and
// pg_relation_is_updatable(oid, false)'s answer: a simple view is updatable,
// one without updatable columns supports only DELETE (NO), unconditional DO
// INSTEAD rules add their events, a join is not, and INSTEAD OF triggers show
// in the is_trigger_* columns. The system views of initdb are listed too.
// M0150-0075 found all three relations missing.
func TestPort_ViewCatalogViews(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "viewcatviews")
	n.Start()

	for _, q := range []string{
		"CREATE TABLE t (a int, b text)",
		"CREATE VIEW v AS SELECT a FROM t WHERE a > 1",
		"CREATE VIEW vc AS SELECT a FROM t WHERE a > 0 WITH LOCAL CHECK OPTION",
		"CREATE VIEW vexpr AS SELECT a + 1 AS x FROM t",
		"CREATE VIEW vrule AS SELECT a + 1 AS x FROM t",
		"CREATE RULE r1 AS ON INSERT TO vrule DO INSTEAD NOTHING",
		"CREATE RULE r2 AS ON UPDATE TO vrule DO INSTEAD NOTHING",
		"CREATE VIEW vj AS SELECT t.a FROM t JOIN t t2 USING (a)",
		"CREATE FUNCTION trg() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$",
		"CREATE TRIGGER ti INSTEAD OF UPDATE ON vj FOR EACH ROW EXECUTE FUNCTION trg()",
		"CREATE VIEW vv AS SELECT a FROM v",
		"CREATE MATERIALIZED VIEW mv AS SELECT b FROM t",
		"CREATE INDEX ON mv (b)",
		"CREATE MATERIALIZED VIEW mv2 AS SELECT a FROM t WITH NO DATA",
	} {
		n.SafePSQL("postgres", q)
	}
	for _, c := range []struct{ q, want string }{
		{"SELECT viewname, viewowner, definition FROM pg_views WHERE schemaname = 'public' AND viewname IN ('v', 'vj') ORDER BY 1",
			"v|postgres| SELECT a\n   FROM t\n  WHERE (a > 1);\n" +
				"vj|postgres| SELECT t.a\n   FROM (t\n     JOIN t t2 USING (a));"},
		{"SELECT string_agg(viewname, ',' ORDER BY viewname) FROM pg_views WHERE schemaname = 'public'",
			"v,vc,vexpr,vj,vrule,vv"},
		{"SELECT matviewname, matviewowner, tablespace IS NULL, hasindexes, ispopulated, definition FROM pg_matviews ORDER BY 1",
			"mv|postgres|t|t|t| SELECT b\n   FROM t;\n" +
				"mv2|postgres|t|f|f| SELECT a\n   FROM t;"},
		{"SELECT table_catalog, table_name, check_option, is_updatable, is_insertable_into, " +
			"is_trigger_updatable, is_trigger_deletable, is_trigger_insertable_into " +
			"FROM information_schema.views WHERE table_schema = 'public' ORDER BY table_name",
			"postgres|v|NONE|YES|YES|NO|NO|NO\n" +
				"postgres|vc|LOCAL|YES|YES|NO|NO|NO\n" +
				"postgres|vexpr|NONE|NO|NO|NO|NO|NO\n" +
				"postgres|vj|NONE|NO|NO|YES|NO|NO\n" +
				"postgres|vrule|NONE|YES|YES|NO|NO|NO\n" +
				"postgres|vv|NONE|YES|YES|NO|NO|NO"},
		{"SELECT view_definition FROM information_schema.views WHERE table_name = 'vv'", " SELECT a\n   FROM v;"},
		{"SELECT count(*) FROM pg_views WHERE schemaname = 'pg_catalog' AND viewname IN ('pg_tables', 'pg_views', 'pg_matviews', 'pg_roles')",
			"4"},
		{"SELECT count(*) FROM information_schema.views WHERE table_schema = 'information_schema' AND table_name IN ('views', 'tables', 'columns')",
			"3"},
	} {
		if got := n.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.q, got, c.want)
		}
	}

	// Per database: another database sees only its own views.
	n.SafePSQL("postgres", "CREATE DATABASE d2")
	n.SafePSQL("d2", "CREATE VIEW w AS SELECT 1 AS x")
	if got := n.SafePSQL("d2", "SELECT string_agg(viewname, ',') FROM pg_views WHERE schemaname = 'public'"); got != "w" {
		t.Errorf("pg_views in d2: got %q, want %q", got, "w")
	}
	if got := n.SafePSQL("d2", "SELECT table_catalog || '.' || table_name FROM information_schema.views WHERE table_schema = 'public'"); got != "d2.w" {
		t.Errorf("information_schema.views in d2: got %q, want %q", got, "d2.w")
	}
}
