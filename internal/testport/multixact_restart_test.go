package testport

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// multiRows makes, for each row of m, an xmax that is a MultiXactId (step: a
// prefix for the session, "2:" for the other one). want is b afterwards.
var multiRows = []struct {
	name  string
	steps []string
	want  int // -1: no row
	// lost is b if the multi is not in pg_multixact.
	lost int
}{
	{"update rolled back, KEY SHARE", []string{"begin; update m set b = 1 where a = $r", "2:begin; select from m where a = $r for key share", "rollback", "2:commit"}, 0, 0},
	{"KEY SHARE, update rolled back", []string{"begin; select from m where a = $r for key share", "2:begin; update m set b = 1 where a = $r", "2:rollback", "commit"}, 0, 0},
	{"one session, savepoint rolled back", []string{"begin; select from m where a = $r for key share; savepoint s; update m set b = 1 where a = $r; rollback to s; commit"}, 0, 0},
	{"one session, savepoint released", []string{"begin; select from m where a = $r for key share; savepoint s; update m set b = 1 where a = $r; release s; commit"}, 1, 1},
	{"two FOR SHARE", []string{"begin; select from m where a = $r for share", "2:begin; select from m where a = $r for share", "2:commit", "commit"}, 0, 0},
	{"update committed, KEY SHARE", []string{"begin; update m set b = 1 where a = $r", "2:begin; select from m where a = $r for key share", "commit", "2:commit"}, 1, 1},
	{"update of an indexed column rolled back, KEY SHARE", []string{"begin; update m set c = 1 where a = $r", "2:begin; select from m where a = $r for key share", "rollback", "2:commit"}, 0, 0},
	{"update of an indexed column, KEY SHARE", []string{"begin; update m set b = 1, c = 1 where a = $r", "2:begin; select from m where a = $r for key share", "commit", "2:commit"}, 1, 1},
	{"second update of a HOT chain, KEY SHARE", []string{"update m set b = 1 where a = $r", "begin; update m set b = 2 where a = $r", "2:begin; select from m where a = $r for key share", "commit", "2:commit"}, 2, 2},
	{"second update of a HOT chain rolled back, KEY SHARE", []string{"update m set b = 1 where a = $r", "begin; update m set b = 2 where a = $r", "2:begin; select from m where a = $r for key share", "rollback", "2:commit"}, 1, 1},
	{"KEY SHARE, update rolled back, another one", []string{"begin; update m set b = 1 where a = $r", "2:begin; select from m where a = $r for key share", "rollback", "update m set b = 2 where a = $r", "2:commit"}, 2, 2},
	{"KEY SHARE rolled back, update", []string{"begin; update m set b = 1 where a = $r", "2:begin; select from m where a = $r for key share", "2:rollback", "commit"}, 1, 1},
	{"KEY SHARE, update, both committed", []string{"2:begin; select from m where a = $r for key share", "update m set b = 1 where a = $r", "2:commit"}, 1, 1},
	{"delete rolled back", []string{"begin; select from m where a = $r for key share; savepoint s; delete from m where a = $r; rollback to s; commit"}, 0, 0},
	// The dead index entry says that the row was deleted.
	{"delete, seen by an index scan", []string{"begin; select from m where a = $r for key share; savepoint s; delete from m where a = $r; release s; commit"}, -1, -1},
	// Nothing says it here.
	{notSeen, []string{"begin; select from m where a = $r for key share; savepoint s; delete from m where a = $r; release s; commit"}, -1, 0},
	{"no multi", []string{"update m set b = 1 where a = $r"}, 1, 1},
}

