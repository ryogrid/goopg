package executor

import (
	"strings"
	"testing"
)

// TestReindexSystemConcurrentlyIsRefused pins M0095-0004n3:
// ReindexMultipleTables refuses REINDEX SYSTEM CONCURRENTLY with 0A000
// "cannot reindex system catalogs concurrently" (indexcmds.c); goopg used to
// skip it silently, so `reindexdb --concurrently --system` succeeded
// (scripts/t/090_reindexdb.pl test 37).
func TestReindexSystemConcurrentlyIsRefused(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	err := runDDL(t, ctx, "REINDEX SYSTEM CONCURRENTLY postgres")
	ee, ok := err.(*ExecError)
	if !ok || ee.Code != "0A000" || !strings.Contains(ee.Message, "cannot reindex system catalogs concurrently") {
		t.Fatalf("REINDEX SYSTEM CONCURRENTLY: got %v, want 0A000 cannot reindex system catalogs concurrently", err)
	}
}
