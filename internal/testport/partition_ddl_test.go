package testport

import "testing"

// TestPort_PartitionKeyAndBoundErrors: the checks of a partition key and of a bound.
func TestPort_PartitionKeyAndBoundErrors(t *testing.T) {
	sameAsPG(t, `
create function im0() returns int language sql immutable as 'select 1';
create function vol(int) returns int language plpgsql volatile as 'begin return 1; end';
create function srf(int) returns setof int language sql immutable as 'select 1';
create table t (a int, b text, c int generated always as (a) stored, j json, x xid) partition by foo (a);
create table t (a int, b text) partition by list (a, b);
create table t (a int, b text) partition by range (ctid);
create table t (a int, b text) partition by range (nope);
create table t (a int, b text) partition by range ((ctid is null));
create table t (a int, b text) partition by range ((42));
create table t (a int, b text) partition by range (('x'));
create table t (a int, b text) partition by range (('x'::text));
create table t (a int, b text) partition by range (im0());
create table t (a int, b text) partition by range (vol(a));
create table t (a int, b text) partition by range (srf(a));
create table t (a int, b text) partition by range (sum(a));
create table t (a int, b text) partition by range ((sum(a) over ()));
create table t (a int, b text) partition by range (((select 1)));
create table t (a int, b text) partition by range (((a, b)));
create table t (a int, b text) partition by range (a collate "C");
create table t (a int, b text) partition by range ((a+1) collate "C");
create table t (a int, b text) partition by range (b collate "nope");
create table t (a int, b text, c int generated always as (a) stored) partition by range (c);
create table t (a int, b text, c int generated always as (a) stored) partition by range ((c+1));
create table t (a int, j json) partition by range (j);
create table t (a int, j json) partition by hash (j);
create table t (a int, j xid) partition by range (j);
create table t (a int, j point) partition by list (j);
create table t (a int, b text) partition by range (a nope_ops);
create table t (a int, b text) partition by range (a text_ops);
create table t (a int, b text) partition by range (a int4_ops, b text_pattern_ops);
create table p (a int, b text) partition by range (a);
create table p1 partition of p for values from (a) to (3);
create table p1 partition of p for values from ((select 1)) to (3);
create table p1 partition of p for values from (sum(1)) to (3);
create table p1 partition of p for values from (generate_series(1,2)) to (3);
create table p1 partition of p for values from (1) to (1);
create table p1 partition of p for values from (1,2) to (1);
create table p1 partition of p for values from (1) to (1,2);
create table p1 partition of p for values from (null) to (1);
create table p1 partition of p for values from ('x') to (1);
create table p1 partition of p for values from (true) to (1);
create table p1 partition of p for values in (1);
create table p1 partition of p for values with (modulus 2, remainder 1);
create table p1 partition of p for values from (1) to (10);
create table p2 partition of p for values from (5) to (15);
create table pd partition of p default;
create table pd2 partition of p default;
insert into p values (20,'a');
create table p3 partition of p for values from (15) to (25);
create table p4 partition of p1 for values from (15) to (25);
create table p4 (a int, b text);
alter table p attach partition p4 for values from (18) to (22);
alter table p attach partition p4 for values from (30) to (32);
alter table p attach partition p4 for values from (40) to (42);
create table h (a int) partition by hash (a);
create table h1 partition of h for values with (modulus 0, remainder 0);
create table h1 partition of h for values with (modulus 4, remainder 4);
create table h1 partition of h default;
create table h1 partition of h for values with (modulus 4, remainder 1);
create table h2 partition of h for values with (modulus 6, remainder 1);
create table h2 partition of h for values with (modulus 2, remainder 1);
create table h2 partition of h for values with (modulus 8, remainder 5);
create table l (a int) partition by list (a);
create table l1 partition of l for values in (1,2,null,1,null);
create table l2 partition of l for values in (2);
create table l2 partition of l for values in (null);
create table l2 partition of l for values from (1) to (2);
create table l2 partition of l for values in (1.5);
create table l2 partition of l for values in (minvalue);
insert into l values (5);
insert into l1 values (9);
insert into h values (0),(1),(2),(3),(4);
`, "--encoding=UTF8", "--locale=C")
}

