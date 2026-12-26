create type rnt as (n numeric, i int);
create table rn (i int, v rnt);
insert into rn values (1, '(1,2)'), (2, '(,)'), (3, '(1,)'), (4, null);
select i, v is null a, v is not null b, not (v is null) c from rn order by i;
select count(*) from rn where v is null; select count(*) from rn where v is not null; select count(v) from rn;
select i, coalesce(v, '(9,9)') from rn order by i;
select i from rn t where t is null; select i from rn t where t is not null; select i from rn t where t.v is not distinct from null;
