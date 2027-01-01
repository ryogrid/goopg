package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CreateDatabaseTemplateBootstrapSchemas: createdb copies the
// template's pg_namespace, so a template's dropped, renamed or re-owned
// public reaches the new database the same way — in the catalog and in the
// new database's pg_namespace heap (checked across a restart). M0150-0108
// found the copy with the bootstrap public back. Expected values are PG
// 18.3's for the same script.
func TestPort_CreateDatabaseTemplateBootstrapSchemas(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "tmplbootns")
	n.Start()

	n.SafePSQL("postgres", "CREATE ROLE r5")
	for _, d := range []string{"d1", "d4", "d5", "d6", "d7"} {
		n.SafePSQL("postgres", "CREATE DATABASE "+d)
	}
	n.SafePSQL("d1", "DROP SCHEMA public; CREATE SCHEMA s1")
	n.SafePSQL("d4", "ALTER SCHEMA public RENAME TO p4")
	n.SafePSQL("d5", "ALTER SCHEMA public OWNER TO r5")
	n.SafePSQL("d6", "DROP SCHEMA public; CREATE SCHEMA public")
	n.SafePSQL("d7", "DROP SCHEMA public")
	for _, d := range []string{"d1", "d4", "d5", "d6", "d7"} {
		n.SafePSQL("postgres", "CREATE DATABASE "+d+"c TEMPLATE "+d)
	}
	want := map[string]string{
		"d1c":       "s1:user:postgres",
		"d4c":       "p4:2200:pg_database_owner",
		"d5c":       "public:2200:r5",
		"d6c":       "public:user:postgres",
		"d7c":       "",
		"template1": "public:2200:pg_database_owner",
	}
	const q = `SELECT coalesce(string_agg(nspname || ':' || CASE WHEN oid < 16384 THEN oid::text ELSE 'user' END || ':' || nspowner::regrole, ' ' ORDER BY nspname), '')
		FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'`
	check := func(when string) {
		for db, w := range want {
			if got := n.SafePSQL(db, q); got != w {
				t.Errorf("%s: %s schemas = %q, want %q", when, db, got, w)
			}
		}
	}
	check("before restart")
	n.Restart()
	check("after restart")
}
