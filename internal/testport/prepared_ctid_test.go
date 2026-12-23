package testport

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// A session that waits for a prepared transaction then follows t_ctid. The rows
// are not in block 0, whose number is the same in every byte order. old: the
// directory is one of a goopg that wrote the number without halves.
func TestPreparedTransactionCTIDsAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%v", old), func(t *testing.T) {
			c := newCluster(t, "prepared_ctid")
			if err := c.Init(); err != nil {
				t.Fatal(err)
			}
			if err := c.AppendPostgresqlConf("autovacuum = off\nmax_prepared_transactions = 5"); err != nil {
				t.Fatal(err)
			}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			query := func(q string) string {
				t.Helper()
				rows, err := c.Query(ctx, q)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				return fmt.Sprint(rows)
			}
			query("create table t (a int primary key, b int)")
			query("insert into t select i, 0 from generate_series(1, 2000) i")
			file := strings.Trim(query("select pg_relation_filepath('t')"), "[]")
			for gid, change := range map[string]string{"d": "delete from t where a = 1000", "u": "update t set b = 1 where a = 1500"} {
				if err := runSQLSimple(t, c, "begin; "+change+"; prepare transaction '"+gid+"'"); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.Stop(cluster.ShutdownFast); err != nil {
				t.Fatal(err)
			}
			if old {
				oldCTIDs(t, c.DataDir(), file)
			}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, tc := range []struct {
				gid  string
				a    int
				want int64
			}{{"d", 1000, 0}, {"u", 1500, 1}} {
				type result struct {
					rows int64
					err  error
				}
				done := make(chan result, 1)
				go func() {
					res, err := db.ExecContext(ctx, fmt.Sprintf("update t set b = b + 10 where a = %d", tc.a))
					r := result{err: err}
					if err == nil {
						r.rows, r.err = res.RowsAffected()
					}
					done <- r
				}()
				for query("select count(*)::text from pg_stat_activity where wait_event_type = 'Lock'") == "[[0]]" {
					time.Sleep(20 * time.Millisecond)
				}
				query("commit prepared '" + tc.gid + "'")
				if r := <-done; r.err != nil || r.rows != tc.want {
					t.Errorf("%s: the waiting update changed %d rows, %v; want %d", tc.gid, r.rows, r.err, tc.want)
				}
			}
			if got := query("select a::text, b::text from t where a in (1000, 1500)"); got != "[[1500 11]]" {
				t.Errorf("rows %s", got)
			}
		})
	}
}
