package testport

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestPort_PostgresFdwRandomLayouts compares statements over four tables of random
// kinds (local, foreign, partitioned over the servers), sizes, indexes and statistics,
// as TestPort_PostgresFdwRandomChanges does for one table: grouping sets, aggregates
// and windows, and changes of several tables at once with other tables as sources.
// Some statements are in views, prepared statements and cursors.
// GOOPG_RANDOM_LAYOUTS=<first seed>:<number> runs other ones.
func TestPort_PostgresFdwRandomLayouts(t *testing.T) {
	compareRandomScripts(t, "GOOPG_RANDOM_LAYOUTS", 40, newLayoutMaker)
}

type layoutTable struct {
	sqlRel
	columns string
	local   bool // all of it, so that a statement can read what it changes
	foreign bool // the table itself
	unique  bool // (id)
}

// layoutMaker makes w.a to w.d, the tables of randomTables, and their views.
type layoutMaker struct {
	*choices
	sql    randomChanges
	tables []*layoutTable
	span   int // of the values
	nextID int
}

func (m *layoutMaker) script() *randomChanges { return &m.sql }
func (m *layoutMaker) inTransaction() bool    { return false }

func (m *layoutMaker) pick(from ...string) string { return from[m.n(len(from))] }

func newLayoutMaker(c *choices) scriptMaker {
	m := &layoutMaker{choices: c, nextID: 100000}
	fill := func(s string, args ...any) { m.sql.fill = append(m.sql.fill, fmt.Sprintf(s, args...)) }
	for i := range 3 {
		fill("alter server s%d options (set batch_size '%s')", i+1, m.pick("100", "1", "7"))
		fill("alter server s%d options (set fetch_size '%s')", i+1, m.pick("100", "1", "9"))
		for _, o := range []string{"async_capable", "use_remote_estimate"} {
			fill("alter server s%d options (set %s '%v')", i+1, o, m.n(3) == 2)
		}
	}
	fill("set search_path = w")
	base := []int{12, 12, 40, 100, 300}[m.n(5)]
	m.span = []int{4, 7, base/4 + 1, base}[m.n(4)]
	key, places := "", ""
	for i, t := range randomTables {
		lt := &layoutTable{sqlRel: baseRels[i], columns: t.columns}
		m.tables = append(m.tables, lt)
		m.sql.tables = append(m.sql.tables, "select tableoid::regclass, * from w."+t.name)
		rows := []int{base, base, base * 2, base / 3, 1, 0}[m.n(6)]
		kind := m.n(6)
		switch {
		case kind == 0:
			lt.local = true
			fill("create table w.%s (%s)", t.name, t.columns)
		case kind == 1:
			lt.foreign = true
			at := m.n(3)
			m.sql.shards[at] = append(m.sql.shards[at], fmt.Sprintf("create table w.%s (%s)", t.name, t.columns))
			m.sql.remote[at] = append(m.sql.remote[at], t.name)
			fill("create foreign table w.%s (%s) server s%d options (schema_name 'w')", t.name, t.columns, at+1)
		default:
			// The same partitions as the table before, for partitionwise joins.
			if key == "" || m.n(3) == 0 || t.name == "c" && strings.Contains(key, "s)") || t.name == "d" && strings.Contains(key, "v)") {
				key, places = m.pick("list (k)", "range (k)", "hash (k)", "range (k, s)", "list (s)", "hash (s)"), ""
				if t.name == "c" {
					key = strings.NewReplacer("k, s", "k, v", "(s)", "(k)").Replace(key)
				}
			}
			lt.local = kind == 2
			places = m.partitioned(lt, key, kind, places)
		}
		m.indexes(lt)
		value := func(c sqlColumn) string {
			switch c.name {
			case "id":
				return "i"
			case "s":
				return "case when i % 7 = 3 then null else substr('abcdeab', i % 8, 1 + i % 2) end"
			case "n":
				return "trim_scale(nullif(i % 9, 4) / 2.0)" // equal values look the same
			case "k":
				return fmt.Sprintf("nullif(i * %d %% %d, %d)", []int{1, 7}[m.n(2)], m.span, m.span-1)
			}
			return fmt.Sprintf("nullif(i * 5 %% %d - 1, 3)", 11+i)
		}
		var vals []string
		for _, c := range lt.cols {
			vals = append(vals, value(c))
		}
		fill("insert into w.%s select %s from generate_series(1, %d) i", t.name, strings.Join(vals, ", "), rows)
	}
	for _, v := range baseViewSQL {
		fill("%s", v)
	}
	m.sql.coordinator = append(m.sql.coordinator, "set search_path = w")
	for _, t := range m.tables {
		if m.n(4) > 0 {
			m.sql.coordinator = append(m.sql.coordinator, "analyze w."+t.alias)
		}
	}
	return m
}

