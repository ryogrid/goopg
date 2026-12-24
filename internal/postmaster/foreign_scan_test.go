package postmaster

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// manyJoins joins n relations, more than the join search takes at once.
func manyJoins(n int) string {
	from := []string{"a t0"}
	for i := 1; i < n; i++ {
		from = append(from, fmt.Sprintf("a t%d", i))
	}
	where := []string{}
	for i := 1; i < n; i++ {
		where = append(where, fmt.Sprintf("t%d.id = t%d.id", i, i-1))
	}
	return fmt.Sprintf("SELECT t0.id, t%d.t FROM %s WHERE %s", n-1, strings.Join(from, ", "), strings.Join(where, " AND "))
}

// foreignShapes are queries that must return the same rows from foreign and
// from local tables. With an ORDER BY at the end the order counts too.
var foreignShapes = []string{
	// One table.
	"SELECT * FROM a",
	"SELECT t FROM a WHERE id > 2",
	"SELECT t FROM a WHERE id > 2 AND t IS NOT NULL",
	"SELECT id FROM a WHERE n IS NULL",
	"SELECT 1 FROM a",
	"SELECT count(*) FROM a WHERE n = 20",
	"SELECT a FROM a",
	"SELECT x.* FROM a x WHERE x.id = 3",
	"SELECT a.id + n AS s FROM a ORDER BY s DESC NULLS LAST",
	"SELECT id, t FROM a ORDER BY id DESC",
	"SELECT id, t FROM a ORDER BY id LIMIT 2",
	"SELECT t FROM a ORDER BY t LIMIT 2 OFFSET 1",
	"SELECT min(n), max(id) FROM a",
	"SELECT min(id) FROM a WHERE n > 20",
	"SELECT id % 2, sum(n) FROM a GROUP BY 1 HAVING sum(n) > 20 ORDER BY 1",
	"SELECT DISTINCT id FROM b ORDER BY id",
	"SELECT id, row_number() OVER (ORDER BY id DESC), sum(n) OVER (PARTITION BY id % 2) FROM a ORDER BY id",
	"SELECT q FROM a AS y(q, r, s) WHERE r > 20",
	"SELECT x.b FROM a AS x(a, b) WHERE a = 2",
	// Joins.
	"SELECT a.id, b.t FROM a, b WHERE a.id = b.id",
	"SELECT a.t, b.t, c.t FROM a JOIN b ON a.id = b.id JOIN c ON c.id = b.id",
	"SELECT a.id, b.t FROM a LEFT JOIN b ON a.id = b.id",
	"SELECT a.id, b.t FROM a LEFT JOIN b ON a.id = b.id AND b.n > 31",
	"SELECT a.id, b.t FROM a LEFT JOIN b ON a.id = b.id WHERE b.n > 31",
	"SELECT a.id, b.t FROM a LEFT JOIN b ON a.id = b.id AND a.n > 20 WHERE b.t IS NULL",
	"SELECT a.t, b.id FROM a RIGHT JOIN b ON a.id = b.id",
	"SELECT a.t, b.t FROM a FULL JOIN b ON a.id = b.id",
	"SELECT a.t, b.t FROM a FULL JOIN b ON a.id = b.id WHERE a.id IS NULL OR b.id IS NULL",
	"SELECT a.id, b.id, c.id FROM a FULL JOIN b USING (id) FULL JOIN c USING (id)",
	"SELECT id, a.t, b.t FROM a JOIN b USING (id) ORDER BY id, b.t",
	"SELECT * FROM a NATURAL JOIN (SELECT id, t AS bt FROM b) s",
	"SELECT a.id, s.x, s.y FROM a LEFT JOIN (SELECT b.id AS x, c.t AS y FROM b LEFT JOIN c ON b.id = c.id) s ON s.x = a.id",
	"SELECT * FROM a LEFT JOIN (b JOIN c USING (id)) j ON a.id = j.id",
	"SELECT a.id, b.t, c.t FROM (a LEFT JOIN b ON a.id = b.id) LEFT JOIN c ON c.id = b.id",
	"SELECT j.id FROM (a JOIN b USING (id)) j WHERE j.id > 2",
	"SELECT a.id, b.id FROM a, b WHERE a.n < b.n",
	"SELECT a.id, b.id FROM a CROSS JOIN b",
	"SELECT x.id, y.t FROM a x JOIN a y ON x.id = y.id + 1",
	"SELECT f.t, l.t FROM a f JOIN loc.b l ON f.id = l.id",
	"SELECT f.t, l.t FROM loc.b l LEFT JOIN a f ON f.id = l.id",
	manyJoins(8), manyJoins(18),
	// LATERAL.
	"SELECT a.id, s.n FROM a, LATERAL (SELECT b.n FROM b WHERE b.id = a.id) s",
	"SELECT a.id, s.n FROM a, LATERAL (SELECT b.n FROM b WHERE b.id = a.id ORDER BY b.n DESC LIMIT 1) s",
	"SELECT a.id, s.k FROM a LEFT JOIN LATERAL (SELECT count(*) AS k FROM b WHERE b.id = a.id) s ON true",
	"SELECT a.id, g FROM a, LATERAL generate_series(1, a.id) g WHERE a.id < 4",
	// Subqueries.
	"SELECT id FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.id = a.id)",
	"SELECT id FROM a WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.id = a.id AND b.n > 31)",
	"SELECT id FROM a WHERE id IN (SELECT id FROM b WHERE n > 20)",
	"SELECT id FROM a WHERE id NOT IN (SELECT id FROM b)",
	"SELECT id, (SELECT max(n) FROM b WHERE b.id = a.id) FROM a",
	"SELECT id, (SELECT b.t FROM b WHERE b.id = a.id AND b.n > a.n ORDER BY b.n LIMIT 1) FROM a",
	"SELECT id FROM a WHERE n > (SELECT avg(n) FROM b)",
	"SELECT id FROM a WHERE n = ANY (SELECT b.n FROM b WHERE b.id = a.id)",
	"SELECT s.id FROM (SELECT id, t FROM a WHERE id > 1) s WHERE s.t IS NOT NULL",
	"SELECT s.k FROM (SELECT id + 1 AS k, n FROM a) s WHERE s.n > 10",
	"SELECT s.* FROM (SELECT * FROM a ORDER BY id LIMIT 3) s",
	// CTEs and set operations.
	"WITH w AS (SELECT id, t FROM a) SELECT t FROM w WHERE id = 2",
	"WITH w AS MATERIALIZED (SELECT id, n FROM a) SELECT w1.id, w2.n FROM w w1 JOIN w w2 ON w1.id = w2.id",
	"WITH RECURSIVE r(id) AS (SELECT id FROM a WHERE id = 1 UNION ALL SELECT a.id FROM a JOIN r ON a.id = r.id + 1) SELECT id FROM r",
	"SELECT id FROM a UNION SELECT id FROM b",
	"SELECT id, t FROM a WHERE id < 3 UNION ALL SELECT id, t FROM b WHERE n > 31",
	"SELECT id FROM a INTERSECT SELECT id FROM b",
	"SELECT id FROM a EXCEPT SELECT id FROM b ORDER BY id",
	"SELECT u.id FROM (SELECT id, n FROM a UNION ALL SELECT id, n FROM b) u WHERE u.n > 30",
	"SELECT t FROM a FOR UPDATE",
	"SELECT a.t, b.t FROM a JOIN b ON a.id = b.id FOR UPDATE OF a",
	"SELECT l.t, a.t FROM loc.b l JOIN a ON a.id = l.id FOR UPDATE OF l",
	"SELECT l.t, a.t FROM loc.b l JOIN a ON a.id = l.id FOR SHARE",
	"SELECT id, t FROM a ORDER BY id DESC FOR UPDATE",
	// Partitions and inheritance with foreign, local and mixed children.
	"SELECT * FROM part",
	"SELECT t FROM part WHERE id = 15",
	"SELECT t FROM part WHERE id > 4 ORDER BY id",
	"SELECT id FROM part ORDER BY id DESC LIMIT 3",
	"SELECT part.t, a.t FROM part JOIN a ON a.id = part.id",
	"SELECT a.t, part.t FROM a LEFT JOIN part ON a.id = part.id",
	"SELECT count(*), sum(n) FROM part",
	"SELECT min(id), max(id) FROM part",
	"SELECT x.id, y.t FROM part x JOIN part y USING (id)",
	"SELECT id, (SELECT part.t FROM part WHERE part.id = a.id) FROM a",
	"SELECT t FROM part FOR UPDATE",
	"SELECT * FROM inh",
	"SELECT id, extra FROM inh WHERE id > 1",
	"SELECT id FROM ONLY inh",
	"SELECT inh.extra, b.t FROM inh JOIN b USING (id)",
	// Views.
	"SELECT * FROM va",
	"SELECT va.t, b.t FROM va JOIN b ON b.id = va.id",
	"SELECT * FROM vj ORDER BY id, bt",
}

