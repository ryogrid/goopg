package parser

import "testing"

// TestParseAlterSubscriptionSkip pins gram.y's `ALTER SUBSCRIPTION name SKIP
// definition` (ALTER_SUBSCRIPTION_SKIP): the definition list reaches the
// executor as options, lsn = 'X/Y' and lsn = NONE alike. M0149-0071b.
func TestParseAlterSubscriptionSkip(t *testing.T) {
	for sql, want := range map[string]string{
		"ALTER SUBSCRIPTION regress_testsub SKIP (lsn = '0/12345')": "0/12345",
		"ALTER SUBSCRIPTION regress_testsub SKIP (lsn = NONE)":      "none",
	} {
		stmts, err := Parse(sql)
		if err != nil {
			t.Fatalf("Parse(%q): %v", sql, err)
		}
		s, ok := stmts[0].(*AlterSubscriptionSkipStmt)
		if !ok {
			t.Fatalf("%q: stmt type = %T, want *AlterSubscriptionSkipStmt", sql, stmts[0])
		}
		if s.Name != "regress_testsub" || s.Options["lsn"] != want {
			t.Errorf("%q: Name=%q Options=%v, want lsn=%q", sql, s.Name, s.Options, want)
		}
	}
}
