-- P18-169: an array of char(n) is bpchar[], not "char"[]: its elements keep their characters
create table a(id int, c char(4), ca char(4)[]); insert into a values (1, 'ab', '{ab,abc}'), (2, 'abc', '{ab}'), (3, 'x', '{x}'); create index on a (ca); create index on a (c);
set enable_seqscan = off;
select * from a where ca = '{ab,abc}'; select * from a where ca > '{ab}'; select * from a where c in ('ab', 'abc'); select * from a where c = any ('{ab,abc}');
prepare p(char(4)[]) as select * from a where ca = $1; execute p('{ab,abc}');
prepare p1(char(4)[]) as select * from a where c = any ($1); execute p1('{ab,abc}'); set plan_cache_mode = force_generic_plan; execute p1('{ab,abc}'); execute p('{ab,abc}');
prepare p2 as select * from a where c = any ($1); execute p2('{ab,abc}'); prepare p3 as select * from a where ca = $1; execute p3('{ab,abc}');
reset enable_seqscan;
select * from (values ('{ab,cd}'::char(4)[]), (null), ('{abc}')) v(x); select * from a where (id, ca) in (values (1, '{ab,abc}'::char(4)[]), (2, '{ab}'));
insert into a values (4, null, '{abcd}'), (5, 'a', array['a', 'bcd']); alter table a alter ca type char(3)[] using ca::char(3)[]; select * from a; alter table a alter ca type char(6)[]; select * from a; alter table a add n char(3)[] default '{ab,c}', add m char(3)[] default array['ab'::char(2), 'c']; select id, n, m from a where id = 1;
create domain dc as char(4)[]; create table d(x dc, y dc[]); insert into d values ('{ab,abc}', array['{ab,abc}'::dc]); select * from d; select '{ab,abc}'::dc;
do $$ declare x char(4)[]; y char(4)[] := '{ab,abc}'; z dc := '{ab,abc}'; t text; b bpchar[]; r a%rowtype; k a.ca%type; begin x := y; raise notice '%', x; select ca into x from a where id = 1; raise notice '%', x; x := array['ab', 'abc']; raise notice '%', x; x := array['ab'::char(4), 'abc']; raise notice '%', x;
z := x; raise notice '%', z; x := z; raise notice '%', x; b := x; raise notice '%', b; x := b; t := x; raise notice '% %', x, t; x := t; raise notice '%', x; x[3] := 'abc'; raise notice '%', x; select * into r from a where id = 1; raise notice '%', r; k := r.ca; raise notice '%', k; r.ca := x; raise notice '%', r; foreach t in array x loop raise notice '<%>', t; end loop; end $$;
create function f(char(4)[]) returns char(4)[] language plpgsql as 'declare x char(4)[] := $1; begin return x; end'; select f(ca), f('{ab,abc}'), f(array['ab','abc']) from a;
create function g(char(4)[]) returns char(4)[] language sql as 'select $1'; select g(ca), g('{ab,abc}'), g(array['ab','abc']) from a;
create type ct as (p char(4)[], q int); select ('{ab}', 1)::ct, row(array['ab','abc'], 1)::ct; select (row(ca, id)::ct).p from a;
select array_agg(c), array_agg(ca) filter (where cardinality(ca) = 2) from a; select coalesce(ca, '{ab,abc}'), nullif(ca, '{x}'), case when id > 1 then ca else '{ab,abc}' end, greatest(ca, '{ab,abc}') from a;
create table t2(x text[], y text); insert into t2 values ('{ab,abcdefg}', '{ab,abcdefg}'); select x::dc, y::dc, x::char(4)[]::dc from t2;
create table u(ca char(4)[]); insert into u values ('{ab,abc}'), ('{ab}'), ('{a,NULL}'), ('{}'), (null), ('{{a,b},{c,d}}'); create index ui on u (ca); vacuum analyze u; set enable_seqscan = off; set enable_bitmapscan = off;
select ca from u order by ca; select ca from u where ca > '{ab}'; select ca from u where ca = '{ab,abc}'; explain (costs off) select ca from u where ca = '{ab,abc}'; select ca from u where ca = '{{a,b},{c,d}}' or ca = '{a,NULL}';
create table w(b bpchar[], c "char"[]); insert into w select ca, ca::text[]::"char"[] from u; create index on w (b); create index on w (c); select * from w where b = '{ab,abc}'; select * from w where c = '{ab,abc}'; select * from w where b = '{ab   ,"abc "}';
do $$ declare t text[]; c char(4)[] := '{ab,abc}'; v varchar(3)[]; begin t := c; raise notice '%', t; v := c; raise notice '%', v; c := v; raise notice '%', c; c := t; raise notice '%', c; end $$;
reset enable_seqscan; reset enable_bitmapscan; reset plan_cache_mode;
-- NULL elements, dimensions and bounds
create table m(id int, x char(3)[], y char(3)[] default '{{ab,NULL},{c,d}}'); insert into m(id, x) values (1, '{ab,NULL,"NULL",""}'), (2, '[2:3]={ab,abc}'), (3, '{{{a},{bc}}}'), (4, null), (5, array[['a', null], ['bc', 'd']]);
update m set x = x || y where id = 5; update m set x[1] = 'xy' where id = 1; update m set x[5:6] = '{q,r}' where id = 1; select *, array_dims(x), x[1], x[2:2] from m order by id;
insert into m(id, x) values (6, '{abcd}'); insert into m(id, x) values (6, '{"abc  "}'); select x, length(x[1]), octet_length(x[1]) from m where id = 6; insert into m(id, x) values (7, 'ab');
select id, x from m where 'ab' = any (x) order by id; select id from m where x @> '{ab}' order by id; select id from m where x && array['bc']::char(3)[] order by id; select x from m group by x order by x;
select unnest(x) || '|' from m where id = 1; select array_position(x, 'xy'), array_remove(x, 'xy'), array_replace(x, 'q', 'abc'), array_to_string(x, ',', '*'), to_json(x) from m where id = 1;
-- COPY
copy m to stdout; copy m(id, x) from stdin;
8	{ab,NULL,c}
9	{{a,b},{c,d}}
10	{abcd}
\.
copy m(id, x) from stdin;
8	{ab,NULL,c}
9	{{a,b},{c,d}}
\.
copy m(id, x) from stdin csv;
10,"{ab,""a,b""}"
\.
select id, x from m where id > 7 order by id; copy (select x, y from m where id > 7 order by id) to stdout csv;
-- both types in the catalogs
create table k(a char(3)[], b bpchar[], c "char"[], d character[], e "char", f character varying(2)[]);
select attname, atttypid, atttypmod, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'k'::regclass and attnum > 0 order by attnum;
insert into k values ('{ab,abc}', '{ab,abcde}', '{a,b}', '{a,b}', 'x', '{a,ab}') returning *; insert into k(c) values ('{ab,cd}') returning c; insert into k(d) values ('{ab}');
select a::"char"[], a::bpchar[], b::char(2)[], c::bpchar[], c::char(2)[], a::text[], a::varchar(2)[], pg_typeof(a), pg_typeof(c), pg_typeof(a || 'x'::char(2)) from k where a is not null;
update k set b = a, a = b::char(3)[] where a is not null returning *; update k set c = a::text[]::"char"[] where a is not null returning c;
create table k2 as select a, b, c, (a || b)::bpchar[] as d from k; select attname, atttypid, atttypmod from pg_attribute where attrelid = 'k2'::regclass and attnum > 0 order by attnum; select * from k2;
-- defaults, generated columns, triggers, partitions, MERGE and unique keys
create table g(id int primary key, x char(3)[] default array['ab', 'c'], z char(4)[] generated always as (x || 'q'::char(4)) stored, check (x <> '{bad}')); insert into g(id) values (1); insert into g(id, x) values (2, '{abc}'); insert into g(id, x) values (3, '{bad}'); select * from g;
create function gt() returns trigger language plpgsql as 'begin new.x := new.x || old.x; return new; end'; create trigger gt before update on g for each row execute function gt(); update g set x = '{xy}' returning *;
merge into g using (values (1, '{mn}'::char(3)[]), (9, '{op}')) v(i, a) on g.id = v.i when matched then update set x = v.a when not matched then insert (id, x) values (v.i, v.a); select * from g order by id;
create table pt(id int, x char(3)[]) partition by list (x); create table pt1 partition of pt for values in ('{ab,abc}', '{a}'); create table pt2 partition of pt default; insert into pt values (1, '{ab,abc}'), (2, '{ab}'), (3, '{a}'); select tableoid::regclass, * from pt order by id; select id from pt where x = '{ab,abc}';
create table pk(x char(3)[] primary key); insert into pk values ('{ab,abc}'); insert into pk values ('{ab,abc}'); update pk set x = '{abc,ab}' where x = '{ab,abc}';
insert into pk values ('{abc,ab}') on conflict (x) do update set x = '{zz}'; select * from pk;
create domain dv as varchar(3)[]; create domain dq as "char"[]; create domain du as bpchar[]; create domain dn as dc;
select typname, case when typname <> 'dn' then typbasetype end as base, typtypmod, format_type(typbasetype, typtypmod) from pg_type where typname in ('dc', 'dv', 'dq', 'du', 'dn') order by 1; select '{ab}'::dq, '{ab  }'::du, '{ab}'::dn;
create type cs as (p char(4)[], q "char"[], r dc); select row('{ab,abc}', '{ab,b}', '{xyz}')::cs;
create function ft(char(4)[], "char"[], out char(2)[], out "char"[]) language sql as 'select $1, $2'; select proargtypes, proallargtypes, pg_get_function_arguments(oid), pg_get_function_result(oid) from pg_proc where proname = 'ft'; select ft('{ab}', '{ab}'), (ft('{abc}', '{b}')).*;
create view vw as select id, ca as x, '{ab,abc}'::char(4)[] as y from a where ca <> '{x}'::char(4)[]; select * from vw; select pg_get_viewdef('vw');
