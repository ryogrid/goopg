package testport

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// multiRows makes, for each row of m, an xmax that is a MultiXactId (step: a
// prefix for the session, "2:" for the other one). want is b afterwards.
var multiRows = []struct {
	name  string
	steps []string
	want  int
}{
	{"update rolled back, KEY SHARE", []string{"begin; update m set b = 1 where a = $r", "2:begin; select from m where a = $r for key share", "rollback", "2:commit"}, 0},
	{"KEY SHARE, update rolled back", []string{"begin; select from m where a = $r for key share", "2:begin; update m set b = 1 where a = $r", "2:rollback", "commit"}, 0},
	{"one session, savepoint rolled back", []string{"begin; select from m where a = $r for key share; savepoint s; update m set b = 1 where a = $r; rollback to s; commit"}, 0},
	{"one session, savepoint released", []string{"begin; select from m where a = $r for key share; savepoint s; update m set b = 1 where a = $r; release s; commit"}, 1},
	{"two FOR SHARE", []string{"begin; select from m where a = $r for share", "2:begin; select from m where a = $r for share", "2:commit", "commit"}, 0},
	{"update committed, KEY SHARE", []string{"begin; update m set b = 1 where a = $r", "2:begin; select from m where a = $r for key share", "commit", "2:commit"}, 1},
	{"update of an indexed column rolled back, KEY SHARE", []string{"begin; update m set c = 1 where a = $r", "2:begin; select from m where a = $r for key share", "rollback", "2:commit"}, 0},
	{"no multi", []string{"update m set b = 1 where a = $r"}, 1},
}

// Rows whose xmax is a MultiXactId are the same after a restart, a crash and
// VACUUM, also when other rows have got new multis since. A crash without a
// checkpoint is not here: WAL has no records of multis yet.
func TestPort_MultiXactSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       cluster.ShutdownMode
		checkpoint bool
	}{
		{"clean", cluster.ShutdownFast, false},
		{"crash after a checkpoint", cluster.ShutdownImmediate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, "multixact_restart")
			if err := c.Init(); err != nil {
				t.Fatal(err)
			}
			if err := c.AppendPostgresqlConf("autovacuum = off"); err != nil {
				t.Fatal(err)
			}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
			ctx := context.Background()
			run := func(from int) {
				t.Helper()
				db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				one, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				two, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for i, row := range multiRows {
					if _, err := one.ExecContext(ctx, fmt.Sprintf("insert into m values (%d, 0, 0)", from+i)); err != nil {
						t.Fatal(err)
					}
					for _, step := range row.steps {
						conn := one
						if s, ok := strings.CutPrefix(step, "2:"); ok {
							conn, step = two, s
						}
						if _, err := conn.ExecContext(ctx, strings.ReplaceAll(step, "$r", fmt.Sprint(from+i))); err != nil {
							t.Fatalf("%s: %s: %v", row.name, step, err)
						}
					}
				}
			}
			query := func(q string) string {
				t.Helper()
				rows, err := c.Query(ctx, q)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				return fmt.Sprint(rows)
			}
			check := func(when string, from int) {
				t.Helper()
				for i, row := range multiRows {
					for _, how := range []string{"a", "a + 0"} {
						want := fmt.Sprintf("[[%d]]", row.want)
						if got := query(fmt.Sprintf("select b::text from m where %s = %d", how, from+i)); got != want {
							t.Errorf("%s, %s (where %s): b is %s, want %s", when, row.name, how, got, want)
						}
					}
				}
			}
			query("create table m (a int primary key, b int, c int)")
			query("create index on m (c)")
			query("create extension amcheck")
			run(100)
			check("before", 100)
			if tc.checkpoint {
				query("checkpoint")
			}
			if err := c.Restart(tc.mode); err != nil {
				t.Fatal(err)
			}
			check("after the restart", 100)
			run(200)
			check("after new multis, old rows", 100)
			check("after new multis, new rows", 200)
			query("vacuum m")
			check("after vacuum", 100)
			check("after vacuum", 200)
			if n := query("select count(*)::text from verify_heapam('m')"); n != "[[0]]" {
				t.Errorf("verify_heapam: %s", query("select blkno::text, offnum::text, msg from verify_heapam('m')"))
			}
			query("select bt_index_check('m_pkey', true)")
			query("vacuum full m")
			check("after vacuum full", 100)
			check("after vacuum full", 200)
		})
	}
}
