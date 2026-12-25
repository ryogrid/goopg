package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// fdwDemo is what bench/sharding makes: orders and lineitem, hash partitioned
// by the order key over three servers, and a coordinator. In each order
// o_totalprice is the sum of l_quantity.
type fdwDemo struct {
	t       *testing.T
	bin     string
	coord   *tapnode.Node
	shards  [3]*tapnode.Node
	proxies [3]*pgProxy // before the shards, if wanted
	orders  int
	pprof   map[string]string // of the goopg servers
	query   map[string]string // the queries of bench/sharding/queries.sql
	// q18 and q12 are the results of only the orders that write leaves alone.
	q18 map[string]bool
	q12 [][]string
}

// fdwDemoStatic is true for the orders that write leaves alone.
const fdwDemoStatic = "(o_orderkey <= %d AND o_orderkey %% 7 <> 0)"


const fdwDemoSource = `
CREATE TABLE customer AS SELECT g::numeric AS c_custkey, ('Customer#' || lpad(g::text, 9, '0'))::varchar(25) AS c_name, 'address'::varchar(40) AS c_address,
	(g %% 25)::numeric AS c_nationkey, 'phone'::char(15) AS c_phone, g::numeric AS c_acctbal, 'BUILDING'::char(10) AS c_mktsegment, 'comment'::varchar(118) AS c_comment
	FROM generate_series(1, 300) g;
CREATE TABLE lineitem AS SELECT g::numeric AS l_orderkey, (g %% 2000 + 1)::numeric AS l_partkey, (g %% 100 + 1)::numeric AS l_suppkey, l::numeric AS l_linenumber,
	(CASE WHEN g %% %[2]d = 0 THEN 44 + l ELSE 1 + (g * l * 31) %% 42 END)::numeric AS l_quantity, (g + l)::numeric AS l_extendedprice, 0.05::numeric AS l_discount, 0.02::numeric AS l_tax,
	'N'::char(1) AS l_returnflag, 'O'::char(1) AS l_linestatus, d + 1 * interval '1 day' AS l_shipdate, d + (g %% 3) * interval '1 day' AS l_commitdate,
	d + 9 * interval '1 day' AS l_receiptdate, 'NONE'::char(25) AS l_shipinstruct,
	(ARRAY['MAIL','SHIP','AIR','RAIL','TRUCK','FOB','REG AIR'])[1 + (g + l) %% 7]::char(10) AS l_shipmode, 'line'::varchar(44) AS l_comment
	FROM (SELECT g, timestamp '1992-01-01' + (g * 13 %% 2400) * interval '1 day' AS d FROM generate_series(1, %[1]d) g) o,
	     LATERAL generate_series(1, CASE WHEN g %% %[2]d = 0 THEN 7 ELSE 1 + g %% 7 END) l;
CREATE TABLE orders AS SELECT g::numeric AS o_orderkey, (1 + g * 7 %% 300)::numeric AS o_custkey, 'O'::char(1) AS o_orderstatus, q AS o_totalprice,
	timestamp '1992-01-01' + (g * 13 %% 2400) * interval '1 day' AS o_orderdate, (ARRAY['1-URGENT','2-HIGH','3-MEDIUM','4-NOT SPECIFIED','5-LOW'])[1 + g %% 5]::char(15) AS o_orderpriority,
	'clerk'::char(15) AS o_clerk, 0::numeric AS o_shippriority, 'order'::varchar(79) AS o_comment
	FROM generate_series(1, %[1]d) g, (SELECT l_orderkey, sum(l_quantity) AS q FROM lineitem GROUP BY l_orderkey) s WHERE l_orderkey = g;
`

