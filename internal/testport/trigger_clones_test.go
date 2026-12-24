package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TriggerClones compares trigger_clones.sql with what PostgreSQL 18.3
// prints: which partitions have which copies of row triggers, and what fires for
// each kind of statement. The copies are there after a restart, and pg_dump gives
// the triggers without them.
func TestPort_TriggerClones(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "triggerclones", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")

	script, err := os.Open("testdata/trigger_clones.sql")
	if err != nil {
		t.Fatal(err)
	}
	defer script.Close()
	want, err := os.ReadFile("testdata/trigger_clones.txt")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(repo, "postgres", "local_install", "bin")
	cmd := exec.Command(filepath.Join(bin, "psql"), "-X", "-q", "-A", "-d", n.ConnStr())
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"))
	cmd.Stdin = script
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, got)
	}
	g, w := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range w {
		if i >= len(g) || g[i] != w[i] {
			t.Fatalf("line %d of the output differs from trigger_clones.txt\ngot  %q\nwant %q", i+1, strings.Join(g[min(i, len(g)):min(i+5, len(g))], "\n"), strings.Join(w[i:min(i+5, len(w))], "\n"))
		}
	}

	n.SafePSQL("postgres", `
		CREATE FUNCTION note() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN new.b := new.b || tg_table_name; RETURN new; END$$;
		CREATE TABLE q (a int, b text, c int) PARTITION BY LIST (a);
		CREATE TRIGGER n BEFORE INSERT ON q FOR EACH ROW WHEN (new.c = 1) EXECUTE FUNCTION note();
		CREATE TABLE q1 PARTITION OF q FOR VALUES IN (1);
		CREATE TABLE q2 (c int, b text, a int);
		ALTER TABLE q ATTACH PARTITION q2 FOR VALUES IN (2);
		ALTER TABLE q1 DISABLE TRIGGER n;`)
	const rows = `INSERT INTO q VALUES (1, '', 1), (2, '', 1), (2, '', 2); INSERT INTO q2 VALUES (1, 'x', 2);
		SELECT string_agg(a || b, ',' ORDER BY a, b) FROM q; TRUNCATE q`
	for _, stop := range []tapnode.StopMode{"", "fast", "immediate"} {
		if stop != "" {
			n.Stop(stop)
			n.Start()
		}
		if got := n.SafePSQL("postgres", rows); got != "1,2,2q2,2xq2" {
			t.Errorf("after stop %q: %s", stop, got)
		}
	}
	dump := exec.Command(filepath.Join(bin, "pg_dump"), "-s", "-t", "q*", "-d", n.ConnStr())
	dump.Env = cmd.Env
	out, err := dump.CombinedOutput()
	if err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, out)
	}
	if strings.Count(string(out), "CREATE TRIGGER") != 1 || !strings.Contains(string(out), "ALTER TABLE public.q1 DISABLE TRIGGER n;") {
		t.Errorf("pg_dump:\n%s", out)
	}
}