// partitioned makes a partitioned table. places has the server of each partition, 0 for
// the coordinator, of a table before that has the same ones.
func (m *layoutMaker) partitioned(t *layoutTable, key string, kind int, places string) string {
	fill := func(s string, args ...any) { m.sql.fill = append(m.sql.fill, fmt.Sprintf(s, args...)) }
	fill("create table w.%s (%s) partition by %s", t.alias, t.columns, key)
	third := m.span/3 + 1
	middle := "'b'"
	if t.alias == "c" {
		middle = "1"
	}
	bounds := map[string][]string{
		"list (k)":     {"for values in (0, 1)", "for values in (2, 3, null)", "default"},
		"range (k)":    {fmt.Sprintf("for values from (minvalue) to (%d)", third), fmt.Sprintf("for values from (%d) to (%d)", third, 2*third), "default"},
		"range (k, s)": {fmt.Sprintf("for values from (minvalue, minvalue) to (%d, %s)", third, middle), fmt.Sprintf("for values from (%d, %s) to (%d, minvalue)", third, middle, 2*third), "default"},
		"list (s)":     {"for values in ('a', 'b', 'ab')", "for values in (null, 'c')", "default"},
	}[strings.Replace(key, "k, v", "k, s", 1)]
	if strings.HasPrefix(key, "hash") {
		for i := range 3 {
			bounds = append(bounds, fmt.Sprintf("for values with (modulus 3, remainder %d)", i))
		}
	}
	made := ""
	for i, bound := range bounds {
		name := t.alias + strconv.Itoa(i+1)
		at := 0
		switch {
		case kind == 2:
		case i < len(places):
			at = int(places[i] - '0')
		case kind == 3:
			at = 1 + m.n(3)
		default:
			at = m.n(4)
		}
		if t.local {
			at = 0
		}
		made += strconv.Itoa(at)
		switch {
		case at > 0:
			m.sql.shards[at-1] = append(m.sql.shards[at-1], fmt.Sprintf("create table w.%s (%s)", name, t.columns))
			m.sql.remote[at-1] = append(m.sql.remote[at-1], name)
			fill("create foreign table w.%s partition of w.%s %s server s%d options (schema_name 'w')", name, t.alias, bound, at)
		case kind == 5 && m.n(2) == 1:
			fill("create table w.%s partition of w.%s %s partition by hash (%s)", name, t.alias, bound, t.cols[2].name)
			for j := range 2 {
				sub := fmt.Sprintf("%s_%d", name, j)
				fill("create table w.%s partition of w.%s for values with (modulus 2, remainder %d)", sub, name, j)
			}
		default:
			fill("create table w.%s partition of w.%s %s", name, t.alias, bound)
		}
	}
	return made
}

// indexes makes them where the rows are.
func (m *layoutMaker) indexes(t *layoutTable) {
	first := t.cols[0].name
	third := t.cols[2].name
	for i := range m.n(4) {
		what := m.pick("(k)", "(k desc nulls last, "+first+")", "("+third+") where k > 1", "(k, "+third+" desc)", "("+third+" nulls first) include (k)",
			"((k + 1))", "("+first+") where "+third+" is not null", "("+first+" desc)")
		if t.alias != "c" && m.rare(20) {
			what = m.pick("(k) where s = 'a'", "(s, k)", "(s desc)", "(lower(s))")
		}
		unique := ""
		if first == "id" && (t.foreign || t.local && !strings.Contains(strings.Join(m.sql.fill, "\n"), "create table w."+t.alias+" ("+t.columns+") partition")) && m.rare(35) {
			unique, what = "unique ", "(id)"
			t.unique = !t.foreign
		}
		if t.foreign {
			for at, tables := range m.sql.remote {
				if slices.Contains(tables, t.alias) {
					m.sql.shards[at] = append(m.sql.shards[at], fmt.Sprintf("create %sindex i%s%d on w.%s %s", unique, t.alias, i, t.alias, what))
				}
			}
			continue
		}
		m.sql.fill = append(m.sql.fill, fmt.Sprintf("create %sindex i%s%d on w.%s %s", unique, t.alias, i, t.alias, what))
		for at, tables := range m.sql.remote {
			for _, p := range tables {
				if strings.HasPrefix(p, t.alias) {
					m.sql.shards[at] = append(m.sql.shards[at], fmt.Sprintf("create index i%s_%d on w.%s %s", p, i, p, what))
				}
			}
		}
	}
}