func newFdwDemo(t *testing.T, coord, shards tapnode.Flavor, orders int, proxied bool) *fdwDemo {
	t.Helper()
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	d := &fdwDemo{t: t, bin: postgresFdwBin(t, repo), orders: orders, pprof: map[string]string{}, query: map[string]string{}}
	t.Setenv("GOTMPDIR", t.TempDir()) // a killed "go run" leaves its directory
	start := func(name string, flavor tapnode.Flavor) *tapnode.Node {
		var n *tapnode.Node
		if flavor == tapnode.PG {
			n = tapnode.NewPGIn(t, repo, d.bin, name, "--locale=C", "--no-sync")
		} else {
			n = tapnode.NewGoopg(t, repo, name, "--no-sync")
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ln.Close()
			d.pprof[name] = ln.Addr().String()
			t.Setenv("GOOPG_PPROF_ADDR", d.pprof[name])
		}
		n.AppendConf("shared_buffers = 64MB")
		n.AppendConf("fsync = off") // a killed server loses nothing by it
		n.Start()
		return n
	}
	d.coord = start("coordinator", coord)
	addresses := make([]string, len(d.shards))
	for i := range d.shards {
		d.shards[i] = start(fmt.Sprintf("shard%d", i), shards)
		port := d.shards[i].Port()
		if proxied {
			d.proxies[i] = startPGProxy(t, "127.0.0.1:"+port)
			port = d.proxies[i].port
		}
		addresses[i] = "127.0.0.1:" + port + "/postgres"
	}
	d.coord.SafePSQL("postgres", "CREATE DATABASE source")
	d.coord.SafePSQL("source", fmt.Sprintf(fdwDemoSource, orders, orders/60))
	cmd := exec.Command(filepath.Join(repo, "bench/sharding/tpch_shards.sh"), "setup")
	cmd.Env = append(os.Environ(), "PATH="+d.bin+":"+os.Getenv("PATH"), "COORD=127.0.0.1:"+d.coord.Port()+"/postgres", "SOURCE=127.0.0.1:"+d.coord.Port()+"/source",
		"SHARDS="+strings.Join(addresses, " "), "MAXKEY="+strconv.Itoa(orders))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	text, err := os.ReadFile(filepath.Join(repo, "bench/sharding/queries.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split(string(text), `\echo === `)[1:] {
		name, rest, _ := strings.Cut(part, "\n")
		q, _, _ := strings.Cut(strings.TrimPrefix(rest, ":run "), "\n")
		d.query[name] = strings.TrimSuffix(q, ";")
	}
	return d
}

const fdwDemoSettings = "-c search_path=tpch_shards,public -c enable_partitionwise_join=on -c enable_partitionwise_aggregate=on -c max_parallel_workers_per_gather=0"

func fdwDemoOpen(t *testing.T, n *tapnode.Node) *sql.DB {
	db, err := sql.Open("postgres", fmt.Sprintf("host=127.0.0.1 port=%s user=postgres dbname=postgres sslmode=disable options='%s'", n.Port(), fdwDemoSettings))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

type fdwDemoQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func fdwDemoRows(ctx context.Context, q fdwDemoQuerier, text string) ([][]string, error) {
	rows, err := q.QueryContext(ctx, text)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var all [][]string
	for rows.Next() {
		vals, ptrs := make([]sql.NullString, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make([]string, len(cols))
		for i, v := range vals {
			if row[i] = v.String; !v.Valid {
				row[i] = "NULL"
			}
		}
		all = append(all, row)
	}
	return all, rows.Err()
}

// fdwDemoTorn finds orders whose lines were not changed together with them. An
// order and its lines are on one shard, and all scans of one query there use
// one snapshot, so no query may find any.
const fdwDemoTorn = `SELECT o_orderkey, o_totalprice, l_orderkey, q FROM orders FULL JOIN
	(SELECT l_orderkey, sum(l_quantity) AS q FROM lineitem GROUP BY l_orderkey) l ON o_orderkey = l_orderkey WHERE o_totalprice IS DISTINCT FROM q`

// know asks for the results that no write changes.
func (d *fdwDemo) know(db *sql.DB) {
	d.t.Helper()
	ctx := context.Background()
	static := fmt.Sprintf(fdwDemoStatic, d.orders)
	rows, err := fdwDemoRows(ctx, db, "SELECT o_orderkey FROM orders WHERE o_totalprice > 300 AND "+static)
	if err != nil {
		d.t.Fatal(err)
	}
	d.q18 = map[string]bool{}
	for _, r := range rows {
		d.q18[r[0]] = true
	}
	if d.q12, err = fdwDemoRows(ctx, db, strings.Replace(d.query["Q12"], " where ", " where "+static+" and ", 1)); err != nil {
		d.t.Fatal(err)
	}
	if len(d.q18) < 40 || len(d.q12) != 2 {
		d.t.Fatalf("too few orders: %v, %v", d.q18, d.q12)
	}
	// A limit could take away what is looked for.
	for name, q := range d.query {
		d.query[name] = strings.Replace(q, "limit 100", "limit 1000000", 1)
	}
}

func (d *fdwDemo) checkQ12(rows [][]string) error {
	if len(rows) != 2 {
		return fmt.Errorf("Q12: %v", rows)
	}
	for i, r := range rows {
		for j := range r {
			n, _ := strconv.Atoi(r[j])
			if least, err := strconv.Atoi(d.q12[i][j]); err == nil && n < least || err != nil && r[j] != d.q12[i][j] {
				return fmt.Errorf("Q12: %v, but the orders that do not change have %v", rows, d.q12)
			}
		}
	}
	return nil
}

func (d *fdwDemo) checkQ18(rows [][]string) error {
	seen := map[string]bool{}
	for _, r := range rows {
		n := len(r)
		key, total, sum := r[n-4], r[n-2], r[n-1]
		if v, err := strconv.Atoi(sum); err != nil || total != sum || v <= 300 {
			return fmt.Errorf("Q18: o_totalprice %s, sum of the lines %s in %v", total, sum, r)
		}
		if seen[key] {
			return fmt.Errorf("Q18: order %s twice", key)
		}
		seen[key] = true
	}
	for key := range d.q18 {
		if !seen[key] {
			return fmt.Errorf("Q18: no order %s in %d rows", key, len(rows))
		}
	}
	return nil
}

// read runs queries in one of the ways that a session can.
func (d *fdwDemo) read(ctx context.Context, conn *sql.Conn, r *rand.Rand) error {
	if r.Intn(2) == 0 {
		name := []string{"Q18", "Q18 without customer", "Q18 by order_qty", "Q12", "Q12 with the join in a CTE", "torn"}[r.Intn(6)]
		text := d.query[name]
		if name == "torn" {
			text = fdwDemoTorn
		}
		rows, err := fdwDemoRows(ctx, conn, text)
		switch {
		case err != nil:
			return err
		case name == "torn" && len(rows) > 0:
			return fmt.Errorf("orders that differ from their lines: %v", rows)
		case strings.HasPrefix(name, "Q18"):
			return d.checkQ18(rows)
		case strings.HasPrefix(name, "Q12"):
			return d.checkQ12(rows)
		}
		return nil
	}
	// postgres_fdw keeps one snapshot of each shard for a transaction, with READ
	// COMMITTED too.
	level := []sql.IsolationLevel{sql.LevelReadCommitted, sql.LevelRepeatableRead}[r.Intn(2)]
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: level})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	first := map[string]string{}
	names := []string{"Q18", "Q18 by order_qty", "Q12", "Q12 with the join in a CTE", "Q12", "Q18"}
	r.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	for _, name := range names {
		rows, err := fdwDemoRows(ctx, tx, d.query[name])
		if err != nil {
			return err
		}
		if strings.HasPrefix(name, "Q18") {
			if err := d.checkQ18(rows); err != nil {
				return err
			}
			// Rows with the same price and date have no order.
			slices.SortFunc(rows, func(a, b []string) int { return slices.Compare(a, b) })
		} else if err := d.checkQ12(rows); err != nil {
			return err
		}
		got := fmt.Sprint(rows)
		if was, ok := first[name[:3]]; ok && was != got {
			return fmt.Errorf("%v: %s in one transaction\n%s\nand then\n%s", level, name, was, got)
		}
		first[name[:3]] = got
	}
	return tx.Commit()
}

// write changes one order with its lines; it returns how many orders there are
// more. A transaction uses more than one shard only for a new key, so that the
// writers cannot wait for each other in a circle, which no server would see.
func (d *fdwDemo) write(ctx context.Context, conn *sql.Conn, r *rand.Rand, next *atomic.Int64) (int, error) {
	level := []sql.IsolationLevel{sql.LevelReadCommitted, sql.LevelRepeatableRead}[r.Intn(2)]
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: level})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	exec := func(text string, args ...any) (int64, error) {
		res, err := tx.ExecContext(ctx, text, args...)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	key, more := 7*(1+r.Int63n((next.Load()-1)/7)), 0 // fdwDemoStatic
	if r.Intn(4) == 0 {
		key = int64((1 + r.Intn(8)) * 7 * (d.orders / 60)) // one that Q18 finds
	}
	switch r.Intn(6) {
	case 0, 1:
		key, more = next.Add(1)-1, 1
		if _, err := exec(`INSERT INTO orders SELECT $1::numeric, 1 + $1::numeric % 300, 'O', 0, '1994-03-01', '1-URGENT', 'clerk', 0, 'new'`, key); err != nil {
			return 0, err
		}
		big := r.Intn(10) == 0
		if n, err := exec(`INSERT INTO lineitem SELECT $1, 1, 1, l, CASE WHEN $2 THEN 45 ELSE 5 END, 1, 0, 0, 'N', 'O', '1994-03-02', '1994-03-04', '1994-03-08', 'NONE', 'MAIL', 'new'
			FROM generate_series(1, 7) l`, key, big); err != nil || n != 7 {
			return 0, errors.Join(err, fmt.Errorf("%d lines inserted", n))
		}
		if n, err := exec(`UPDATE orders SET o_totalprice = (SELECT sum(l_quantity) FROM lineitem WHERE l_orderkey = $1) WHERE o_orderkey = $1`, key); err != nil || n != 1 {
			return 0, errors.Join(err, fmt.Errorf("%d orders updated", n))
		}
	case 2, 3:
		n, err := exec(`UPDATE lineitem SET l_quantity = l_quantity + l_linenumber WHERE l_orderkey = $1`, key)
		if err != nil {
			return 0, err
		}
		if m, err := exec(`UPDATE orders SET o_totalprice = o_totalprice + $2 WHERE o_orderkey = $1`, key, n*(n+1)/2); err != nil || (m == 0) != (n == 0) {
			return 0, errors.Join(err, fmt.Errorf("%d lines but %d orders updated", n, m))
		}
	case 4:
		n, err := exec(`DELETE FROM lineitem WHERE l_orderkey = $1`, key)
		if err != nil {
			return 0, err
		}
		m, err := exec(`DELETE FROM orders WHERE o_orderkey = $1`, key)
		if err != nil || (m == 0) != (n == 0) {
			return 0, errors.Join(err, fmt.Errorf("%d lines but %d orders deleted", n, m))
		}
		more = -int(m)
	case 5: // to another partition
		to := next.Add(1) - 1
		n, err := exec(`WITH d AS (DELETE FROM lineitem WHERE l_orderkey = $1 RETURNING *) INSERT INTO lineitem
			SELECT $2, l_partkey, l_suppkey, l_linenumber, l_quantity, l_extendedprice, l_discount, l_tax, l_returnflag, l_linestatus,
			l_shipdate, l_commitdate, l_receiptdate, l_shipinstruct, l_shipmode, l_comment FROM d`, key, to)
		if err != nil {
			return 0, err
		}
		m, err := exec(`WITH d AS (DELETE FROM orders WHERE o_orderkey = $1 RETURNING *) INSERT INTO orders
			SELECT $2, o_custkey, o_orderstatus, o_totalprice, o_orderdate, o_orderpriority, o_clerk, o_shippriority, o_comment FROM d`, key, to)
		if err != nil || (m == 0) != (n == 0) {
			return 0, errors.Join(err, fmt.Errorf("%d lines but %d orders moved", n, m))
		}
	}
	if r.Intn(8) == 0 {
		return 0, tx.Rollback()
	}
	return more, tx.Commit()
}

