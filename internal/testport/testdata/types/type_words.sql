-- DEC, the type names of more than one word and those with a modifier, wherever a type
-- is written.
create schema d;
create domain d.dom as int;
create type d.en as enum ('a');
create table t (a dec, b dec(5,2), c dec[], d dec(3)[], e int array, f varchar(3) array[4], g "char", h char, dec int);
\d t
create type c as (a d.dom, b d.en, c timestamp(3) with time zone, d time(2) without time zone, e timestamp(3), f dec(4,2),
  g national character varying(5), h nchar(3), i national char varying, k bit varying(4), l double precision, m d.en[],
  n timestamp(2) with time zone[], o interval(3), p interval day to second(3), q dec[], r "char", s char, u bit, v float(3),
  w int array, x varchar(3) array[4]);
\d c
alter type c add attribute y dec(3), add attribute z timestamp(1) with time zone, alter attribute a type national character;
\d c
create table tc of c;
\d tc
select '2000-01-01 00:00:00.12345+00'::timestamptz = (row(null,null,'2000-01-01 00:00:00.12345+00',null,null,1.239,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null)::c).c,
  (row(null,null,null,null,null,1.239,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null)::c).f;
select '1.25'::dec(3,1), cast(2 as dec), '{1.5}'::dec[], dec '1.5', dec(3,1) '1.25', (select 1 as dec);
select dec from t;
select '{1,2}'::int array, array[1,2]::int[][2];
create domain dd as dec(5,1);
select 1.25::dd;
create function fdec(dec) returns dec language sql as 'select $1';
\df fdec
