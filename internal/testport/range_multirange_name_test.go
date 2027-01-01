package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RangeMultirangeTypeName: multirange_type_name is a func_type in
// gram.y, so a bare keyword type names the pg_catalog type (42710 "type
// "int4" already exists"), while a quoted identifier is a new name as
// written. M0150-0122 found `multirange_type_name=int` accepted; the quoted
// form was then refused. Output is PG 18.3's.
func TestPort_RangeMultirangeTypeName(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "multirangename")
	n.Start()

	for _, c := range []struct{ sql, want string }{
		{`create type textrange1 as range(subtype=text, multirange_type_name=int, collation="C")`, `type "int4" already exists`},
		{`create type textrange2 as range(subtype=text, multirange_type_name=integer)`, `type "int4" already exists`},
		{`create type textrange3 as range(subtype=text, multirange_type_name=pg_catalog.int4)`, `type "int4" already exists`},
		{`create type textrange4 as range(subtype=text, multirange_type_name=varchar)`, `type "varchar" already exists`},
	} {
		out, err := n.PSQL("postgres", c.sql)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q, %v; want the error %q", c.sql, out, err, c.want)
		}
	}
	n.SafePSQL("postgres", `create type textrange1 as range(subtype=text, multirange_type_name=multirange_of_text, collation="C");
create type textrange6 as range(subtype=text, multirange_type_name="int");
create type textrange8 as range(subtype=text, multirange_type_name="Mixed")`)
	const q = "select string_agg(typname || ':' || typnamespace::regnamespace::text, ',' order by typname) from pg_type where typtype = 'm' and typnamespace = 'public'::regnamespace"
	if got, want := n.SafePSQL("postgres", q), "Mixed:public,int:public,multirange_of_text:public"; got != want {
		t.Errorf("multiranges: %s, want %s", got, want)
	}
}