func (d *fdwDemo) goroutines(name string) int {
	body := d.get(name, "goroutine?debug=1")
	n, _ := strconv.Atoi(regexp.MustCompile(`total (\d+)`).FindStringSubmatch(body)[1])
	return n
}

func (d *fdwDemo) heap(name string) int {
	body := d.get(name, "heap?gc=1&debug=1")
	n, _ := strconv.Atoi(regexp.MustCompile(`# HeapAlloc = (\d+)`).FindStringSubmatch(body)[1])
	return n >> 20
}

func (d *fdwDemo) get(name, what string) string {
	resp, err := http.Get("http://" + d.pprof[name] + "/debug/pprof/" + what)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		d.t.Fatal(err)
	}
	return string(body)
}

// noConnections waits until no session of the coordinator is left on the shards.
func (d *fdwDemo) noConnections() {
	d.t.Helper()
	for _, n := range d.shards {
		if !n.PollQueryUntil("postgres", "SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()", "0") {
			d.t.Errorf("%s: %s", n.Name(), n.SafePSQL("postgres", "SELECT pid, state, query FROM pg_stat_activity WHERE backend_type = 'client backend'"))
		}
	}
}

// envInt is a setting for longer runs by hand.
func fdwDemoEnv(name string, short int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return short
}

var fdwDemoMixes = []struct{ coord, shards tapnode.Flavor }{
	{tapnode.Goopg, tapnode.Goopg}, {tapnode.Goopg, tapnode.PG}, {tapnode.PG, tapnode.PG},
}

