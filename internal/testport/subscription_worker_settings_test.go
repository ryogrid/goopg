package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// A logical replication worker logs in as the subscription's owner
// (InitializeLogRepWorker): it has the settings of the role and of the database,
// an empty search_path and session_replication_role = replica. The expected rows
// are PostgreSQL 18.3's.
func TestSubscriptionWorkerSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pub, sub := tapnode.NewGoopg(t, repo, "publisher"), tapnode.NewGoopg(t, repo, "subscriber")
	for _, n := range []*tapnode.Node{pub, sub} {
		n.AppendConf("wal_level = logical")
		n.AppendConf("logical_decoding_work_mem = 64kB")
		n.Start()
		n.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY); CREATE TABLE big (b text)")
	}
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (1); CREATE PUBLICATION pub FOR ALL TABLES")
	sub.SafePSQL("postgres", `CREATE ROLE own SUPERUSER LOGIN;
CREATE TABLE log (m text);
ALTER ROLE own SET x.who = 'role'; ALTER DATABASE postgres SET x.who = 'db'; ALTER DATABASE postgres SET x.db = 'db';
ALTER ROLE own SET datestyle = 'German'; ALTER ROLE own SET lock_timeout = '7s'; ALTER ROLE own SET search_path = 'public';
CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  INSERT INTO public.log VALUES (format('%s who=%s db=%s ds=%s sp=[%s] srr=%s lt=%s', new.a, current_setting('x.who'), current_setting('x.db'),
    current_setting('datestyle'), current_setting('search_path'), current_setting('session_replication_role'), current_setting('lock_timeout')));
  RETURN new; END $$;
CREATE FUNCTION g() RETURNS trigger LANGUAGE plpgsql SET search_path = public AS $$ BEGIN
  INSERT INTO log VALUES (new.a || ' with ' || current_setting('search_path')); RETURN new; END $$;
CREATE TRIGGER t1 AFTER INSERT ON t FOR EACH ROW EXECUTE FUNCTION f(); ALTER TABLE t ENABLE ALWAYS TRIGGER t1;
CREATE TRIGGER t2 AFTER INSERT ON t FOR EACH ROW EXECUTE FUNCTION g(); ALTER TABLE t ENABLE ALWAYS TRIGGER t2`)
	sub.SafePSQL("postgres", "SET SESSION AUTHORIZATION own; CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub WITH (streaming = parallel)")
	waitForSubCatchup(t, pub, "sub")
	// 1: the table copy, 2: the apply worker, 3: a parallel apply worker.
	pub.SafePSQL("postgres", "INSERT INTO t VALUES (2)")
	pub.SafePSQL("postgres", "BEGIN; INSERT INTO t VALUES (3); INSERT INTO big SELECT repeat('x', 200) FROM generate_series(1, 3000); COMMIT")
	waitForSubCatchup(t, pub, "sub")
	for _, a := range []string{"1", "2", "3"} {
		wantPoll(t, sub, "SELECT string_agg(m, '; ' ORDER BY m DESC) FROM log WHERE m LIKE '"+a+" %'",
			a+" with public; "+a+" who=role db=db ds=German, DMY sp=[] srr=replica lt=7s", "settings of worker "+a)
	}
}
