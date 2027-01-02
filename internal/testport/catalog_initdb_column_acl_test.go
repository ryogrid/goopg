package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CatalogInitdbColumnACL: initdb's column grants on catalogs
// (system_views.sql: REVOKE ALL ON pg_subscription FROM public; GRANT SELECT
// (every column but subconninfo) ON pg_subscription TO public) are privileges,
// not only attacl text. A non-superuser may count pg_subscription's rows
// (any one column suffices) but not read subconninfo, and
// `pg_dump --role <non-superuser>` works — 002_pg_dump died there. A column
// grant on a catalog survives a restart. M0110-0001za; output is PG 18.3's.
func TestPort_CatalogInitdbColumnACL(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "catalogcolumnacl")
	n.Start()
	n.SafePSQL("postgres", "create role r1 login; create role r2; grant select (proname) on pg_proc to r2")

	const who = "set role r1; "
	if got := n.SafePSQL("postgres", who+"select has_column_privilege('pg_subscription','subname','select'), has_column_privilege('pg_subscription','subconninfo','select'), has_any_column_privilege('pg_subscription','select'), has_table_privilege('pg_subscription','select')"); got != "t|f|t|f" {
		t.Errorf("privileges: %q", got)
	}
	if got := n.SafePSQL("postgres", who+"select count(*) from pg_subscription"); got != "0" {
		t.Errorf("count(*): %q", got)
	}
	for _, sql := range []string{"select subconninfo from pg_subscription", "select * from pg_subscription"} {
		if out, err := n.PSQL("postgres", who+sql); err == nil || !strings.Contains(err.Error(), "permission denied for table pg_subscription") {
			t.Errorf("%s: %q, %v", sql, out, err)
		}
	}
	out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x", "--role", "r1",
		"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
	if err != nil {
		t.Errorf("pg_dump --role r1: %v\n%s", err, out)
	}

	n.Restart()
	if got := n.SafePSQL("postgres", "select has_column_privilege('r2','pg_proc','proname','select'), has_column_privilege('r1','pg_subscription','subname','select')"); got != "t|t" {
		t.Errorf("after a restart: %q", got)
	}
}
