-- The order, the uniqueness and the visible rows of index builds.
create table t(a int, b numeric, c char(6), d text, e varchar(9), f timestamp, g uuid, h bytea, i date);
insert into t select i, (i*7919%1000)/7.0-50, 'k'||i%50, md5(i::text), 'v'||i, '2020-01-01'::timestamp + i*'1 hour'::interval, md5((i%77)::text)::uuid, decode(md5(i::text),'hex'), '2020-01-01'::date+i from generate_series(1,2000) i;
begin; savepoint s; insert into t select * from t where a<100; rollback to s; insert into t(a,b) values (5000,'NaN'),(5001,'Infinity'),(5002,'-Infinity'),(5003,null); commit;
begin; insert into t select * from t where a<50; rollback;
update t set d='x'||a where a%10=0;
delete from t where a%100=7;
create unique index t_a on t(a);
create unique index t_a2 on t(a desc, b nulls first);
create index t_b on t(b); create index t_bd on t(b desc nulls last); create index t_c on t(c); create index t_d on t(d desc); create index t_f on t(f); create index t_g on t(g,a); create index t_h on t(h); create index t_i on t(i) where a>500; create index t_x on t((a%13), lower(e));
set enable_seqscan=off; set enable_sort=off; set enable_bitmapscan=off;
select md5(string_agg(coalesce(b::text,'-'),',')) from (select b from t order by b) s;
select md5(string_agg(coalesce(b::text,'-'),',')) from (select b from t order by b desc nulls last) s;
select md5(string_agg(a||'',',')) from (select a from t order by g,a) s;
select md5(string_agg(coalesce(d,'-'),',' )) from (select d from t order by d collate "C" desc) s;
select count(*), sum(a) from t where b between -10 and 3; select count(*), sum(a) from t where c='k7'; select count(*) from t where a%13=5 and lower(e)>'v2';
reset all;
insert into t(a,b) values (5004,null);
alter table t add primary key (a);
\d t
create table n(a int, b text); insert into n values (1,'x'),(null,'y'); alter table n add primary key(a); update n set a=2 where a is null; alter table n add primary key(a); \d n
create table c(a char(4), t text); insert into c values ('ab','q'),('ab  ','r'); alter table c add primary key(a); alter table c add unique(a,t); alter table c add exclude using btree (a with =);
begin; create table g(a int, b numeric); insert into g select i, i/3.0 from generate_series(1,3000) i; savepoint z; insert into g values (5,5); rollback to z; alter table g add primary key(a); create unique index on g(b); commit; select count(*) from g where a between 5 and 90;
begin; insert into g values (7000,1),(7001,1); create unique index on g(b); rollback; select count(*) from g;
create table gp(a int, b int) partition by hash(a); create table gp0 partition of gp for values with (modulus 2, remainder 0); create table gp1 partition of gp for values with (modulus 2, remainder 1); insert into gp select i,i%10 from generate_series(1,500) i; insert into gp values (null,1); alter table gp add primary key(a); delete from gp where a is null; alter table gp add primary key(a); insert into gp values (3,3);