func (m *layoutMaker) maker() *queryMaker {
	m.nextID++
	return &queryMaker{choices: m.choices, budget: 4, aliases: m.nextID % 1000, span: m.span}
}

func (m *layoutMaker) step(c *choices) string {
	m.choices = c
	switch kind := c.n(100); {
	case kind < 12:
		return m.setting()
	case kind < 32:
		return m.wrapped(m.groups())
	case kind < 48:
		return m.wrapped(m.windows())
	case kind < 62:
		q := m.maker()
		q.budget = 6
		sql, _ := q.query(nil, 1+c.n(3), nil, true)
		return m.wrapped(sql)
	case kind < 82:
		q := m.maker()
		sql, _ := m.change(q, m.target(q), true)
		if m.rare(10) {
			sql = prepared(sql)
		}
		return sql
	}
	return m.changes()
}

// wrapped is the query sql, or a view, prepared statement or cursor of it. If one
// cannot be made, the last statement fails, too.
func (m *layoutMaker) wrapped(sql string) string {
	query, mark, _ := strings.Cut(sql, "/*")
	if mark != "" {
		mark = "/*" + mark
	}
	switch kind := m.n(10); {
	case kind < 5:
		return sql
	case kind < 7:
		return "drop view if exists qv; create view qv as " + query + "; select * from qv" + mark
	case kind < 9:
		return prepared(query) + mark
	}
	// The first FETCH is in the block: statement_timeout does not end a query that runs
	// at the commit.
	return "begin; declare qc cursor with hold for " + query + "; fetch 3 from qc; commit; fetch all from qc; close qc" + mark
}

func prepared(sql string) string {
	if strings.Contains(sql, "insert") { // the ids have to stay unique
		return "deallocate all; prepare qp as " + sql + "; execute qp"
	}
	return "deallocate all; prepare qp as " + sql + "; execute qp; execute qp"
}

func (m *layoutMaker) setting() string {
	switch m.n(12) {
	case 0, 1:
		return "set work_mem = " + m.pick("'4MB'", "'64kB'", "'128kB'")
	case 2:
		return "set max_parallel_workers_per_gather = " + m.pick("0", "2")
	case 3:
		return "set min_parallel_table_scan_size = 0; set parallel_setup_cost = 0; set parallel_tuple_cost = 0"
	case 4:
		return "set " + m.pick("join_collapse_limit", "from_collapse_limit", "geqo_threshold") + " = " + m.pick("8", "2", "3")
	case 5, 6:
		return "set " + m.pick("enable_partitionwise_join", "enable_partitionwise_aggregate") + " = " + m.pick("on", "off")
	case 7:
		return "set enable_partitionwise_join = on; set enable_partitionwise_aggregate = on"
	case 8:
		return "set " + m.pick("random_page_cost", "cpu_tuple_cost", "cpu_operator_cost") + " = " + m.pick("1", "0.01", "0.0001")
	}
	return "set enable_" + m.pick("seqscan", "indexscan", "indexonlyscan", "bitmapscan", "sort", "incremental_sort", "hashagg", "hashjoin", "mergejoin", "nestloop",
		"material", "memoize", "partition_pruning", "presorted_aggregate", "async_append", "group_by_reordering", "self_join_elimination") + " = " + m.pick("off", "on")
}

// source is one table, or a join that can be partitionwise, or any FROM list.
func (m *layoutMaker) source(q *queryMaker) (string, *sqlScope) {
	t := m.tables[m.n(4)]
	name := q.alias()
	s := &sqlScope{rels: []sqlRel{{name, t.cols}}}
	from := " from " + t.alias + " " + name
	switch m.n(6) {
	case 3, 4:
		o := m.tables[m.n(4)]
		other := q.alias()
		from += m.pick(" join ", " left join ", " full join ", " right join ") + o.alias + " " + other + " on " + name + ".k = " + other + ".k"
		if m.rare(30) && t.alias != "c" && o.alias != "c" {
			from += " and " + name + ".s = " + other + ".s"
		}
		s.rels = append(s.rels, sqlRel{other, o.cols})
	case 5:
		return q.from(nil, 1)
	}
	return from, s
}

