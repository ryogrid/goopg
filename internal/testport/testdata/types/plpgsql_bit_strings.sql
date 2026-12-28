-- P18-172: operators on bit strings and ~ on inet in PL/pgSQL
do $$ declare b bit(3) := '101'; h inet := '10.0.0.1'; r int4range := '[1,3)'; begin raise notice '% % % %', b << 1, b >> 1, h << '10.0.0.0/8', r << '[5,6)'; raise notice '% % %', (b'101' << 1), coalesce((b'101' << 1), '111'), h <<= '10.0.0.0/8'::inet; raise notice '% %', h >> '10.0.0.2'::inet, r >> '[0,1)'; raise notice '% %', b & '011', b | '010'; raise notice '% % %', ~b, b # '111', ~h; raise notice '% %', h & '255.0.0.0', h | '0.0.0.1'; end $$;
create function f(id int, h inet) returns bit(3) language plpgsql as $fn$ begin return coalesce((b'101' << 1), '111'); end $fn$; select f(1, null);
create function f2(h inet) returns bool language plpgsql as $fn$ begin return h << '10.0.0.0/8'::inet; end $fn$; select f2('10.0.0.1');
do $$ begin raise notice '%', b'101' << 1; end $$;
do $$ begin raise notice '%', '101'::bit(3) << 1; end $$;
do $$ begin raise notice '%', b'101' & b'110'; end $$;
do $$ begin raise notice '%', ~ b'101'; end $$;
do $$ begin raise notice '%', b'101' || b'110'; end $$;
do $$ begin raise notice '%', (b'101' << 1)::text; end $$;
do $$ declare x bit(3); begin x := b'101' << 1; raise notice '%', x; end $$;
do $$ begin raise notice '%', '10.0.0.1'::inet << '10.0.0.0/8'::inet; raise notice '%', '10.0.0.1'::inet + 1;  raise notice '%', '[1,3)'::int4range << '[5,6)'::int4range; raise notice '%', '(1,2)'::point << '(3,4)'::point; end $$;
do $$ declare b bit(3) := '101'; begin raise notice '%', ~b; end $$;
do $$ declare h inet := '10.0.0.1'; begin raise notice '%', ~h; end $$;
do $$ declare h macaddr := '08:00:2b:01:02:03'; begin raise notice '%', ~h; end $$;
do $$ declare b bit(3) := '101'; begin raise notice '%', b # '111'; end $$;
do $$ declare b bit(3) := '101'; begin raise notice '%', b # b'111'; end $$;
do $$ declare b bit(3) := '101'; begin raise notice '%', b # b; raise notice '%', ~ (b << 1); end $$;
do $$ declare p point := '(1,2)'; begin raise notice '%', @-@ '[(0,0),(1,1)]'::lseg; raise notice '%', - '1 day'::interval; end $$;
