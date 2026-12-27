-- a user's casts of the operand of CASE and IN: CASE evaluates it once, IN for each item that has an operator of its own
set client_min_messages=warning; create schema rn; set search_path=rn; create sequence s;
create type c1 as (a int); 
create function c1int(c1) returns int as 'select ($1).a' language sql; create function c1text(c1) returns text as 'select ''t'' || ($1).a' language sql;
create cast (c1 as int) with function c1int(c1) as implicit; create cast (c1 as text) with function c1text(c1) as implicit;
create function mk(int) returns c1 as 'begin perform nextval(''s''); return row($1)::c1; end' language plpgsql volatile;
create function calls() returns bigint as 'declare n bigint; begin n := (select case when is_called then last_value else 0 end from s); perform setval(''s'', 1, false); return n; end' language plpgsql;
select case mk(3) when 1 then 'one' when 't3'::text then 'text' when 3 then 'three' end; select calls();
select case mk(3) when 1 then 'one' when 't4'::text then 'text' when 3 then 'three' end; select calls();
select case mk(3) when 1 then 'one' when 2 then 'two' end; select calls();
select mk(3) in (1, 2, 3), mk(3) = 3, nullif(mk(3), 3), mk(3) is distinct from 3; select calls();
select mk(3) in (1, 't3'::text); select calls();
select mk(3) between 1 and 5, mk(3) not between 1 and 2; select calls();
select id, case x when 1 then 'one' when 't2'::text then 'two' end from (values (1, row(1)::c1), (2, row(2)::c1), (3, null)) v(id, x) order by 1;
drop schema rn cascade;
