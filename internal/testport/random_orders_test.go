package testport

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
)

// TestPort_PostgresFdwRandomOrders compares statements like Q18, Q12 and Q4 of TPC-H
// over tables partitioned over shards, as TestPort_PostgresFdwRandomChanges does for
// changes. GOOPG_RANDOM_ORDERS=<first seed>:<number> runs other ones, and with
// GOOPG_RANDOM_ORDERS_EXPLAIN=1 the plans are compared, many of which differ.
func TestPort_PostgresFdwRandomOrders(t *testing.T) {
	compareRandomScripts(t, "GOOPG_RANDOM_ORDERS", 30, newOrdersMaker)
}

// ordersMaker makes w.orders and w.lineitem, partitioned by the order key, w.order_qty
// with the sum of each order, and w.customer.
type ordersMaker struct {
	*choices
	sql                randomChanges
	open               bool
	saved              int
	keys               int    // of orders: 0 to keys-1
	okey, lkey         string // types
	oparts, lparts     []orderPart
	prepared           [][]string // types of the parameters
	marks              []string   // of the prepared statements
	params             *[]string  // of the statement that is being prepared
	paramTypes         []string
	nextID             int
	any                bool // the statement shows one of several equal keys
	prioType, modeType string
}

type orderPart struct {
	bound string
	at    int // shard, 0 for the coordinator
}

func (m *ordersMaker) script() *randomChanges { return &m.sql }
func (m *ordersMaker) inTransaction() bool    { return m.open }

func (m *ordersMaker) pick(from ...string) string { return from[m.n(len(from))] }

func isTextKey(typ string) bool { return strings.Contains(typ, "char") || typ == "text" }

// keyText is the literal of the key v; numeric ones have several.
func keyText(typ string, v int, scale string) string {
	switch {
	case v < 0:
		return "null"
	case isTextKey(typ):
		return fmt.Sprintf("'k%02d'", v)
	case typ == "numeric":
		return strconv.Itoa(v) + scale
	}
	return strconv.Itoa(v)
}

