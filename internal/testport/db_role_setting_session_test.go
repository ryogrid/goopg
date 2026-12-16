package testport

import (
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_DbRoleSettingsAppliedAtSessionStart: ALTER DATABASE / ALTER ROLE
// ... SET values reach every new session, as PG's process_settings
// (utils/init/postinit.c) applies the four pg_db_role_setting rows — (db,
// role) over (0, role) over (db, 0) over (0, 0) — below the startup packet's
// options, and RESET returns to them. They are kept for created databases,
// survive a restart and go away with DROP DATABASE. goopg stored the rows but
// never applied them; it also keyed every database's settings as postgres's,
// dropped settings for other databases, lost ALTER ROLE ALL SET on restart and
// let ALTER ROLE ALL IN DATABASE overwrite ALTER DATABASE's row. The PG 18.3
// arm is the oracle. M0122-0008a.
func TestPort_DbRoleSettingsAppliedAtSessionStart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	setup := `create role al login;
create database d2;
create database d3;
alter database postgres set work_mem = '9MB';
alter database postgres set datestyle = 'SQL, DMY';
alter role al set work_mem = '7MB';
alter role al set enable_seqscan = off;
alter role al in database postgres set search_path = public, pg_catalog;
alter role all set statement_timeout = '123s';
alter role all in database postgres set lock_timeout = '9s';
alter database d2 set work_mem = '5MB';
alter role all in database d2 set lock_timeout = '45s';
alter database d3 set work_mem = '6MB';
alter role al in database d3 set work_mem = '8MB'`
	probe := `show work_mem; show search_path; show datestyle; show statement_timeout; show lock_timeout; show enable_seqscan; set work_mem = '1MB'; reset work_mem; show work_mem`
	type sess struct{ user, db, options string }
	sessions := []sess{
		{"postgres", "postgres", ""}, {"postgres", "d2", ""}, {"postgres", "d3", ""},
		{"al", "postgres", ""}, {"al", "d2", ""}, {"al", "d3", ""},
		{"al", "postgres", "-c work_mem=3MB"},
	}
	listing := `select coalesce(d.datname, '-'), coalesce(r.rolname, '-'), setconfig from pg_db_role_setting s left join pg_database d on d.oid = s.setdatabase left join pg_roles r on r.oid = s.setrole order by 1, 2, 3`
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			var got []string
			observe := func(label string) {
				for _, s := range sessions {
					cs := fmt.Sprintf("host=%s port=%s user=%s dbname=%s", n.Host(), n.Port(), s.user, s.db)
					if s.options != "" {
						cs += fmt.Sprintf(" options='%s'", s.options)
					}
					out, stderr, exit := n.PSQLConnstr(cs, probe, true)
					if exit != 0 {
						t.Fatalf("%s %s@%s: %s", label, s.user, s.db, stderr)
					}
					got = append(got, label+" "+s.user+"@"+s.db+" "+s.options+": "+out)
				}
				got = append(got, label+" rows: "+n.SafePSQL("postgres", listing))
			}
			observe("before restart")
			n.Restart()
			observe("after restart")
			n.SafePSQL("postgres", "drop database d3")
			n.Restart()
			got = append(got, "after drop: "+n.SafePSQL("postgres", listing))
			for _, q := range []string{
				`alter database nosuch set work_mem = '1MB'`,
				`alter role al in database nosuch set work_mem = '1MB'`,
			} {
				_, stderr, exit := n.PSQLExit("postgres", q)
				got = append(got, fmt.Sprintf("%s: exit=%d %s", q, exit, stderr))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	if len(pg) != len(g) {
		t.Fatalf("result count: goopg %d, PG %d", len(g), len(pg))
	}
	for i := range pg {
		if g[i] != pg[i] {
			t.Errorf("goopg:\n%s\nPG 18.3:\n%s", g[i], pg[i])
		}
	}
}
