package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// fdwTpchSource makes the tables of TPC-H for scale factor 0.012, with values from
// the lists of its specification that the queries ask for.
const fdwTpchSource = `
CREATE FUNCTION pick(n int, a text[]) RETURNS text IMMUTABLE LANGUAGE sql AS 'SELECT a[1 + abs(hashint4(n)) % cardinality(a)]';
CREATE TABLE region AS SELECT n::numeric AS r_regionkey, a::char(25) AS r_name, 'region'::varchar(152) AS r_comment
	FROM unnest('{AFRICA,AMERICA,ASIA,EUROPE,MIDDLE EAST}'::text[]) WITH ORDINALITY x(a, n1), LATERAL (SELECT n1 - 1) y(n);
CREATE TABLE nation AS SELECT (n - 1)::numeric AS n_nationkey, a::char(25) AS n_name,
	('{0,1,1,1,4,0,3,3,2,2,4,4,2,4,0,0,0,1,2,3,4,2,3,3,1}'::int[])[n]::numeric AS n_regionkey, 'nation'::varchar(152) AS n_comment
	FROM unnest('{ALGERIA,ARGENTINA,BRAZIL,CANADA,EGYPT,ETHIOPIA,FRANCE,GERMANY,INDIA,INDONESIA,IRAN,IRAQ,JAPAN,JORDAN,KENYA,MOROCCO,MOZAMBIQUE,PERU,CHINA,ROMANIA,SAUDI ARABIA,VIETNAM,RUSSIA,UNITED KINGDOM,UNITED STATES}'::text[]) WITH ORDINALITY x(a, n);
CREATE TABLE supplier AS SELECT g::numeric AS s_suppkey, ('Supplier#' || lpad(g::text, 9, '0'))::char(25) AS s_name, ('address ' || g)::varchar(40) AS s_address,
	(g * 7 % 25)::numeric AS s_nationkey, (g * 7 % 25 + 10 || '-555-' || g)::char(15) AS s_phone, (hashint4(g) % 100000 / 10.0)::numeric AS s_acctbal,
	(CASE WHEN g % 9 = 0 THEN 'the Customer has Complaints' ELSE 'supplier' END)::varchar(102) AS s_comment FROM generate_series(1, 120) g;
CREATE TABLE customer AS SELECT g::numeric AS c_custkey, ('Customer#' || lpad(g::text, 9, '0'))::varchar(25) AS c_name, ('address ' || g)::varchar(40) AS c_address,
	(g * 11 % 25)::numeric AS c_nationkey, (g * 11 % 25 + 10 || '-555-' || g)::char(15) AS c_phone, (hashint4(g) % 100000 / 10.0)::numeric AS c_acctbal,
	pick(g, '{AUTOMOBILE,BUILDING,FURNITURE,MACHINERY,HOUSEHOLD}')::char(10) AS c_mktsegment, ('customer ' || g)::varchar(118) AS c_comment FROM generate_series(1, 1800) g;
CREATE TABLE part AS SELECT g::numeric AS p_partkey, (pick(g, '{forest,green,red,blue}') || ' ' || pick(g + 1, '{green,ivory,khaki}'))::varchar(55) AS p_name,
	('Manufacturer#' || g % 5 + 1)::char(25) AS p_mfgr, ('Brand#' || g % 5 + 1 || abs(hashint4(g)) % 5 + 1)::char(10) AS p_brand,
	(pick(g + 2, '{STANDARD,MEDIUM,ECONOMY,PROMO}') || ' ' || pick(g + 3, '{ANODIZED,POLISHED}') || ' ' || pick(g + 4, '{STEEL,BRASS}'))::varchar(25) AS p_type,
	(1 + abs(hashint4(g + 5)) % 50)::numeric AS p_size, (pick(g + 6, '{SM,MED,LG}') || ' ' || pick(g + 7, '{CASE,BOX,BAG,PACK,PKG}'))::char(10) AS p_container,
	(900 + g % 1000)::numeric AS p_retailprice, 'part'::varchar(23) AS p_comment FROM generate_series(1, 2400) g;
CREATE TABLE partsupp AS SELECT g::numeric AS ps_partkey, ((g + i * (30 + (g - 1) / 120)) % 120 + 1)::numeric AS ps_suppkey, (1 + abs(hashint4(g * 4 + i)) % 9999)::numeric AS ps_availqty,
	(1 + abs(hashint4(g * 4 + i + 1)) % 100000 / 100.0)::numeric AS ps_supplycost, 'partsupp'::varchar(199) AS ps_comment FROM generate_series(1, 2400) g, generate_series(0, 3) i;
CREATE TABLE lineitem AS SELECT o::numeric AS l_orderkey, p::numeric AS l_partkey, ((p + h % 4 * (30 + (p - 1) / 120)) % 120 + 1)::numeric AS l_suppkey, l::numeric AS l_linenumber,
	(CASE WHEN o % 500 = 0 THEN 44 + l ELSE 1 + h % 50 END)::numeric AS l_quantity, (1000 + h % 90000)::numeric AS l_extendedprice, (h % 11 / 100.0)::numeric AS l_discount, (h % 9 / 100.0)::numeric AS l_tax,
	(CASE WHEN s < date '1995-06-17' THEN pick(h, '{R,A}') ELSE 'N' END)::char(1) AS l_returnflag, (CASE WHEN s < date '1995-06-17' THEN 'F' ELSE 'O' END)::char(1) AS l_linestatus,
	s AS l_shipdate, s + (h % 60 - 30) * interval '1 day' AS l_commitdate, s + (1 + h % 30) * interval '1 day' AS l_receiptdate,
	pick(h, '{DELIVER IN PERSON,COLLECT COD,NONE,TAKE BACK RETURN}')::char(25) AS l_shipinstruct, pick(h + 1, '{REG AIR,AIR,RAIL,SHIP,TRUCK,MAIL,FOB}')::char(10) AS l_shipmode, 'line'::varchar(44) AS l_comment
	FROM (SELECT o, l, h, 1 + h / 7 % 2400 AS p, timestamp '1992-01-01' + (o / 4 * 13 % 2400 + 1 + h % 120) * interval '1 day' AS s
		FROM (SELECT o, l, abs(hashint8(o * 8 + l)) AS h FROM (SELECT g * 4 FROM generate_series(1, 18000) g) x(o), LATERAL generate_series(1, CASE WHEN o % 500 = 0 THEN 7 ELSE 1 + o / 4 % 7 END) l) y) z;
CREATE TABLE orders AS SELECT g::numeric * 4 AS o_orderkey, (1 + g % 600 * 3)::numeric AS o_custkey, q.s::char(1) AS o_orderstatus, q.p AS o_totalprice,
	timestamp '1992-01-01' + (g * 13 % 2400) * interval '1 day' AS o_orderdate, pick(g, '{1-URGENT,2-HIGH,3-MEDIUM,4-NOT SPECIFIED,5-LOW}')::char(15) AS o_orderpriority,
	'clerk'::char(15) AS o_clerk, 0::numeric AS o_shippriority, (CASE WHEN g % 50 = 0 THEN 'some special packages requests' ELSE 'order' END)::varchar(79) AS o_comment
	FROM generate_series(1, 18000) g, (SELECT l_orderkey, min(l_linestatus) AS s, sum(l_extendedprice) AS p FROM lineitem GROUP BY 1) q WHERE l_orderkey = g * 4;
`

