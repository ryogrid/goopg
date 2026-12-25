-- varchar has no operators: against char(n) it is compared as bpchar, blanks at the
-- end do not count. A join of such keys has the same rows if it is done remotely,
-- locally or between servers.
SET client_min_messages = warning;
CREATE EXTENSION postgres_fdw;
DO $$ BEGIN
  FOR i IN 1..2 LOOP
    EXECUTE format('CREATE SERVER s%s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host ''127.0.0.1'', port %L, dbname %L)', i, current_setting('port'), current_database());
    EXECUTE format('CREATE USER MAPPING FOR CURRENT_USER SERVER s%s OPTIONS (user %L, password_required ''false'')', i, current_user);
  END LOOP;
END $$;
CREATE SCHEMA r;
create table r.rc(c char(4), n int); create table r.rv(v varchar(6), n int, t text); create table r.rb(b bpchar, n int);
insert into r.rc values ('a',1),('b',2),('c d',3),('',4),(null,5); insert into r.rv values ('a',1,'a'),('a  ',2,'a '),('b ',3,'b'),(' b',4,'b '),('',5,''),('  ',6,' '),(null,7,null); insert into r.rb values ('a',1),('a  ',2),('b ',3);
insert into r.rc select 'k'||g, 100+g from generate_series(1,300) g; insert into r.rv select 'k'||g||' ', 100+g, 'k'||g from generate_series(1,300) g; analyze r.rc, r.rv, r.rb;
create foreign table rc(c char(4), n int) server s1 options(schema_name 'r'); create foreign table rv(v varchar(6), n int, t text) server s1 options(schema_name 'r'); create foreign table rb(b bpchar, n int) server s1 options(schema_name 'r');
create foreign table rv2(v varchar(6), n int, t text) server s2 options(schema_name 'r', table_name 'rv'); create foreign table rb2(b bpchar, n int) server s2 options(schema_name 'r', table_name 'rb');
create table lv(v varchar(6), n int); insert into lv select v, n from rv; create table lc(c char(4), n int); insert into lc select c,n from rc; create index on lv(v); create index on lc(c); analyze lv; analyze lc;
analyze rc; analyze rv; analyze rb; analyze rv2; analyze rb2;
\set q1 'select c.n, v.n from rc c join rv v on c.c = v.v where c.n < 105 order by 1,2'
\set q2 'select c.n, v.n from rc c left join rv v on v.v = c.c and v.n < 50 where c.n < 50 order by 1,2'
\set q3 'select n from rc where c in (select v from rv) and n < 105 order by 1'
\set q4 'select n from rv where v in (select c from rc) and n < 105 order by 1'
\set q5 'select n from rv where not exists (select 1 from rc where rc.c = rv.v) order by 1'
\set q6 'select c.n, b.n, v.n from rc c join rb b on b.b = c.c join rv v on v.v = b.b order by 1,2,3'
\set q7 'select c.n, v.n from rc c join rv v on c.c = v.t where v.n < 50 order by 1,2'
\set q8 'select n from rv where v = \'a\'::bpchar order by 1'
\set q9 'select n from rc where c = \'a  \'::varchar order by 1'
\set q10 'select n from rc where c = any(array[\'a \',\'b\']::varchar[]) order by 1'
\set q11 'select n from rv where v <> \'a\'::char(3) and n < 50 order by 1'
\set q12 'select c.n, v.n from rc c join rv2 v on c.c = v.v where c.n < 105 order by 1,2'
\set q13 'select c.n, v.n from rc c full join rv v on c.c = v.v where coalesce(c.n,0) < 50 and coalesce(v.n,0) < 50 order by 1,2'
\set q14 'select c.n, v.n from lc c join rv v on c.c = v.v where c.n < 105 order by 1,2'
\set q15 'select c.n, v.n from rc c join lv v on c.c = v.v where c.n < 105 order by 1,2'
\set q16 'select c.n, v.n from rc c join rv v on c.c > v.v where c.n < 5 and v.n < 5 order by 1,2'
\set q17 'select n from rc where c in (\'a \'::varchar, \'b\') order by 1'
\set q18 'select n from rv where v in (\'a \'::char(3), \'b\') order by 1'
\set q19 'select n from rv where v like \'a\'::char(3) order by 1'
\set ex 'explain (verbose, costs off)'
:q1; :ex :q1;
:q2; :ex :q2;
:q3; :ex :q3;
:q4; :ex :q4;
:q5; :ex :q5;
:q6; :ex :q6;
:q7; :ex :q7;
:q8; :ex :q8;
:q9; :ex :q9;
:q10; :ex :q10;
:q11; :ex :q11;
:q12; :ex :q12;
:q13; :ex :q13;
:q14; :ex :q14;
:q15; :ex :q15;
:q16; :ex :q16;
:q17; :ex :q17;
:q18; :ex :q18;
:q19; :ex :q19;
set enable_hashjoin=off;
:q1;
:q2;
:q3;
:q4;
:q5;
:q6;
:q7;
:q8;
:q9;
:q10;
:q11;
:q12;
:q13;
:q14;
:q15;
:q16;
:q17;
:q18;
:q19;
set enable_mergejoin=off;
:q1;
:q2;
:q3;
:q4;
:q5;
:q6;
:q7;
:q8;
:q9;
:q10;
:q11;
:q12;
:q13;
:q14;
:q15;
:q16;
:q17;
:q18;
:q19;
reset enable_hashjoin; set enable_nestloop=off;
:q1;
:q2;
:q3;
:q4;
:q5;
:q6;
:q7;
:q8;
:q9;
:q10;
:q11;
:q12;
:q13;
:q14;
:q15;
:q16;
:q17;
:q18;
:q19;
reset all;
prepare p(varchar) as select n from rc where c = $1 order by 1; prepare q(bpchar) as select n from rv where v = $1 order by 1; prepare r(text) as select n from rc where c=$1 order by 1; prepare u as select n from rc where c = $1 order by 1;
set plan_cache_mode=force_generic_plan; execute p('a  '); :ex execute p('a  '); execute q('a  '); :ex execute q('a '); execute r('a '); :ex execute r('a '); execute u('a '); :ex execute u('a ');