// TestPort_PartitionConstraintdef: pg_get_partition_constraintdef of every shape of a bound.
func TestPort_PartitionConstraintdef(t *testing.T) {
	sameAsPG(t, `
set timezone='UTC';
create type mood as enum ('sad','ok');
create type cmp as (x int, y text);
create view bnd as select relname, pg_get_partkeydef(oid) k, pg_get_expr(relpartbound, oid) b, pg_get_partition_constraintdef(oid) c from pg_class where relispartition or relkind='p';
create table r3 (a int, b text, c numeric(6,2)) partition by range (a, b, c);
create table r3a partition of r3 for values from (1,'a',1) to (1,'b',2);
create table r3b partition of r3 for values from (1,'c',minvalue) to (2,maxvalue,maxvalue);
create table r3c partition of r3 for values from (3,minvalue,minvalue) to (3,'q',1);
create table r3e partition of r3 for values from (3,'q',1) to (3,'q',5);
create table r3f partition of r3 for values from (maxvalue,maxvalue,maxvalue) to (maxvalue,maxvalue,maxvalue);
create table r3f partition of r3 for values from (100,'z',1) to (maxvalue,maxvalue,maxvalue);
create table r3g partition of r3 for values from (minvalue,minvalue,minvalue) to (0,minvalue,minvalue);
create table r3d partition of r3 default;
create table e (a int, b int, "C d" text) partition by range ((a+b), abs(a), "C d" collate "C");
create table e1 partition of e for values from (1,1,'a') to (5,1,'b');
create table ed partition of e default partition by list (lower("C d"));
create table ed1 partition of ed for values in ('x','y',null);
create table ed2 partition of ed default partition by hash (a, "C d");
create table ec (a text collate "C") partition by list (a);
create table ec1 partition of ec for values in ('a','b');
create table ec2 partition of ec default;
create table ec3 (a text collate "C") partition by list (a collate "POSIX");
create table ec31 partition of ec3 for values in ('a','b');
create table o (a int) partition by range (a);
create table o1 partition of o default;
create table oa (a int[]) partition by list (a);
create table oa1 partition of oa for values in ('{1}','{2,3}');
create table oad partition of oa default;
create table full1 (a int) partition by range (a);
create table full1a partition of full1 for values from (minvalue) to (maxvalue);
create table full1d partition of full1 default;
create schema s2;
create type s2.m2 as enum ('u');
create table sm (a s2.m2) partition by list (a);
create table sm1 partition of sm for values in ('u');
create table ci (a cidr, d date) partition by range (a, d);
create table ci1 partition of ci for values from ('10.0.0.0/8','2024-01-02') to ('11.0.0.0/8','2025-01-02');
create table t1 (a timestamptz(2), iv interval day to second) partition by range (a, iv);
create table t11 partition of t1 for values from ('2024-01-02 03:04:05.678+00', '1 day 2 hours') to ('2025-01-02 00:00+00', '3 days');
select * from bnd order by 1;
set timezone='America/New_York';
set datestyle='SQL, DMY';
set search_path='';
select pg_get_partition_constraintdef('public.t11'::regclass), pg_get_partition_constraintdef('public.ci1'::regclass), pg_get_partition_constraintdef('public.sm1'::regclass);
select pg_get_partition_constraintdef('public.sm'::regclass), pg_get_partition_constraintdef(0), pg_get_partition_constraintdef(null);
`, "--encoding=UTF8", "--locale=C")
}

