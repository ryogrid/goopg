-- Arrays, records and ranges: one value whatever the settings, for storage, indexes, comparisons and PL/pgSQL.
\set SHOW_CONTEXT never
set timezone = 'UTC';
create type ct as (ts timestamptz, d date, r regclass, i interval, b bytea, f float8);
create type fr as range (subtype = float8);
create table k (id int, tza timestamptz[], da date[], ra regclass[], ia interval[], ba bytea[], fa float8[], c ct, ca ct[], tr tstzrange, dr daterange[], fg fr);
insert into k values (1, '{2020-07-03 04:05:06+00,NULL}', '{2020-07-03}', '{pg_class,pg_type}', '{1 mon -2 days}', '{"\\x01ff"}', '{0.1,1e20}',
  row('2020-07-03 04:05:06+00', '2020-07-03', 'pg_class', '1 day', '\x02', '0.1'), array[row('2020-07-03 04:05:06+00', '2020-07-03', 'pg_class', '1 day', '\x02', '0.1')::ct],
  '[2020-07-03 04:05:06+00,infinity)', '{"[2020-07-03,2020-07-05)"}', '[0.1,0.30000000000000004)');
create index on k (tza);
set datestyle = 'SQL, DMY'; set timezone = 'America/New_York'; set intervalstyle = sql_standard; set extra_float_digits = 0; set bytea_output = escape;

-- storing values that were read or written under these settings
insert into k select 2, tza, da, ra, ia, ba, fa, c, ca, tr, dr, fg from k where id = 1;
insert into k select 3, tza::text::timestamptz[], da::text::date[], ra::text::regclass[], ia::text::interval[], ba::text::bytea[], fa, c::text::ct, ca::text::ct[], tr::text::tstzrange, dr::text::daterange[], fg::text::fr from k where id = 1;
insert into k (id, c) values (4, row('03/07/2020 04:05:06', '03/07/2020', 'k', '1 day', '\x02', '0.1'));
insert into k (id, tza, da, ra, tr) values (5, '{03/07/2020 04:05:06}', '{03/07/2020}', '{k}', '[03/07/2020 04:05:06,)');
copy k from stdin;
6	{"03/07/2020 00:05:06 EDT",NULL}	{03/07/2020}	{pg_class,pg_type}	{"1 mon -2 days"}	{"\\\\x01ff"}	{0.1,1e+20}	("03/07/2020 00:05:06 EDT",03/07/2020,pg_class,"1 day","\\\\x02",0.1)	{"(\\"03/07/2020 00:05:06 EDT\\",03/07/2020,pg_class,\\"1 day\\",\\"\\\\\\\\x02\\",0.1)"}	["03/07/2020 00:05:06 EDT",infinity)	{"[03/07/2020,05/07/2020)"}	[0.1,0.30000000000000004)
\.
select * from k order by id;
select b.id, a.tza = b.tza, a.da = b.da, a.ra = b.ra, a.ia = b.ia, a.ba = b.ba, a.c = b.c, a.tr = b.tr, a.dr = b.dr from k a, k b where a.id = 1 order by b.id;

-- literals in comparisons
select id from k where tza = '{03/07/2020 00:05:06 EDT,NULL}' order by id;
select id from k where ra = '{pg_class,pg_type}'::regclass[] order by id;
select id from k where 'pg_class'::regclass = any(ra) order by id;
select id from k where tr @> '2020-07-04'::timestamptz order by id;
select id from k where c = row('03/07/2020 00:05:06 EDT', '03/07/2020', 'pg_class', '1 day', '\x02', '0.1')::ct order by id;
set enable_seqscan = off;
select tza from k where tza = '{03/07/2020 00:05:06 EDT,NULL}';
create table pn (d date[] primary key);
insert into pn values ('{03/07/2020}'), ('{04/07/2020}'::date[]);
insert into pn select '{05/07/2020}'::date[];
select * from pn where d = '{03/07/2020}';
select * from pn where d = '{03/07/2020}'::date[];
select * from pn where d = '{04/07/2020}';
delete from pn where d = '{03/07/2020}';
reset enable_seqscan;
create table pk (d date[] primary key) partition by hash (d);
create table pk0 partition of pk for values with (modulus 1, remainder 0);
insert into pk values ('{03/07/2020}');
select * from pk where d = '{03/07/2020}';

-- the type of results
select array_cat(da, da), array_append(da, da[1]), array_prepend(da[1], da), array_remove(da, null), array_fill(da[1], array[2]), da || da[1] from k where id = 1;
select array(select unnest(tza) from k where id = 1), array[tza, tza], (array[tza, tza])[2][1], tza[1:1] from k where id = 1;
select max(tza), min(da) from k;
select t.* from k, unnest(tza, ra, ia, fa, ba) with ordinality t where id = 1;
select * from unnest('{03/07/2020}'::date[]);
prepare p (timestamptz[], ct, date[], regclass) as select $1, $2, $3, $4;
execute p ('{03/07/2020}', '(03/07/2020,,k,,,)', '{05/07/2020}', 'k');
create function fd(date[]) returns date[] language sql as 'select $1';
select fd('{05/07/2020}');
create function fc(ct) returns ct language sql as 'select $1';
select fc(c), (fc(c)).ts from k where id = 1;
update k set tza[2] = '09/07/2020' where id = 1 returning tza, c;

-- PL/pgSQL
do $$ declare b timestamptz[]; c1 ct; rr regclass[]; d daterange; begin
 select tza from k where id = 1 into b; select ra from k where id = 1 into rr; c1 := (select c from k where id = 1);
 raise notice '% % % %', b, c1, c1.ts, rr;
 b[3] := '04/07/2020'; c1.ts := '05/07/2020'; c1.r := 'k'; raise notice '% %', b, c1;
 d := '[03/07/2020,05/07/2020)'; raise notice '%', d;
 rr := rr || 'k'::regclass; raise notice '% %', rr, rr[3];
end $$;
do $$ declare b date[] := '{05/07/2020}'; x text; d date; begin
 d := b[1]; x := b[1]; raise notice '% % %', b[1], d, x; x := b; raise notice '% %', x, b[1] || 'x'; raise notice '% %', b || d, b[1:1];
end $$;
do $$ declare c ct := row('05/07/2020', '05/07/2020', 'k', null, null, null); r record; begin r := c; raise notice '% %', r, c; raise notice '% %', c.r, c.d + 1; end $$;

-- changing the type of a column
alter table k alter da type text;
select da from k where id = 1;
copy k (id, tza, ra, ia, ba, fa) to '/dev/null' (format binary);
-- parameters without a type, and with a polymorphic one
create function outer_f(int) returns int as $$ begin return $1 + 1; end $$ language plpgsql;
create function outer_g(int) returns int as $$ declare r int; begin r := outer_f($1); return r; end $$ language plpgsql;
select outer_g(10);
create table int4_t(f1 int);
insert into int4_t values (0), (-123456), (-2147483647);
create function cleast_accum(anycompatible, variadic anycompatiblearray) returns anycompatible language sql as 'select least($1, min($2[i])) from generate_subscripts($2, 1) g(i)';
create aggregate cleast_agg(variadic items anycompatiblearray) (stype = anycompatible, sfunc = cleast_accum);
select cleast_agg(4.5, f1) from int4_t;