// Rows whose xmax is a MultiXactId are the same after a restart, a crash and
// VACUUM, also when other rows have got new multis since.
func TestPort_MultiXactSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       cluster.ShutdownMode
		checkpoint bool
		// lost makes the directory one of a goopg that had its multis in memory.
		lost bool
	}{
		{"clean", cluster.ShutdownFast, false, false},
		{"crash", cluster.ShutdownImmediate, false, false},
		{"crash after a checkpoint", cluster.ShutdownImmediate, true, false},
		{"older directory, clean", cluster.ShutdownFast, false, true},
		{"older directory, crash", cluster.ShutdownImmediate, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, "multixact_restart")
			if err := c.Init(); err != nil {
				t.Fatal(err)
			}
			if err := c.AppendPostgresqlConf("autovacuum = off"); err != nil {
				t.Fatal(err)
			}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
			ctx := context.Background()
			run := func(from int) {
				t.Helper()
				db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				one, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				two, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				makeMultiRows(t, one, two, from)
			}
			query := func(q string) string {
				t.Helper()
				rows, err := c.Query(ctx, q)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				return fmt.Sprint(rows)
			}
			check := func(when string, from int) {
				t.Helper()
				for i, row := range multiRows {
					if row.name == notSeen && when == "before" {
						continue
					}
					if tc.lost && from == 100 && when != "before" {
						row.want = row.lost
					}
					for _, how := range []string{"a", "a + 0"} {
						want := fmt.Sprintf("[[%d]]", row.want)
						if row.want < 0 {
							want = "[]"
						}
						if got := query(fmt.Sprintf("select b::text from m where %s = %d", how, from+i)); got != want {
							t.Errorf("%s, %s (where %s): b is %s, want %s", when, row.name, how, got, want)
						}
					}
				}
			}
			query("create table m (a int primary key, b int, c int)")
			query("create index on m (c)")
			query("create extension amcheck")
			// So that the rows are not in the first block, whose number is the same in
			// every byte order.
			query("insert into m select -i, -1, -1 from generate_series(1, 1000) i")
			file := query("select pg_relation_filepath('m')")
			run(100)
			check("before", 100)
			if tc.checkpoint {
				query("checkpoint")
			}
			if err := c.Stop(tc.mode); err != nil {
				t.Fatal(err)
			}
			if tc.lost {
				forgetMultis(t, c.DataDir())
				oldCTIDs(t, c.DataDir(), strings.Trim(file, "[]"))
			}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			if tc.lost {
				log, err := os.ReadFile(c.LogPath())
				if err != nil {
					t.Fatal(err)
				}
				for _, want := range []string{"public.m (base/", "rows of a rolled back update were hidden", "it is not known whether they were deleted"} {
					if !strings.Contains(string(log), want) {
						t.Errorf("the log has no %q", want)
					}
				}
			}
			if tc.lost && tc.mode == cluster.ShutdownImmediate {
				// Killed before a checkpoint, the server looks again.
				if err := c.Restart(cluster.ShutdownImmediate); err != nil {
					t.Fatal(err)
				}
			}
			check("after the restart", 100)
			run(200)
			check("after new multis, old rows", 100)
			check("after new multis, new rows", 200)
			query("vacuum m")
			check("after vacuum", 100)
			check("after vacuum", 200)
			if n := query("select count(*)::text from verify_heapam('m')"); n != "[[0]]" {
				t.Errorf("verify_heapam: %s", query("select blkno::text, offnum::text, msg from verify_heapam('m')"))
			}
			query("select bt_index_check('m_pkey', true)")
			query("vacuum full m")
			check("after vacuum full", 100)
			check("after vacuum full", 200)
		})
	}
}

// notSeen is not looked for before the restart.
const notSeen = "delete, not seen since"

