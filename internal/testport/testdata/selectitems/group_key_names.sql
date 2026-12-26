-- A column of one relation is not the key of the same name of another.
create table gkn_t (a int, b int); create table gkn_e (a int, b int);
insert into gkn_t values (1,1),(2,2); insert into gkn_e values (1,1);
select gkn_e.b from gkn_t left join gkn_e on gkn_t.b = gkn_e.b group by gkn_t.b order by 1;
select gkn_t.b from gkn_t left join gkn_e on gkn_t.b = gkn_e.b group by gkn_t.b order by gkn_e.b;
select gkn_t.b from gkn_t left join gkn_e on gkn_t.b = gkn_e.b group by gkn_t.b having gkn_e.b = 1;
select gkn_t.b from gkn_t left join gkn_e on gkn_t.b = gkn_e.b group by gkn_t.b having max(gkn_e.b) = 1;
select gkn_e.b + 1 from gkn_t left join gkn_e on gkn_t.b = gkn_e.b group by gkn_t.b + 1;
select gkn_t.b from gkn_t, gkn_e group by gkn_t.b, gkn_e.b order by gkn_e.b, gkn_t.b;
select b from gkn_t group by gkn_t.b order by gkn_t.b;
select gkn_t.b from gkn_t group by b order by gkn_t.b;
select public.gkn_t.b from gkn_t group by b order by gkn_t.b;
select rank() over (order by gkn_e.b) from gkn_t left join gkn_e on gkn_t.b = gkn_e.b group by gkn_t.b;
select gkn_t.b from gkn_t left join gkn_e using (b) group by gkn_t.b order by b;
select gkn_e.b from gkn_t left join gkn_e using (b) group by b;
