package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TempRowtypeCleanup: a temporary table's pg_type rowtype rows go
// with it at session end and stay gone across a restart (RemoveTempRelations),
// and RENAME / DROP of a name shadowed by pg_temp act on the relation the
// search path finds (regress alter_table lines 165-176). M0150-0120 found the
// rows kept and the second RENAME lost; owner work (d4a0a4a43) fixed it.
// Values are PG 18.3's.
func TestPort_TempRowtypeCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "temprowtype")
	n.Start()

	n.SafePSQL("postgres", "create temp table tfoo (b int)")
	const rowtypes = "select count(*) from pg_type where typname in ('tfoo', '_tfoo')"
	// The backend drops its temporary relations as it exits, after the
	// client has gone, in PG as in goopg: wait for it.
	if !n.PollQueryUntil("postgres", rowtypes, "0") {
		t.Errorf("after the session: tfoo rowtype rows remain")
	}
	n.SafePSQL("postgres", "create temp table tbar (b int)")
	n.Restart()
	if got := n.SafePSQL("postgres", "select count(*) from pg_type where typname in ('tfoo', '_tfoo', 'tbar', '_tbar')"); got != "0" {
		t.Errorf("after a restart: %s temp rowtype rows, want 0", got)
	}

	// One session: the temporary attmp lives as long as it.
	got := n.SafePSQL("postgres", `create table attmp (a int);
create temp table attmp (x int);
alter table attmp rename to attmp_new;
alter table attmp rename to attmp_new2;
select string_agg(relname || ':' || relpersistence::text, ',' order by relname) from pg_class where relname like 'attmp%';
drop table attmp_new;
drop table attmp_new2;
select count(*) from pg_type where typname like '%attmp%'`)
	if want := "attmp_new:t,attmp_new2:p\n0"; got != want {
		t.Errorf("renames and drops behind a temp shadow: %q, want %q", got, want)
	}
}
