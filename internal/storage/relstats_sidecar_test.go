package storage

import (
	"os"
	"path/filepath"
	"testing"
)

// TestGoopgRelStatsSidecarLivesOutsideBase pins M0149-0006b: the goopg
// relation-size sidecar (relation 9410) has no pg_class row, so it must not
// sit in base/<db>, where recovery/t/018's check_orphan_relfilenodes (and any
// PG tool comparing a database directory against pg_class) reports it. Its
// path is pg_goopg_relstats/<db>/9410 in every tablespace configuration;
// startup moves an older cluster's base/<db>/9410* files there; CREATE and
// DROP DATABASE copy and remove it with the database.
func TestGoopgRelStatsSidecarLivesOutsideBase(t *testing.T) {
	m := NewManager(ManagerConfig{DataDir: t.TempDir()})
	rel := RelFileNode{DBOid: 16384, RelOid: GoopgRelStatsRelOid, Fork: MainFork}
	if got := m.RelPath(rel); got != "pg_goopg_relstats/16384/9410" {
		t.Errorf("RelPath = %q", got)
	}
	if got := RelMainPath(RelFileNode{TblOid: 99999, DBOid: 16384, RelOid: GoopgRelStatsRelOid}); got != "pg_goopg_relstats/16384/9410" {
		t.Errorf("RelMainPath in a tablespace = %q", got)
	}
	if got := m.RelPath(RelFileNode{DBOid: 16384, RelOid: GoopgRelStatsRelOid, Fork: FSMFork}); got != "pg_goopg_relstats/16384/9410_fsm" {
		t.Errorf("fsm RelPath = %q", got)
	}
	if got := m.RelPath(RelFileNode{DBOid: 16384, RelOid: 16390, Fork: MainFork}); got != "base/16384/16390" {
		t.Errorf("ordinary RelPath = %q", got)
	}

	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	// An old cluster: db 5 has a sidecar with an fsm fork; db 7 has a stale
	// old file AND an already-migrated new one (the new one wins).
	write("base/5/9410", "old5")
	write("base/5/9410_fsm", "fsm5")
	write("base/5/94100", "not-a-sidecar")
	write("base/7/9410", "stale7")
	write("pg_goopg_relstats/7/9410", "new7")
	if err := MigrateGoopgRelStatsSidecar(dir); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{
		"pg_goopg_relstats/5/9410":     "old5",
		"pg_goopg_relstats/5/9410_fsm": "fsm5",
		"base/5/9410":                  "<missing>",
		"base/5/9410_fsm":              "<missing>",
		"base/5/94100":                 "not-a-sidecar",
		"base/7/9410":                  "<missing>",
		"pg_goopg_relstats/7/9410":     "new7",
	} {
		if got := read(rel); got != want {
			t.Errorf("after migration %s = %q, want %q", rel, got, want)
		}
	}

	if err := CopyGoopgRelStatsSidecar(dir, 5, 9); err != nil {
		t.Fatal(err)
	}
	if got := read("pg_goopg_relstats/9/9410_fsm"); got != "fsm5" {
		t.Errorf("copied fsm = %q", got)
	}
	if err := CopyGoopgRelStatsSidecar(dir, 12345, 10); err != nil {
		t.Errorf("copy from a database without a sidecar: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pg_goopg_relstats/10")); !os.IsNotExist(err) {
		t.Errorf("copy from a database without a sidecar created a directory: %v", err)
	}
	// movedb copies a database onto itself: the sidecar stays put.
	if err := CopyGoopgRelStatsSidecar(dir, 5, 5); err != nil {
		t.Fatal(err)
	}
	if got := read("pg_goopg_relstats/5/9410"); got != "old5" {
		t.Errorf("self-copy = %q", got)
	}
	// Drop redo of a movedb (old tablespace only): base/5 still exists.
	if err := RemoveGoopgRelStatsSidecarIfDatabaseGone(dir, 5); err != nil {
		t.Fatal(err)
	}
	if got := read("pg_goopg_relstats/5/9410"); got != "old5" {
		t.Errorf("sidecar removed while the database remains: %q", got)
	}
	write("pg_tblspc/16400/PG_18_202506291/9/x", "")
	if err := RemoveGoopgRelStatsSidecarIfDatabaseGone(dir, 9); err != nil {
		t.Fatal(err)
	}
	if got := read("pg_goopg_relstats/9/9410"); got != "old5" {
		t.Errorf("sidecar removed while the database remains in a tablespace: %q", got)
	}
	if err := os.RemoveAll(filepath.Join(dir, "pg_tblspc")); err != nil {
		t.Fatal(err)
	}
	if err := RemoveGoopgRelStatsSidecarIfDatabaseGone(dir, 9); err != nil {
		t.Fatal(err)
	}
	if got := read("pg_goopg_relstats/9/9410"); got != "<missing>" {
		t.Errorf("dropped database's sidecar = %q", got)
	}
	if err := CopyGoopgRelStatsSidecar(dir, 5, 9); err != nil {
		t.Fatal(err)
	}
	if err := RemoveGoopgRelStatsSidecar(dir, 9); err != nil {
		t.Fatal(err)
	}
	if got := read("pg_goopg_relstats/9/9410"); got != "<missing>" {
		t.Errorf("after remove = %q", got)
	}
}
