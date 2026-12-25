set timezone='UTC';
create table pr(a int, b text, c timestamptz) partition by range (a, b);
create table pr1 partition of pr for values from (1,'a') to (10,'z') partition by list (b);
create table pr2 partition of pr1 for values in ('b', null);
create table prd partition of pr default;
create table pr3 partition of pr1 default;
create table ph(a int, b text) partition by hash (a, b); create table ph1 partition of ph for values with (modulus 4, remainder 1);
create table pe(a int, "B x" timestamptz) partition by range ((a+1), date_trunc('day', "B x", 'UTC')); create table pe1 partition of pe for values from (1, minvalue) to (5, '2020-01-01');
create table pl(a int[]) partition by list (a); create table pl1 partition of pl for values in ('{1}', '{2,3}'); create table pl2 partition of pl for values in (null);
create table px(a bool) partition by list (a); create table px1 partition of px for values in (true, null); create table px2 partition of px for values in (false); create table pxd partition of px default;
create table py(a int) partition by range (a); create table pyd partition of py default; 
create table plain(a int);
select relname, pg_get_partition_constraintdef(oid) from pg_class where relname in ('pr','pr1','pr2','prd','pr3','pe1','pl1','pl2','px1','px2','pxd','pyd','plain') order by 1;
select pg_get_partition_constraintdef(null), pg_get_partition_constraintdef(99999);
\d+ pe1
drop table pr, ph, pe, pl, px, py, plain;
