package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ToastValues compares a script about out-of-line values with the
// output of PostgreSQL 18.3.
func TestPort_ToastValues(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "toast", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	compareScript(t, n.ConnStr(), "toast_values")
}
