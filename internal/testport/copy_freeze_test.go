package testport

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CopyFreeze: COPY ... (FREEZE) into a table created in the
// transaction stores frozen rows and, on the pages they fill, sets
// PD_ALL_VISIBLE and the visibility-map bits (heap_multi_insert with
// TABLE_INSERT_FROZEN): an index-only scan right after it — no VACUUM,
// autovacuum off — fetches no heap tuple, as on PG 18.3, also after a
// restart and after a crash. A plain COPY still fetches. An open cursor
// refuses the FREEZE ("prior transaction activity", 25000). M0150-0143.
func TestPort_CopyFreeze(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "copyfreeze")
	n.AppendConf("autovacuum = off\n")
	n.Start()

	data := filepath.Join(t.TempDir(), "rows.txt")
	var b strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	if err := os.WriteFile(data, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	n.SafePSQL("postgres", fmt.Sprintf(`begin; create table cf(a int primary key);
copy cf from '%[1]s' (freeze);
commit;
begin; create table plain(a int primary key);
copy plain from '%[1]s';
commit`, data))
	fetches := func(tbl string) string {
		out := n.SafePSQL("postgres", "set enable_seqscan = off; set enable_bitmapscan = off; explain (analyze, costs off, timing off, summary off) select a from "+tbl+" where a > 0")
		for _, l := range strings.Split(out, "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "Heap Fetches:") {
				return l
			}
		}
		return out
	}
	check := func(when string) {
		if got := fetches("cf"); got != "Heap Fetches: 0" {
			t.Errorf("%s: COPY FREEZE table: %q, want Heap Fetches: 0", when, got)
		}
		if got := n.SafePSQL("postgres", "select count(*), sum(a) from cf"); got != "5000|12502500" {
			t.Errorf("%s: rows %q", when, got)
		}
	}
	check("after COPY")
	if got := fetches("plain"); got == "Heap Fetches: 0" {
		t.Errorf("plain COPY: %q, want heap fetches (no visibility bits)", got)
	}
	out, err := n.PSQL("postgres", `declare h cursor with hold for select 1;
begin; create table cf2(a int); copy cf2 from '`+data+`' (freeze); commit`)
	if err == nil || !strings.Contains(err.Error(), "cannot perform COPY FREEZE because of prior transaction activity") {
		t.Errorf("COPY FREEZE with an open cursor: %q, %v", out, err)
	}
	n.Restart()
	check("after a restart")
	n.Crash()
	n.Start()
	check("after a crash")
}
