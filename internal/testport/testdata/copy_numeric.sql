-- Numbers as COPY reads them.
create table q (n numeric(6,1), m numeric, f float8, i int, b int8);
copy q (n) from stdin;
-Infinity
\.
copy q (m) from stdin;
NaN
Infinity
-inf
0x1F
1_000
 12 
1e3
\N
\.
copy q (m) from stdin;
x y
\.
copy q (m) from stdin;

\.
copy q (f,i,b) from stdin;
NaN	0x10	1_0
-inf	0b11	0o17
 1 	 2 	 3 
\.
select * from q;
create foreign data wrapper w; create server s foreign data wrapper w; create foreign table ft (a int) server s;
copy ft from stdin with (freeze);
1
\.
create table pp (a int) partition by list (a);
copy pp from stdin with (freeze off);
1
\.
copy pp from stdin with (freeze);
\.
copy pp from stdin with (freeze, format csv);
"1
1"
\.
select 1;
