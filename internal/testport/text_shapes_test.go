package testport

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

const textShapeTables = `
CREATE DOMAIN dt AS text;
CREATE TYPE mood AS ENUM ('z', '10/0', '9/0', '0/A', '0/0A');
CREATE TYPE textrange AS RANGE (subtype = text);
CREATE FUNCTION cc(text, text) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT coalesce($1, '''') || $2 || '';''';
CREATE AGGREGATE ccat(text) (sfunc = cc, stype = text);
CREATE TABLE a (i int, c char(40), t text);
CREATE TABLE b (j int, c char(40), t text);
INSERT INTO a SELECT x, 'abcdefab-1234-1234-1234-123456789abc', '[1:1]={00000000000000000000000001}' FROM generate_series(1, 40) x;
INSERT INTO b SELECT x, 'ABCDEFAB-1234-1234-1234-123456789ABC', '[1:1]={1}' FROM generate_series(1, 2000) x;
CREATE TABLE s (id int, c char(40), t text, d dt, m mood, l pg_lsn);
INSERT INTO s VALUES (1, '0/0A', '0/0A', '0/0A', '0/0A', '0/A'), (2, '0/A', '0/A', '0/A', '0/A', '0/A'), (3, '10/0', '10/0', '10/0', '10/0', '10/0'), (4, '9/0', '9/0', '9/0', '9/0', '9/0');`

// TestTextShapes compares character strings that look like a uuid, a pg_lsn or an array,
// beside values of such types: the declared type decides (the results are those of
// PostgreSQL 18.3). The joins of a and b are long enough for the filter and the kernel of
// a nested loop, and all rows have to be judged by one rule.
func TestTextShapes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	c := newJitCluster(t, "text_shapes", true)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s := jitSession{t, conn}
	s.must(textShapeTables)
	s.must("SET enable_presorted_aggregate = off")
	for _, x := range [][2]string{
		{`SELECT count(*) FROM a JOIN b ON a.c = b.c`, "0"},
		{`SELECT count(*) FROM a JOIN b ON a.t = b.t`, "0"},
		{`SELECT count(*) FROM a JOIN b ON a.c < b.c OR a.t < b.t`, "80000"},
		{`SELECT id FROM s WHERE c = '0/A' OR id + id < 0`, "2"},
		{`SELECT id FROM s WHERE d = '0/A' OR id + id < 0`, "2"},
		{`SELECT id FROM s WHERE t::dt = '0/A' OR id + id < 0`, "2"},
		{`SELECT id FROM s WHERE m = '0/A' OR id + id < 0`, "2"},
		{`SELECT id FROM s WHERE l = '0/0A' OR id + id < 0`, "1;2"},
		{`SELECT id FROM s WHERE to_json(t) #>> '{}' = '0/A'`, "2"},
		{`SELECT id FROM s WHERE t < ANY (ARRAY['10/0'])`, "1;2"},
		{`SELECT id FROM s WHERE m > ALL (ARRAY['10/0']::mood[]) ORDER BY id`, "1;2;4"},
		{`SELECT x.id, y.id FROM s x JOIN s y ON x.t = y.c AND x.d = y.t ORDER BY 1, 2`, "1|1;2|2;3|3;4|4"},
		{`SELECT x.id, y.id FROM s x JOIN s y ON x.l = y.l WHERE x.id < y.id ORDER BY 1, 2`, "1|2"},
		{`SELECT string_agg(id::text, ' ' ORDER BY c), string_agg(id::text, ' ' ORDER BY t::dt), string_agg(id::text, ' ' ORDER BY m), string_agg(id::text, ' ' ORDER BY l, id) FROM s`, "1 2 3 4|1 2 3 4|3 4 2 1|1 2 4 3"},
		{`SELECT rtrim(max(c)), max(t), max(m), max(l) FROM s`, "9/0|9/0|0/0A|10/0"},
		{`SELECT ccat(DISTINCT t) FROM s`, "0/0A;0/A;10/0;9/0;"},
		{`SELECT textrange('10/0', '9/0') @> '10/1'::text`, "true"},
		{`SELECT m, count(*) FROM s GROUP BY m ORDER BY m`, "10/0|1;9/0|1;0/A|1;0/0A|1"},
	} {
		for _, join := range []string{"hashjoin", "mergejoin", "nestloop"} {
			s.must("SET enable_hashjoin = off; SET enable_mergejoin = off; SET enable_nestloop = off; SET enable_" + join + " = on")
			for _, on := range []bool{false, true} {
				s.force(on)
				got := strings.Join(s.run(x[0]), ";")
				got = strings.ReplaceAll(strings.ReplaceAll(got, `" "`, "|"), `"`, "")
				if got = strings.ReplaceAll(got, " ;", ";"); strings.TrimSpace(got) != x[1] {
					t.Errorf("%s, jit %v: %s\ngot  %s\nwant %s", join, on, x[0], got, x[1])
				}
			}
		}
	}
}
