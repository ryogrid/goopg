package testport

import (
	"strconv"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_SubscriptionIdentityFull finds rows by all their columns: of every
// type, and with NULL, which matches only NULL.
func TestPort_SubscriptionIdentityFull(t *testing.T) {
	inPairs(t, func(t *testing.T, pub, sub *tapnode.Node) {
		types := []struct{ typ, a, b string }{
			{"numeric", "1.50", "2"}, {"numeric", "NaN", "Infinity"}, {"timestamptz", "infinity", "0044-03-15 12:00+00 BC"}, {"timestamp", "-infinity", "2020-01-01"}, {"date", "infinity", "0044-03-15 BC"},
			{"timetz", "10:00:00.5+02", "24:00:00-05"}, {"timestamptz[]", "{2020-01-02 03:04:05+00}", "{infinity}"}, {"float8", "NaN", "-0"}, {"time", "24:00", "0:00"}, {"float8", "0.1", "1e300"}, {"float4", "0.1", "7"}, {"timestamptz", "2020-01-02 03:04:05.6+00", "infinity"},
			{"timestamp", "2020-01-02", "2021-01-02"}, {"date", "2020-01-02", "2021-01-02"}, {"time", "10:00", "11:00"}, {"interval", "1 day", "2 mons"},
			{"bytea", "\\x0001", "\\x02"}, {"uuid", "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "b0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"},
			{"bool", "t", "f"}, {"jsonb", "{\"a\": 1}", "[]"}, {"int4[]", "{1,NULL}", "{}"}, {"char(4)", "a", "b"}, {"varchar(4)", "a ", "a"},
			{"int8range", "[1,5)", "empty"}, {"inet", "10.0.0.1", "::1"}, {"bit(3)", "101", "111"}, {"oid", "5", "6"}, {"name", "x", "y"}, {"en", "p", "q"}, {"co", "(1,x)", "(2,)"}, {"en[]", "{p,NULL}", "{q}"}, {"co[]", "{\"(1,x)\"}", "{NULL}"},
		}
		ddl := "CREATE TYPE en AS ENUM ('p', 'q'); CREATE TYPE co AS (a int, b text);"
		var tables []string
		for i, c := range types {
			name := "t" + strconv.Itoa(i)
			tables = append(tables, name)
			ddl += "CREATE TABLE " + name + " (v " + c.typ + ", w int); ALTER TABLE " + name + " REPLICA IDENTITY FULL;"
		}
		// Rows found by a primary key.
		keys := []struct{ typ, a, b string }{{"numeric", "1.50", "2"}, {"float8", "0.1", "2"}, {"timestamptz", "2020-01-02 03:04:05.6+00", "infinity"},
			{"date", "2020-01-02", "2021-01-02"}, {"time", "10:00", "11:00"}, {"bytea", "\\x0001", "\\x02"}, {"uuid", "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "b0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"}, {"en", "p", "q"}, {"en[]", "{p,q}", "{q}"}}
		for i, c := range keys {
			ddl += "CREATE TABLE k" + strconv.Itoa(i) + " (v " + c.typ + " PRIMARY KEY, w int);"
		}
		ddl += "CREATE TABLE long (v text, w int); ALTER TABLE long REPLICA IDENTITY FULL;"
		pub.SafePSQL("postgres", ddl)
		// The same labels have other OIDs there.
		sub.SafePSQL("postgres", "CREATE TYPE other AS ENUM ('q', 'p');"+ddl)
		pub.SafePSQL("postgres", "CREATE PUBLICATION p FOR ALL TABLES")
		sub.SafePSQL("postgres", "CREATE SUBSCRIPTION s CONNECTION '"+pub.ConnStr()+" dbname=postgres' PUBLICATION p")
		waitForSubscriptionSync(t, sub, pub, "s")
		sql := ""
		for i, c := range types {
			sql += "INSERT INTO " + tables[i] + " VALUES ('" + c.a + "', 1), ('" + c.b + "', 1), (NULL, 1), ('" + c.a + "', NULL);" +
				"UPDATE " + tables[i] + " SET w = 2 WHERE v IS NULL; UPDATE " + tables[i] + " SET w = 3 WHERE v = '" + c.a + "'::" + c.typ + " AND w IS NULL;" +
				"DELETE FROM " + tables[i] + " WHERE v = '" + c.b + "'::" + c.typ + ";"
		}
		for i, c := range keys {
			name := "k" + strconv.Itoa(i)
			tables, types = append(tables, name), append(types, c)
			sql += "INSERT INTO " + name + " VALUES ('" + c.a + "', 1), ('" + c.b + "', 1); UPDATE " + name + " SET w = 2 WHERE v = '" + c.a + "'::" + c.typ +
				"; DELETE FROM " + name + " WHERE v = '" + c.b + "'::" + c.typ + ";"
		}
		tables, types = append(tables, "long"), append(types, keys[0])
		sql += "INSERT INTO long SELECT string_agg(md5((g*i)::text), ''), i FROM generate_series(1, 300) g, generate_series(1, 2) i GROUP BY i;" +
			"UPDATE long SET w = 3 WHERE w = 2; DELETE FROM long WHERE w = 1;"
		pub.SafePSQL("postgres", sql)
		waitForSubCatchup(t, pub, "s")
		for i, c := range types {
			q := "SET timezone = 'UTC'; SELECT v, w FROM " + tables[i] + " ORDER BY w"
			if p, s := pub.SafePSQL("postgres", q), sub.SafePSQL("postgres", q); p != s {
				t.Errorf("%s %s: publisher\n%s\nsubscriber\n%s", tables[i], c.typ, p, s)
			}
		}
	})
}
