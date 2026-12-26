package testport

import (
	"fmt"
	"math/rand"
	"slices"
	"strconv"
	"strings"
)

// Random scripts for TestPort_PostgresFdwRandomChanges: a table w.t partitioned
// over servers and statements that change it.

// changeScript is the choices for the tables and for each statement, so that a
// statement can be taken out alone.
type changeScript struct {
	setup []int
	steps [][]int
	maker func(*choices) scriptMaker
}

// scriptMaker makes the SQL of a script from choices.
type scriptMaker interface {
	step(*choices) string
	script() *randomChanges
	inTransaction() bool
}

func (m *changeMaker) script() *randomChanges { return &m.sql }
func (m *changeMaker) inTransaction() bool    { return m.open }

func newChangeScript(seed int64, maker func(*choices) scriptMaker) changeScript {
	rng := rand.New(rand.NewSource(seed))
	c := &choices{rng: rng}
	n := 5 + rng.Intn(16)
	m := maker(c)
	s := changeScript{setup: c.made, maker: maker}
	for range n {
		c := &choices{rng: rng}
		m.step(c)
		s.steps = append(s.steps, c.made)
	}
	return s
}

// randomChanges is a script as SQL.
type randomChanges struct {
	fill        []string    // on the coordinator; the shards are analyzed after it
	coordinator []string    // before the statements
	shards      [3][]string // on each shard
	steps       []string
	tables      []string // queries of what the statements can have changed
	parts       []string // the leaves of w.t
	remote      [3][]string
}

func (s changeScript) render() randomChanges {
	m := s.maker(&choices{replay: s.setup})
	sql := m.script()
	for _, made := range s.steps {
		sql.steps = append(sql.steps, m.step(&choices{replay: made}))
	}
	if m.inTransaction() {
		sql.steps = append(sql.steps, "commit")
	}
	return *sql
}

type changePart struct {
	name, bound string
	foreign     bool
	leaf        bool
	detached    bool
}

// changeMaker has the state that the statements depend on.
type changeMaker struct {
	*choices
	sql      randomChanges
	key      string // partition key
	keyed    bool   // the tables of the shards have a primary key
	parts    []*changePart
	open     bool // in a transaction
	saved    []string
	prepared []string // the EXECUTE of each
	x        []string // the type of the column x, and values
	nextID   int
}

// changeTypes are the types of the column x, with values whose texts depend on
// settings or need quotes.
var changeTypes = [][]string{
	{"date", "'2024-02-29'", "'0044-03-15 BC'", "'infinity'", "'2023-12-31'"},
	{"timestamptz", "'2024-02-29 12:00:00.123456+09'", "'2024-02-29 03:00:00.123456+00'", "'-infinity'", "'1999-12-31 23:59:59-08'"},
	{"float8", "0.1", "'NaN'", "'-Infinity'", "1e-300", "123456789012345.67"},
	{"float4", "0.1", "'-0'", "3.4e38", "16777217"},
	{"int[]", "'{1,2}'", "'{}'", "'{NULL,3}'", "'[0:1]={1,2}'"},
	{"text[]", "'{\"a,b\",\"NULL\",NULL,\"\\\"\"}'", "'{\"\"}'", "'{{a,b},{c,d}}'"},
	{"jsonb", "'{\"b\": 1, \"a\": [null, \"x\\\"\"]}'", "'null'", "'1.50'"},
	{"bytea", "'\\x00ff27'", "''", "'\\x5c5c'"},
	{"interval", "'1 mon -1 day 02:03:04.5'", "'-1 sec'", "'1 day'", "'24:00'"},
	{"char(4)", "'a'", "'a  b'", "''"},
	{"boolean", "true", "false"},
	{"varchar(5)", "'it''s'", "E'\\\\'", "' x '", "E'a\\tb'"},
	{"numeric", "1.10", "1.1", "'NaN'", "123456789012345678901234567890.123"},
	{"int4range", "'[1,5]'", "'empty'", "'(,3)'"},
	{"inet", "'10.0.0.1/8'", "'10.0.0.1'", "'::1'"},
}

const changeColumns = "id int not null, k int, v int default 5, s text default 'd', n numeric(6,2)"

var changeScope = []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"v", sqlInt}, {"s", sqlText}, {"n", sqlInt}}

