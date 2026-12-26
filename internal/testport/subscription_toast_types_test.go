package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SubscriptionToastedTypes replicates out-of-line values of types other
// than text: the chunks hold what the decoder sends, so all writers have to
// agree on it.
func TestPort_SubscriptionToastedTypes(t *testing.T) {
	inPairs(t, func(t *testing.T, pub, sub *tapnode.Node) {
		const ddl = `CREATE TYPE co AS (a int, b text);
			CREATE TABLE v (id int PRIMARY KEY, w int, i int[], n numeric, na numeric[], b bytea, c co, j jsonb, t text[]);
			CREATE TABLE f (LIKE v); ALTER TABLE f REPLICA IDENTITY FULL;
			CREATE TABLE r (id int, w int, t text); ALTER TABLE r REPLICA IDENTITY FULL`
		const row = `SELECT %, 0, (SELECT array_agg(g * 7919 % 1000003) FROM generate_series(1, 5000) g),
			(repeat('7391', 5000) || '.5')::numeric, (SELECT array_agg(g / 7.0) FROM generate_series(1, 900) g),
			(SELECT string_agg(md5(g::text)::bytea, '') FROM generate_series(1, 300) g),
			row(1, (SELECT string_agg(md5(g::text), ',') FROM generate_series(1, 300) g))::co,
			(SELECT jsonb_agg(md5(g::text)) FROM generate_series(1, 300) g),
			(SELECT array_agg(md5(g::text)) FROM generate_series(1, 300) g)`
		insert := func(table, id string) {
			pub.SafePSQL("postgres", "INSERT INTO "+table+" "+strings.Replace(row, "%", id, 1))
		}
		pub.SafePSQL("postgres", ddl)
		sub.SafePSQL("postgres", ddl)
		insert("v", "1") // goes with the initial copy
		insert("f", "1")
		pub.SafePSQL("postgres", "CREATE PUBLICATION p FOR TABLE v, f, r WHERE (w > 5 AND length(t) > 5000)")
		sub.SafePSQL("postgres", "CREATE SUBSCRIPTION s CONNECTION '"+pub.ConnStr()+" dbname=postgres' PUBLICATION p")
		waitForSubscriptionSync(t, sub, pub, "s")
		same := func(what string) {
			t.Helper()
			waitForSubCatchup(t, pub, "s")
			for _, table := range []string{"v", "f"} {
				q := "SELECT id, w, md5(i::text), md5(n::text), md5(na::text), md5(b), md5(c::text), md5(j::text), md5(t::text), i[5000], length(b) FROM " + table + " ORDER BY id"
				if p, s := pub.SafePSQL("postgres", q), sub.SafePSQL("postgres", q); p != s {
					t.Errorf("%s: %s differs\npublisher  %s\nsubscriber %s", what, table, p, s)
				}
			}
		}
		same("copy")
		insert("v", "2")
		insert("f", "2")
		same("insert")
		for _, sql := range []string{"UPDATE % SET w = 5", "UPDATE % SET w = NULL WHERE id = 2", "UPDATE % SET id = 7, w = 5 WHERE id = 2",
			"UPDATE % SET id = 2 WHERE id = 7", "UPDATE % SET n = n + 1, i = i || 3 WHERE id = 2", "DELETE FROM % WHERE id = 1"} {
			for _, table := range []string{"v", "f"} {
				pub.SafePSQL("postgres", strings.Replace(sql, "%", table, 1))
			}
			same(sql)
		}
		// The table f has no key, so that an UPDATE without an old row would not
		// find anything.
		pub.SafePSQL("postgres", "CREATE UNIQUE INDEX f_id ON f (id)")
		for _, table := range []string{"v", "f"} {
			pub.SafePSQL("postgres", "INSERT INTO "+table+" (id, w) VALUES (2, 1) ON CONFLICT (id) DO UPDATE SET w = 8")
		}
		same("ON CONFLICT")
		// An UPDATE that brings a row into the filter is an INSERT there, with the
		// value that the UPDATE did not write.
		pub.SafePSQL("postgres", "INSERT INTO r SELECT 1, 0, string_agg(md5(g::text), '') FROM generate_series(1, 300) g")
		pub.SafePSQL("postgres", "UPDATE r SET w = 9")
		same("row filter")
		if got := sub.SafePSQL("postgres", "SELECT id, w, length(t) FROM r"); got != "1|9|9600" {
			t.Errorf("row brought into the filter: %q", got)
		}
		if n := sub.SafePSQL("postgres", "SELECT count(*), min(w) FROM f"); n != "1|8" {
			t.Errorf("rows at the end: %s", n)
		}
	})
}
