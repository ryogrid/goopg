package testport

import "testing"

// TestPort_EvaluationErrorsAreRaised: an error raised by a generated column, a
// MERGE condition, an aggregate's FILTER or ORDER BY, an index predicate or a
// CHECK fails the statement, and an expression that is never reached does not.
func TestPort_EvaluationErrorsAreRaised(t *testing.T) {
	sameAsPG(t, `
create table gt(id int primary key, a int, b int generated always as (100/a) stored);
insert into gt values (1,5) on conflict (id) do update set a=excluded.a;
select * from gt;
insert into gt values (1,4) on conflict (id) do update set a=excluded.a;
insert into gt values (1,0) on conflict (id) do update set a=excluded.a;
insert into gt values (2,0) on conflict (id) do update set a=excluded.a;
select * from gt;
create table mt(a int, b int);
create table ms(a int, b int);
insert into mt values (1,1),(2,2),(3,0);
insert into ms values (1,10),(2,0),(3,5),(9,0);
merge into mt using ms on mt.a=ms.a when matched and 1/ms.b=1 then delete when matched then update set b=77;
select * from mt order by 1;
merge into mt using ms on mt.a=ms.a and 1/ms.b>0 when matched then delete;
merge into mt using ms on mt.a=ms.a when matched then update set b=1/ms.b;
merge into mt using ms on mt.a=ms.a when not matched and 1/ms.b=1 then insert values(ms.a,ms.b);
merge into mt using ms on mt.a=ms.a when matched then update set b=5 returning 1/(mt.a-1);
delete from ms where a=1;
merge into mt using ms on mt.a=ms.a when not matched by source and 1/(mt.a-1)=1 then delete;
merge into mt using ms on mt.a=ms.a when not matched by source then update set b=1/(mt.a-1);
select * from mt order by 1;
merge into gt using ms on gt.id=ms.a-1 when matched then update set a=0;
merge into gt using ms on gt.id=ms.a-1 when matched then update set a=2 returning gt.*;
merge into gt using ms on gt.id=ms.a-1 when not matched then insert values (ms.a, 5) returning gt.*;
select count(*) filter (where 1/a > 0) from (values(0),(1)) v(a);
select string_agg('x', (1/a)::text) from (values(0),(1)) v(a);
select string_agg('x'::bytea, (1/a)::text::bytea) from (values(0),(1)) v(a);
select array_agg(a order by 1/a) from (values(0),(1)) v(a);
select count(distinct 1/a) from (values(0),(1)) v(a);
select percentile_cont(0.5) within group (order by 1/a) from (values(0),(1)) v(a);
select mode() within group (order by 1/a) from (values(0),(1)) v(a);
select rank(1) within group (order by 1/a) from (values(0),(1)) v(a);
select regr_count(a,1/a) from (values(0),(1)) v(a);
select a,sum(1/a) over (order by a) from (values(0),(1)) v(a);
select a,lag(a,1/a) over (order by a) from (values(0),(1)) v(a);
select a from (values(1),(1),(0)) v(a) order by 1/nullif(a,5) desc fetch first 1 row with ties;
create table pj(a int, b int);
insert into pj values (1,0),(1,1);
create unique index on pj(a) where 1/b > 0;
create unique index on pj((1/b));
create index on pj((1/b));
create unique index on pj(b) where 1/b > 0;
create table ck(a int check (10/a > 1));
insert into ck values (0);
insert into ck values (3);
insert into ck values(20);
select coalesce(1, 1/0);
select coalesce(null, 2, 1/0);
select exists(select 1/0);
select exists(select 1/a from (values(0)) v(a));
select exists(select 1/0 from pj where a = 1), not exists (select 1/b from pj);
select case when true then 1 else 1/0 end;
select 1 where false and 1/0=1;
select generate_subscripts(array[1,2],1, 1/a=1) from (values(0)) v(a);
select * from generate_subscripts(array[1,2],1,null);
create procedure pp(in a int, out b int) language plpgsql as $$begin b:=a; end$$;
call pp(1, 1/0);
call pp(1/0, null);
create table sp(a int, b int) partition by range(a);
create table sp1 partition of sp for values from (0) to (10) partition by range(b);
create table sp11 partition of sp1 for values from (0) to (10);
insert into sp values (1,1);
merge into sp using (values(1,2)) s(a,b) on sp.a=s.a when matched then update set b=s.b when not matched then insert values(s.a,s.b);
select * from sp;
create table pg1(a int not null, g int not null generated always as (a*2) stored check (g < 10)) partition by list(a);
create table pg11 partition of pg1 for values in (1,2,3,8);
copy pg1 from stdin;
1
2
\.
copy pg1 from stdin;
8
\.
select tableoid::regclass,* from pg1;
create table bs(a int, b int);
insert into bs values (1,1);
merge into bs using (values (2,2)) s(a,b) on bs.a=s.a when not matched by source then do nothing when not matched then insert values (s.a,s.b);
select * from bs order by 1;
merge into bs using (values (1,0),(5,5)) s(a,b) on bs.a=s.a and 1/s.b>0 when matched then delete;
merge into bs using (values (1,1),(5,5)) s(a,b) on 1/(bs.a-s.b)>5 and bs.a=s.a when matched then delete;
create table bt(id int primary key, a int, b int generated always as (a+1) stored);
create function btf() returns trigger language plpgsql as $$begin new.a := new.a*10; return new; end$$;
create trigger btt before insert or update on bt for each row execute function btf();
insert into bt values (1,1) on conflict (id) do nothing returning *;
insert into bt values (1,2) on conflict (id) do update set a=excluded.b returning *;
merge into bt using (values (1,3),(2,4)) s(id,a) on bt.id=s.id when matched then update set a=s.a when not matched then insert values (s.id,s.a) returning bt.*;
select * from bt order by 1;
copy bt(id,b) from stdin;
\.
copy bt to stdout;
create table g(a int, b int generated always as (100/a) stored);
insert into g values (0);
insert into g values (5);
copy g from stdin;
0
\.
copy g from stdin;
4
\.
update g set a=0 where a=5;
select * from g order by 1;
create table g2(a int, b text generated always as (upper('x'||a)) stored, c numeric(6,2) generated always as (a*1.555) stored, d date, e int generated always as (extract(year from d)::int) stored, f varchar(3) generated always as (a::text) stored);
insert into g2(a,d) values (7,'2024-02-03'), (12345,'2020-01-01');
insert into g2(a,d) values (7,'2024-02-03');
select * from g2;
create table pi(a int, b int);
create index pii on pi(a) where 1/b > 0;
insert into pi values (1,0);
insert into pi values (1,1);
`)
}

