package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ArrayElementAndCTASTypmods: an array column's declared element
// typmod applies to every element (array_in calls the element input function
// with the column typmod): varchar(n)[] rejects an over-long element,
// numeric(p,s)[] rounds, char(n)[] pads — on INSERT, UPDATE (including the
// RETURNING row), COPY and a domain-array column. A CREATE TABLE AS column
// keeps its expression's typmod (createas.c exprTypmod), so
// `'abc'::varchar(5)` makes a varchar(5) column and `'x'::char(3)` a
// character(3) — goopg dropped the typmod, and a char(n) column became the
// one-byte "char". The PG 18.3 arm is the oracle. M0149-0001h1a46.
func TestPort_ArrayElementAndCTASTypmods(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	steps := []string{
		`insert into t values ('{12345}', '{1.26,2.34}', '{a,bb}')`,
		`select a, b, c from t`,
		`update t set b = '{9.99,NULL}' returning b`,
		`select format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'c'::regclass and attnum > 0 order by attnum`,
		`insert into c values ('12345', 1.26, 'y')`,
		`select a, b, cc, octet_length(cc) from c order by a`,
		`create table c2 as select * from src`,
		`select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'c2'::regclass and attnum > 0 order by attnum`,
		`select v, n, ch, va from c2`,
	}
	errQueries := []string{
		`insert into t values ('{123456}', null, null)`,
		`update t set a = '{abcdefg}'`,
		`insert into t values (array['123456'], null, null)`,
		`insert into td values ('{123456}')`,
		`insert into c values ('123456', 1.26, 'y')`,
		`insert into t (b) values ('{12345.6}')`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", `create table t (a varchar(5)[], b numeric(4,1)[], c char(3)[]);
create domain d5 as varchar(5);
create table td (x d5[]);
create table c as select 'abc'::varchar(5) a, 1.26::numeric(4,1) b, 'x'::char(3) cc;
create table src (v varchar(7), n numeric(6,2), ch char(4), va varchar(3)[]);
insert into src values ('abc', 1.5, 'z', '{ab}');`)
			var got []string
			for _, q := range steps {
				got = append(got, n.SafePSQL("postgres", q))
			}
			for _, q := range errQueries {
				_, stderr, rc := n.PSQLExit("postgres", q)
				msg := ""
				if i := strings.Index(stderr, "ERROR:"); i >= 0 {
					msg = strings.SplitN(stderr[i:], "\n", 2)[0]
				}
				got = append(got, fmt.Sprintf("%s rc=%d", msg, rc))
			}
			// COPY: an over-long element is rejected.
			_, stderr, rc := n.PSQLExit("postgres", "copy t (a) from stdin;\n{1234567}\n\\.\n")
			msg := ""
			if i := strings.Index(stderr, "ERROR:"); i >= 0 {
				msg = strings.SplitN(stderr[i:], "\n", 2)[0]
			}
			got = append(got, fmt.Sprintf("copy: %s rc=%d", msg, rc))
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	all := append(append(append([]string{}, steps...), errQueries...), "copy t (a) from stdin")
	for i, q := range all {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg:\n%s\nPG 18.3:\n%s", q, g[i], pg[i])
		}
	}
}