func newOrdersMaker(c *choices) scriptMaker {
	m := &ordersMaker{choices: c, nextID: 5000}
	add := func(s string) { m.sql.coordinator = append(m.sql.coordinator, s) }
	size := c.n(5)
	m.keys = []int{6, 12, 30, 60, 90}[size]
	lines := []int{12, 40, 100, 250, 400}[size]
	m.okey = m.pick("int", "numeric", "bigint", "varchar(10)", "char(6)", "text")
	m.lkey = m.okey
	if m.rare(25) {
		if isTextKey(m.okey) {
			m.lkey = m.pick("text", "varchar(10)", "char(6)", "char(4)")
		} else {
			m.lkey = m.pick("numeric", "bigint", "int")
		}
	}
	m.prioType, m.modeType = m.pick("char(15)", "varchar(15)", "text"), m.pick("char(10)", "varchar(10)", "text")
	qty := m.pick("numeric", "numeric(15,2)", "int", "bigint", "smallint")
	keyed := c.n(3)

	for i := range 3 {
		add(fmt.Sprintf("alter server s%d options (set batch_size '100')", i+1))
	}
	add("set search_path = w")
	add("create table w.kinds (o text, l text)") // for the reader of a script
	add(fmt.Sprintf("insert into w.kinds values ('%s', '%s')", m.okey, m.lkey))

	kind := m.pick("hash", "list", "range")
	n := min(1+c.n(13), 9)
	m.oparts = m.bounds(kind, n, m.okey)
	if m.rare(20) { // lineitem has its own partitions
		m.lparts = m.bounds(m.pick("hash", "list", "range"), 1+c.n(9), m.lkey)
	} else {
		m.lparts = m.boundsAt(kind, n, m.lkey, len(m.oparts) > n && kind != "hash")
		for i := range m.lparts {
			m.lparts[i].at = m.oparts[i].at
		}
	}
	if m.rare(15) { // the last partition of lineitem elsewhere
		m.lparts[len(m.lparts)-1].at = c.n(4)
	}

	ocols := fmt.Sprintf("o_orderkey %s, o_custkey int, o_orderdate date, o_totalprice numeric(12,2), o_orderpriority %s, o_id int", m.okey, m.prioType)
	lcols := fmt.Sprintf("l_orderkey %s, l_linenumber int, l_quantity %s, l_extendedprice numeric, l_shipmode %s, l_shipdate date, l_commitdate date, l_receiptdate date, l_id int", m.lkey, qty, m.modeType)
	m.table("orders", ocols, "o_orderkey", kindOf(m.oparts), m.oparts, keyed)
	m.table("lineitem", lcols, "l_orderkey", kindOf(m.lparts), m.lparts, keyed)

	// order_qty: a view of each shard, or of the coordinator if it has partitions.
	view := "select l_orderkey, sum(l_quantity) as qty, count(*) as lines from w.%s group by l_orderkey"
	foreign := true
	for _, p := range m.lparts {
		foreign = foreign && p.at > 0
	}
	if foreign && c.n(4) < 3 {
		sum := map[string]string{"numeric": "numeric", "numeric(15,2)": "numeric", "bigint": "numeric", "int": "bigint", "smallint": "bigint"}[qty]
		add(fmt.Sprintf("create table w.order_qty (l_orderkey %s, qty %s, lines bigint) partition by %s (l_orderkey)", m.lkey, sum, kindOf(m.lparts)))
		for i, p := range m.lparts {
			at := p.at - 1
			m.sql.shards[at] = append(m.sql.shards[at], fmt.Sprintf("create view w.order_qty%d as "+view, i+1, fmt.Sprintf("lineitem%d", i+1)))
			add(fmt.Sprintf("create foreign table w.order_qty%d partition of w.order_qty %s server s%d options (schema_name 'w')", i+1, p.bound, p.at))
		}
	} else {
		add(fmt.Sprintf("create view w.order_qty as "+view, "lineitem"))
	}
	ccols := "c_custkey " + m.pick("int", "numeric") + ", c_name varchar(25)"
	if at := c.n(4); at == 0 {
		add("create table w.customer (" + ccols + ")")
	} else {
		m.sql.shards[at-1] = append(m.sql.shards[at-1], "create table w.customer ("+ccols+")")
		add(fmt.Sprintf("create foreign table w.customer (%s) server s%d options (schema_name 'w')", ccols, at))
	}

	m.fill(add, c.n(1000), lines)
	for i := range 3 {
		for o := range 3 {
			add(m.serverOption(i+1, o))
		}
	}
	if c.n(3) > 0 {
		add("analyze w.orders")
		add("analyze w.lineitem")
	}
	for range c.n(4) {
		add(m.setting())
	}
	m.sql.tables = []string{"select * from w.orders", "select * from w.lineitem"}
	return m
}

func (m *ordersMaker) serverOption(server, option int) string {
	o := []string{"async_capable '" + m.pick("false", "true"), "use_remote_estimate '" + m.pick("false", "true"), "fetch_size '" + m.pick("100", "1", "2", "7")}[option]
	return fmt.Sprintf("alter server s%d options (set %s')", server, o)
}

func kindOf(parts []orderPart) string {
	switch b := parts[0].bound; {
	case strings.Contains(b, "modulus"):
		return "hash"
	case strings.Contains(b, " in "):
		return "list"
	}
	return "range"
}

func (m *ordersMaker) bounds(kind string, n int, typ string) []orderPart {
	parts := m.boundsAt(kind, n, typ, m.n(3) > 0)
	where := m.n(3) // all on shards, some on the coordinator, all on one shard
	for i := range parts {
		switch where {
		case 0:
			parts[i].at = 1 + (i+m.n(3))%3
		case 1:
			parts[i].at = m.n(4)
		default:
			parts[i].at = 1
		}
	}
	return parts
}