// groupKey is an expression that is no constant.
func (m *layoutMaker) groupKey(q *queryMaker, s *sqlScope) string {
	ref := q.column(sqlInt, s)
	if ref == "" || m.n(3) == 0 {
		if t := q.column(sqlText, s); t != "" {
			return m.pick(t, t, "coalesce("+t+", 'z')", "("+t+" || 'x')")
		}
	}
	if ref == "" {
		return "(select 1)"
	}
	return m.pick(ref, ref, ref, "("+ref+" % 3)", "("+ref+" + 1)", "("+ref+" is null)", "coalesce("+ref+", 0)")
}

func (m *layoutMaker) richAggregate(q *queryMaker, s *sqlScope) string {
	i, t := q.expr(sqlInt, s, 1), q.expr(sqlText, s, 0)
	if t[0] == '\'' {
		t += "::text"
	}
	by := func(e string) string {
		return e + " order by " + e + m.pick("", " desc", " nulls first", " desc nulls last")
	}
	var call string
	switch m.n(20) {
	case 0:
		call = "count(*)"
	case 1:
		call = "count(distinct " + i + ")"
	case 2:
		call = "sum(distinct " + i + ")"
	case 3:
		call = "avg(" + i + ")"
	case 4:
		call = "array_agg(" + by("("+i+")::numeric") + ")"
	case 5:
		call = "array_agg(distinct " + by(t) + ")"
	case 6:
		call = "string_agg(" + t + ", ',' order by " + t + " desc)"
	case 7:
		call = "string_agg(distinct " + t + ", '|')"
	case 8:
		call = "bool_or(" + q.pred(s, 0) + ")"
	case 9:
		call = "every(" + q.pred(s, 0) + ")"
	case 10:
		return "percentile_disc(" + m.pick("0.5", "0", "0.9") + ") within group (order by " + i + m.pick("", " desc") + ")"
	case 11:
		return "mode() within group (order by " + t + ")"
	case 12:
		call = "round(variance(" + i + "), 6)"
	case 13:
		return m.pick("rank", "dense_rank") + "(2) within group (order by (" + i + ")::int" + m.pick("", " desc") + ")"
	case 14:
		call = "count(distinct (" + i + ", " + t + "))"
	case 15:
		call = "string_agg(" + t + ", ',' order by " + i + ", " + t + ")"
	case 16:
		call = "json_agg(" + by(t) + ")"
	case 17:
		call = "max(" + t + ")"
	case 18:
		call = "min(" + i + ")"
	default:
		call = "sum(" + i + ")"
	}
	if m.rare(25) && strings.HasSuffix(call, ")") && !strings.HasPrefix(call, "round") {
		call += " filter (where " + q.pred(s, 0) + ")"
	}
	return call
}

