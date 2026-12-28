package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const triggerFunction = `CREATE FUNCTION tf() RETURNS trigger LANGUAGE plpgsql AS 'begin if tg_op = ''DELETE'' then insert into log values (tg_name); return old; end if; insert into log values (tg_name || coalesce(tg_argv[0], '''')); return new; end'; CREATE TABLE log (t text);`

// TestPort_TriggersSurviveRestart: triggers were gone after a restart, so what
// they enforce or record was not any more.
func TestPort_TriggersSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	n := tapnode.NewGoopg(t, repoRoot(t), "trigrestart")
	n.Start()
	n.SafePSQL("postgres", "CREATE DATABASE db1")
	// Each condition is one that is stored in another way: as a node tree, by
	// deparsing it, as written.
	n.SafePSQL("db1", triggerFunction+`
CREATE TABLE t (z int, a int, b int, c text);
CREATE TRIGGER t1 BEFORE UPDATE OF b ON t FOR EACH ROW WHEN (new.b > 1 AND old.a = 1) EXECUTE FUNCTION tf('-x');
CREATE TRIGGER t2 AFTER UPDATE ON t FOR EACH ROW WHEN (old.* IS DISTINCT FROM new.*) EXECUTE FUNCTION tf();
CREATE TRIGGER t3 AFTER UPDATE ON t FOR EACH ROW WHEN (new.c LIKE ANY (ARRAY['q%', 'r%'])) EXECUTE FUNCTION tf();
CREATE TRIGGER t4 AFTER DELETE ON t FOR EACH ROW EXECUTE FUNCTION tf(); ALTER TABLE t DISABLE TRIGGER t4;
CREATE CONSTRAINT TRIGGER t5 AFTER INSERT ON t DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION tf();
BEGIN; CREATE TRIGGER no BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION tf(); DROP TRIGGER t1 ON t; ALTER TABLE t ENABLE TRIGGER t4; ROLLBACK;
ALTER TABLE t RENAME b TO bb; ALTER TABLE t DROP COLUMN z; ALTER FUNCTION tf() RENAME TO tg`)
	n.SafePSQL("postgres", "CREATE DATABASE copy TEMPLATE db1")
	const fire = `TRUNCATE log; TRUNCATE t; INSERT INTO t VALUES (1, 1, 'x'); UPDATE t SET bb = 2; UPDATE t SET bb = bb; UPDATE t SET c = 'q'; DELETE FROM t; SELECT string_agg(t, ' ') FROM log`
	const want = "t5 t1-x t2 t1-x t2 t3"
	for _, how := range []string{"", "restart", "crash"} {
		switch how {
		case "restart":
			n.Restart()
		case "crash":
			n.Crash()
			n.Start()
		}
		for _, db := range []string{"db1", "copy"} {
			if got := n.SafePSQL(db, fire); got != want {
				t.Errorf("%s %s: fired %q, want %q", db, how, got, want)
			}
		}
	}

	for _, c := range []struct{ sql, want string }{
		{"DROP FUNCTION tg()", "cannot drop function tg() because other objects depend on it"},
		{"ALTER TABLE t DROP COLUMN bb", "trigger t1 on table t depends on column bb of table t"},
		{"ALTER TABLE t ALTER a TYPE bigint", "cannot alter type of a column used in a trigger definition"},
		{"CREATE TRIGGER t1 BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION tg()", `trigger "t1" for relation "t" already exists`},
		{"CREATE TRIGGER t9 BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION nofn()", "function nofn() does not exist"},
	} {
		if _, err := n.PSQL("db1", c.sql); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.sql, err, c.want)
		}
	}
	n.SafePSQL("db1", "ALTER TABLE t DROP COLUMN bb CASCADE; DROP TRIGGER t3 ON t")
	n.SafePSQL("copy", "DROP FUNCTION tg() CASCADE")
	n.SafePSQL("copy", `CREATE SCHEMA s; CREATE FUNCTION s.sf() RETURNS trigger LANGUAGE plpgsql AS 'begin return new; end'; CREATE TYPE en AS ENUM ('a'); CREATE TABLE u (e en);
CREATE TRIGGER x BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION s.sf(); CREATE TRIGGER y AFTER UPDATE OF e ON u FOR EACH ROW EXECUTE FUNCTION s.sf();
DROP TYPE en CASCADE; DROP SCHEMA s CASCADE`)
	n.Restart()
	const list = "SELECT string_agg(tgname, ' ' ORDER BY tgname) FROM pg_trigger"
	if got := n.SafePSQL("db1", list); got != "t2 t4 t5" {
		t.Errorf("triggers after the drops: %q", got)
	}
	if got := n.SafePSQL("copy", list); got != "" {
		t.Errorf("triggers after DROP ... CASCADE: %q", got)
	}
	if got := n.SafePSQL("copy", "SELECT proname FROM pg_proc WHERE proname = 'sf'"); got != "" {
		t.Errorf("a function is back that DROP SCHEMA CASCADE dropped")
	}
}

