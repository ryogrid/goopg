-- Changes through the coordinator.
\set ON_ERROR_STOP off
\pset null NULL
insert into acc values (2001, 1, 'one', 1.5, 0.1, null); insert into acc (id) values (2002), (2003), (2004), (2005) returning *;
insert into acc select g, g % 3, null, g, g / 3.0::float8, 'x' from generate_series(2010, 2040) g returning id, f;
insert into acc values (2001, 1); insert into acc values (2050), (2051), (2001), (2052); select id from acc where id >= 2041 order by 1;
insert into acc values (2001, 5), (2060, 6) on conflict do nothing returning id; insert into acc values (2001) on conflict (id) do nothing;
insert into acc values (2061, 1, 'long', 1, 1, 'more than ten'); insert into acc values (2062, 1, 'big', 99999999999.5);
insert into acc values (null, 1); insert into item values (7, 0, 1);
update acc set val = val * 2, note = 'u' || grp where id between 2010 and 2016 returning id, val, note;
update acc a set name = l.label || i.qty from loc l, item i where l.id = a.grp and i.id = a.id and i.line = 1 and a.id < 9 returning a.id, a.name, l.label, i.day;
update acc set id = id + 100 where id between 2001 and 2005 returning tableoid::regclass is not null, id; update acc set id = 5 where id = 6;
delete from acc where id > 2100 returning id, note; delete from item using acc where acc.id = item.id and acc.grp = 3 and item.qty < 10 returning item.id, item.line, acc.name;
with d as (delete from acc where id between 2010 and 2040 and id % 2 = 0 returning *), i as (insert into loc select id, 'gone' from d returning id) select count(*), sum(id) from i;
select count(*), sum(id), sum(val), sum(f)::numeric(20,6), count(note) from acc; select count(*), sum(qty) from item;
\echo rows moving between the shards
update mv set k = k + 100 where k < 60 returning k, twice, v, d; select tableoid::regclass::text, count(*), sum(k), sum(twice) from mv group by 1 order by 1;
update mv set k = k - 100 where k > 150 returning k, twice; select k, v, twice, d, at at time zone 'UTC' from mv order by k;
update mv set k = 110 where k = 60; update mv set k = 61, v = 'same shard' where k = 60 returning *; update mv set k = k + 1000 where k in (70, 80, 90, 120) returning k, twice;
insert into mv (k, v, d) values (1, null, default), (300, 'x', null), (2, 'y', 3) returning *; insert into mv (k, twice) values (3, 1); update mv set d = default, v = default where k < 3 returning *;
merge into mv using (values (1, 'm'), (300, 'm'), (301, 'n')) s(k, v) on mv.k = s.k when matched then update set v = s.v when not matched then insert (k, v) values (s.k, s.v);
select k, v, twice from mv order by k; truncate mv; select count(*) from mv;
\if :one
\else
alter server s1 options (add batch_size '10'); alter server s2 options (add batch_size '10');
\endif
\echo batches, COPY
insert into acc select g, g % 7, 'b' || g, g, g, 'b' from generate_series(3000, 3099) g; insert into mv (k, v) select g * 7, 'w' || g from generate_series(0, 40) g;
insert into acc select g from generate_series(3090, 3110) g; insert into acc select g, 9 from generate_series(3090, 3110) g on conflict do nothing; select count(*), sum(grp), count(name) from acc where id >= 3000;
copy acc (id, grp, name, val, f, note) from stdin;
4000	1	a\tb	1.25	1e-10	\N
4001	2	\\N	-3	NaN	
4002	3	é\nü	\N	-Infinity	q
4003	4		0	12345678.123456789	z
\.
copy acc (id, grp, note) from stdin with (format csv, null 'nil');
4010,1,"a,b"
4011,nil,nil
4010,1,dup
\.
select * from acc where id >= 4000 order by id; copy (select id, f, note, name from acc where id >= 4000 order by id) to stdout; copy mv (k, v) from stdin where k > 5;
4	no
500	yes
\.
select count(*), max(k) from mv;
\echo sequence, trigger, defaults of the coordinator
create sequence sq; alter table mv alter k set default nextval('sq'); insert into mv (v) values ('s1'), ('s2'), ('s3') returning k, v, d; select nextval('sq');
create function tg() returns trigger language plpgsql as $$ begin new.v := new.v || '!' || tg_op; return new; end $$; create trigger tb before insert or update on mv for each row execute function tg();
insert into mv (k, v) values (90, 'tr'), (901, 'tr') returning k, v; update mv set v = 'up' where k in (90, 901) returning k, v; update mv set k = 902 where k = 90 returning k, v;
select k, v from mv where k in (90, 901, 902) order by 1;
