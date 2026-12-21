package testport

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestReindexSystemRebuildsCatalogIndexes pins M0095-0004n2e2: REINDEX SYSTEM
// rebuilds a non-mapped catalog index into a new relfilenode, as reindex_index
// → RelationSetNewRelfilenumber does (scripts/t/090_reindexdb.pl test 15
// expects pg_constraint_oid_index "relfilenode has changed"). The relation's
// pg_class row names the new file, the old file is gone after commit, catalog
// writes keep maintaining the rebuilt index, and the relfilenode survives a
// restart (initdb.ReloadCatalogRelFileNodes).
func TestReindexSystemRebuildsCatalogIndexes(t *testing.T) {
	c, err := cluster.New("reindex-system-catalog", cluster.Options{
		RepoRoot:     repoRoot(t),
		DataDir:      filepath.Join(t.TempDir(), "data"),
		StartupWait:  20 * time.Second,
		ShutdownWait: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx := context.Background()
	relfilenodeOf := func(relname string) string {
		rows, err := c.Query(ctx, "SELECT relfilenode FROM pg_class WHERE relname = '"+relname+"'")
		if err != nil || len(rows) != 1 {
			t.Fatalf("relfilenode query: %v %v", rows, err)
		}
		return rows[0][0]
	}
	relfilenode := func() string { return relfilenodeOf("pg_constraint_oid_index") }
	// pg_constraint's TOAST index is rebuilt with it (REINDEX_REL_PROCESS_TOAST,
	// test 15's second line). M0095-0004n2e3.
	toastIndex := func() string { return relfilenodeOf("pg_toast_2606_index") }
	if got := toastIndex(); got != "2833" {
		t.Fatalf("fresh pg_toast_2606_index relfilenode %s, want 2833", got)
	}
	if got := relfilenode(); got != "2667" {
		t.Fatalf("fresh pg_constraint_oid_index relfilenode %s, want 2667", got)
	}
	for _, sql := range []string{
		"CREATE TABLE rsc (a int PRIMARY KEY, b int CHECK (b > 0))",
		"REINDEX SYSTEM postgres",
		"CHECKPOINT",
	} {
		if err := runSQLSimple(t, c, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	moved := relfilenode()
	if moved == "2667" {
		t.Fatalf("REINDEX SYSTEM left pg_constraint_oid_index at relfilenode 2667")
	}
	movedToast := toastIndex()
	if movedToast == "2833" {
		t.Fatalf("REINDEX SYSTEM left pg_toast_2606_index at relfilenode 2833")
	}
	base := filepath.Join(c.DataDir(), "base", "5")
	if _, err := os.Stat(filepath.Join(base, "2667")); !os.IsNotExist(err) {
		t.Fatalf("old file base/5/2667 still present after commit (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(base, moved)); err != nil {
		t.Fatalf("new file base/5/%s missing: %v", moved, err)
	}
	if err := c.Restart(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	if got := relfilenode(); got != moved {
		t.Fatalf("after restart relfilenode %s, want %s", got, moved)
	}
	if got := toastIndex(); got != movedToast {
		t.Fatalf("after restart pg_toast_2606_index relfilenode %s, want %s", got, movedToast)
	}
	if err := runSQLSimple(t, c, "CREATE TABLE rsc2 (a int CHECK (a > 1), b int UNIQUE)"); err != nil {
		t.Fatalf("catalog write after the rebuild: %v", err)
	}
}