func foreignShapeObjects(schema, kind string) []string {
	child := func(name, src, bound string) string {
		if kind == "foreign" {
			return fmt.Sprintf("CREATE FOREIGN TABLE %s PARTITION OF part %s SERVER mem OPTIONS (src '%s')", name, bound, src)
		}
		return fmt.Sprintf("CREATE TABLE %s PARTITION OF part %s", name, bound)
	}
	s := []string{
		"SET search_path = " + schema + ", public",
		"CREATE TABLE part" + memColumns + " PARTITION BY RANGE (id)",
		child("part1", "p1", "FOR VALUES FROM (0) TO (10)"),
		child("part2", "p2", "FOR VALUES FROM (10) TO (20)"),
		"CREATE TABLE part3 PARTITION OF part FOR VALUES FROM (20) TO (30)",
		"INSERT INTO part3 VALUES (21, 1, 'p3a'), (25, NULL, 'p3b')",
		"CREATE TABLE inh(id int, extra text)", "INSERT INTO inh VALUES (0, 'zero')",
		"CREATE VIEW va AS SELECT id, t FROM a WHERE id > 1",
		"CREATE VIEW vj AS SELECT a.id, a.t, b.t AS bt FROM a JOIN b ON a.id = b.id",
	}
	if kind == "foreign" {
		return append(s,
			"CREATE FOREIGN TABLE inhc(id int, n int, extra text) SERVER mem OPTIONS (src 'a')",
			"ALTER FOREIGN TABLE inhc INHERIT inh")
	}
	return append(s,
		"INSERT INTO part SELECT * FROM p1", "INSERT INTO part SELECT * FROM p2",
		// The child has its columns in another order.
		"CREATE TABLE inhc(id int, n int, extra text)", "ALTER TABLE inhc INHERIT inh",
		"INSERT INTO inhc(id, n, extra) SELECT id, n, t FROM a")
}

