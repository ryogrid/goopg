package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// aliasOperators: types and cross-type operators of equivclass.sql, whose
// functions are the ones of int8.
const aliasOperators = `
create type int8alias1;
create function int8alias1in(cstring) returns int8alias1
  strict immutable language internal as 'int8in';
create function int8alias1out(int8alias1) returns cstring
  strict immutable language internal as 'int8out';
create type int8alias1 (
    input = int8alias1in,
    output = int8alias1out,
    like = int8
);

create type int8alias2;
create function int8alias2in(cstring) returns int8alias2
  strict immutable language internal as 'int8in';
create function int8alias2out(int8alias2) returns cstring
  strict immutable language internal as 'int8out';
create type int8alias2 (
    input = int8alias2in,
    output = int8alias2out,
    like = int8
);

create cast (int8 as int8alias1) without function;
create cast (int8 as int8alias2) without function;
create cast (int8alias1 as int8) without function;
create cast (int8alias2 as int8) without function;

create function int8alias1eq(int8alias1, int8alias1) returns bool
  strict immutable language internal as 'int8eq';
create operator = (
    procedure = int8alias1eq,
    leftarg = int8alias1, rightarg = int8alias1,
    commutator = =,
    restrict = eqsel, join = eqjoinsel,
    merges
);
alter operator family integer_ops using btree add
  operator 3 = (int8alias1, int8alias1);

create function int8alias2eq(int8alias2, int8alias2) returns bool
  strict immutable language internal as 'int8eq';
create operator = (
    procedure = int8alias2eq,
    leftarg = int8alias2, rightarg = int8alias2,
    commutator = =,
    restrict = eqsel, join = eqjoinsel,
    merges
);
alter operator family integer_ops using btree add
  operator 3 = (int8alias2, int8alias2);

create function int8alias1eq(int8, int8alias1) returns bool
  strict immutable language internal as 'int8eq';
create operator = (
    procedure = int8alias1eq,
    leftarg = int8, rightarg = int8alias1,
    restrict = eqsel, join = eqjoinsel,
    merges
);
alter operator family integer_ops using btree add
  operator 3 = (int8, int8alias1);

create function int8alias1eq(int8alias1, int8alias2) returns bool
  strict immutable language internal as 'int8eq';
create operator = (
    procedure = int8alias1eq,
    leftarg = int8alias1, rightarg = int8alias2,
    restrict = eqsel, join = eqjoinsel,
    merges
);
alter operator family integer_ops using btree add
  operator 3 = (int8alias1, int8alias2);

create function int8alias1lt(int8alias1, int8alias1) returns bool
  strict immutable language internal as 'int8lt';
create operator < (
    procedure = int8alias1lt,
    leftarg = int8alias1, rightarg = int8alias1
);
alter operator family integer_ops using btree add
  operator 1 < (int8alias1, int8alias1);

create function int8alias1cmp(int8, int8alias1) returns int
  strict immutable language internal as 'btint8cmp';
alter operator family integer_ops using btree add
  function 1 int8alias1cmp (int8, int8alias1);

create table n1(a int8, b int8alias1); create table n2(a int8, b int8alias1);
insert into n1 select 10+i, (7+i)::int8::int8alias1 from generate_series(1,5) i; insert into n1 select i, (i+1)::int8::int8alias1 from generate_series(1,5) i; insert into n2 select i+2, (i*2)::int8::int8alias1 from generate_series(1,5) i; insert into n1 values (null,null); insert into n2 values (null,null);
create function sqleq(text, varchar) returns bool language sql immutable strict as 'select lower($1) = lower($2::text)';
create operator === (function = sqleq, leftarg = text, rightarg = varchar, merges, hashes, commutator = ===);
create function plaineq(int8, int8alias2) returns bool strict immutable language internal as 'int8eq';
create operator = (function = plaineq, leftarg = int8, rightarg = int8alias2);
create table n3(a int8, c int8alias2, t text, v varchar); insert into n3 values (3, 4::int8::int8alias2, 'A', 'b'), (9, 9::int8::int8alias2, 'B','c');
analyze n1; analyze n2; analyze n3;
create function int8alias1cmp(int8alias1, int8alias1) returns int strict immutable language internal as 'btint8cmp';
alter operator family integer_ops using btree add function 1 int8alias1cmp(int8alias1, int8alias1);
create function int8alias1cmp(int8alias1, int8) returns int strict immutable language internal as 'btint8cmp';
alter operator family integer_ops using btree add function 1 int8alias1cmp(int8alias1, int8);
`

