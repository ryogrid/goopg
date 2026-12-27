-- P18-152: COALESCE, GREATEST, LEAST and CASE have a length only if all values have the same
create table i1(id int, c char(4), d char(6), n numeric); insert into i1 values (1,'ab','ab',1.0),(2,null,'x',2),(3,'','',1.00);
select id, concat(greatest('ab'::char(4), d), '|'), concat(greatest(d, 'ab'::char(4)), '|'), concat(least('ab'::char(4), d), '|'), concat(least(d, c), '|'), greatest(1.00, n), greatest(n, 1.00), least(1.00, n), least(n, 1.00) from i1 order by id;
select concat(min(greatest('ab'::char(4), d)), '|'), concat(max(least('ab'::char(4), d)), '|') from i1;
select id, to_jsonb(coalesce(c, 'x')), to_json(coalesce(c, 'x')), to_jsonb(coalesce(c, d)), concat(coalesce(c, 'x'), '|'), to_jsonb(c), to_jsonb(case when id = 1 then 'x' else c end), concat(nullif(c, 'q'), '|') from i1 order by id;
select to_jsonb('x'::bpchar), to_jsonb('x'::char(4)), to_jsonb(array[c]), to_jsonb(row(c)) from i1 order by id;
create table i4(c4 char(4), c6 char(6), v varchar(5), t text, n1 numeric(5,1), n2 numeric(5,2)); insert into i4 values ('ab', 'ab', 'ab  ', 'ab ', 1, 1), (null, 'b', 'a', 'a ', null, 2), ('a', null, 'a ', null, 3, null);
select concat(greatest(c4, t), '|'), concat(greatest(t, c4), '|'), concat(greatest(v, c4), '|'), concat(greatest(c4, v), '|'), concat(least(c4, c6, 'a'), '|'), concat(coalesce(c4, null), '|'), concat(coalesce(c4, v), '|'), concat(coalesce(v, c4), '|'), concat(coalesce(c4, t), '|'), coalesce(n1, n2), coalesce(n1, 1.234), greatest(n1, n2) from i4;
select octet_length(coalesce(c4, 'x')), octet_length(coalesce('x', c4)), length(coalesce(c4, c6)), coalesce(c4, 'x') || '|', coalesce(c4, c6) = 'b ', md5(coalesce(c4, 'x')), concat(case when c4 is null then 'x' else c4 end, '|'), concat(case when c4 is null then c6 else c4 end, '|'), concat(case when c4 is null then c4 else c4 end, '|'), to_jsonb(nullif(c4, 'ab')) from i4;
select coalesce(c4, 'x') k, count(*) from i4 group by coalesce(c4, 'x') order by 1; select a.c6 from i4 a join i4 b on coalesce(a.c4, 'b') = b.c6;
select concat(x, '|') from (select coalesce(c4, 'x') x from i4 offset 0) s; select concat(x, '|') from (select greatest(c4, c6) x from i4 union all select c4 from i4) s;
create table i2(id int, c char(4), d char(6)); insert into i2 values (1,'ab','ab'),(2,null,'x');
create table i3 as select coalesce(c, 'x') a, coalesce(c, d) b, greatest(c, c) c, case when id = 1 then c else 'x' end d, nullif(c, 'x') e from i2; 
select attname, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'i3'::regclass and attnum > 0 order by attnum;
select a || '|', octet_length(a), octet_length(b), octet_length(d) from i3; select c from i2 union all select 'x' from i2 order by 1; select octet_length(c) from (select c from i2 union all select 'x') s order by 1; select octet_length(c) from (select c from i2 union all select d from i2) s order by 1; select octet_length(c) from (values ('a'::char(4)), ('b')) v(c); select array[c, 'x'], array[c, d] from i2;
