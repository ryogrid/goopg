package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TestDecodingSQLMatchesPG: a test_decoding slot decoded through
// pg_logical_slot_peek_changes / pg_logical_slot_get_changes returns the
// same rows on goopg as on PG 18.3 (contrib/test_decoding): BEGIN/COMMIT,
// "table public.t: INSERT: a[integer]:1 …" with print_literal's quoting,
// UPDATE old-key / new-tuple, DELETE, TRUNCATE, logical messages, and the
// include-xids / skip-empty-xacts options. 006_logical_decoding.pl decodes
// this way (M0149-0035a).
func TestPort_TestDecodingSQLMatchesPG(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cross-server decoding test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	run := func(n *tapnode.Node) []string {
		n.AppendConf("wal_level = logical")
		n.Start()
		defer n.Stop(tapnode.StopFast)
		n.SafePSQL("postgres", `CREATE TABLE decoding_test (x integer, y text, b boolean, n numeric, v varchar(10))`)
		n.SafePSQL("postgres", `CREATE TABLE "Mixed Case" (id int PRIMARY KEY, note text)`)
		n.SafePSQL("postgres", `ALTER TABLE decoding_test REPLICA IDENTITY FULL`)
		n.SafePSQL("postgres", `SELECT pg_create_logical_replication_slot('td', 'test_decoding')`)
		n.SafePSQL("postgres", `INSERT INTO decoding_test VALUES (1, 'it''s', true, 1.50, 'v1'), (2, NULL, false, NULL, NULL)`)
		n.SafePSQL("postgres", `UPDATE decoding_test SET y = 'two' WHERE x = 2`)
		n.SafePSQL("postgres", `DELETE FROM decoding_test WHERE x = 1`)
		n.SafePSQL("postgres", `INSERT INTO "Mixed Case" VALUES (7, 'seven')`)
		n.SafePSQL("postgres", `UPDATE "Mixed Case" SET note = 'sieben'`)
		n.SafePSQL("postgres", `DELETE FROM "Mixed Case"`)
		n.SafePSQL("postgres", `BEGIN; SELECT pg_logical_emit_message(true, 'pfx', 'tx msg'); COMMIT`)
		n.SafePSQL("postgres", `SELECT pg_logical_emit_message(false, 'pfx', 'non-tx')`)
		n.SafePSQL("postgres", `TRUNCATE decoding_test`)
		n.SafePSQL("postgres", `CREATE TABLE empty_xact (a int)`)
		// The labels of an enum are those at the time of the change.
		n.SafePSQL("postgres", `CREATE TYPE en AS ENUM ('a', 'b', 'c')`)
		n.SafePSQL("postgres", `CREATE TABLE te (v en, va en[], x int); ALTER TABLE te REPLICA IDENTITY FULL`)
		n.SafePSQL("postgres", `INSERT INTO te VALUES ('b', '{b,NULL,c}', 1)`)
		n.SafePSQL("postgres", `ALTER TYPE en RENAME VALUE 'b' TO 'bb'`)
		n.SafePSQL("postgres", `UPDATE te SET v = 'c'`)
		n.SafePSQL("postgres", `ALTER TYPE en ADD VALUE 'n' BEFORE 'bb'`)
		n.SafePSQL("postgres", `INSERT INTO te VALUES ('n', '{n}', 2)`)
		n.SafePSQL("postgres", `DELETE FROM te WHERE x = 1`)
		n.SafePSQL("postgres", `ALTER TABLE te DROP COLUMN v`)
		n.SafePSQL("postgres", `INSERT INTO te VALUES ('{a}', 3)`)
		// A transaction that only drops has a BEGIN and a COMMIT without changes.
		n.SafePSQL("postgres", `BEGIN; INSERT INTO "Mixed Case" VALUES (8, 'x'); DROP TABLE te; COMMIT`)
		n.SafePSQL("postgres", `DROP TYPE en`)
		n.SafePSQL("postgres", `DROP TABLE empty_xact`)
		n.SafePSQL("postgres", `CREATE VIEW vw AS SELECT 1; DROP VIEW vw`)

		var out []string
		peek := func(opts string) {
			got := n.SafePSQL("postgres", "SELECT data FROM pg_logical_slot_peek_changes('td', NULL, NULL"+opts+")")
			out = append(out, "-- peek"+opts, got)
		}
		peek(`, 'include-xids', '0', 'skip-empty-xacts', '1'`)
		peek(`, 'include-xids', 'off'`)
		// With xids, a BEGIN/COMMIT row ends in the transaction's xid, which
		// differs between the servers; the row's xid column must match it.
		got := n.SafePSQL("postgres", `SELECT count(*) FROM pg_logical_slot_peek_changes('td', NULL, NULL) WHERE data ~ '^(BEGIN|COMMIT) ' AND split_part(data, ' ', 2) <> xid::text`)
		out = append(out, "-- xid mismatches", got)
		// In the select list each result row is a record "(lsn,xid,data)",
		// as 006 runs it; lsn and xid differ between the servers.
		sel := n.SafePSQL("postgres", `SELECT pg_logical_slot_peek_changes('td', NULL, NULL, 'include-xids', '0', 'skip-empty-xacts', '1'), 1 AS one`)
		out = append(out, "-- select-list record", recordLSNXid.ReplaceAllString(sel, "(L,X,"))
		out = append(out, "-- select-list strict NULL", n.SafePSQL("postgres", `SELECT count(*) FROM (SELECT pg_ls_dir(NULL)) s`))
		for _, bad := range []string{`, 'include-xids', 'maybe'`, `, 'no-such-option', '1'`} {
			_, err := n.PSQL("postgres", "SELECT data FROM pg_logical_slot_peek_changes('td', NULL, NULL"+bad+")")
			out = append(out, "-- error"+bad, firstErrorLine(err))
		}
		n.SafePSQL("postgres", `SELECT pg_create_logical_replication_slot('po', 'pgoutput')`)
		_, err := n.PSQL("postgres", "SELECT data FROM pg_logical_slot_get_changes('po', NULL, NULL)")
		out = append(out, "-- pgoutput via text function", firstErrorLine(err))
		// get consumes: a second get returns nothing.
		n.SafePSQL("postgres", "SELECT count(*) FROM pg_logical_slot_get_changes('td', NULL, NULL)")
		out = append(out, "-- after get", n.SafePSQL("postgres", "SELECT count(*) FROM pg_logical_slot_get_changes('td', NULL, NULL)"))
		return out
	}
	pg := run(tapnode.NewPGModules(t, repo, "pg"))
	gp := run(tapnode.NewGoopg(t, repo, "goopg"))
	for i := range pg {
		if i >= len(gp) || gp[i] != pg[i] {
			t.Errorf("step %d differs:\ngoopg:\n%s\nPG 18.3:\n%s", i, at(gp, i), pg[i])
		}
	}
}

var recordLSNXid = regexp.MustCompile(`(?m)^\([0-9A-F]+/[0-9A-F]+,[0-9]+,`)

func firstErrorLine(err error) string {
	if err == nil {
		return "<no error>"
	}
	stderr := err.Error()
	for _, l := range strings.Split(stderr, "\n") {
		if strings.Contains(l, "ERROR:") {
			return strings.TrimSpace(l[strings.Index(l, "ERROR:"):])
		}
	}
	return strings.TrimSpace(stderr)
}

func at(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return "<missing>"
}