// boundsAt makes n partitions, and a default one for list and range.
func (m *ordersMaker) boundsAt(kind string, n int, typ string, rest bool) []orderPart {
	var parts []orderPart
	for i := range n {
		b := ""
		switch kind {
		case "hash":
			b = fmt.Sprintf("with (modulus %d, remainder %d)", n, i)
		case "list":
			var in []string
			for v := i; v < m.keys+max(n, 4); v += n { // some have no rows
				in = append(in, keyText(typ, v, ""))
			}
			if i == n-1 {
				in = append(in, "null")
			}
			b = "in (" + strings.Join(in, ", ") + ")"
		case "range":
			from, to := "minvalue", "maxvalue"
			if i > 0 {
				from = keyText(typ, i*m.keys/n+i, "")
			}
			if i < n-1 {
				to = keyText(typ, (i+1)*m.keys/n+i+1, "")
			}
			b = fmt.Sprintf("from (%s) to (%s)", from, to)
		}
		parts = append(parts, orderPart{bound: "for values " + b})
	}
	if kind == "range" || kind == "list" && rest {
		parts = append(parts, orderPart{bound: "default"})
	}
	return parts
}

func (m *ordersMaker) table(name, columns, key, kind string, parts []orderPart, keyed int) {
	add := func(s string) { m.sql.coordinator = append(m.sql.coordinator, s) }
	add(fmt.Sprintf("create table w.%s (%s) partition by %s (%s)", name, columns, kind, key))
	for i, p := range parts {
		part := name + strconv.Itoa(i+1)
		index := fmt.Sprintf("create index on w.%s (%s)", part, key)
		if p.at == 0 {
			add(fmt.Sprintf("create table w.%s partition of w.%s %s", part, name, p.bound))
			if keyed > 0 {
				add(index)
			}
			continue
		}
		shard := &m.sql.shards[p.at-1]
		table := columns
		if m.rare(10) { // the columns of the shard in another order
			first, rest, _ := strings.Cut(columns, ", ")
			table = rest + ", " + first
		}
		*shard = append(*shard, fmt.Sprintf("create table w.%s (%s)", part, table))
		if keyed > 0 {
			*shard = append(*shard, index)
		}
		add(fmt.Sprintf("create foreign table w.%s partition of w.%s %s server s%d options (schema_name 'w')", part, name, p.bound, p.at))
	}
}

var (
	orderPriorities = []string{"'1-URGENT'", "'2-HIGH'", "'3-MEDIUM'", "'4-NOT SPECIFIED'", "'5-LOW'", "null"}
	orderShipmodes  = []string{"'MAIL'", "'SHIP'", "'AIR'", "'RAIL'", "'TRUCK'", "null"}
)

func orderDate(r *rand.Rand) string {
	if r.Intn(20) == 0 {
		return "null"
	}
	return fmt.Sprintf("date '1993-12-20' + %d", r.Intn(400))
}

func orderRow(r *rand.Rand, key string, id int) string {
	cust := strconv.Itoa(r.Intn(8))
	if r.Intn(12) == 0 {
		cust = "null"
	}
	return fmt.Sprintf("(%s, %s, %s, %d.%d, %s, %d)", key, cust, orderDate(r), r.Intn(40)*10, r.Intn(3)*5, orderPriorities[r.Intn(6)], id)
}

func lineRow(r *rand.Rand, key string, line, id int) string {
	q := strconv.Itoa(r.Intn(50))
	if r.Intn(15) == 0 {
		q = "null"
	}
	ship := r.Intn(380)
	return fmt.Sprintf("(%s, %d, %s, %d.%d, %s, date '1993-12-20' + %d, date '1993-12-20' + %d, %s, %d)", key, line, q, r.Intn(900), r.Intn(100),
		orderShipmodes[r.Intn(6)], ship, ship+r.Intn(30)-8, orderDate(r), id)
}

