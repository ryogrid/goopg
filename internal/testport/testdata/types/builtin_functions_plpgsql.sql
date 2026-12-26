-- the same functions and operators in PL/pgSQL
create function f1(x anyelement) returns anyelement as $$ begin return x + 1; end $$ language plpgsql;

create function f3(x point) returns point as $$ begin return x + x; end $$ language plpgsql; select f3('(3,4)'); select point '(1,1)' + 1; create table tpp(p point); insert into tpp values('(1,1)'); select p + 1 from tpp;select 1 + p from tpp;
create function g1(x inet) returns text as $$ begin return host(x) || family(x); end $$ language plpgsql; select g1('1.2.3.4/8');
create function g2(n int) returns interval as $$ declare i interval; begin i := make_interval(days => n); return i + make_interval(n); end $$ language plpgsql; select g2(3);
create function g3(j jsonb) returns text as $$ begin if jsonb_typeof(j) = 'object' then return (j - 'a')::text; end if; return jsonb_typeof(j); end $$ language plpgsql; select g3('{"a":1,"b":2}'), g3('1');
create function g4(d date, e timestamp) returns text as $$ begin return date(e) || ' ' || int4eq(1,1) || ((d,d) overlaps (d,d)) || to_date('2020','YYYY') || int4('5'::text); end $$ language plpgsql; select g4('2020-01-01','2020-01-02 10:00');
