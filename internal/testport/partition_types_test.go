package testport

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// partitionedBy is a table partitioned by one key of a type. bounds are the
// ends of adjacent ranges or the lists of values, values the keys of its rows.
type partitionedBy struct {
	typ    string
	bounds []string
	values []string
}

const partitionTypesSetup = `
SET timezone = 'UTC';
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
CREATE DOMAIN dint AS int CHECK (value > -1000);
CREATE TYPE pair AS (x int, y text);
CREATE COLLATION ci (provider = icu, locale = 'und-u-ks-level2', deterministic = false);
`

var rangePartitionTypes = []partitionedBy{
	{"int2", []string{"MINVALUE", "0", "10", "MAXVALUE"}, []string{"-5", "0", "9", "10", "32767", "-32768"}},
	{"int4", []string{"-10", "0", "2147483647"}, []string{"-5", "0", "9", "-11", "2147483647"}},
	{"int8", []string{"-10", "0", "3000000000", "MAXVALUE"}, []string{"-5", "0", "2999999999", "3000000000", "-9223372036854775808"}},
	{"numeric", []string{"1.2", "1.5", "10", "100"}, []string{"1.2", "1.3", "1.5", "9.99", "10.0", "1.1", "NaN", "Infinity", "-Infinity"}},
	{"numeric(5,2)", []string{"1.234", "1.5", "10"}, []string{"1.23", "1.499", "9.99", "10.0", "1.1"}},
	{"float8", []string{"-1.5", "0", "2.5", "'Infinity'"}, []string{"-1.5", "-0", "2.4", "2.5", "1e300", "NaN", "Infinity"}},
	{"float4", []string{"0.1", "0.2"}, []string{"0.1", "0.15", "0.2", "0.09"}},
	{"text", []string{"'10'", "'2'", "'9'", "'a'"}, []string{"10", "100", "2", "1", "9", "8", "A", "a", "Z", "", "ä", "MINVALUE"}},
	{`text COLLATE "C"`, []string{"'A'", "'Z'", "'a'"}, []string{"A", "B", "Z", "a", "ä", "MINVALUE"}},
	{"text COLLATE ci", []string{"'a'", "'c'", "'e'"}, []string{"A", "b", "B", "C", "D", "E", "f"}},
	{"varchar(4)", []string{"'a'", "'b'", "'zz'"}, []string{"a", "ab", "b", "zz", "zy"}},
	{"char(4)", []string{"'a'", "'b'", "'zz'"}, []string{"a", "ab", "b ", "zz", "zy"}},
	{"bytea", []string{`'\x01'`, `'\x02'`}, []string{`\x01`, `\x01ff`, `\x02`, `\x`}},
	{"bool", []string{"false", "true"}, []string{"f", "t"}},
	{"date", []string{"'2024-01-15'", "'2024-02-01'", "'2024-03-01'", "'infinity'"},
		[]string{"2024-01-15", "2024-01-31", "2024-02-01", "2024-02-29", "2024-01-14", "infinity", "-infinity", "0044-03-15 BC"}},
	{"timestamp", []string{"'2024-01-15 12:00'", "'2024-01-15 13:00'"},
		[]string{"2024-01-15 12:00", "2024-01-15 12:59:59.999999", "2024-01-15 13:00"}},
	{"timestamptz", []string{"'2024-01-15 12:00+02'", "'2024-01-15 13:00Z'"},
		[]string{"2024-01-15 10:00Z", "2024-01-15 09:59Z", "2024-01-15 13:00Z", "2024-01-15 14:30+02"}},
	{"time", []string{"'12:00'", "'13:00'", "'24:00'"}, []string{"12:00", "12:59:59", "13:00", "24:00"}},
	{"timetz", []string{"'12:00+00'", "'13:00+00'"}, []string{"12:00+00", "14:30+02", "13:00+00"}},
	{"interval", []string{"'1 day'", "'1 mon'", "'1 year'"}, []string{"24:00", "23:00", "30 days", "29 days", "360 days", "11 mons"}},
	{"uuid", []string{"'00000000-0000-0000-0000-000000000000'", "'80000000-0000-0000-0000-000000000000'"},
		[]string{"00000000-0000-0000-0000-000000000001", "7fffffff-ffff-ffff-ffff-ffffffffffff", "80000000-0000-0000-0000-000000000000"}},
	{"inet", []string{"'10.0.0.0/8'", "'10.1.0.0/16'", "'11.0.0.0'"}, []string{"10.0.0.1", "10.1.0.0/16", "10.2.3.4", "11.0.0.0", "::1"}},
	{"cidr", []string{"'10.0.0.0/8'", "'10.1.0.0/16'"}, []string{"10.0.0.0/8", "10.0.0.0/16", "10.1.0.0/16"}},
	{"macaddr", []string{"'08:00:2b:01:02:03'", "'08:00:2b:01:02:ff'"}, []string{"08:00:2b:01:02:03", "08-00-2b-01-02-fe", "08:00:2b:01:02:ff"}},
	{"macaddr8", []string{"'08:00:2b:01:02:03:04:05'", "'08:00:2b:01:02:ff:00:00'"}, []string{"08:00:2b:01:02:03:04:05", "08:00:2b:01:02:ff:00:00"}},
	{"money", []string{"'1.00'", "'1000.00'"}, []string{"1.00", "999.99", "$1,000.00", "0.5"}},
	{"oid", []string{"1", "3000000000"}, []string{"1", "2999999999", "3000000000"}},
	{`"char"`, []string{"'a'", "'c'"}, []string{"a", "b", "c"}},
	{"name", []string{"'a'", "'c'"}, []string{"a", "b", "c"}},
	{"bit(4)", []string{"b'0001'", "b'0100'"}, []string{"0001", "0011", "0100"}},
	{"varbit", []string{"b'0001'", "b'01'"}, []string{"0001", "00011", "01"}},
	{"pg_lsn", []string{"'0/10'", "'1/0'"}, []string{"0/10", "0/FFFFFFFF", "1/0"}},
	{"mood", []string{"'sad'", "'happy'"}, []string{"sad", "ok", "happy"}},
	{"dint", []string{"-5", "10"}, []string{"-5", "9", "10"}},
	{"pair", []string{"'(1,a)'", "'(1,c)'"}, []string{"(1,a)", "(1,b)", "(1,c)", "(0,z)"}},
	{"int4[]", []string{"'{1,2}'", "'{1,5}'"}, []string{"{1,2}", "{1,4,9}", "{1,5}", "{0}"}},
	{"int4range", []string{"'[1,3)'", "'[1,9)'"}, []string{"[1,3)", "[1,8]", "[1,9)", "empty"}},
	{"jsonb", []string{"'1'", "'5'", "'[1]'", `'[{"b":1}]'`, `'{"a":[1,2],"b":0}'`, "MAXVALUE"},
		[]string{"1", "4.5", "5", `"a"`, "null", "true", "[]", "[1]", "[1.0]", "[1, 2]", `[{"a":2}]`, `[{"b":1.00}]`, `[{"aa":0}]`,
			"{}", `{"a":1}`, `{"b":0,"a":[1,2]}`, `{"a":[1,3],"b":0}`, `{"a":[7],"b":0}`, `{"a":0,"b":0,"c":0}`}},
	{"json", []string{"'1'", "'5'"}, nil},
	{"point", []string{"'(1,1)'", "'(5,5)'"}, nil},
	{"xid", []string{"'1'", "'5'"}, nil},
}