// TestForeignScanShapes compares foreign tables with local ones for every kind
// of query, with a wrapper that checks quals and with one that leaves them all.
func TestForeignScanShapes(t *testing.T) {
	for _, push := range []bool{false, true} {
		t.Run(fmt.Sprintf("push=%v", push), func(t *testing.T) {
			f, db := startMemFdw(t, push)
			memExec(t, db, foreignShapeObjects("loc", "local")...)
			memExec(t, db, foreignShapeObjects("rem", "foreign")...)
			for _, q := range foreignShapes {
				var got [2][]string
				for i, schema := range []string{"loc", "rem"} {
					memExec(t, db, "SET search_path = "+schema+", public")
					rows, err := memQuery(db, q)
					if err != nil {
						rows = []string{"error: " + err.Error()}
					}
					if tail := q[strings.LastIndex(q, ")")+1:]; !strings.Contains(tail, "ORDER BY") {
						sort.Strings(rows)
					}
					got[i] = rows
				}
				if len(got[0]) == 0 {
					t.Errorf("%s\nreturns nothing", q)
				}
				if a, b := strings.Join(got[0], "\n"), strings.Join(got[1], "\n"); a != b || strings.HasPrefix(a, "error") {
					plan, _ := memQuery(db, "EXPLAIN (VERBOSE, COSTS OFF) "+q)
					t.Errorf("%s\nlocal:\n%s\nforeign:\n%s\nplan:\n%s", q, a, b, strings.Join(plan, "\n"))
				}
			}
			if (f.pushed > 0) != push {
				t.Errorf("the wrapper took %d conditions", f.pushed)
			}
		})
	}
}

// memStep is a statement and its result: rows joined by a space, or an error.
type memStep struct{ sql, want string }

func runMemSteps(t *testing.T, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, steps []memStep) {
	t.Helper()
	for _, s := range steps {
		rows, err := memQuery(db, s.sql)
		got := strings.Join(rows, " ")
		if err != nil {
			got = err.Error()
		}
		if got != s.want {
			t.Errorf("%s\n got %s\nwant %s", s.sql, got, s.want)
		}
	}
}