// TestPort_PostgresFdwDemoConcurrent reads with Q18 and Q12 over the shards
// while other sessions change the orders. What a query may see is what
// PostgreSQL promises: on each shard one snapshot, and nothing about two shards
// together.
//
// GOOPG_FDW_DEMO_SECONDS and GOOPG_FDW_DEMO_ORDERS make it longer and larger,
// GOOPG_FDW_DEMO_PROFILES is a directory for heap profiles.
func TestPort_PostgresFdwDemoConcurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	seconds, orders := fdwDemoEnv("GOOPG_FDW_DEMO_SECONDS", 8), fdwDemoEnv("GOOPG_FDW_DEMO_ORDERS", 1800)
	for _, mix := range fdwDemoMixes {
		t.Run(fmt.Sprintf("%s_over_%s", mix.coord, mix.shards), func(t *testing.T) {
			d := newFdwDemo(t, mix.coord, mix.shards, orders, false)
			db := fdwDemoOpen(t, d.coord)
			d.know(db)
			before, heap := map[string]int{}, map[string]int{}
			sessions := func(readers, writers int, howLong time.Duration) {
				ctx, cancel := context.WithTimeout(context.Background(), howLong+2*time.Minute)
				defer cancel()
				end := time.Now().Add(howLong)
				var next, reads, writes, refused, more atomic.Int64
				next.Store(int64(fdwDemoCount(t, d, "SELECT max(o_orderkey) FROM orders")) + 1)
				had := fdwDemoCount(t, d, "SELECT count(*) FROM orders")
				var wg sync.WaitGroup
				for i := 0; i < readers+writers; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						r := rand.New(rand.NewSource(int64(i)))
						conn, err := db.Conn(ctx)
						if err != nil {
							t.Error(err)
							return
						}
						defer conn.Close()
						defer conn.Raw(func(any) error { return errors.New("no more use") })
						for time.Now().Before(end) && !t.Failed() {
							if i < readers {
								if err := d.read(ctx, conn, r); err != nil {
									t.Errorf("reader %d: %v", i, err)
								}
								reads.Add(1)
								continue
							}
							n, err := d.write(ctx, conn, r, &next)
							var pe *pq.Error
							if errors.As(err, &pe) && pe.Code == "40001" {
								refused.Add(1)
							} else if err != nil {
								t.Errorf("writer %d: %v", i, err)
							} else {
								writes.Add(1)
								more.Add(int64(n))
							}
						}
					}()
				}
				wg.Wait()
				t.Logf("%d times read, %d written, %d refused with 40001", reads.Load(), writes.Load(), refused.Load())
				if t.Failed() {
					return
				}
				if n := fdwDemoCount(t, d, "SELECT count(*) FROM orders"); n != had+int(more.Load()) {
					t.Errorf("%d orders, want %d and %d more", n, had, more.Load())
				}
				if rows, err := fdwDemoRows(ctx, db, fdwDemoTorn); err != nil || len(rows) != 0 {
					t.Errorf("orders that differ from their lines: %v, %v", rows, err)
				}
			}
			usage := func(when string) {
				for name := range d.pprof {
					t.Logf("%s: %s %d goroutines, %d MB of heap", when, name, d.goroutines(name), d.heap(name))
					if dir := os.Getenv("GOOPG_FDW_DEMO_PROFILES"); dir != "" {
						if err := os.WriteFile(filepath.Join(dir, when+"."+name), []byte(d.get(name, "heap")), 0o600); err != nil {
							t.Error(err)
						}
					}
				}
			}
			sessions(2, 2, time.Second)
			db.SetMaxIdleConns(0)
			d.noConnections()
			for name := range d.pprof {
				before[name], heap[name] = d.goroutines(name), d.heap(name)
			}
			usage("before")
			sessions(8, 6, time.Duration(seconds)*time.Second)
			d.noConnections()
			usage("after")
			for name, n := range before {
				if mb := d.heap(name); mb > heap[name]+40 {
					t.Errorf("%s has %d MB of heap, %d before", name, mb, heap[name])
				}
				for end := time.Now().Add(20 * time.Second); d.goroutines(name) > n+4; time.Sleep(200 * time.Millisecond) {
					if time.Now().After(end) {
						t.Errorf("%s has %d goroutines, %d before\n%s", name, d.goroutines(name), n, d.get(name, "goroutine?debug=1"))
						break
					}
				}
			}
		})
	}
}

