package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PubSubOwnerColumnsAreOid pins pg_subscription.subowner and
// pg_publication.pubowner as oid columns holding the owner's role oid, so
// pg_get_userbyid names the owner (psql's \dRs / \dRp read them that way).
// M0150-0005 found both typed text and pg_get_userbyid answering
// "unknown (OID=0)"; owner work fixed it.
func TestPort_PubSubOwnerColumnsAreOid(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.AppendConf("wal_level = logical")
	p.Start()
	p.SafePSQL("postgres", "CREATE PUBLICATION pub1")
	p.SafePSQL("postgres", "CREATE SUBSCRIPTION sub1 CONNECTION 'dbname=postgres' PUBLICATION pub1 WITH (connect = false)")
	for _, c := range []struct{ q, want string }{
		{"SELECT pg_typeof(pubowner)::text, pg_get_userbyid(pubowner) = current_user FROM pg_publication WHERE pubname = 'pub1'", "oid|t"},
		{"SELECT pg_typeof(subowner)::text, pg_get_userbyid(subowner) = current_user FROM pg_subscription WHERE subname = 'sub1'", "oid|t"},
	} {
		if got := p.SafePSQL("postgres", c.q); got != c.want {
			t.Errorf("%s: got %q, want %q", c.q, got, c.want)
		}
	}
}
