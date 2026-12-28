package testport

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CopyMultiInsertWAL: several COPY at once write XLOG_HEAP2_MULTI_INSERT.
// A standby of either kind, crash recovery and logical decoding have the same
// rows at the same places, also where the pages were all-visible before. S-19.
func TestPort_CopyMultiInsertWAL(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	p := tapnode.NewGoopg(t, repo, "primary")
	p.AppendConf("wal_level = logical")
	p.AppendConf("max_wal_senders = 10")
	p.AppendConf("wal_keep_size = 1GB")
	p.AppendConf("autovacuum = off")
	p.Start()
	p.SafePSQL("postgres", `CREATE TABLE t (id int, v text, wide text) WITH (fillfactor = 80); CREATE INDEX t_id ON t (id);
CREATE TABLE q (k int, v text) PARTITION BY HASH (k);
CREATE TABLE q0 PARTITION OF q FOR VALUES WITH (MODULUS 2, REMAINDER 0); CREATE TABLE q1 PARTITION OF q FOR VALUES WITH (MODULUS 2, REMAINDER 1);
INSERT INTO t SELECT -g, 'old' FROM generate_series(1, 1000) g; DELETE FROM t WHERE id % 3 = 0; VACUUM t`)
	bkp := p.Backup("b")
	pg := tapnode.InitFromBackupPGModules(t, repo, "pgstandby", p, bkp, true)
	pg.AppendConf("hot_standby_feedback = on")
	pg.Start()
	gos := tapnode.InitFromBackupGoopg(t, repo, "gostandby", p, bkp, true)
	gos.Start()
	p.SafePSQL("postgres", "SELECT pg_create_logical_replication_slot('s', 'test_decoding')")

	rows := func(from, n int) string {
		var b strings.Builder
		for i := from; i < from+n; i++ {
			wide := `\N`
			if i%50 == 0 {
				// Does not compress, so it goes out of line.
				var w strings.Builder
				for j := range 700 {
					fmt.Fprintf(&w, "%x", uint32(i*7919+j*j)*2654435761)
				}
				wide = w.String()
			}
			fmt.Fprintf(&b, "%d\t%s\t%s\n", i, strings.Repeat("x", i*13%90), wide)
		}
		return b.String()
	}
	start := p.SafePSQL("postgres", "SELECT pg_current_wal_flush_lsn()")
	const clients, each, times = 4, 700, 4
	// The first COPY has to clear the bits of the visibility map; it is undone.
	p.SafePSQL("postgres", "BEGIN;\nCOPY t FROM stdin;\n"+rows(100000, 20)+"\\.\nROLLBACK;")
	var wg sync.WaitGroup
	for c := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var b strings.Builder
			for i := range times {
				from := 1 + (c*times+i)*each
				fmt.Fprintf(&b, "COPY t FROM stdin;\n%s\\.\n", rows(from, each))
				fmt.Fprintf(&b, "BEGIN; SAVEPOINT a;\nCOPY t FROM stdin;\n%s\\.\nROLLBACK TO a;\nCOPY q FROM stdin;\n", rows(200000, 30))
				for j := range 300 {
					fmt.Fprintf(&b, "%d\tp%d\n", from+j, j)
				}
				b.WriteString("\\.\nCOMMIT;\n")
			}
			if _, e, rc := p.PSQLExit("postgres", b.String()); rc != 0 || strings.Contains(e, "ERROR") {
				t.Errorf("client %d: %s", c, e)
			}
		}()
	}
	wg.Wait()

	const total = clients * times * each
	state := func(n *tapnode.Node, wide string) string {
		t.Helper()
		return n.SafePSQL("postgres", `SELECT count(*), md5(string_agg(ctid::text || id || coalesce(v, '-') || `+wide+`, ',' ORDER BY ctid)) FROM t;
SELECT count(*), md5(string_agg(tableoid::text || ctid::text || k || v, ',' ORDER BY tableoid, ctid)) FROM q;
SET enable_seqscan = off; SET enable_bitmapscan = off; SELECT count(id), sum(id) FROM t WHERE id > -5000`)
	}
	const wide, noWide = "coalesce(wide, '-')", "''"
	want := state(p, wide)
	if !strings.HasPrefix(want, fmt.Sprint(total+667, "|")) {
		t.Fatalf("rows on the primary: %s", want)
	}
	end := p.SafePSQL("postgres", "SELECT pg_current_wal_flush_lsn()")
	if !p.PollQueryUntil("postgres", "SELECT count(*) FROM pg_stat_replication WHERE replay_lsn >= '"+end+"'", "2") {
		t.Fatal("the standbys do not follow")
	}
	if got := state(gos, wide); got != want {
		t.Errorf("the goopg standby has\n%s\nwant\n%s", got, want)
	}
	// PostgreSQL cannot read past goopg's pointer to an out-of-line value.
	if got, want := state(pg, noWide), state(p, noWide); got != want {
		t.Errorf("the PostgreSQL standby has\n%s\nwant\n%s", got, want)
	}

	changes := p.SafePSQL("postgres", "SELECT data FROM pg_logical_slot_get_changes('s', NULL, NULL)")
	if n := strings.Count(changes, "table public.t: INSERT:"); n != total {
		t.Errorf("%d rows of t decoded, want %d", n, total)
	}
	if n := len(regexp.MustCompile(`table public\.q[01]: INSERT:`).FindAllString(changes, -1)); n != clients*times*300 {
		t.Errorf("%d rows of q decoded, want %d", n, clients*times*300)
	}
	if n := len(regexp.MustCompile(`wide\[text\]:'[0-9a-f]{1000}`).FindAllString(changes, -1)); n != total/50 {
		t.Errorf("%d wide values decoded, want %d", n, total/50)
	}

	// The decoder of PostgreSQL reads the records too.
	pg.CreateLogicalSlotOnStandby(p, "ps", "postgres")
	var lines strings.Builder
	for i := range 2500 {
		fmt.Fprintf(&lines, "%d\tlate\n", i)
	}
	p.SafePSQL("postgres", "COPY q FROM stdin;\n"+lines.String()+"\\.\n")
	end = p.SafePSQL("postgres", "SELECT pg_current_wal_flush_lsn()")
	if !pg.PollQueryUntil("postgres", "SELECT pg_last_wal_replay_lsn() >= '"+end+"'", "t") {
		t.Fatal("the PostgreSQL standby does not follow")
	}
	if n := pg.SafePSQL("postgres", "SELECT count(*) FROM pg_logical_slot_get_changes('ps', NULL, NULL) WHERE data LIKE '%INSERT:%late%'"); n != "2500" {
		t.Errorf("PostgreSQL decodes %s rows, want 2500", n)
	}
	want = state(p, wide)

	segment := p.SafePSQL("postgres", "SELECT pg_walfile_name('"+start+"')")
	p.Crash()
	out, _ := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_waldump"), "-p", filepath.Join(p.DataDir(), "pg_wal"), "-r", "Heap2", "-s", start, "-e", end, segment).CombinedOutput()
	if n := strings.Count(string(out), "MULTI_INSERT"); n == 0 {
		t.Errorf("pg_waldump shows no MULTI_INSERT:\n%.2000s", out)
	}
	p.Start()
	if got := state(p, wide); got != want {
		t.Errorf("after the crash\n%s\nwant\n%s", got, want)
	}
}

