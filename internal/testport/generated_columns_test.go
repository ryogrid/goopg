package testport

import (
	_ "embed"
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

//go:embed testdata/generated_columns.sql
var generatedColumnsScript string

// TestPort_GeneratedColumns: every statement that stores a row computes its
// generated columns, and columns of a domain over an array type keep the value.
func TestPort_GeneratedColumns(t *testing.T) {
	sameAsPG(t, generatedColumnsScript)
}

//go:embed testdata/generated_expressions.txt
var generatedExpressions string

// TestPort_GeneratedExpressions stores each expression of the list (type |
// expression) in a generated column at INSERT
// and UPDATE. The small evaluator that INSERT used to have knew a few of them
// and stored NULL for the others.
func TestPort_GeneratedExpressions(t *testing.T) {
	const columns = "i int, i2 smallint, l bigint, n numeric(12,3), f float8, r real, t text, v varchar(20), c char(6), b bool, d date, ts timestamp, tz timestamptz, tm time, iv interval, u uuid, by bytea, j jsonb, js json, ia int[], ta text[], ir int4range, nr numrange, ip inet, o oid, bt bit(4), vb varbit, na name, mo money, m mood"
	var s strings.Builder
	s.WriteString(`set timezone = 'UTC'; set datestyle = 'ISO, MDY';
create type mood as enum ('sad', 'ok', 'happy');
create domain posint as int check (value > 0);
create domain intarr as int[]; create domain shortt as text check (length(value) < 12); create domain num2 as numeric(8,2);
create table base (id int primary key, ` + columns + `);
insert into base values (1, 7, 3, 10000000000, 12.345, 1.5, 2.25, 'Hello World', 'vchar', 'ch', true, '2024-02-29', '2024-02-29 13:14:15.123456', '2024-02-29 13:14:15+00', '13:14:15', '1 mon 2 days 03:04:05', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', '\xdeadbeef', '{"a": 1, "b": [1,2,{"c": "x"}]}', '{"a": 1, "b": [1,2]}', '{3,1,2}', '{x,NULL,"a b"}', '[1,10)', '[1.5,2.5]', '192.168.1.5/24', '42', B'1010', B'10110', 'nm', '12.34', 'ok');
insert into base values (2, -8, -3, -5, -0.005, -2.5, 0.1, '', ' sp ', '', false, '1999-12-31', '1999-12-31 23:59:59', '1999-12-31 23:59:59+00', '00:00:00', '-1 day', '00000000-0000-0000-0000-000000000000', '\x', '[]', 'null', '{}', '{}', 'empty', '(,5)', '::1', '0', B'0000', B'', '', '-0.5', 'sad');
insert into base (id) values (3);
`)
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(generatedExpressions), "\n") {
		typ, expr, ok := strings.Cut(line, " | ")
		if !ok {
			t.Fatalf("bad line %q", line)
		}
		n++
		fmt.Fprintf(&s, "create table g%d (id int primary key, %s, g %s generated always as (%s) stored);\n", n, columns, typ, expr)
		for id := 1; id <= 3; id++ {
			fmt.Fprintf(&s, "insert into g%d select * from base where id = %d;\n", n, id)
		}
		fmt.Fprintf(&s, "select id, g from g%d order by id;\n", n)
		fmt.Fprintf(&s, "update g%d g set i = b.i, i2 = b.i2, n = b.n, f = b.f, t = b.t, v = b.v, b = b.b, d = b.d, ts = b.ts, j = b.j, ia = b.ia from base b where g.id = 1 and b.id = 2;\n", n)
		fmt.Fprintf(&s, "select id, g from g%d order by id; drop table if exists g%d;\n", n, n)
	}
	sameAsPG(t, s.String(), "--encoding=UTF8", "--locale=C") // normalize() needs UTF8
}

// TestPort_DomainOverArraySurvivesRestart: values and the typmod of the domain.
func TestPort_DomainOverArraySurvivesRestart(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	const want = "1|{1,2}|{1.23,NULL}|{ab}|{5}\n2|{3}|{9.88}|{cd}|{6}\na|a|f\nb|na|f\nc|ta|f\nd|p[]|f"
	for _, n := range []*tapnode.Node{tapnode.NewGoopg(t, repo, "goopg"), tapnode.NewPG(t, repo, "pg")} {
		n.Start()
		n.SafePSQL("postgres", `create domain a as int[]; create domain na as numeric(6,2)[]; create domain ta as varchar(3)[]; create domain p as int check (value > 0);
create table t (id int, a a, b na, c ta, d p[]); insert into t values (1, '{1,2}', '{1.234,NULL}', '{ab}', '{5}')`)
		n.Restart()
		n.Restart()
		n.SafePSQL("postgres", "insert into t values (2, array[3], '{9.876}', '{cd}', '{6}')")
		if got := n.SafePSQL("postgres", "select * from t order by id; select attname, atttypid::regtype, attbyval from pg_attribute where attrelid = 't'::regclass and attnum > 1 order by attnum"); got != want {
			t.Errorf("%s: got\n%s\nwant\n%s", n.Name(), got, want)
		}
		for _, stmt := range []string{"insert into t (d) values ('{-1}')", "insert into t (c) values ('{abcd}')"} {
			if _, err := n.PSQL("postgres", stmt); err == nil {
				t.Errorf("%s: %s was accepted", n.Name(), stmt)
			}
		}
		n.Stop("fast")
	}
}

//go:embed testdata/enum_conditions.sql
var enumConditionsScript string

// TestPort_EnumConditions: UPDATE, DELETE, MERGE, ON CONFLICT and domain checks
// compare enum values by their order, not by their labels.
func TestPort_EnumConditions(t *testing.T) {
	sameAsPG(t, enumConditionsScript)
}

//go:embed testdata/evaluator_values.sql
var evaluatorValuesScript string

// TestPort_EvaluatorValues: the bounds of ranges, DISTINCT in array_agg and
// string_agg, -0, rounding, and numeric sqrt, exp, ln, log and power.
func TestPort_EvaluatorValues(t *testing.T) {
	sameAsPG(t, evaluatorValuesScript)
}