// TestPort_DomainChecksInDML: INSERT, UPDATE, COPY and MERGE apply the checks of
// a domain and of the domains below it, in PostgreSQL's order.
func TestPort_DomainChecksInDML(t *testing.T) {
	sameAsPG(t, `
create domain d1 as int check (100/value > 5);
create table dt(a d1);
insert into dt values (0);
insert into dt values (50);
insert into dt values (5);
create domain d2 as d1 check (value > 3);
create table dt2(a d2);
insert into dt2 values (2);
insert into dt2 values (50);
insert into dt2 values (5);
update dt2 set a=50;
update dt2 set a=0;
copy dt2 from stdin;
90
\.
create domain dn as int not null;
create domain dn2 as dn check (value<>7);
create table dt3(x int, a dn2);
insert into dt3 values (1,null);
insert into dt3(x) values (1);
insert into dt3 values (1,7);
insert into dt3 values (1,8);
update dt3 set a=null;
create domain di as text check (value in ('a','b'));
create table dt4(a di);
insert into dt4 values ('A');
insert into dt4 values ('a');
insert into dt4 values ('a ');
create domain di2 as di constraint z check (length(value)=1);
create table dt5(a di2);
insert into dt5 values ('c');
insert into dt5 values ('b');
create domain dnn as int check (value is not null);
create table dt6(a dnn, b int);
insert into dt6 values (null,1);
insert into dt6(b) values (1);
insert into dt6 values (1,1);
create domain dnum as numeric check (value in (1.0, 2.50));
create table dt7(a dnum);
insert into dt7 values (1),(2.5);
insert into dt7 values (3);
create domain ddt as date check (value > '2020-01-01');
create table dt8(a ddt);
insert into dt8 values ('2021-01-01');
insert into dt8 values ('2019-01-01');
create domain darr as int[] check (value[1] > 0);
create table dt9(a darr);
insert into dt9 values ('{1,2}');
insert into dt9 values ('{0,2}');
create domain dv as varchar(3) check (value <> 'abc');
create table dt10(a dv);
insert into dt10 values ('abc');
insert into dt10 values ('abcd');
insert into dt10 values ('ab');
create domain ord1 as int constraint z check (value>10) constraint a check (value>5) not null;
create domain ord2 as ord1 constraint b check (value>20);
create table ordt(a ord2);
insert into ordt values (1);
insert into ordt values (7);
insert into ordt values (15);
insert into ordt values (null);
insert into ordt values (25);
merge into ordt using (values(25)) s(a) on ordt.a=s.a when matched then update set a=3;
select * from ordt;
`)
}