func (m *layoutMaker) groups() string {
	q := m.maker()
	from, s := m.source(q)
	var keys []string
	for range m.n(4) {
		if k := m.groupKey(q, s); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	list := slices.Clone(keys)
	sets := false
	group := ""
	if len(keys) > 0 {
		all := strings.Join(keys, ", ")
		switch m.n(9) {
		case 4:
			group, sets = "rollup ("+all+")", true
		case 5:
			group, sets = "cube ("+all+")", true
		case 6:
			group, sets = "grouping sets (("+all+"), ("+keys[0]+"), ())", true
		case 7:
			group, sets = "grouping sets (("+strings.Join(keys, "), (")+"))", true
		case 8:
			group, sets = m.pick("", "distinct ")+keys[0]+", rollup ("+all+")", true
		default:
			group = all
		}
		group = " group by " + group
		if sets && m.n(2) == 1 {
			list = append(list, "grouping("+all+")")
		}
	}
	for range 1 + m.n(3) {
		list = append(list, m.richAggregate(q, s))
	}
	if !sets && len(keys) > 0 && m.rare(15) {
		list = append(list, m.pick("sum(count(*)) over (partition by "+keys[0]+")", "rank() over (order by count(*) desc)", "count(*) over ()", "max(sum("+q.expr(sqlInt, &sqlScope{rels: s.rels}, 0)+")) over ()"))
	}
	sql := from + q.where(s, 1) + group
	if m.rare(20) {
		sql += " having " + q.aggregate(sqlInt, s, 0) + m.pick(" > ", " <> ", " = ") + q.constant(sqlInt)
	}
	sql = "select " + strings.Join(list, ", ") + sql
	switch m.n(6) {
	case 4:
		sql += m.byAll(len(list)) + " limit " + strconv.Itoa(1+m.n(6)) + orderedRows
	case 5:
		sql += m.byAll(len(list)) + orderedRows
	}
	return sql
}

// byAll is an ORDER BY with all n columns.
func (m *layoutMaker) byAll(n int) string {
	by := make([]string, n)
	for i := range by {
		by[i] = strconv.Itoa(i+1) + m.pick("", "", " desc", " nulls first", " desc nulls last")
	}
	return " order by " + strings.Join(by, ", ")
}

func (m *layoutMaker) windows() string {
	q := m.maker()
	t := m.tables[m.n(3)]
	name := q.alias()
	s := &sqlScope{rels: []sqlRel{{name, t.cols}}}
	from := " from " + t.alias + " " + name
	total := name + ".id"
	if m.rare(30) {
		o := m.tables[m.n(3)]
		other := q.alias()
		from += m.pick(" join ", " left join ") + o.alias + " " + other + " on " + name + ".k = " + other + ".k"
		s.rels = append(s.rels, sqlRel{other, o.cols})
		total += ", " + other + ".id"
	}
	var defs []string
	window := func() (over string, ordered bool) {
		def := ""
		if m.n(3) > 0 {
			def = "partition by " + m.groupKey(q, s)
			if m.rare(20) {
				def += ", " + m.groupKey(q, s)
			}
		}
		if len(defs) > 0 && m.rare(30) {
			def = "w1"
		}
		frame := ""
		switch m.n(4) {
		case 0:
		case 1:
			def += " order by " + q.expr(sqlInt, s, 0) + m.pick("", " desc", " nulls first")
			// The rows of a peer group come in any order: only frames of groups.
			frame = m.pick("", " range between 1 preceding and 2 following", " groups between 1 preceding and current row", " groups between current row and unbounded following", " range between unbounded preceding and unbounded following")
		default:
			ordered = true
			def += " order by " + q.expr([]sqlType{sqlInt, sqlText}[m.n(2)], s, 0) + m.pick("", " desc", " nulls first") + ", " + total
			if m.n(2) == 1 {
				start := m.n(4)
				frame = m.pick(" rows", " groups") + " between " + []string{"unbounded preceding", "2 preceding", "current row", "1 following"}[start] + " and " +
					[]string{"current row", "1 following", "unbounded following"}[max(m.n(3), start-1)]
			}
		}
		if frame != "" {
			frame += m.pick("", "", "", " exclude current row", " exclude group", " exclude ties")
		}
		return strings.TrimSpace(def + frame), ordered
	}
	list := []string{total}
	limited := ""
	for i := range 1 + m.n(3) {
		over, ordered := window()
		arg, text := q.expr(sqlInt, s, 0), q.expr(sqlText, s, 0)
		if text[0] == '\'' {
			text += "::text"
		}
		f := m.pick("count(*)", "sum("+arg+")", "avg("+arg+")", "max("+text+")", "min("+arg+")", "rank()", "dense_rank()", "cume_dist()", "count("+text+") filter (where "+q.pred(s, 0)+")")
		if ordered && m.n(4) > 0 {
			f = m.pick("row_number()", "lag("+arg+")", "lead("+text+", 2, 'none')", "first_value("+text+")", "last_value("+arg+")", "nth_value("+arg+", 2)", "ntile(3)", "array_agg("+text+")", "string_agg("+text+", ',')", "percent_rank()")
		}
		if len(defs) == 0 && m.rare(30) && !strings.Contains(over, " between ") && !strings.Contains(over, "order by") {
			defs = append(defs, "w1 as ("+over+")")
			over = "w1"
			list = append(list, f+" over w1 as x"+strconv.Itoa(i))
			continue
		}
		if f == "row_number()" || f == "rank()" || f == "count(*)" {
			limited = "x" + strconv.Itoa(i)
		}
		list = append(list, f+" over ("+over+") as x"+strconv.Itoa(i))
	}
	list[0] = name + ".id as id0"
	sql := "select " + strings.Join(list, ", ") + from + q.where(s, 1)
	if len(defs) > 0 {
		sql += " window " + strings.Join(defs, ", ")
	}
	if limited != "" && m.n(2) == 1 {
		return "select * from (" + sql + ") q where " + limited + m.pick(" <= ", " < ", " = ") + strconv.Itoa(1+m.n(4))
	}
	return sql
}

// target is a table that no part of the statement reads, unless it is local.
func (m *layoutMaker) target(q *queryMaker) *layoutTable {
	free := slices.DeleteFunc(slices.Clone(m.tables[:3]), func(t *layoutTable) bool { return slices.Contains(q.targets, t.alias) })
	t := free[m.n(len(free))]
	if !t.local || len(q.targets) > 0 || m.n(2) == 0 {
		q.targets = append(q.targets, t.alias)
	}
	return t
}

// readable are the tables with unique ids that the statement does not change.
func (m *layoutMaker) readable(q *queryMaker) []*layoutTable {
	return slices.DeleteFunc(slices.Clone(m.tables[:3]), func(t *layoutTable) bool { return slices.Contains(q.targets, t.alias) })
}

// change is an INSERT, UPDATE, DELETE or MERGE of t and what it returns.
func (m *layoutMaker) change(q *queryMaker, t *layoutTable, alone bool) (string, []sqlColumn) {
	name := q.alias()
	s := &sqlScope{rels: []sqlRel{{name, t.cols}}}
	value := t.cols[2].name
	returning := func(source *sqlRel) (string, []sqlColumn) {
		if alone {
			switch m.n(7) {
			case 0:
				return "", nil
			case 5, 6: // the old and the new row, which may not exist
				row := m.pick("old", "new")
				list := []string{"old", "new", "(select " + row + ")", "(select " + row + "." + value + " + 1)", "coalesce((select " + row + ".k), -1)", row + ".tableoid is null", "(select " + row + ".tableoid is null)",
					row + "." + value + " is null", "(select (select " + row + ".id))", "(new." + value + " > old." + value + ")"}
				if others := m.readable(q); len(others) > 0 {
					list = append(list, "(select count(*) from "+others[m.n(len(others))].alias+" z where z.id < "+row+".id)")
				}
				some := make([]string, 1+m.n(4))
				for i := range some {
					some[i] = list[m.n(len(list))]
				}
				return " returning " + strings.Join(some, ", "), nil
			case 1:
				return " returning " + q.expr(sqlInt, s, 1) + ", " + name + ".*", nil
			case 2:
				return " returning old." + value + ", new." + value + ", " + name + ".id", nil
			case 3:
				if source != nil {
					return " returning " + name + ".*, " + source.alias + ".*", nil
				}
			}
			return " returning " + name + ".*", nil
		}
		return " returning " + name + ".id as id, " + name + ".k as k, " + name + "." + value + " as v", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"v", sqlInt}}
	}
	where := func(match string) string {
		conds := []string{}
		if match != "" {
			conds = append(conds, match)
		}
		if n := m.n(3); n > 0 || match == "" {
			conds = append(conds, q.pred(s, max(n, 1)))
		}
		return " where " + strings.Join(conds, " and ")
	}
	set := func(on *sqlScope) string {
		if m.n(5) == 4 {
			both := "(" + q.expr(sqlInt, on, 1) + ")::int, (" + q.expr(sqlInt, on, 1) + ")::int"
			return " set (" + value + ", k) = " + m.pick("("+both+")", "row("+both+")", "(select "+both+")")
		}
		set := []string{value + " = " + q.expr(sqlInt, on, 2)}
		if m.n(3) == 2 {
			set = append(set, "k = "+m.pick("("+name+".k + 1) % 5", "null", strconv.Itoa(m.n(m.span)), "("+q.expr(sqlInt, on, 1)+")::int"))
		}
		if t.alias != "c" && m.n(3) == 2 {
			set = append(set, "s = "+q.expr(sqlText, on, 1))
		}
		return " set " + strings.Join(set, ", ")
	}
	// one is a source with one row at most for a row of t.
	one := func() (from, match string, rel *sqlRel) {
		others := m.readable(q)
		if len(others) > 0 && m.n(2) == 0 {
			o := others[m.n(len(others))]
			rel = &sqlRel{q.alias(), o.cols}
			return o.alias + " " + rel.alias, name + ".id = " + rel.alias + ".id", rel
		}
		from, inner := q.from(nil, 1)
		rel = &sqlRel{q.alias(), []sqlColumn{{"k", sqlInt}, {"m", sqlInt}, {"u", sqlText}}}
		return "(select (" + q.expr(sqlInt, inner, 0) + ")::int as k, " + q.aggregate(sqlInt, inner, 0) + " as m, " + q.aggregate(sqlText, inner, 0) + " as u" + from + " group by 1) " + rel.alias,
			name + "." + m.pick("k", "id") + " = " + rel.alias + ".k", rel
	}
	kind := m.n(20)
	if kind >= 17 && t.foreign && m.n(4) > 0 {
		kind = m.n(17) // MERGE is mostly refused
	}
	switch {
	case kind < 5:
		m.nextID += 10000
		cols, types := "id, k, "+value, []sqlType{sqlInt, sqlInt}
		if t.alias != "c" {
			cols, types = cols+", s", append(types, sqlText)
		}
		var sql string
		if others := m.readable(q); len(others) > 0 && m.n(2) == 0 {
			o := others[m.n(len(others))]
			src := &sqlScope{rels: []sqlRel{{q.alias(), o.cols}}}
			list := []string{fmt.Sprintf("%s.id + %d", src.rels[0].alias, m.nextID)}
			unique := t.unique && m.n(2) == 1
			if unique {
				list[0] = src.rels[0].alias + ".id"
			}
			for i, typ := range types {
				e := q.expr(typ, src, 1)
				if i < 2 {
					e = "(" + e + ")::int"
				}
				list = append(list, e)
			}
			sql = "select " + strings.Join(list, ", ") + " from " + o.alias + " " + src.rels[0].alias + q.where(src, 1)
			if unique {
				sql += m.pick(" on conflict do nothing", " on conflict (id) do nothing", " on conflict (id) do update set "+value+" = excluded."+value,
					" on conflict (id) do update set "+value+" = "+name+"."+value+" + 1, k = excluded.k where "+name+".k is distinct from excluded.k")
			}
		} else {
			inner, names := q.query(nil, 1, types, true)
			var list, by []string
			for i, c := range names {
				if by = append(by, c.name); i < 2 {
					c.name = "(" + c.name + ")::int"
				}
				list = append(list, c.name)
			}
			sql = fmt.Sprintf("select %d + row_number() over (order by %s), %s from (%s) q", m.nextID, strings.Join(by, ", "), strings.Join(list, ", "), inner)
		}
		ret, out := returning(nil)
		return "insert into " + t.alias + " as " + name + " (" + cols + ") " + sql + ret, out
	case kind < 11:
		from, match := "", ""
		var rel *sqlRel
		if m.n(3) > 0 {
			if from, match, rel = one(); rel != nil {
				s.rels = append(s.rels, *rel)
				from = " from " + from
			}
		}
		sql := "update " + t.alias + " " + name + set(s) + from + where(match)
		if rel == nil && m.rare(15) {
			f, inner := q.from(s, 1)
			sql = "update " + t.alias + " " + name + " set (" + value + ", k) = (select (" + q.aggregate(sqlInt, inner, 0) + ")::int, (" + q.aggregate(sqlInt, inner, 0) + ")::int" + f + q.where(inner, 1) + ")" + where("")
		}
		ret, out := returning(rel)
		return sql + ret, out
	case kind < 17:
		if m.n(2) == 0 { // any join: only the rows of t are returned
			f, inner := q.from(nil, 1)
			full := &sqlScope{rels: append(slices.Clone(s.rels), inner.rels...)}
			conds := []string{name + ".k = " + first(q.column(sqlInt, &sqlScope{rels: inner.rels}), "1")}
			for range m.n(3) {
				conds = append(conds, q.pred(full, 1))
			}
			if alone {
				return "delete from " + t.alias + " " + name + " using" + strings.TrimPrefix(f, " from") + " where " + strings.Join(conds, " and ") + " returning " + name + ".*", nil
			}
			ret, out := returning(nil)
			return "delete from " + t.alias + " " + name + " using" + strings.TrimPrefix(f, " from") + " where " + strings.Join(conds, " and ") + ret, out
		}
		from, match := "", ""
		var rel *sqlRel
		if m.n(3) > 0 {
			from, match, rel = one()
			s.rels = append(s.rels, *rel)
			from = " using " + from
		}
		sql := "delete from " + t.alias + " " + name + from + where(match)
		ret, out := returning(rel)
		return sql + ret, out
	}
	from, match, rel := one()
	s.rels = append(s.rels, *rel)
	if m.rare(25) {
		match += " and " + q.pred(s, 0)
	}
	sql := "merge into " + t.alias + " " + name + " using " + from + " on " + match
	when := func(clause, do string) {
		sql += " when " + clause + " then " + do
	}
	if m.n(2) == 1 {
		when("matched and "+q.pred(s, 1), m.pick("delete", "do nothing", "delete"))
	}
	when("matched", "update"+set(s))
	source := &sqlScope{rels: s.rels[1:]}
	if m.n(2) == 1 {
		m.nextID += 10000
		// The first column of the source is unique: with an id twice the order of window
		// functions is not determined.
		when("not matched and "+q.pred(source, 1), fmt.Sprintf("insert (id, k, %s) values (coalesce(%s.%s, -99) + %d, (%s)::int, 7)", value, rel.alias, rel.cols[0].name, m.nextID, q.expr(sqlInt, source, 1)))
	}
	target := &sqlScope{rels: s.rels[:1]}
	switch m.n(4) {
	case 2:
		when("not matched by source and "+q.pred(target, 1), "delete")
	case 3:
		when("not matched by source", "update"+set(target))
	}
	if alone {
		return sql + m.pick("", " returning merge_action(), "+name+".*", " returning merge_action(), old.*, new.*", " returning "+name+".*, "+rel.alias+".*"), nil
	}
	ret, out := returning(nil)
	return sql + ret, out
}

