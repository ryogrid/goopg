package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_AfterRowTriggersFireAtStatementEnd: AFTER ROW trigger events are
// queued and fired at the end of the statement (AfterTriggerEndQuery), after
// every BEFORE ROW trigger, so each one sees all the rows of its statement;
// the AFTER STATEMENT trigger follows them. A deferred constraint trigger
// fires at the commit — for an autocommit statement before its command tag
// (finish_xact_command precedes EndCommand in exec_simple_query), in a block
// at COMMIT. M0150-0055 found AFTER ROW triggers fired as each row was
// written.
func TestPort_AfterRowTriggersFireAtStatementEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "afterrow")
	n.Start()

	n.SafePSQL("postgres", `CREATE TABLE t (a int);
CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE '% % a=% count=%', tg_name, tg_when, new.a, (SELECT count(*) FROM t); RETURN new; END $$;
CREATE FUNCTION g() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE NOTICE 'stmt count=%', (SELECT count(*) FROM t); RETURN NULL; END $$;
CREATE TRIGGER b BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER x AFTER INSERT ON t FOR EACH ROW EXECUTE FUNCTION f();
CREATE TRIGGER s AFTER INSERT ON t FOR EACH STATEMENT EXECUTE FUNCTION g();
CREATE CONSTRAINT TRIGGER dct AFTER INSERT ON t DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION f();`)

	notices := func(script string) string {
		_, stderr, exit := n.PSQLExit("postgres", script)
		if exit != 0 {
			t.Fatalf("%s: exit %d: %s", script, exit, stderr)
		}
		re := regexp.MustCompile(`NOTICE:  (.*)`)
		var out []string
		for _, m := range re.FindAllStringSubmatch(stderr, -1) {
			out = append(out, m[1])
		}
		return strings.Join(out, "; ")
	}
	want := "b BEFORE a=1 count=0; b BEFORE a=2 count=1; x AFTER a=1 count=2; x AFTER a=2 count=2; stmt count=2; dct AFTER a=1 count=2; dct AFTER a=2 count=2"
	if got := notices("INSERT INTO t VALUES (1), (2);"); got != want {
		t.Errorf("autocommit:\n got %s\nwant %s", got, want)
	}
	want = "b BEFORE a=3 count=2; b BEFORE a=4 count=3; x AFTER a=3 count=4; x AFTER a=4 count=4; stmt count=4; dct AFTER a=3 count=4; dct AFTER a=4 count=4"
	if got := notices("BEGIN; INSERT INTO t VALUES (3), (4); SELECT 1; COMMIT;"); got != want {
		t.Errorf("in a block:\n got %s\nwant %s", got, want)
	}
}
