package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ObjectACLsAreDurable: GRANT and REVOKE reach the ACL columns of the
// catalogs, so a restarted server, a goopg standby and a PG 18.3 standby all
// enforce them, also in a database made by CREATE DATABASE. The standbys also
// see a later REVOKE. The expected texts are PG 18.3's. M0146-0161.
func TestPort_ObjectACLsAreDurable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const acls = `SELECT string_agg(o || ' ' || coalesce(a, 'NULL'), E'\n' ORDER BY o) FROM (
  SELECT 'rel ' || relname AS o, relacl::text AS a FROM pg_class WHERE relname ~ '^acl_'
  UNION ALL SELECT 'nsp ' || nspname, nspacl::text FROM pg_namespace WHERE nspname = 'acl_ns'
  UNION ALL SELECT 'fn ' || proname, proacl::text FROM pg_proc WHERE proname ~ '^acl_f') x`
	const want = `fn acl_f {postgres=X/postgres}
fn acl_fg {=X/postgres,postgres=X/postgres,acl_r=X/postgres}
nsp acl_ns {postgres=UC/postgres,acl_r=U/postgres}
rel acl_emptied {}
rel acl_own {acl_d=rdDxtm/acl_d,acl_r=r/acl_d}
rel acl_s {postgres=rwU/postgres,acl_r=U/postgres}
rel acl_t {postgres=arwdDxtm/postgres,acl_r=ar/postgres,acl_g=w*/postgres,=r/postgres}
rel acl_v {postgres=arwdDxtm/postgres,acl_r=r/postgres}`
	check := func(n *tapnode.Node, what string) {
		t.Helper()
		for _, db := range []string{"postgres", "acl_db"} {
			want := want
			if what == "goopg standby" {
				// It does not see a view created after it started (M0150-0006).
				want = want[:strings.Index(want, "\nrel acl_v")]
			}
			if got := n.SafePSQL(db, acls); got != want {
				t.Errorf("%s, database %s:\n%s\nwant:\n%s", what, db, got, want)
			}
			if _, err := n.PSQL(db, "SET ROLE acl_r; SELECT count(*) FROM acl_own"); err != nil {
				t.Errorf("%s, database %s: granted SELECT refused: %v", what, db, err)
			}
			if _, err := n.PSQL(db, "SET ROLE acl_r; SELECT count(*) FROM acl_emptied"); err == nil {
				t.Errorf("%s, database %s: SELECT allowed without a grant", what, db)
			}
		}
	}

	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	for _, q := range []string{"CREATE ROLE acl_r", "CREATE ROLE acl_g", "CREATE ROLE acl_d", "CREATE DATABASE acl_db"} {
		primary.SafePSQL("postgres", q)
	}
	bkp := primary.Backup("bkp")
	goopg := tapnode.InitFromBackupGoopg(t, repo, "goopg_standby", primary, bkp, true)
	goopg.Start()
	pg := tapnode.InitFromBackupPG(t, repo, "pg_standby", primary, bkp, true)
	pg.Start()

	catchup := func() {
		t.Helper()
		lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
		if !primary.PollQueryUntil("postgres", "SELECT count(*) = 2 FROM pg_stat_replication WHERE state = 'streaming' AND '"+lsn+"'::pg_lsn <= replay_lsn", "t") {
			t.Fatalf("the standbys did not replay %s", lsn)
		}
	}

	for _, db := range []string{"postgres", "acl_db"} {
		for _, q := range []string{
			"CREATE TABLE acl_t (a int)",
			"GRANT SELECT, INSERT ON acl_t TO acl_r",
			"GRANT UPDATE ON acl_t TO acl_g WITH GRANT OPTION",
			"GRANT SELECT ON acl_t TO PUBLIC",
			"CREATE TABLE acl_own (a int)",
			"ALTER TABLE acl_own OWNER TO acl_d",
			"REVOKE INSERT, UPDATE ON acl_own FROM acl_d",
			"CREATE TABLE acl_emptied (a int)",
			"REVOKE ALL ON acl_emptied FROM postgres",
			"CREATE SEQUENCE acl_s",
			"GRANT USAGE ON SEQUENCE acl_s TO acl_r",
			"CREATE VIEW acl_v AS SELECT 1 AS a",
			"GRANT SELECT ON acl_v TO acl_r",
			"CREATE SCHEMA acl_ns",
			"GRANT USAGE ON SCHEMA acl_ns TO acl_r",
			"CREATE FUNCTION acl_f() RETURNS int LANGUAGE sql AS 'SELECT 1'",
			"REVOKE EXECUTE ON FUNCTION acl_f() FROM PUBLIC",
			"CREATE FUNCTION acl_fg() RETURNS int LANGUAGE sql AS 'SELECT 1'",
			"GRANT EXECUTE ON FUNCTION acl_fg() TO acl_r",
		} {
			primary.SafePSQL(db, q)
		}
		// As the owner, so that it is the grantor.
		primary.SafePSQL(db, "SET ROLE acl_d; GRANT SELECT ON acl_own TO acl_r")
	}
	check(primary, "primary")
	catchup()
	check(goopg, "goopg standby")
	check(pg, "PG 18.3 standby")

	primary.Restart()
	check(primary, "restarted primary")

	primary.SafePSQL("postgres", "REVOKE SELECT ON acl_own FROM acl_r")
	catchup()
	for _, n := range []*tapnode.Node{primary, goopg, pg} {
		if _, err := n.PSQL("postgres", "SET ROLE acl_r; SELECT count(*) FROM acl_own"); err == nil {
			t.Errorf("%s: SELECT still allowed after the REVOKE", n.Name())
		}
	}
	if _, err := goopg.PSQL("postgres", "GRANT SELECT ON acl_own TO acl_r"); err == nil {
		t.Error("a standby accepted a GRANT")
	}
}
