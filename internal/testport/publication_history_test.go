package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// A change is published by the publications as they were when it was made
// (pgoutput reads the catalog with the change's historic snapshot), however late
// the walsender decodes it. Here it decodes only after all of them. The expected
// rows are PostgreSQL 18.3's.
func TestPublicationChangesInOrderOfWAL(t *testing.T) {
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
			for _, n := range []*tapnode.Node{pub, sub} {
				n.Start()
				n.SafePSQL("postgres", "CREATE SCHEMA s; CREATE TABLE s.a (a int); CREATE TABLE b (a int, c int); CREATE TABLE d (a int); CREATE TABLE e (a int)")
			}
			pub.SafePSQL("postgres", `CREATE PUBLICATION p_s FOR TABLES IN SCHEMA s;
CREATE PUBLICATION p_b FOR TABLE b WHERE (a > 10);
CREATE PUBLICATION p_d FOR TABLE d; CREATE PUBLICATION p_e FOR TABLE e`)
			sub.SafePSQL("postgres", "CREATE SUBSCRIPTION sub CONNECTION '"+pub.ConnStr()+"' PUBLICATION p_s, p_b, p_d, p_e")
			waitForSubCatchup(t, pub, "sub")
			wantPoll(t, sub, "SELECT string_agg(srsubstate::text, '') FROM pg_subscription_rel", "rrrr", "table copy")
			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub DISABLE")
			wantPoll(t, pub, "SELECT count(*) FROM pg_stat_replication", "0", "walsender gone")

			for _, q := range []string{
				// One implicit transaction.
				"INSERT INTO s.a VALUES (21); ALTER PUBLICATION p_s DROP TABLES IN SCHEMA s; INSERT INTO s.a VALUES (22)",
				"INSERT INTO b VALUES (1, 1), (11, 1)",
				"ALTER PUBLICATION p_b SET TABLE b (a) WHERE (a < 5)",
				"INSERT INTO b VALUES (2, 2), (12, 2)",
				"INSERT INTO d VALUES (1)",
				"ALTER PUBLICATION p_d SET (publish = 'delete')",
				"INSERT INTO d VALUES (2)",
				"ALTER PUBLICATION p_d SET (publish = 'insert')",
				"BEGIN; ALTER PUBLICATION p_d DROP TABLE d; ROLLBACK",
				"INSERT INTO d VALUES (3)",
				"INSERT INTO e VALUES (1)",
				"BEGIN; ALTER PUBLICATION p_e DROP TABLE e; INSERT INTO e VALUES (2); ALTER PUBLICATION p_e ADD TABLE e; INSERT INTO e VALUES (3); COMMIT",
				"INSERT INTO e VALUES (4)",
			} {
				pub.SafePSQL("postgres", q)
			}
			sub.SafePSQL("postgres", "ALTER SUBSCRIPTION sub ENABLE")
			waitForSubCatchup(t, pub, "sub")
			for _, q := range []struct{ sql, want string }{
				{"SELECT string_agg(a::text, ',' ORDER BY a) FROM s.a", "21"},
				{"SELECT string_agg(a || ':' || coalesce(c::text, 'null'), ',' ORDER BY a) FROM b", "2:null,11:1"},
				{"SELECT string_agg(a::text, ',' ORDER BY a) FROM d", "1,3"},
				{"SELECT string_agg(a::text, ',' ORDER BY a) FROM e", "1,3,4"},
			} {
				if got := sub.SafePSQL("postgres", q.sql); got != q.want {
					t.Errorf("%s: %s, want %s", q.sql, got, q.want)
				}
			}
		})
	}
}