// fill inserts rows that depend on seed only.
func (m *ordersMaker) fill(add func(string), seed, lines int) {
	r := rand.New(rand.NewSource(int64(seed)))
	scale := func() string { return []string{"", "", ".0", ".00"}[r.Intn(4)] }
	var rows []string
	for v := range m.keys {
		if r.Intn(8) > 0 {
			rows = append(rows, orderRow(r, keyText(m.okey, v, scale()), len(rows)+1))
		}
	}
	unique := r.Intn(2) > 0
	for range m.keys / 6 {
		if v := r.Intn(m.keys+5) - 5; v < 0 || !unique {
			rows = append(rows, orderRow(r, keyText(m.okey, v, scale()), len(rows)+1))
		}
	}
	add("insert into w.orders values " + strings.Join(rows, ", "))
	rows = nil
	for i := range lines {
		v := r.Intn(m.keys+3) - 1
		switch r.Intn(12) {
		case 0, 1, 2: // some orders have many
			v = r.Intn(3)
		case 3:
			v = -1
		}
		rows = append(rows, lineRow(r, keyText(m.lkey, v, scale()), i%7+1, i+1))
	}
	add("insert into w.lineitem values " + strings.Join(rows, ", "))
	if m.rare(8) {
		add("insert into w.lineitem select l_orderkey, l_linenumber, l_quantity, l_extendedprice + g, l_shipmode, l_shipdate, l_commitdate, l_receiptdate, l_id + g * 1000 from w.lineitem, generate_series(1, 5) g")
	}
	add("insert into w.customer select g, 'Customer#' || g from generate_series(0, 6) g")
}

func (m *ordersMaker) setting() string {
	if name := m.pick("enable_partitionwise_join", "enable_partitionwise_aggregate", "", ""); name != "" {
		return "set " + name + " = " + m.pick("on", "off")
	}
	switch m.n(8) {
	case 0:
		return "set work_mem = '64kB'"
	case 1:
		return "set plan_cache_mode = " + m.pick("force_generic_plan", "force_custom_plan", "auto")
	case 2:
		return "reset all; set search_path = w; set timezone = 'UTC'; set client_min_messages = warning"
	}
	return "set " + m.pick("enable_hashjoin", "enable_mergejoin", "enable_nestloop", "enable_hashagg", "enable_sort", "enable_material", "enable_memoize",
		"enable_async_append", "enable_incremental_sort", "enable_partition_pruning", "enable_indexscan", "enable_seqscan") + " = " + m.pick("off", "off", "on")
}

// step is a statement.
func (m *ordersMaker) step(c *choices) string {
	m.choices, m.params, m.any = c, nil, false
	if os.Getenv("GOOPG_RANDOM_ORDERS_EXPLAIN") != "" {
		return "explain (costs off) " + m.query() + " " + orderedRows
	}
	switch kind := c.n(106); {
	case kind >= 100:
		return m.cursor()
	case kind < 62:
		return m.query()
	case kind < 68:
		var values []string
		m.params, m.paramTypes = &values, nil
		q := m.query()
		m.prepared = append(m.prepared, m.paramTypes)
		types := ""
		if len(m.paramTypes) > 0 {
			types = "(" + strings.Join(m.paramTypes, ", ") + ")"
		}
		mark := ""
		for _, s := range []string{anyOfEqual, orderedRows} {
			if strings.Contains(q, s) {
				mark, q = mark+" "+s, strings.ReplaceAll(q, s, "")
			}
		}
		m.marks = append(m.marks, mark)
		return fmt.Sprintf("prepare q%d%s as %s", len(m.prepared), types, q)
	case kind < 78:
		if len(m.prepared) == 0 {
			return m.query()
		}
		return m.execute()
	case kind < 84:
		return m.setting()
	case kind < 86:
		if m.open {
			return m.query()
		}
		return m.serverOption(1+m.n(3), m.n(3))
	case kind < 92:
		return m.transaction()
	}
	return m.change()
}

