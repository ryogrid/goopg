-- a number has no cast to an array
do $$ declare a int[]; begin a := 4; end $$;
do $$ declare a int[]; i int := 5; begin a := i; end $$;
do $$ declare a text[]; begin a := true; end $$;
do $$ declare a text[]; d date := '2020-1-2'; begin a := d; end $$;
do $$ declare a int[]; begin a[1:2] := 4; end $$;
do $$ declare a int[]; begin a := 1.5::numeric; end $$;
do $$ declare a int[]; begin a := 1.5::float8; end $$;
do $$ declare a int[] := null; begin a := null; a[2] := 1.7; raise notice '%', a; a := '{1,2}'::text; raise notice '%', a; a := array[1.5,2]; raise notice '%', a; end $$;
do $$ declare v pg_class%rowtype; v1 v%type[]; x int[]; x1 x%type[]; begin raise notice '%', pg_typeof(x1); end $$;
do $$ declare a int; begin a := from pg_class; end $$;