// TestPort_CopySerializable: two serializable transactions that each read a table
// and COPY into the one the other has read cannot both commit. COPY took no part
// in the checks. The same with an index scan of a hash index. S-19.
func TestPort_CopySerializable(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for name, mk := range map[string]func(testing.TB, string, string, ...string) *tapnode.Node{"goopg": tapnode.NewGoopg, "pg18": tapnode.NewPG} {
		t.Run(name, func(t *testing.T) {
			n := mk(t, repo, "main")
			n.Start()
			n.SafePSQL("postgres", `CREATE TABLE a (k int, v int); CREATE INDEX ON a USING hash (k); CREATE TABLE b (LIKE a INCLUDING ALL);
INSERT INTO a SELECT g, 0 FROM generate_series(1, 1000) g; INSERT INTO b SELECT * FROM a; ANALYZE a, b`)
			for _, tc := range []struct{ read, row string }{
				{"SELECT count(*) FROM %s", "5000"},
				{"SET LOCAL enable_seqscan = off; SELECT count(*) FROM %s WHERE k = 5001", "5001"},
			} {
				s1, s2 := n.BackgroundPSQL("postgres", false), n.BackgroundPSQL("postgres", false)
				s1.QuerySafe("BEGIN ISOLATION LEVEL SERIALIZABLE; " + fmt.Sprintf(tc.read, "a"))
				s2.QuerySafe("BEGIN ISOLATION LEVEL SERIALIZABLE; " + fmt.Sprintf(tc.read, "b"))
				s1.Query(`\copy b FROM PROGRAM 'printf "` + tc.row + `\\t1\\n"'`)
				s2.Query(`\copy a FROM PROGRAM 'printf "` + tc.row + `\\t1\\n"'`)
				s1.Query("COMMIT;")
				s2.Query("COMMIT;")
				if errs := s1.Stderr() + s2.Stderr(); strings.Count(errs, "could not serialize access due to read/write dependencies among transactions") != 1 {
					t.Errorf("%s: want one serialization failure, got %q", tc.read, errs)
				}
				_, _ = s1.Quit(), s2.Quit()
			}
		})
	}
}
