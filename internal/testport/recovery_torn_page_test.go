package testport

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

var relationFileRe = regexp.MustCompile(`^\d+(\.\d+)?$`)

// tearChangedPages does what a power loss during a write may do: every page on
// disk changed since the redo pointer keeps its first half, header and new LSN
// included, and has garbage in the second; with oldHeader it is the first half
// that did not reach the disk, so the page seems not to have the change. It
// returns the torn pages by file; with dry it only counts them.
func tearChangedPages(t *testing.T, dataDir string, oldHeader, dry bool) map[string]int {
	t.Helper()
	cf, err := control.ReadControlFile(dataDir)
	if err != nil || cf == nil {
		t.Fatalf("read pg_control: %v", err)
	}
	junk := []byte(strings.Repeat("Z", storage.BlockSize/2))
	torn := map[string]int{}
	for _, pattern := range []string{"base/*/*", "global/*"} {
		files, _ := filepath.Glob(filepath.Join(dataDir, pattern))
		for _, name := range files {
			if !relationFileRe.MatchString(filepath.Base(name)) {
				continue
			}
			data, err := os.ReadFile(name)
			if os.IsNotExist(err) {
				continue // dropped meanwhile
			} else if err != nil {
				t.Fatal(err)
			}
			rel, _ := filepath.Rel(dataDir, name)
			changed := false
			for off := 0; off+storage.BlockSize <= len(data); off += storage.BlockSize {
				page := data[off : off+storage.BlockSize]
				lsn := uint64(binary.LittleEndian.Uint32(page))<<32 | uint64(binary.LittleEndian.Uint32(page[4:]))
				if lsn > cf.CheckPointCopyRedo {
					copy(page[storage.BlockSize/2:], junk)
					if oldHeader {
						clear(page[:8])
						copy(page[storage.MustHeader(page).Lower():], junk)
					}
					torn[rel]++
					changed = true
				}
			}
			if changed && !dry {
				if err := os.WriteFile(name, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return torn
}

// TestRecoveryTornPages: the first change of a page after a checkpoint carries
// the page's image in its own record, so a crash in the middle of page writes
// loses nothing: not with checksums, where the torn page cannot be read, not
// without, where it looks newer than the record, and not when PostgreSQL
// recovers the directory. SIGKILL alone tears no page, so the test does.
func TestRecoveryTornPages(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	for _, tc := range []struct {
		name                          string
		checksums, oldHeader, byPGSQL bool
	}{
		{name: "Checksums", checksums: true},
		{name: "NoChecksums"},
		{name: "NoChecksumsOldHeader", oldHeader: true},
		{name: "PostgreSQL", checksums: true, byPGSQL: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir := filepath.Join(repo, "postgres", "local_install", "bin")
			if tc.byPGSQL {
				pgcluster.Available(t, binDir)
			}
			opts := cluster.Options{RepoRoot: repo, DataDir: filepath.Join(t.TempDir(), "data"),
				StartupWait: 60 * time.Second, ShutdownWait: 30 * time.Second}
			if !tc.checksums {
				opts.InitArgs = []string{"--no-data-checksums"}
			}
			g, err := cluster.New("torn-"+strings.ToLower(tc.name), opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := g.Init(); err != nil {
				t.Fatal(err)
			}
			if err := g.AppendPostgresqlConf("shared_buffers = 1MB\nbgwriter_delay = 10ms\nbgwriter_lru_maxpages = 1000\nautovacuum = off"); err != nil {
				t.Fatal(err)
			}
			if err := g.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = g.Kill() }()
			run := func(stmts ...string) {
				t.Helper()
				for _, s := range stmts {
					if err := runSQLSimple(t, g, s); err != nil {
						t.Fatalf("%s: %v", s, err)
					}
				}
			}
			// One table per kind of first change: the page of hot, locked and
			// deleted must not have had its image from another record.
			tables := []string{"ins", "hot", "locked", "deleted", "moved", "vacuumed"}
			for _, tab := range tables {
				run("CREATE TABLE "+tab+" (id int PRIMARY KEY, k text, v int)",
					"INSERT INTO "+tab+" SELECT g*10, md5(g::text), 0 FROM generate_series(1, 90) g",
					"CREATE INDEX "+tab+"_k ON "+tab+" (k)")
			}
			run("DELETE FROM vacuumed WHERE id % 20 = 0", "CREATE SEQUENCE sq",
				"CREATE TABLE filler (id int PRIMARY KEY, pad text)", "INSERT INTO filler SELECT g, repeat('x', 1900) FROM generate_series(1, 1000) g")
			if err := g.Checkpoint(); err != nil {
				t.Fatal(err)
			}
			run("INSERT INTO ins VALUES (5, 'x', 1)",
				"UPDATE hot SET v = v + 1 WHERE id <= 300",
				"BEGIN; SELECT id FROM locked WHERE id <= 300 FOR UPDATE; COMMIT",
				"DELETE FROM deleted WHERE id <= 300",
				"UPDATE moved SET k = 'm' || k WHERE id <= 300",
				"VACUUM vacuumed",
				"SELECT nextval('sq')",
				// Splits of leaves that have right siblings.
				"INSERT INTO ins SELECT g, md5(g::text), 2 FROM generate_series(1, 6000) g WHERE g % 10 <> 0 AND g <> 5",
				"ALTER TABLE hot ADD COLUMN extra int DEFAULT 7",
				"CREATE TABLE fresh AS SELECT g AS id, 'f' AS k, g AS v FROM generate_series(1, 500) g")
			tables = append(tables, "fresh")

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			want := map[string]string{}
			var files []string
			for _, tab := range tables {
				for _, scan := range []string{"seqscan", "indexscan"} {
					q := "SELECT count(*)||' '||sum(id)||' '||sum(v)||' '||min(k)||' '||max(k) FROM " + tab + " WHERE id > 0"
					if scan == "indexscan" {
						q += " AND id IN (5, 10, 300, 310, 900, 5999)"
					}
					want[q] = coldStartScalar(t, ctx, g, q)
				}
				files = append(files, coldStartScalar(t, ctx, g, "SELECT pg_relation_filepath('"+tab+"')"))
			}
			files = append(files, coldStartScalar(t, ctx, g, "SELECT pg_relation_filepath('ins_pkey')"))
			// Changed pages of each must be on disk: other pages take their buffers.
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
				missing := ""
				torn := tearChangedPages(t, g.DataDir(), tc.oldHeader, true)
				for _, f := range files {
					if torn[f] == 0 {
						missing += " " + f
					}
				}
				if missing == "" {
					break
				}
				run("SET enable_seqscan = off; SELECT sum(length(pad)) FROM filler WHERE id > 0")
				if time.Now().After(deadline) {
					t.Fatalf("changed pages not written: %s", missing)
				}
			}
			if err := g.Kill(); err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, c := range tearChangedPages(t, g.DataDir(), tc.oldHeader, false) {
				n += c
			}
			t.Logf("%d pages torn", n)

			if !tc.byPGSQL {
				if err := g.Start(); err != nil {
					log, _ := os.ReadFile(g.LogPath())
					t.Fatalf("start after the crash: %v\n%s", err, tailLines(string(log), 10))
				}
				for q, w := range want {
					for _, set := range []string{"enable_indexscan", "enable_seqscan"} {
						if got := coldStartScalar(t, ctx, g, "SET "+set+" = off; "+q); got != w {
							t.Errorf("%s = off, %s: %q, want %q", set, q, got, w)
						}
					}
				}
				run("INSERT INTO ins VALUES (100001, 'after', 1)")
				return
			}

			if err := os.Remove(filepath.Join(g.DataDir(), "postmaster.pid")); err != nil {
				t.Fatal(err)
			}
			pg, err := pgcluster.OpenExisting("torn-pg", pgcluster.Options{RepoRoot: repo, DataDir: g.DataDir(), User: "postgres", StartupWait: 60 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pg.Stop() }()
			pgLog := pgLogPathFor(g.DataDir())
			if err := pg.Start(); err != nil {
				log, _ := os.ReadFile(pgLog)
				t.Fatalf("PostgreSQL on the torn directory: %v\n%s", err, tailLines(string(log), 20))
			}
			if err := pg.WaitReady(ctx, 60*time.Second); err != nil {
				t.Fatal(err)
			}
			assertPGCrashRecoveryLog(t, pgLog)
			for q, w := range want {
				if got := s4Scalar(t, pg, pgLog, q); got != w {
					t.Errorf("PostgreSQL, %s: %q, want %q", q, got, w)
				}
			}
			assertNoFatalInPGLog(t, pgLog)
		})
	}
}