var listPartitionTypes = []partitionedBy{
	{"int2", []string{"1, 2", "3, NULL"}, []string{"1", "2", "3", "NULL", "4"}},
	{"int4", []string{"1, 2, 2", "-3"}, []string{"1", "2", "-3", "NULL", "4"}},
	{"int8", []string{"3000000000, 2", "-3"}, []string{"3000000000", "2", "-3", "NULL", "4"}},
	{"numeric", []string{"1, 1.5", "2.50, 'NaN'"}, []string{"1.0", "1.50", "2.5", "NaN", "1.51"}},
	{"numeric(4,2)", []string{"1, 1.5", "2.504"}, []string{"1.0", "1.50", "2.5", "1.51"}},
	{"float8", []string{"1, 1.5", "0"}, []string{"1.0", "1.50", "-0", "NaN"}},
	{"text", []string{"'a', '10'", "'9', NULL"}, []string{"a", "10", "9", "NULL", "a "}},
	{"text COLLATE ci", []string{"'a', 'A', 'x'", "'B'"}, []string{"A", "a", "X", "b", "c"}},
	{"varchar(3)", []string{"'a', '10'", "'9', NULL"}, []string{"a", "10", "9", "NULL", "a "}},
	{"char(3)", []string{"'a', '10'", "'9', NULL"}, []string{"a", "10", "9", "NULL", "a "}},
	{"bytea", []string{`'\x01'`, `'\x02'`}, []string{`\x01`, `\x01ff`, `\x02`, `\x`}},
	{"bool", []string{"true", "false, NULL"}, []string{"t", "f", "NULL"}},
	{"date", []string{"'2024-01-15', '2024-02-01'", "'infinity'"}, []string{"2024-01-15", "2024-01-31", "2024-02-01", "infinity", "-infinity"}},
	{"timestamptz", []string{"'2024-01-15 12:00+02'"}, []string{"2024-01-15 10:00Z", "2024-01-15 12:00Z"}},
	{"timetz", []string{"'12:00+00'"}, []string{"12:00+00", "14:00+02"}},
	{"interval", []string{"'1 day', '1 mon'"}, []string{"24:00", "30 days", "29 days"}},
	{"uuid", []string{"'00000000-0000-0000-0000-00000000000A'"}, []string{"00000000-0000-0000-0000-00000000000a", "7fffffff-ffff-ffff-ffff-ffffffffffff"}},
	{"inet", []string{"'10.0.0.0/8', '10.1.0.0/16'"}, []string{"10.0.0.0/8", "10.0.0.0", "10.1.0.0/16"}},
	{"mood", []string{"'sad', 'happy'"}, []string{"sad", "ok", "happy"}},
	{"dint", []string{"1"}, []string{"1", "2"}},
	{"pair", []string{"'(1,a)'"}, []string{"(1,a)", "(1,b)"}},
	{"int4[]", []string{"'{1,2}'"}, []string{"{1,2}", "{1,4,9}"}},
	{"int4range", []string{"'[1,3)'"}, []string{"[1,2]", "[1,8]"}},
	{"jsonb", []string{`'{"b":1,"a":2}'`}, []string{`{"a":2,"b":1.0}`, "4.5"}},
	{"oid", []string{"1, 3000000000"}, []string{"1", "2999999999", "3000000000"}},
	{`"char"`, []string{"'a', 'c'"}, []string{"a", "b", "c"}},
	{"bit(4)", []string{"b'0001'"}, []string{"0001", "0011"}},
	{"xid", []string{"1"}, nil},
}

