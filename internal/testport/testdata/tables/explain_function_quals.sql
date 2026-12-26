-- A condition that is a function call, a COALESCE or a cast has no parentheses.
create table t(a int, b text, c bool);
create function here(int) returns bool language plpgsql immutable as 'begin return true; end';
explain (costs off) select * from t where here(a);
explain (costs off) select a,count(*) from t group by a having here(max(a));
explain (costs off) select a,count(*) from t group by a having here(a+1);
explain (costs off) select * from t where starts_with(b,'x');
explain (costs off) select * from t where here(a) and c;
explain (costs off) select * from t where not here(a);
explain (costs off) select * from t where here(a) is true;
explain (costs off) select * from t where coalesce(c, true);
explain (costs off) select * from t where case when a=1 then c else true end;
explain (costs off) select a,bool_and(c) from t group by a having bool_and(c);
explain (costs off) select a,bool_and(c) from t group by a having coalesce(bool_and(c),true);
explain (costs off) select * from t t1 left join t t2 on here(t1.a+t2.a);
explain (costs off) select * from t where a::text::bool;
drop table t; drop function here;
