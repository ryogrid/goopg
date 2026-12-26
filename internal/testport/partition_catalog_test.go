package testport

import "testing"

// partitionKeysSetup makes tables with keys that are more than a column. goopg
// keeps the expressions of k7 and k8 as text.
const partitionKeysSetup = `
create table k1 (a int, b text, c numeric, d timestamp, e text collate "C") partition by range (a, lower(b), (a + 1));
create table k2 (a int, b text, c numeric, d timestamp) partition by list (b text_pattern_ops);
create table k3 (a int, b text, c numeric, d timestamp) partition by list ((b || 'x') collate "C");
create table k4 (a int, b text, e text collate "C", v varchar(5)) partition by range (b collate "C", e, v);
create table k5 (a int, b text, d timestamp) partition by range (date_trunc('month', d));
create table k6 (a int, b text, c numeric) partition by hash (a, b, c);
create table k7 (a int, b text, e text collate "C") partition by range (lower(e), e collate "POSIX");
create table k8 (a int, b text) partition by range (coalesce(a, 0), (case when a > 1 then 2 else 3 end), (b || 'x'));
create table k9 (a int, b int, c bpchar(4)) partition by range ((a % 10) , c bpchar_pattern_ops);
create table k1_1 partition of k1 for values from (1,'a',2) to (5, 'b', 9);
create table k2_1 partition of k2 for values in ('a','b');
create table k3_1 partition of k3 for values in ('ax','bx');
create table k4_1 partition of k4 for values from ('a','b','c') to ('d', 'e', 'f');
create table k8_1 partition of k8 for values from (1,2,'a') to (5, minvalue, minvalue);
insert into k1 values (3,'A'),(4,'z');
insert into k2 values (1,'a'),(2,'b');
insert into k3 values (1,'a'),(2,'b');
`

// TestPort_PartitionedTableCatalog compares pg_partitioned_table, and the
// default partition in it after each statement that can change it.
func TestPort_PartitionedTableCatalog(t *testing.T) {
	const row = "select partrelid::regclass, partstrat, partnatts, partdefid::regclass, partattrs, partclass, partcollation, partexprs from pg_partitioned_table where partrelid::regclass::text !~ '^k[78]' order by 1;\n"
	const other = "select partrelid::regclass, partattrs, partclass, partexprs is null, pg_get_partkeydef(partrelid) from pg_partitioned_table where partrelid::regclass::text !~ '^k[358]' order by 1;\n"
	sameAsPG(t, partitionKeysSetup+row+other+`
create table s (a int) partition by list (a);
create table s_d partition of s default;
alter table s detach partition s_d;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
alter table s attach partition s_d default;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
begin;
drop table s_d;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
rollback;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
drop table s_d;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
create table s_d partition of s default;
begin;
create table s2 (a int) partition by list (a);
create table s2d partition of s2 default;
rollback;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
begin;
alter table s detach partition s_d;
select count(*) from s;
rollback;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
create table s_e (a int);
alter table s detach partition s_d;
begin;
alter table s attach partition s_e default;
rollback;
select partdefid::regclass from pg_partitioned_table where partrelid = 's'::regclass;
insert into s values (3);
select tableoid::regclass, * from s;
select tableoid::regclass, * from s_e;
`)
}
