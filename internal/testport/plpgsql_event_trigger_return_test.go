package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PlpgsqlEventTriggerReturn: a PL/pgSQL event trigger function is
// compiled returning void (pl_comp.c do_compile, PLPGSQL_EVENT_TRIGGER), so
// a bare RETURN ends it and RETURN with a value is refused as in a void
// function; a DML trigger function still needs the expression. 002_pg_dump's
// setup creates `RETURNS event_trigger … AS $$ BEGIN RETURN; END;$$`.
// M0110-0001n; messages are PG 18.3's.
func TestPort_PlpgsqlEventTriggerReturn(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "plpgsqletreturn")
	n.Start()

	n.SafePSQL("postgres", `create function et1() returns event_trigger language plpgsql as $$ begin return; end; $$;
create event trigger ett on ddl_command_start execute function et1();
create table ettab(a int)`)
	for _, tc := range []struct{ sql, want string }{
		{"create function et2() returns event_trigger language plpgsql as $$ begin return 1; end; $$", "RETURN cannot have a parameter in function returning void"},
		{"create function et3() returns trigger language plpgsql as $$ begin return; end; $$", `missing expression at or near ";"`},
	} {
		if out, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.sql, out, err, tc.want)
		}
	}
}
