package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ReplicaIdentityRollback pins a rolled-back ALTER TABLE … REPLICA
// IDENTITY: the table keeps its previous identity (pg_class.relreplident) and
// the index keeps pg_index.indisreplident, as PG's transactional catalog
// update does. M0149-0121 found the new value in effect until a restart;
// owner work fixed it.
func TestPort_ReplicaIdentityRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.Start()
	p.SafePSQL("postgres", "CREATE TABLE u (a int PRIMARY KEY); ALTER TABLE u REPLICA IDENTITY USING INDEX u_pkey")
	const q = "SELECT c.relreplident, i.indisreplident FROM pg_class c JOIN pg_index i ON i.indrelid = c.oid WHERE c.relname = 'u'"
	if got := p.SafePSQL("postgres", q); got != "i|t" {
		t.Fatalf("before: %q, want i|t", got)
	}
	p.SafePSQL("postgres", "BEGIN; ALTER TABLE u REPLICA IDENTITY FULL; ROLLBACK;")
	if got := p.SafePSQL("postgres", q); got != "i|t" {
		t.Errorf("after a rolled-back REPLICA IDENTITY FULL: %q, want PG's i|t", got)
	}
	p.SafePSQL("postgres", "BEGIN; ALTER TABLE u REPLICA IDENTITY DEFAULT; ROLLBACK;")
	if got := p.SafePSQL("postgres", q); got != "i|t" {
		t.Errorf("after a rolled-back REPLICA IDENTITY DEFAULT: %q, want PG's i|t", got)
	}
}
