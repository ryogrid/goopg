package initdb

import (
	"slices"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestStoredViewKeepsJoinColumnOrder: a view's * is stored as such, and its
// columns are named by position. A text from before the mark must go on giving
// the order it was created with, also when its row is written again.
func TestStoredViewKeepsJoinColumnOrder(t *testing.T) {
	cat := catalog.NewInMemory()
	intCol := func(name string, i int) catalog.Column {
		return catalog.Column{Name: name, Type: catalog.Type{Name: "int4"}, Ordinal: i}
	}
	for _, name := range []string{"a", "b", "c"} {
		if _, err := cat.CreateTable(parser.ObjectName{Name: name}, []catalog.Column{intCol(name+"v", 0), intCol("id", 1)}); err != nil {
			t.Fatal(err)
		}
	}
	old := []string{"id", "id", "av", "bv", "cv"}
	now := []string{"av", "id", "id", "bv", "cv"}
	for _, text := range []string{
		"SELECT * FROM a, b JOIN c USING (id)",
		"SELECT * FROM (SELECT * FROM a, b NATURAL JOIN c) s",
	} {
		check := func(stored string, want []string) *parser.SelectStmt {
			t.Helper()
			s, _, err := rebuildViewFromEvAction(stored, nil)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := optimizer.Plan(s, cat)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range plan.Output() {
				got = append(got, c.Name)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: columns %v, want %v", stored, got, want)
			}
			return s
		}
		s := check(text, old)
		if again := parser.StoreViewQuery(text, s); again != text {
			t.Errorf("a query with the old order is stored as %s", again)
		}
		stmts, err := parser.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		check(parser.StoreViewQuery(text, stmts[0].(*parser.SelectStmt)), now)
	}
	for _, text := range []string{"SELECT * FROM a", "SELECT a.* FROM a JOIN b USING (id)"} {
		stmts, _ := parser.Parse(text)
		if got := parser.StoreViewQuery(text, stmts[0].(*parser.SelectStmt)); got != text {
			t.Errorf("%s is stored as %s", text, got)
		}
	}
}