func newChangeMaker(c *choices) scriptMaker {
	m := &changeMaker{choices: c, nextID: 100}
	m.sql.tables = []string{"select tableoid::regclass, * from w.t", "select * from w.log"}
	add := func(s string) { m.sql.coordinator = append(m.sql.coordinator, s) }
	columns := changeColumns
	m.x = changeTypes[c.n(len(changeTypes))]
	columns += ", x " + m.x[0]
	if c.n(3) == 2 {
		columns += ", g int generated always as (v * 2) stored"
	}
	for i := range 3 {
		for _, o := range []string{"batch_size", "async_capable", "parallel_commit", "parallel_abort", "use_remote_estimate", "fetch_size"} {
			v := "false"
			switch o {
			case "batch_size":
				v = []string{"1", "100", "2"}[c.n(3)]
			case "fetch_size":
				v = []string{"100", "1"}[c.n(2)]
			default:
				if c.n(3) == 2 {
					v = "true"
				}
			}
			add(fmt.Sprintf("alter server s%d options (set %s '%s')", i+1, o, v))
		}
	}
	for _, name := range []string{"enable_hashjoin", "enable_mergejoin", "enable_nestloop", "enable_partitionwise_join"} {
		if c.rare(15) {
			add("set " + name + " = " + map[bool]string{true: "on", false: "off"}[strings.Contains(name, "wise")])
		}
	}
	add("set plan_cache_mode = " + []string{"force_generic_plan", "auto", "force_custom_plan"}[c.n(3)])
	add("set search_path = w, " + randomKinds[c.n(3)])
	m.keyed = c.n(2) == 0
	keys := []string{"list (k)", "range (k)", "hash (k)", "range (id)", "list (s)", "hash (id)"}
	m.key = keys[c.n(len(keys))]
	add("create table w.t (" + columns + ") partition by " + m.key)
	m.partitions("t", m.key, columns, true)
	add("create table w.log (tab text, op text, row_old text, row_new text)")
	add(`create function w.note() returns trigger language plpgsql as $$ begin
  if tg_level = 'STATEMENT' then insert into w.log values (tg_table_name, tg_when || ' ' || tg_op); return null; end if;
  if tg_op = 'DELETE' then insert into w.log values (tg_table_name, tg_when || ' ' || tg_op, old::text); return old; end if;
  if tg_op = 'INSERT' then insert into w.log values (tg_table_name, tg_when || ' ' || tg_op, null, new::text); return new; end if;
  insert into w.log values (tg_table_name, tg_when || ' ' || tg_op, old::text, new::text); return new; end $$`)
	add(`create function w.change() returns trigger language plpgsql as $$ begin
  if new.v = 4 then return null; end if;
  new.v := new.v + 100; return new; end $$`)
	add("create view w.tv as select id, k, v, s, n + 1 as m from w.t where v is distinct from 3" + []string{"", " with check option"}[c.n(2)])
	add("set timezone = " + []string{"'UTC'", "'Asia/Tokyo'"}[c.n(2)])
	add("set datestyle = " + []string{"'ISO, MDY'", "'SQL, DMY'"}[c.n(2)])
	m.fill(add)
	for i := range c.n(3) {
		m.trigger(i, add)
	}
	return m
}