func first(s, or string) string {
	if s == "" {
		return or
	}
	return s
}

// changes is WITH queries that change different tables, and a statement that reads what
// they return.
func (m *layoutMaker) changes() string {
	q := m.maker()
	q.budget = 6
	n := 1 + m.n(2)
	main := m.n(4)
	total := n
	if main == 3 {
		total++
	}
	targets := make([]*layoutTable, total)
	for i := range targets {
		q.targets = append(q.targets, "") // more than one: none is read
		targets[i] = m.target(q)
	}
	with := ""
	for i := range n {
		sql, cols := m.change(q, targets[i], false)
		name := "w" + strconv.Itoa(i+1)
		with += map[bool]string{true: "with ", false: ", "}[i == 0] + name + " as (" + sql + ")"
		if len(cols) > 0 {
			q.with = append(q.with, sqlRel{name, cols})
		}
	}
	with += " "
	if len(q.with) == 0 {
		return with + "select 1"
	}
	w := q.with[len(q.with)-1]
	switch main {
	case 0:
		return with + "select * from " + w.alias
	case 1:
		s := &sqlScope{rels: []sqlRel{{w.alias, w.cols}}}
		return with + "select k, " + m.richAggregate(q, s) + " from " + w.alias + " group by k"
	case 2:
		o := &sqlScope{rels: []sqlRel{{w.alias, w.cols}}}
		var others []*layoutTable
		if others = m.readable(q); len(others) == 0 {
			others = m.tables[3:]
		}
		t := others[m.n(len(others))]
		x := q.alias()
		o.rels = append(o.rels, sqlRel{x, t.cols})
		return with + "select " + w.alias + ".*, " + q.expr(sqlInt, o, 1) + " from " + w.alias + m.pick(" join ", " left join ", " full join ") + t.alias + " " + x + " on " + x + ".k = " + w.alias + ".k"
	}
	t := targets[n]
	value := t.cols[2].name
	switch m.n(3) {
	case 0:
		m.nextID += 10000
		return with + fmt.Sprintf("insert into %s (id, k, %s) select id + %d, k, v from %s returning *", t.alias, value, m.nextID, w.alias)
	case 1:
		return with + "delete from " + t.alias + " z where z.k in (select k from " + w.alias + ") returning *"
	}
	return with + "update " + t.alias + " z set " + value + " = x.n from (select k, count(*) as n from " + w.alias + " group by k) x where x.k = z.k returning z.*, x.n"
}
