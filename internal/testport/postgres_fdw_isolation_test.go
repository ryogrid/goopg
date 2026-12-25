package testport

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testport/framework"
	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_PostgresFdwEvalPlanQual is contrib/postgres_fdw/specs/eval_plan_qual.spec,
// with the plans it prints, and more cases of the same kind, whose expected
// output isolationtester made with PostgreSQL 18.
func TestPort_PostgresFdwEvalPlanQual(t *testing.T) {
	c := newCluster(t, "fdw_eval_plan_qual")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	const dbname = "isolation_regression"
	for _, stmt := range []struct{ db, sql string }{
		{"postgres", "CREATE DATABASE " + dbname}, {dbname, "CREATE EXTENSION postgres_fdw"},
	} {
		db, err := sql.Open("postgres", buildDSNForDB(t, c, stmt.db))
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(stmt.sql)
		_ = db.Close()
		if err != nil {
			t.Fatalf("%s: %v", stmt.sql, err)
		}
	}
	runner := &framework.IsolationRunner{DSN: buildDSNForDB(t, c, dbname), ComparePlans: true}
	for _, spec := range []string{
		"postgres/contrib/postgres_fdw/specs/eval_plan_qual.spec",
		"internal/testport/testdata/isolation/specs/postgres_fdw_recheck.spec",
		"internal/testport/testdata/isolation/specs/postgres_fdw_locked_partitions.spec",
		"internal/testport/testdata/isolation/specs/postgres_fdw_locked_subqueries.spec",
		"internal/testport/testdata/isolation/specs/postgres_fdw_tree_change.spec",
	} {
		t.Run(strings.TrimSuffix(filepath.Base(spec), ".spec"), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if r := runner.RunAndCompare(ctx, repoRoot(t), spec); r.Status != "pass" {
				t.Errorf("%s:\n%s", r.Status, r.Diff)
			}
		})
	}
}

// TestPort_PostgresFdwLockGroupedJoin locks rows of a join in parentheses, which
// goopg plans as a subquery: a locking clause covers its tables as it does the
// others', and the local plan of the remote join is shown but not run.
func TestPort_PostgresFdwLockGroupedJoin(t *testing.T) {
	c := newCluster(t, "fdw_lock_grouped_join")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE EXTENSION postgres_fdw;
		DO $d$ BEGIN
			EXECUTE $$CREATE SERVER loopback FOREIGN DATA WRAPPER postgres_fdw OPTIONS (dbname 'postgres', port '$$||current_setting('port')||$$', use_remote_estimate 'true')$$;
		END; $d$;
		CREATE USER MAPPING FOR PUBLIC SERVER loopback;
		CREATE TABLE l (i int); CREATE TABLE t (i int, v text); CREATE TABLE u (i int, v text);
		CREATE FOREIGN TABLE ft (i int, v text) SERVER loopback OPTIONS (table_name 't');
		CREATE FOREIGN TABLE fu (i int, v text) SERVER loopback OPTIONS (table_name 'u');
		INSERT INTO l VALUES (1); INSERT INTO t VALUES (1, 't1'); INSERT INTO u VALUES (1, 'u1'); ANALYZE l, t, u`); err != nil {
		t.Fatal(err)
	}
	explain := func(options, lock string) string {
		join := " LEFT JOIN "
		if lock != "l" {
			join = " JOIN " // no lock on the nullable side
		}
		rows, err := db.Query("EXPLAIN (" + options + ") SELECT l.i, ft.v, fu.v FROM l" + join + "(ft JOIN fu ON ft.i = fu.i) ON l.i = ft.i FOR UPDATE OF " + lock)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	for _, tc := range []struct {
		options, lock string
		want, not     []string
	}{
		{"VERBOSE, COSTS OFF", "l", []string{"Output: l.i, ft.v, fu.v, l.ctid, ft.*, fu.*\n", "Output: l.i, l.ctid\n", "ROW(r"}, []string{"FOR UPDATE"}},
		{"VERBOSE, COSTS OFF", "ft", []string{"FOR UPDATE OF r"}, nil},
		{"ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF, BUFFERS OFF", "l",
			[]string{"Foreign Scan (actual rows=1.00 loops=1)", "Foreign Scan on ft (never executed)", "Foreign Scan on fu (never executed)"}, nil},
	} {
		plan := explain(tc.options, tc.lock)
		for _, s := range tc.want {
			if !strings.Contains(plan, s) {
				t.Errorf("FOR UPDATE OF %s: no %q in\n%s", tc.lock, s, plan)
			}
		}
		for _, s := range tc.not {
			if strings.Contains(plan, s) {
				t.Errorf("FOR UPDATE OF %s: %q in\n%s", tc.lock, s, plan)
			}
		}
	}

	// A row that is checked again has the tableoid of its foreign rows, which
	// their copies do not have.
	for _, from := range []string{
		"l LEFT JOIN ft ON l.i = ft.i LEFT JOIN fu ON ft.i = fu.i AND fu.v = 'x'",
		"l LEFT JOIN (ft LEFT JOIN fu ON ft.i = fu.i AND fu.v = 'x') ON l.i = ft.i",
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec("UPDATE l SET i = i"); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(500*time.Millisecond, func() { _ = tx.Commit() })
		var got string
		if err := db.QueryRow("SELECT concat_ws(' ', l.i, ft.v, coalesce(ft.tableoid::regclass::text, 'none'), coalesce(fu.tableoid::regclass::text, 'none')) FROM " +
			from + " FOR UPDATE OF l").Scan(&got); err != nil || got != "1 t1 ft none" {
			t.Errorf("%s: %q, %v", from, got, err)
		}
	}
}
