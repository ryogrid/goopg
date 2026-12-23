package testport

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestLogicalDecodingWalLevel: below wal_level logical the page image of a
// change record takes the place of its tuple, so a logical slot cannot be made
// (CheckLogicalDecodingRequirements). At logical the record has both: the first
// change of a page after a checkpoint is decoded like any other.
func TestLogicalDecodingWalLevel(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, level := range []string{"replica", "logical"} {
		g, err := cluster.New("wal-level-"+level, cluster.Options{RepoRoot: repo, DataDir: filepath.Join(t.TempDir(), "data"),
			StartupWait: 60 * time.Second, ShutdownWait: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.Init(); err != nil {
			t.Fatal(err)
		}
		if err := g.AppendPostgresqlConf("wal_level = " + level); err != nil {
			t.Fatal(err)
		}
		if err := g.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = g.Kill() }()
		create := "SELECT 1 FROM pg_create_logical_replication_slot('s', 'test_decoding')"
		if level == "replica" {
			err := runSQLSimple(t, g, create)
			if err == nil || !strings.Contains(err.Error(), `logical decoding requires "wal_level" >= "logical"`) {
				t.Errorf("wal_level replica: slot created, error %v", err)
			}
			continue
		}
		for _, s := range []string{"CREATE TABLE t (id int PRIMARY KEY, v int)", "INSERT INTO t VALUES (1, 1), (2, 2)", create} {
			if err := runSQLSimple(t, g, s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
		for _, tc := range [][2]string{
			{"INSERT INTO t VALUES (3, 3)", "INSERT: id[integer]:3 v[integer]:3"},
			{"UPDATE t SET v = 9 WHERE id = 1", "UPDATE: id[integer]:1 v[integer]:9"},
			{"UPDATE t SET id = 5 WHERE id = 2", "UPDATE: old-key: id[integer]:2 new-tuple: id[integer]:5 v[integer]:2"},
			{"DELETE FROM t WHERE id = 3", "DELETE: id[integer]:3"},
		} {
			if err := g.Checkpoint(); err != nil {
				t.Fatal(err)
			}
			if err := runSQLSimple(t, g, tc[0]); err != nil {
				t.Fatalf("%s: %v", tc[0], err)
			}
			got := coldStartScalar(t, ctx, g, "SELECT string_agg(data, ';') FROM pg_logical_slot_get_changes('s', NULL, NULL, 'include-xids', '0') WHERE data LIKE 'table%'")
			if want := "table public.t: " + tc[1]; got != want {
				t.Errorf("%s: decoded %q, want %q", tc[0], got, want)
			}
		}
		// RestoreSlotFromDisk: with the slot the server does not start below
		// logical, or the slot would leave out what is written then.
		if err := g.Stop(cluster.ShutdownFast); err != nil {
			t.Fatal(err)
		}
		if err := g.AppendPostgresqlConf("wal_level = replica"); err != nil {
			t.Fatal(err)
		}
		if err := g.Start(); err == nil {
			t.Error("started at wal_level replica with a logical slot")
		}
	}
}
