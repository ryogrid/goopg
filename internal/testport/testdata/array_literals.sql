-- Array literals with blanks, and assignments to elements.
select array['a']='{ a }', array['a'::text]='{ a }', array['a'::varchar] = '{ a }', array['a']<'{ b }', array['a'::text] is distinct from '{ a }', array['a'] in ('{ a }'), array['a'] || '{ b }';
create table q(ia int[], na numeric[], t text[]); insert into q values ('{1}','{1}','{a}');
update q set ia[1]=4.5; select * from q; update q set ia[1]='7'; select * from q;  update q set ia[1]=5.5::float4, t='{ a }'; select * from q where t = '{ a }'; update q set t[1] = 5; update q set ia[1]=date '2020-01-01'; update q set ia[1]='x'; select * from q;
select '{ a }'::text[], '{ a , b}'::text[]::text, '{ "a" ,NULL, null, a b }'::text[], '{ {a, b},{c , d} }'::varchar[], '{ a }'::text[] = array['a'], array_length('{ a , b}'::text[],1), ('{ a }'::text[])[1], '{ 1 , 2 }'::int[], '{ 2020-01-01 }'::date[], '{ x }'::name[];
create temp table w(a text[]); insert into w values('{ a , b}'); copy w from stdin;
{ c , d }
\.
select * from w; select a[1] = 'a', a = '{a,b}' from w;
select '{ {1, 2},{3 , 4} }'::int[], '{{1,2},{3}}'::int[]; select '{ {a, "b c"},{c , NULL} }'::text[]; select '{{2020-01-01, 2020-01-02}}'::date[]; select '{{1,x}}'::int[]; select '{{1.50,2}}'::numeric[], '{{1.50,2}}'::float8[]; select '{{{1, 2}},{{3,4}}}'::int[]; select '{1,{2}}'::int[]; select '{{1,2},{3,4}}'::int[] = array[[1,2],[3,4]], '{{a,b}}'::text[] = '{ {a, b} }';
