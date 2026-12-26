package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const scanDecodingTable = `create function big(seed int, len int) returns text language sql as $$ select string_agg(md5((seed*1000+i)::text),'') from generate_series(1,len/32) i $$;
create type en as enum ('z','y','x');
create table s(id int, k int, e en, big text, bb bytea, ar text[], j jsonb, old int) with (autovacuum_enabled = off);
insert into s select i, i%50, (array['z','y','x'])[1+i%3]::en, big(i, case when i%20=0 then 4000 else 64 end), decode(big(i, case when i%20=5 then 8000 else 64 end), 'hex'),
 array['a', i::text, big(i, case when i%19<2 then 3200 else 64 end)], ('{"k":'||i||',"v":"'||big(i, case when i%19=3 then 3200 else 64 end)||'"}')::jsonb, i from generate_series(1,400) i;
alter table s add nw text default 'dflt', add ne en default 'y';
insert into s(id,k,e,nw) select i, i%50, 'y', null from generate_series(401,420) i;
delete from s where id%11=0;
create index s_id on s(id); create index s_k on s(k); create index s_e on s(e,id); create index s_i on s(id) include (e,nw,ne); create index s_p on s(k) where length(big) > 100;
vacuum analyze s; update s set old = 0 where id > 390 or id between 30 and 60;
`

// Each kind of scan gives the same rows: enums in their order, out-of-line
// values, columns that a row is too short for, HOT chains on a lossy page.
// Bitmap heap scans compared the labels of enums and pointers to TOAST values,
// and left out rows whose decoding failed. The answers are PostgreSQL's.
func TestPort_ScansDecodeAlike(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "scandec")
	n.AppendConf("autovacuum = off")
	n.Start()
	defer n.Stop(tapnode.StopImmediate)
	n.SafePSQL("postgres", scanDecodingTable)

	const parallel = "set parallel_setup_cost = 0; set parallel_tuple_cost = 0; set min_parallel_table_scan_size = 0; set min_parallel_index_scan_size = 0; set max_parallel_workers_per_gather = 3;"
	off := func(kinds ...string) string {
		return "set enable_" + strings.Join(kinds, " = off; set enable_") + " = off;"
	}
	const probe = "select sum(id), min(e), sum(length(big)) from s where id < 300 and e > 'z'"
	for _, m := range []struct{ name, set, probe, node string }{
		{"seq", off("indexscan", "bitmapscan", "indexonlyscan", "tidscan"), probe, "Seq Scan"},
		{"parallel seq", off("indexscan", "bitmapscan", "indexonlyscan") + parallel, probe, "Parallel Seq Scan"},
		{"index", off("seqscan", "bitmapscan", "indexonlyscan"), probe, "Index Scan"},
		{"index only", off("seqscan", "bitmapscan", "indexscan"), "select id from s where id < 9", "Index Only Scan"},
		{"bitmap", off("seqscan", "indexscan", "indexonlyscan"), probe, "Bitmap Heap Scan"},
		{"lossy bitmap", "set work_mem = '64kB';" + off("seqscan", "indexscan", "indexonlyscan"), probe, "Bitmap Heap Scan"},
		{"parallel, bitmap", off("seqscan", "indexscan", "indexonlyscan") + parallel, probe, "Gather"}, // no parallel bitmap scan yet
	} {
		if plan := n.SafePSQL("postgres", m.set+"explain (costs off) "+m.probe); !strings.Contains(plan, m.node) {
			t.Errorf("%s: the plan is\n%s", m.name, plan)
		}
		for _, c := range [][2]string{
			{"select count(*), min(e), max(e), sum(id) from s where id < 200 and e > 'z'", "121|y|x|12079"},
			{"select count(*) from s where e >= 'y'", "261"},
			{"select count(*), sum(old) from s where e < 'x' and id > 100", "200|43173"},
			{"select sum(length(big)), md5(string_agg(big, '' order by id)) from s where id < 200", "47008|3bd7324ea2f6515320050e5feaa790c6"},
			{"select count(*) from s where id < 200 and length(big) > 100", "9"},
			{"select count(*), min(e) from s where k < 41 and length(big) > 100 and e = 'x'", "7|x"},
			{"select md5(string_agg(md5(bb), '' order by id)) from s where id < 200 and length(bb) > 100", "0ca439ff023b157c19a801e9c204b779"},
			{"select md5(string_agg(ar[2] || length(ar[3]), '' order by id)) from s where id < 100 and ar[1] = 'a'", "b4657924b6580528e850cf8af68b11a1"},
			{"select count(*), sum((j->>'k')::int) from s where id < 100 and length(j->>'v') > 100", "5|281"},
			{"select count(*), count(nw), min(ne) from s where id > 390 and (nw = 'dflt' or nw is null)", "27|9|y"},
			{"select string_agg(id || ne::text || coalesce(nw, '-') || e, ' ' order by id) from s where id between 399 and 402", "399ydfltz 400ydflty 401y-y 402y-y"},
			{"select string_agg(id || ':' || length(big), ' ' order by id) from s where (id = 20 or k = 3) and e > 'z'", "20:4000 53:64 103:64 203:64 353:64"},
			{"select count(*), sum(length(y.big)) from s x join s y on y.id = x.id + 3 and y.e = x.e where x.id < 200 and y.big > 'c'", "38|22112"},
			{"select string_agg(l, ' ') from (select e || ',' || count(*) || ',' || sum(length(big)) l from s where id < 300 group by e order by e) q", "z,90,21504 y,91,21568 x,91,25504"},
			{"select id, length(big) from s where ctid = (select ctid from s where id = 20)", "20|4000"},
			{"select count(*), min(e), sum(length(big)) from s where ctid < '(1000,0)' and e > 'z'", "261|y|66720"},
			{"select count(*), max(e), sum(length(big)) from s tablesample system (100) where e < 'x'", "261|y|62784"},
			{"select count(*), max(e), sum(length(big)) from s tablesample bernoulli (100) where e < 'x' and length(ar[3]) > 10", "243|y|62784"},
			{"select string_agg(id || e::text || length(big), ' ') from (select * from s where id in (20, 21) order by id for update) q", "20x4000 21z64"},
		} {
			if got, err := n.PSQL("postgres", m.set+c[0]); err != nil || got != c[1] {
				t.Errorf("%s: %s: %v %.300s, want %s", m.name, c[0], err, got, c[1])
			}
		}
	}

	// Referential actions compare values that are out of line on both sides.
	got := n.SafePSQL("postgres", `create table fp(a text primary key, c int); alter table fp alter a set storage external;
create table fc(id int, a text references fp on update cascade on delete set null); alter table fc alter a set storage external;
insert into fp values (big(1, 2400), 1), (big(2, 2400), 2); insert into fc values (1, big(1, 2400)), (2, big(2, 2400));
update fp set a = a; update fp set a = big(5, 2400) where c = 1; delete from fp where c = 2; select id, a = big(5, 2400) from fc order by id`)
	if got != "1|t\n2|" {
		t.Errorf("foreign keys: %s", got)
	}
}
