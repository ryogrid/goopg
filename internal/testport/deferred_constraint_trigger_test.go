package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_DeferredConstraintTriggerFiresAtCommit: a CONSTRAINT TRIGGER
// DEFERRABLE INITIALLY DEFERRED fires at COMMIT, not at the statement
// (AfterTriggerSaveEvent queues it, AfterTriggerFireDeferred fires it). One that
// raises fails the COMMIT, which rolls the transaction back; ROLLBACK discards
// the queued events; SET CONSTRAINTS … IMMEDIATE fires the queued events it
// makes immediate; SET CONSTRAINTS ALL DEFERRED defers an INITIALLY IMMEDIATE
// one. goopg fired every constraint trigger at the statement. The deferred
// trigger logs each firing to a table that the transaction reads before COMMIT. Notices and
// results are compared with the PG 18.3 arm, the oracle. P0-E14.
func TestPort_DeferredConstraintTriggerFiresAtCommit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	setup := `create table dt (id int);
create table tlog (name text, id int);
create function dtf() returns trigger language plpgsql as $$
declare v int;
begin
  if tg_op = 'DELETE' then v := old.id; else v := new.id; end if;
  raise notice '% fired for %', tg_name, v;
  insert into tlog values (tg_name, v);
  if v = 99 then raise exception 'reject %', v; end if;
  return null;
end $$;
create function itf() returns trigger language plpgsql as $$
begin raise notice '% fired for %', tg_name, new.id; return null; end $$;
create constraint trigger dct after insert or delete on dt deferrable initially deferred for each row execute function dtf();
create constraint trigger ict after insert on dt deferrable initially immediate for each row execute function itf();`
	// Each block runs in its own psql call: psql stops a script at its first
	// error, and the third block's COMMIT fails on purpose.
	blocks := []string{
		"begin; insert into dt values (1), (2); select 'mid', count(*) from tlog; commit; select 'after commit', count(*) from tlog;",
		"begin; insert into dt values (3); rollback; select 'after rollback', count(*) from tlog;",
		"begin; insert into dt values (99); select 'before failing commit' as marker; commit;",
		"select count(*) from dt;",
		"begin; insert into dt values (4); select 'before immediate', count(*) from tlog; set constraints dct immediate; select 'after immediate', count(*) from tlog; commit;",
		"begin; set constraints all deferred; insert into dt values (5); select 'ict deferred too' as marker; commit;",
		"begin; delete from dt where id = 1; commit;",
		"select string_agg(id::text, ',' order by id) from dt;",
	}
	outputs := map[string]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			n.SafePSQL("postgres", setup)
			var lines []string
			var stdout, stderr string
			for _, blk := range blocks {
				o, e, _ := n.PSQLExit("postgres", blk)
				stdout += o
				stderr += e
			}
			for _, l := range strings.Split(stderr, "\n") {
				// Keep the message; drop psql's file:line prefix and CONTEXT lines.
				if i := strings.Index(l, "NOTICE:"); i >= 0 {
					lines = append(lines, strings.TrimSpace(l[i:]))
				} else if i := strings.Index(l, "ERROR:"); i >= 0 {
					lines = append(lines, strings.TrimSpace(l[i:]))
				}
			}
			out := strings.Join(lines, "\n") + "\n--\n" + stdout
			outputs[kind.name] = out
			if !strings.Contains(stdout, "2,4,5") {
				t.Errorf("final rows: %q", stdout)
			}
		})
	}
	if pg, g := outputs["pg18"], outputs["goopg"]; pg != "" && g != pg {
		t.Errorf("goopg output differs from PG 18.3\n--- goopg\n%s\n--- pg18\n%s", g, pg)
	}
}
