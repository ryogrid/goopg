package testport

import (
	"strings"
	"testing"
)

// After DROP COLUMN whatever names a column by its number has to mean the same
// column: in the session, after a rollback and after a restart.
func TestPort_DropColumnRenumbers(t *testing.T) {
	c := newRewriteCluster(t, "drop-column-renumber")
	for _, s := range []string{
		`CREATE TABLE s (x int, a int, b int, c int, d serial, e int GENERATED ALWAYS AS IDENTITY)`,
		`INSERT INTO s (x, a, b, c) SELECT g, g, g % 5, g % 7 FROM generate_series(1, 1000) g`,
		`CREATE TABLE f (z int, q int)`,
		`CREATE UNIQUE INDEX s_cbd ON s (c, b, d) INCLUDE (e)`,
		`ALTER TABLE s ADD CONSTRAINT su UNIQUE (d)`,
		`ALTER TABLE f ADD FOREIGN KEY (q) REFERENCES s (d)`,
		`ALTER TABLE s ADD PRIMARY KEY (a)`,
		`CREATE VIEW v AS SELECT b, c FROM s`,
		`CREATE STATISTICS st ON b, c FROM s`,
		`CREATE PUBLICATION pp FOR TABLE s (a, c)`,
		`CREATE ROLE rr`,
		`GRANT SELECT (b) ON s TO rr`,
		`COMMENT ON COLUMN s.c IS 'on c'`,
		`COMMENT ON COLUMN s.x IS 'on x'`,
		`ANALYZE s`,
	} {
		mustSQL(t, c, s)
	}
	run := func(sql string) string {
		t.Helper()
		res, err := c.PSQL("-Atqc", sql)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%s: %v %s", sql, err, res.Stderr)
		}
		return strings.ReplaceAll(strings.TrimSpace(res.Stdout), "\n", " ")
	}
	const comment = `SELECT objsubid, description FROM pg_description WHERE objoid = 's'::regclass ORDER BY 1`
	checks := []struct{ sql, before, after string }{
		{`SELECT indexrelid::regclass, indkey FROM pg_index WHERE indrelid = 's'::regclass ORDER BY indexrelid::regclass::text`, "s_cbd|4 3 5 6 s_pkey|2 su|5", "s_cbd|3 2 4 5 s_pkey|1 su|4"},
		{`SELECT conname, conkey, confkey FROM pg_constraint WHERE conname IN ('su', 'f_q_fkey', 's_d_not_null') ORDER BY 1`, "f_q_fkey|{2}|{5} s_d_not_null|{5}| su|{5}|", "f_q_fkey|{2}|{4} s_d_not_null|{4}| su|{4}|"},
		{`SELECT attname, n_distinct FROM pg_stats WHERE tablename = 's' ORDER BY 1`, "a|-1 b|5 c|7 d|-1 e|-1 x|-1", "a|-1 b|5 c|7 d|-1 e|-1"},
		{`SELECT attname FROM pg_attribute WHERE attrelid = 's'::regclass AND attacl IS NOT NULL`, "b", "b"},
		{`SELECT prattrs FROM pg_publication_rel`, "2 4", "1 3"},
		{`SELECT pg_get_statisticsobjdef(oid) LIKE '% ON b, c FROM %' FROM pg_statistic_ext`, "t", "t"},
		{`SELECT pg_get_serial_sequence('s', 'd'), pg_get_serial_sequence('s', 'e')`, "public.s_d_seq|public.s_e_seq", "public.s_d_seq|public.s_e_seq"},
		{`SELECT objid::regclass, refobjsubid, deptype FROM pg_depend WHERE classid = 'pg_class'::regclass AND refobjid = 's'::regclass AND objid::regclass::text LIKE '%seq' ORDER BY objid::regclass::text`, "s_d_seq|5|a s_e_seq|6|i", "s_d_seq|4|a s_e_seq|5|i"},
		{`SELECT * FROM v WHERE b = 3 AND c = 1 LIMIT 1`, "3|1", "3|1"},
		{`SET enable_seqscan = off; SELECT b FROM s WHERE d = 77; SELECT a FROM s WHERE c = 0 AND b = 2 AND d = 77; SELECT d FROM s WHERE a = 77`, "2 77 77", "2 77 77"},
	}
	verify := func(when string, after bool) {
		t.Helper()
		for _, q := range checks {
			want := q.before
			if after {
				want = q.after
			}
			if got := run(q.sql); got != want {
				t.Errorf("%s: %s\n got %s\nwant %s", when, q.sql, got, want)
			}
		}
	}
	verify("before", false)
	mustSQL(t, c, `BEGIN; DROP VIEW v; ALTER TABLE s DROP x; ALTER TABLE s DROP b; ROLLBACK`)
	verify("after the rollback", false)
	if got, want := run(comment), "1|on x 4|on c"; got != want {
		t.Errorf("comments after the rollback: %s, want %s", got, want)
	}
	mustSQL(t, c, `ALTER TABLE s DROP x`)
	verify("after the drop", true)
	if got, want := run(comment), "3|on c"; got != want {
		t.Errorf("comments: %s, want %s", got, want)
	}
	for _, kill := range []bool{false, true} {
		restartAfter(t, c, kill)
		verify("after a restart", true)
	}
	for _, s := range []string{`INSERT INTO s (a, b, c, d) VALUES (5000, 1, 1, 77)`, `INSERT INTO s (a, b, c) VALUES (77, 1, 1)`} {
		if res, err := c.PSQL("-c", s); err == nil && res.ExitCode == 0 {
			t.Errorf("%s: accepted a duplicate after the restart", s)
		}
	}
	if res, err := c.PSQL("-c", `SET ROLE rr`, "-c", `SELECT c FROM s`); err == nil && res.ExitCode == 0 {
		t.Error("the privilege on b lets rr read c")
	}
}
