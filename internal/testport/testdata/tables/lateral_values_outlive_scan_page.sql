-- Parts of a string of the outer row, computed in a LATERAL item, must outlive the
-- page of the scan they came from. The rows fill many pages.
create table lo (id int, s text, b bytea, a text[]);
insert into lo select g, t, t::bytea, array[t, 'q' || t] from (select g, repeat(chr(65 + (g / 7) % 26), 20) || lpad(((g / 7) % 400)::text, 6, '0') || repeat('z', 60) t from generate_series(1, 6000) g) q;
create index lo_id on lo (id);
analyze lo;
set max_parallel_workers_per_gather = 0;
select count(distinct l.t), min(l.t), max(l.t) from lo, lateral (select substr(lo.s, 15, 12) t) l;
select count(distinct l.t) from lo, lateral (select substr(lo.s, 15, 12) t offset 0) l;
select count(distinct l.t) from lo, lateral (select substr(lo.s, 15, 12) t limit 1) l;
select count(distinct l.t) from lo, lateral (values (substr(lo.s, 15, 12))) l(t);
select count(distinct l.t) from lo, lateral (select split_part(lo.s, 'z', 1) t offset 0) l;
select count(distinct l.t) from lo, lateral (select rtrim(lo.s, 'z') t offset 0) l;
select count(distinct l.t) from lo, lateral (select btrim(lo.s, 'z') t offset 0) l;
select count(distinct l.t) from lo, lateral (select substr(lo.b, 15, 12) t offset 0) l;
select count(distinct l.t) from lo, lateral (select lo.a[1] t offset 0) l;
select count(distinct u) from lo, regexp_split_to_table(lo.s, 'z+') u;
select md5(string_agg(l.t, ',' order by lo.id)) from lo, lateral (select substr(lo.s, 15, 12) t offset 0) l;
select count(distinct f) from (select first_value(l.t) over (partition by lo.id / 7 order by lo.id) f from lo, lateral (select substr(lo.s, 15, 12) t offset 0) l) x;
set enable_seqscan = off;
set enable_indexscan = off;
select count(distinct l.t) from lo, lateral (select substr(lo.s, 15, 12) t) l where lo.id > 0;
drop table lo;
