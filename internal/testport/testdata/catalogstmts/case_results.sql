set timezone='Asia/Tokyo';
select case when true then '2020-1-1' else now() end;
select case when true then '2020-1-1' else now() end + interval '1 day', case when true then '1:2' else interval '1 day' end;
select case when false then 1 else 'x' end;
values ('2020-1-1'), (date '2020-01-02');
select x from (values (1,'2020-1-1'),(2,null)) v(a,x) where x = '2020-1-1';
create table ja(a int, s smallint, b bigint, n numeric(5,2), d date, c timestamptz, t text, v varchar(5), f float8, e int[], j jsonb, o boolean);
insert into ja values (1,2,3,4.5,'2020-01-01','2020-01-01','x','y',1.5,'{1}','{"a": 1}',true);
select case when a=1 then '7' else s end, case when a=2 then b else '8' end, case when a=1 then '9.1' else n end, case when a=1 then '2020-2-3' else d end, case when a=1 then 'q' else v end, case when a=1 then '1e3' else f end, case when a=1 then '{ 1 , 2 }' else e end, case when a=1 then '{"b":2,"a":1}' else j end, case when a=1 then 'no' else o end from ja;
select sum(case when a=1 then '7' else s end), max(case when a=1 then '2020-2-3' else d end), sum(case when a = 1 then '0' else n end) from ja;
select case when count(*) > 0 then '5' else sum(b) end, max(case when a=1 then '2020-2-3' end) from ja group by a;
select case when row_number() over () = 1 then '2020-2-3' else d end from ja;
select case a when '1' then 'x' else d end from ja;
select a from ja where case when a = 1 then '2020-2-3' else d end > '2020-02-02';
select pg_typeof(case when a=1 then '7' else s end), pg_typeof(case when a=1 then s else b end) from ja;
drop table ja;

create table jb(a int, s smallint, b bigint, n numeric(5,2), f float4, d date, c timestamp);
insert into jb values (1,2,3000000000,4.55,1.5,'2020-01-01','2020-01-01 10:00'),(2,2,3000000000,4.55,1.5,'2020-01-01','2020-01-01 10:00');
create table jc as select case when a=1 then s else b end x, case when a=1 then a else n end y, case when a=1 then a else f end z, case when a=1 then d else c end w from jb;
\d jc
select * from jc;
select case when a=1 then d else c end w, case when a=1 then a else n end/2 from jb;
drop table jb, jc;
create type jen as enum('a','b'); create domain jdo as int check (value > 0);
create table je(a int, e jen, d jdo, v varchar(3), c char(4), t text, ia int[], na numeric[]);
insert into je values (1,'a',5,'abc','ab','xyz','{1}','{1.5}');
select case when a=1 then 'b' else e end, case when a=1 then d else a end, case when a=1 then c else t end || '|', case when a=1 then v else c end || '|', case when a=1 then v else 'long text' end, case when a=1 then ia else na end, case when a=1 then d else 2.5 end from je;
create table jf as select case when a=1 then v else 'long text' end x, case when a=1 then v else t end y, case when a=1 then c end z, case when a=1 then d else 3 end w, case when a=1 then e else 'b' end s from je;
\d jf
drop table je, jf; drop type jen; drop domain jdo;