// oldCTIDs puts the block numbers in the t_ctids of a table in the form of a goopg
// that knew no halves.
func oldCTIDs(t *testing.T, dataDir, file string) {
	t.Helper()
	dropFeature(t, dataDir, "heap_ctid_halves")
	name := filepath.Join(dataDir, file)
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off < len(b); off += storage.BlockSize {
		page := storage.Page(b[off : off+storage.BlockSize])
		n, err := storage.PageLinePointerCount(page)
		if err != nil {
			t.Fatal(err)
		}
		for slot := uint16(1); int(slot) <= n; slot++ {
			tup, err := storage.PageGetHeapTuple(page, slot)
			if err != nil {
				continue // not a tuple
			}
			ctid := tup.Header.CTID
			ctid.Block = ctid.Block<<16 | ctid.Block>>16
			if err := storage.PageSetHeapTupleCtid(page, slot, ctid); err != nil {
				t.Fatal(err)
			}
		}
		if h := storage.MustHeader(page); h.Checksum() != 0 {
			h.SetChecksum(storage.PageChecksum(page, storage.BlockNumber(off/storage.BlockSize)))
		}
	}
	if err := os.WriteFile(name, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func forgetMultis(t *testing.T, dataDir string) {
	t.Helper()
	for _, dir := range []string{"offsets", "members"} {
		if err := os.WriteFile(filepath.Join(dataDir, "pg_multixact", dir, "0000"), make([]byte, 8192), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dropFeature(t, dataDir, "multixact-wal")
}

func dropFeature(t *testing.T, dataDir, feature string) {
	t.Helper()
	name := filepath.Join(dataDir, "goopg_features")
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(b), feature+"\n", "", 1)
	if old == string(b) {
		t.Fatal("the feature is missing")
	}
	if err := os.WriteFile(name, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeMultiRows(t *testing.T, one, two *sql.Conn, from int) {
	t.Helper()
	ctx := context.Background()
	for i, row := range multiRows {
		if _, err := one.ExecContext(ctx, fmt.Sprintf("insert into m values (%d, 0, 0)", from+i)); err != nil {
			t.Fatal(err)
		}
		for _, step := range row.steps {
			conn := one
			if s, ok := strings.CutPrefix(step, "2:"); ok {
				conn, step = two, s
			}
			if _, err := conn.ExecContext(ctx, strings.ReplaceAll(step, "$r", fmt.Sprint(from+i))); err != nil {
				t.Fatalf("%s: %s: %v", row.name, step, err)
			}
		}
	}
}

// A standby has the rows and the multis of its primary, before and after its
// promotion, and gives out other multis then. Either can be PostgreSQL.
func TestE2E_MultiXactReplication(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	for _, tc := range []struct {
		name    string
		primary func(*testing.T, string) *tapnode.Node
		standby func(testing.TB, string, string, *tapnode.Node, string, bool) *tapnode.Node
	}{
		{"goopg to goopg", goopg, tapnode.InitFromBackupGoopg},
		{"goopg to PostgreSQL", goopg, tapnode.InitFromBackupPG},
		{"PostgreSQL to goopg", pg, tapnode.InitFromBackupGoopg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.primary(t, "primary")
			p.AppendConf("autovacuum = off")
			p.Start()
			p.SafePSQL("postgres", "create table m (a int primary key, b int, c int); create index on m (c)")
			run := func(n *tapnode.Node, from int) {
				t.Helper()
				db, err := sql.Open("postgres", n.ConnStr()+" sslmode=disable")
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				one, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				two, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				makeMultiRows(t, one, two, from)
			}
			run(p, 100)
			backup := p.Backup("b")
			run(p, 200)
			s := tc.standby(t, repo, "standby", p, backup, true)
			s.Start()
			run(p, 300)
			waitForCatchup(t, p, s)
			check := func(n *tapnode.Node, when string, froms ...int) {
				t.Helper()
				var want []string
				for _, from := range froms {
					for i, row := range multiRows {
						if row.want >= 0 {
							want = append(want, fmt.Sprintf("%d:%d", from+i, row.want))
						}
					}
				}
				for _, index := range []string{"on", "off"} {
					got := n.SafePSQL("postgres", "set enable_seqscan = "+map[string]string{"on": "off", "off": "on"}[index]+
						"; set enable_indexscan = "+index+"; set enable_bitmapscan = "+index+
						"; select string_agg(a || ':' || b, ' ' order by a) from m where a > 0")
					if got != strings.Join(want, " ") {
						t.Errorf("%s, index scan %s:\n got %s\nwant %s", when, index, got, strings.Join(want, " "))
					}
				}
			}
			check(p, "primary", 100, 200, 300)
			check(s, "standby", 100, 200, 300)
			// Frozen, no row has a multi or an unfrozen id.
			p.SafePSQL("postgres", "vacuum freeze m")
			// VACUUM has no transaction id, so nobody waits until its last records are
			// written, and waitForCatchup looks at what is written. This commit is flushed.
			p.SafePSQL("postgres", "create table flushed()")
			waitForCatchup(t, p, s)
			check(p, "primary, frozen", 100, 200, 300)
			check(s, "standby, frozen", 100, 200, 300)
			ids := "select relfrozenxid, relminmxid from pg_class where relname = 'm'"
			if a, b := p.SafePSQL("postgres", ids), s.SafePSQL("postgres", ids); a != b || strings.HasSuffix(a, "|1") {
				t.Errorf("relfrozenxid and relminmxid are %s, on the standby %s", a, b)
			}
			p.Stop(tapnode.StopFast)
			s.Promote()
			check(s, "promoted", 100, 200, 300)
			run(s, 400)
			check(s, "promoted, with new multis", 100, 200, 300, 400)
			s.SafePSQL("postgres", "vacuum m")
			check(s, "after vacuum", 100, 200, 300, 400)
			s.Stop(tapnode.StopFast)
			if s.Flavor() == tapnode.Goopg {
				cold := tapnode.ColdStartPG(t, s, "pg")
				check(cold, "PostgreSQL on the directory", 100, 200, 300, 400)
				run(cold, 500)
				cold.SafePSQL("postgres", "vacuum (freeze, full) m")
				check(cold, "PostgreSQL after vacuum", 100, 200, 300, 400, 500)
				cold.Stop(tapnode.StopFast)
			}
		})
	}
}
