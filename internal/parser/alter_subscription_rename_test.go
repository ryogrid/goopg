package parser

import "testing"

// TestParseAlterSubscriptionRename pins gram.y's `ALTER SUBSCRIPTION name
// RENAME TO name`, which used to parse as a no-op. M0149-0080e.
func TestParseAlterSubscriptionRename(t *testing.T) {
	stmts, err := Parse(`ALTER SUBSCRIPTION s RENAME TO "S2"`)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := stmts[0].(*AlterSubscriptionRenameStmt)
	if !ok || s.Name != "s" || s.NewName != "S2" {
		t.Fatalf("stmt = %#v, want AlterSubscriptionRenameStmt s -> S2", stmts[0])
	}
	for _, sql := range []string{"ALTER SUBSCRIPTION s RENAME", "ALTER SUBSCRIPTION s RENAME TO s2 junk"} {
		if _, err := Parse(sql); err == nil {
			t.Errorf("%s was accepted", sql)
		}
	}
}