// partitions makes those of a table by its key.
func (m *changeMaker) partitions(parent, key, columns string, sub bool) {
	var bounds []string
	kind, _, _ := strings.Cut(key, " ")
	switch key {
	case "list (k)":
		bounds = []string{"in (0, 1)", "in (2, 3)", "in (4, null)"}
	case "list (s)":
		bounds = []string{"in ('a', 'b')", "in ('c', null)", "in ('d', '')"}
	case "range (k)":
		bounds = []string{"from (minvalue) to (2)", "from (2) to (4)", "from (4) to (maxvalue)"}
	case "range (id)":
		bounds = []string{"from (minvalue) to (5)", "from (5) to (100)", "from (100) to (maxvalue)"}
	}
	if kind == "hash" {
		n := 3
		if !sub {
			n = 2
		}
		for i := range n {
			bounds = append(bounds, fmt.Sprintf("with (modulus %d, remainder %d)", n, i))
		}
	}
	if kind != "hash" && m.n(3) < 2 {
		bounds = append(bounds, "default")
	}
	for i, b := range bounds {
		if b != "default" {
			b = "for values " + b
		}
		p := &changePart{name: parent + strconv.Itoa(i+1), bound: b, leaf: true}
		if sub {
			m.parts = append(m.parts, p)
		}
		how := m.n(10)
		switch {
		case how < 5:
			p.foreign = true
			m.foreign(p, parent, columns)
		case how < 8 || !sub:
			m.sql.parts = append(m.sql.parts, p.name)
			if m.n(4) == 3 { // the columns in another order, one dropped
				rest, id, k := strings.TrimPrefix(columns, "id int not null, k int, "), "id int not null", "k int"
				m.sql.coordinator = append(m.sql.coordinator, fmt.Sprintf("create table w.%s (gone int, %s, %s, %s)", p.name, k, rest, id),
					"alter table w."+p.name+" drop column gone",
					fmt.Sprintf("alter table w.%s attach partition w.%s %s", parent, p.name, b))
			} else {
				m.sql.coordinator = append(m.sql.coordinator, fmt.Sprintf("create table w.%s partition of w.%s %s", p.name, parent, b))
			}
			if m.keyed {
				m.sql.coordinator = append(m.sql.coordinator, "alter table w."+p.name+" add primary key (id)")
			}
			if m.n(3) == 2 {
				m.sql.coordinator = append(m.sql.coordinator, "alter table w."+p.name+" add check (v <> 66)")
			}
		default:
			p.leaf = false
			keys := slices.DeleteFunc([]string{"hash (id)", "list (s)", "range (k)", "list (k)"}, func(k string) bool { return k == key })
			k := keys[m.n(len(keys))]
			m.sql.coordinator = append(m.sql.coordinator, fmt.Sprintf("create table w.%s partition of w.%s %s partition by %s", p.name, parent, b, k))
			m.partitions(p.name, k, columns, false)
		}
	}
}

func (m *changeMaker) foreign(p *changePart, parent, columns string) {
	at := m.n(3)
	table := columns
	if m.keyed {
		table += ", primary key (id)"
	}
	if m.n(3) == 2 {
		table += ", check (v <> 66)"
	}
	if m.n(4) == 3 { // the columns of the shard in another order
		table = "s text default 'd', " + strings.Replace(table, ", s text default 'd'", "", 1)
	}
	m.sql.shards[at] = append(m.sql.shards[at], fmt.Sprintf("create table w.%s (%s)", p.name, table))
	if m.rare(10) {
		m.sql.shards[at] = append(m.sql.shards[at],
			"create or replace function w.change() returns trigger language plpgsql as $$ begin if new.v = 4 then return null; end if; new.v := new.v + 1000; return new; end $$",
			"create trigger tr before insert or update on w."+p.name+" for each row execute function w.change()")
	}
	m.sql.remote[at] = append(m.sql.remote[at], p.name)
	m.sql.parts = append(m.sql.parts, p.name)
	m.sql.coordinator = append(m.sql.coordinator, fmt.Sprintf("create foreign table w.%s partition of w.%s %s server s%d options (schema_name 'w', table_name '%s')",
		p.name, parent, p.bound, at+1, p.name))
}

func (m *changeMaker) fill(add func(string)) {
	add("insert into w.t (id, k, v, s, n) values (1, 0, 1, 'a', 1), (2, 1, null, 'b', 2.5), (3, 2, 3, 'c', null), (4, 3, 4, 'd', 0), (5, 2, 2, '', 3), " +
		"(6, 1, 1, 'a', 4), (7, 3, 0, 'b', 5), (8, 0, null, 'c', 6.25), (9, 2, 5, 'd', 7), (10, 3, 6, 'a', null)")
}

func (m *changeMaker) trigger(i int, add func(string)) {
	on := m.table()
	event := []string{"insert or update or delete", "insert", "update", "delete", "insert or update"}[m.n(5)]
	if m.rare(20) {
		when := []string{"insert", "update", "delete"}[m.n(3)]
		cond := map[string]string{"insert": "new.v > 2", "update": "old.v is distinct from new.v", "delete": "old.k = 2"}[when]
		if when == "update" && m.n(2) == 1 {
			when = "update of k, s"
		}
		add(fmt.Sprintf("create trigger tr%d %s %s on w.%s for each row when (%s) execute function w.note()", i, []string{"before", "after"}[m.n(2)], when, on, cond))
		return
	}
	switch when := m.n(5); when {
	case 0, 1:
		add(fmt.Sprintf("create trigger tr%d after %s on w.%s for each row execute function w.note()", i, event, on))
	case 2:
		add(fmt.Sprintf("create trigger tr%d %s %s on w.%s for each statement execute function w.note()", i, []string{"before", "after"}[m.n(2)], event, on))
	case 3:
		add(fmt.Sprintf("create trigger tr%d before %s on w.%s for each row execute function w.note()", i, event, on))
	default:
		add(fmt.Sprintf("create trigger tr%d before %s on w.%s for each row execute function w.change()", i, []string{"insert", "update", "insert or update"}[m.n(3)], on))
	}
}

