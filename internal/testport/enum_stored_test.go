package testport

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// TestPort_EnumStoredAsPostgres: goopg after a restart and PostgreSQL 18.3 on the
// same data directory give the same answers from rows, arrays, indexes, missing
// values and statistics of an enum type that was changed, and goopg reads what
// PostgreSQL then writes. A directory of a version that stored labels is refused.
func TestPort_EnumStoredAsPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("starts four servers")
	}
	repo := repoRoot(t)
	pgcluster.Available(t, filepath.Join(repo, "postgres", "local_install", "bin"))
	dir := filepath.Join(t.TempDir(), "data")
	g, err := cluster.New("enum-stored", cluster.Options{RepoRoot: repo, DataDir: dir,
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
		"CREATE TYPE en AS ENUM ('a', 'b', 'c')",
		"CREATE TYPE gone AS ENUM ('x', 'y')",
		"CREATE TABLE t (id int, x gone, v en, xa gone[], va en[], n int)",
		"INSERT INTO t SELECT i, 'y', (ARRAY['a','b','c'])[i % 3 + 1]::en, '{x,y}', ARRAY['b', NULL, 'c']::en[], i FROM generate_series(1, 900) i",
		"CREATE INDEX t_v ON t (v)",
		"CREATE INDEX t_vd ON t (v DESC NULLS FIRST, id)",
		"CREATE INDEX t_va ON t (va, id)",
		"CREATE UNIQUE INDEX t_e ON t (coalesce(v, 'b'), id)",
		"ALTER TYPE en ADD VALUE 'before' BEFORE 'b'",
		"ALTER TYPE en ADD VALUE 'after' AFTER 'b'",
		"INSERT INTO t VALUES (901, 'x', 'before', NULL, '{before}', 901), (902, NULL, 'after', NULL, '{after,a}', 902), (903, 'x', NULL, NULL, NULL, 903)",
		"ALTER TABLE t ADD COLUMN d en DEFAULT 'b', ADD COLUMN da en[] DEFAULT '{a,b}'",
		"ANALYZE t",
		"ALTER TYPE en RENAME VALUE 'b' TO 'bb'",
		"ALTER TABLE t DROP COLUMN x, DROP COLUMN xa",
		"DROP TYPE gone",
		"INSERT INTO t (id, v) VALUES (904, 'bb')",
	} {
		run(sql)
	}
	queries := []string{
		"SELECT string_agg(concat(id, v, va, n, d, da), ',' ORDER BY id) FROM t WHERE id > 896",
		"SELECT string_agg(v || ' ' || c, ',' ORDER BY v) FROM (SELECT v, count(*) c FROM t WHERE v IS NOT NULL GROUP BY v) s",
		"SELECT string_agg(v::text, ',') FROM (SELECT v FROM t WHERE v > 'a' AND v < 'c' ORDER BY v LIMIT 3) s",
		"SELECT string_agg(concat(v, id), ',') FROM (SELECT v, id FROM t WHERE v >= 'before' ORDER BY v DESC, id LIMIT 4) s",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE v < 'bb' AND v > 'a' ORDER BY v, id) s",
		"SELECT count(*) FROM t WHERE va = '{bb,NULL,c}'",
		"SELECT string_agg(id::text, ',') FROM (SELECT id FROM t WHERE va > '{bb,NULL,c}' ORDER BY va, id) s",
		"SELECT count(*) FROM t WHERE coalesce(v, 'bb') = 'bb'",
		"SELECT concat(min(v), max(v), min(va), max(va)) FROM t",
		"SELECT concat(most_common_vals, histogram_bounds) FROM pg_stats WHERE tablename = 't' AND attname = 'v'",
	}
	answers := func(who string, one func(sql string) string) (out []string) {
		for _, q := range queries {
			out = append(out, one(q))
		}
		t.Logf("%s:\n%s", who, strings.Join(out, "\n"))
		return out
	}
	const noSeqscan = "ALTER ROLE postgres SET enable_seqscan = off"
	want := answers("goopg", func(q string) string { return queryScalar(t, g, q) })
	compare := func(who string, one func(sql string) string) {
		t.Helper()
		for i, got := range answers(who, one) {
			if got != want[i] {
				t.Errorf("%s: %s\n got %s\nwant %s", who, queries[i], got, want[i])
			}
		}
	}
	run(noSeqscan)
	run("CREATE INDEX t_x ON t (coalesce(v, 'c') enum_ops, (ARRAY[v]) array_ops, (ARRAY[n]))")
	const indexes = "SELECT string_agg(pg_get_indexdef(indexrelid) || indclass::text, E'\\n' ORDER BY indexrelid) FROM pg_index WHERE indrelid = 't'::regclass"
	defs := queryScalar(t, g, indexes)
	if strings.Contains(defs, "_ops") {
		t.Errorf("default operator classes are shown:\n%s", defs)
	}
	compare("goopg with indexes", func(q string) string { return queryScalar(t, g, q) })
	if err := g.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	compare("goopg after a restart", func(q string) string { return queryScalar(t, g, q) })
	if got := queryScalar(t, g, indexes); got != defs {
		t.Errorf("indexes after a restart:\n%s\nbefore:\n%s", got, defs)
	}
	// PostgreSQL cannot read the expressions that goopg stores.
	run("DROP INDEX t_e")
	run("DROP INDEX t_x")
	run("ALTER TABLE t ALTER d DROP DEFAULT, ALTER da DROP DEFAULT")
	if err := g.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}

	pg, err := pgcluster.OpenExisting("enum-stored-pg", pgcluster.Options{RepoRoot: repo, DataDir: dir, User: "postgres", StartupWait: 60 * time.Second})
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
	if got := onPG("SELECT string_agg(relname || ' ' || relhasindex, ',') FROM pg_class WHERE relname = 't'"); got != "t true" {
		t.Errorf("PostgreSQL does not use the indexes: %s", got)
	}
	onPG("ALTER TYPE en RENAME VALUE 'after' TO 'last'")
	onPG("INSERT INTO t (id, v, va) VALUES (905, 'last', '{last,before}')")
	want = answers("PostgreSQL after its changes", onPG)
	if err := pg.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	compare("goopg after PostgreSQL", func(q string) string { return queryScalar(t, g, q) })
	if err := g.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}

	features := filepath.Join(dir, "goopg_features")
	raw, err := os.ReadFile(features)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(features, []byte(strings.Replace(string(raw), "enum-oids\n", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(); err == nil {
		t.Error("a directory with labels in the rows is not refused")
	} else if !strings.Contains(err.Error(), "database files are incompatible with server") {
		t.Errorf("refused with %v", err)
	}
}

// TestPort_EnumLabelsOfOthers: a statement that waited reads rows and index entries
// with labels that were added after it began. PostgreSQL gives the same with
// GOOPG_FK_DSN.
func TestPort_EnumLabelsOfOthers(t *testing.T) {
	dsn := os.Getenv("GOOPG_FK_DSN")
	if dsn == "" {
		c := newCluster(t, "enum_others")
		mustInitStart(t, c)
		t.Cleanup(func() { _ = c.Stop(cluster.ShutdownImmediate) })
		dsn = buildDSNForDB(t, c, "postgres")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct{ name, steps, want, log string }{
		{"update", `
			2: begin
			2: update t set n = 5 where id = 1
			1: with u as (update t set n = n + 1 where id = 1 returning v, va, v > 'a' as x) insert into log select concat(v, va, x) from u
			3: alter type en add value 'n' before 'b'
			2: update t set v = 'n', va = '{n,a}' where id = 1
			2: commit
			1: insert into log select concat(n, v) from t where v = 'n'`, "1 waits", "6n n{n,a}t"},
		{"the condition is checked again", `
			2: begin
			2: update t set n = 5 where id = 2
			1: with u as (update t set n = n + 1 where v > 'a' and va < '{c}' returning id, v) insert into log select concat(id, v) from u
			3: alter type en add value 'n' before 'b'
			3: alter type en add value 'm' after 'c'
			2: update t set v = 'n', va = '{n}' where id = 2
			2: commit`, "1 waits", "2n 3c"},
		{"unique", `
			2: begin
			2: insert into t values (7, 'a', '{a}', 0)
			1: insert into t values (7, 'b', '{b}', 0) on conflict (id) do update set n = 9
			3: alter type en add value 'n' before 'b'
			2: update t set v = 'n' where id = 7
			2: commit
			1: insert into log select concat(v, n) from t where id = 7
			2: begin
			2: insert into u values ('n')
			1: insert into u values ('b'), ('n'), ('a')
			2: commit
			1: insert into u values ('b'), ('a')
			1: insert into log select string_agg(v::text, ',' order by v) from u where v >= 'a'`,
			`1 waits 1 waits 1: 23505 duplicate key value violates unique constraint "u_pkey"`, "a,n,b n9"},
		{"new numbers", `
			1: begin isolation level repeatable read
			1: insert into log select count(*)::text from t where v > 'a'
			3: do $$ begin for i in 1..40 loop execute format('alter type en add value %L before %L', 'x' || i, 'b'); end loop; end $$
			3: insert into u select unnest(enum_range(null::en))
			3: insert into t select 100 + row_number() over (), v, array[v], 0 from u
			1: insert into log select count(*)::text || max(v) from t where v > 'a'
			1: commit
			1: insert into log select string_agg(v::text, '' order by v) from u where v < 'b' and v > 'x37'
			1: insert into log select concat(count(*), min(v), max(v)) from t where va > '{x1}'`, "", "2 2c 42x2c x38x39x40"},
	} {
		t.Run(strings.ReplaceAll(tc.name, " ", "_"), func(t *testing.T) {
			if _, err := db.Exec(`drop table if exists t, u, log; drop type if exists en;
				create type en as enum ('a', 'b', 'c');
				create table log (s text);
				create table u (v en primary key);
				create table t (id int primary key, v en, va en[], n int);
				create index on t (v); create index on t (va);
				insert into t values (1, 'a', '{a}', 0), (2, 'b', '{b}', 0), (3, 'c', '{a,c}', 0)`); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(strings.Fields(runLockSteps(t, db, tc.steps)), " "); got != tc.want {
				t.Errorf("got %s\nwant %s", got, tc.want)
			}
			var log string
			if err := db.QueryRow(`select string_agg(s, ' ' order by s collate "C") from log`).Scan(&log); err != nil {
				t.Fatal(err)
			}
			if log != tc.log {
				t.Errorf("rows %s\nwant %s", log, tc.log)
			}
		})
	}
}
