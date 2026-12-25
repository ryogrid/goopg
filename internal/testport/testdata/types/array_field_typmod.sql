set timezone='Asia/Tokyo';
create table a1(a timestamp(0)[], b time(1)[], c timestamptz(2)[], d timetz(0)[], e interval(1)[], f interval minute[], g bit(3)[], h bit varying(2)[], i interval hour to minute[]);
insert into a1 values ('{2020-1-1 1:2:3.6}','{1:2:3.45}','{2020-1-1 1:2:3.456}','{1:2:3.6}','{1.26}','{2}','{101}','{10}','{1:2:3}');
insert into a1 values (array['2020-1-1 1:2:3.6'::timestamp],array['1:2:3.45'::time],array['2020-1-1 1:2:3.456'::timestamptz],array['1:2:3.6'::timetz],array['1.26'::interval],array['3:4:5'::interval],array[b'101'],array[b'10'],array['1:2:3'::interval]);
copy a1 from stdin;
{2020-1-1 1:2:3.6}	{1:2:3.45}	{2020-1-1 1:2:3.456}	{1:2:3.6}	{1.26}	{2}	{101}	{10}	{2}
\.
select * from a1;
insert into a1(g) values ('{10}'); insert into a1(h) values ('{101}'); insert into a1(g) values (array[b'10']); insert into a1(h) values (array[b'101']);
update a1 set a = array['2020-1-1 1:2:3.6'::timestamp] returning a;
do $$ declare x timestamp(0)[] := array['2020-1-1 1:2:3.6'::timestamp]; begin raise notice '%', x; end $$;
select '{2020-1-1 1:2:3.6}'::timestamp(0)[], '{1.26}'::interval(1)[], array['3:4:5'::interval]::interval minute[], array[b'101']::bit(2)[], array[b'101']::varbit(2)[], '{1:2:3.45}'::time(1)[];
drop table a1;