// table is w.t or one of its partitions.
func (m *changeMaker) table() string {
	if m.n(4) < 3 {
		return "t"
	}
	return m.parts[m.n(len(m.parts))].name
}

func (m *changeMaker) id() string {
	if m.rare(25) {
		return strconv.Itoa(1 + m.n(12))
	}
	m.nextID++
	return strconv.Itoa(m.nextID)
}

func (m *changeMaker) keyValue() string {
	if v := m.n(7); v < 6 {
		return strconv.Itoa(v)
	}
	return "null"
}

func (m *changeMaker) textValue() string {
	return []string{"'a'", "'b'", "'c'", "'d'", "''", "null"}[m.n(6)]
}

func (m *changeMaker) xValue() string {
	if v := m.n(len(m.x)); v > 0 {
		return m.x[v]
	}
	return "null"
}

// step is a statement.
func (m *changeMaker) step(c *choices) string {
	m.choices = c
	kind := c.n(112)
	switch {
	case kind >= 108:
		return m.with()
	case kind >= 103:
		return m.view()
	case kind >= 100:
		return m.merge()
	case kind < 14:
		if m.open {
			return m.transaction()
		}
		m.open, m.saved = true, nil
		return "begin" + []string{"", "", " isolation level repeatable read", " isolation level serializable"}[m.n(4)]
	case kind < 22 && m.open:
		return m.transaction()
	case kind < 38:
		return m.insert()
	case kind < 44:
		return m.copy()
	case kind < 64:
		return m.update()
	case kind < 74:
		return m.delete()
	case kind < 77:
		return m.merge()
	case kind < 79:
		return "truncate " + m.table()
	case kind < 84:
		return m.partition()
	case kind < 89:
		return m.prepare()
	case kind < 92:
		return m.cursor()
	case kind < 95:
		return m.move()
	}
	return m.read()
}

func (m *changeMaker) transaction() string {
	end := func(s string) string { m.open, m.saved = false, nil; return s }
	switch kind := m.n(10); {
	case kind < 4:
		name := []string{"a", "b"}[m.n(2)]
		m.saved = append(m.saved, name)
		return "savepoint " + name
	case kind < 7 && len(m.saved) > 0:
		at := m.n(len(m.saved))
		name := m.saved[len(m.saved)-1-at]
		return "rollback to " + name
	case kind < 8 && len(m.saved) > 0:
		return "release " + m.saved[len(m.saved)-1]
	case kind < 9:
		return end("commit")
	}
	return end("rollback")
}

func (m *changeMaker) scope(name string) *sqlScope {
	return &sqlScope{rels: []sqlRel{{name, changeScope}}}
}

func (m *changeMaker) maker() *queryMaker {
	m.nextID++
	return &queryMaker{choices: m.choices, budget: 2, aliases: m.nextID}
}

// returning asks for tableoid if the target is alone: in a join that a shard
// updates, PostgreSQL gives 0.
func (m *changeMaker) returning(name string, alone bool) string {
	switch m.n(6) {
	case 0:
		return ""
	case 5:
		return " returning with (old as was, new as now) was.id, was.k, was.v, now.v, now.s, now.v - was.v, (now.n > was.n)"
	case 1:
		return " returning " + m.maker().expr(sqlInt, m.scope(name), 1) + ", " + name + ".id"
	case 2:
		return " returning " + name + ".id"
	}
	if !alone {
		return " returning " + name + ".*"
	}
	return " returning " + name + ".tableoid::regclass, " + name + ".*"
}

