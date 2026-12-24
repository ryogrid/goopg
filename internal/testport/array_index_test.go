package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ArrayIndexConditions: a condition on an array column uses the index and is
// estimated by the statistics of the arrays, and PREPARE raises the errors of parse
// analysis. The costs differ, the index of an array has another size.
func TestPort_ArrayIndexConditions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const setup = `create table ai(i int, a int[], ts text[], n numeric[], v varchar[]);
insert into ai select g, array[g%100,g%7], array['a'||g%50], array[g%300,null], array['v'||g%70] from generate_series(1,20000) g;
insert into ai select g, array[5,5], array['q'], null, null from generate_series(1,3000) g;
create index ai_a on ai(a); create index ai_ts on ai(ts); create index ai_n on ai(n); create index ai_v on ai(v);
vacuum analyze ai;
create table pa(i int, a int[], t text, d date)`
	queries := []string{
		`select i from ai where a = '{5,5}'`,
		`select i from ai where a = array[5,5]`,
		`select i from ai where a = '{ 77, 2}'`,
		`select i from ai where a = '{777,2}'`,
		`select i from ai where a > '{90,2}'`,
		`select i from ai where a < array[9,2]`,
		`select i from ai where a >= '{5}' and a < '{6}'`,
		`select i from ai where a <> '{5,5}'`,
		`select i from ai where ts = '{q}'`,
		`select i from ai where ts = '{a7}'`,
		`select i from ai where ts = array['a7']`,
		`select i from ai where ts > '{b}'`,
		`select i from ai where n = '{7,NULL}'`,
		`select i from ai where n < '{7.0,NULL}'`,
		`select i from ai where v = '{v7}'`,
		`select i from ai where a = '{5,5}' or ts = '{q}'`,
	}
	for i, q := range queries {
		queries[i] = "explain " + q + "; select count(*), sum(i) from (" + q + ") s"
	}
	queries = append(queries,
		`prepare p(int8[]) as select * from pa where a = $1`,
		`prepare p(int[]) as select * from pa where a = $1; execute p('{1}')`,
		`prepare p(text) as select * from pa where i = $1`,
		`prepare p(date) as select * from pa where i = $1`,
		`prepare p(int8) as select * from pa where i = $1; execute p(1)`,
		`prepare p(int) as select * from pa where t = $1`,
		`prepare p(varchar) as select * from pa where t = $1; execute p('x')`,
		`prepare p as select * from pa where a = array['x','y']`,
		`prepare p as select * from pa where i = $1 and d = $1`,
		`prepare p as select * from pa where i = $1 and i > $1; execute p(1)`,
		`prepare p as insert into pa values ($1, 'x', 3, 4)`,
		`prepare p as insert into pa(i) values ('abc')`,
		`prepare p as insert into pa(d) values ('abc')`,
		`prepare p as delete from pa where t > 5`,
		`prepare p(text) as delete from pa where i > $1`,
		`prepare p as select 1/0; select count(*) from pg_prepared_statements`,
	)
	const shapes = `create temp table am(id int, a int[], b int);
insert into am select g, array[g,g+1], g from generate_series(100,3000) g;
insert into am values (1,'{1,2}',1),(2,'{{1,2}}',2),(3,'{{1},{2}}',3),(4,'[0:1]={1,2}',4),(5,'[2:3]={1,2}',5),(6,'{}',6),(7,'{1,NULL}',7),(8,'{{1,2},{3,4}}',8),(9,null,9);
create index am_a on am(a); create index am_ab on am(a, b); insert into am values (14,'{{1,2}}',14); analyze am; `
	for _, q := range []string{
		`select id from am where a = '{{1,2}}' order by id`, `select id from am where a = '[0:1]={1,2}'`, `select id from am where a = array[1,2]`,
		`select id from am where a > '{1,2}' and a < '{2}' order by id`, `select id from am where a <= '{{1,2}}' order by id`,
		`select a, b from am where a < '{2}' order by a, b`, `select a from am where a = '{{1,2}}' and b = 14`,
		`prepare q(int[]) as select id from am where a = $1; execute q('{{1},{2}}')`,
		`create unique index am_u on am(a)`, `delete from am where id = 14; create unique index am_u on am(a); insert into am values (0, '{{1,2}}', 1)`,
	} {
		queries = append(queries, shapes+q)
	}
	noise := regexp.MustCompile(`cost=[0-9.]+ | width=\d+`)
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		n := kind.new(t, repo, "n")
		n.Start()
		n.SafePSQL("postgres", setup)
		for _, q := range queries {
			out, stderr, _ := n.PSQLExit("postgres", q)
			for _, line := range strings.Split(stderr, "\n") {
				if _, msg, ok := strings.Cut(line, "ERROR:"); ok {
					out += "\nERROR:" + msg
				}
			}
			results[kind.name] = append(results[kind.name], noise.ReplaceAllString(out, ""))
		}
	}
	pg, g := results["pg18"], results["goopg"]
	for i, q := range queries {
		if pg[i] != g[i] {
			t.Errorf("%s\nPostgreSQL:\n%s\ngoopg:\n%s", q, pg[i], g[i])
		}
	}
}
