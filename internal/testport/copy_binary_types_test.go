package testport

import (
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The bytes are those of PostgreSQL 18.3. COPY FROM has to read them back.
func TestPort_CopyBinaryTypes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	c := newCluster(t, "copy_binary_types")
	mustInitStart(t, c)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	text := func(q string) (s string) {
		t.Helper()
		if err := db.QueryRow(q).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	for _, q := range []string{
		`create type mood as enum ('sad', 'ok')`,
		`create domain di as int check (value > 0)`,
		`create type c2 as (a int, b text, n numeric, d date)`,
		`create type fr as range (subtype = float8)`,
		`create type cy as (a text, b text, n numeric, d date)`,
		`create type cz as (a int, b text)`,
	} {
		exec(q)
	}
	const header = 19
	file := filepath.Join(t.TempDir(), "data")
	roundTrip := func(columns, query, want string) {
		t.Helper()
		exec(`drop table if exists src, dst`)
		exec(`create table src (` + columns + `)`)
		exec(`insert into src ` + query)
		exec(`create table dst (like src)`)
		exec(`copy (` + query + `) to '` + file + `' (format binary)`)
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(b[header : len(b)-2]); want != "" && got != want {
			t.Errorf("%s: sent\n%s, want\n%s", query, got, want)
		}
		exec(`copy src to '` + file + `' (format binary)`)
		exec(`copy dst from '` + file + `' (format binary)`)
		got, want := text(`select string_agg(dst::text, '; ') from dst`), text(`select string_agg(src::text, '; ') from src`)
		if got != want {
			t.Errorf("%s: read %s, want %s", query, got, want)
		}
	}
	// A base type of a user is sent by the function it names.
	for _, q := range []string{
		`create type mv`,
		`create function mvin(cstring, oid, integer) returns mv language internal immutable strict as 'varcharin'`,
		`create function mvout(mv) returns cstring language internal immutable strict as 'varcharout'`,
		`create type mv (input = mvin, output = mvout)`,
		`create table of_mv (a mv)`,
		`insert into of_mv values ('a')`,
	} {
		exec(q)
	}
	fails := func(q, want string) {
		t.Helper()
		if _, err := db.Exec(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", q, err, want)
		}
	}
	fails(`copy of_mv to '`+file+`' (format binary)`, "no binary output function available for type mv")
	exec(`copy (select 'a'::text) to '` + file + `' (format binary)`)
	fails(`copy of_mv from '`+file+`' (format binary)`, "no binary input function available for type mv")
	for _, q := range []string{
		`create function mvsend(mv) returns bytea language internal stable strict as 'varcharsend'`,
		`create function mvrecv(internal, oid, integer) returns mv language internal stable strict as 'varcharrecv'`,
		`alter type mv set (send = mvsend, receive = mvrecv)`,
	} {
		exec(q)
	}
	roundTrip(`a mv, b mv`, `select 'a'::mv, null::mv`, "00020000000161ffffffff")
	for _, tc := range []struct{ columns, query, want string }{
		{`c c2`,
			`select row(1,'x',null,'2020-01-01')::c2`,
			"00010000002d00000004000000170000000400000001000000190000000178000006a4ffffffff0000043a0000000400001c89"},
		{`a int4range, b int4range, c daterange, d fr`,
			`select '[1,5)'::int4range, 'empty'::int4range, '(,2020-01-01)'::daterange, '[1.5,2.5]'::fr`,
			"0004000000110200000004000000010000000400000005000000010100000009080000000400001c890000001906000000083ff8000000000000000000084004000000000000"},
		{`m int4multirange`,
			`select '{[1,3),[5,7)}'::int4multirange`,
			"00010000002e00000002000000110200000004000000010000000400000003000000110200000004000000050000000400000007"},
		{`a int[], b text[]`,
			`select '[0:1][2:3]={{1,2},{3,NULL}}'::int[], '{}'::text[]`,
			"00020000003800000002000000010000001700000002000000000000000200000002000000040000000100000004000000020000000400000003ffffffff0000000c000000000000000000000019"},
		{`r int4range[]`,
			`select '{"[1,2)",NULL}'::int4range[]`,
			"00010000002d000000010000000100000f400000000200000001000000110200000004000000010000000400000002ffffffff"},
		{`n numeric`,
			`select n::numeric from unnest('{0,0.00,1,10000,123450000,-0.00000001,-99999.0001,NaN,Infinity,-Infinity,1e20}'::numeric[]) n`,
			"0001000000080000000000000000000100000008000000000000000200010000000a0001000000000000000100010000000a0001000100000000000100010000000c00020002000000000001092900010000000a0001fffe40000008000100010000000e00030001400000040009270f000100010000000800000000c000000000010000000800000000d000002000010000000800000000f000002000010000000a00010005000000000001"},
		{`a inet, b cidr, c inet`,
			`select '1.2.3.4/8'::inet, '10.0.0.0/8'::cidr, '::1'::inet`,
			"000300000008020800040102030400000008020801040a000000000000140380001000000000000000000000000000000001"},
		{`a varbit, b bit(3)`,
			`select '1010101011'::varbit, '101'::bit(3)`,
			"0002000000060000000aaac00000000500000003a0"},
		{`a macaddr, b macaddr8, c pg_lsn`,
			`select '08:00:2b:01:02:03'::macaddr, '08:00:2b:01:02:03:04:05'::macaddr8, '16/B374D848'::pg_lsn`,
			"00030000000608002b0102030000000808002b01020304050000000800000016b374d848"},
		// These have OIDs that differ from cluster to cluster.
		{`m mood, d di, a mood[], b di[], c c2[], e fr[]`,
			`select 'ok'::mood, 5::di, '{{ok},{NULL}}'::mood[], '{1,2}'::di[], '{"(1,\"a b\",1.50,)",NULL}'::c2[], '{"[1.5,)",empty}'::fr[]`, ""},
	} {
		roundTrip(tc.columns, tc.query, tc.want)
	}

	for _, tc := range []struct{ columns, query, want string }{
		{`c cz`, `select row(1,'x',null,null)::c2`, "wrong number of columns: 4, expected 2"},
		{`c cy`, `select row(1,'x',null,null)::c2`, "binary data has type 23 (integer) instead of expected 25 (text) in record column 1"},
		{`c text[]`, `select '{1}'::int[]`, "binary data has array element type 23 (integer) instead of expected 25 (text)"},
		{`c di`, `select -5`, `value for domain di violates check constraint "di_check"`},
		{`c mood`, `select 'bad'::text`, `invalid input value for enum mood: "bad"`},
		{`c cidr`, `select '1.1.1.1/8'::inet`, `invalid external "cidr" value`},
		{`c int4range`, `select 1`, "insufficient data left in message"},
		{`c varchar(3)`, `select 'abcd'::text`, "value too long for type character varying(3)"},
		{`c numeric(3,1)`, `select 100.0`, "numeric field overflow"},
		{`c bit(4)`, `select '101'::bit(3)`, "bit string length 3 does not match type bit(4)"},
	} {
		exec(`drop table if exists e`)
		exec(`create table e (` + tc.columns + `)`)
		exec(`copy (` + tc.query + `) to '` + file + `' (format binary)`)
		if _, err := db.Exec(`copy e from '` + file + `' (format binary)`); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s into %s: %v, want %s", tc.query, tc.columns, err, tc.want)
		}
	}

	// The receive function gets the length of the column.
	exec(`drop table if exists src, dst`)
	exec(`create table dst (n numeric(5,2), t timestamp(0), c char(3), i interval(1))`)
	exec(`copy (select 1.005::numeric, '2020-01-01 00:00:00.7'::timestamp, 'a'::text, '1.26 s'::interval) to '` + file + `' (format binary)`)
	exec(`copy dst from '` + file + `' (format binary)`)
	if got, want := text(`select dst::text from dst`), `(1.01,"2020-01-01 00:00:01","a  ",00:00:01.3)`; got != want {
		t.Errorf("with lengths: %s, want %s", got, want)
	}
}
