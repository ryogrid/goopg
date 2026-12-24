package testport

import (
	"fmt"
	"testing"
)

// A column of a domain is read after a restart as the type below the domain.
// Of a type that the loader did not know, it made text, and could not decode
// the rows. The results are those of PostgreSQL 18.3.
func TestPort_DomainBaseTypesRestart(t *testing.T) {
	c := userTypeCluster(t, "domain_base")
	var steps, wants [][2]string
	for i, v := range [][3]string{
		{"date", "2020-01-02", "2020-01-02"},
		{"timetz", "10:00+02", "10:00:00+02"},
		{"timestamp(0)", "2020-01-02 10:00:00.7", "2020-01-02 10:00:01"},
		{"money", "1.50", "$1.50"},
		{`"char"`, "a", "a"},
		{"char", "a", "a"},
		{"char(3)", "abc", "abc"},
		{"uuid", "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000001"},
		{"point", "(1,2)", "(1,2)"},
		{"regclass", "pg_class", "pg_class"},
		{"date[]", "{2020-01-02}", "{2020-01-02}"},
		{"macaddr", "08:00:2b:01:02:03", "08:00:2b:01:02:03"},
	} {
		steps = append(steps, [2]string{fmt.Sprintf(`create domain m%d as %s; create table t%[1]d (a m%[1]d); insert into t%[1]d values ('%[3]s')`, i, v[0], v[1]), ""})
		wants = append(wants, [2]string{fmt.Sprintf(`select a from t%d`, i), v[2]})
	}
	userTypeSteps(t, c, append(steps, [][2]string{
		{`create schema a; create schema b; create domain a.d as int check (value > 0); create domain b.d as text check (value <> 'x')`, ""},
		{`create domain ab as a.d; create domain bb as b.d; create domain ba as b.d[]; create table t (a ab, b bb, c ba)`, ""},
		{`create type rd as range (subtype = date); create table r (a rd); insert into r values ('[2020-01-02,)')`, ""},
	}...))
	wants = append(wants, [][2]string{
		{`select typbasetype::regtype from pg_type where typname in ('ab', 'bb', 'ba', 'm4', 'm5') order by typname`,
			"a.d\nb.d[]\nb.d\n\"char\"\ncharacter"},
		{`select a from r`, "[2020-01-02,)"},
	}...)
	userTypeRestarts(t, c, func(when string) {
		userTypeWant(t, c, when, wants)
		userTypeSteps(t, c, [][2]string{
			{`insert into t (a) values (-1)`, `value for domain ab violates check constraint "d_check"`},
			{`insert into t (b) values ('x')`, `value for domain bb violates check constraint "d_check"`},
			{`insert into t (c) values ('{y,x}')`, `value for domain b.d violates check constraint "d_check"`},
			{`insert into t0 values ('no date')`, `invalid input syntax for type date`},
			{`insert into r values ('[no date,)')`, `invalid input syntax for type date`},
		})
	})
}
