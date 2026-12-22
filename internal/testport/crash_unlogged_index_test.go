package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CrashWithUnloggedIndexes: the page splits of a temporary or unlogged
// index were written to WAL without the inserts before them, so that recovery
// stopped and the server could not start again after a crash.
func TestPort_CrashWithUnloggedIndexes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE TABLE logged(id int PRIMARY KEY); INSERT INTO logged SELECT generate_series(1, 3000);
CREATE TEMP TABLE tmp(id int PRIMARY KEY, c text); CREATE INDEX ON tmp(c);
CREATE UNLOGGED TABLE unl(id int PRIMARY KEY, c text); CREATE INDEX ON unl(c);
INSERT INTO tmp SELECT g, md5(g::text) FROM generate_series(1, 5000) g; INSERT INTO unl SELECT * FROM tmp;
DELETE FROM tmp WHERE id > 1000; DELETE FROM unl WHERE id > 1000; VACUUM tmp; VACUUM unl;
INSERT INTO logged SELECT generate_series(3001, 3100)`)
	n.Crash()
	n.Start()
	if got := strings.TrimSpace(n.SafePSQL("postgres", "SELECT (SELECT count(*) FROM logged), (SELECT count(*) FROM unl)")); got != "3100|0" {
		t.Errorf("after the crash: %s, want 3100|0", got)
	}
	n.SafePSQL("postgres", "INSERT INTO unl SELECT g, md5(g::text) FROM generate_series(1, 5000) g")
	if got := strings.TrimSpace(n.SafePSQL("postgres", "SET enable_seqscan = off; SELECT id FROM unl WHERE c = md5('4321')")); got != "4321" {
		t.Errorf("unlogged index after the crash: %s", got)
	}
}

// TestPort_CheckpointAfterFunctionSublink: a sublink in a function body kept its
// page pinned for good. Once the table was dropped, the page could be neither
// discarded nor written, and every checkpoint failed.
func TestPort_CheckpointAfterFunctionSublink(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	for _, body := range []string{
		"RETURNS SETOF text LANGUAGE sql AS 'SELECT exists(SELECT * FROM d)::text'",
		"RETURNS text LANGUAGE sql AS 'SELECT (SELECT c FROM d LIMIT 1)'",
		"RETURNS text LANGUAGE plpgsql AS 'BEGIN RETURN exists(SELECT * FROM d)::text; END'",
		"RETURNS SETOF text LANGUAGE plpgsql AS 'BEGIN RETURN QUERY SELECT exists(SELECT * FROM d)::text; END'",
	} {
		n.SafePSQL("postgres", "CREATE TABLE d(c text); INSERT INTO d VALUES ('a'), ('b'); CREATE FUNCTION f() "+body+
			"; SELECT f(); SELECT * FROM f(); COPY (SELECT exists(SELECT * FROM d)) TO STDOUT; DROP FUNCTION f(); DROP TABLE d")
		if _, stderr, exit := n.PSQLExit("postgres", "CHECKPOINT"); exit != 0 {
			t.Fatalf("%s: %s", body, stderr)
		}
	}
}
