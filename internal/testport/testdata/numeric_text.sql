-- NaN, infinities, other bases and underscores in the text of numbers.
select '0x1F'::numeric, ' 0b11 '::numeric, '0o17'::numeric, '1_000.5_0'::numeric, '-0xff'::numeric, '1_0e1_0'::numeric;
select '0x'::numeric; select '1__0'::numeric; select '0x1.5'::numeric; select '_1'::numeric; select '1_'::numeric; select '0x_1'::numeric; select '+0x1F'::numeric(4,1); select '0x1g'::numeric;
create table z(n numeric); insert into z values ('0x1F'); select * from z; select '0xffffffffffffffffffffffff'::numeric; select '{0x1F}'::numeric[]; select '1_000'::float8; select '0x10'::float8; select '1_0'::int, '0x1_0'::int8;
create table q (n numeric(4,1), a numeric(4,1)[]); insert into q values ('NaN'); insert into q values ('Infinity'); select 'NaN'::numeric(4,1), 'Infinity'::numeric(4,1);
copy q (n) from stdin;
NaN
\.
insert into q (a) values ('{NaN}'); update q set n = 'nan'::float8; create domain dn as numeric(4,1); select 'NaN'::dn; create table q2 (x dn); insert into q2 values ('NaN'); select * from q;
select '0x1.8p3'::float8, '0x'::float8; select ' 0xFF '::float4, '-0x10'::float8; select '0x1g'::float8;
