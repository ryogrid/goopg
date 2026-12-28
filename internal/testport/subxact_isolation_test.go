package testport

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testport/framework"
	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_SubxactIsolation is about the rows of a transaction with subtransactions,
// seen and changed by others. isolationtester made the expected output with
// PostgreSQL 18.
func TestPort_SubxactIsolation(t *testing.T) {
	c := newCluster(t, "subxact_isolation")
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendPostgresqlConf("max_prepared_transactions = 5"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	runner := &framework.IsolationRunner{DSN: buildDSNForDB(t, c, "postgres")}
	for _, spec := range []string{"subxact_visibility", "subxact_writers", "subxact_serializable", "unique_savepoint"} {
		t.Run(spec, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if r := runner.RunAndCompare(ctx, repoRoot(t), "internal/testport/testdata/isolation/specs/"+spec+".spec"); r.Status != "pass" {
				t.Errorf("%s:\n%s", r.Status, r.Diff)
			}
		})
	}
}
