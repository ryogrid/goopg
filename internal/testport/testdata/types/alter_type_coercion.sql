create table i1(a interval hour to minute, b interval minute, c interval year, d interval second(1), e interval(2), f interval minute[], g interval day to hour);
insert into i1 values ('2','3','4','1.234','1.234','{2,3}','5');
insert into i1 values ('2'::text::interval,'3:4:5','4-5','1.234'::interval,'1.236'::interval,null,'1 5:06:07');
copy i1 from stdin;
2	3	4	1.234	1.236	{2,3}	5
\.
select * from i1; update i1 set a = '7', b='1 day 00:03:09'; select * from i1;
copy i1 to stdout with; copy i1 to stdout with csv;
insert into i1(a) values ('x'); insert into i1(a) values ('2 bla');
create table ad(a int[] default '{1}', b varchar(3), c numeric(5,2)[], e text, i int);
insert into ad values (default,'abc','{1.23}','5',4);
alter table ad alter a type int; alter table ad alter i type int[]; alter table ad alter c type numeric(4,1); alter table ad alter c type numeric(4,1)[]; select * from ad;
alter table ad alter e type integer; alter table ad alter e type numeric(5,2); alter table ad alter e type int using e::int; alter table ad alter b type int using b; alter table ad alter b type boolean using i; alter table ad alter i type boolean; alter table ad alter i type "char"; alter table ad alter i type text; alter table ad alter i type xml;
alter table ad alter "e" type timestamp(3) with time zone;
create type en as enum('a','b'); create type co as (x int, y text); create domain dm as int check (value > 0);
alter table ad add f text default 'a'; alter table ad alter f type en; alter table ad alter f drop default; alter table ad alter f type en using f::en; alter table ad alter f type co; alter table ad alter f type varchar(1); alter table ad alter f type co using row(1,f); alter table ad alter f type co using row(1,f)::co;
alter table ad alter e type dm; update ad set e=-1; alter table ad alter e type dm using -1; select * from ad; \d ad
drop table i1, ad; drop type en; drop type co; drop domain dm;
