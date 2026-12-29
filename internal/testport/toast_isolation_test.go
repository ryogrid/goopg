package testport

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testport/framework"
	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_ToastIsolation counts the chunks that concurrent changes leave.
// isolationtester made the expected output with PostgreSQL 18.
func TestPort_ToastIsolation(t *testing.T) {
	c := newCluster(t, "toast_isolation")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	runner := &framework.IsolationRunner{DSN: buildDSNForDB(t, c, "postgres")}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if r := runner.RunAndCompare(ctx, repoRoot(t), "internal/testport/testdata/isolation/specs/toast_versions.spec"); r.Status != "pass" {
		t.Errorf("%s:\n%s", r.Status, r.Diff)
	}
}
