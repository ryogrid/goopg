package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SetOpCommonTypmod: a set operation whose arms' typmods differ
// reports no typmod (select_common_typmod gives -1) — varchar(5) ∪
// varchar(7) is character varying, numeric(10,2) ∪ numeric(8,1) numeric,
// char(3) ∩ char(4) bpchar — and equal typmods are kept; a view over it
// stores the same, and a recursive CTE whose terms differ raises 42804 as
// PG 18.3 does. M0150-0133 found the left arm's typmod; owner work fixed it.
func TestPort_SetOpCommonTypmod(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "setoptypmod")
	n.Start()

	n.SafePSQL("postgres", `create table tm(v5 varchar(5), v7 varchar(7), v5b varchar(5), n1 numeric(10,2), n2 numeric(8,1), n3 numeric(10,2), c3 char(3), c4 char(4), t timestamp(2), t3 timestamp(3));
insert into tm values ('a','bb','c',1.25,2.5,3,'x','y',now(),now());
create view uv as select v5 from tm union select v7 from tm`)
	for _, tc := range []struct{ sql, want string }{
		{`select v5 from tm union select v7 from tm \gdesc`, "v5|character varying"},
		{`select v5 from tm union select v5b from tm \gdesc`, "v5|character varying(5)"},
		{`select n1 from tm union select n2 from tm \gdesc`, "n1|numeric"},
		{`select n1 from tm union all select n3 from tm \gdesc`, "n1|numeric(10,2)"},
		{`select c3 from tm intersect select c4 from tm \gdesc`, "c3|bpchar"},
		{`select t from tm except select t3 from tm \gdesc`, "t|timestamp without time zone"},
		{`select v5 from tm union all select v7 from tm union all select v5 from tm \gdesc`, "v5|character varying"},
		{`select * from (select v5 from tm union select v7 from tm) s \gdesc`, "v5|character varying"},
		{"select format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'uv'::regclass and attnum > 0", "character varying"},
		{"select v5 from tm union select 'abcdefgh' order by 1", "a\nabcdefgh"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
		}
	}
	const rec = "with recursive r(x) as (select v5 from tm union all select v7 from tm, r where false) select * from r"
	if out, err := n.PSQL("postgres", rec); err == nil || !strings.Contains(err.Error(), `recursive query "r" column 1 has type character varying(5) in non-recursive term but type character varying overall`) {
		t.Errorf("%s: %q, %v", rec, out, err)
	}
}