// TestPort_TriggersOnPGDataDir: the triggers of a cluster that PostgreSQL made
// fire, the rows of its foreign keys and deferrable constraints are kept but not
// fired, and PostgreSQL finds both as they should be.
func TestPort_TriggersOnPGDataDir(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg := tapnode.NewPG(t, repo, "pg", "--encoding=UTF8", "--locale=C")
	pg.Start()
	pg.SafePSQL("postgres", triggerFunction+`
CREATE TABLE p (id int PRIMARY KEY); INSERT INTO p VALUES (1), (2);
CREATE TABLE q (z int, id int, u int UNIQUE DEFERRABLE INITIALLY DEFERRED); INSERT INTO q VALUES (0, 1, 1), (0, 2, 2);
CREATE TABLE c1 (id int, pid int REFERENCES p ON DELETE CASCADE); CREATE TABLE c2 (pid int CONSTRAINT c2fk REFERENCES p); CREATE TABLE c3 (pid int REFERENCES p);
CREATE TRIGGER t1 BEFORE UPDATE OF u ON q FOR EACH ROW WHEN (new.u > 1 AND old.id = 1) EXECUTE FUNCTION tf('-x');
CREATE TRIGGER t2 AFTER INSERT ON c1 FOR EACH STATEMENT EXECUTE FUNCTION tf(); ALTER TABLE q DISABLE TRIGGER t1; ALTER TABLE q ENABLE ALWAYS TRIGGER t1;`)
	// A table that goopg refuses must not keep the server from starting.
	pg.SafePSQL("postgres", "CREATE DATABASE other")
	pg.SafePSQL("other", triggerFunction+`CREATE TABLE d (a int, b int); CREATE TRIGGER td BEFORE UPDATE OF b ON d FOR EACH ROW WHEN (new.b > 0) EXECUTE FUNCTION tf(); ALTER TABLE d DROP COLUMN a`)
	const list = `SELECT oid, tgrelid, tgparentid, tgname, tgfoid, tgtype, tgenabled, tgisinternal, tgconstrrelid, tgconstrindid, tgconstraint, tgdeferrable, tginitdeferred, tgnargs, tgattr, tgargs, pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal ORDER BY oid;
SELECT oid, tgrelid, tgparentid, tgname, tgfoid, tgtype, tgenabled, tgisinternal, tgconstrrelid, tgconstrindid, tgconstraint, tgdeferrable, tginitdeferred, tgnargs, tgattr, tgargs FROM pg_trigger WHERE tgisinternal ORDER BY oid`
	before := pg.SafePSQL("postgres", list)
	pg.Stop("fast")

	g := tapnode.OpenGoopg(t, repo, "goopg", pg.DataDir())
	g.Start()
	if got := g.SafePSQL("postgres", list); strings.ReplaceAll(got, "public.tf(", "tf(") != before {
		t.Errorf("pg_trigger:\n%s\nPostgreSQL had\n%s", got, before)
	}
	g.SafePSQL("postgres", `INSERT INTO c1 VALUES (1, 1); UPDATE q SET u = 5 WHERE id = 1; ALTER TABLE q ADD COLUMN more int DEFAULT 1; ALTER TABLE q DROP COLUMN z; ALTER TABLE q RENAME u TO uu;
CREATE TRIGGER t3 AFTER INSERT ON c2 FOR EACH ROW WHEN (new.pid IN (1, 2)) EXECUTE FUNCTION tf(); ALTER TABLE c2 DROP CONSTRAINT c2fk; DROP TABLE c3; INSERT INTO c2 VALUES (1), (77)`)
	g.Restart()
	const kept = `SELECT t FROM log; SELECT tgrelid::regclass, proname, tgenabled, tgattr FROM pg_trigger JOIN pg_proc ON pg_proc.oid = tgfoid ORDER BY tgrelid, tgfoid, tgname`
	want := `t2
t1-x
t3
p|RI_FKey_cascade_del|O|
p|RI_FKey_noaction_upd|O|
q|unique_key_recheck|O|
q|tf|A|2
c1|RI_FKey_check_ins|O|
c1|RI_FKey_check_upd|O|
c1|tf|O|
c2|tf|O|`
	if got := g.SafePSQL("postgres", kept); got != want {
		t.Errorf("in goopg:\n%s\nwant\n%s", got, want)
	}
	if _, err := g.PSQL("postgres", "INSERT INTO c1 VALUES (1, 99)"); err == nil || !strings.Contains(err.Error(), "violates foreign key constraint") {
		t.Errorf("foreign key in goopg: %v", err)
	}
	g.Stop(tapnode.StopImmediate)

	back := tapnode.ColdStartPG(t, g, "back")
	if got := back.SafePSQL("postgres", kept); got != want {
		t.Errorf("back in PostgreSQL:\n%s\nwant\n%s", got, want)
	}
	if got := back.SafePSQL("postgres", `TRUNCATE log; DELETE FROM p WHERE id = 1; SELECT count(*) FROM c1; UPDATE q SET uu = uu + 10; SELECT count(*) FROM log`); got != "0\n1" {
		t.Errorf("ON DELETE CASCADE and t1: %q", got)
	}
	if _, err := back.PSQL("postgres", "INSERT INTO c1 VALUES (1, 99)"); err == nil || !strings.Contains(err.Error(), "violates foreign key constraint") {
		t.Errorf("foreign key back in PostgreSQL: %v", err)
	}
	// goopg stores a condition that it has no node tree for as text; there it
	// is an error to fire such a trigger, and it says why.
	if _, err := back.PSQL("postgres", "INSERT INTO c2 VALUES (1)"); err == nil || !strings.Contains(err.Error(), "condition stored by goopg: ") {
		t.Errorf("a condition that goopg stored as text: %v", err)
	}
}

