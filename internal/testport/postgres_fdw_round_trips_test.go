package testport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const roundTripTables = `
create table customer as select g::numeric as c_custkey, ('Customer#' || g)::varchar(25) as c_name, ''::varchar(40) as c_address, 1::numeric as c_nationkey,
  '1'::char(15) as c_phone, 0::numeric as c_acctbal, 'A'::char(10) as c_mktsegment, ''::varchar(118) as c_comment from generate_series(1, 300) g;
create table orders as select g::numeric as o_orderkey, (1 + g % 300)::numeric as o_custkey, 'O'::char(1) as o_orderstatus, (g * 7919 % 100003)::numeric as o_totalprice,
  timestamp '1992-01-01' + g % 2400 * interval '1 day' as o_orderdate, (array['1-URGENT','2-HIGH','3-MEDIUM','4-NOT SPECIFIED','5-LOW'])[1 + g % 5]::char(15) as o_orderpriority,
  'c'::char(15) as o_clerk, 0::numeric as o_shippriority, repeat('o', 40)::varchar(79) as o_comment from generate_series(1, 3000) g;
create table lineitem as select g::numeric as l_orderkey, 1::numeric as l_partkey, 1::numeric as l_suppkey, n::numeric as l_linenumber, (1 + g * n % 50 + case when g % 1000 = 7 then 60 else 0 end)::numeric as l_quantity,
  100::numeric as l_extendedprice, 0::numeric as l_discount, 0::numeric as l_tax, 'N'::char(1) as l_returnflag, 'O'::char(1) as l_linestatus,
  timestamp '1992-01-10' + (g + n) % 2400 * interval '1 day' as l_shipdate, timestamp '1992-01-12' + (g + 3 * n) % 2400 * interval '1 day' as l_commitdate,
  timestamp '1992-01-20' + (g + 2 * n) % 2400 * interval '1 day' as l_receiptdate, 'NONE'::char(25) as l_shipinstruct,
  (array['MAIL','SHIP','AIR','RAIL','TRUCK','FOB','REG AIR'])[1 + (g + n) % 7]::char(10) as l_shipmode, repeat('l', 27)::varchar(44) as l_comment
  from generate_series(1, 3000) g, generate_series(1, 7) n;
analyze;`

// TestPort_PostgresFdwRoundTrips asks the queries of bench/sharding over three shards of
// PostgreSQL, with goopg and with PostgreSQL as the coordinator. goopg must not send a shard
// more messages than PostgreSQL does: with a network between them each is a round trip, also
// the EXPLAIN of a remote estimate, which no plan shows.
func TestPort_PostgresFdwRoundTrips(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	pg, goopg := startUpstreamPG(t, bin, "shards"), startUpstreamGoopg(t, repo)
	psql := func(port, db string, args ...string) string {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, "psql"), append([]string{"-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", db}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}
	for _, db := range []string{"source", "coordinator", "shard0", "shard1", "shard2"} {
		psql(pg, "postgres", "-c", "create database "+db)
	}
	psql(pg, "source", "-c", roundTripTables)
	var shards []string
	var proxies []*pgProxy
	for i := range 3 {
		p := startPGProxy(t, "127.0.0.1:"+pg)
		proxies = append(proxies, p)
		shards = append(shards, fmt.Sprintf("127.0.0.1:%s/shard%d", p.port, i))
	}
	setup := func(verb, coordinator string) {
		t.Helper()
		cmd := exec.Command("bash", filepath.Join(repo, "bench/sharding/tpch_shards.sh"), verb)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "PGUSER=postgres", "COORD="+coordinator,
			"SOURCE=127.0.0.1:"+pg+"/source", "SHARDS="+strings.Join(shards, " "))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", verb, err, out)
		}
	}
	setup("setup", "127.0.0.1:"+goopg+"/postgres")
	setup("attach", "127.0.0.1:"+pg+"/coordinator")

	text, err := os.ReadFile(filepath.Join(repo, "bench/sharding/queries.sql"))
	if err != nil {
		t.Fatal(err)
	}
	// The numbers of relations and cursors differ.
	number := regexp.MustCompile(`\b[rc]\d+\b`)
	ask := func(port, db, query string) (rows string, sent []string) {
		for _, p := range proxies {
			p.take()
		}
		rows = psql(port, db, "-c", "set search_path = tpch_shards", "-c", "set enable_partitionwise_join = on",
			"-c", "set enable_partitionwise_aggregate = on", "-c", "set max_parallel_workers_per_gather = 0", "-c", query)
		for i, p := range proxies {
			for _, m := range p.take() {
				sent = append(sent, fmt.Sprintf("s%d < %s", i, number.ReplaceAllString(m, "N")))
			}
		}
		slices.Sort(sent)
		return rows, sent
	}
	for name, query := range map[string]string{
		// An EXISTS that stays a subquery is not planned without remote estimates.
		"kept EXISTS": "select o_orderkey from orders_0 where o_orderkey < 9 and exists (select 1 from lineitem_0 where l_orderkey = o_orderkey and random() < 2) order by 1",
		// Read once, not for each order.
		"OR EXISTS":                 "select count(*) from orders_0 where o_custkey = 7 or exists (select 1 from lineitem_1 where l_orderkey = o_orderkey + 1 and l_quantity > 40)",
		"OR NOT EXISTS":             "select count(*) from orders where o_custkey = 7 or not exists (select 1 from lineitem where l_orderkey = o_orderkey and l_linenumber = o_custkey and l_shipmode = 'MAIL')",
		"EXISTS in the target list": "select sum(case when exists (select 1 from orders where o_custkey = c_custkey and o_totalprice > 90000) then 1 else 2 end) from customer",
	} {
		t.Run(name, func(t *testing.T) {
			wantRows, want := ask(pg, "coordinator", query)
			rows, sent := ask(goopg, "postgres", query)
			if rows != wantRows {
				t.Errorf("goopg %s, PostgreSQL %s", rows, wantRows)
			}
			t.Logf("%d messages, PostgreSQL %d", len(sent), len(want))
			// The partitions of a table share the hash table here.
			if len(sent) > len(want) || name != "OR NOT EXISTS" && !slices.Equal(sent, want) {
				t.Errorf("messages differ from PostgreSQL's:\n%s", scriptDiff(t, strings.Join(want, "\n")+"\n", strings.Join(sent, "\n")+"\n"))
			}
		})
	}
	name := ""
	for _, line := range strings.Split(string(text), "\n") {
		if n, ok := strings.CutPrefix(line, `\echo === `); ok {
			name = n
			continue
		}
		query, ok := strings.CutPrefix(line, ":run ")
		if !ok {
			continue
		}
		t.Run(name, func(t *testing.T) {
			wantRows, want := ask(pg, "coordinator", query)
			rows, sent := ask(goopg, "postgres", query)
			if rows != wantRows || rows == "" {
				t.Errorf("goopg:\n%sPostgreSQL:\n%s", rows, wantRows)
			}
			t.Logf("%d messages, PostgreSQL %d", len(sent), len(want))
			if len(sent) > len(want) {
				t.Errorf("more messages than PostgreSQL:\n%s", scriptDiff(t, strings.Join(want, "\n")+"\n", strings.Join(sent, "\n")+"\n"))
			}
		})
	}
}
