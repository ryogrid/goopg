package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PgDumpPgCatalog: 002_pg_dump's "pg_dump: option -n pg_catalog"
// — pg_dump --schema pg_catalog locks every table of pg_catalog, dumps the
// system views' definitions and copies every catalog. pg_seclabel and
// pg_statistic_ext_data were not relations, the system views' definitions
// were NULL, COPY of a virtual catalog decoded its heap with the table's
// column order, and pg_constraint had no conffeqop / conexclop. M0110-0001k;
// expected texts are PG 18.3's.
func TestPort_PgDumpPgCatalog(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "pgdumppgcatalog")
	n.Start()

	n.SafePSQL("postgres", `create table xs(a int, b int);
insert into xs select i % 10, i % 10 from generate_series(1, 1000) i;
create statistics xs1 (ndistinct, dependencies) on a, b from xs;
analyze xs`)
	for _, tc := range []struct{ sql, want string }{
		{"begin; lock table pg_catalog.pg_statistic_ext_data, pg_catalog.pg_seclabel in access share mode; commit; select count(*) from pg_seclabel", "0"},
		{"select stxdinherit, stxdndistinct, stxddependencies, stxdmcv is null, stxdexpr is null from pg_statistic_ext_data",
			`f|{"1, 2": 10}|{"1 => 2": 1.000000, "2 => 1": 1.000000}|t|t`},
		{"select pg_get_viewdef('pg_catalog.pg_group'::regclass, true)",
			" SELECT rolname AS groname,\n    oid AS grosysid,\n    ARRAY( SELECT pg_auth_members.member\n           FROM pg_auth_members\n          WHERE pg_auth_members.roleid = pg_authid.oid) AS grolist\n   FROM pg_authid\n  WHERE NOT rolcanlogin;"},
		{"select count(*) from pg_views where schemaname in ('pg_catalog', 'information_schema') and definition is null", "0"},
		{"copy (select 1) to stdout; copy pg_catalog.pg_constraint (conname, conffeqop, conexclop) to stdout", "1"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
	out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x", "--schema", "pg_catalog",
		"-f", filepath.Join(t.TempDir(), "pgdump_pgcatalog.dmp"),
		"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
	if err != nil {
		t.Fatalf("pg_dump --schema pg_catalog: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "error") {
		t.Errorf("pg_dump --schema pg_catalog: %s", out)
	}
}