func (m *ordersMaker) execute() string {
	i := m.n(len(m.prepared))
	var values []string
	for _, typ := range m.prepared[i] {
		if typ == "int" {
			values = append(values, strconv.Itoa(m.n(120)))
		} else {
			values = append(values, m.keyLiteral(typ))
		}
	}
	args := ""
	if len(values) > 0 {
		args = "(" + strings.Join(values, ", ") + ")"
	}
	return fmt.Sprintf("execute q%d%s%s", i+1, args, m.marks[i])
}

// cursor reads a statement in parts, all of them for its rows to be comparable.
func (m *ordersMaker) cursor() string {
	if !m.open {
		return m.query()
	}
	q, name := m.query(), fmt.Sprintf("c%d", len(m.made))
	m.nextID++
	name += strconv.Itoa(m.nextID)
	first := "move " + m.pick("0", "1", "3")
	if !strings.HasSuffix(q, orderedRows) {
		first = "move 0"
	}
	mark := ""
	for _, s := range []string{anyOfEqual, orderedRows} {
		if strings.Contains(q, s) {
			mark += " " + s
		}
	}
	return fmt.Sprintf("declare %s cursor for %s; %s from %s; fetch %s from %s%s", name, q, first, name, m.pick("all", "all", "2000"), name, mark)
}

func (m *ordersMaker) transaction() string {
	if !m.open {
		m.open, m.saved = true, 0
		return "begin" + m.pick("", "", " isolation level repeatable read")
	}
	switch m.n(5) {
	case 0:
		m.saved++
		return fmt.Sprintf("savepoint p%d", m.saved)
	case 1:
		if m.saved > 0 {
			return fmt.Sprintf("rollback to p%d", m.saved)
		}
	case 2:
		m.open = false
		return "commit"
	}
	m.open = false
	return "rollback"
}

func (m *ordersMaker) keyLiteral(typ string) string {
	return keyText(typ, m.n(m.keys+2), []string{"", ".0", ".00"}[m.n(3)])
}

func (m *ordersMaker) change() string {
	m.nextID++
	r := rand.New(rand.NewSource(int64(m.n(1000))))
	switch m.n(8) {
	case 0:
		return "insert into orders values " + orderRow(r, m.keyLiteral(m.okey), m.nextID)
	case 1, 2:
		return "insert into lineitem values " + lineRow(r, m.keyLiteral(m.lkey), 1, m.nextID) + ", " + lineRow(r, m.keyLiteral(m.lkey), 2, m.nextID+1000)
	case 3:
		return "update lineitem set l_quantity = l_quantity + 7 where " + m.lineCond()
	case 4:
		return "delete from lineitem where " + m.lineCond()
	case 5:
		return "update orders set o_totalprice = o_totalprice + 1 where o_orderkey in (" + m.bigOrders() + ")"
	case 6:
		return "delete from orders using lineitem where o_orderkey = l_orderkey and " + m.lineCond()
	}
	return "update lineitem set l_shipmode = 'MAIL' from orders where o_orderkey = l_orderkey and " + m.orderCond()
}

// int is a number, a parameter in a prepared statement.
func (m *ordersMaker) int(limit int) string {
	v := strconv.Itoa(m.n(limit))
	return m.arg("int", v)
}

func (m *ordersMaker) key(typ string) string { return m.arg(typ, m.keyLiteral(typ)) }

func (m *ordersMaker) arg(typ, value string) string {
	if m.params == nil || m.n(3) == 2 {
		return value
	}
	*m.params = append(*m.params, value)
	m.paramTypes = append(m.paramTypes, typ)
	return "$" + strconv.Itoa(len(m.paramTypes))
}

