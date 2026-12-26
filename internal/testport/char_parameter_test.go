package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CharParameter: a parameter of type char(n) is bpchar of any length
// (it was cut to one character), a comparison with it ignores trailing blanks,
// and one with a text parameter does not use an index on a char column, which
// ignores them as well. PostgreSQL gives the expected output.
func TestPort_CharParameter(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const setup = `create table k (id int primary key, p char(6), pad text);
insert into k select g, 'c' || g % 500, repeat('p', 60) from generate_series(1, 5000) g; create index on k (p); analyze k;
create function fs(x char(6)) returns bigint language sql as 'select count(*) from k where p = x';
create function fp(x char(6)) returns bigint language plpgsql as 'begin return (select count(*) from k where p = x); end';
create function fv() returns bigint language plpgsql as 'declare y char(6) := ''c7''; begin return (select count(*) from k where p = y); end';
create function fl() returns text language plpgsql as 'declare y char(6) := ''c7''; begin return octet_length(y) || y || ''|''; end';
create function ft() returns text language plpgsql as 'declare y char(6) := ''c7''; begin return y; end';
create function fi() returns text language plpgsql as 'declare r text; begin select p into r from k where id = 7; return r; end';
create function fa(x char(3)) returns text language plpgsql as 'begin x := ''abcdef''; return x; end';
create function fr() returns char(3) language plpgsql as 'begin return ''abcdef''; end';
create function fc(x "char") returns text language plpgsql as 'begin return x; end';
create function fe() returns text language plpgsql as 'declare y varchar(3); begin y := ''abcdef''; return y; exception when others then return sqlerrm; end'`
	const statements = `prepare c(char(6)) as select count(*) from k where p = $1;
prepare t(text) as select count(*) from k where p = $1;
prepare u as select count(*) from k where p = $1;
prepare i(char(6), char(9)) as select count(*) from k where p in ($1, $2);
prepare r(char(6)) as select count(*) from k where p >= $1 and p <= $1;
prepare v(char(6)) as select $1 = 'c7', $1 = 'c7 '::text, length($1), $1 || 'x', octet_length($1);
prepare one("char") as select octet_length($1::text);
execute c('c7'); execute c('c7    '); execute t('c7'); execute t('c7    '); execute u('c7'); execute i('c7', 'c8  '); execute r('c7'); execute v('c7'); execute one('abc');
select count(*) from k where p = (select 'c7'::char(9));
select count(*) from k where p = (select 'c7 '::text);
select fs('c7'), fp('c7'), fv(), fl(), ft() || '|', fi() || '|', fa('a'), fr(), fc('abc'), fe();
`
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			for _, settings := range []string{"", "set enable_seqscan = off;", "set enable_seqscan = off; set enable_indexscan = off; set enable_indexonlyscan = off;",
				"set enable_indexscan = off; set enable_indexonlyscan = off; set enable_bitmapscan = off;", "set plan_cache_mode = force_generic_plan;"} {
				results[kind.name] = append(results[kind.name], n.SafePSQL("postgres", settings+statements))
			}
		})
	}
	pg, g := results["pg18"], results["goopg"]
	for i := range pg {
		if i < len(g) && pg[i] != g[i] {
			t.Errorf("run %d\nPostgreSQL:\n%s\ngoopg:\n%s", i, pg[i], g[i])
		}
	}
}
