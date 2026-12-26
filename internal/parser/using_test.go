package parser

import (
    "testing"
)

func TestSortByUsingDescFlag(t *testing.T) {
    stmts, err := Parse("SELECT 1 ORDER BY 1 USING >")
    if err != nil {
        t.Fatalf("Parse error: %v", err)
    }
    if len(stmts) != 1 {
        t.Fatalf("Expected 1 stmt, got %d", len(stmts))
    }
    sel, ok := stmts[0].(*SelectStmt)
    if !ok {
        t.Fatalf("Expected SelectStmt, got %T", stmts[0])
    }
    if len(sel.OrderBy) != 1 {
        t.Fatalf("Expected 1 sort item, got %d", len(sel.OrderBy))
    }
    sb := sel.OrderBy[0]
    if sb.UsingOp != ">" {
        t.Errorf("Expected UsingOp '>', got %q", sb.UsingOp)
    }
    if !sb.Desc {
        t.Errorf("Expected Desc=true for '>' operator")
    }
    t.Logf("SortBy: Desc=%v UsingOp=%q", sb.Desc, sb.UsingOp)
}

func TestJoinUsingAlias(t *testing.T) {
	stmts, err := Parse("SELECT u.x FROM a JOIN b USING (x) AS u JOIN c USING (y)")
	if err != nil {
		t.Fatal(err)
	}
	joins := stmts[0].(*SelectStmt).FromExprs[0].Joins
	if len(joins) != 2 || joins[0].UsingAlias != "u" || joins[1].UsingAlias != "" {
		t.Fatalf("joins %+v", joins)
	}
	for _, sql := range []string{"SELECT 1 FROM a JOIN b USING (x) u", "SELECT 1 FROM a JOIN b USING (x) AS u (y)", "SELECT 1 FROM a JOIN b ON true AS u"} {
		if _, err := Parse(sql); err == nil {
			t.Errorf("accepted: %s", sql)
		}
	}
}
