package testport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// A PostgreSQL standby of goopg reads values out of line, of the base backup and of the
// WAL: the pointer after a short value has no padding (P18-101), and the chunks, their
// index and the compression are PostgreSQL's.
func TestE2E_PGStandbyReadsToastedValues(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the standby test in short mode")
	}
	repo := repoRoot(t)
	pgcluster.Available(t, filepath.Join(repo, "postgres", "local_install", "bin"))
	pgBasebackup := clientToolBin(t, "pg_basebackup")
	if pgBasebackup == "" {
		t.Skip("pg_basebackup not found")
	}
	dir := t.TempDir()
	primary, err := cluster.New("toast-primary", cluster.Options{RepoRoot: repo, DataDir: filepath.Join(dir, "goopg"),
		StartupWait: 45 * time.Second, ShutdownWait: 10 * time.Second, SyncInit: true, SyncRuntime: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = primary.Stop(cluster.ShutdownImmediate) }()
	if err := primary.Init(); err != nil {
		t.Fatal(err)
	}
	if err := primary.Start(); err != nil {
		t.Fatal(err)
	}
	run := func(sql string) {
		t.Helper()
		if err := runSQLSimple(t, primary, sql); err != nil {
			t.Fatalf("%.80s: %v", sql, err)
		}
	}
	// jsonb is left out: goopg stores it as text (P18-203).
	// out: chunks as they are; packed: compressed chunks; inl: compressed in the row.
	run(`CREATE TABLE v (id int PRIMARY KEY, short text, out text, packed text, inl text, arr int[], b bytea);
		ALTER TABLE v ALTER out SET STORAGE EXTERNAL`)
	insert := func(from, to int) {
		t.Helper()
		run(fmt.Sprintf(`INSERT INTO v SELECT g, repeat('s', g %% 7),
			(SELECT string_agg(md5((g * 1000 + i)::text), '') FROM generate_series(1, 60 + g) i),
			(SELECT string_agg(md5((g * 1000 + i)::text) || repeat('x', 50), '') FROM generate_series(1, 300) i),
			repeat('inline' || g, 500),
			(SELECT array_agg(g * i * 7919) FROM generate_series(1, 3000) i),
			convert_to((SELECT string_agg(md5((g - i)::text), '') FROM generate_series(1, 200) i), 'UTF8')
			FROM generate_series(%d, %d) g`, from, to))
	}
	insert(1, 20)

	const slot = "toast_standby"
	run(fmt.Sprintf("SELECT pg_create_physical_replication_slot('%s')", slot))
	standbyDir := filepath.Join(dir, "pg")
	t.Cleanup(func() {
		if log, err := os.ReadFile(filepath.Join(dir, "pg.log")); err == nil && t.Failed() {
			t.Logf("log of the standby:\n%s", log)
		}
	})
	runGoopgBasebackupToPGSlot(t, repo, pgBasebackup, primary, standbyDir, slot, false)
	configurePGStandbyFromGoopgBackup(t, standbyDir, primaryConninfoForPGStandby(primary, slot), slot)
	standby, err := pgcluster.OpenExisting("toast-standby", pgcluster.Options{RepoRoot: repo, DataDir: standbyDir, StartupWait: 45 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = standby.Stop() }()
	if err := standby.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := standby.WaitReady(ctx, 90*time.Second); err != nil {
		t.Fatal(err)
	}

	insert(21, 40)
	run("UPDATE v SET short = short || '+' WHERE id % 3 = 0") // the pointers are copied
	run("UPDATE v SET out = out || 'more', arr = arr || 1 WHERE id % 5 = 0")
	run("DELETE FROM v WHERE id % 11 = 0")
	run("CREATE TABLE done (a int)")
	run("INSERT INTO done VALUES (1)")
	waitForPGCount(t, standby, "SELECT count(*) FROM pg_class c WHERE relname = 'done' AND pg_relation_size(c.oid) > 0", 1, 60*time.Second)
	waitForPGCount(t, standby, "SELECT count(*) FROM done", 1, 60*time.Second)

	const q = `SELECT count(*) || ' ' || sum(length(out) + length(packed) + length(inl) + octet_length(b) + cardinality(arr)) || ' ' ||
		md5(string_agg(concat_ws('|', id, short, md5(out), md5(packed), md5(inl), md5(arr::text), md5(b)), ';' ORDER BY id)) FROM v`
	want, got := goopgScalar(t, primary, q), pgScalar(t, standby, q)
	if got != want || want == "" {
		t.Errorf("the standby reads %q, the primary %q", got, want)
	}
	const slice = "SELECT string_agg(substr(out, 1990, 20), ',' ORDER BY id) FROM v"
	if want, got := goopgScalar(t, primary, slice), pgScalar(t, standby, slice); got != want {
		t.Errorf("substr on the standby: %q, on the primary: %q", got, want)
	}
	if n := pgScalar(t, standby, "SELECT pg_relation_size(reltoastrelid) > 100000 FROM pg_class WHERE relname = 'v'"); n != "t" {
		t.Errorf("the TOAST table is larger than 100000 bytes: %s", n)
	}
}