func (m *ordersMaker) orderCond() string {
	switch m.n(13) {
	case 0:
		return "o_orderdate >= date '1994-01-01'"
	case 1:
		return "o_orderdate >= date '1994-02-01' and o_orderdate < date '1994-02-01' + interval '3 months'"
	case 2:
		return "o_totalprice > " + m.int(300)
	case 3:
		return "o_orderpriority in ('1-URGENT', '2-HIGH')"
	case 4:
		return "o_orderpriority <> '1-URGENT'"
	case 5:
		return "o_orderkey " + m.pick("<=", ">", "<") + " " + m.key(m.okey)
	case 6:
		return "o_orderkey = " + m.key(m.okey)
	case 7:
		return fmt.Sprintf("o_orderkey in (%s, %s, %s)", m.key(m.okey), m.key(m.okey), m.key(m.okey))
	case 8:
		return "o_orderkey is not null"
	case 9:
		return "o_custkey = " + m.int(8)
	case 10:
		return "o_orderpriority like '%-H%'"
	case 11:
		return "(o_custkey is null or o_orderpriority = '5-LOW')"
	}
	return "o_id % 2 = 0"
}

func (m *ordersMaker) lineCond() string {
	switch m.n(11) {
	case 0:
		return "l_shipmode in ('MAIL', 'SHIP')"
	case 1:
		return "l_commitdate < l_receiptdate"
	case 2:
		return "l_shipmode in ('MAIL', 'SHIP') and l_commitdate < l_receiptdate and l_shipdate < l_commitdate and l_receiptdate >= date '1994-01-01' and l_receiptdate < date '1994-01-01' + interval '1 year'"
	case 3:
		return "l_quantity > " + m.int(50)
	case 4:
		return "l_orderkey = " + m.key(m.lkey)
	case 5:
		return "l_orderkey " + m.pick("<=", ">=") + " " + m.key(m.lkey)
	case 6:
		return "l_shipmode is not null"
	case 7:
		return "l_shipmode = " + m.pick("'AIR'", "'MAIL '", "'RAIL'")
	case 8:
		return "l_linenumber = " + m.int(8)
	case 9:
		return "l_orderkey is not null"
	}
	return "l_quantity is null"
}

func (m *ordersMaker) having() string {
	switch m.n(9) {
	case 0, 1:
		return "sum(l_quantity) > " + m.int(150)
	case 2:
		return "count(*) > " + m.int(6)
	case 3:
		return "sum(l_quantity) is null or count(*) = 1"
	case 4:
		return "max(l_quantity) - min(l_quantity) > " + m.int(30)
	case 5:
		return "avg(l_quantity) > " + m.int(40)
	case 6:
		return "count(distinct l_shipmode) > 1"
	case 7:
		return "sum(l_quantity) > 60 and l_orderkey > " + m.key(m.lkey)
	}
	return "sum(case when l_shipmode = 'MAIL' then 1 else 0 end) > 0"
}

// bigOrders is the subquery of Q18.
func (m *ordersMaker) bigOrders() string {
	where := ""
	if m.n(4) == 3 {
		where = " where " + m.lineCond()
	}
	switch m.n(8) {
	case 6:
		return "select l_orderkey from order_qty where qty > " + m.int(150)
	case 7:
		return "select distinct l_orderkey from lineitem" + where
	}
	return "select l_orderkey from lineitem" + where + " group by l_orderkey having " + m.having()
}

// where makes up to n conditions behind those given.
func (m *ordersMaker) where(n int, cond ...string) string {
	for range m.n(n + 1) {
		if m.n(2) == 0 {
			cond = append(cond, m.orderCond())
		} else {
			cond = append(cond, m.lineCond())
		}
	}
	if len(cond) == 0 {
		return ""
	}
	return " where " + strings.Join(cond, " and ")
}

