-- to_timestamp, to_date and to_number read their input as formatting.c does
\pset null NULL
set timezone = 'Europe/Berlin';
select to_date('foo', 'YYYY');
select to_date('2020 Feb 30', 'YYYY Mon DD');
select to_date('2020 Foo 30', 'YYYY Mon DD');
select to_date('2020-60', 'YYYY-DDD'), to_date('Tuesday 5 January 2021', 'Day DD Month YYYY'), to_date('2020-W05-3', 'IYYY-"W"IW-ID');
select to_date('2020-W05', 'YYYY-"W"IW');
select to_date('2020xx01', 'YYYYMM');
select to_date('20201', 'YYYYMM');
select to_date('21', 'YY'), to_date('5', 'Y'), to_date('520', 'YYY'), to_date('', 'YYYY'), to_date(null, 'YYYY'), to_date('2020', '');
select to_date('44 BC', 'YYYY BC'), to_date('20 21', 'CC YY'), to_date('6 bc', 'CC bc'), to_date('2,020 XII', 'Y,YYY RM');
select to_date('2,x', 'Y,YYY');
select to_date('99999999999', 'YYYY');
select to_date('5874898-01-01', 'YYYY-MM-DD');
select to_date('60', 'DDD');
select to_date('2020 2021', 'YYYY YYYY');
select to_timestamp('2020-13-01', 'YYYY-MM-DD');
select to_timestamp('20200102 030405.123456', 'YYYYMMDD HH24MISS.US'), to_timestamp('20200102 030405.1', 'YYYYMMDD HH24MISS.FF3');
select to_timestamp('2020-01-02 12:30 PM', 'YYYY-MM-DD HH:MI AM'), to_timestamp('2020-01-02 12:30 a.m.', 'YYYY-MM-DD HH12:MI p.m.');
select to_timestamp('13:00', 'HH:MI');
select to_timestamp('25:00', 'HH24:MI');
select to_timestamp('2020-07-01 10:00 EST', 'YYYY-MM-DD HH24:MI TZ'), to_timestamp('2020-07-01 10:00 -05:30', 'YYYY-MM-DD HH24:MI TZH:TZM'),
  to_timestamp('2020-07-01 10:00+02', 'YYYY-MM-DD HH24:MIOF'), to_timestamp('2020-07-01 10:00 CEST', 'YYYY-MM-DD HH24:MI TZ');
select to_timestamp('2020-07-01 10:00 FOO', 'YYYY-MM-DD HH24:MI TZ');
select to_timestamp('2020-07-01 10:00+17', 'YYYY-MM-DD HH24:MIOF');
select to_timestamp('2020/01/02', 'FXYYYY-MM-DD'), to_timestamp('2020   01', 'YYYY MM'), to_timestamp('2020-01-02', 'YYYY MM DD');
select to_timestamp('2020  01', 'FXYYYY MM');
select to_timestamp('86399 2020', 'SSSSS YYYY'), to_timestamp('2nd 2020', 'DDth YYYY'), to_timestamp('3 2020', 'Q YYYY');
select pg_typeof(to_timestamp('2020', 'YYYY')), pg_typeof(to_number('1', '9'));
select to_number('foo', '999');
select to_number('1,234.50', '9G999D99'), to_number('-12.3', 'S99.9'), to_number('<12>', '99PR'), to_number('$12', 'L99'), to_number('12-', '99S'),
  to_number('12.', '99.9'), to_number('1234', '99'), to_number('12.345', '99.99'), to_number('12', '99V99'), to_number('', '9'), to_number('1', '');
select to_number('1 2', '9 9'), to_number('ab12', '"ab"99'), to_number('12th', '99th'), to_number('-1', 'MI9'), to_number('+1', 'SG9');
select to_number('MCMXCIX', 'RN'), to_number(' xiv ', 'rn');
select to_number('IIII', 'RN');
select to_number('1e3', '9EEEE');