func (m *changeMaker) insert() string {
	target, conflict := "t", ""
	if m.n(4) == 3 {
		conflict = " on conflict do nothing"
	}
	if m.rare(20) {
		// From another table, with keys that are not taken.
		m.nextID += 100
		o := baseRels[m.n(3)]
		q := m.maker()
		s := &sqlScope{rels: []sqlRel{{"o", o.cols}}}
		sql := fmt.Sprintf("insert into %s (id, k, v, s) select o.id + %d, %s, %s, %s from %s o", target, m.nextID, q.expr(sqlInt, s, 0), q.expr(sqlInt, s, 1), q.expr(sqlText, s, 1), o.alias)
		if m.n(2) == 1 {
			sql += " where " + q.pred(s, 1)
		}
		m.nextID += 20
		return sql + conflict + m.returning(target, true)
	}
	cols := []string{"id", "k", "v", "s", "n"}
	if m.rare(10) {
		m.nextID += 200
		return fmt.Sprintf("insert into t (id, k, v, x) select i, i %% 6, i %% 9, %s from generate_series(%d, %d) i", m.xValue(), m.nextID-199, m.nextID-100+m.n(100)) + conflict + m.returning(target, true)
	}
	if m.n(2) == 1 {
		cols = append(cols, "x")
	}
	if m.n(3) == 2 {
		cols = append(cols[:1:1], cols[1+m.n(4):]...)
	}
	rows := make([]string, 1+m.n(5))
	for i := range rows {
		vals := make([]string, len(cols))
		for j, c := range cols {
			switch c {
			case "id":
				vals[j] = m.id()
			case "k":
				vals[j] = m.keyValue()
			case "s":
				vals[j] = m.textValue()
			case "x":
				vals[j] = m.xValue()
			default:
				vals[j] = strconv.Itoa(m.n(8))
				if m.rare(4) {
					vals[j] = "66"
				}
			}
			if c != "id" && m.rare(10) {
				vals[j] = "default"
			}
			if m.rare(2) {
				vals[j] = []string{"1 / 0", "'x1'::int", "null"}[m.n(3)]
				if c == "s" || c == "x" {
					vals[j] = "null"
				}
			}
		}
		rows[i] = "(" + strings.Join(vals, ", ") + ")"
	}
	return fmt.Sprintf("insert into %s (%s) values %s", target, strings.Join(cols, ", "), strings.Join(rows, ", ")) + conflict + m.returning(target, true)
}

func (m *changeMaker) copy() string {
	where := ""
	if m.rare(20) {
		where = " where v <> 3"
	}
	var rows []string
	for range 1 + m.n(6) {
		v := strconv.Itoa(m.n(8))
		if m.rare(5) {
			v = []string{"66", "x", ""}[m.n(3)]
		}
		rows = append(rows, strings.Join([]string{m.id(), m.keyValue(), v, strings.Trim(m.textValue(), "'")}, ","))
	}
	// Rows in the script would be read as statements if COPY failed.
	return "\\copy t (id, k, v, s) from program 'for i in " + strings.Join(rows, " ") + "; do echo $i; done' with (format csv, null 'null')" + where
}

func (m *changeMaker) set(name string, q *queryMaker, s *sqlScope, on string) string {
	var set []string
	if on == "t" || m.key != "list (k)" && m.key != "range (k)" && m.key != "hash (k)" {
		if m.n(3) == 2 {
			set = append(set, "k = "+[]string{name + ".k + 1", "2", "(" + name + ".k + 1) % 4", "null", q.expr(sqlInt, s, 1)}[m.n(5)])
		}
	}
	if on == "t" && m.rare(20) {
		set = append(set, "s = "+q.expr(sqlText, s, 1))
	}
	if len(set) == 0 || m.n(2) == 1 {
		set = append(set, "v = "+q.expr(sqlInt, s, 1+m.n(2)))
	}
	if m.rare(20) {
		set = append(set, "x = "+m.xValue())
	}
	if m.rare(4) {
		set = append(set, "n = 1 / ("+name+".id - 5)")
	}
	if m.rare(4) {
		set = append(set, "id = "+name+".id + 1000")
	}
	return " set " + strings.Join(set, ", ")
}

