-- Equal keys of a partitioned table have to be in one partition (DefineIndex).
\set VERBOSITY verbose
create table p1(a int, b int unique) partition by hash(a);
create table p1(a int, b int primary key) partition by list(a);
create table p1(a int, b int, c text, primary key(b,c)) partition by range(a,b);
create table p1(a int, b int, unique(a)) partition by range((a+b));
create table p1(a int, b int, unique(b,a)) partition by range(a,b);
create table p2(a int, b int, c text) partition by hash(a);
create unique index on p2(b);
create unique index on p2((a+1));
create unique index on p2(b) include (a);
create unique index p2_u on p2(b,a);
create unique index on p2(a) where b>1;
alter table p2 add primary key(b);
alter table p2 add unique(b);
alter table p2 add constraint x unique(c) include (a);
alter table p2 add primary key(a);
create table p3(a int, b int) partition by range((a+b));
create unique index on p3(a);
alter table p3 add primary key(a);
create table p4(a int, b int, exclude using btree (b with =)) partition by hash(a);
create table p4(a int, b int, exclude using btree (a with =)) partition by hash(a);
create table p5(a int, c text collate "C") partition by hash(c);
create unique index on p5(c collate "POSIX");
create unique index on p5(c text_pattern_ops);
create unique index on p5(c);
create table p6(a int, b int) partition by hash(a);
create table p6_1 partition of p6 for values with (modulus 1, remainder 0) partition by list(b);
create unique index on p6(a);
create table p6_2(a int unique, b int) partition by hash(b);
create unique index on only p6(a);
\d p2
\d p6
create table p7(a int, b int) partition by hash(a); create unique index on p7(a);
create table p7_1(b int, a int) partition by list(b);
alter table p7 attach partition p7_1 for values with (modulus 1, remainder 0);
create table p7_2 partition of p7 for values with (modulus 1, remainder 0) partition by list(b);
create extension if not exists postgres_fdw; create server if not exists ls foreign data wrapper postgres_fdw;
create table p8(a int, b int) partition by hash(a); create foreign table p8_1 partition of p8 for values with (modulus 2, remainder 0) server ls;
create unique index on p8(a); create index p8_i on p8(b); alter table p8 add primary key(a); alter table p8 add unique(a);
create table p9(a int primary key, b int) partition by hash(a); create foreign table p9_1 partition of p9 for values with (modulus 2, remainder 0) server ls;
create foreign table p9_2(a int, b int) server ls; alter table p9 attach partition p9_2 for values with (modulus 2, remainder 1);
create index on p9(b); \d p9
create table p10(a int, b box, c int, exclude using gist (b with &&)) partition by hash(a);
create table p10(a int, b box, c int, exclude using gist (b with &&)) partition by hash(c);
drop table if exists p10;
create table lk(like p7 including indexes) partition by list(b);
drop table if exists lk;
drop server ls cascade;
