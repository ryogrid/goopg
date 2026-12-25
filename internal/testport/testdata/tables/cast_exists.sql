-- A cast that does not exist is an error of parse analysis (transformTypeCast).
select 1::date;
select 1.5::date;
select date '2020-01-01'::int;
select array[1,'2020-01-01']::date[];
select '{1}'::int[]::date[];
select '{1}'::int[]::int;
select now()::int4;
select 1::char(3), 'a'::"char"::int, 5::bit(4), true::int, '1'::text::int;
create function cf(n int) returns date language plpgsql as $$ begin return n::date; end $$;
select cf(1);
-- every pair of built-in types: the types to which a type can be cast
create table pairs(a text, b text, ok bool);
do $$
declare p record;
begin
	for p in with t as (select format_type(oid, null) n from pg_type where typnamespace = 'pg_catalog'::regnamespace
			and typtype in ('b','r','m') and typelem = 0 and typisdefined and typname not like 'pg\_%')
		select a.n a, b.n b from t a, t b loop
		begin
			execute format('select null::%s::%s', p.a, p.b);
			insert into pairs values (p.a, p.b, true);
		exception when cannot_coerce then
			insert into pairs values (p.a, p.b, false);
		end;
	end loop;
end $$;
select a, string_agg(b, ', ' order by b collate "C") from pairs where ok and a <> b group by a order by a collate "C";
select count(*) from pairs;
-- an index on varchar serves an array of text, whatever its elements need as quotes
create table vx(i int, v varchar(3));
insert into vx select g, 'z'||(g%90) from generate_series(1,5000) g;
create index vx_v on vx(v);
analyze vx;
select count(*) from vx where v = any('{z1,"z 2",NULL,z3}'::text[]);
select count(*) from vx where v = any('{}'::text[]);
