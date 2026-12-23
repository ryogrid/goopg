package testport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_StatementPermissions: all rights that a statement needs are checked
// before it runs (ExecCheckPermissions), also for relations that the plan does
// not read, by column where the table right is missing, and for EXPLAIN. The
// expected answers are those of PostgreSQL 18.3.
func TestPort_StatementPermissions(t *testing.T) {
	c := newCluster(t, "stmtperm")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	db, conn := scConn(t, c, ctx)
	defer db.Close()
	defer conn.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		"CREATE ROLE sp_nob", "CREATE ROLE sp_own", "CREATE ROLE sp_grp", "GRANT sp_grp TO sp_nob", "GRANT CREATE ON SCHEMA public TO sp_nob",
		"CREATE TABLE sec (id int, s text)", "INSERT INTO sec VALUES (1, 'a')",
		"CREATE TABLE mine (id int PRIMARY KEY, v text)", "INSERT INTO mine VALUES (1, 'a')", "GRANT ALL ON mine TO sp_nob",
		"CREATE TABLE upd (id int, s text)", "INSERT INTO upd VALUES (1, 'a')", "GRANT INSERT, UPDATE, DELETE ON upd TO sp_nob",
		"CREATE TABLE ups (id int PRIMARY KEY, k int)", "GRANT INSERT, UPDATE ON ups TO sp_nob",
		"CREATE TABLE colp (id int, k int, s text)", "INSERT INTO colp VALUES (1, 1, 'a')",
		"GRANT SELECT (id, k), UPDATE (k), INSERT (id) ON colp TO sp_nob",
		"CREATE TABLE grp (id int)", "GRANT DELETE, SELECT ON grp TO sp_grp",
		"CREATE TABLE par (id int)", "CREATE TABLE chi () INHERITS (par)", "GRANT SELECT ON par TO sp_nob",
		"CREATE TABLE owned (id int, k int, s text)", "INSERT INTO owned VALUES (1, 1, 'a')", "ALTER TABLE owned OWNER TO sp_own",
		"CREATE VIEW vok AS SELECT id, k FROM owned WHERE s = 'a'", "ALTER VIEW vok OWNER TO sp_own",
		"CREATE VIEW vno AS SELECT * FROM owned", "ALTER VIEW vno OWNER TO sp_own",
		"CREATE VIEW vbad AS SELECT * FROM sec", "ALTER VIEW vbad OWNER TO sp_own",
		"CREATE VIEW vinv WITH (security_invoker) AS SELECT * FROM owned", "ALTER VIEW vinv OWNER TO sp_own",
		"CREATE VIEW vnest AS SELECT * FROM vok",
		"GRANT SELECT, UPDATE (k) ON vok TO sp_nob", "GRANT SELECT ON vbad, vinv, vnest TO sp_nob",
		"CREATE MATERIALIZED VIEW mv AS SELECT * FROM owned", "CREATE SEQUENCE sq",
		"PREPARE p AS SELECT * FROM sec", "EXECUTE p",
	} {
		exec(q)
	}
	// run gives the message of the error of q, and undoes what q did.
	run := func(q string) string {
		t.Helper()
		exec("BEGIN")
		defer exec("ROLLBACK")
		_, err := conn.ExecContext(ctx, q)
		if err == nil {
			return ""
		}
		var pe *pq.Error
		if !errors.As(err, &pe) || pe.Code != "42501" || pe.Position != "" {
			t.Errorf("%s: want 42501 without a position, got %v", q, err)
		}
		return err.(*pq.Error).Message
	}
	const no = "permission denied for "
	exec("SET ROLE sp_nob")
	for _, tc := range [][2]string{
		// A right that the plan does not need.
		{"SELECT * FROM sec WHERE false", no + "table sec"},
		{"SELECT mine.id FROM mine LEFT JOIN sec ON false", no + "table sec"},
		{"SELECT * FROM mine WHERE EXISTS (SELECT 1 FROM sec)", no + "table sec"},
		{"EXPLAIN SELECT * FROM sec", no + "table sec"},
		{"EXPLAIN UPDATE sec SET id = 1", no + "table sec"},
		{"CREATE TABLE z AS SELECT * FROM sec", no + "table sec"},
		{"EXECUTE p", no + "table sec"},
		{"DECLARE c CURSOR FOR SELECT * FROM sec", no + "table sec"},
		{"DO $$ BEGIN PERFORM * FROM sec; END $$", no + "table sec"},
		{"WITH c AS (SELECT * FROM sec) SELECT 1", ""}, // nothing plans it
		{"WITH c AS (SELECT * FROM sec) SELECT * FROM c", no + "table sec"},
		{"SELECT last_value FROM sq", no + "sequence sq"},
		// Reading the table that is changed.
		{"UPDATE upd SET s = 'x'", ""},
		{"UPDATE upd SET s = 'x' WHERE id = 1", no + "table upd"},
		{"UPDATE upd SET id = id + 1", no + "table upd"},
		{"UPDATE upd SET s = 'x' RETURNING id", no + "table upd"},
		{"DELETE FROM upd", ""},
		{"DELETE FROM upd WHERE id = 1", no + "table upd"},
		{"DELETE FROM upd RETURNING 1", ""},
		{"INSERT INTO upd VALUES (2, 'b')", ""},
		{"INSERT INTO upd VALUES (2, 'b') RETURNING id", no + "table upd"},
		{"WITH d AS (DELETE FROM upd RETURNING id) SELECT * FROM d", no + "table upd"},
		{"INSERT INTO ups VALUES (1, 2) ON CONFLICT DO NOTHING", ""},
		{"INSERT INTO ups VALUES (1, 2) ON CONFLICT (id) DO NOTHING", no + "table ups"},
		{"MERGE INTO sec USING mine ON sec.id = mine.id WHEN MATCHED THEN DELETE", no + "table sec"},
		{"MERGE INTO sec USING mine ON sec.id = mine.id WHEN MATCHED THEN UPDATE SET s = 'x'", no + "table sec"},
		{"MERGE INTO upd USING mine ON upd.id = mine.id WHEN MATCHED THEN DELETE", no + "table upd"},
		{"MERGE INTO colp t USING mine m ON t.id = m.id WHEN NOT MATCHED THEN INSERT (id) VALUES (v::int)", ""},
		{"MERGE INTO mine USING mine m ON mine.id = m.id WHEN MATCHED THEN DELETE", ""},
		{"SELECT * FROM par FOR UPDATE", no + "table par"},
		{"DELETE FROM grp WHERE id = 1", ""}, // by a group
		// Rights on columns.
		{"SELECT id, k FROM colp WHERE k = 1 ORDER BY id", ""},
		{"SELECT count(*) FROM colp", ""},
		{"SELECT public.colp.id FROM public.colp", ""},
		{"SELECT public.colp.id FROM colp", ""},
		{"SELECT public.colp.s FROM colp", no + "table colp"},
		{"SELECT s FROM colp", no + "table colp"},
		{"SELECT id FROM colp WHERE s = 'a'", no + "table colp"},
		{"SELECT id AS s FROM colp ORDER BY s", ""},
		{"SELECT id FROM colp ORDER BY colp.s", no + "table colp"},
		{"SELECT * FROM colp", no + "table colp"},
		{"SELECT colp FROM colp", no + "table colp"},
		{"SELECT ctid FROM colp", no + "table colp"},
		{"SELECT 1 FROM colp a JOIN colp b USING (id)", ""},
		{"SELECT 1 FROM colp a JOIN colp b USING (s)", no + "table colp"},
		{"SELECT 1 FROM colp a NATURAL JOIN colp b", no + "table colp"},
		{"SELECT j.id FROM (colp a JOIN mine b USING (id)) j", ""},
		{"SELECT id FROM (SELECT * FROM colp) q", no + "table colp"},
		{"SELECT (SELECT max(colp.k) FROM mine) FROM colp GROUP BY id", ""},
		{"SELECT (SELECT s) FROM colp", no + "table colp"},
		{"UPDATE colp SET k = k + 1 WHERE id = 1", ""},
		{"UPDATE colp SET id = 1", no + "table colp"},
		{"INSERT INTO colp (id) VALUES (3)", ""},
		{"INSERT INTO colp VALUES (3)", ""},
		{"INSERT INTO colp VALUES (3, 3)", no + "table colp"},
		{"SELECT id FROM colp FOR UPDATE", ""},
		// Children count as their parent.
		{"SELECT * FROM par", ""},
		{"SELECT * FROM chi", no + "table chi"},
		// The owner's rights below a view, and the user's on it.
		{"SELECT * FROM vok", ""},
		{"SELECT * FROM vnest", ""},
		{"SELECT * FROM vno", no + "view vno"},
		{"SELECT * FROM vbad", no + "table sec"},
		{"SELECT * FROM vinv", no + "table owned"},
		{"SELECT * FROM mv", no + "materialized view mv"},
		{"UPDATE vok SET k = 2 WHERE id = 1", ""},
		{"UPDATE vok SET id = 2", no + "view vok"},
		{"DELETE FROM vok", no + "view vok"},
		{"REFRESH MATERIALIZED VIEW mv", no + "materialized view mv"},
		{"REFRESH MATERIALIZED VIEW mv WITH NO DATA", no + "materialized view mv"},
		{"CREATE MATERIALIZED VIEW own AS SELECT 1 AS a; REFRESH MATERIALIZED VIEW own; SELECT * FROM own", ""},
		{"GRANT SELECT (id) ON sec TO sp_nob", no + `column "id" of relation "sec"`},
	} {
		if got := run(tc[0]); got != tc[1] {
			t.Errorf("%s:\n got %q\nwant %q", tc[0], got, tc[1])
		}
	}
	exec("RESET ROLE")
	// A superuser has the rights of the view's owner below a view, too, and a
	// materialized view is refreshed with those of its owner.
	for _, tc := range [][2]string{
		{"SELECT * FROM vbad", no + "table sec"},
		{"SELECT * FROM sec", ""},
		{"EXECUTE p", ""},
		{"ALTER MATERIALIZED VIEW mv OWNER TO sp_own; REFRESH MATERIALIZED VIEW mv", ""},
		{"ALTER MATERIALIZED VIEW mv OWNER TO sp_nob; REFRESH MATERIALIZED VIEW mv", no + "table owned"},
	} {
		if got := run(tc[0]); got != tc[1] {
			t.Errorf("superuser: %s:\n got %q\nwant %q", tc[0], got, tc[1])
		}
	}
}
