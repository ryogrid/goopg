-- coordinator
create table w.t (id int, k int, v int) partition by list (k);
create table w.t1 partition of w.t for values in (1);
create table w.t2 partition of w.t for values in (2);
create function w.note() returns trigger language plpgsql as $$ begin return new; end $$;
create function w.change() returns trigger language plpgsql as $$ begin new.v := new.v + 1; return new; end $$;
create trigger tr before insert on w.t for each row execute function w.note();
insert into w.t2 values (1, 1, 1);
merge into w.t2 using (values (5)) x(i) on t2.id = x.i when not matched then insert values (5, 1, 1);
insert into w.t2 values (1, 2, 1);
create trigger tr2 before insert on w.t for each row execute function w.change();
insert into w.t2 values (1, 1, 1);
insert into w.t values (3, 1, 1), (4, 2, 1);
select tableoid::regclass, * from w.t