// TestForeignScanModifySource reads foreign tables in statements that change a
// local one, and refuses foreign targets (P8).
func TestForeignScanModifySource(t *testing.T) {
	for _, push := range []bool{false, true} {
		_, db := startMemFdw(t, push)
		memExec(t, db, foreignShapeObjects("rem", "foreign")...)
		memExec(t, db, "CREATE TABLE tgt(id int, n int, t text)")
		fill := "DELETE FROM tgt; INSERT INTO tgt VALUES (1, 0, 'x'), (2, 0, 'y'), (3, 0, 'z')"
		const state = "SELECT * FROM tgt ORDER BY id, n, t"
		runMemSteps(t, db, []memStep{
			{"INSERT INTO tgt SELECT id, n, t FROM a WHERE id < 3 RETURNING t", "a1 a2"},
			{fill, ""},
			{"UPDATE tgt SET t = a.t, n = a.n FROM a WHERE a.id = tgt.id AND a.n < 30", ""},
			{state, "1|10|a1 2|20|a2 3|0|z"},
			{"UPDATE tgt SET n = b.n FROM a, b WHERE a.id = b.id AND b.id = tgt.id AND b.n = 31 RETURNING tgt.id, a.t, b.ctid", "3|~|(0,2)"},
			{"UPDATE tgt SET n = (SELECT max(n) FROM b WHERE b.id = tgt.id) WHERE id > 1", ""},
			{state, "1|10|a1 2|20|a2 3|32|z"},
			{"DELETE FROM tgt USING a, b WHERE a.id = b.id AND tgt.id = a.id AND b.n = 20", ""},
			{state, "1|10|a1 3|32|z"},
			{"DELETE FROM tgt WHERE id IN (SELECT id FROM b)", ""},
			{state, "1|10|a1"},
			{fill, ""},
			{`MERGE INTO tgt USING a ON a.id = tgt.id
				WHEN MATCHED AND a.t IS NULL THEN DELETE
				WHEN MATCHED THEN UPDATE SET t = a.t
				WHEN NOT MATCHED THEN INSERT VALUES (a.id, a.n, a.t)`, ""},
			{state, "1|0|a1 2|0|a2 4|~|a4 5|50|a5"},
			{"UPDATE tgt SET n = 7 FROM part WHERE part.id = tgt.id", ""},
			{"SELECT id FROM tgt WHERE n = 7 ORDER BY id", "1 5"},
			{fill, ""},
			{"INSERT INTO tgt SELECT id, n, t FROM part WHERE id > 14 ON CONFLICT DO NOTHING", ""},
			{"SELECT id FROM tgt WHERE id > 14 ORDER BY id", "15 21 25"},

			{"INSERT INTO a VALUES (1)", `pq: cannot insert into foreign table "a" (0A000)`},
			{"INSERT INTO part VALUES (1)", `pq: cannot insert into foreign table "part1" (0A000)`},
			{"INSERT INTO part VALUES (22)", ""},
			{"UPDATE a SET n = 1", `pq: cannot update foreign table "a" (0A000)`},
			{"UPDATE part SET n = 1", `pq: cannot update foreign table "part1" (0A000)`},
			{"DELETE FROM a", `pq: cannot delete from foreign table "a" (0A000)`},
			{"DELETE FROM part", `pq: cannot delete from foreign table "part1" (0A000)`},
			{"UPDATE part SET n = tgt.n FROM tgt WHERE tgt.id = part.id", `pq: cannot update foreign table "part1" (0A000)`},
			{"DELETE FROM part USING tgt WHERE tgt.id = part.id", `pq: cannot delete from foreign table "part1" (0A000)`},
			{"DELETE FROM inh", `pq: cannot delete from foreign table "inhc" (0A000)`},
			{"MERGE INTO a USING tgt ON a.id = tgt.id WHEN MATCHED THEN DELETE", `pq: cannot execute MERGE on relation "a" (0A000)`},
			{"TRUNCATE rem.a", `pq: cannot truncate foreign table "a" (0A000)`},
		})
	}
}

// TestForeignScanCtidAndTableoid reads the system columns of foreign rows.
func TestForeignScanCtidAndTableoid(t *testing.T) {
	_, db := startMemFdw(t, true)
	memExec(t, db, foreignShapeObjects("rem", "foreign")...)
	runMemSteps(t, db, []memStep{
		{"SELECT ctid, id FROM a WHERE id < 3", "(0,1)|1 (0,2)|2"},
		{"SELECT a.ctid, b.ctid, b.t FROM a JOIN b ON a.id = b.id ORDER BY b.t", "(0,2)|(0,1)|b2 (0,3)|(0,2)|b3 (0,3)|(0,3)|b3x"},
		{"SELECT a.id, b.ctid FROM a LEFT JOIN b ON a.id = b.id WHERE a.id < 3 ORDER BY 1", "1|~ 2|(0,1)"},
		{"SELECT id FROM a WHERE ctid = '(0,4)'", "4"},
		{"SELECT ctid, tableoid::regclass, id FROM part WHERE id > 4 AND id < 22 ORDER BY id", "(0,2)|part1|5 (0,1)|part2|11 (0,2)|part2|15 (0,1)|part3|21"},
		{"SELECT tableoid::regclass, t FROM a WHERE id = 1", "a|a1"},
		{"SELECT x.tableoid::regclass, y.tableoid::regclass FROM a x JOIN b y ON x.id = y.id WHERE x.id = 2", "a|b"},
	})
}

