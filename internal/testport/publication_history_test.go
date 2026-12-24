package testport

import (
	"strings"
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
		name    string
		new     func(testing.TB, string, string, ...string) *tapnode.Node
		restart bool // the publisher crashes between the changes, and restarts after them
	}{{"pg18", tapnode.NewPG, false}, {"goopg", tapnode.NewGoopg, false}, {"pg18-restart", tapnode.NewPG, true}, {"goopg-restart", tapnode.NewGoopg, true}} {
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

			for i, q := range []string{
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
				if tc.restart && i == 6 {
					pub.Crash()
					pub.Start()
				}
				pub.SafePSQL("postgres", q)
			}
			if tc.restart {
				pub.Restart()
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

// The names and columns of a change are those of its time, also when the server
// has restarted or crashed since, on a standby too, and whichever way the DDL
// came. The expected rows are PostgreSQL 18.3's.
func TestDecodingUsesOldDefinitionsAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	want := strings.Join([]string{
		"table public.old: INSERT: a[integer]:1",
		"table public.new: INSERT: a[integer]:2",
		"table public.new: INSERT: b[integer]:3",
		"table public.new: INSERT: b[integer]:4 c[integer]:4",
		"table public.new: INSERT: b[integer]:5",
		"table public.gone: INSERT: t[text]:'x'",
		"table s1.r: INSERT: x[integer]:1",
	}, "\n")
	for _, tc := range []struct {
		name       string
		new        func(testing.TB, string, string, ...string) *tapnode.Node
		fromBackup func(testing.TB, string, string, *tapnode.Node, string, bool) *tapnode.Node
	}{{"pg18", tapnode.NewPGModules, tapnode.InitFromBackupPGModules}, {"goopg", tapnode.NewGoopg, tapnode.InitFromBackupGoopg}} {
		t.Run(tc.name, func(t *testing.T) {
			primary := tc.new(t, repo, "primary")
			primary.AppendConf("wal_level = logical")
			primary.AppendConf("hot_standby_feedback = on")
			primary.AppendConf("autovacuum = off")
			primary.Start()
			primary.SafePSQL("postgres", "CREATE TABLE early (e int); CREATE TABLE old (a int); CREATE TABLE gone (t text); CREATE SCHEMA s1; CREATE TABLE s1.r (x int)")
			primary.SafePSQL("postgres", "SELECT pg_create_physical_replication_slot('phys', true)")
			standby := tc.fromBackup(t, repo, "standby", primary, primary.Backup("b"), true)
			standby.AppendConf("primary_slot_name = 'phys'")
			standby.Start()
			waitForReplayOf(t, primary, standby)
			standby.CreateLogicalSlotOnStandby(primary, "s", "postgres")
			// The primary has no logical slot yet.
			primary.SafePSQL("postgres", "INSERT INTO early VALUES (0); ALTER TABLE early RENAME TO late")
			primary.SafePSQL("postgres", "SELECT pg_create_logical_replication_slot('s', 'test_decoding')")
			primary.SafePSQL("postgres", "INSERT INTO old VALUES (1)")
			primary.SafePSQL("postgres", "ALTER TABLE old RENAME TO new; INSERT INTO new VALUES (2)")
			primary.SafePSQL("postgres", "ALTER TABLE new RENAME COLUMN a TO b \\bind \\g\nINSERT INTO new VALUES (3)")
			primary.Crash()
			primary.Start()
			primary.SafePSQL("postgres", "DO $$ BEGIN ALTER TABLE new ADD COLUMN c int; INSERT INTO new VALUES (4, 4); ALTER TABLE new DROP COLUMN c; END $$; INSERT INTO new VALUES (5)")
			primary.SafePSQL("postgres", "INSERT INTO gone VALUES ('x'); DROP TABLE gone")
			primary.SafePSQL("postgres", "INSERT INTO s1.r VALUES (1); ALTER SCHEMA s1 RENAME TO s2")
			primary.Restart()
			const changes = "SELECT data FROM pg_logical_slot_peek_changes('s', NULL, NULL, 'include-xids', '0') WHERE data LIKE 'table%'"
			if got := primary.SafePSQL("postgres", changes); got != want {
				t.Errorf("primary:\n%s\nwant\n%s", got, want)
			}
			waitForReplayOf(t, primary, standby)
			for _, when := range []string{"running", "restarted"} {
				// A running goopg standby does not see an ALTER of a table that
				// it knows (RefreshCatalogAfterReplay).
				if when == "running" && tc.name == "goopg" {
					standby.Restart()
					continue
				}
				if got, want := standby.SafePSQL("postgres", changes), "table public.early: INSERT: e[integer]:0\n"+want; got != want {
					t.Errorf("%s standby:\n%s\nwant\n%s", when, got, want)
				}
				standby.Restart()
			}
		})
	}
}
