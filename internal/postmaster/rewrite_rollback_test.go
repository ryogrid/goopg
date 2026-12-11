package postmaster

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestRolledBackTableRewriteKeepsRows pins M0149-0105 against PG 18.3: a
// DROP COLUMN or ALTER COLUMN TYPE that is rolled back — by ROLLBACK, or by
// ROLLBACK TO a savepoint taken before it — leaves the table's rows, column
// list and indexes as they were (PG rewrites into a new relfilenode and keeps
// the old one until commit; DROP COLUMN only sets attisdropped). goopg
// rewrote the heap in place, so the rolled-back statement emptied the table.
// TRUNCATE inside a rolled-back savepoint is the same undo and had the same
// loss; a released savepoint's rewrite belongs to its parent and is not
// undone by a later sibling's ROLLBACK TO.
func TestRolledBackTableRewriteKeepsRows(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()

	exec := func(sql string) {
		t.Helper()
		writeQuery(t, conn, sql)
		for _, f := range readUntilReady(t, conn) {
			if f.Type == 'E' {
				t.Fatalf("%s: error %q", sql, f.Payload)
			}
		}
	}
	query := func(sql string) string {
		t.Helper()
		writeQuery(t, conn, sql)
		var rows []string
		for _, f := range readUntilReady(t, conn) {
			switch f.Type {
			case 'E':
				t.Fatalf("%s: error %q", sql, f.Payload)
			case libpq.MsgDataRow:
				var cells []string
				for _, c := range decodeDataRow(t, f.Payload) {
					cells = append(cells, string(c))
				}
				rows = append(rows, strings.Join(cells, "|"))
			}
		}
		return strings.Join(rows, ",")
	}
	check := func(sql, want, what string) {
		t.Helper()
		if got := query(sql); got != want {
			t.Errorf("%s: %s = %q, want %q", what, sql, got, want)
		}
	}

	exec("CREATE TABLE rw (a int4, c int4)")
	exec("INSERT INTO rw VALUES (1, 10), (2, 20)")
	exec("CREATE INDEX rw_c ON rw (c)")

	exec("BEGIN; ALTER TABLE rw DROP COLUMN c; ROLLBACK")
	check("SELECT * FROM rw ORDER BY a", "1|10,2|20", "ROLLBACK of DROP COLUMN")
	check("SELECT count(*) FROM pg_indexes WHERE indexname = 'rw_c'", "1", "index dropped with the column comes back")

	exec("BEGIN; SAVEPOINT s; ALTER TABLE rw DROP COLUMN c; ROLLBACK TO s; INSERT INTO rw VALUES (3, 30); COMMIT")
	check("SELECT * FROM rw ORDER BY a", "1|10,2|20,3|30", "ROLLBACK TO before DROP COLUMN")

	exec("BEGIN; ALTER TABLE rw ALTER COLUMN c TYPE int8; ROLLBACK")
	check("SELECT count(*), pg_typeof(min(c))::text FROM rw", "3|integer", "ROLLBACK of ALTER COLUMN TYPE")

	exec("BEGIN; SAVEPOINT s; ALTER TABLE rw ALTER COLUMN c TYPE text; ROLLBACK TO s; COMMIT")
	check("SELECT count(*), pg_typeof(min(c))::text FROM rw", "3|integer", "ROLLBACK TO before ALTER COLUMN TYPE")

	exec("BEGIN; SAVEPOINT s; TRUNCATE rw; ROLLBACK TO s; COMMIT")
	check("SELECT count(*) FROM rw", "3", "ROLLBACK TO before TRUNCATE")

	exec("BEGIN; TRUNCATE rw; INSERT INTO rw VALUES (9, 90); TRUNCATE rw; ROLLBACK")
	check("SELECT a FROM rw ORDER BY a", "1,2,3", "ROLLBACK of two TRUNCATEs restores the first before-image")

	exec("BEGIN; SAVEPOINT a; ALTER TABLE rw DROP COLUMN c; RELEASE a; SAVEPOINT b; ROLLBACK TO b; COMMIT")
	check("SELECT * FROM rw ORDER BY a", "1,2,3", "released DROP COLUMN survives a sibling ROLLBACK TO")
}

// TestRolledBackAddColumnIsUndone pins M0149-0067 against PG 18.3: an ALTER
// TABLE ... ADD COLUMN that is rolled back — by ROLLBACK, or by ROLLBACK TO
// a savepoint taken before it — leaves no column behind (PG's abort
// invalidates the relcache entry, so the old tuple descriptor comes back).
// goopg kept the rolled-back column in its in-memory column list: SELECT *
// showed it, and logical decoding published it
// (019_stream_subxact_ddl_abort).
func TestRolledBackAddColumnIsUndone(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	exec := func(sql string) {
		t.Helper()
		writeQuery(t, conn, sql)
		for _, f := range readUntilReady(t, conn) {
			if f.Type == 'E' {
				t.Fatalf("%s: error %q", sql, f.Payload)
			}
		}
	}
	columns := func(table string) string {
		t.Helper()
		writeQuery(t, conn, "SELECT * FROM "+table+" LIMIT 0")
		var names []string
		for _, f := range readUntilReady(t, conn) {
			switch f.Type {
			case 'E':
				t.Fatalf("SELECT * FROM %s: error %q", table, f.Payload)
			case libpq.MsgRowDescription:
				names = rowDescriptionNames(t, f.Payload)
			}
		}
		return strings.Join(names, ",")
	}

	exec("CREATE TABLE ac (a int4)")
	exec("BEGIN; ALTER TABLE ac ADD COLUMN z int4; ROLLBACK")
	if got := columns("ac"); got != "a" {
		t.Errorf("ROLLBACK of ADD COLUMN: columns %q, want a", got)
	}
	exec("BEGIN; ALTER TABLE ac ADD COLUMN c int4; SAVEPOINT s1; ALTER TABLE ac ADD COLUMN d int4 NOT NULL DEFAULT 1; SAVEPOINT s2; ALTER TABLE ac ADD COLUMN e int4; ROLLBACK TO s1; INSERT INTO ac VALUES (1, 2); COMMIT")
	if got := columns("ac"); got != "a,c" {
		t.Errorf("ROLLBACK TO before two ADD COLUMNs: columns %q, want a,c", got)
	}
	exec("BEGIN; SAVEPOINT a; ALTER TABLE ac ADD COLUMN r int4; RELEASE a; SAVEPOINT b; ROLLBACK TO b; COMMIT")
	if got := columns("ac"); got != "a,c,r" {
		t.Errorf("released ADD COLUMN survives a sibling ROLLBACK TO: columns %q, want a,c,r", got)
	}
}
