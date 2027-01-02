package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CatalogColumnGrant: a column GRANT / REVOKE on an initdb catalog
// changes only the attacl of that column's pg_attribute row, by PG's attnum.
// goopg's virtual pg_proc orders its columns otherwise, and the grant
// rebuilt the row at the virtual position (attnum 8 became a second proacl),
// so `pg_dump -n pg_catalog` failed after 002_pg_dump's setup. M0110-0001p;
// output is PG 18.3's.
func TestPort_CatalogColumnGrant(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "catalogcolumngrant")
	n.Start()

	n.SafePSQL("postgres", "GRANT SELECT (tableoid, oid, proname, provariadic, proacl) ON TABLE pg_proc TO public")
	const acls = "select attnum, attname, attacl from pg_attribute where attrelid = 'pg_proc'::regclass and attacl is not null order by attnum"
	want := "-6|tableoid|{=r/postgres}\n1|oid|{=r/postgres}\n2|proname|{=r/postgres}\n8|provariadic|{=r/postgres}\n30|proacl|{=r/postgres}"
	if got := n.SafePSQL("postgres", acls); got != want {
		t.Errorf("after GRANT:\ngot  %q\nwant %q", got, want)
	}
	n.SafePSQL("postgres", "REVOKE SELECT (provariadic) ON TABLE pg_proc FROM public")
	n.Restart()
	want = "-6|tableoid|{=r/postgres}\n1|oid|{=r/postgres}\n2|proname|{=r/postgres}\n30|proacl|{=r/postgres}"
	if got := n.SafePSQL("postgres", acls); got != want {
		t.Errorf("after REVOKE and a restart:\ngot  %q\nwant %q", got, want)
	}
	if got := n.SafePSQL("postgres", "select count(*), count(distinct attname), min(attname) filter (where attnum = 8) from pg_attribute where attrelid = 'pg_proc'::regclass and attnum > 0"); got != "30|30|provariadic" {
		t.Errorf("pg_proc attributes: %q", got)
	}
	out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x", "--schema", "pg_catalog",
		"-f", filepath.Join(t.TempDir(), "d.sql"), "-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
	if err != nil || strings.Contains(string(out), "error") {
		t.Errorf("pg_dump --schema pg_catalog: %v\n%s", err, out)
	}
}
