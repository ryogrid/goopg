package parser

import "testing"

// TestParseAlterSubscriptionConnection pins gram.y's `ALTER SUBSCRIPTION name
// CONNECTION Sconst`. It used to parse as a no-op, so the client was told
// the command had worked. M0149-0080d.
func TestParseAlterSubscriptionConnection(t *testing.T) {
	const sql = "ALTER SUBSCRIPTION s CONNECTION 'host=h options=''-c log_statement_stats=on'''"
	stmts, err := Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := stmts[0].(*AlterSubscriptionConnectionStmt)
	if !ok {
		t.Fatalf("stmt type = %T, want *AlterSubscriptionConnectionStmt", stmts[0])
	}
	if s.Name != "s" || s.Conninfo != "host=h options='-c log_statement_stats=on'" {
		t.Errorf("Name=%q Conninfo=%q", s.Name, s.Conninfo)
	}
	if _, err := Parse("ALTER SUBSCRIPTION s CONNECTION"); err == nil {
		t.Error("CONNECTION without a string was accepted")
	}
}
