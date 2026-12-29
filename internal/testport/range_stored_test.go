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

// TestPort_RangeStoredAsPostgres: as TestPort_CompositeStoredAsPostgres, for range and
// multirange types. A directory of a version that stored texts is refused.
func TestPort_RangeStoredAsPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts four servers")
	}
	repo := repoRoot(t)
	pgcluster.Available(t, filepath.Join(repo, "postgres", "local_install", "bin"))
	dir := filepath.Join(t.TempDir(), "data")
	g, err := cluster.New("range-stored", cluster.Options{RepoRoot: repo, DataDir: dir,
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
		"CREATE TYPE en AS ENUM ('lo', 'mid', 'hi')",
		"CREATE TYPE enr AS RANGE (subtype = en)",
		"CREATE TYPE pair AS (a int, b text)",
		"CREATE TYPE pr AS RANGE (subtype = pair)",
		"CREATE TYPE fr AS RANGE (subtype = float8)",
		"CREATE TYPE tr AS RANGE (subtype = text)",
		"CREATE TYPE ho AS (i int4range, m tsmultirange, e enr[])",
		"CREATE DOMAIN d4 AS int4range",
		"CREATE TABLE t (id int, i4 int4range, i8 int8range, n numrange, ts tsrange, d daterange, f fr, tx tr, e enr, p pr, h ho, d4 d4, m4 int4multirange, me enr_multirange, mt tstzmultirange, a4 int4range[], ats tsrange[])",
		`INSERT INTO t SELECT i, int4range(i % 9, i % 9 + i % 4), int8range(i, NULL), numrange(i / 3.0, i, '[]'), tsrange('2024-01-01', '2024-01-01'::timestamp + i * interval '1 hour'),
			daterange('2024-02-29', NULL, '(]'), fr(i / 8.0, i), tr('a' || i, 'b'), enr('lo', (ARRAY['mid','hi'])[i % 2 + 1]::en, '[]'), pr(ROW(i, 'x')::pair, ROW(i + 1, NULL)::pair),
			ROW(int4range(1, i + 1), tsmultirange(tsrange('2024-01-01', NULL)), ARRAY[enr('mid', 'mid', '[]'), NULL]), int4range(i, i + 2),
			int4multirange(int4range(i, i + 1), int4range(i + 3, i + 5), int4range(i + 7, i + 8), int4range(i + 10, i + 12), int4range(i + 20, i + 21), int4range(i + 30, NULL)),
			enr_multirange(enr('lo', 'mid'), enr('hi', NULL)), tstzmultirange(tstzrange(NULL, '2024-01-01 00:00+00')), ARRAY[int4range(i, i + 1), NULL, 'empty'], ARRAY[tsrange('2024-01-01', NULL)]
			FROM generate_series(1, 500) i`,
		"INSERT INTO t (id) VALUES (501)",
		"INSERT INTO t VALUES (502, 'empty', 'empty', 'empty', 'empty', 'empty', 'empty', 'empty', 'empty', 'empty', NULL, 'empty', '{}', '{}', '{}', '{}', '{}')",
		"CREATE INDEX t_i4 ON t (i4, id)",
		"CREATE INDEX t_n ON t (n DESC)",
		"CREATE INDEX t_e ON t (e, id)",
		"CREATE INDEX t_p ON t (p)",
		"CREATE INDEX t_m4 ON t (m4)",
		"CREATE INDEX t_a4 ON t (a4)",
		"ALTER TABLE t ADD COLUMN late enr DEFAULT '[lo,hi)', ADD COLUMN lm int8multirange DEFAULT '{[1,2],[5,6]}'",
		"ALTER TABLE t ALTER late DROP DEFAULT, ALTER lm DROP DEFAULT", // PostgreSQL cannot read goopg's expressions
		"ANALYZE t",
		"ALTER TYPE en RENAME VALUE 'mid' TO 'middle'",
	} {
		run(sql)
	}
	queries := []string{
		"SELECT string_agg(t::text, ',' ORDER BY id) FROM t WHERE id > 498 OR id = 1",
		"SELECT md5(string_agg(t::text, ',' ORDER BY id)) FROM t",
		"SELECT string_agg(concat_ws(';', lower(i4), upper(n), lower(p), upper(e), (h).e[1], a4[1], range_merge(m4)), ',' ORDER BY id) FROM t WHERE id IN (1, 2, 500, 502)",
		"SELECT string_agg(i4::text || c, ',' ORDER BY i4) FROM (SELECT i4, count(*) c FROM t WHERE i4 IS NOT NULL GROUP BY i4) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE i4 >= '[8,9)' ORDER BY i4, id LIMIT 9) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE n < '[3,9]' ORDER BY n DESC LIMIT 9) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE e = '[lo,middle]' ORDER BY e, id LIMIT 9) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE p > '[\"(9,x)\",\"(10,)\")' ORDER BY p LIMIT 9) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE m4 < '{[7,)}' ORDER BY m4 LIMIT 9) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t ORDER BY a4 LIMIT 9) s",
		"SELECT string_agg(concat_ws(';', attname, null_frac, avg_width, n_distinct), ',' ORDER BY attname) FROM pg_stats WHERE tablename = 't' AND attname IN ('i4', 'n', 'p', 'm4', 'me')",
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
	if err := g.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}

	pg, err := pgcluster.OpenExisting("range-stored-pg", pgcluster.Options{RepoRoot: repo, DataDir: dir, User: "postgres", StartupWait: 60 * time.Second})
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
	onPG(`INSERT INTO t (id, i4, e, m4, p, h, late, tx) VALUES (503, '[8,9)', '[lo,middle]', '{(,5),[7,)}', '["(1,z)",)', ROW('[1,1]', '{}', NULL), 'empty', tr(repeat('a', 3000), 'b'))`)
	onPG("ALTER TYPE en RENAME VALUE 'middle' TO 'mid'")
	queries[6] = strings.Replace(queries[6], "middle", "mid", 1)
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
	if err := os.WriteFile(features, []byte(strings.Replace(string(raw), "range-bounds\n", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err == nil {
		t.Error("a directory with texts in the rows is not refused")
	} else if !strings.Contains(err.Error(), "database files are incompatible with server") {
		t.Errorf("refused with %v", err)
	}
}
