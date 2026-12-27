-- P18-169: an array of char(n) is written to a foreign table with whole elements
create extension postgres_fdw; do $$ begin execute format('create server s foreign data wrapper postgres_fdw options (host %L, port %L, dbname %L)', '127.0.0.1', current_setting('port'), current_database()); execute format('create user mapping for current_user server s options (user %L)', current_user); end $$;
create table a(id int, k int, c char(4), ca char(4)[], b bit(3), ba bit(3)[], v varchar(4), va varchar(4)[], n numeric(6,2), na numeric(6,2)[], t timestamp(0), ta timestamp(0)[]);
insert into a values (1, 0, 'ab', '{a,ab}', b'101', array[b'101'::bit(3)], 'xyz', '{xyz,uvw}', 1.25, '{1.25,3}', '2020-01-01', '{2020-01-01 10:11:12}');
create foreign table fa(id int, k int, c char(4), ca char(4)[], b bit(3), ba bit(3)[], v varchar(4), va varchar(4)[], n numeric(6,2), na numeric(6,2)[], t timestamp(0), ta timestamp(0)[]) server s options (table_name 'a');
explain (verbose, costs off) update fa set ca = ca || c;
update fa set ca = ca || c returning ca; 
explain (verbose, costs off) update fa set ca = ca || c, ba = ba || b, va = va || v, na = na || n, ta = ta || t;
update fa set ca = ca || c, ba = ba || b, va = va || v, na = na || n, ta = ta || t;
select * from a;
explain (verbose, costs off) update fa set ca = array[c, 'abc'], c = 'q'::char(4), va = array[v, v] where ca = array['a','ab','ab','ab']::char(4)[];
update fa set ca = array[c, 'abc'], c = 'q'::char(4), va = array[v, v] where ca = array['a','ab','ab','ab']::char(4)[];
select * from fa where ca = array['ab', 'abc']::char(4)[];
select ca::char(2)[], ca::text[], c::char(1)::text from fa where ca::char(1)[] = '{a,a}' ;
insert into fa (id, ca, ba, va) select id + 1, ca || c, ba || b, va || v from fa returning ca, ba, va;
insert into fa (id, ca) values (10, '{ab,NULL,abc}'), (11, '{{a,b},{cd,NULL}}'), (12, '[2:3]={ab,c}'), (13, '{}'), (14, null) returning id, ca; select id, ca from fa where id >= 10 order by id;
prepare p(char(4)[], int) as update fa set ca = $1 where id = $2 returning ca; execute p('{xyz,xy}', 10); execute p(array['q', null, 'abcd']::char(4)[], 10); set plan_cache_mode = force_generic_plan; execute p('{xyz,xy}', 10);
prepare q(char(4)[]) as select id from fa where ca = $1; execute q('{xyz,xy}'); prepare q2(char(4)[]) as select id from fa where c = any ($1); execute q2('{q,ab}'); explain (verbose, costs off) execute q2('{q,ab}');
update fa set ca = f.ca || 'zz'::char(4) from a f where f.id = fa.id and fa.id = 10 returning fa.ca; do $$ declare w char(4)[] := '{pq,rst}'; begin update fa set ca = w where id = 11; insert into fa(id, ca) values (15, w || 'u'::char(4)); end $$; select id, ca from a where id in (10, 11, 15) order by id;
copy fa(id, ca) from stdin;
20	{ab,abc}
21	{NULL,abcd}
\.
select id, ca from a where id >= 20 order by id; copy (select id, ca from fa where id >= 20 order by id) to stdout;
alter foreign table fa options (add batch_size '10'); insert into fa(id, ca) select 30 + i, array['a' || i, 'abc'] from generate_series(1, 3) i; select id, ca from a where id > 30 order by id;
delete from fa where ca = '{ab,abc}' returning id; select fa.id from fa join a on fa.ca = a.ca where a.id > 30 order by 1;