const caseSums = "sum(case when o_orderpriority = '1-URGENT' or o_orderpriority = '2-HIGH' then 1 else 0 end) as high, sum(case when o_orderpriority <> '1-URGENT' and o_orderpriority <> '2-HIGH' then 1 else 0 end) as low"

// ordered adds an ORDER BY over all n columns, first those given, and a LIMIT.
func (m *ordersMaker) ordered(q string, n int, first ...string) string {
	mark := ""
	if how := m.n(3); how < 2 {
		by := []string{}
		if m.n(2) == 0 {
			by = append(by, first...)
		}
		for i := range n {
			c := strconv.Itoa(i + 1)
			switch m.n(6) {
			case 3:
				c += " desc"
			case 4:
				c += " nulls first"
			case 5:
				c += " desc nulls last"
			}
			by = append(by, c)
		}
		q += " order by " + strings.Join(by, ", ")
		if how == 1 {
			q += " limit " + m.pick("5", "1", "100", "20")
			if m.n(4) == 3 {
				q += " offset 2"
			}
		}
		mark = " " + orderedRows
	}
	if m.any {
		mark = " " + anyOfEqual + mark
	}
	return q + mark
}

// query is one of the forms.
func (m *ordersMaker) query() string {
	const join = "o_orderkey = l_orderkey"
	cte := m.pick("", " materialized", " not materialized")
	switch m.n(20) {
	case 0: // Q18
		m.any = true
		not := m.pick("", "", "", "not ")
		return m.ordered("select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, sum(l_quantity) from customer, orders, lineitem"+
			m.where(1, "o_orderkey "+not+"in ("+m.bigOrders()+")", "c_custkey = o_custkey", join)+
			" group by c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice", 6, "o_totalprice desc", "o_orderdate")
	case 1: // without customer
		m.any = true
		return m.ordered("select o_custkey, o_orderkey, o_orderdate, o_totalprice, sum(l_quantity), count(*) from orders, lineitem"+
			m.where(2, "o_orderkey in ("+m.bigOrders()+")", join)+
			" group by o_custkey, o_orderkey, o_orderdate, o_totalprice", 6, "o_totalprice desc", "o_orderdate")
	case 2: // Q12
		return m.ordered("select l_shipmode, "+caseSums+" from orders, lineitem"+m.where(1, join, "l_shipmode in ('MAIL', 'SHIP')", m.lineCond())+
			" group by l_shipmode", 3, "l_shipmode")
	case 3: // Q4
		return m.ordered("select o_orderpriority, count(*) from orders"+m.where(0, m.orderCond(), m.pick("", "", "not ")+
			"exists (select * from lineitem where l_orderkey = o_orderkey and "+m.lineCond()+")")+" group by o_orderpriority", 2)
	case 4:
		with := "with big as" + cte + " (select * from orders, order_qty where qty > " + m.int(150) + " and " + join + ") "
		return with + m.ordered("select c_name, c_custkey, o_orderkey, o_orderdate, o_totalprice, qty from customer, big where c_custkey = o_custkey", 6, "o_totalprice desc", "o_orderdate")
	case 5:
		with := "with j as" + cte + " (select l_shipmode, o_orderpriority from orders, lineitem" + m.where(1, join, m.lineCond()) + ") "
		return with + m.ordered("select l_shipmode, "+caseSums+" from j group by l_shipmode", 3)
	case 6:
		m.any = true
		where := ""
		if m.n(2) == 1 {
			where = " where " + m.lineCond()
		}
		return m.ordered("select l_orderkey, sum(l_quantity), count(*), min(l_shipmode), "+m.pick("avg(l_quantity)", "count(distinct l_linenumber)", "string_agg(l_shipmode, ',' order by l_id)", "count(l_quantity) filter (where l_linenumber < 4)")+
			" from lineitem"+where+" group by l_orderkey"+m.pick("", " having "+m.having()), 5)
	case 7:
		m.any = true
		cols := m.pick("o_orderkey", "l_orderkey", "o_orderkey, o_orderpriority", "o_custkey, l_shipmode")
		return m.ordered("select distinct "+cols+" from orders, lineitem"+m.where(2, join), 1+strings.Count(cols, ","))
	case 8:
		on := join
		if m.n(3) == 2 {
			on += " and " + m.lineCond()
		}
		return m.ordered("select o_orderkey, o_id, l_orderkey, l_id, l_quantity from orders "+m.pick("left", "right", "full", "inner")+" join lineitem on "+on+m.where(1), 5)
	case 9:
		by := m.pick("o_orderpriority", "o_custkey", "l_shipmode", "extract(year from o_orderdate)", "o_orderpriority, l_shipmode", "l_linenumber")
		return m.ordered("select "+by+", count(*), sum(l_quantity), sum(l_extendedprice), "+caseSums+" from orders, lineitem"+m.where(2, join)+" group by "+by, 6+strings.Count(by, ","))
	case 10:
		return m.ordered("select o_orderkey, o_id, o_totalprice from orders"+m.where(0, m.pick("", "", "not ")+"exists (select "+m.pick("1", "l_orderkey", "sum(l_quantity)")+
			" from lineitem where l_orderkey = o_orderkey group by l_orderkey having "+m.having()+")", m.orderCond()), 3, "o_totalprice desc")
	case 11:
		return m.ordered("select o_orderkey, o_id, (select sum(l_quantity) from lineitem where l_orderkey = o_orderkey) from orders where (select "+m.pick("sum(l_quantity)", "count(*)", "max(l_linenumber)")+
			" from lineitem where l_orderkey = o_orderkey) > "+m.int(60), 3)
	case 12:
		return m.ordered("select o_id, o_orderkey from orders where o_orderkey = any (array("+m.bigOrders()+")) or o_id = "+m.int(20), 2)
	case 13:
		m.any = true
		return m.ordered("select o_orderkey, o_orderpriority, sum(l_quantity), count(*) from orders, lineitem"+m.where(1, join)+" group by "+
			m.pick("rollup (o_orderkey, o_orderpriority)", "grouping sets ((o_orderkey), (o_orderpriority), ())", "cube (o_orderpriority, o_orderkey)"), 4)
	case 14:
		m.any = true
		return m.ordered("select o_orderkey, o_id, qty, lines from orders "+m.pick("left", "inner", "right", "full")+" join order_qty on "+join+m.pick("", " and qty > "+m.int(100), " and lines > 1"), 4)
	case 15:
		m.any = true
		op := m.pick("union", "union all", "intersect", "except", "except all")
		return m.ordered("select o_orderkey from orders where "+m.orderCond()+" "+op+" select l_orderkey from lineitem where "+m.lineCond(), 1)
	case 16:
		return m.ordered("select o_orderkey, o_id, a.l_id, b.l_id from orders, lineitem a, lineitem b where o_orderkey = a.l_orderkey and a.l_orderkey = b.l_orderkey and a.l_id < b.l_id and "+m.orderCond()+
			" and a.l_quantity > b.l_quantity", 4)
	case 17:
		m.any = true
		return m.ordered("select o_orderkey, o_id, q, rank() over (order by q desc nulls last) from orders join (select l_orderkey, sum(l_quantity) q from lineitem group by l_orderkey"+m.pick("", " having "+m.having())+
			") s on "+join+m.pick("", " where "+m.orderCond()), 4)
	case 18:
		return m.ordered("select count(*), sum(l_quantity), "+caseSums+", count(distinct o_orderkey), min(o_orderdate), max(l_shipmode) from orders, lineitem"+m.where(2, join), 7)
	}
	return m.ordered("select o_orderkey, o_id, l_id, l_shipmode from orders join lineitem on "+join+" where o_orderkey "+m.pick("in", "in", "not in")+" ("+m.bigOrders()+") and "+m.lineCond(), 4)
}
