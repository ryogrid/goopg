-- Names that a parameter or variable shares with a column, through the grammar: which one
-- is meant in SQL functions, in SQL bodies and in PL/pgSQL under each variable_conflict.
create table t(id int primary key, n int, b text);
create table u(id int, q int); create table a(id int, n int[]); create table c(q int unique, n int);
create unique index on c ((n + 1)); create unique index on c (q) where n > 0; alter table c drop constraint c_q_key;
insert into t values (1, 1, 'a'), (2, 2, 'b'), (3, 1, 'c'), (5, 5, 'p'); insert into u values (1, 7); insert into a values (1, '{1,2}'); insert into c values (1, 4);
create type rt as (id int, x int); create view v as select * from t;
create function fn(out n int, out m int) language sql as 'select 1, 2';
create function fn2(int) returns setof int language sql as 'select id from t where n = $1';
create function chk() returns text language sql as $$ select concat_ws('/', (select string_agg(t::text, ' ' order by id, n) from t), (select string_agg(u::text, ' ' order by id) from u), (select string_agg(a::text, ' ' order by id) from a), (select string_agg(c::text, ' ' order by q) from c)) $$;
create table cases (no int, s text);
\copy cases from stdin
1	select n from t order by id
2	select id from t where n = 1 order by id
3	select n as q from t order by q, id
4	select id as n from t order by n desc
5	select id from t order by n, id
6	select id from t order by n + 0, id
7	select n, count(*) from t group by n order by n
8	select count(*) from t group by n order by count
9	select b, max(n) from t group by b having max(n) > n
10	select max(id) from t having max(n) > 1
11	select max(id) from t group by b having min(n) = 1 or b = 'z'
12	select sum(n) over (partition by b order by n) from t order by 1
13	select sum(id) over w from t window w as (partition by n order by b) order by 1
14	select sum(id) filter (where n = 1) from t
15	select string_agg(b, ',' order by n desc, id) from t
16	select distinct on (n) id from t order by n, id
17	select id from t limit (select n - 1)
18	select id from t order by id limit n offset q - 5
19	select u.id from t, u where t.id = u.id and q = 7
20	select id from t join u using (id) where n = 1
21	select id from t join u using (id) where q = 7
22	select id from t natural join u where q > n
23	select q from u, lateral (select q + 1 z) l
24	select z from u, lateral (select max(id) z from t where n = q) l
25	select z from u left join lateral (select n z) l on true order by 1
26	select x.id from t x where exists (select from u where u.id = x.id and q = 7 and n = 1)
27	select id from t where n in (select q - 6 from u)
28	select id from t where n in (select n) order by id
29	select (select n) from t order by 1
30	select (select q) from t order by 1
31	select (select max(q) from u where id = n) from t order by 1
32	select id from (select id, n + 1 as q from t) s where q = 2 order by id
33	select id from (select id from t) s where n = 5 order by id
34	select n from (select id from t) s order by id
35	select n from (values (1, 2), (3, 4)) v(a, n)
36	select n from (values (n, 2)) v(a, b)
37	select x from (values (n)) v(x)
38	select * from generate_series(n - 4, n - 3) g
39	select n from generate_series(1, 2) n
40	select g + n from generate_series(1, q) g
41	select z from unnest(array[n, q]) z
42	select n, o from unnest(array[1,2]) with ordinality u(n, o)
43	select x.* from t left join lateral generate_series(1, n) x on true order by 1
44	select a.id from t a, rows from (generate_series(1, n), generate_series(2, q)) f(n, m) order by 1
45	select id from t tablesample bernoulli (n * 20) order by id
46	select id from u tablesample bernoulli (q * 0 + 100)
47	with w as (select n from t) select n from w order by 1
48	with w as (select id from t) select n from w order by 1
49	with w(n) as (select id from t) select n from w order by 1
50	with w as (select id from t where n = 1) select id from w order by 1
51	with w as (with v as (select id, n from t) select id from v where n = 1) select id + n from w order by 1
52	with recursive w as (select n as x union all select x + 1 from w where x < q) select x from w
53	with recursive w(n) as (select 1 union all select n + 1 from w where n < 3) select n from w
54	select (with w as (select n z) select z from w) from t order by 1
55	select id from t where id in (with w as (select id, n from t) select id from w where n = 1) order by 1
56	select n from t union select id from t where n = 1 order by 1
57	select n from t union all select id from u order by n
58	select id from t intersect select q - 6 from u
59	select id from t except select q from u where n = 5 order by 1
60	select case n when 1 then b else 'e' end from t order by id
61	select case when n = 1 then q end from t order by id
62	select coalesce(b, 'x') || n from t order by id
63	select t.n + n from t order by id
64	select t.b || q from t order by id
65	select row(n, b)::text from t order by id
66	select array[n, q] from t order by id
67	select array(select n from t order by id)
68	select n[1] from (select array[id] n from t) s order by 1
69	select cast(n as text) from t order by n
70	select extract(year from date '2020-01-01') + n from t order by id
71	select n between q - 6 and 9 from t order by id
72	select n is null, b is distinct from 'p' from t order by id
73	select x from t x order by n, id
74	select n from t x order by id
75	select x.n from t x where b = 'a' order by id
76	select grouping(n), count(*) from t group by rollup (n) order by 1, 2
77	select b from t group by b order by min(n), b
78	select id from t for update
79	select id from t where n = 1 order by id for update
80	values (n, b), (q, b)
81	values (n), (q) order by n
82	values (n), (q) order by column1
83	insert into t values (9, n, b) returning n
84	insert into t values (9, n, b), (10, q, b) returning id, b
85	insert into t (id, n) values (9, 3) returning n + 1, q
86	insert into t select id + 10, n, b from t returning n
87	insert into t select id + 10, q, b from u returning id, n
88	insert into t (n, id) select n, id + 20 from t where n = 1 returning id, n
89	insert into t values (1, 3, 'c') on conflict (id) do update set n = excluded.n + 1 returning n
90	insert into t values (1, 3, 'c') on conflict (id) do update set n = t.n + excluded.id, b = q
91	insert into t values (1, 3, 'c') on conflict (id) do update set n = n
92	insert into t values (1, 3, 'c') on conflict (id) do update set n = q where t.n = 1 returning n
93	insert into t values (1, 3, 'c') on conflict (id) do update set n = q where n = 1
94	insert into t values (1, 3, 'c') on conflict (id) do update set (n, b) = (select q, b) returning n
95	insert into t values (1, 3, 'c') on conflict (id) do update set (n, b) = (q, excluded.b) returning n
96	insert into t values (1, 3, 'c') on conflict do nothing returning n
97	insert into c values (1, 5) on conflict ((n + 1)) do nothing returning n
98	insert into c values (1, 5) on conflict (q) where n > 0 do update set n = excluded.q returning n
99	insert into t as n values (9, 9, 'z') returning n
100	insert into t as n values (9, 9, 'z') returning n.n
101	insert into t values (9, 9, 'z') returning old.n, new.n
102	insert into t values (9, 9, 'z') returning with (new as n) n.b
103	insert into t values (9, 9, 'z') returning (select n)
104	insert into t values (9, 9, 'z') returning (select max(q) from u where u.id < n)
105	insert into t default values returning n
106	insert into a values (9, array[1]) returning n[1]
107	insert into a (id, n[q - 6]) values (9, 4) returning n
108	update t set b = 'c' where id = 1 returning n
109	update t set b = 'c' where n = 1 returning id
110	update t set n = n + 1 returning n
111	update t set n = q where id = 1 returning n, old.n, new.n
112	update t set b = q where id = 1 returning *
113	update t set (n, b) = (q, b) where id = 1 returning n
114	update t set (n, b) = (select q, 'x' from u) where id = 1 returning n
115	update t set (n, b) = (select n + 1, 'x') where id = 1 returning n
116	update t set n = 9 from u where q = 7 and t.id = u.id returning q, n
117	update t set n = u.q from u where t.id = u.id and n = 1 returning n
118	update t set n = z from (select n z from u) s where id = 1 returning n
119	update t set n = z from (select id i, n z from t) s where i = id returning id, n
120	update t x set n = z from u, lateral (select q z) l where x.id = 1 returning n
121	update t set n = default where id = 1 returning n
122	update a set n[q - 6] = 8 where id = 1 returning n[1]
123	update a set n[id] = n[1] + 1 where id = 1 returning n[1]
124	update t set b = 'c' where id = 1 returning (select n)
125	delete from t where n = 1 returning id
126	delete from t where id = 1 returning n
127	delete from t using u where t.id = u.id and q = 7 returning q, n
128	delete from t using u where t.id = q - 6 returning n
129	delete from t where id = 1 returning old.n, new.n, n
130	merge into t using u on t.id = u.id when matched then update set n = q returning n
131	merge into t using u on t.id = u.id when matched and n = 1 then delete returning n
132	merge into t using u on t.id = q - 6 when matched then update set b = 'm' returning b, q
133	merge into t using (select n, 1 i from u) s on t.id = i when matched then update set n = s.n returning t.n
134	merge into t using (select 77 k) s on t.id = k when not matched then insert values (k, n, b) returning n
135	merge into t using (select 77 k) s on t.id = k when not matched and n = 5 then insert (id, n) values (k, q) returning n
136	merge into t using (select 77 n) s on t.id = s.n when not matched then insert values (n, n, b) returning t.n
137	merge into t using (select 77 k) s on t.id = k when not matched by source and n = 1 then update set b = 'gone' when not matched by source then delete returning merge_action(), n
138	merge into t using (select 77 k) s on t.id = k when not matched by source and k = 1 then delete
139	merge into t using (select 1 k, n from u) s on t.id = k and n = 1 when matched then do nothing
140	merge into t using u on t.id = u.id when matched then update set n = 3 returning old.n, new.n, q
141	merge into t x using u on x.id = u.id when matched then update set (n, b) = (q, 'y') returning x.n
142	with w as (update t set b = 'c' where id = 1 returning n) select n from w
143	with w as (update t set b = 'c' where n = 1 returning id) select id from w
144	with w as (update t set b = 'c' where n = 1 returning id) select n from w
145	with w as (update t set b = 'c' where n = 1 returning id as n) select n from w order by 1
146	with w(n) as (update t set b = 'c' where id = 1 returning id) select n from w
147	with w as (insert into t values (9, q, b) returning n) select n, q from w
148	with w as (insert into t select id + 10, n, b from t returning *) select n from w order by id
149	with w as (insert into t values (1, 3, 'c') on conflict (id) do update set n = excluded.n where t.n = 1 returning n) select n from w
150	with w as (delete from t where n = 1 returning id, b) select id, b from w order by id
151	with w as (delete from t where n = 1) select q from u
152	with w as (delete from t using u where t.id = u.id and q = 7 returning q) select q from w
153	with w as (merge into t using u on t.id = u.id when matched and n = 1 then update set n = q returning n) select n from w
154	with v as (select n from t), w as (delete from t where id = 1 returning n) select v.n + w.n from v, w
155	with v as (select id i from t where n = 1), w as (delete from t using v where i = id returning n) select n from w
156	with w as (with v as (select n m from u) update t set n = m from v where id = 1 returning n) select n from w
157	with w as (select n from t where id = 1) update t set n = w.n + 1 from w where t.n = q - 5 returning t.n
158	with w as (select q z from u) insert into t select z, n, b from w returning n
159	with w as (select q z from u) delete from t using w where id = z - 6 returning n
160	with w as (delete from t returning n) insert into u select n, 1 from w returning q
161	with w as (select 1 k) merge into t using w on t.id = k when matched then update set n = q returning n
162	select count(*) from t where n = 1 and b = 'a'
163	select id from t where b like b
164	select t from t order by id
165	select r from t order by id
166	select r.id from t order by t.id
167	select (r).id from t order by t.id
168	select r.n from t r order by r.id
169	select n from t r where r.id = 1
170	select r.x from t order by t.id
171	select n from v order by id
172	update v set b = 'v' where n = 1 returning n
173	select id from t where n = any (array[1, q]) order by id
174	select id from t where (n, b) = (1, 'a')
175	select id from t where (n, b) in (select q - 6, 'a' from u)
176	select id from t where n = (select q - 6 from u)
177	select n from only t order by id
178	select n from t cross join u order by t.id
179	select t.id from t left join u on t.id = u.id and n = 1 and q = 7 order by t.id
180	select t.id from t full join u on t.id = q - 5 order by 1
181	select j.n from (t join u using (id)) j order by 1
182	select n from (t join u using (id)) as j(id, a, c, d) order by 1
183	select ctid = ctid, tableoid = tableoid from t where n = 1 order by id
184	select f.n from fn() f
185	select n from fn()
186	select id from fn2(n) order by id
187	select t.id, z from t, fn2(n) f(z) order by 1, 2
188	select x from json_to_record('{"x":1,"n":2}') as j(x int, n int) where n = 2
\.
-- run gives the result and the tables after it, and undoes the changes.
create function run(mode text, s text) returns text language plpgsql as $run$
declare res text; ret text := 'returns setof record'; body text;
begin
  if s ~ '^(update|insert|delete|merge)' and s !~ 'returning' then ret := 'returns void'; end if;
  if mode = 'sql' then
    execute format('create function f(n int, b text, q int, r rt) %s language sql as %L', ret, s);
  elsif mode = 'atomic' then
    execute format('create procedure f(n int, b text, q int, r rt) begin atomic %s; end', s);
  else
    if ret = 'returns void' then body := format('begin %s; return ''done''; end', s);
    else body := format('declare res text; res1 record; begin for res1 in %s loop res := concat(res, res1); end loop; return res; end', s);
    end if;
    execute format('create function f(n int, b text, q int, r rt) returns text language plpgsql as %L', '#variable_conflict ' || mode || E'\n' || body);
  end if;
  if mode = 'atomic' then
    call f(5, 'p', 7, row(8, 9)::rt);
  else
    execute $$ select string_agg(x::text, ' ') from (select f(5, 'p', 7, row(8, 9)::rt) x) s $$ into res;
  end if;
  raise exception using errcode = 'ZZ000', message = concat(res, nullif(' -> ' || chk(), ' -> (1,1,a) (2,2,b) (3,1,c) (5,5,p)/(1,7)/(1,"{1,2}")/(1,4)'));
exception when sqlstate 'ZZ000' then return sqlerrm;
  when others then return 'ERROR ' || sqlstate;
end $run$;
\pset format unaligned
\pset tuples_only on
select no, s, E'\n  sql: ' || run('sql', s) from cases order by no;
select no, s, E'\n  atomic: ' || run('atomic', s) from cases order by no;
select no, s, E'\n  error: ' || run('error', s) from cases order by no;
select no, s, E'\n  use_column: ' || run('use_column', s) from cases order by no;
select no, s, E'\n  use_variable: ' || run('use_variable', s) from cases where s !~ '= n.1. [+]' order by no;
