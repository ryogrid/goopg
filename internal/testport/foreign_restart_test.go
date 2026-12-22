package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// startLoopback starts a server with a foreign server lb that is the server
// itself.
func startLoopback(t *testing.T) *tapnode.Node {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", fmt.Sprintf(`
		CREATE EXTENSION postgres_fdw;
		CREATE SERVER lb FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '%s', port '%s', dbname 'postgres');
		CREATE USER MAPPING FOR CURRENT_USER SERVER lb OPTIONS (user 'postgres');`, n.Host(), n.Port()))
	return n
}

// TestPort_ForeignAnalyzeRestart: imported tables, the statistics of a foreign
// table and those of an inheritance tree with a foreign member are kept.
func TestPort_ForeignAnalyzeRestart(t *testing.T) {
	n := startLoopback(t)
	n.SafePSQL("postgres", `
		CREATE SCHEMA src;
		CREATE TABLE src."T a" (a int NOT NULL, "B" text COLLATE "C", c int DEFAULT 5);
		INSERT INTO src."T a" SELECT i, 'v' || i % 4 FROM generate_series(1, 100) i;
		CREATE TABLE src.part (b text, a int);
		INSERT INTO src.part SELECT 'p' || i % 5, i FROM generate_series(0, 99) i;
		IMPORT FOREIGN SCHEMA src LIMIT TO ("T a", part) FROM SERVER lb INTO public OPTIONS (import_default 'on');
		CREATE TABLE p (a int, b text) PARTITION BY RANGE (a);
		CREATE TABLE p_loc PARTITION OF p FOR VALUES FROM (1000) TO (2000);
		INSERT INTO p SELECT i, 'loc' FROM generate_series(1000, 1099) i;
		ALTER TABLE p ATTACH PARTITION part FOR VALUES FROM (0) TO (100);
		ANALYZE "T a";
		CREATE TABLE src.none (a int);
		CREATE FOREIGN TABLE none (a int) SERVER lb OPTIONS (schema_name 'src');
		ANALYZE none;
		ANALYZE p;`)
	const state = `
		SELECT tablename, attname, inherited, avg_width, n_distinct, most_common_vals, left(histogram_bounds::text, 9) FROM pg_stats WHERE schemaname = 'public' ORDER BY 1, 2, 3;
		SELECT relname, relpages, reltuples FROM pg_class WHERE relname IN ('T a', 'part', 'none') AND relkind = 'f' ORDER BY 1;
		SELECT attname, attnotnull, attfdwoptions FROM pg_attribute WHERE attrelid = '"T a"'::regclass AND attnum > 0 ORDER BY attnum;
		EXPLAIN SELECT * FROM "T a" WHERE "B" = 'v1'`
	want := n.SafePSQL("postgres", state)
	for _, line := range []string{"p|b|t|3|6|", "part|b|f|3|5|", "none|0|0", "T a|1|100", "B|f|{column_name=B}", "rows=25 "} {
		if !strings.Contains(want, line) {
			t.Errorf("no %q in\n%s", line, want)
		}
	}
	n.Restart()
	if got := n.SafePSQL("postgres", state); got != want {
		t.Errorf("after the restart\n%s\nbefore\n%s", got, want)
	}
}
