package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_QualifiedCharIsTheOneByteType: a schema-qualified `char`
// (pg_catalog."char", pg_catalog.char) names the one-byte "char" type, as the
// quoted `"char"` does; only the bare CHAR keyword is character(1). goopg
// gave the qualified name the keyword's implicit length, so casts and columns
// became character(1) — wrong type, wrong label, a column of atttypmod 5 —
// and a typmod on the one-byte type was accepted as bpchar(n) where PG raises
// "type modifier is not allowed". The PG 18.3 arm is the oracle.
// M0149-0001h1a37.
func TestPort_QualifiedCharIsTheOneByteType(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		`select pg_typeof('a'::pg_catalog."char"), pg_typeof('a'::pg_catalog.char), pg_typeof(cast('a' as pg_catalog."char")), pg_typeof('a'::"char"), pg_typeof('a'::char)`,
		`select octet_length('é'::pg_catalog."char"::text), 'abc'::pg_catalog."char", 'xy'::character, 'xy'::char`,
		`select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 't'::regclass and attnum > 0 order by attnum`,
		`select c, d, e, f from t`,
	}
	labels := []string{`'a'::pg_catalog."char"`, `'a'::pg_catalog.char`, `'a'::"char"`, `'a'::char`, `'{a}'::"char"[]`, `'{a}'::char[]`}
	errQueries := []string{
		`select 'abc'::"char"(3)`,
		`select 'abc'::pg_catalog.char(2)`,
		`select cast('abc' as "char"(3))`,
		`create table t3 (a "char"(2))`,
		`create table t4 (a pg_catalog."char"(2)[])`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n", "--encoding=UTF8", "--locale=C")
			n.Start()
			n.SafePSQL("postgres", `create table t (c pg_catalog."char", d pg_catalog.char, e "char", f char);
insert into t values ('xyz', 'pq', 'r', 's');`)
			var got []string
			for _, q := range queries {
				got = append(got, n.SafePSQL("postgres", q))
			}
			// psql -A -t drops the header, so read each label from a
			// one-column table's column name.
			var names []string
			for i, l := range labels {
				n.SafePSQL("postgres", fmt.Sprintf("create table lbl%d as select %s", i, l))
				names = append(names, n.SafePSQL("postgres", fmt.Sprintf("select attname from pg_attribute where attrelid = 'lbl%d'::regclass and attnum = 1", i)))
			}
			got = append(got, strings.Join(names, " "))
			for _, q := range errQueries {
				_, stderr, rc := n.PSQLExit("postgres", q)
				msg := ""
				if i := strings.Index(stderr, "ERROR:"); i >= 0 {
					msg = strings.SplitN(stderr[i:], "\n", 2)[0]
				}
				got = append(got, fmt.Sprintf("%s rc=%d", msg, rc))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	all := append(append(append([]string{}, queries...), "column labels of "+strings.Join(labels, ", ")), errQueries...)
	for i, q := range all {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
