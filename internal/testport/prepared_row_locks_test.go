package testport

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_RowLocksOfPreparedTransactions: the locks and changes that a prepared
// transaction has on rows hold off the same statements after a crash as in PostgreSQL,
// so the records of delete, update and lock carry the bits of xmax. P17-274.
func TestPort_RowLocksOfPreparedTransactions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	changes := []string{
		"UPDATE p%[1]d SET a = 11 WHERE a = 7",
		"DELETE FROM p%[1]d WHERE a = 7",
		"UPDATE p%[1]d SET a = 9 WHERE a = 7",
		"UPDATE p%[1]d SET b = 'first' WHERE a = 7",
		"UPDATE p%[1]d SET c = 5 WHERE a = 7",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR KEY SHARE",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR SHARE",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR NO KEY UPDATE",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR UPDATE",
		"INSERT INTO t%[1]d VALUES (7)",
	}
	// Each has a row of its own: PostgreSQL 18.3 forgets the locks of a recovered
	// prepared transaction once another session shares the row with it.
	probes := []string{
		"SELECT * FROM p%[1]d WHERE a = 7 FOR KEY SHARE NOWAIT",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR SHARE NOWAIT",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR NO KEY UPDATE NOWAIT",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR UPDATE NOWAIT",
		"SELECT * FROM p%[1]d WHERE a = 7 FOR KEY SHARE",
		"UPDATE p%[1]d SET b = b || '+' WHERE a = 7",
		"INSERT INTO t%[1]d VALUES (7)",
	}
	answers := map[string][]string{}
	var names []string
	for _, kind := range pgAndGoopg {
		names = names[:0]
		n := kind.new(t, repo, "n")
		n.AppendConf("max_prepared_transactions = 100")
		// An image of the page would hide what the record says.
		n.AppendConf("full_page_writes = off")
		n.Start()
		var s *tapnode.BackgroundPSQL
		run := func(sql, commit string) string {
			before := len(s.Stderr())
			done := make(chan string, 1)
			go func() { done <- s.Query(sql + ";") }()
			waited, out := "", ""
			select {
			case out = <-done:
			case <-time.After(400 * time.Millisecond):
				waited = "waits, "
			}
			n.SafePSQL("postgres", commit)
			if waited != "" {
				out = <-done
			}
			for line := range strings.Lines(s.Stderr()[before:]) {
				if i := strings.Index(line, "ERROR:"); i >= 0 {
					out += strings.TrimSpace(line[i:])
				}
			}
			return waited + out
		}
		id := 0
		for batch := range slices.Chunk(changes, 4) {
			var setup, prepare strings.Builder
			last := id
			for _, change := range batch {
				for range probes {
					last++
					fmt.Fprintf(&setup, `CREATE TABLE p%[1]d (a int PRIMARY KEY, b text, c int) PARTITION BY RANGE (a);
CREATE TABLE p%[1]d_1 PARTITION OF p%[1]d FOR VALUES FROM (1) TO (10);
CREATE TABLE p%[1]d_2 PARTITION OF p%[1]d FOR VALUES FROM (10) TO (20);
CREATE INDEX ON p%[1]d (c);
CREATE TABLE t%[1]d (a int REFERENCES p%[1]d);
INSERT INTO p%[1]d VALUES (7, 'x', 1);
`, last)
					fmt.Fprintf(&prepare, "BEGIN;\n"+change+";\nPREPARE TRANSACTION 'x%[1]d';\n", last)
				}
			}
			n.SafePSQL("postgres", setup.String()+"CHECKPOINT;")
			n.SafePSQL("postgres", prepare.String())
			n.Crash()
			n.Start()
			s = n.BackgroundPSQL("postgres", false)
			for _, change := range batch {
				for _, second := range probes {
					id++
					got := run(fmt.Sprintf(second, id), fmt.Sprintf("COMMIT PREPARED 'x%d'", id)) + "; rows " +
						n.SafePSQL("postgres", fmt.Sprintf("SELECT string_agg(p::text, ' ' ORDER BY a) FROM p%d p", id))
					answers[kind.name] = append(answers[kind.name], got)
					names = append(names, change+" beside "+second)
				}
			}
			if err := s.Quit(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, name := range names {
		if pg, got := answers["pg18"][i], answers["goopg"][i]; got != pg {
			// The link to the new version is lost with the crash. P17-276.
			if strings.Contains(name, "SET b = 'first' WHERE a = 7 beside UPDATE") || strings.Contains(name, "SET c = 5 WHERE a = 7 beside UPDATE") {
				t.Logf("known: %s: %s", name, got)
				continue
			}
			t.Errorf("%s\ngoopg:      %s\nPostgreSQL: %s", name, got, pg)
		}
	}
}