// TestPort_RenamePartitionKeyColumn: a renamed column of a partition key, and those of the partitions.
func TestPort_RenamePartitionKeyColumn(t *testing.T) {
	sameAsPG(t, `
create table p(a int, b text) partition by range(a);
create table p1 partition of p for values from (0) to (10);
create table p2 (b text, a int not null);
alter table p attach partition p2 for values from (10) to (20);
create index on p(a);
insert into p values (1,'x'),(11,'y');
begin;
alter table p rename column a to z;
select z from p1;
rollback;
select a,b from p order by a;
alter table p rename column a to k;
insert into p values (2,'x'),(12,'y');
select k,b from p order by k;
select * from p1 order by 1;
select * from p2 order by k;
select pg_get_partkeydef('p'::regclass);
alter table p1 rename column k to q;
alter table only p rename column k to q;
create table i1(a int, b int);
create table i2(c int) inherits (i1);
create table i3() inherits (i2);
alter table i1 rename b to bb;
select * from i3;
select bb from i1;
alter table i2 rename bb to c;
create table j1(a int);
create table j2 (a int);
create table j3() inherits (j1,j2);
alter table j1 rename a to aa;
create table e(a int, b int) partition by range ((a+b), b);
create table e1 partition of e for values from (0,0) to (10,10);
alter table e rename a to "A b";
select pg_get_partkeydef('e'::regclass);
insert into e values (1,2);
select * from e1;
`, "--encoding=UTF8", "--locale=C")
}

// TestPort_SatisfiesHashPartition: satisfies_hash_partition checks its arguments against the key.
func TestPort_SatisfiesHashPartition(t *testing.T) {
	sameAsPG(t, `
create table h (a int, b text) partition by hash (a, b);
create table h0 partition of h for values with (modulus 2, remainder 0) partition by hash (a);
create table l (a int) partition by list (a);
create table he (a int, b varchar) partition by hash ((a+1), lower(b), b);
select satisfies_hash_partition('h'::regclass, 4, 0, 1);
select satisfies_hash_partition('h'::regclass, 4, 0, 1::bigint, 'x'::text);
select satisfies_hash_partition('h'::regclass, 4, 0, 1, 'x'::varchar);
select satisfies_hash_partition('h'::regclass, 4, 0, 1, 1);
select satisfies_hash_partition('l'::regclass, 4, 0, 1);
select satisfies_hash_partition('pg_class'::regclass, 4, 0, 1);
select satisfies_hash_partition('he'::regclass, 4, 0, 1, 'x'::text, 'y'::varchar), satisfies_hash_partition('he'::regclass, 4, 1, 1, 'x'::text, 'y'::varchar),satisfies_hash_partition('he'::regclass, 4, 2, 1, 'x'::text, 'y'::varchar);
select satisfies_hash_partition('h0'::regclass, 4, 0, variadic array[1]), satisfies_hash_partition('h0'::regclass, 4, 0, variadic array[1,2]);
select satisfies_hash_partition('h0'::regclass, 4, 0, variadic array['a']);
select satisfies_hash_partition(0, 4, 0, 1);
select satisfies_hash_partition(99999999, 4, 0, 1);
select satisfies_hash_partition(null, 0, 0, 1), satisfies_hash_partition('h'::regclass, null, 0, 1);
select satisfies_hash_partition('h'::regclass, 4, -1, 1), 1;
`, "--encoding=UTF8", "--locale=C")
}

// TestPort_PartitionKeyExpressions: rows routed by expressions, functions of the user included.
func TestPort_PartitionKeyExpressions(t *testing.T) {
	sameAsPG(t, `
create function dbl(i int) returns int language sql immutable as 'select i*2';
create function pfx(i text) returns text language plpgsql immutable as 'begin return substr(i,1,1); end';
create type mood as enum ('sad','ok');
create function md(i int) returns mood language sql immutable as $$select case when i > 0 then 'ok'::mood else 'sad'::mood end$$;
create table u (a int) partition by range (dbl(a));
create table u1 partition of u for values from (10) to (20);
insert into u values (5),(9);
insert into u values (10);
create table v (a text) partition by list (pfx(a));
create table v1 partition of v for values in ('x');
insert into v values ('xyz');
insert into v values ('yz');
create table w (a int) partition by list (md(a));
create table w1 partition of w for values in ('ok');
insert into w values (1);
insert into w values (-1);
create table y (a int, b jsonb) partition by list ((b->>'k'));
create table y1 partition of y for values in ('q');
insert into y values (1,'{"k":"q"}');
insert into y values (1,'{"k":"r"}');
create table z (a int, b text) partition by list ((a is null));
create table z1 partition of z for values in (true);
insert into z values (null);
insert into z values (1);
create table z5 (a int, b text) partition by hash (coalesce(a, 0), upper(b));
create table z51 partition of z5 for values with (modulus 1, remainder 0);
insert into z5 values (1,'a');
insert into z5 values (null,null);
select tableoid::regclass, * from u;
select tableoid::regclass, * from v;
select tableoid::regclass, * from w;
select tableoid::regclass, * from y;
select tableoid::regclass, * from z;
select tableoid::regclass, * from z5;
`, "--encoding=UTF8", "--locale=C")
}

