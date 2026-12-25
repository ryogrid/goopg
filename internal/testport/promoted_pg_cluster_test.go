package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PromotedPGCluster: in a cluster taken over from PostgreSQL, the
// indexes of the catalogs have names as cstrings, and a sequence that was
// altered is not in the file named by its OID.
func TestPort_PromotedPGCluster(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping standby test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	primary := tapnode.NewPG(t, repo, "primary")
	primary.Start()
	primary.SafePSQL("postgres", `
		CREATE FUNCTION et() RETURNS event_trigger LANGUAGE plpgsql AS 'BEGIN END';
		CREATE EVENT TRIGGER old_et ON ddl_command_start EXECUTE FUNCTION et();
		CREATE PUBLICATION old_pub;
		CREATE FOREIGN DATA WRAPPER old_fdw;
		CREATE SERVER old_srv FOREIGN DATA WRAPPER old_fdw;
		CREATE TABLE ser (id serial, id2 bigserial, v text);
		INSERT INTO ser (v) VALUES ('a');
		CREATE SCHEMA "S"; CREATE SEQUENCE "S"."Q" START 50;
		CREATE TABLE ser2 (n int DEFAULT nextval('"S"."Q"') + 1, r regclass DEFAULT 'ser', v text);
		INSERT INTO ser2 (v) VALUES ('a');
		CREATE SEQUENCE sq;
		SELECT nextval('sq'), nextval('sq');
		ALTER SEQUENCE sq INCREMENT 5`)
	node := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, primary.Backup("b"), true)
	node.Start()
	node.Promote()
	for _, sql := range []string{
		"CREATE EXTENSION amcheck",
		"CREATE EVENT TRIGGER new_et ON ddl_command_start EXECUTE FUNCTION et()",
		"CREATE PUBLICATION new_pub",
		"CREATE FOREIGN DATA WRAPPER new_fdw",
		"CREATE SERVER new_srv FOREIGN DATA WRAPPER new_fdw",
		"CREATE TABLESPACE new_ts LOCATION '" + t.TempDir() + "'",
		"CREATE LANGUAGE new_lang HANDLER plpgsql_call_handler",
		"CREATE ROLE new_role",
		"GRANT SET ON PARAMETER work_mem TO new_role",
	} {
		if out, err := node.PSQL("postgres", sql); err != nil {
			t.Errorf("%s: %v\n%s", sql, err, out)
		}
	}
	const want = "amcheck\nplpgsql|new_et\nold_et|new_pub\nold_pub|new_fdw\nold_fdw|new_srv\nold_srv|new_ts\npg_default\npg_global|c\ninternal\nnew_lang\nplpgsql\nsql"
	const names = `SELECT (SELECT string_agg(extname, E'\n' ORDER BY extname) FROM pg_extension),
		(SELECT string_agg(evtname, E'\n' ORDER BY evtname) FROM pg_event_trigger),
		(SELECT string_agg(pubname, E'\n' ORDER BY pubname) FROM pg_publication),
		(SELECT string_agg(fdwname, E'\n' ORDER BY fdwname) FROM pg_foreign_data_wrapper),
		(SELECT string_agg(srvname, E'\n' ORDER BY srvname) FROM pg_foreign_server),
		(SELECT string_agg(spcname, E'\n' ORDER BY spcname) FROM pg_tablespace),
		(SELECT string_agg(lanname, E'\n' ORDER BY lanname) FROM pg_language)`
	nextval := func(want string) {
		t.Helper()
		if got := node.SafePSQL("postgres", "SELECT nextval('sq')"); got != want {
			t.Errorf("nextval: %s, want %s", got, want)
		}
	}
	nextval("7")
	node.Restart()
	nextval("12")
	const insert = "INSERT INTO ser (v) VALUES ('b') RETURNING id > 1, id2 > 1; INSERT INTO ser2 (v) VALUES ('b') RETURNING n > 51, r"
	if got, want := node.SafePSQL("postgres", insert), "t|t\nt|ser"; got != want {
		t.Errorf("defaults: %q, want %q", got, want)
	}
	const rename = `ALTER SEQUENCE ser_id_seq RENAME TO "R"; ` + insert + `;
		SELECT string_agg(pg_get_expr(adbin, adrelid), ' ' ORDER BY oid) FROM pg_attrdef`
	const renamed = "t|t\nt|ser\n" +
		`nextval('"R"'::regclass) nextval('ser_id2_seq'::regclass) int4((nextval('"S"."Q"'::regclass) + 1)) 'ser'::regclass`
	if got := node.SafePSQL("postgres", rename); got != renamed {
		t.Errorf("renamed: %q, want %q", got, renamed)
	}
	if got := node.SafePSQL("postgres", names); got != want {
		t.Errorf("restarted: %q, want %q", got, want)
	}
}
