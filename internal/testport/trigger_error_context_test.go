package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TriggerErrorHasContext: an error raised in a PL/pgSQL trigger
// function carries the CONTEXT line plpgsql_exec_error_callback adds
// ("PL/pgSQL function dtf() line 3 at RAISE"), for a BEFORE ROW trigger, an
// error of a statement inside an AFTER ROW trigger (two lines) and a deferred
// constraint trigger at COMMIT and in autocommit. M0150-0057 found no
// CONTEXT field.
func TestPort_TriggerErrorHasContext(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "trgctx")
	n.Start()

	n.SafePSQL("postgres", `CREATE FUNCTION dtf() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'boom %', new.a;
END $$;
CREATE FUNCTION dtf2() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM 1/0;
  RETURN new;
END $$;
CREATE TABLE t (a int); CREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION dtf();
CREATE TABLE t2 (a int); CREATE TRIGGER tr2 AFTER INSERT ON t2 FOR EACH ROW EXECUTE FUNCTION dtf2();
CREATE TABLE d (a int); CREATE CONSTRAINT TRIGGER dc AFTER INSERT ON d DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION dtf();`)
	for _, c := range []struct{ q, want string }{
		{"INSERT INTO t VALUES (1)", "ERROR:  boom 1\nCONTEXT:  PL/pgSQL function dtf() line 3 at RAISE"},
		{"INSERT INTO t2 VALUES (1)", "ERROR:  division by zero\nCONTEXT:  SQL statement \"SELECT 1/0\"\nPL/pgSQL function dtf2() line 3 at PERFORM"},
		{"BEGIN; INSERT INTO d VALUES (5); COMMIT;", "ERROR:  boom 5\nCONTEXT:  PL/pgSQL function dtf() line 3 at RAISE"},
		{"INSERT INTO d VALUES (6)", "ERROR:  boom 6\nCONTEXT:  PL/pgSQL function dtf() line 3 at RAISE"},
	} {
		_, stderr, exit := n.PSQLExit("postgres", c.q)
		if exit != 3 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d, stderr:\n%s\nwant to contain:\n%s", c.q, exit, stderr, c.want)
		}
	}
}
