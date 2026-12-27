-- participants share a backward index scan
create table m(id int, a int, b int, pad text);
insert into m select i, i%1000, nullif(i%7,3), repeat('y',300) from generate_series(1,40000) i;
create index mi on m(id); create index ma on m(a,b); vacuum analyze m;
set work_mem='4MB'; set max_parallel_workers_per_gather=2; set enable_sort=off; set enable_seqscan=off; set enable_bitmapscan=off; set enable_hashagg=off;set parallel_setup_cost=10;set parallel_tuple_cost=0.001; set min_parallel_table_scan_size='1MB';set min_parallel_index_scan_size=0;
set random_page_cost=1;
explain (costs off) select id, a from m where md5(pad)||md5(pad||'x')||md5(pad||'y') > 'f'::text order by id;
explain (costs off) select id, a from m where md5(pad)||md5(pad||'x')||md5(pad||'y') > 'f'::text order by id desc;
select md5(string_agg(z::text,',')) from (select id, a from m where md5(pad)||md5(pad||'x')||md5(pad||'y') > 'f'::text order by id desc) z;
explain (costs off) select a, b from m where md5(a::text)||md5(a||'x')||md5(b||'y') > 'f'::text order by a desc, b desc;
select md5(string_agg(z::text,',')) from (select a, b from m where md5(a::text)||md5(a||'x')||md5(b||'y') > 'f'::text order by a desc, b desc) z;
set enable_hashjoin=off;
explain (costs off) select x.id, y.a from m x join m y on x.id = y.id where md5(x.pad||x.id::text)>'c' order by x.id desc;
select md5(string_agg(z::text,',')) from (select x.id, y.a from m x join m y on x.id = y.id where md5(x.pad||x.id::text)>'c' order by x.id desc) z;
