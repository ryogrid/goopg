package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// A transaction that fails in the worker, here because its second table does not
// exist yet, is neither lost nor half applied, however often the worker starts
// again, and neither are those before and after it: the origin's progress and the
// feedback move only with a commit.
func TestSubscriptionApplyErrorLosesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		new  func(testing.TB, string, string, ...string) *tapnode.Node
	}{{"pg18", tapnode.NewPG}, {"goopg", tapnode.NewGoopg}} {
		t.Run(tc.name, func(t *testing.T) {
			pub, sub := tc.new(t, repo, "publisher"), tapnode.NewGoopg(t, repo, "subscriber")
			pub.AppendConf("wal_level = logical")
			sub.AppendConf("wal_retrieve_retry_interval = 100")
			for _, n := range []*tapnode.Node{pub, sub} {
				n.Start()
				n.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY, r int)")
			}
			pub.SafePSQL("postgres", "CREATE PUBLICATION pub FOR ALL TABLES")
			sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION pub")
			waitForSubCatchup(t, pub, "sub")
			wantPoll(t, sub, "SELECT string_agg(srsubstate::text, '') FROM pg_subscription_rel", "r", "table copy")
			const rounds = 2
			for r := 1; r <= rounds; r++ {
				u := fmt.Sprintf("u%d", r)
				pub.SafePSQL("postgres", "CREATE TABLE "+u+" (a int)")
				pub.SafePSQL("postgres", fmt.Sprintf("INSERT INTO t VALUES (%d, 1)", r*10))
				pub.SafePSQL("postgres", fmt.Sprintf("BEGIN; INSERT INTO t VALUES (%d, 2); INSERT INTO %s VALUES (1); INSERT INTO t VALUES (%d, 2); COMMIT", r*10+1, u, r*10+2))
				pub.SafePSQL("postgres", fmt.Sprintf("INSERT INTO t VALUES (%d, 3)", r*10+3))
				errs := sub.SafePSQL("postgres", "SELECT apply_error_count FROM pg_stat_subscription_stats")
				for i := 0; i < 4; i++ { // start it by hand, not after the launcher's delay
					wantPoll(t, sub, "SELECT apply_error_count > "+errs+" FROM pg_stat_subscription_stats", "t", "an apply error")
					if got := sub.SafePSQL("postgres", fmt.Sprintf("SELECT string_agg(a::text, ',' ORDER BY a) FROM t WHERE a >= %d", r*10)); got != fmt.Sprint(r*10) {
						t.Fatalf("round %d: rows %s while the transaction fails, want %d", r, got, r*10)
					}
					errs = sub.SafePSQL("postgres", "SELECT apply_error_count FROM pg_stat_subscription_stats")
					if i == 2 {
						sub.Crash()
						sub.Start()
						errs = "0"
					} else {
						sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub DISABLE")
						sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub ENABLE")
					}
				}
				sub.SafePSQL("postgres", "CREATE TABLE "+u+" (a int)")
				waitForSubCatchup(t, pub, "sub")
				var want []string
				for x := 1; x <= r; x++ {
					for y := 0; y <= 3; y++ {
						want = append(want, fmt.Sprint(x*10+y))
					}
				}
				if got := sub.SafePSQL("postgres", "SELECT string_agg(a::text, ',' ORDER BY a) FROM t"); got != strings.Join(want, ",") {
					t.Fatalf("round %d: rows %s, want %s", r, got, strings.Join(want, ","))
				}
			}
		})
	}
}
