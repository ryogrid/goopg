package testport

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestPort_RandomJoins compares joins of tables that are large enough for parallel
// plans with the default costs: local, partitioned in several ways and foreign tables,
// joined by all kinds of outer joins together with sublinks, as queries and as
// sources of MERGE, UPDATE and DELETE.
// GOOPG_RANDOM_JOINS=<first seed>:<number> runs other ones.
func TestPort_RandomJoins(t *testing.T) {
	compareRandomScripts(t, "GOOPG_RANDOM_JOINS", 12, newJoinMaker)
}

// joinMaker makes w.l1 to w.l3, large, and w.s1, w.s2 and w.f, small. All have the
// same columns.
type joinMaker struct {
	*choices
	sql   randomChanges
	names int
}

const joinColumns = "id int, a int, b int, c bigint, t text, pad text"

func (m *joinMaker) script() *randomChanges { return &m.sql }
func (m *joinMaker) inTransaction() bool    { return false }

func (m *joinMaker) pick(from ...string) string { return from[m.n(len(from))] }

func newJoinMaker(c *choices) scriptMaker {
	m := &joinMaker{choices: c}
	const patient = "set statement_timeout = '60s'"
	fill := func(s string, args ...any) { m.sql.fill = append(m.sql.fill, fmt.Sprintf(s, args...)) }
	fill(patient)
	fill("set search_path = w")
	for i, name := range []string{"l1", "l2", "l3", "s1", "s2", "f"} {
		rows, pad := 9000, 1700
		if i > 2 {
			rows, pad = []int{40, 400, 1500, 0}[m.n(4)], 10
		}
		kind := m.n(5)
		if i > 2 {
			kind = max(m.n(6), 4) // most are plain
		}
		foreign := name == "f"
		bounds := []string{"default"}
		switch {
		case foreign:
			at := m.n(3)
			m.sql.shards[at] = append(m.sql.shards[at], fmt.Sprintf("create table w.f (%s)", joinColumns))
			m.sql.remote[at] = append(m.sql.remote[at], "f")
			fill("create foreign table w.f (%s) server s%d options (schema_name 'w')", joinColumns, at+1)
		case kind < 2:
			fill("create table w.%s (%s) partition by range (id)", name, joinColumns)
			bounds = []string{"for values from (minvalue) to (3000)", "for values from (3000) to (6000)", "for values from (6000) to (maxvalue)", "default"}
		case kind == 2:
			fill("create table w.%s (%s) partition by hash (a)", name, joinColumns)
			bounds = []string{"for values with (modulus 3, remainder 0)", "for values with (modulus 3, remainder 1)", "for values with (modulus 3, remainder 2)"}
		case kind == 3:
			fill("create table w.%s (%s) partition by list (b)", name, joinColumns)
			bounds = []string{"for values in (1, 2, 3, null)", "default"}
		default:
			fill("create table w.%s (%s)", name, joinColumns)
			bounds = nil
		}
		if !foreign {
			for j, bound := range bounds {
				fill("create table w.%s_%d partition of w.%s %s", name, j, name, bound)
			}
			for j := range m.n(4) {
				fill("create index on w.%s %s", name, m.pick("(id)", "(a)", "(b, id)", "(a, b)", "(c)", "(t, a)")+strings.Repeat(" ", j))
			}
		}
		fill("insert into w.%s select i, nullif(i %% %d, 7), nullif(i %% %d, 4), i / 3, 't' || i %% %d, repeat('x', %d) from generate_series(1, %d) i",
			name, []int{3000, 1200}[m.n(2)], []int{40, 300}[m.n(2)], []int{900, 60}[m.n(2)], pad, rows)
		m.sql.tables = append(m.sql.tables, fmt.Sprintf("select count(*), sum(hashtext(row(id, a, b, c, t)::text)::bigint) from w.%s", name))
		if m.n(6) > 0 {
			fill("analyze w.%s", name)
		}
	}
	m.sql.coordinator = []string{patient, "set search_path = w"}
	return m
}

func (m *joinMaker) name() string { m.names++; return fmt.Sprintf("r%d", m.names) }

func (m *joinMaker) table() string {
	return m.pick("l1", "l2", "l3", "l1", "s1", "s2", "s1", "f")
}

func (m *joinMaker) of(rels []string) string { return rels[m.n(len(rels))] }