// TestForeignScanLifecycle counts what the executor calls: one begin and one
// end for each scan however it finishes, and a rescan for a repeated input.
func TestForeignScanLifecycle(t *testing.T) {
	f, db := startMemFdw(t, true)
	memExec(t, db, "SET search_path = rem, public", "SET enable_hashjoin = off", "SET enable_mergejoin = off", "SET enable_material = off")
	events := func(q, wantErr, want string) {
		t.Helper()
		f.take()
		_, err := memQuery(db, q)
		if got := fmt.Sprint(err); wantErr != "" && got != wantErr || wantErr == "" && err != nil {
			t.Errorf("%s: error %s, want %s", q, got, wantErr)
		}
		if got := f.take(); got != want {
			t.Errorf("%s\n got %s\nwant %s", q, got, want)
		}
	}
	events("SELECT * FROM a LIMIT 1", "", "begin(a) end(a)")
	events("EXPLAIN SELECT * FROM a", "", "")
	events("EXPLAIN ANALYZE SELECT * FROM a", "", "begin(a) end(a)")
	events("SELECT id, (SELECT max(n) FROM b WHERE b.id = c.id) FROM c", "",
		"begin(c) begin(b) rescan(b) rescan(b) end(c) end(b)")
	events("SELECT id FROM a WHERE 1/(id-3) > 5", "pq: division by zero (22012)", "begin(a) end(a)")
	f.failAt["a"] = 2
	events("SELECT * FROM a", "pq: connection lost (HV000)", "begin(a) end(a)")
	events("SELECT a.id FROM a JOIN b ON a.id = b.id ORDER BY 1", "pq: connection lost (HV000)", "begin(a) begin(b) rescan(b) end(a) end(b)")
	delete(f.failAt, "a")
	f.failBegin = "b"
	events("SELECT * FROM b", "pq: could not connect (08001)", "begin(b)")
	f.failBegin = ""
	events("SELECT * FROM a, b", "", "begin(a) begin(b) rescan(b) rescan(b) rescan(b) rescan(b) end(a) end(b)")
}

// TestForeignScanCursors keeps foreign scans open in portals.
func TestForeignScanCursors(t *testing.T) {
	f, db := startMemFdw(t, true)
	memExec(t, db, "SET search_path = rem, public")
	f.take()
	memExec(t, db, "BEGIN", "DECLARE c1 CURSOR FOR SELECT id FROM a", "DECLARE c2 SCROLL CURSOR FOR SELECT id, t FROM b ORDER BY id DESC, t")
	runMemSteps(t, db, []memStep{
		{"FETCH 2 FROM c1", "1 2"},
		{"FETCH 1 FROM c2", "6|b6"},
		{"FETCH 2 FROM c1", "3 4"},
		{"FETCH 3 FROM c2", "3|b3 3|b3x 2|b2"},
		{"FETCH BACKWARD 1 FROM c2", "3|b3x"},
		{"FETCH ALL FROM c1", "5"},
		{"CLOSE c1", ""},
	})
	memExec(t, db, "COMMIT")
	if got := f.take(); strings.Count(got, "begin") != 2 || strings.Count(got, "end") != 2 {
		t.Errorf("events %s", got)
	}
	memExec(t, db, "BEGIN", "DECLARE c3 CURSOR WITH HOLD FOR SELECT id FROM a WHERE id > 3", "COMMIT")
	runMemSteps(t, db, []memStep{{"FETCH ALL FROM c3", "4 5"}, {"CLOSE c3", ""}})
	// A rollback closes the cursor and its scan.
	memExec(t, db, "BEGIN", "DECLARE c4 CURSOR FOR SELECT id FROM a")
	runMemSteps(t, db, []memStep{{"FETCH 1 FROM c4", "1"}})
	memExec(t, db, "ROLLBACK")
	if f.open != 0 {
		t.Errorf("%d scans open after ROLLBACK", f.open)
	}
}