func fdwDemoCount(t *testing.T, d *fdwDemo, text string) int {
	t.Helper()
	n, err := strconv.Atoi(d.coord.SafePSQL("postgres", "SET search_path = tpch_shards; "+text))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// fdwDemoSlow makes a shard slow at some lines that Q12 needs, and fdwDemoFast
// ends that.
const fdwDemoSlow = `SET search_path = tpch_shards; ALTER TABLE lineitem_%[1]d RENAME TO lines;
	CREATE VIEW lineitem_%[1]d AS SELECT * FROM lines WHERE l_shipmode <> 'MAIL' OR l_receiptdate < '1994-01-01' OR l_receiptdate >= '1994-07-01' OR pg_sleep(0.5) IS NOT NULL;
	CREATE OR REPLACE VIEW order_qty_%[1]d AS SELECT l_orderkey, sum(l_quantity) AS qty FROM lineitem_%[1]d GROUP BY l_orderkey`

const fdwDemoFast = `SET search_path = tpch_shards; CREATE OR REPLACE VIEW order_qty_%[1]d AS SELECT l_orderkey, sum(l_quantity) AS qty FROM lines GROUP BY l_orderkey;
	DROP VIEW lineitem_%[1]d; ALTER TABLE lines RENAME TO lineitem_%[1]d`

// fdwDemoRunning counts the statements that the coordinator has running on a shard.
const fdwDemoRunning = "SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND backend_type = 'client backend' AND pid <> pg_backend_pid()"

// fdwDemoFailures are scripts of one session. A line that begins with a
// backslash is done by the test: \\during does something while the next
// statement runs on shard 1. GOOPG_FDW_DEMO_ALL runs each script with each query.
var fdwDemoFailures = func() (scripts [][]string) {
	for _, q := range []string{"Q18", "Q18 by order_qty", "Q12 with the join in a CTE", "Q12"} {
		for _, how := range []string{"immediate", "fast", "kill"} {
			scripts = append(scripts, []string{`\slow`, `\during ` + how, q, q, `\start`, `\fast`, q})
		}
		scripts = append(scripts,
			[]string{`\slow`, `\during terminate`, q, `\fast`, q},
			[]string{q, `\cut 1 FETCH`, q, q, `\cut 3000 FETCH`, q, q, `\cut 30000 FETCH`, q, q},
			[]string{q, `\stop`, q, `\start`, q, "BEGIN;", q, `\stop`, q, q, "COMMIT;", `\start`, q},
			[]string{q, `\pid`, `\slow`, "SET statement_timeout = '1s';", q, "RESET statement_timeout;", `\idle`, `\during cancel`, q, `\idle`,
				"BEGIN;", "SAVEPOINT s;", `\during cancel`, q, "ROLLBACK TO s;", "SELECT count(*) FROM orders;", "COMMIT;", `\fast`, q, `\pid`},
			[]string{"BEGIN ISOLATION LEVEL REPEATABLE READ;", "SELECT count(*) FROM orders;", "SAVEPOINT s;", `\slow`, `\during immediate`, q,
				"ROLLBACK TO s;", "SELECT count(*) FROM orders;", "ROLLBACK;", `\start`, `\fast`, q})
	}
	if os.Getenv("GOOPG_FDW_DEMO_ALL") != "" {
		return scripts
	}
	// Of each of the four queries some, so that each script runs once.
	n := len(scripts) / 4
	for i, q := range []int{0, 1, 2, 3, 0, 2, 0, 2} {
		scripts[i] = scripts[q*n+i]
	}
	return scripts[:n]
}()

// TestPort_PostgresFdwDemoFailures has a shard fail in the middle of Q18 and
// Q12, or the query end there, and compares what the session sees, then and with
// the next queries, with PostgreSQL as the coordinator.
func TestPort_PostgresFdwDemoFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	var want []string
	mixes := slices.Clone(fdwDemoMixes)
	slices.Reverse(mixes)
	for _, mix := range mixes {
		t.Run(fmt.Sprintf("%s_over_%s", mix.coord, mix.shards), func(t *testing.T) {
			d := newFdwDemo(t, mix.coord, mix.shards, 1800, true)
			settings := strings.Split(strings.TrimPrefix(fdwDemoSettings, "-c "), " -c ")
			for i, script := range fdwDemoFailures {
				s := attachFdwPsql(t, d.bin, d.coord.Port(), "postgres", settings...)
				got := d.failure(t, s, script)
				s.run("SELECT 1 FROM postgres_fdw_disconnect_all();")
				d.noConnections()
				if mix == mixes[0] {
					want = append(want, got)
					if os.Getenv("GOOPG_FDW_SHARDING_OUT") != "" {
						t.Logf("PostgreSQL:\n%s", got)
					}
				} else if i < len(want) && got != want[i] {
					t.Errorf("%q: another outcome than PostgreSQL's:\n%s", script, strings.Join(fdwLineDiff(want[i], got), "\n"))
				}
			}
			// The session or its client ends in the middle of a query.
			d.shards[1].SafePSQL("postgres", fmt.Sprintf(fdwDemoSlow, 1))
			for _, how := range []string{"terminate", "client"} {
				cmd := exec.Command(filepath.Join(d.bin, "psql"), "-X", "-h", "127.0.0.1", "-p", d.coord.Port(), "-U", "postgres", "-d", "postgres", "-c", d.query["Q12 with the join in a CTE"])
				cmd.Env = append(os.Environ(), "PGOPTIONS="+fdwDemoSettings)
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				if !d.shards[1].PollQueryUntil("postgres", fdwDemoRunning, "1") {
					t.Fatal("nothing runs on the shard")
				}
				if how == "client" {
					_ = cmd.Process.Kill()
				} else {
					d.coord.SafePSQL("postgres", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE 'with j%' AND pid <> pg_backend_pid()")
				}
				if err := cmd.Wait(); err == nil {
					t.Errorf("%s: psql has not failed", how)
				}
				d.noConnections()
			}
		})
	}
}

func (d *fdwDemo) failure(t *testing.T, s *fdwPsql, script []string) string {
	var b strings.Builder
	shard, proxy, down := d.shards[1], d.proxies[1], false
	stop := func(how string) {
		down = true
		switch how {
		case "fast":
			shard.Stop(tapnode.StopFast)
		case "kill":
			if shard.Flavor() == tapnode.PG { // its backends outlive a killed postmaster for a moment
				proxy.cut()
			}
			shard.Crash()
		default:
			shard.Stop(tapnode.StopImmediate)
		}
	}
	waitRunning := func() { // for a FETCH that lasts
		for end := time.Now().Add(30 * time.Second); shard.SafePSQL("postgres", fdwDemoRunning+" AND query LIKE 'FETCH%' AND query_start < clock_timestamp() - interval '0.2 s'") == "0"; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("%q: nothing runs on the shard", script)
				return
			}
		}
	}
	pid := strings.TrimSpace(s.run("\\t on\nSELECT pg_backend_pid();\n\\t off"))
	first := ""
	run := func(text string) {
		if q, ok := d.query[text]; ok {
			text = q + ";"
		}
		began := time.Now()
		reply := warningsLast(s.run(text))
		if took := time.Since(began); took > 20*time.Second {
			t.Errorf("%q took %v", text, took)
		}
		b.WriteString(reply + "\n")
	}
	during := ""
	for _, line := range script {
		b.WriteString("> " + line + "\n")
		word, rest, _ := strings.Cut(line, " ")
		switch word {
		case `\slow`:
			shard.SafePSQL("postgres", fmt.Sprintf(fdwDemoSlow, 1))
		case `\fast`:
			shard.SafePSQL("postgres", fmt.Sprintf(fdwDemoFast, 1))
		case `\stop`:
			stop("immediate")
		case `\start`:
			if down {
				shard.Start()
				down = false
			}
		case `\cut`:
			n, text, _ := strings.Cut(rest, " ")
			bytes, _ := strconv.ParseInt(n, 10, 64)
			proxy.breakInReply(text, bytes)
		case `\idle`:
			if !shard.PollQueryUntil("postgres", fdwDemoRunning, "0") {
				t.Errorf("%q: the query is still running on the shard", script)
			}
		case `\pid`:
			now := s.run("SELECT remote_backend_pid FROM postgres_fdw_get_connections(true) WHERE server_name = 'tpch_shards_1';")
			if first != "" && now != first {
				t.Errorf("%q: another connection: %s, before %s", script, now, first)
			}
			first = now
		case `\during`:
			during = rest
		default:
			if during == "" {
				run(line)
				continue
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				waitRunning()
				switch during {
				case "cancel":
					d.coord.SafePSQL("postgres", "SELECT pg_cancel_backend("+pid+")")
				case "terminate":
					shard.SafePSQL("postgres", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE state = 'active' AND backend_type = 'client backend' AND pid <> pg_backend_pid()")
				default:
					stop(during)
				}
			}()
			run(line)
			<-done
			during = ""
		}
	}
	proxy.breakAtNext("", false)
	out := b.String()
	for i, p := range d.proxies {
		out = strings.ReplaceAll(out, p.port, fmt.Sprintf("PORT%d", i))
	}
	// Which scan has the connection depends on the time, and the planners do not
	// ask for the estimates in the same order.
	out = regexp.MustCompile(`(remote SQL command: (?:EXPLAIN|SELECT)) .*`).ReplaceAllString(out, "$1")
	return strings.ReplaceAll(out, "\ninvalid socket\n", "\n")
}

