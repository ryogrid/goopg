package testport

import (
	"regexp"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TableRewriteOldSnapshot: VACUUM FULL and CLUSTER keep the versions of
// rows that older snapshots see, with their chains and TOAST values, and the new
// file is there after a crash.
func TestPort_TableRewriteOldSnapshot(t *testing.T) {
	const rows = "SELECT count(*), md5(string_agg(h::text, ' ' ORDER BY id, v)) FROM h;"
	for _, n := range hotNodes(t) {
		do := func(sql string) string { return n.SafePSQL("postgres", sql) }
		do("CREATE TABLE other (a int)")
		for _, rewrite := range []string{"VACUUM FULL h", "VACUUM (FULL, FREEZE) h", "CLUSTER h USING hi", "CLUSTER h USING hv"} {
			do(`DROP TABLE IF EXISTS h; CREATE TABLE h (id int, v int, big text) WITH (autovacuum_enabled = off); ALTER TABLE h ALTER big SET STORAGE EXTERNAL;
				INSERT INTO h SELECT i, 0, CASE WHEN i % 10 = 0 THEN repeat('x' || i, 3000) END FROM generate_series(1, 200) i;
				CREATE INDEX hi ON h (id); CREATE INDEX hv ON h (v)`)
			do("DELETE FROM h WHERE id > 190")
			old := n.BackgroundPSQL("postgres", true)
			old.QuerySafe("BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM other;")
			before := do(rows)
			do("UPDATE h SET v = v + 1 WHERE id <= 40")
			do("UPDATE h SET v = v + 1, big = repeat('new', 2000) WHERE id <= 20")
			do("BEGIN; UPDATE h SET v = 77 WHERE id BETWEEN 10 AND 60; ROLLBACK")
			do("DELETE FROM h WHERE id BETWEEN 100 AND 120")
			do("BEGIN; INSERT INTO h VALUES (1000, 1); ROLLBACK")
			now := do(rows)
			do(rewrite)
			if got := do(rows); got != now {
				t.Errorf("%s, %s: a new snapshot has %s, before %s", n.Name(), rewrite, got, now)
			}
			for _, s := range hotScans {
				if got := old.QuerySafe(s.set + rows); got != before {
					t.Errorf("%s, %s, %s scan: the old snapshot has %s, before %s", n.Name(), rewrite, s.name, got, before)
				}
			}
			if got := old.QuerySafe("SELECT v, length(big) FROM h WHERE id = 10;"); got != "0|9000" {
				t.Errorf("%s, %s: row 10 of the old snapshot: %q", n.Name(), rewrite, got)
			}
			amcheckHotIndexes(t, n, rewrite, false)
			// The update of the chain's first version finds that there is a next one.
			old.Send("UPDATE h SET v = 5 WHERE id = 10;\n")
			if !old.WaitStderr(regexp.MustCompile("could not serialize access due to concurrent update"), 20*time.Second) {
				t.Errorf("%s, %s: update with the old snapshot: %q", n.Name(), rewrite, old.Stderr())
			}
			_ = old.Quit()

			do(rewrite)
			if got := do(rows); got != now {
				t.Errorf("%s, %s again: a new snapshot has %s, before %s", n.Name(), rewrite, got, now)
			}
			do("INSERT INTO h VALUES (2000, 1)")
			now = do(rows)
			n.Stop(tapnode.StopImmediate)
			n.Start()
			if got := do(rows); got != now {
				t.Errorf("%s, %s: after the crash %s, before %s", n.Name(), rewrite, got, now)
			}
			amcheckHotIndexes(t, n, rewrite+" and a crash", false)
		}
	}
}
