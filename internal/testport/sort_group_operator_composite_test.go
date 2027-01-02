package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SortGroupOperatorComposite: a composite type has record_ops'
// equality / ordering only when every column type has it
// (cache_record_field_properties), a domain has its base type's, so ORDER
// BY, DISTINCT, GROUP BY, a deduplicating UNION and an aggregate's DISTINCT
// over such a key fail at planning with get_sort_group_operators' errors,
// at PG's positions (the ORDER BY item, the `*` a column comes from, the
// aggregate argument). Composites of comparable types still sort and
// deduplicate. M0150-0135; messages and carets are PG 18.3's.
func TestPort_SortGroupOperatorComposite(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "sortgroupcomposite")
	n.Start()

	n.SafePSQL("postgres", `create type cantcompare as (p point, r float8);
create table cc (f1 cantcompare);
insert into cc values ('("(1,2)",3)'), ('("(4,5)",6)');
create type ccarr as (p point[]);
create table ca (c ccarr);
create domain dp as point;
create table dd (x dp, y int);
create table pt (p point, a int);
create table pq (p point, x xid);
create type okc as (a int, b int[]);
create table ok (f okc);
insert into ok values ('(1,{2})'), ('(0,{3})')`)
	for _, tc := range []struct {
		sql, msg string
		caret    int // 0-based column of the caret, -1 not checked
	}{
		{"select * from cc order by f1", "could not identify an ordering operator for type cantcompare", 26},
		{"select distinct * from cc", "could not identify an equality operator for type cantcompare", 16},
		{"select f1 from cc group by f1", "could not identify an equality operator for type cantcompare", -1},
		{"select * from cc union select * from cc", "could not identify an equality operator for type cantcompare", 7},
		{"select count(distinct f1) from cc", "could not identify an equality operator for type cantcompare", 22},
		{"select distinct c from ca", "could not identify an equality operator for type ccarr", -1},
		{"select * from dd order by x", "could not identify an ordering operator for type dp", -1},
		{"select distinct x from dd", "could not identify an equality operator for type dp", -1},
		{"select pt from pt order by 1", "could not identify an ordering operator for type pt", -1},
		{"select count(distinct p) from pq", "could not identify an equality operator for type point", -1},
		{"select count(distinct x) from pq", "could not identify an ordering operator for type xid", -1},
		{"select p from pt order by p", "could not identify an ordering operator for type point", 26},
	} {
		out, err := n.PSQL("postgres", tc.sql)
		if err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: %q, %v; want %s", tc.sql, out, err, tc.msg)
			continue
		}
		want := "LINE 1: " + tc.sql + "\n" + strings.Repeat(" ", len("LINE 1: ")+tc.caret) + "^"
		if tc.caret >= 0 && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: caret:\n%v\nwant:\n%s", tc.sql, err, want)
		}
	}
	if out, err := n.PSQL("postgres", "select count(distinct x) from pq"); err == nil || !strings.Contains(err.Error(), "Aggregates with DISTINCT must be able to sort their inputs.") {
		t.Errorf("count(distinct xid) detail: %q, %v", out, err)
	}
	for _, tc := range []struct{ sql, want string }{
		{"select * from ok order by f", "(0,{3})\n(1,{2})"},
		{"select count(*) from (select distinct f from ok) s", "2"},
		{"select * from cc order by (f1).r desc", `("(4,5)",6)` + "\n" + `("(1,2)",3)`},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
}
