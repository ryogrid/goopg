package nodes

import (
	"slices"
	"testing"
)

func TestStoredTreeColumns(t *testing.T) {
	col := func(n string) string {
		return "{VAR :varno 1 :varattno " + n + " :vartype 25 :vartypmod -1 :varcollid 100 :varnullingrels (b) :varlevelsup 0 :varreturningtype 0 :varnosyn 1 :varattnosyn " + n + " :location 9}"
	}
	tree := "(" + col("4") + " " + col("2") + " " + col("4") + " " + col("-1") + ")"
	if got := VarColumns(tree); !slices.Equal(got, []int16{4, 2}) {
		t.Errorf("columns %v", got)
	}
	if got, want := RenumberVars(tree, 3), "("+col("3")+" "+col("2")+" "+col("3")+" "+col("-1")+")"; got != want {
		t.Errorf("renumbered:\n%s\nwant\n%s", got, want)
	}
	columns := func(typ uint32) func(int) (uint32, int32, bool) {
		return func(n int) (uint32, int32, bool) { return typ, -1, n <= 4 }
	}
	if !VarsMatch(tree, columns(25)) || VarsMatch(tree, columns(1043)) || VarsMatch(col("5"), columns(25)) {
		t.Error("VarsMatch")
	}
}
