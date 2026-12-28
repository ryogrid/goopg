package testport

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_IndexExpressionsAfterRestart: the expressions of indexes over the types of
// users mean the same after a crash and after a clean restart.
func TestPort_IndexExpressionsAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	g, err := cluster.New("index-expressions", cluster.Options{RepoRoot: repoRoot(t), DataDir: filepath.Join(t.TempDir(), "data"),
		StartupWait: 60 * time.Second, ShutdownWait: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	mustInitStart(t, g)
	defer func() { _ = g.Stop(cluster.ShutdownImmediate) }()
	run := func(sql string) {
		t.Helper()
		if err := runSQLSimple(t, g, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, sql := range []string{
		"CREATE EXTENSION IF NOT EXISTS amcheck",
		"CREATE SCHEMA s",
		"CREATE TYPE s.mood AS ENUM ('sad', 'ok')",
		"CREATE TYPE s.pair AS (a int, m s.mood)",
		"CREATE TYPE s.fr AS RANGE (subtype = float8)",
		"CREATE FUNCTION s.other(m s.mood) RETURNS s.mood LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN CASE m WHEN 'ok' THEN 'sad' ELSE 'ok' END; END $$",
		"CREATE TABLE t (id int, r int4range, f s.fr, m s.mood, v s.pair)",
		"INSERT INTO t SELECT g, int4range(g, g + 2), s.fr(g, g + 1), (ARRAY['sad', 'ok'])[g % 2 + 1]::s.mood, ROW(g, 'ok')::s.pair FROM generate_series(1, 500) g",
		"CREATE UNIQUE INDEX t_lower ON t (lower(r))",
		"CREATE INDEX t_cut ON t ((r * '[1,100)'))",
		"CREATE INDEX t_upper ON t (upper(f))",
		"CREATE INDEX t_field ON t (((v).a))",
		"CREATE INDEX t_other ON t (s.other(m), id)",
		"CREATE INDEX t_part ON t ((id + 0)) WHERE r && '[1,50)' AND s.other(m) = 'ok'",
		"ANALYZE t",
		"ALTER ROLE postgres SET enable_seqscan = off",
	} {
		run(sql)
	}
	queries := []struct{ index, sql, want string }{
		{"t_lower", "SELECT id FROM t WHERE lower(r) = 77", "77"},
		{"t_cut", "SELECT id FROM t WHERE r * '[1,100)' = '[98,100)'", "98"},
		{"t_upper", "SELECT id FROM t WHERE upper(f) = 12", "11"},
		{"t_field", "SELECT id FROM t WHERE (v).a = 33", "33"},
		{"t_other", "SELECT id FROM t WHERE s.other(m) = 'sad' AND id < 3", "1"},
		{"t_part", "SELECT id FROM t WHERE id + 0 = 2 AND r && '[1,50)' AND s.other(m) = 'ok'", "2"},
	}
	check := func(when string) {
		t.Helper()
		for _, q := range queries {
			if got := queryScalar(t, g, q.sql); got != q.want {
				t.Errorf("%s: %s: got %q, want %q", when, q.sql, got, q.want)
			}
			if got := queryScalar(t, g, "EXPLAIN "+q.sql); !strings.Contains(got, q.index) {
				t.Errorf("%s: %s does not use %s: %s", when, q.sql, q.index, got)
			}
			run("SELECT bt_index_check('" + q.index + "', true)")
		}
		if err := runSQLSimple(t, g, "INSERT INTO t (id, r) VALUES (1, '[77,99)')"); err == nil || !strings.Contains(err.Error(), "t_lower") {
			t.Errorf("%s: a second key 77: %v", when, err)
		}
	}
	check("before")
	for _, mode := range []cluster.ShutdownMode{cluster.ShutdownImmediate, cluster.ShutdownFast} {
		if err := g.Stop(mode); err != nil {
			t.Fatal(err)
		}
		if err := g.Start(); err != nil {
			t.Fatal(err)
		}
		// The first statement writes: nothing has planned a scan of the table yet.
		run("INSERT INTO t SELECT max(id) + 1, int4range(max(id) + 1, max(id) + 3), s.fr(900, 901), 'ok', ROW(900, 'ok')::s.pair FROM t")
		check("after a restart")
	}
	if got := queryScalar(t, g, "SELECT count(*) FROM t WHERE upper(f) = 901"); got != "2" {
		t.Errorf("rows of the restarts: %s", got)
	}
}