// source is a second table with at most one row for each row of name.
func (m *changeMaker) source(name string, q *queryMaker, s *sqlScope) (from, match string) {
	switch kind := m.n(8); {
	case kind < 5:
		return "", ""
	case kind < 7:
		o := baseRels[m.n(3)]
		s.rels = append(s.rels, sqlRel{"o", o.cols})
		return o.alias + " o", name + ".id = o.id"
	}
	from, inner := q.from(nil, 1)
	from = "(select (" + q.expr(sqlInt, inner, 0) + ")::int as k, " + q.aggregate(sqlInt, inner, 0) + " as m, " + q.aggregate(sqlText, inner, 0) + " as u" + from + " group by 1) o"
	s.rels = append(s.rels, sqlRel{"o", []sqlColumn{{"k", sqlInt}, {"m", sqlInt}, {"u", sqlText}}})
	return from, name + ".k = o.k"
}

func (m *changeMaker) where(q *queryMaker, s *sqlScope, name, match string) string {
	var conds []string
	if match != "" {
		conds = append(conds, match)
	}
	switch m.n(6) {
	case 0:
	case 1, 2:
		conds = append(conds, name+".k = "+strconv.Itoa(m.n(5)))
	case 3:
		conds = append(conds, fmt.Sprintf("%s.id in (%d, %d, %d)", name, 1+m.n(10), 1+m.n(10), 101+m.n(10)))
	default:
		conds = append(conds, q.pred(s, 1+m.n(2)))
	}
	if m.rare(15) {
		conds = append(conds, name+".x"+[]string{" = ", " is distinct from ", " >= "}[m.n(3)]+m.xValue())
	}
	if len(conds) == 0 {
		return ""
	}
	return " where " + strings.Join(conds, " and ")
}

// changed is w.t or, for changes that keep the keys, a partition.
func (m *changeMaker) changed() string {
	if t := m.table(); m.n(2) == 1 {
		return t
	}
	return "t"
}

func (m *changeMaker) update() string {
	q, s, on := m.maker(), m.scope("x"), m.changed()
	from, match := m.source("x", q, s)
	sql := "update " + on + " x" + m.set("x", q, s, on)
	if from != "" {
		sql += " from " + from
	}
	return sql + m.where(q, s, "x", match) + m.returning("x", from == "")
}

func (m *changeMaker) delete() string {
	q, s, on := m.maker(), m.scope("x"), m.changed()
	from, match := m.source("x", q, s)
	sql := "delete from " + on + " x"
	if from != "" {
		sql += " using " + from
	}
	return sql + m.where(q, s, "x", match) + m.returning("x", from == "")
}

func (m *changeMaker) merge() string {
	q, on := m.maker(), m.changed()
	o := baseRels[m.n(3)]
	s := &sqlScope{rels: []sqlRel{{"x", changeScope}, {"o", o.cols}}}
	sql := "merge into " + on + " x using " + o.alias + " o on x.id = o.id"
	if m.n(2) == 1 {
		sql += " when matched and " + q.pred(s, 0) + " then delete"
	}
	if m.n(4) > 0 {
		sql += " when matched then update" + m.set("x", q, s, on)
	}
	if on == "t" && m.n(2) == 1 || !strings.Contains(sql, " when ") {
		sql += " when not matched then insert (id, k, v) values (o.id, o.k, 1)"
	}
	switch m.n(5) {
	case 0:
		sql += " when not matched by source and x.k = " + strconv.Itoa(m.n(5)) + " then delete"
	case 1:
		sql += " when not matched by source and x.id < 1000 then update set v = -1"
	}
	switch m.n(4) {
	case 0:
		return sql
	case 1:
		return sql + " returning merge_action(), old.v, new.v, x.id"
	}
	return sql + " returning merge_action(), x.*"
}

// view changes w.tv, a view of w.t.
func (m *changeMaker) view() string {
	s := &sqlScope{rels: []sqlRel{{"x", []sqlColumn{{"id", sqlInt}, {"k", sqlInt}, {"v", sqlInt}, {"s", sqlText}}}}}
	q := m.maker()
	where := []string{"x.k = " + strconv.Itoa(m.n(5)), q.pred(s, 1)}[m.n(2)]
	returning := []string{"", " returning x.*", " returning x.id, x.m, old.v, new.v"}[m.n(3)]
	switch m.n(5) {
	case 0:
		return "select x.*, " + q.expr(sqlInt, s, 1) + " from tv x where " + where
	case 1:
		return "delete from tv x where " + where + returning
	case 2:
		return "insert into tv as x (id, k, v, s) values (" + strings.Join([]string{m.id(), m.keyValue(), strconv.Itoa(m.n(6)), m.textValue()}, ", ") + ")" + returning
	case 3:
		return "update tv x set k = " + m.keyValue() + " where " + where + returning
	}
	return "update tv x set v = " + q.expr(sqlInt, s, 1) + " where " + where + returning
}

