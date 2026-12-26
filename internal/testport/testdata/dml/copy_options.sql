create table f(a text, b text, c text);
copy f from stdin (format csv, null 'N', force_null (a), force_not_null (b));
"N",N,N
\.
copy f from stdin (format csv, null 'N', force_null *, force_not_null *);
"N",N,"N"
\.
copy f from stdin (format csv, delimiter E'\t', null '\N');
a	b,c	\N
\.
copy f from stdin (format csv, quote '''');
'it''s',x,y
\.
copy f(a) from stdin (format csv, force_null (b));
copy f(a) from stdin (format csv, force_not_null (b));
copy f(a) to stdout (format csv, force_quote (b));
copy f(a) from stdin (format csv, force_null (zz));
copy f to stdout (format csv, quote '''');
copy f to stdout (format csv, delimiter E'\t', null '\N');
copy f from stdin (delimiter '|', null 'nil');
a\|b|\N|nil
x\|y
\.
copy f from stdin (delimiter '|', null 'nil');
a\|b|\N|nil
\.
select a, a is null an, b, b is null bn, c, c is null cn from f;
copy f to stdout (delimiter '|');
create table g(a text);
copy g from stdin;
\X41
\x4
\xzz
x\N
one\
two
\.
copy g from stdin (null 'nil');
\N
nil
\.
copy g from stdin csv;
"a
b"
"\."
\.
copy g from stdin (delimiter 'ab');
copy g from stdin (delimiter 'a');
copy g from stdin (delimiter E'\n');
copy g from stdin (null E'\n');
copy g from stdin (format csv, quote ',');
copy g from stdin (format csv, quote '||');
copy g from stdin (format csv, quote '|', escape 'xy');
copy g from stdin (format csv, force_null (a), escape '');
copy g to stdout (format csv, force_quote (zz));
copy g (a) to stdout (format csv, delimiter ';', escape '\', quote '"');
select a, a is null from g;
copy (select 'a"b\c' x) to stdout (format csv, escape '\');
copy (select 'a"b\c' x) to stdout (format csv, quote '\');