// TestPort_PartitionKeyFunctionsOfVarchar: functions take varchar and char(n) as
// text, which is then the type of the key.
func TestPort_PartitionKeyFunctionsOfVarchar(t *testing.T) {
	sameAsPG(t, `
CREATE TABLE r (v varchar(10), w character varying, i int) PARTITION BY RANGE (lower(v), (v || w), length(w));
CREATE TABLE r1 PARTITION OF r FOR VALUES FROM ('a', 'a', 1) TO ('b', 'b', 2);
CREATE TABLE rd PARTITION OF r DEFAULT;
INSERT INTO r VALUES ('A', 'x', 9), ('b', 'a', 1), ('B', 'a', 2) RETURNING tableoid::regclass, *;
CREATE TABLE h (v varchar(10), w char(5)) PARTITION BY HASH (lower(v), upper(w));
CREATE TABLE h0 PARTITION OF h FOR VALUES WITH (MODULUS 2, REMAINDER 0);
CREATE TABLE h1 PARTITION OF h FOR VALUES WITH (MODULUS 2, REMAINDER 1);
INSERT INTO h SELECT 'V' || i, 'w' || i FROM generate_series(1, 20) i;
SELECT tableoid::regclass, * FROM h ORDER BY 2;
SELECT partclass, partcollation FROM pg_partitioned_table ORDER BY 1;
`)
}

// TestPort_QuotedNamesInStoredExpressions: names that need quotes, and string
// literals, in the expressions that the catalog keeps as text.
func TestPort_QuotedNamesInStoredExpressions(t *testing.T) {
	sameAsPG(t, `
CREATE TABLE "Q" ("A b" int, "select" text, c text GENERATED ALWAYS AS ("select" || '"x') STORED, CONSTRAINT q CHECK ("A b" > 0));
INSERT INTO "Q" VALUES (1, 'v') RETURNING *;
INSERT INTO "Q" VALUES (0, 'v');
SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = '"Q"'::regclass;
CREATE TABLE p ("A b" int, b text) PARTITION BY LIST ("A b");
CREATE TABLE p1 PARTITION OF p (CONSTRAINT cc CHECK (b <> 'X y' AND "A b" <> 7)) FOR VALUES IN (1, 7);
INSERT INTO p VALUES (1, 'X y');
INSERT INTO p VALUES (7, 'x');
INSERT INTO p VALUES (1, 'x y') RETURNING *;
`)
}

// TestPort_SelectFromOnlyPartitioned: ONLY leaves out the partitions, and the
// partitioned table itself has no rows.
func TestPort_SelectFromOnlyPartitioned(t *testing.T) {
	sameAsPG(t, `
CREATE TABLE p (a int) PARTITION BY LIST (a);
CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1);
CREATE TABLE p2 PARTITION OF p FOR VALUES IN (2) PARTITION BY LIST (a);
CREATE TABLE p21 PARTITION OF p2 FOR VALUES IN (2);
INSERT INTO p VALUES (1), (2);
SELECT * FROM ONLY p;
SELECT * FROM ONLY p2;
SELECT * FROM ONLY p1;
SELECT count(*), max(a) FROM ONLY p;
SELECT * FROM ONLY p JOIN p q USING (a);
SELECT a, p.tableoid::regclass FROM p LEFT JOIN ONLY p2 USING (a) ORDER BY a;
CREATE VIEW v AS SELECT * FROM ONLY p;
SELECT * FROM v;
SELECT (SELECT count(*) FROM ONLY p), EXISTS (SELECT FROM ONLY p);
INSERT INTO p1 SELECT * FROM ONLY p;
UPDATE ONLY p SET a = a RETURNING *;
DELETE FROM ONLY p RETURNING *;
SELECT count(*) FROM p;
`)
}