// TestForeignScanPrepared runs prepared statements over both protocols and
// functions, whose plans outlive one execution.
func TestForeignScanPrepared(t *testing.T) {
	f, db := startMemFdw(t, true)
	memExec(t, db, "SET search_path = rem, public",
		"PREPARE p(int) AS SELECT t FROM a WHERE id = $1",
		`CREATE FUNCTION fsum(lim int) RETURNS int LANGUAGE plpgsql AS $$
			DECLARE r record; s int := 0; k int;
			BEGIN
				FOR r IN SELECT id, n FROM a WHERE id < lim LOOP s := s + r.id; END LOOP;
				SELECT count(*) INTO k FROM a JOIN b USING (id) WHERE a.id < lim;
				RETURN s * 100 + k;
			END $$`,
		"CREATE FUNCTION fsql(k int) RETURNS SETOF text LANGUAGE sql AS $$ SELECT t FROM rem.b WHERE id = k ORDER BY t $$")
	runMemSteps(t, db, []memStep{
		{"EXECUTE p(1)", "a1"}, {"EXECUTE p(5)", "a5"}, {"EXECUTE p(9)", ""},
		{"SELECT fsum(3)", "301"}, {"SELECT fsum(6)", "1503"}, {"SELECT fsum(6)", "1503"},
		{"SELECT * FROM fsql(3)", "b3 b3x"},
		{"DO $$ BEGIN PERFORM * FROM a; END $$", ""},
	})
	st, err := db.Prepare("SELECT a.t, b.t FROM a LEFT JOIN b ON a.id = b.id WHERE a.id = $1")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for arg, want := range map[int]string{2: "a2|b2", 1: "a1|~"} {
		rows, err := st.Query(arg)
		if err != nil {
			t.Fatal(err)
		}
		var x, y sql.NullString
		if !rows.Next() || rows.Scan(&x, &y) != nil {
			t.Fatalf("no row for %d: %v", arg, rows.Err())
		}
		if got := x.String + "|" + map[bool]string{true: y.String, false: "~"}[y.Valid]; got != want {
			t.Errorf("%d: got %s, want %s", arg, got, want)
		}
		rows.Close()
	}
	if rows, err := memQuery(db, "SELECT id::text FROM a WHERE id > $1 AND n > $2", 1, 20); err != nil || strings.Join(rows, " ") != "3 5" {
		t.Errorf("parameters: %v %v", rows, err)
	}
	if rows, err := memQuery(db, "UPDATE loc.b SET t = a.t FROM a WHERE a.id = b.id AND a.id = $1 RETURNING b.t", 2); err != nil || strings.Join(rows, " ") != "a2" {
		t.Errorf("UPDATE: %v %v", rows, err)
	}
	// A plan with a foreign scan is not kept: the next one uses the new options.
	const q = "SELECT count(*) FROM a WHERE n > 0"
	runMemSteps(t, db, []memStep{{q, "4"}, {"ALTER SERVER mem OPTIONS (SET push 'false')", ""}, {q, "4"}})
	plan, err := memQuery(db, "EXPLAIN (COSTS OFF) "+q)
	if err != nil || !strings.Contains(strings.Join(plan, "\n"), "Filter: (n > 0)") {
		t.Errorf("plan after ALTER SERVER: %v %v", plan, err)
	}
	if f.open != 0 {
		t.Errorf("%d scans open", f.open)
	}
}

// TestForeignScanUsers checks who reads a foreign table: the current user, or
// the owner of the view it is in.
func TestForeignScanUsers(t *testing.T) {
	f, db := startMemFdw(t, true)
	memExec(t, db, "GRANT USAGE ON SCHEMA rem TO alice, bob", "SET search_path = rem, public",
		"GRANT SELECT ON a TO alice", "GRANT CREATE ON SCHEMA rem TO alice",
		"SET ROLE alice", "CREATE VIEW va AS SELECT * FROM a", "GRANT SELECT ON va TO bob",
		"CREATE VIEW vi WITH (security_invoker) AS SELECT * FROM a", "GRANT SELECT ON vi TO bob", "RESET ROLE")
	oids, err := memQuery(db, "SELECT oid FROM pg_roles WHERE rolname IN ('postgres','alice','bob') ORDER BY rolname")
	if err != nil || len(oids) != 3 {
		t.Fatalf("roles: %v %v", oids, err)
	}
	alice, _, postgres := oids[0], oids[1], oids[2]
	for _, c := range []struct{ role, sql, user, want string }{
		{"postgres", "SELECT id FROM a WHERE id = 1", postgres, "1"},
		{"alice", "SELECT id FROM a WHERE id = 1", alice, "1"},
		{"bob", "SELECT id FROM va WHERE id = 1", alice, "1"},
		{"postgres", "SELECT id FROM va WHERE id = 1", alice, "1"},
		{"postgres", "SELECT id FROM vi WHERE id = 1", postgres, "1"},
		{"bob", "SELECT id FROM vi WHERE id = 1", "", "pq: permission denied for foreign table a (42501)"},
		{"bob", "SELECT id FROM a WHERE id = 1", "", "pq: permission denied for foreign table a (42501)"},
	} {
		memExec(t, db, "SET ROLE "+c.role)
		f.users = nil
		runMemSteps(t, db, []memStep{{c.sql, c.want}})
		if c.user != "" && (len(f.users) == 0 || fmt.Sprint(f.users[len(f.users)-1]) != c.user) {
			t.Errorf("%s as %s: users %v, want %s", c.sql, c.role, f.users, c.user)
		}
	}
}