// TestPort_PostgresFdwTpch runs bench/sharding/tpch_all.sh: all tables of TPC-H over
// three goopg servers, and its 22 queries give the rows that one PostgreSQL gives.
func TestPort_PostgresFdwTpch(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := postgresFdwBin(t, repo)
	t.Setenv("GOTMPDIR", t.TempDir())
	one := tapnode.NewPGIn(t, repo, bin, "one", "--locale=C", "--no-sync")
	coord, shards := tapnode.NewGoopg(t, repo, "coordinator", "--no-sync"), tapnode.NewGoopg(t, repo, "shards", "--no-sync")
	for _, n := range []*tapnode.Node{one, coord, shards} {
		n.AppendConf("shared_buffers = 64MB")
		n.AppendConf("fsync = off")
		n.Start()
	}
	one.SafePSQL("postgres", "CREATE DATABASE source")
	one.SafePSQL("source", fdwTpchSource)
	var addresses []string
	for _, db := range []string{"s0", "s1", "s2"} {
		shards.SafePSQL("postgres", "CREATE DATABASE "+db)
		addresses = append(addresses, "127.0.0.1:"+shards.Port()+"/"+db)
	}
	run := func(command string, settings ...string) string {
		cmd := exec.Command(filepath.Join(repo, "bench/sharding/tpch_all.sh"), command)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "COORD=127.0.0.1:"+coord.Port()+"/postgres",
			"ONE=127.0.0.1:"+one.Port()+"/postgres", "SOURCE=127.0.0.1:"+one.Port()+"/source", "SOURCE_SF=0.012", "SF=0.01", "SHARDS="+strings.Join(addresses, " "))
		cmd.Env = append(cmd.Env, settings...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%s %v: %v\n%s", command, settings, err, out)
		}
		return string(out)
	}
	run("one")
	for _, layout := range [][]string{{"BY=hash", "SMALL=foreign", "REMOTE_ESTIMATE=true"}, {"BY=range", "SMALL=local", "REMOTE_ESTIMATE=false"}} {
		run("setup", layout...)
		if t.Failed() {
			return
		}
		for _, partitionwise := range []string{"on", "off"} {
			out := run("check", append(layout, "PARTITIONWISE="+partitionwise)...)
			if strings.Count(out, " equal, ") != 22 {
				t.Errorf("not 22 equal answers:\n%s", out)
			}
			if strings.Contains(out, " 0 rows") {
				t.Logf("queries without rows:\n%s", out)
			}
		}
		run("drop", layout...)
	}
}
