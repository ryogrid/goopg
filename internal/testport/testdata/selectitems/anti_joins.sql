-- LEFT, RIGHT and FULL joins that IS NULL makes anti joins, and columns of their nullable side
set client_min_messages=warning; create schema anti_joins; set search_path to anti_joins;
create table a(k int, v int, w int); create table b(k int, v int, w int); create table c(k int, v int, w int);
insert into a select i%500, i%7, i from generate_series(1,3000) i; insert into b select i%300, i%7, i from generate_series(1,3000) i; insert into c select i%100, i%5, i from generate_series(1,1000) i;
create index on b(k); analyze a; analyze b; analyze c;
create view an as select a.k, a.v, b.w, b.k as bk from a left join b on a.k = b.k;
explain (costs off, verbose) select a.k, b.w from a left join b on a.k=b.k and b.w>10 where b.k is null;
explain (costs off) select a.k, b.w, c.w from a left join b on a.k=b.k join c on c.k=a.v where b.k is null;
explain (costs off) select a.k, b.w, c.w from a left join (b join c on b.v=c.v and c.w<50) on a.k=b.k where b.k is null;
explain (costs off) select a.k, b.w from b right join a on a.k=b.k where b.k is null;
explain (costs off) select a.k, b.w from b full join a on a.k=b.k where b.k is null and a.v=1;
explain (costs off) select a.k, b.w from a left join b on a.k=b.k where b.w is null; -- no anti join
explain (costs off) select a.k, b.w from a left join b on a.k=b.k where b.k is null and b.w is null;
explain (costs off) select a.k, b.w from a left join b on a.k=b.k where b.k is null and b.w = 1;
explain (costs off) select an.k, an.w from an where bk is null;
explain (costs off) select a.k, b.w from a left join b using (k) where b.k is null;
explain (costs off) select b.w, c.w from a left join b on a.k=b.k left join c on c.k=b.v where b.k is null;
explain (costs off) select a.k, b.w from a left join b on a.k=b.k where b.k is null for update of a;
create temp table r(q text, n bigint, bw bigint, s numeric);
do $$ declare m text; q text; begin for m in select unnest(array['', 'enable_hashjoin', 'enable_hashjoin enable_mergejoin', 'enable_hashjoin enable_mergejoin enable_indexscan enable_bitmapscan enable_indexonlyscan', 'enable_mergejoin enable_nestloop']) loop for q in select unnest(regexp_split_to_array(m, ' ')) loop if q <> '' then perform set_config(q, 'off', false); end if; end loop; for q in select unnest(array[ 'a left join b on a.k=b.k and b.w>10 where b.k is null', 'a left join b on a.k=b.k join c on c.k=a.v where b.k is null', 'a left join (b join c on b.v=c.v and c.w<50) on a.k=b.k where b.k is null', 'b right join a on a.k=b.k where b.k is null', 'b right join a on a.k=b.k and a.v<>b.v where b.k is null', 'b full join a on a.k=b.k where b.k is null and a.v=1', 'c x left join a on a.k=x.k and a.w<30 left join b on b.k=a.v where a.k is null', 'a left join b on a.k=b.k and a.w=b.w where b.k is null and b.v is null', 'a left join b on a.k=b.k where b.k is null and b.v = 1', 'a left join b using (k) where b.k is null', '(select a.k, an.w from a left join an on a.k = an.bk and an.v < 2 where an.bk is null) b']) loop execute 'insert into r select ' || quote_literal(q) || ', count(*), count(b.w), sum(b.k) from ' || q; end loop; reset all; set search_path to anti_joins; end loop; end $$;
select q, count(*), array_agg(distinct (n, bw, s)::text) from r group by q order by q collate "C";
-- rows and other uses
select a.k, b, b.* from a left join b on a.k=b.k where b.k is null and a.w < 330 order by a.w limit 3;
select count(*), count(b), count(b.ctid) from a left join b on a.k=b.k where b.k is null;
select a.w, (select count(*) from c where c.w = b.w) from a left join b on a.k=b.k where b.k is null order by 1 limit 3;
with u as (update c set v = b.v from a left join b on a.k = b.k where b.k is null and a.w = c.w and c.w < 303 returning c.w, c.v, b) select * from u order by w;
with d as (delete from c using a left join b on a.k = b.k where b.k is null and a.w = c.w and c.w < 310 returning c.w, b.w as bw, c.v is null as n) select * from d order by w;
begin; declare cu scroll cursor for select a.w, b.w from a left join b on a.k=b.k where b.k is null order by 1; fetch 2 from cu; fetch last from cu; fetch backward 1 from cu; commit;
