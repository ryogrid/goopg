package testport

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// TestPort_CompositeStoredAsPostgres: goopg after a restart and PostgreSQL 18.3 on the
// same data directory give the same answers from rows, arrays, indexes, missing values
// and statistics of composite types that were changed, and goopg reads what PostgreSQL
// then writes. A directory of a version that stored texts is refused.
func TestPort_CompositeStoredAsPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts four servers")
	}
	repo := repoRoot(t)
	pgcluster.Available(t, filepath.Join(repo, "postgres", "local_install", "bin"))
	dir := filepath.Join(t.TempDir(), "data")
	g, err := cluster.New("composite-stored", cluster.Options{RepoRoot: repo, DataDir: dir,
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
		"CREATE TYPE en AS ENUM ('lo', 'hi')",
		"CREATE TYPE part AS (e en, d date, n numeric(8,2))",
		"CREATE TYPE pair AS (gone text, a int, b text, p part, pa part[], ts timestamptz, f float8, c char(4), ia int[])",
		"CREATE DOMAIN dp AS pair",
		"CREATE TABLE rt (x int, y text, z bigint)",
		"CREATE TABLE t (id int, v pair, va pair[], d dp, r rt, k part)",
		`INSERT INTO t SELECT i, ROW('g', i % 7, 'b' || i, ROW((ARRAY['lo','hi'])[i % 2 + 1]::en, '2024-02-29', i / 3.0), ARRAY[ROW('hi', NULL, 1)::part, NULL],
			'2024-01-01 00:00+00'::timestamptz + i * interval '1 hour', i / 8.0, 'c', ARRAY[i, NULL])::pair, NULL, NULL, ROW(i, 'why', i * 2)::rt,
			ROW((ARRAY['lo','hi'])[i % 2 + 1]::en, NULL, i % 5)::part FROM generate_series(1, 700) i`,
		"UPDATE t SET va = ARRAY[v, NULL, v], d = v WHERE id % 2 = 0",
		"INSERT INTO t VALUES (701, NULL), (702, ROW(NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)::pair)",
		"INSERT INTO t (id, d.b) VALUES (703, (SELECT string_agg(md5(i::text), '') FROM generate_series(1, 500) i))",
		"CREATE INDEX t_v ON t (v)",
		"CREATE INDEX t_k ON t (k DESC NULLS LAST, id)",
		"CREATE INDEX t_va ON t (va, id)",
		"CREATE UNIQUE INDEX t_r ON t (r, id)",
		"ALTER TABLE t ADD COLUMN m part DEFAULT ROW('hi', '2020-01-01', 7)::part, ADD COLUMN ma part[] DEFAULT ARRAY[ROW('lo', NULL, 8)::part]",
		"ALTER TABLE t ALTER m DROP DEFAULT, ALTER ma DROP DEFAULT", // PostgreSQL cannot read goopg's expressions
		"ANALYZE t",
		"ALTER TYPE en RENAME VALUE 'hi' TO 'high'",
		"ALTER TYPE pair DROP ATTRIBUTE gone, ADD ATTRIBUTE late text",
		"INSERT INTO t (id, v, k) VALUES (704, ROW(3, 'new', NULL, NULL, NULL, 1.5, 'c', NULL, 'late')::pair, ROW('lo', '2000-01-01', 1)::part)",
		"ALTER TABLE rt DROP COLUMN y",
	} {
		run(sql)
	}
	queries := []string{
		"SELECT string_agg(concat_ws(';', id, v, va, d, r, k, m, ma), ',' ORDER BY id) FROM t WHERE id > 697 AND id <> 703 OR id = 1",
		"SELECT md5(string_agg(concat_ws(';', id, v, va, d, r, k, m, ma), ',' ORDER BY id)) FROM t",
		"SELECT string_agg(concat_ws(';', (v).a, ((v).p).e, (v).pa[1].n, (va[3]).b, (d).late, (r).z), ',' ORDER BY id) FROM t WHERE id IN (1, 2, 702, 704)",
		"SELECT string_agg(k::text || c, ',' ORDER BY k) FROM (SELECT k, count(*) c FROM t WHERE k IS NOT NULL GROUP BY k) s",
		"SELECT md5(string_agg(id::text, ',')) FROM (SELECT id FROM t ORDER BY v, id) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE k > '(lo,,3)'::part ORDER BY k DESC NULLS LAST, id LIMIT 5) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE va < (SELECT va FROM t WHERE id = 300) ORDER BY va, id LIMIT 5) s",
		"SELECT string_agg(id::text, ',') FROM t WHERE r = '(17,34)'::rt",
		"SELECT concat(count(*), max(length((d).b)), max(md5((d).b))) FROM t WHERE id > 702",
		"SELECT most_common_vals::text FROM pg_stats WHERE tablename = 't' AND attname = 'k'",
	}
	answers := func(who string, one func(sql string) string) (out []string) {
		for _, q := range queries {
			out = append(out, one(q))
		}
		t.Logf("%s:\n%s", who, strings.Join(out, "\n"))
		return out
	}
	onGoopg := func(q string) string { return queryScalar(t, g, q) }
	want := answers("goopg", onGoopg)
	compare := func(who string, one func(sql string) string) {
		t.Helper()
		for i, got := range answers(who, one) {
			if got != want[i] {
				t.Errorf("%s: %s\n got %s\nwant %s", who, queries[i], got, want[i])
			}
		}
	}
	run("ALTER ROLE postgres SET enable_seqscan = off")
	compare("goopg with indexes", onGoopg)
	if err := g.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	compare("goopg after a restart", onGoopg)
	run("DELETE FROM t WHERE id = 703") // PostgreSQL cannot follow goopg's TOAST pointers
	want = answers("goopg without a long value", onGoopg)
	if err := g.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}

	pg, err := pgcluster.OpenExisting("composite-stored-pg", pgcluster.Options{RepoRoot: repo, DataDir: dir, User: "postgres", StartupWait: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pg.Stop() }()
	if err := pg.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := pg.WaitReady(ctx, 60*time.Second); err != nil {
		t.Fatal(err)
	}
	onPG := func(q string) string { return strings.Join(pgQueryColumn(t, pg, q), "\n") }
	compare("PostgreSQL", onPG)
	onPG("ALTER TYPE pair DROP ATTRIBUTE pa")
	onPG("ALTER TABLE rt ADD COLUMN w text")
	onPG(`INSERT INTO t (id, v, va, r) VALUES (705, ROW(1, 'pg', ROW('high', NULL, 2), NULL, 2.5, 'x', '{1,2}', repeat('late ', 3000)),
		ARRAY[ROW(2, 'el', NULL, NULL, NULL, NULL, NULL, NULL)::pair], ROW(9, 10, 'w'))`)
	queries[2] = "SELECT string_agg(concat_ws(';', (v).a, ((v).p).e, md5((v).late), (va[1]).b, (r).w), ',' ORDER BY id) FROM t WHERE id IN (1, 2, 702, 704, 705)"
	queries[7] = "SELECT string_agg(id::text, ',' ORDER BY id) FROM t WHERE r IN ('(17,34,)'::rt, '(9,10,w)'::rt)"
	want = answers("PostgreSQL after its changes", onPG)
	if err := pg.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	compare("goopg after PostgreSQL", onGoopg)
	if err := g.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}

	features := filepath.Join(dir, "goopg_features")
	raw, err := os.ReadFile(features)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(features, []byte(strings.Replace(string(raw), "composite-tuples\n", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err == nil {
		t.Error("a directory with texts in the rows is not refused")
	} else if !strings.Contains(err.Error(), "database files are incompatible with server") {
		t.Errorf("refused with %v", err)
	}
}
