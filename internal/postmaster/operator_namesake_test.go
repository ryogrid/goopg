package postmaster

import "testing"

// TestBuiltinOperatorsKeepWorking: an operator named like a built-in one leaves
// the built-in one as it was, whatever goopg's planner thinks of its operands.
func TestBuiltinOperatorsKeepWorking(t *testing.T) {
	l := connectLocal(t, startFdwCluster(t))
	l.must(
		`create table t (id oid, i int, d date, tx text, vc varchar(5), e name)`,
		`insert into t values ('7', 1, '2020-01-02', '7', 'v', 'n'), ('8', 2, '2021-01-02', 'b', 'w', 'm')`,
		`create type color as enum ('red', 'blue')`,
		`create table c (k color, r int4range, u uuid)`,
		`insert into c values ('red', '[1,3)', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11')`,
		`create function f(p int, q text) returns int language plpgsql as $$
			declare n int;
			begin
				select count(*) into n from t where i = p and tx = q and id = '7';
				if p = 1 and q = '7' and p < '5' then n := n + 10; end if;
				return n;
			end $$`,
		`create function eqt(text, text) returns bool language sql immutable as 'select true'`,
		`create function ltt(text, text) returns bool language sql immutable as 'select false'`,
		`create function tixeq(text, int) returns bool language sql immutable as 'select false'`,
		`create function eqi(int, text) returns bool language sql immutable as 'select $1::text || ''!'' = $2'`,
	)
	queries := []struct {
		sql    string
		params []string
	}{
		{sql: `select c.relname from pg_catalog.pg_class c left join pg_catalog.pg_namespace n on n.oid = c.relnamespace where c.relname operator(pg_catalog.~) '^(t)$' collate pg_catalog.default and pg_catalog.pg_table_is_visible(c.oid)`},
		{sql: `select relname from pg_class c where c.oid = '1259'`},
		{sql: `select relname from pg_class c where '1259' = c.oid`},
		{sql: `select pubname from pg_publication p join pg_publication_namespace pn on p.oid = pn.pnpubid`},
		{sql: `select a.attname, t.typname from pg_attribute a, pg_type t where a.attrelid = 't'::regclass and a.attnum > '0' and a.atttypid = t.oid order by 1`},
		{sql: `select i from t where ctid = '(0,1)'`},
		{sql: `select i from t where '(0,1)' = ctid`},
		{sql: `select i from t where ctid < '(0,2)'`},
		{sql: `select i from t where d = '2020-01-02' or d < '2020-01-03'`},
		{sql: `select i from t where i = '1'`},
		{sql: `select i from t where '2' = i`},
		{sql: `select i from t where i in ('1', '2') order by 1`},
		{sql: `select i from t where id in ('7', '9')`},
		{sql: `select i from t where i not in ('1')`},
		{sql: `select i from t where i = any ('{2,3}')`},
		{sql: `select i from t where tx = 'b' and vc = 'w' and e = 'm'`},
		{sql: `select i from t where tx = vc or e < 'n'`},
		{sql: `select count(*) from t where tx = null`},
		{sql: `select tx = 'b', tx < 'b', 'a' = 'b', 'a' < 'b' from t order by i`},
		{sql: `select id = tx from t`},
		{sql: `select case i when '1' then 'one' else 'other' end, nullif(i, '2') from t order by i`},
		{sql: `select k = 'red', k < 'blue', r = '[1,3)', u = 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11' from c`},
		{sql: `select tx, count(*) from t group by tx having min(i) = '1' and tx < '8'`},
		{sql: `select a.i from t a join t b on a.i = b.i and a.tx = b.tx where row(a.i, a.tx) = row(1, '7')`},
		{sql: `select i from t where i = $1 and tx = $2 and id = $3`, params: []string{"1", "7", "7"}},
		{sql: `select i from t where $1 = d or i < $2`, params: []string{"2021-01-02", "1"}},
		{sql: `select f(1, '7'), f(2, 'x')`},
		{sql: `update t set tx = tx where id = '8' and ctid = '(0,2)' and i = '3'`},
	}
	results := func() []string {
		var out []string
		for _, q := range queries {
			out = append(out, l.runAll(q.sql, q.params, q.params != nil))
		}
		return out
	}
	before := results()
	for i, want := range map[int]string{0: "= t", 1: "= pg_class", 5: "= 1", 8: "= 1", 11: "= 1\n= 2", 12: "= 1", 24: "= 1", 26: "= 11|0"} {
		if before[i] != want {
			t.Errorf("%s\n%s\nwant\n%s", queries[i].sql, before[i], want)
		}
	}
	check := func(when string) {
		t.Helper()
		for i, got := range results() {
			if got != before[i] {
				t.Errorf("%s: %s\n%s\nbefore\n%s", when, queries[i].sql, got, before[i])
			}
		}
	}
	const (
		eqt = `create operator = (function = eqt, leftarg = text, rightarg = text)`
		ltt = `create operator < (function = ltt, leftarg = text, rightarg = text)`
		eqi = `create operator = (function = eqi, leftarg = int, rightarg = text)`
		own = `select oprname, oprcode from pg_operator where oid >= 16384 order by oid`
		use = `select 5 = '5!'::text`
	)

	l.must(`begin`, eqi, ltt)
	l.want(use, "= t")
	l.must(`rollback`)
	l.want(own, "")
	check("after ROLLBACK")

	l.must(`begin`, `savepoint s`, eqi, ltt)
	l.want(use, "= t")
	l.must(`rollback to s`)
	l.want(own, "")
	l.must(`commit`)
	check("after ROLLBACK TO SAVEPOINT")
	l.want(own, "")

	// A commutator that has one already: nothing is left behind, no shell =.
	l.want(`create operator === (leftarg = int, rightarg = int, function = int4eq, commutator = =)`,
		"ERROR 42P13 commutator operator = is already the commutator of operator =")
	l.want(`create operator === (leftarg = int, rightarg = int, function = int4eq, negator = <>)`,
		"ERROR 42P13 negator operator <> is already the negator of operator =")
	l.want(own, "")
	// A shell does not count as an operator.
	l.must(`create operator <<<< (leftarg = text, rightarg = int, function = tixeq, commutator = =)`)
	check("with a shell =")

	l.want(`drop operator = (nonesuch, int)`, `ERROR 42704 type "nonesuch" does not exist`)
	l.want(`drop operator = (int, nonesuch)`, `ERROR 42704 type "nonesuch" does not exist`)

	l.must(eqt, ltt, eqi)
	l.want(use, "= t")
	l.want(`select 'a'::text operator(public.=) 'b'`, "= t")
	check("with operators = and <")

	// goopg keeps the casts of a dropped type, which nothing can resolve.
	l.must(`create type ct`, `create function ct_in(cstring) returns ct language internal immutable strict as 'textin'`,
		`create function ct_out(ct) returns cstring language internal immutable strict as 'textout'`,
		`create type ct (input = ct_in, output = ct_out, like = text)`, `create cast (text as ct) without function`)
	l.must(`drop type ct cascade`)
	check("with the cast of a dropped type")
}
