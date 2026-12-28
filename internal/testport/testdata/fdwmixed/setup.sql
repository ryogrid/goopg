-- The tables of the scripts in this directory, for one server (one = on) or for a
-- coordinator with two shards. self, shard1 and shard2 are connection strings.
\set ON_ERROR_STOP on
set client_min_messages = warning;
\set acc 'id int, grp int, name text, val numeric(12,2), f float8, note varchar(10)'
\set item 'id int, line int, qty int, price numeric(10,2), day date'
\set mv 'k int, v text, twice int generated always as (k * 2) stored, d int default 7, at timestamptz default \'2024-05-01 12:00+00\''
\set ty 'p int, id int, f8 float8, f4 float4, n numeric, ts timestamp, tz timestamptz, d date, t time, iv interval, b bytea, ia int[], ta text[], j jsonb, js json, u uuid, bo bool, ch char(5), vc varchar(20), i8 int8, ip inet, bi varbit, r int4range'
\set tx 'id int, c text collate "C", u text'
create table acc (:acc) partition by hash (id);
create table item (:item) partition by hash (id);
create table mv (:mv) partition by range (k);
create table ty (:ty) partition by list (p);
create table tx (:tx) partition by hash (id);
create table loc (id int primary key, label text);
\if :one
select format('create table %s_%s partition of %1$s for values with (modulus 4, remainder %2$s)', t, r)
	from unnest('{acc,item,tx}'::text[]) t, generate_series(0, 3) r \gexec
create table mv_1 partition of mv for values from (minvalue) to (100);
create table mv_2 partition of mv for values from (100) to (maxvalue);
create table ty_1 partition of ty for values in (1);
create table ty_2 partition of ty for values in (2);
\else
create extension postgres_fdw;
create server s1 foreign data wrapper postgres_fdw options (host '127.0.0.1', port :'port1', dbname :'db');
create server s2 foreign data wrapper postgres_fdw options (host '127.0.0.1', port :'port2', dbname :'db');
create user mapping for current_user server s1 options (user 'postgres', password_required 'false');
create user mapping for current_user server s2 options (user 'postgres', password_required 'false');
select format('create foreign table %s_%s partition of %1$s for values with (modulus 4, remainder %2$s) server s%s', t, r, r / 2 + 1)
	from unnest('{acc,item,tx}'::text[]) t, generate_series(0, 3) r \gexec
create foreign table mv_1 partition of mv for values from (minvalue) to (100) server s1;
create foreign table mv_2 partition of mv for values from (100) to (maxvalue) server s2;
create foreign table ty_1 partition of ty for values in (1) server s1;
create foreign table ty_2 partition of ty for values in (2) server s2;
\c :shard1
create table acc_0 (:acc); create table acc_1 (:acc); create table item_0 (:item); create table item_1 (:item);
create table tx_0 (:tx); create table tx_1 (:tx); create table mv_1 (:mv, check (k < 100)); create table ty_1 (:ty);
\c :shard2
create table acc_2 (:acc); create table acc_3 (:acc); create table item_2 (:item); create table item_3 (:item);
create table tx_2 (:tx); create table tx_3 (:tx); create table mv_2 (:mv, check (k >= 100)); create table ty_2 (:ty);
\c :self
\endif
set client_min_messages = warning;
insert into acc select g, g % 17, 'name ' || (g * 7919) % 2003, (g * 37 % 10007) / 100.0, g / 7.0::float8, case when g % 5 > 0 then 'n' || g % 50 end from generate_series(1, 1000) g;
insert into item select g / 3 + 1, g % 3, g % 50, (g * 131 % 100000) / 100.0, date '2024-01-01' + g % 365 from generate_series(0, 2999) g;
insert into mv (k, v) select g * 10, 'v' || g from generate_series(1, 19) g;
insert into tx select g, w || case when g % 2 = 0 then upper(w) else '' end, w || g % 3 from (select row_number() over ()::int g, w from
	unnest('{a,B,b,A,_x,-y,"a b",ab,Ab,aB,é,e,E,z,Z,ä,"",0,10,9,ß,ss,"a-b","a_b",日本,にほん,~}'::text[]) w, generate_series(1, 2)) s;
insert into loc select g, 'l' || g from generate_series(0, 16) g;
\if :one
alter table mv_1 add primary key (k); alter table mv_2 add primary key (k);
select format('alter table acc_%s add primary key (id); alter table item_%1$s add primary key (id, line)', r) from generate_series(0, 3) r \gexec
\else
\c :shard1
alter table acc_0 add primary key (id); alter table acc_1 add primary key (id); alter table item_0 add primary key (id, line); alter table item_1 add primary key (id, line);
alter table mv_1 add primary key (k); vacuum analyze;
\c :shard2
alter table acc_2 add primary key (id); alter table acc_3 add primary key (id); alter table item_2 add primary key (id, line); alter table item_3 add primary key (id, line);
alter table mv_2 add primary key (k); vacuum analyze;
\c :self
\endif
analyze acc; analyze item; analyze mv; analyze tx; analyze loc;
