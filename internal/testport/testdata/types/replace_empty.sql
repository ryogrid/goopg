-- P18-177: replace() of the empty string, starts_with() with a char(n)
select replace('ab','','z'), replace('ab', null, 'z'), replace('ab', ''::char(3), 'z'), starts_with('abc', 'ab'::char(4)), replace('','','z');
do $$ begin raise notice '% %', replace('ab','','z'), starts_with('abc', 'ab'::char(4)); end $$;
create table rt(id int, a text, c char(3), v varchar(5)); insert into rt values (1, 'ab', 'x', ''), (2, '', '', 'b'), (3, null, 'ab', null);
select id, replace(a, '', 'z'), replace(a, v, 'z'), replace(a, c, 'z'), replace(c, '', 'z'), replace(a, 'b', '') from rt order by id;
update rt set a = replace(a, v, '-') returning id, a;
select id, starts_with(a, c), starts_with(c, a) from rt order by id;
create function rf(a text, b text) returns text language plpgsql as $fn$ begin return replace(a, b, 'z'); end $fn$; select rf('ab', ''), rf('ab', 'a'), rf(null, '');
