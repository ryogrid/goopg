\set SHOW_CONTEXT always
create table ec (a int primary key check (a < 100), b text);
create function ec1(x int) returns int language plpgsql as $$
declare
  v int := x / 0;
begin
  return v;
end $$;
select ec1(1);
create function ec2(x int) returns int language plpgsql as $$
declare v int;
begin
  raise notice 'in ec2';
  if x = 1 then
    v := 1 / (x - 1);
  elsif x = 2 then
    insert into ec values (200, 'a');
  elsif x = 3 then
    select a / 0 into v from (values (1)) t(a);
  elsif x = 4 then
    execute 'select 1/0';
  elsif x = 5 then
    perform 1/0;
  elsif x = 6 then
    for v in select 1/0 loop null; end loop;
  elsif x = 7 then
    raise exception 'e7';
  elsif x = 8 then
    v := (select 1/0);
  elsif x = 9 then
    v := nosuch;
  elsif x = 10 then
    select nosuch from ec;
  elsif x = 11 then
    execute 'select nosuch from ec';
  elsif x = 12 then
    v := 'abc';
  elsif x = 13 then
    for i in 1 .. 1/0 loop null; end loop;
  elsif x = 14 then
    return 'abc';
  elsif x = 15 then
    insert into ec values (1, 'a'), (1, 'b');
  elsif x = 16 then
    v := ec2(7);
  elsif x = 17 then
    perform ec2(7) from (values (1)) t;
  elsif x = 18 then
    begin v := 1/0; exception when division_by_zero then raise; end;
  elsif x = 19 then
    begin v := 1/0; exception when division_by_zero then raise exception 'again'; end;
  elsif x = 20 then
    v := 1 + 'x'::text;
  elsif x = 21 then
    execute 'syntax';
  elsif x = 22 then
    while 1/0 loop null; end loop;
  elsif x = 23 then
    declare w int := 1/0; begin null; end;
  elsif x = 24 then
    execute 'select ' || (1/0);
  elsif x = 25 then
    select 1, 2 into strict v from generate_series(1, 2);
  elsif x = 26 then
    v := 1/x + (select 1/0);
  elsif x = 27 then
    if (select 1/0) then null; end if;
  end if;
end $$;
select ec2(1); select ec2(2); select ec2(3); select ec2(4); select ec2(5); select ec2(6); select ec2(7); select ec2(8); select ec2(9); select ec2(10);
select ec2(11); select ec2(12); select ec2(13); select ec2(14); select ec2(15); select ec2(16); select ec2(17); select ec2(18); select ec2(19); select ec2(20);
select ec2(21); select ec2(22); select ec2(23); select ec2(24); select ec2(25); select ec2(26); select ec2(27); select ec2(99);
create function ec3(x int) returns int language sql as 'select ec2(x); select 1/(x - x)';
select ec3(7); select ec3(2);
create function ec4(x int) returns int language sql volatile as 'select x; select ec2(x)'; select ec4(7); select * from ec4(1);
do $$ begin
  perform ec4(1);
end $$;
do $$begin raise notice 'x'; raise warning 'w'; insert into ec values ('q', 1); end$$;
do $$
declare s text; begin
get diagnostics s = pg_context; raise notice '[%]', s;
begin perform ec2(1); exception when others then get stacked diagnostics s = pg_exception_context; raise notice '[%]', s; end;
end $$;
create function trg() returns trigger language plpgsql as $$ begin raise notice 't %', new.a; new.a := 1 / (new.a - 5); return new; end $$;
create trigger t before insert on ec for each row execute function trg();
insert into ec values (5); insert into ec values (6); 
create function tr2() returns trigger language plpgsql as $$ begin insert into ec values (5); return null; end $$;
create table ec5 (a int); create trigger t after insert on ec5 for each row execute function tr2(); insert into ec5 values (1);
create function noret() returns int language plpgsql as $$ begin end $$; select noret();
create function "Q u"("A b" numeric(5,2), text[]) returns int language plpgsql as $$ begin raise notice 'q'; return 1/0; end $$; select "Q u"(1, null);
create function argd(x int[]) returns int language plpgsql as $$ begin return x[1]; end $$; 
create domain posd as int check (value > 0); create function argd2(x posd) returns posd language plpgsql as $$ begin return x - 1; end $$; select argd2(1);
create procedure pr1(x int) language plpgsql as $$ begin raise notice 'p'; perform 1/x; end $$; call pr1(0);
create function setf() returns setof int language plpgsql as $$ begin return next 1; return next 1/0; end $$; select * from setf(); select setf();
create function rq() returns setof int language plpgsql as $$ begin return query select 1/0; end $$; select * from rq();
create function rqe() returns setof int language plpgsql as $$ begin return query execute 'select 1/$1' using 0; end $$; select * from rqe();
create function sqs(x int) returns setof int language sql as 'select 1/x'; select * from sqs(0); select sqs(0);
