-- A char(n) that is added to a text or varchar array loses its padding, one that comes first keeps it.
create table t (c char(3), v varchar(4), t text, ta text[], ca char(3)[], va varchar(4)[], n name); insert into t values ('ab', 'ab', 'x', '{p}', '{q}', '{r}', 'nn');
select ta || c, c || ta, ca || c, c || ca, va || c, ca || t, t || ca, ca || v, ta || v, va || v, ta || n from t;
select array['x', t] || c, array[c] || t, array[c] || c, array[t] || c::char(5) from t; select pg_typeof(ta || c), pg_typeof(ca || c), pg_typeof(ca || v) from t;
select array['x'] || c from t; select array_append(ta, c), array_prepend(c, ta), array_append(ca, c), array_cat(ta, ca) from t; select ta || ca, ca || ta from t; select ta || 'ab '::char(3), ta || null::char(3) from t;
select ta || 'ab '::"char", ta || 'ab '::char, ta || 'ab '::bpchar, ta || c::"char", ta || '{"b "}'::char(2)[], ta || '{b}' from t;