// with joins the rows that a change returns, or copies out what a query reads.
func (m *changeMaker) with() string {
	q, s := m.maker(), m.scope("x")
	switch m.n(4) {
	case 0:
		return "\\copy (select id, k, v, s, n, x from t x" + m.where(q, s, "x", "") + ") to stdout with (format csv, header)"
	case 1:
		return "with c as (update t x set v = v + 1" + m.where(q, s, "x", "") + " returning x.id, x.v, old.v as was) select c.*, o.k from c left join " + baseRels[m.n(3)].alias + " o on o.id = c.id"
	case 2:
		return "with c as (insert into t (id, k, v) values (" + m.id() + ", " + m.keyValue() + ", 1), (" + m.id() + ", " + m.keyValue() + ", 2) returning id, k, v) select k, count(*), sum(v) from c group by k"
	}
	return "with recursive c(id, n) as (select x.id, 0 from t x" + m.where(q, s, "x", "") + " union select x.id, c.n + 1 from t x join c on x.k = c.id where c.n < 3) select id, max(n) from c group by id"
}

func (m *changeMaker) partition() string {
	p := m.parts[m.n(len(m.parts))]
	if p.detached = !p.detached; p.detached {
		return "alter table t detach partition " + p.name
	}
	return "alter table t attach partition " + p.name + " " + p.bound
}

func (m *changeMaker) prepare() string {
	if len(m.prepared) == 0 || m.n(2) == 0 {
		name := "p" + strconv.Itoa(len(m.prepared)+1)
		sql := []string{
			"(int, int) as update t set v = $2 where k = $1 returning id, v",
			"(int, int) as update t set k = $2 where id = $1 returning tableoid::regclass, *",
			"(int, int) as delete from t where k = $1 or id = $2 returning id",
			"(int, int) as insert into t (id, k, v) values ($1 + 2000, $2, $1) returning tableoid::regclass, *",
			"(int, int) as select tableoid::regclass, * from t where k = $1 or v = $2",
		}[m.n(5)]
		m.prepared = append(m.prepared, name)
		return "prepare " + name + " " + sql
	}
	return fmt.Sprintf("execute %s (%d, %d)", m.prepared[m.n(len(m.prepared))], m.n(8), m.n(6))
}

func (m *changeMaker) cursor() string {
	// WHERE CURRENT OF works for local tables only.
	var local []string
	for _, p := range m.parts {
		if p.leaf && !p.foreign {
			local = append(local, p.name)
		}
	}
	if len(local) == 0 {
		return m.read()
	}
	m.nextID++
	name, on := "c"+strconv.Itoa(m.nextID), local[m.n(len(local))]
	change := []string{"update " + on + " set v = v + 10", "delete from " + on, "update " + on + " set k = 2"}[m.n(3)]
	begin, end := "begin; ", "; commit"
	if m.open {
		begin, end = "", ""
	}
	return fmt.Sprintf("%sdeclare %s cursor for select id, v from %s where id = %d for update; fetch %s; %s where current of %s%s",
		begin, name, on, 1+m.n(10), name, change, name, end)
}

// move changes the table in WITH.
func (m *changeMaker) move() string {
	q, s := m.maker(), m.scope("x")
	// A shard deletes the rows inserted before it is asked, too.
	return "with d as (delete from t x" + m.where(q, s, "x", "x.id < 1000") + " returning x.*) " + []string{
		"select count(*), sum(id) from d",
		"insert into log select 'moved', d.s, d.id::text, d.v::text from d returning *",
		"insert into t (id, k, v, s, n) select id + 3000, k + 1, v, s, n from d returning tableoid::regclass, id, k",
	}[m.n(3)]
}

func (m *changeMaker) read() string {
	q, s := m.maker(), m.scope("x")
	from, match := m.source("x", q, s)
	if from != "" {
		from = ", " + from
	}
	if m.n(3) == 2 {
		return "select " + q.aggregate(sqlInt, s, 1) + ", count(*) from t x" + from + m.where(q, s, "x", match)
	}
	return "select x.tableoid::regclass, x.*, " + q.expr(sqlInt, s, 1) + " from t x" + from + m.where(q, s, "x", match)
}
