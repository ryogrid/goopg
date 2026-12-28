package testport

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_LocksOfMovedRows: what a second session gets that locks, changes or refers
// to a row while an open transaction moves it to another partition, is as in
// PostgreSQL. P17-273.
func TestPort_LocksOfMovedRows(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const setup = `DROP TABLE IF EXISTS toroot, topart, p, src CASCADE;
CREATE TABLE p (a int PRIMARY KEY, b text) PARTITION BY RANGE (a);
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (1) TO (10);
CREATE TABLE p2 PARTITION OF p FOR VALUES FROM (10) TO (20);
CREATE TABLE p3 PARTITION OF p FOR VALUES FROM (20) TO (40) PARTITION BY RANGE (a);
CREATE TABLE p3a PARTITION OF p3 FOR VALUES FROM (20) TO (30);
CREATE TABLE p3b PARTITION OF p3 FOR VALUES FROM (30) TO (40);
INSERT INTO p VALUES (7, 'x'), (8, 'y'), (25, 'z');
CREATE TABLE topart (a int REFERENCES p1 (a));
CREATE TABLE toroot (a int REFERENCES p (a));
CREATE TABLE src (k int, v int);
INSERT INTO src VALUES (7, 11);
CREATE VIEW v AS SELECT * FROM p;
`
	const (
		toPart    = "INSERT INTO topart VALUES (7)"
		toRoot    = "INSERT INTO toroot VALUES (7)"
		keyShare  = "SELECT * FROM p WHERE a = 7 FOR KEY SHARE"
		update    = "UPDATE p SET b = 'second' WHERE a = 7"
		readC     = "READ COMMITTED"
		repeatble = "REPEATABLE READ"
	)
	move := "UPDATE p SET a = 11 WHERE a = 7"
	type testCase struct{ change, end, isolation, second string }
	var cases []testCase
	for _, isolation := range []string{readC, repeatble} {
		for _, end := range []string{"COMMIT", "ROLLBACK"} {
			for _, second := range []string{
				toPart, toRoot, keyShare, update,
				"SELECT * FROM p WHERE a = 7 FOR SHARE",
				"SELECT * FROM p WHERE a = 7 FOR NO KEY UPDATE",
				"SELECT * FROM p WHERE a = 7 FOR UPDATE",
				"SELECT * FROM p1 WHERE a = 7 FOR KEY SHARE",
				"SELECT * FROM p WHERE a = 7 FOR KEY SHARE SKIP LOCKED",
				"SELECT * FROM p WHERE a = 7 FOR KEY SHARE NOWAIT",
				"UPDATE p SET a = 12 WHERE a = 7",
				"DELETE FROM p WHERE a = 7",
			} {
				cases = append(cases, testCase{move, end, isolation, second})
			}
		}
	}
	for _, change := range []string{
		"MERGE INTO p USING src ON p.a = src.k WHEN MATCHED THEN UPDATE SET a = src.v",
		"UPDATE p SET a = src.v FROM src WHERE p.a = src.k",
		"UPDATE v SET a = 11 WHERE a = 7",
		"UPDATE p SET a = 35 WHERE a = 7",
		"UPDATE p SET b = 'first' WHERE a = 7; UPDATE p SET a = 11 WHERE a = 7",
		"SAVEPOINT s; UPDATE p SET a = 11 WHERE a = 7; ROLLBACK TO s",
		"CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN NEW.a := 11; RETURN NEW; END'; CREATE TRIGGER tr BEFORE UPDATE ON p1 FOR EACH ROW EXECUTE FUNCTION f(); UPDATE p SET b = 'first' WHERE a = 7",
		"DELETE FROM p WHERE a = 7",
		"UPDATE p SET a = 9 WHERE a = 7",
		"UPDATE p SET b = 'first' WHERE a = 7",
	} {
		for _, second := range []string{toPart, toRoot, keyShare, update} {
			cases = append(cases, testCase{change, "COMMIT", readC, second})
		}
	}
	for _, second := range []string{
		"INSERT INTO toroot VALUES (25)", "SELECT * FROM p3 WHERE a = 25 FOR KEY SHARE", "SELECT * FROM p WHERE a = 25 FOR SHARE",
	} {
		cases = append(cases, testCase{"UPDATE p3 SET a = 35 WHERE a = 25", "COMMIT", readC, second})
	}

	answers := map[string][]string{}
	for _, kind := range pgAndGoopg {
		n := kind.new(t, repo, "n")
		n.Start()
		s1, s2 := n.BackgroundPSQL("postgres", false), n.BackgroundPSQL("postgres", false)
		for _, c := range cases {
			n.SafePSQL("postgres", setup+"DROP FUNCTION IF EXISTS f();")
			s2.Query("BEGIN ISOLATION LEVEL " + c.isolation + "; SELECT count(*) FROM p;")
			s1.Query("BEGIN; " + c.change + ";")
			before := len(s2.Stderr())
			done := make(chan string, 1)
			go func() { done <- s2.Query(c.second + ";") }()
			waited, out := "", ""
			select {
			case out = <-done:
			case <-time.After(400 * time.Millisecond):
				waited = "waits, "
			}
			s1.Query(c.end + ";")
			if waited != "" {
				out = <-done
			}
			s2.Query("COMMIT;")
			lost := n.SafePSQL("postgres", "SELECT (SELECT count(*) FROM topart WHERE a NOT IN (SELECT a FROM p1)) + (SELECT count(*) FROM toroot WHERE a NOT IN (SELECT a FROM p)), (SELECT string_agg(p.*::text, ' ' ORDER BY a) FROM p)")
			var msg string
			for line := range strings.Lines(s2.Stderr()[before:]) {
				if i := strings.Index(line, "ERROR:"); i >= 0 {
					msg = strings.TrimSpace(line[i:])
				}
			}
			answers[kind.name] = append(answers[kind.name], fmt.Sprintf("%s%s %s; without a referenced row, and rows: %s", waited, out, msg, lost))
		}
	}
	for i, c := range cases {
		if pg, got := answers["pg18"][i], answers["goopg"][i]; got != pg {
			t.Errorf("%s; %s beside %s (%s)\ngoopg:      %s\nPostgreSQL: %s", c.change, c.end, c.second, c.isolation, got, pg)
		}
	}
	t.Logf("%d cases", len(cases))
}
