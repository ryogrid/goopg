package initdb

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// TestPgSubscriptionSubdbidIsCreatingDatabase: subdbid is the pg_database.oid
// of the database CREATE SUBSCRIPTION ran in (MyDatabaseId), not always the
// postgres database's 5. pg_createsubscriber looks its subscription up with
// `pg_subscription s JOIN pg_database d ON s.subdbid = d.oid WHERE
// d.datname = <target db>`. M0095-0004b5.
func TestPgSubscriptionSubdbidIsCreatingDatabase(t *testing.T) {
	cat := catalog.NewInMemory()
	ps := catalog.NewPubSub()
	if err := registerSubscriptionViews(cat, ps); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.CreateSubscriptionAsOwner("in_postgres", "host=x", []string{"p"}, "", false, 10, catalog.DefaultDBOid); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.CreateSubscriptionAsOwner("in_db2", "host=x", []string{"p"}, "", false, 10, 16385); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_subscription"})
	if !ok {
		t.Fatal("pg_subscription view not registered")
	}
	got := map[string]string{}
	for _, r := range tbl.VirtualRows() {
		got[r[3]] = r[1]
	}
	if got["in_postgres"] != "5" || got["in_db2"] != "16385" {
		t.Fatalf("subdbid by subscription = %v, want in_postgres=5 in_db2=16385", got)
	}
}