// ownOperators: operators over built-in types, in a family of their own.
const ownOperators = `
create function myeq(int8,int8) returns bool strict immutable language internal as 'int8eq';
create function mycmp(int8,int8) returns int strict immutable language internal as 'btint8cmp';
create function mylt(int8,int8) returns bool strict immutable language internal as 'int8lt';
create operator =% (function=myeq, leftarg=int8, rightarg=int8, commutator= =%, merges);
create operator <% (function=mylt, leftarg=int8, rightarg=int8);
create operator family myfam using btree;
alter operator family myfam using btree add operator 1 <%(int8,int8), operator 3 =%(int8,int8), function 1 (int8,int8) mycmp(int8,int8);
create function lowcmp(text,text) returns int strict immutable language sql as 'select bttextcmp(lower($1),lower($2))';
create function lowlt(text,text) returns bool strict immutable language sql as 'select lower($1)<lower($2)';
create function loweq(text,text) returns bool strict immutable language sql as 'select lower($1)=lower($2)';
create operator =# (function=loweq, leftarg=text, rightarg=text, commutator= =#, merges);
create operator <# (function=lowlt, leftarg=text, rightarg=text);
create operator class low_ops for type text using btree as operator 1 <#, operator 3 =#, function 1 lowcmp(text,text);
create table m1(a int8, t text); create table m2(a int8, t text);
insert into m1 select i, chr(64+i) from generate_series(1,12) i; insert into m2 select i+8, chr(100+i) from generate_series(1,12) i; analyze m1; analyze m2;
`

// joinableOperatorQueries: database and statement.
var joinableOperatorQueries = []struct{ db, sql string }{
	{"alias", "select * from n1 full join n2 on n2.a = n1.b"},
	{"alias", "select * from n1 full join n2 on n1.b = n2.b"},
	{"alias", "select * from n1 left join n2 on n2.a = n1.b and n2.a > 3"},
	{"alias", "select * from n1 where not exists (select 1 from n2 where n2.a = n1.b)"},
	{"alias", "select * from n1 full join n3 on n1.a = n3.c"}, // without MERGES
	{"alias", "select * from n1 join n3 on n1.a = n3.c"},
	{"alias", "alter operator family integer_ops using btree add operator 3 = (int8alias1, int8alias1)"},
	{"alias", "alter operator family integer_ops using btree add operator 3 = (int8, int8)"},
	{"alias", "alter operator family integer_ops using btree add function 1 btint8cmp(int8, int8)"},
	{"alias", `select f.opfname, o.oprname, amoplefttype::regtype, amoprighttype::regtype, amopstrategy
		from pg_amop join pg_opfamily f on f.oid = amopfamily join pg_operator o on o.oid = amopopr where pg_amop.oid > 16383`},
	{"alias", `select amproclefttype::regtype, amprocrighttype::regtype, amprocnum, proname from pg_amproc join pg_proc p on p.oid = amproc where pg_amproc.oid > 16383`},
	{"own", "select * from m1 full join m2 on m1.a =% m2.a"},
	{"own", "select * from m1 full join m2 on m1.a =% m2.a and m1.t =# m2.t"},
	{"own", "select * from m1 full join m2 on m1.t =# m2.t"},
	{"own", "select * from m1 full join m2 on m1.t <# m2.t"},
	{"own", "select * from m1 join m2 on m1.a =% m2.a"},
	{"own", "select * from m1 left join m2 on m1.t =# m2.t"},
	// Members of a built-in family belong to one database.
	{"own", `select f.opfname, amoplefttype::regtype, amoprighttype::regtype, amopstrategy, amopopr::regoperator
		from pg_amop join pg_opfamily f on f.oid = amopfamily where pg_amop.oid > 16383`},
	{"own", `select amproclefttype::regtype, amprocrighttype::regtype, amprocnum, proname from pg_amproc join pg_proc p on p.oid = amproc where pg_amproc.oid > 16383`},
}

// TestPort_JoinableOperators: a user-defined "=" of a btree or hash family joins
// as in PostgreSQL 18.3 whatever join method is chosen, also after a restart.
func TestPort_JoinableOperators(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pg, g := tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "goopg")
	for _, n := range []*tapnode.Node{pg, g} {
		n.Start()
		n.SafePSQL("postgres", "create database alias")
		n.SafePSQL("postgres", "create database own")
		n.SafePSQL("alias", aliasOperators)
		n.SafePSQL("own", ownOperators)
	}
	check := func(when, onlyDB string) {
		for _, q := range joinableOperatorQueries {
			if onlyDB != "" && q.db != onlyDB {
				continue
			}
			want := joinSemanticsAnswerIn(pg, q.db, q.sql)
			for _, set := range joinSemanticsSettings {
				if got := joinSemanticsAnswerIn(g, q.db, set+q.sql); got != want {
					t.Errorf("%s: %s%s\ngoopg:\n%s\nPG 18.3:\n%s", when, set, q.sql, got, want)
					break
				}
			}
		}
	}
	check("before the restart", "")
	for _, c := range []struct{ set, want string }{
		{"set enable_hashjoin=off;", "Merge Full Join"},
		{"alter operator = (int8, int8alias1) set (hashes); set enable_mergejoin=off;", "Hash Full Join"},
	} {
		plan := g.SafePSQL("alias", c.set+"set max_parallel_workers_per_gather=0;explain (costs off) select * from n1 full join n2 on n2.a = n1.b")
		if !strings.Contains(plan, c.want) {
			t.Errorf("%s\nwant %s, got\n%s", c.set, c.want, plan)
		}
	}
	// goopg does not store user-defined base types, so "alias" is left out.
	g.Restart()
	check("after the restart", "own")
}
