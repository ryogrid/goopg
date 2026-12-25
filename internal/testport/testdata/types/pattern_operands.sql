create domain dt as text; create domain di as int; create type mood as enum('a','b'); create table rx(a int, b text, c char(3), n name, q "char", y bytea, d dt, i di, m mood, j jsonb, t date, u uuid);
insert into rx values (1,'a','a','a','a','a','a',1,'a','1','2020-1-1',null);
select a ~ '1' from rx; select b ~ 'a', c ~ 'a', n ~ 'a', q ~ 'a', d ~ 'a' from rx; select b ~ n, b ~* c, b !~ b, b !~* d, c ~ c, n ~ n from rx; select b ~ q from rx;
select y ~ 'a' from rx; select i ~ '1' from rx; select m ~ 'a' from rx; select j ~ '1' from rx; select t ~ '2' from rx; select u !~ 'a' from rx; select b ~ a from rx; select b ~ 1 from rx; select 1 !~* 'a'; select true ~ 'a'; select '1' ~ 1; select null ~ 'a', 'a' ~ null; select 1.5 ~* '1'; select a like '1' from rx; select y like 'a', y not like '\\x' from rx; select y ilike 'a' from rx; select t like '2' from rx; select m like 'a' from rx;select true not ilike 'a';
prepare z as select $1 ~ 'a'; execute z('ab'); prepare z2(int) as select $1 ~ 'a'; 
do $$ declare k int := 3; begin if k ~ '3' then raise notice 'y'; end if; end $$;
do $$ declare k text := 3; begin if k ~ '3' then raise notice 'y'; end if; if k::name ~* k then raise notice 'z'; end if; end $$;
select relname ~ 'pg_cl' from pg_class where relname ~ '^pg_class$' and relkind ~ 'r';
drop table rx; drop type mood; drop domain dt, di;
