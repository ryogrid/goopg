-- A row constructor over the columns of a row that an outer join has made of NULLs is a
-- row of NULLs. The row of the table itself is NULL.
create table nera (a int);
create table nerb (a int, b int);
insert into nera values (1), (2);
insert into nerb values (1, null), (5, 6);
select x.a, (s.a, s.b), (s.a, s.a)::text, row(s.b), (s.a, s.b) is null from nera x left join (select a, b from nerb offset 0) s on s.a = x.a order by 1;
select x.a, (s.a, s.b), (s.a, s.a)::text, row(s.b), (s.a, s.b) is null from nera x left join nerb s on s.a = x.a order by 1;
select x.a, s, s::text, s is null from nera x left join nerb s on s.a = x.a order by 1;
select x.a, s, s::text, s is null from nera x left join (select a, b from nerb offset 0) s on s.a = x.a order by 1;
select count((s.a, s.b)), count(s), json_agg(row(s.a, s.b)), array_agg((s.a, s.b)) from nera x left join (select a, b from nerb offset 0) s on s.a > x.a + 9;
select to_json((s.a, s.b)), coalesce((s.a, s.b)::text, 'none'), coalesce(s::text, 'none') from nera x left join (select a, b from nerb offset 0) s on false;
select distinct (s.a, s.b) from nera x full join (select a, b from nerb offset 0) s on s.a = x.a order by 1;
drop table nera, nerb;