// TestPort_PostgresFdwDemoRestarts stops shards while sessions read and write.
// Each statement either fails, with an error of the connection, or has its whole
// result, and no order is left without its lines.
func TestPort_PostgresFdwDemoRestarts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	seconds, orders := fdwDemoEnv("GOOPG_FDW_DEMO_SECONDS", 12), fdwDemoEnv("GOOPG_FDW_DEMO_ORDERS", 1800)
	for _, mix := range fdwDemoMixes {
		t.Run(fmt.Sprintf("%s_over_%s", mix.coord, mix.shards), func(t *testing.T) {
			d := newFdwDemo(t, mix.coord, mix.shards, orders, false)
			db := fdwDemoOpen(t, d.coord)
			d.know(db)
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second+5*time.Minute)
			defer cancel()
			var stop, crashed atomic.Bool
			var next atomic.Int64
			next.Store(int64(orders) + 1)
			var mu sync.Mutex
			outcomes := map[string]int{}
			var wg sync.WaitGroup
			for i := range 7 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r := rand.New(rand.NewSource(int64(i)))
					conn, err := db.Conn(ctx)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					for !stop.Load() && !t.Failed() {
						if i < 4 {
							err = d.read(ctx, conn, r)
						} else {
							_, err = d.write(ctx, conn, r, &next)
						}
						what := "good"
						var pe *pq.Error
						if crashed.Load() {
							return
						} else if errors.As(err, &pe) {
							what = string(pe.Code) + " " + pe.Message
							if c := pe.Code; c.Class() != "08" && c != "57P01" && c != "40001" {
								t.Errorf("session %d: %v", i, err)
							}
						} else if err != nil {
							t.Errorf("session %d: %v", i, err)
						}
						mu.Lock()
						outcomes[what]++
						mu.Unlock()
					}
				}()
			}
			r := rand.New(rand.NewSource(1))
			for n, end := 0, time.Now().Add(time.Duration(seconds)*time.Second); n < 4 || time.Now().Before(end); n++ {
				time.Sleep(time.Duration(200+r.Intn(1500)) * time.Millisecond)
				shard := d.shards[r.Intn(3)]
				switch n % 4 {
				case 0:
					shard.Stop(tapnode.StopImmediate)
				case 1:
					shard.Crash()
				case 2:
					shard.Stop(tapnode.StopFast)
				case 3:
					shard.SafePSQL("postgres", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()")
					continue
				}
				time.Sleep(time.Duration(r.Intn(300)) * time.Millisecond)
				shard.Start()
			}
			whole := func(when string) {
				if rows, err := fdwDemoRows(ctx, db, fdwDemoTorn); err != nil || len(rows) != 0 {
					t.Errorf("%s: orders that differ from their lines: %v, %v", when, rows, err)
				}
				rows, err := fdwDemoRows(ctx, db, d.query["Q18"])
				if err == nil {
					err = d.checkQ18(rows)
				}
				if err != nil {
					t.Errorf("%s: %v", when, err)
				}
			}
			whole("with the writers")
			crashed.Store(true)
			d.coord.Crash()
			stop.Store(true)
			wg.Wait()
			d.noConnections()
			d.coord.Start()
			whole("after a crash of the coordinator")
			for what, n := range outcomes {
				t.Logf("%d times %s", n, what)
			}
		})
	}
}