// item is a FROM item with its alias.
func (m *joinMaker) item(depth int) (string, []string) {
	x, y := m.name(), m.name()
	kind := m.n(20)
	if depth > 1 {
		kind = 0
	}
	switch kind {
	case 13, 14:
		return fmt.Sprintf("(select %s.a, %s.b, max(%s.c) as c, min(%s.id) as id, max(%s.t) as t from %s %s%s group by %s.a, %s.b) %s", y, y, y, y, y, m.table(), y, m.where([]string{y}, depth+1), y, y, x), []string{x}
	case 15:
		return fmt.Sprintf("(select distinct %s.a, %s.b, %s.c, %s.a as id, %s.t from %s %s%s) %s", y, y, y, y, y, m.table(), y, m.where([]string{y}, depth+1), x), []string{x}
	case 16, 17:
		from, rels := m.tree(1+m.n(2), depth+1)
		l, r := m.of(rels), m.of(rels)
		c := m.pick(l+".c", "coalesce("+r+".c, 1)", "5::bigint")
		return fmt.Sprintf("(select %s.a, %s.b, %s as c, %s.id, %s.t from %s%s) %s", l, r, c, l, r, from, m.where(rels, depth+1), x), []string{x}
	case 18:
		return fmt.Sprintf("(select a, b, c, id, t from %s union all select b, a, c, id, t from %s) %s", m.table(), m.table(), x), []string{x}
	case 19:
		return "(values (1, 2, 300::bigint, 400, 't1'), (5, null, null, 6000, 't2'), (null, 3, 7, 8, null)) " + x + "(a, b, c, id, t)", []string{x}
	}
	return m.table() + " " + x, []string{x}
}

// equal is a join condition that does not give too many rows.
func (m *joinMaker) equal(l, r []string) string {
	x, y := m.of(l), m.of(r)
	switch m.n(10) {
	case 6:
		return x + ".a = " + y + ".id"
	case 7:
		return x + ".id = " + y + ".c"
	case 8:
		return x + ".a = " + y + ".a and " + x + ".b = " + y + ".b"
	case 9:
		return x + ".t = " + y + ".t and " + x + ".a = " + y + ".a"
	}
	return x + ".id = " + y + ".id"
}

func (m *joinMaker) one(rels []string) string {
	x := m.of(rels)
	c := x + "." + m.pick("id", "a", "b", "c")
	switch m.n(9) {
	case 0:
		return c + " is not null"
	case 1:
		return c + " is null"
	case 2:
		return fmt.Sprintf("%s > %d", c, m.n(3000))
	case 3:
		return fmt.Sprintf("%s < %d", c, m.n(3000))
	case 4:
		return x + ".t <> 't3'"
	case 5:
		return "coalesce(" + c + ", 4) < 900"
	case 6:
		return c + " in (1, 3, 5, 700, 900, 1100)"
	case 7:
		return fmt.Sprintf("%s = %d", c, m.n(40))
	}
	return x + ".id between 2900 and 6100"
}

func (m *joinMaker) sublink(rels []string, depth int) string {
	from, inner := m.tree(1+m.n(4)/3, depth+1)
	not := m.pick("", "", "not ")
	if m.n(5) < 3 {
		conds := []string{m.equal(inner, rels)}
		if m.rare(30) {
			conds = append(conds, m.one(inner))
		}
		if m.rare(12) {
			conds = append(conds, m.of(inner)+".b <> "+m.of(rels)+".a")
		}
		if m.rare(10) && depth < 1 {
			conds = append(conds, m.sublink(inner, depth+1))
		}
		return not + "exists (select 1 from " + from + " where " + strings.Join(conds, " and ") + ")"
	}
	y := m.of(inner)
	var conds []string
	if m.rare(20) {
		conds = append(conds, m.equal(inner, rels))
	}
	if m.rare(40) {
		conds = append(conds, m.one(inner))
	}
	c := m.pick("id", "a", "c")
	if not != "" {
		conds = append(conds, y+"."+c+" is not null")
	}
	where := ""
	if len(conds) > 0 {
		where = " where " + strings.Join(conds, " and ")
	}
	return m.of(rels) + "." + m.pick("id", "a") + " " + not + "in (select " + y + "." + c + " from " + from + where + ")"
}

func (m *joinMaker) where(rels []string, depth int) string {
	var conds []string
	if m.n(2) == 1 {
		conds = append(conds, m.one(rels))
	}
	for range 2 {
		if depth < 2 && m.rare(35) {
			conds = append(conds, m.sublink(rels, depth))
		}
	}
	if len(conds) == 0 {
		return ""
	}
	if len(conds) > 1 && m.rare(12) {
		return " where (" + strings.Join(conds, " or ") + ")"
	}
	return " where " + strings.Join(conds, " and ")
}

