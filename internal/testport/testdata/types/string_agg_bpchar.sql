-- string_agg takes text: char(n) loses its padding.
create table g(c char(3), d char(2), i int); insert into g values('a','b',1),('c','d ',2),(null,'x',3),('e','',4);
select string_agg(c,','), string_agg(c,',' order by i desc), string_agg(c||'!','-'), string_agg(distinct c, ',') from g;
select string_agg(c,d) from g; select string_agg(c,d) from g where i<3; select length(string_agg(d,'')) from g group by i>2 order by 1;
select string_agg('x'::char(4),'') over (order by i) from g; select string_agg(c, ',') filter (where i<3), string_agg(i::char(5),'') from g;
explain (verbose, costs off) select string_agg(c,',') from g;
create view vv as select string_agg(c, ',' order by i) s from g; select * from vv; drop view vv;
select pg_typeof(string_agg(c,',')) from g; select string_agg(c::bpchar::varchar, '') from g; drop table g;