func partitionTypesScript(strategy string, tables []partitionedBy) string {
	var sb strings.Builder
	sb.WriteString(partitionTypesSetup)
	for i, p := range tables {
		n := fmt.Sprintf("%c%d", strategy[0], i)
		fmt.Fprintf(&sb, "CREATE TABLE %s (k %s, id int) PARTITION BY %s (k);\n", n, p.typ, strategy)
		if p.values == nil {
			continue
		}
		var parts []string
		if strategy == "range" {
			for j := range p.bounds[1:] {
				parts = append(parts, fmt.Sprintf("FROM (%s) TO (%s)", p.bounds[j], p.bounds[j+1]))
			}
		} else {
			for _, b := range p.bounds {
				parts = append(parts, "IN ("+b+")")
			}
		}
		for j, b := range parts {
			fmt.Fprintf(&sb, "CREATE TABLE %s_%d PARTITION OF %s FOR VALUES %s;\n", n, j, n, b)
		}
		fmt.Fprintf(&sb, "CREATE TABLE %s_d PARTITION OF %s DEFAULT;\n", n, n)
		for j, v := range p.values {
			if v != "NULL" {
				v = "'" + strings.ReplaceAll(v, "'", "''") + "'"
			}
			fmt.Fprintf(&sb, "INSERT INTO %s VALUES (%s, %d);\n", n, v, j)
		}
		fmt.Fprintf(&sb, "SELECT '%s', tableoid::regclass, id FROM %s ORDER BY id;\n", n, n)
		// A second time by the partition itself: its constraint must accept the row.
		fmt.Fprintf(&sb, "INSERT INTO %s_d SELECT * FROM %s_0 LIMIT 1;\n", n, n)
		fmt.Fprintf(&sb, "INSERT INTO %s_0 SELECT * FROM %s_0;\n", n, n)
		fmt.Fprintf(&sb, "SELECT '%s', relname, pg_get_expr(relpartbound, oid), pg_get_partition_constraintdef(oid) FROM pg_class WHERE relispartition AND relname LIKE '%s\\_%%' ORDER BY 2;\n", p.typ, n)
		// goopg keeps the values of these in a form of its own.
		if !slices.Contains([]string{"pair", "int4range", "jsonb", "mood"}, p.typ) {
			fmt.Fprintf(&sb, "SELECT relname, regexp_replace(relpartbound::text, ':(consttype|constcollid) [0-9]{5}', '', 'g') FROM pg_class WHERE relispartition AND relname LIKE '%s\\_%%' ORDER BY 1;\n", n)
		}
		if strategy == "range" {
			fmt.Fprintf(&sb, "CREATE TABLE %s_o PARTITION OF %s FOR VALUES FROM (%s) TO (MAXVALUE);\n", n, n, p.bounds[0])
		} else {
			fmt.Fprintf(&sb, "CREATE TABLE %s_o PARTITION OF %s FOR VALUES IN (%s);\n", n, n, p.bounds[0])
		}
	}
	return sb.String()
}