// TestPort_TriggersOnStandby: a running standby follows the triggers of its
// primary, so that they fire as soon as it is promoted.
func TestPort_TriggersOnStandby(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	standby := tapnode.InitFromBackupGoopg(t, repo, "standby", primary, primary.Backup("bkp"), true)
	standby.Start()
	catchup := func() {
		t.Helper()
		lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
		if !primary.PollQueryUntil("postgres", "SELECT count(*) = 1 FROM pg_stat_replication WHERE state = 'streaming' AND '"+lsn+"'::pg_lsn <= replay_lsn", "t") {
			t.Fatalf("the standby did not replay %s", lsn)
		}
	}
	primary.SafePSQL("postgres", triggerFunction+`CREATE TABLE t (a int);
CREATE TRIGGER t1 BEFORE INSERT ON t FOR EACH ROW WHEN (new.a > 1) EXECUTE FUNCTION tf(); CREATE TRIGGER t2 BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION tf(); CREATE TRIGGER t3 BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION tf()`)
	catchup()
	const list = "SELECT string_agg(tgname || tgenabled::text, ' ' ORDER BY tgname) FROM pg_trigger"
	if got := standby.SafePSQL("postgres", list); got != "t1O t2O t3O" {
		t.Errorf("standby: %q", got)
	}
	primary.SafePSQL("postgres", "DROP TRIGGER t2 ON t; ALTER TABLE t DISABLE TRIGGER t3")
	catchup()
	if got := standby.SafePSQL("postgres", list); got != "t1O t3D" {
		t.Errorf("standby after DROP and DISABLE: %q", got)
	}
	primary.Stop("fast")
	standby.Promote()
	if got := standby.SafePSQL("postgres", "INSERT INTO t VALUES (1), (2); SELECT string_agg(t, ' ') FROM log"); got != "t1" {
		t.Errorf("fired after the promotion: %q", got)
	}
}
