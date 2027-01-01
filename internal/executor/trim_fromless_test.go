package executor

import (
	"strings"
	"testing"
)

// TestTrimWithoutFromKeyword pins the FROM-less TRIM spelling (gram.y
// trim_list's expr_list alternative): TRIM(x) and TRIM(x, chars) are btrim
// with the arguments in written order. Expected values are PG 18.3's.
// M0149-0001h1a42.
func TestTrimWithoutFromKeyword(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	q := "SELECT trim('  a  '), trim('xxaxx', 'x'), trim(both 'x' from 'xxbxx')"
	if got, want := strings.Join(renderRows(runSQL(t, ctx, q)), ";"), "a|a|b"; got != want {
		t.Errorf("got %q, want PG's %q", got, want)
	}
}
