# CREATE, DROP and ALTER OPERATOR
create schema os
create function os.f(int, int) returns bool language sql immutable as 'select $1 = $2'
create function g(anyelement, anyelement) returns bool language sql immutable as 'select $1 = $2'
create function g2(int[], int) returns bool language sql immutable as 'select $2 = any($1)'
create type q."Mixed" as (a int)
create type "Mixed" as (a int)
create function mx("Mixed", "Mixed") returns bool language sql immutable as 'select ($1).a = ($2).a'
create operator ~=~ (function = os.f, leftarg = int, rightarg = int, commutator = ~=~, negator = ~!=~, restrict = eqsel, join = eqjoinsel, hashes, merges)
create operator ~=~ (function = os.f, leftarg = int, rightarg = int4)
create operator ~~=~~ (function = g, leftarg = anyelement, rightarg = anyelement)
create operator @=@ (function = g2, leftarg = int[], rightarg = int)
create operator @=@ (function = mx, leftarg = "Mixed", rightarg = "Mixed")
create operator @=@ (function = nosuch, leftarg = int, rightarg = int)
create operator @=@ (function = os.f, leftarg = text, rightarg = int)
create operator @=@ (function = os.f, leftarg = nosuch, rightarg = int)
create operator @=@ (leftarg = int, rightarg = int)
create operator @=@ (function = os.f)
create operator @=@ (function = os.f, leftarg = int)
create operator nos.@=@ (function = os.f, leftarg = int, rightarg = int)
create operator @=@ (function = int4pl, leftarg = int, rightarg = int, restrict = eqsel)
create operator @=@ (function = int4eq, leftarg = int, rightarg = int, restrict = nosuch)
create operator @=@ (function = int4eq, leftarg = int, rightarg = int, join = eqsel)
create operator @=@ (function = int4eq, leftarg = int, rightarg = int, restrict = int4pl)
set search_path = os, public
create operator #=# (function = f, leftarg = int, rightarg = int)
reset search_path
select oprname, oprnamespace::regnamespace, oprleft::regtype, oprright::regtype, oprcode, oprrest, oprjoin, oprcanhash, oprcanmerge, oprkind, oprcom::regoperator from pg_operator where oid > 16000 and oprcode <> 0 order by 1,3
select array[1,2] @=@ 2, row(1)::"Mixed" @=@ row(1)::"Mixed", 3 ~~=~~ 3, 'x'::text ~~=~~ 'y'
select 1 #=# 2
select 1 operator(os.#=#) 2
set search_path = os, public
select 1 #=# 2
reset search_path
drop operator #=# (int, int)
drop operator if exists #=# (int, int)
drop operator os.#=# (int, int)
drop operator if exists @=@ (int[], integer)
select count(*) from pg_operator where oprname = '@=@'
drop operator ~~=~~ (anyelement, anyelement)
alter operator ~=~ (int, int) set (restrict = none)
alter operator @@@@ (int, int) set (restrict = none)
create operator @- (function = int4mi, leftarg = int, rightarg = int)
select 3 @- 1, 3 @- -1
create operator =- (function = int4mi, leftarg = int, rightarg = int)
create operator => (function = int4mi, leftarg = int, rightarg = int)
create operator <> (function = int4mi, leftarg = int, rightarg = text)
create operator != (function = int4eq, leftarg = int, rightarg = int)
select 1 != 1, 1 <> 1, 1 operator(public.!=) 1, 1 operator(public.<>) 1
drop operator public.<> (int, int)
create function pl(text, int) returns text language sql immutable as 'select $1 || $2::text'
create operator + (function = pl, leftarg = text, rightarg = int)
select 'a'::text + 1, 'a' + 1
select 1 + 1 + 1
select '5' + 1
create operator @# (function = int4um, rightarg = int)
select @# 5, -@# 5, @# -5, @# 2 * 3, @# 2 ^ 2
select 2 + @# 3
select sum(1) ~=~ 1