// TestForeignScanRowMarks passes the strongest locking clause to the wrapper.
func TestForeignScanRowMarks(t *testing.T) {
	f, db := startMemFdw(t, true)
	memExec(t, db, foreignShapeObjects("rem", "foreign")...)
	for _, c := range []struct{ sql, want string }{
		{"SELECT * FROM a", ""},
		{"SELECT * FROM a FOR UPDATE", "a:UPDATE"},
		{"SELECT * FROM a FOR SHARE", "a:SHARE"},
		{"SELECT * FROM a, b FOR SHARE OF b", "b:SHARE"},
		{"SELECT * FROM a, b FOR KEY SHARE OF a FOR UPDATE OF a", "a:UPDATE"},
		{"SELECT * FROM (SELECT * FROM a) s FOR UPDATE", "a:UPDATE"},
		{"SELECT * FROM va FOR UPDATE", "a:UPDATE"},
		{"SELECT * FROM va v, b FOR SHARE OF b, v", "a:SHARE b:SHARE"},
		{"SELECT * FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.id = a.id LIMIT 1) FOR SHARE", "a:SHARE"},
		{"SELECT * FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.id = a.id) FOR SHARE", "a:SHARE"},
		{"SELECT * FROM a WHERE NOT EXISTS (SELECT 1 FROM b WHERE b.id = a.id) FOR SHARE", "a:SHARE"},
		{"SELECT * FROM a WHERE id IN (SELECT id FROM b) FOR SHARE", "a:SHARE"},
		{"SELECT * FROM a WHERE EXISTS (SELECT 1 FROM b, part WHERE b.id = a.id AND part.id = b.id) FOR UPDATE", "a:UPDATE"},
		{"WITH w AS (SELECT * FROM a) SELECT w.id FROM w, b FOR SHARE", "b:SHARE"},
		{"SELECT * FROM (SELECT * FROM a FOR UPDATE) s, b", "a:UPDATE"},
		{"SELECT * FROM part FOR NO KEY UPDATE", "part1:NO KEY UPDATE part2:NO KEY UPDATE"},
	} {
		f.marks = nil
		if _, err := memQuery(db, c.sql); err != nil {
			t.Errorf("%s: %v", c.sql, err)
		}
		sort.Strings(f.marks)
		if got := strings.Join(f.marks, " "); got != c.want {
			t.Errorf("%s: marks %q, want %q", c.sql, got, c.want)
		}
	}
}

// TestForeignScanExplain checks the wrapper's own lines in every format.
func TestForeignScanExplain(t *testing.T) {
	_, db := startMemFdw(t, true)
	memExec(t, db, "SET search_path = rem, public")
	explain := func(opts, q, want string) {
		t.Helper()
		rows, err := memQuery(db, "EXPLAIN "+opts+" "+q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			return
		}
		if got := strings.Join(rows, "\n"); got != want {
			t.Errorf("%s %s\n got:\n%s\nwant:\n%s", q, opts, got, want)
		}
	}
	explain("", "SELECT t FROM a WHERE id = 3 AND t IS NULL", `Foreign Scan on a  (cost=100.00..200.00 rows=1 width=32)
  Filter: (t IS NULL)
  Memory Conds: id`)
	explain("(COSTS OFF)", "SELECT t FROM a x ORDER BY id", `Foreign Scan on a x
  Memory Conds: `)
	explain("(COSTS OFF, VERBOSE)", "SELECT x.t, b.n FROM a x JOIN b ON x.id = b.id WHERE x.n > 1", `Hash Join
  Output: x.t, b.n
  Hash Cond: (b.id = x.id)
  ->  Foreign Scan on rem.b
        Output: b.id, b.n, b.t
        Memory Conds: 
        Memory Rows: 4
  ->  Hash
        Output: x.t, x.id
        ->  Foreign Scan on rem.a x
              Output: x.t, x.id
              Memory Conds: n
              Memory Rows: 5`)
	explain("(COSTS OFF, ANALYZE, TIMING OFF, SUMMARY OFF, BUFFERS OFF)", "SELECT t FROM a WHERE id > 3 AND t IS NULL", `Foreign Scan on a (actual rows=0.00 loops=1)
  Filter: (t IS NULL)
  Rows Removed by Filter: 2
  Memory Conds: id`)
	explain("(COSTS OFF, FORMAT JSON)", "SELECT t FROM a x WHERE id > 3", `[
  {
    "Plan": {
      "Alias": "x",
      "Disabled": false,
      "Memory Conds": "id",
      "Node Type": "Foreign Scan",
      "Operation": "Select",
      "Plan Rows": 333,
      "Plan Width": 32,
      "Relation Name": "a",
      "Startup Cost": 100,
      "Total Cost": 200
    }
  }
]`)
	explain("(COSTS OFF, VERBOSE, FORMAT YAML)", "SELECT t FROM a WHERE id > 3 AND t IS NULL", `- Plan:
    Alias: "a"
    Disabled: false
    Filter: "(a.t IS NULL)"
    Memory Conds: "id"
    Memory Rows: 5
    Node Type: "Foreign Scan"
    Operation: "Select"
    Output:
      - "t"
    Plan Rows: 2
    Plan Width: 32
    Relation Name: "a"
    Schema: "rem"
    Startup Cost: 100
    Total Cost: 200`)
	explain("(COSTS OFF, FORMAT XML)", "SELECT t FROM a WHERE id > 3", `<explain xmlns="http://www.postgresql.org/2009/explain">
  <Query>
    <Plan>
      <Alias>a</Alias>
      <Disabled>false</Disabled>
      <Memory-Conds>id</Memory-Conds>
      <Node-Type>Foreign Scan</Node-Type>
      <Operation>Select</Operation>
      <Plan-Rows>333</Plan-Rows>
      <Plan-Width>32</Plan-Width>
      <Relation-Name>a</Relation-Name>
      <Startup-Cost>100</Startup-Cost>
      <Total-Cost>200</Total-Cost>
    </Plan>
  </Query>
</explain>`)
	explain("(COSTS OFF)", "SELECT t FROM a FOR UPDATE", `LockRows
  ->  Foreign Scan on a
        Memory Conds: `)
}

