package parser

import "testing"

// TestParsePubSubQuotedNames: publication and subscription names are gram.y's
// ColId, so a quoted identifier keeps its spelling and case and a bare one is
// folded. pg_createsubscriber sends every name through PQescapeIdentifier
// (`CREATE PUBLICATION "pub1" FOR ALL TABLES`). M0095-0004b4.
func TestParsePubSubQuotedNames(t *testing.T) {
	parse := func(sql string) Stmt {
		t.Helper()
		stmts, err := Parse(sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", sql, err)
		}
		return stmts[0]
	}
	if s := parse(`CREATE PUBLICATION "pub1" FOR ALL TABLES`).(*CreatePublicationStmt); s.Name != "pub1" {
		t.Errorf("CREATE PUBLICATION name %q", s.Name)
	}
	if s := parse(`CREATE PUBLICATION "My Pub" FOR ALL TABLES`).(*CreatePublicationStmt); s.Name != "My Pub" {
		t.Errorf("quoted mixed-case name %q", s.Name)
	}
	if s := parse(`CREATE PUBLICATION MyPub`).(*CreatePublicationStmt); s.Name != "mypub" {
		t.Errorf("bare name %q, want folded", s.Name)
	}
	sub := parse(`CREATE SUBSCRIPTION "Sub 1" CONNECTION 'dbname=x' PUBLICATION "pub1", p2 WITH (enabled = false)`).(*CreateSubscriptionStmt)
	if sub.Name != "Sub 1" || len(sub.Publications) != 2 || sub.Publications[0] != "pub1" || sub.Publications[1] != "p2" {
		t.Errorf("CREATE SUBSCRIPTION = %q %v", sub.Name, sub.Publications)
	}
	alt := parse(`ALTER SUBSCRIPTION "Sub 1" SET PUBLICATION "pub1"`).(*AlterSubscriptionPublicationsStmt)
	if alt.Name != "Sub 1" || len(alt.Publications) != 1 || alt.Publications[0] != "pub1" {
		t.Errorf("ALTER SUBSCRIPTION = %q %v", alt.Name, alt.Publications)
	}
	if s := parse(`ALTER PUBLICATION "pub1" OWNER TO r`).(*AlterPublicationOwnerStmt); s.Name != "pub1" {
		t.Errorf("ALTER PUBLICATION name %q", s.Name)
	}
	if _, err := Parse(`CREATE PUBLICATION select`); err == nil {
		t.Error("reserved keyword accepted as a publication name")
	}
}
