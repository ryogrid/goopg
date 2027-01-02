package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CatalogRelationACL: a GRANT or REVOKE on a system catalog or view
// changes its relacl, starting from initdb's (pg_init_privs), and the
// privileges follow it: after `REVOKE SELECT ON pg_proc FROM public` a
// non-superuser can no longer read pg_proc. pg_dump emits the REVOKE (as
// 002_pg_dump expects) and the change survives a restart. acldefault names a
// non-bootstrap owner, so pg_dump's ALTER DEFAULT PRIVILEGES diff is right.
// M0110-0001s; output is PG 18.3's.
func TestPort_CatalogRelationACL(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "catalogrelacl")
	n.Start()
	n.SafePSQL("postgres", "create role r1 login; "+
		"revoke select on table pg_proc from public; revoke select on pg_stat_activity from public; grant insert on pg_type to r1; "+
		"alter default privileges for role r1 revoke select on tables from r1")

	const acls = "select string_agg(relname || ' ' || relacl::text, '; ' order by relname) from pg_class where relname in ('pg_class','pg_proc','pg_stat_activity','pg_type')"
	const want = "pg_class {postgres=arwdDxtm/postgres,=r/postgres}; pg_proc {postgres=arwdDxtm/postgres}; " +
		"pg_stat_activity {postgres=arwdDxtm/postgres}; pg_type {postgres=arwdDxtm/postgres,=r/postgres,r1=a/postgres}"
	const privs = "select has_table_privilege('r1','pg_proc','select'), has_table_privilege('r1','pg_stat_activity','select'), " +
		"has_table_privilege('r1','pg_type','select'), has_table_privilege('r1','pg_class','select')"
	check := func(when string) {
		if got := n.SafePSQL("postgres", acls); got != want {
			t.Errorf("%s: relacl %q", when, got)
		}
		if got := n.SafePSQL("postgres", privs); got != "f|f|t|t" {
			t.Errorf("%s: privileges %q", when, got)
		}
		if out, err := n.PSQL("postgres", "set role r1; select count(*) from pg_proc"); err == nil || !strings.Contains(err.Error(), "permission denied for table pg_proc") {
			t.Errorf("%s: pg_proc as r1: %q, %v", when, out, err)
		}
	}
	check("after the REVOKE")
	if got := n.SafePSQL("postgres", "select acldefault('r', 'r1'::regrole)"); got != "{r1=arwdDxtm/r1}" {
		t.Errorf("acldefault: %q", got)
	}

	out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x",
		"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
	if err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, out)
	}
	for _, line := range []string{
		"REVOKE SELECT ON TABLE pg_catalog.pg_proc FROM PUBLIC;",
		"GRANT INSERT ON TABLE pg_catalog.pg_type TO r1;",
		"ALTER DEFAULT PRIVILEGES FOR ROLE r1 REVOKE ALL ON TABLES FROM r1;\n" +
			"ALTER DEFAULT PRIVILEGES FOR ROLE r1 GRANT INSERT,REFERENCES,DELETE,TRIGGER,TRUNCATE,MAINTAIN,UPDATE ON TABLES TO r1;",
	} {
		if !strings.Contains(string(out), line) {
			t.Errorf("pg_dump lacks %q", line)
		}
	}

	n.Restart()
	check("after a restart")
}