// TestForeignScanJoinMethods runs the joins again with each join method, and
// where a parallel plan would be cheap.
func TestForeignScanJoinMethods(t *testing.T) {
	_, db := startMemFdw(t, true)
	memExec(t, db, foreignShapeObjects("loc", "local")...)
	memExec(t, db, foreignShapeObjects("rem", "foreign")...)
	off := func(names ...string) (s []string) {
		for _, n := range names {
			s = append(s, "SET "+n+" = off")
		}
		return s
	}
	for _, settings := range [][]string{
		off("enable_hashjoin", "enable_mergejoin"),
		off("enable_hashjoin", "enable_mergejoin", "enable_material", "enable_memoize"),
		off("enable_hashjoin", "enable_nestloop", "enable_hashagg"),
		off("enable_mergejoin", "enable_nestloop", "enable_sort"),
		{"SET parallel_setup_cost = 0", "SET parallel_tuple_cost = 0", "SET min_parallel_table_scan_size = 0"},
	} {
		memExec(t, db, "RESET ALL")
		memExec(t, db, settings...)
		for _, q := range foreignShapes {
			if strings.Contains(q, "FOR ") || strings.Contains(q, "t17") {
				continue
			}
			var got [2]string
			for i, schema := range []string{"loc", "rem"} {
				memExec(t, db, "SET search_path = "+schema+", public")
				rows, err := memQuery(db, q)
				if err != nil {
					rows = []string{err.Error()}
				}
				sort.Strings(rows)
				got[i] = strings.Join(rows, "\n")
			}
			if got[0] != got[1] {
				t.Errorf("%v\n%s\nlocal:\n%s\nforeign:\n%s", settings, q, got[0], got[1])
			}
		}
	}
}

// TestForeignScanCopyAndWarnings uses the paths that lib/pq cannot show: COPY
// and the warnings of ANALYZE.
func TestForeignScanCopyAndWarnings(t *testing.T) {
	f, db := startMemFdw(t, true)
	memExec(t, db, foreignShapeObjects("rem", "foreign")...)
	conn := dialAndComplete(t, f.addr)
	defer conn.Close()
	mustRun(t, conn, "SET search_path = rem, public")
	const skip = `N WARNING skipping "%s" --- cannot analyze this foreign table / `
	for _, c := range []struct{ sql, want string }{
		{"COPY (SELECT id, t FROM a WHERE id < 3) TO STDOUT", "H / d / d / c / C COPY 2 / Z I"},
		{"SELECT 1; COPY (SELECT id, t FROM a WHERE id < 3) TO STDOUT", "T / D 1 / C SELECT 1 / H / d / d / c / C COPY 2 / Z I"},
		{"COPY rem.a FROM STDIN", `E 0A000 cannot insert into foreign table "a" / Z I`},
		{"ANALYZE a", fmt.Sprintf(skip, "a") + "C ANALYZE / Z I"},
		{"ANALYZE part", fmt.Sprintf(skip+skip, "part1", "part2") + "C ANALYZE / Z I"},
		// expand_vacuum_rel includes the children.
		{"ANALYZE inh", fmt.Sprintf(skip, "inhc") + "C ANALYZE / Z I"},
	} {
		wantTrace(t, conn, c.sql, c.want)
	}
}

// TestForeignScanUtility covers statements that are not queries.
func TestForeignScanUtility(t *testing.T) {
	_, db := startMemFdw(t, true)
	memExec(t, db, foreignShapeObjects("rem", "foreign")...)
	runMemSteps(t, db, []memStep{
		{"ANALYZE part", ""}, {"ANALYZE a", ""}, {"VACUUM (ANALYZE) part", ""},
		{"CREATE TABLE ctas AS SELECT id FROM a WHERE id < 3", ""},
		{"SELECT id FROM ctas ORDER BY 1", "1 2"},
		{"CREATE MATERIALIZED VIEW mv AS SELECT a.id, b.t FROM a JOIN b USING (id)", ""},
		{"REFRESH MATERIALIZED VIEW mv", ""},
		{"SELECT * FROM mv ORDER BY t", "2|b2 3|b3 3|b3x"},
	})
}
