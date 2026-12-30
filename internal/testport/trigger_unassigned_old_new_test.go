package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TriggerOldNewNullWhenNotApplicable: in a PL/pgSQL trigger the
// record that does not apply to the event is NULL (PG 11+: OLD in an INSERT
// trigger, NEW in a DELETE trigger, both in a statement trigger), so
// old.col / new.col read NULL and coalesce(new.id, old.id) works for every
// event. M0150-0056 found "column not found in trigger old record".
func TestPort_TriggerOldNewNullWhenNotApplicable(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "oldnew")
	n.Start()

	n.SafePSQL("postgres", `CREATE TABLE t (id int, v text);
CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % % c=% o=% n=% %/%', tg_when, tg_op, tg_level, coalesce(new.id, old.id), old.id, new.id, old IS NULL, new IS NULL; RETURN coalesce(new, old); END $$;
CREATE FUNCTION s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE 'stmt % %/%', tg_op, old IS NULL, new IS NULL; RETURN NULL; END $$;
CREATE TRIGGER r BEFORE INSERT OR UPDATE OR DELETE ON t FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER a AFTER INSERT OR UPDATE OR DELETE ON t FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER st AFTER INSERT ON t FOR EACH STATEMENT EXECUTE FUNCTION s();`)
	_, stderr, exit := n.PSQLExit("postgres", "INSERT INTO t VALUES (1, 'x'); UPDATE t SET v = 'y'; DELETE FROM t;")
	if exit != 0 {
		t.Fatalf("exit %d: %s", exit, stderr)
	}
	var got []string
	for _, m := range regexp.MustCompile(`NOTICE:  (.*)`).FindAllStringSubmatch(stderr, -1) {
		got = append(got, m[1])
	}
	want := []string{
		"BEFORE INSERT ROW c=1 o=<NULL> n=1 t/f", "AFTER INSERT ROW c=1 o=<NULL> n=1 t/f", "stmt INSERT t/t",
		"BEFORE UPDATE ROW c=1 o=1 n=1 f/f", "AFTER UPDATE ROW c=1 o=1 n=1 f/f",
		"BEFORE DELETE ROW c=1 o=1 n=<NULL> f/t", "AFTER DELETE ROW c=1 o=1 n=<NULL> f/t",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("notices:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
