package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CurrentSchemaCreatesTempNamespace pins regress temp.sql's case:
// with search_path = pg_temp, current_schema() creates the pending temporary
// namespace and returns its name (namespace.c fetch_search_path →
// AccessTempTableNamespace), and the access marks the transaction so a later
// PREPARE TRANSACTION is refused. M0149-0134 found an empty result; owner work
// fixed it. Expected values are PG 18.3's.
func TestPort_CurrentSchemaCreatesTempNamespace(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.Start()
	if got := p.SafePSQL("postgres", "SET search_path TO 'pg_temp'; SELECT current_schema() ~ '^pg_temp_'"); got != "t" {
		t.Fatalf("current_schema() under search_path pg_temp: %q, want t", got)
	}
	_, stderr, _ := p.PSQLExit("postgres", "SET search_path TO 'pg_temp'; BEGIN; SELECT current_schema(); PREPARE TRANSACTION 'tx1';")
	if !strings.Contains(stderr, "cannot PREPARE a transaction that has operated on temporary objects") {
		t.Errorf("PREPARE TRANSACTION after current_schema(): stderr %q, want PG's refusal", stderr)
	}
}
