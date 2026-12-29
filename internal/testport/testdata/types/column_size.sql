-- pg_column_size of stored and of computed values
create type en as enum('a','b'); create type co as (a int, b text);
create table t(i int, s smallint, b bigint, t text, n numeric, ti timestamp, iv interval, u uuid, bo bool, e en, ea en[], ia int[], na name, c char(5), by bytea, f float4, d float8, j jsonb, ine inet);
insert into t values (1,2,3,'hello',12345.678,'2020-01-01','1 day','a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11',true,'a','{a,b}','{1,2,3}','nm','x','\x0102',1.5,2.5,'{"a":1}','1.2.3.4');
select pg_column_size(i),pg_column_size(s),pg_column_size(b),pg_column_size(t),pg_column_size(n),pg_column_size(ti),pg_column_size(iv),pg_column_size(u),pg_column_size(bo),pg_column_size(e),pg_column_size(ea) from t;
select pg_column_size(ia),pg_column_size(na),pg_column_size(c),pg_column_size(by),pg_column_size(f),pg_column_size(d) from t;
select pg_column_size('abc'), pg_column_size('abc'::text), pg_column_size(t||'x'), pg_column_size(1), pg_column_size(e::text), pg_column_size('b'::en), pg_column_size(null), pg_column_size(repeat('x',200)) from t;
