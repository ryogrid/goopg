package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// Rules are stored and not applied. A statement that one would change is refused, so
// that its rows do not go to the wrong place.
func TestStatementsWithRulesAreRefused(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()
	settings, role := ctx.GetSetting, "origin"
	ctx.GetSetting = func(name string) (string, bool) {
		if name == "session_replication_role" {
			return role, true
		}
		if settings == nil {
			return "", false
		}
		return settings(name)
	}
	run := func(want string, stmts ...string) {
		t.Helper()
		for _, sql := range stmts {
			parsed, err := parser.Parse(sql)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = optimizer.Plan(parsed[0], ctxPlanCatalog(ctx)); err == nil {
				end := BeginAfterTriggerQuery(ctx)
				err = runDDL(t, ctx, sql)
				if after := end(err == nil); err == nil {
					err = after
				}
			}
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Fatalf("%s: %v, want %q", sql, err, want)
			}
		}
	}
	run("", "CREATE TABLE t (a int PRIMARY KEY)", "CREATE TABLE log (a int)", "CREATE VIEW v AS SELECT a FROM t", "CREATE VIEW w AS SELECT a FROM v",
		"INSERT INTO w VALUES (1)",
		"CREATE RULE r AS ON INSERT TO v DO INSTEAD INSERT INTO log VALUES (new.a)")
	const insert = "rules for INSERT are not supported yet"
	run(insert, "INSERT INTO v VALUES (2)", "INSERT INTO w SELECT 2", "INSERT INTO w DEFAULT VALUES")
	run("cannot execute MERGE on relation \"v\"", "MERGE INTO w USING log ON false WHEN NOT MATCHED THEN INSERT VALUES (2)")
	run("", "INSERT INTO t VALUES (2)", "UPDATE w SET a = 3 WHERE a = 2", "DELETE FROM v WHERE a = 3")

	run("", "CREATE RULE u AS ON UPDATE TO t WHERE old.a > 5 DO ALSO NOTHING", "UPDATE t SET a = a",
		"CREATE OR REPLACE RULE u AS ON UPDATE TO t WHERE old.a > 5 DO INSTEAD NOTHING")
	run("rules for UPDATE are not supported yet", "UPDATE w SET a = 3", "UPDATE t SET a = 3")
	run("INSERT with ON CONFLICT clause cannot be used", "INSERT INTO t VALUES (1) ON CONFLICT DO NOTHING")
	run("", "INSERT INTO t VALUES (4)", "DELETE FROM w WHERE a = 4")
	run("", "ALTER TABLE t DISABLE RULE u", "UPDATE t SET a = a")

	run("", "ALTER TABLE t ENABLE REPLICA RULE u", "UPDATE t SET a = a")
	role = "replica"
	run("rules for UPDATE are not supported yet", "UPDATE t SET a = a")
	run("", "ALTER TABLE t ENABLE ALWAYS RULE u")
	run("rules for UPDATE are not supported yet", "UPDATE t SET a = a")

	// So are the queries of foreign key actions.
	role = "origin"
	run("", "CREATE TABLE p (a int PRIMARY KEY)", "CREATE TABLE c (a int REFERENCES p ON UPDATE CASCADE ON DELETE SET NULL, b int REFERENCES p ON DELETE CASCADE)",
		"INSERT INTO p VALUES (1), (2), (3)", "INSERT INTO c VALUES (1, 2)",
		"CREATE RULE d AS ON DELETE TO c DO INSTEAD NOTHING", "UPDATE p SET a = 4 WHERE a = 1")
	run("rules for DELETE are not supported yet", "DELETE FROM p WHERE a = 2")
	run("", "DROP RULE d ON c", "CREATE RULE d AS ON UPDATE TO c DO INSTEAD NOTHING")
	run("rules for UPDATE are not supported yet", "UPDATE p SET a = 5 WHERE a = 4", "DELETE FROM p WHERE a = 5")
}
