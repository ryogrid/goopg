package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_NewDatabaseHasPlpgsql pins that a database made by CREATE DATABASE
// has plpgsql installed: PG copies template1, so pg_extension lists plpgsql
// 1.0 and pg_available_extensions.installed_version is set, also after a
// restart. M0149-0137 found pg_extension empty there; owner work fixed it.
func TestPort_NewDatabaseHasPlpgsql(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.Start()
	p.SafePSQL("postgres", "CREATE DATABASE d1")
	const q = "SELECT e.extname || ' ' || e.extversion || ' ' || a.installed_version FROM pg_extension e JOIN pg_available_extensions a ON a.name = e.extname WHERE e.extname = 'plpgsql'"
	if got := p.SafePSQL("d1", q); got != "plpgsql 1.0 1.0" {
		t.Fatalf("plpgsql in a new database: %q, want plpgsql 1.0 1.0", got)
	}
	p.Restart()
	if got := p.SafePSQL("d1", q); got != "plpgsql 1.0 1.0" {
		t.Errorf("after restart: %q, want plpgsql 1.0 1.0", got)
	}
}
