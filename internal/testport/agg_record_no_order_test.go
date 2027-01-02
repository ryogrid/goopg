package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_AggRecordNoOrder: max / min of a composite compare with
// record_cmp (record_larger / record_smaller), which fails on reaching a
// column whose type has no ordering — and only then: one value, or a
// difference in an earlier column, returns a result. M0150-0166; output is
// PG 18.3's.
func TestPort_AggRecordNoOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "aggrecordnoorder")
	n.Start()

	n.SafePSQL("postgres", `create type cantcompare as (p point, r float8);
create table cc(f1 cantcompare);
insert into cc values ('("(1,2)",3)'), ('("(4,5)",6)');
create type okfirst as (r float8, p point);
create type cc2 as (a int, b text)`)
	for _, sql := range []string{
		"select max(f1) from cc",
		"select min(f1) from cc",
		"select max(f1), count(*) from cc group by f1 is null",
		"select max(x) from (values (row(1,'(1,1)')::okfirst), (row(1,'(2,2)')::okfirst)) v(x)",
	} {
		if out, err := n.PSQL("postgres", sql); err == nil || !strings.Contains(err.Error(), "could not identify a comparison function for type point") {
			t.Errorf("%s: %q, %v", sql, out, err)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"select max(f1) from cc where (f1).r = 3", `("(1,2)",3)`},
		{"select max(f1) is null from cc where false", "t"},
		{"select max(x) from (values (row(1,'(1,1)')::okfirst), (row(2,'(1,1)')::okfirst)) v(x)", `(2,"(1,1)")`},
		{"select max(x), min(x) from (values (row(10,'a')::cc2), (row(9,'b')::cc2), (row(-1,'z')::cc2)) v(x)", "(10,a)|(-1,z)"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
}
