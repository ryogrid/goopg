-- The rows of pg_depend for types, by which pg_dump orders its objects.
create schema d;
create domain zipcode as text;
create domain d.dom as zipcode;
create type zcolor as enum ('a');
create type zcomp as (x int);
create type zr as range (subtype = int4);
create type acomp as (a zipcode[], b zcolor[], c zcomp[], d zr[], e zipcode, f zcolor, g zcomp, h zr, i int[], j d.dom);
create domain adom as zipcode[];
create domain adom2 as zcolor[];
create table atab (a zipcode[], b zcolor[], c zcomp[], d zr[], e acomp[], f d.dom, g int);
create view av as select a, g from atab;
create function af(zipcode[], zcolor[], zcomp[], atab, int, out d.dom, out zr[]) language sql as 'select null::d.dom, null::zr[]';
create function af2(zcolor) returns setof atab language sql as 'select * from atab';
create function af3(int, zcomp) returns int language sql as 'select 1';
create type bt;
create function zcast(zcomp) returns zcolor language sql as $$select 'a'::zcolor$$;
create cast (zcomp as zcolor) with function zcast(zcomp);
set client_min_messages = warning;
create function btin(cstring) returns bt language internal immutable strict as 'textin';
create function btout(bt) returns cstring language internal immutable strict as 'textout';
create type bt (input = btin, output = btout);
select o, r, deptype from (select pg_describe_object(classid, objid, objsubid) o, pg_describe_object(refclassid, refobjid, refobjsubid) r, deptype
  from pg_depend where classid in (1247, 1259, 1255, 2605) and refclassid in (1247, 1255) and objid >= 16384) x
  where o !~ '^(function|cast from) zr|pg_toast' order by o collate "C", r collate "C", deptype;