// tree is a join of n items.
func (m *joinMaker) tree(n, depth int) (string, []string) {
	if n == 1 {
		return m.item(depth)
	}
	left := n - 1
	if m.rare(35) {
		left = 1 + m.n(n-1)
	}
	l, lrels := m.tree(left, depth)
	r, rrels := m.tree(n-left, depth)
	if n-left > 1 {
		r = "(" + r + ")"
	}
	join := m.pick("join", "join", "left join", "left join", "right join", "full join")
	on := []string{m.equal(lrels, rrels)}
	if m.rare(25) {
		on = append(on, m.one(slices.Concat(lrels, rrels)))
	}
	if join != "full join" && depth < 2 && m.rare(12) {
		side := slices.Concat(lrels, rrels)
		switch join {
		case "left join":
			side = rrels
		case "right join":
			side = lrels
		}
		on = append(on, m.sublink(side, depth+1))
	}
	return l + " " + join + " " + r + " on " + strings.Join(on, " and "), slices.Concat(lrels, rrels)
}

func (m *joinMaker) step(c *choices) string {
	m.choices, m.names = c, 0
	switch kind := c.n(100); {
	case kind < 12:
		return "set enable_" + m.pick("hashjoin", "mergejoin", "nestloop", "memoize", "material", "hashagg", "sort", "seqscan", "parallel_hash",
			"partitionwise_join", "partitionwise_aggregate") + " = " + m.pick("on", "off", "on")
	case kind < 22:
		return m.change()
	case kind < 28:
		return m.merge()
	}
	from, rels := m.tree([]int{2, 2, 3, 3, 4, 1}[c.n(6)], 0)
	from += m.where(rels, 0)
	var cols []string
	for _, x := range rels {
		for _, col := range []string{"id", "a", "b", "c", "t"} {
			cols = append(cols, x+"."+col)
		}
	}
	some := func() (out []string) {
		for range 2 + m.n(2) {
			if col := m.of(cols); !slices.Contains(out, col) {
				out = append(out, col)
			}
		}
		return out
	}
	order := func(n int) string {
		var by []string
		for i := range n {
			by = append(by, fmt.Sprint(i+1)+m.pick("", " desc", " nulls first"))
		}
		return " order by " + strings.Join(by, ", ")
	}
	switch m.n(6) {
	case 4:
		by := some()
		return "select " + strings.Join(by, ", ") + ", count(*), max(" + m.of(cols) + ") from " + from + " group by " + strings.Join(by, ", ") + order(len(by)) + " limit 40" + orderedRows
	case 5:
		by := some()
		return "select " + m.pick("", "distinct ") + strings.Join(by, ", ") + " from " + from + order(len(by)) + " limit 25" + orderedRows
	}
	return "select count(*), sum(hashtext(row(" + strings.Join(cols, ", ") + ")::text)::bigint) from " + from
}

// counted is a change whose RETURNING list is one row.
func counted(sql string) string {
	return "with r as (" + sql + " returning t.id, t.a, t.b, t.c) select count(*), sum(hashtext(row(r.*)::text)::bigint) from r"
}

// source is a subquery s with one row for each id.
func (m *joinMaker) source() string {
	from, rels := m.tree(2+m.n(2), 0)
	x, y := m.of(rels), m.of(rels)
	return "(select " + x + ".id, max(" + y + ".a) as a, count(*) as n from " + from + m.where(rels, 0) + " group by " + x + ".id) s"
}

func (m *joinMaker) change() string {
	t := m.table()
	if m.n(2) == 0 {
		return counted("delete from " + t + " t using " + m.source() + " where t.id = s.id and t.id % 11 = " + fmt.Sprint(m.n(11)))
	}
	return counted("update " + t + " t set " + m.pick("a = s.a", "b = s.n % 50", "c = t.c + s.n", "b = null") + " from " + m.source() + " where t.id = s.id and t.id % 11 = " + fmt.Sprint(m.n(11)))
}

func (m *joinMaker) merge() string {
	sql := "merge into " + m.pick("l1", "l2", "l3", "s1", "s2") + " t using " + m.source() + " on t.id = s.id and s.id % 11 < 3"
	sql += " when matched and s.n > 1 then update set c = s.n"
	sql += m.pick("", " when matched then delete", " when matched then update set a = s.a")
	sql += m.pick("", " when not matched and s.id > 8000 then insert (id, a, t) values (s.id + 9000, s.a, 'new')")
	return sql + m.pick("", " when not matched by source and t.id % 501 = 3 then delete", " when not matched by source and t.id % 501 = 4 then update set b = 1")
}
