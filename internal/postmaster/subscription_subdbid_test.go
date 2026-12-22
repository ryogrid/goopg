package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestSubscriptionRowsSubdbid: the per-connection pg_subscription rows carry
// the creating database's oid in subdbid (sibling of the initdb fallback
// view). M0095-0004b5.
func TestSubscriptionRowsSubdbid(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscriptionAsOwner("s", "host=x", []string{"p"}, "", false, 10, 16385); err != nil {
		t.Fatal(err)
	}
	rows := subscriptionRowsForDBOid(ps, 16385)
	if len(rows) != 1 || rows[0][1] != "16385" {
		t.Fatalf("rows = %v, want one row with subdbid 16385", rows)
	}
}
