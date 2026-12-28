-- P17-196: what the caller has kept for its sublinks is not used for those of a kept plan
create table t(a int, b int); insert into t select g, g % 5 from generate_series(1, 50) g; analyze t;
create function f1(v int) returns int volatile language sql as 'select (select max(a) from t where b = $1)';
create function f2(v int) returns int volatile language sql as 'select 1; select (select max(a) from t where b = $1)';
create function f3(v int) returns bigint volatile language sql as 'select count(*) from t where a in ($1, $1 + 10, $1 + 20)';
create function f4(v int) returns bigint volatile language sql as 'select count(*) from t where a in (select a from t x where x.b = $1 and x.a > $1)';
create function f5(v int) returns bool volatile language sql as 'select exists (select from t where a = $1 * 20)';
create function f6(v int) returns int[] volatile language sql as 'select array(select a from t where b = $1 and a < 12 order by a)';
create function f7(v int) returns bigint volatile language sql as 'select sum((select max(x.a) from t x where x.b = t.b and x.a < $1 * 10)) from t';
create function f8(v text) returns bigint volatile language sql as 'select count(*) from t where a::text in ($1, $1 || ''1'')';
create function f9(v int) returns bigint volatile language sql as 'select count(*) from t where a <> all (select a from t x where x.b <> $1)';
create function g1(v int) returns setof int volatile language sql as 'select (select min(a) from t where b = $1) union all select v';
create function h1(v int) returns int volatile language sql as 'select f1($1) + (select min(a) from t where b = $1)';
select g, f1(g), f2(g), f3(g), f4(g), f5(g), f6(g), f7(g), f8(g::text), f9(g), h1(g), (select count(*) from t) from generate_series(0, 12) g;
select g, f1(g % 5), f3(g), g in (select a from t) as i, g in (1, 2, 3) as l, (select max(a) from t where b = g) as m, f7(g) from generate_series(0, 12) g;
select g, x from generate_series(0, 8) g, g1(g) x where g in (select a from t) order by 1, 2;
select a, f1(b), f4(b) from t where a in (select f1(b) from t) order by 1;
select g, f1(g) from generate_series(0, 4) g; select g, f1(g) from generate_series(4, 0, -1) g;
begin; declare c cursor for select g, f1(g % 5), f5(g), (select max(b) from t) from generate_series(0, 12) g; fetch 3 c; select f1(4), f5(1), (select max(a) from t); fetch 4 c; update t set a = a + 100 where b = 2; select f1(2), f5(6), (select max(a) from t); fetch all c; rollback;
create function w1(v int) returns int volatile language sql as 'update t set a = a + 1 where a = $1; select (select max(a) from t where b = $1 % 5)';
select g, w1(g) from generate_series(46, 50) g; select g, w1(50), (select 1) from generate_series(46, 50) g;
create function p1(v int) returns int language plpgsql as $$ declare r int; begin select f1(v) + (select min(a) from t where b = v) into r; return r; end $$; select g, p1(g), f1(g) from generate_series(0, 9) g;
create function k1(v int) returns int volatile language sql as 'select (select sum((select max(x.a) from t x where x.b = y.b)) from t y where y.b = $1)::int';
select o.a, (select count(*) from t i where i.b = o.b and k1(i.b) is not null and i.a >= o.a) as n from t o where o.a < 8 order by 1;
select o.a, (select count(*) from t i where k1(3) is not null and i.b = o.b and i.a > o.a + k1(i.b) * 0) as n, exists (select from t i where k1(i.b) > 0 and i.a = o.a and i.b = o.b) as e from t o where o.a < 8 order by 1;
-- the collation of the call is one of the kept plan
create function low(text) returns text volatile language sql as 'select 1; select lower($1)'; create table w(x text collate "C", y text collate pg_c_utf8); insert into w values ('ÉB', 'ÉB');
select low('ÉB' collate "C"), low('ÉB' collate pg_c_utf8), low('ÉB' collate "C"); select distinct low(x), low(y), low(x) from w, generate_series(1, 9);
