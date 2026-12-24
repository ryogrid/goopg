package testport

import (
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// Autovacuum works in every database that is used, removes the index entries of
// the dead rows, stores the statistics that ANALYZE makes, and follows the
// reloptions; its counters outlive a restart. It worked in postgres only, and
// lost the statistics.
func TestPort_AutovacuumDatabases(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "avdbs")
	n.AppendConf("autovacuum_naptime = 1\nautovacuum_vacuum_cost_delay = 0\nautovacuum = off")
	n.Start()
	defer n.Stop(tapnode.StopImmediate)
	n.SafePSQL("postgres", "create database d1")
	const fill = `create table t (id int primary key, v int);
create table off (id int primary key) with (autovacuum_enabled = off);
create table few (id int primary key) with (autovacuum_vacuum_threshold = 5, autovacuum_vacuum_scale_factor = 0, autovacuum_analyze_threshold = 100000);
insert into t select i, i %% 7 from generate_series(1, 20000) i;
insert into off select i from generate_series(1, 20000) i;
insert into few select i from generate_series(1, 200) i;
delete from t where id %% 2 = 0;
delete from off where id %% 2 = 0;
delete from few where id <= 6`
	sql := strings.ReplaceAll(fill, "%%", "%")
	n.SafePSQL("d1", sql)
	n.SafePSQL("postgres", sql)
	// CREATE DATABASE copies the table with its statistics from here on empty.
	n.SafePSQL("postgres", "create database d2 template d1")

	const counts = `select string_agg(relname || ':' || autovacuum_count || ':' || autoanalyze_count || ':' || n_dead_tup, ' ' order by relname) from pg_stat_user_tables`
	time.Sleep(2500 * time.Millisecond)
	if got := n.SafePSQL("d1", counts); got != "few:0:0:6 off:0:0:10000 t:0:0:10000" {
		t.Errorf("with autovacuum off: %s", got)
	}
	n.AppendConf("autovacuum = on")
	n.Reload()

	const want = "few:1:0:0 off:0:0:10000 t:1:1:0"
	for _, db := range []string{"d1", "postgres"} {
		var got string
		for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			if got = n.SafePSQL(db, counts); got == want {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %s, want %s", db, got, want)
			}
		}
		if got := n.SafePSQL(db, "select reltuples, relpages > 0 from pg_class where relname = 't'"); got != "10000|t" {
			t.Errorf("%s: reltuples %s", db, got)
		}
		if got := n.SafePSQL(db, "select string_agg(attname || ':' || n_distinct, ' ' order by attname) from pg_stats where tablename = 't'"); got != "id:-1 v:7" {
			t.Errorf("%s: pg_stats %s", db, got)
		}
	}
	if got := n.SafePSQL("d2", "select count(*), sum(autovacuum_count) from pg_stat_user_tables where relname <> 'x'"); got != "3|0" {
		t.Errorf("a database that nobody has used: %s", got)
	}
	if got := n.SafePSQL("d1", "select count(*) from pg_stat_activity where backend_type = 'autovacuum launcher'"); got != "1" {
		t.Errorf("%s launchers in pg_stat_activity", got)
	}

	// The entries are gone: the index takes as many rows again without growing.
	n.SafePSQL("d1", "create extension if not exists amcheck")
	if out, err := n.PSQL("d1", "select bt_index_check('t_pkey', true)"); err != nil {
		t.Errorf("t_pkey: %v %s", err, out)
	}
	size := n.SafePSQL("d1", "select pg_relation_size('t_pkey')")
	n.SafePSQL("d1", "alter table t set (autovacuum_enabled = off); insert into t select i, 0 from generate_series(2, 20000, 2) i")
	if got := n.SafePSQL("d1", "select pg_relation_size('t_pkey')"); got != size {
		t.Errorf("t_pkey has %s bytes, had %s", got, size)
	}

	n.Restart()
	if got := n.SafePSQL("d1", counts); !strings.HasPrefix(got, "few:1:0:0 off:0:0:10000 t:1:1:") {
		t.Errorf("after a restart: %s", got)
	}
	if got := n.SafePSQL("d1", "select count(*) from pg_stats where tablename = 't'"); got != "2" {
		t.Errorf("after a restart: statistics of %s columns", got)
	}
}