func TestPort_RangePartitionsOfEveryType(t *testing.T) {
	sameAsPG(t, partitionTypesScript("range", rangePartitionTypes), "--encoding=UTF8", "--locale=C")
}

func TestPort_ListPartitionsOfEveryType(t *testing.T) {
	sameAsPG(t, partitionTypesScript("list", listPartitionTypes), "--encoding=UTF8", "--locale=C")
}

// TestPort_PartitionsOfEveryTypeAfterRestart: the bounds read back from the
// catalog, and after a crash from the WAL, say and take the same as before.
func TestPort_PartitionsOfEveryTypeAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "n", "--encoding=UTF8", "--locale=C")
	n.Start()
	answers(t, n, partitionTypesScript("range", rangePartitionTypes))
	answers(t, n, strings.TrimPrefix(partitionTypesScript("list", listPartitionTypes), partitionTypesSetup))
	n.SafePSQL("postgres", `CREATE TABLE h (a int, b text) PARTITION BY HASH (a, lower(b));
CREATE TABLE h0 PARTITION OF h FOR VALUES WITH (MODULUS 2, REMAINDER 0);
CREATE TABLE h1 PARTITION OF h FOR VALUES WITH (MODULUS 4, REMAINDER 1);
CREATE TABLE h3 PARTITION OF h FOR VALUES WITH (MODULUS 4, REMAINDER 3) PARTITION BY LIST ((a % 3));
CREATE TABLE h30 PARTITION OF h3 FOR VALUES IN (0, NULL);
CREATE TABLE h3d PARTITION OF h3 DEFAULT;
INSERT INTO h SELECT i, 'T' || i FROM generate_series(1, 40) i;`)
	roots := strings.Fields(n.SafePSQL("postgres", "SELECT relname FROM pg_class WHERE relkind = 'p' AND NOT relispartition ORDER BY 1"))
	var rows, again strings.Builder
	for _, r := range roots {
		fmt.Fprintf(&rows, "SELECT '%s', tableoid::regclass, count(*), md5(string_agg(t::text, ',' ORDER BY t::text)) FROM (SELECT DISTINCT tableoid, t.*::text AS t FROM %s t) t GROUP BY tableoid ORDER BY 2;\n", r, r)
		fmt.Fprintf(&again, "CREATE TEMP TABLE c AS SELECT * FROM %s; DELETE FROM %s; INSERT INTO %s SELECT * FROM c; DROP TABLE c;\n", r, r, r)
	}
	const bounds = "SET timezone = 'UTC'; SELECT relname, relpartbound, pg_get_expr(relpartbound, oid), pg_get_partkeydef(oid), pg_get_partition_constraintdef(oid) FROM pg_class WHERE relispartition OR relkind = 'p' ORDER BY 1;\n" +
		"SELECT * FROM pg_partitioned_table ORDER BY 1"
	n.SafePSQL("postgres", "CREATE DATABASE other")
	n.SafePSQL("other", partitionKeysSetup)
	wantOther := n.SafePSQL("other", bounds)
	want := n.SafePSQL("postgres", bounds) + n.SafePSQL("postgres", rows.String())
	for _, stop := range []func(){func() { n.Stop("fast") }, n.Crash, func() { n.Stop("fast") }} {
		stop()
		n.Start()
		n.SafePSQL("postgres", again.String())
		if got := n.SafePSQL("postgres", bounds) + n.SafePSQL("postgres", rows.String()); got != want {
			t.Fatalf("after a restart:\n%s\nbefore:\n%s", got, want)
		}
		if got := n.SafePSQL("other", bounds); got != wantOther {
			t.Fatalf("other database after a restart:\n%s\nbefore:\n%s", got, wantOther)
		}
	}
}
