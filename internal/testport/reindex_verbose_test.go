package testport

import (
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_ReindexVerbose pins M0150-0158: REINDEX (VERBOSE) reports each
// index it rebuilds (index.c reindex_index, the TOAST index first, then by
// OID) with pg_rusage_show's CPU line, a table line per table of REINDEX
// SCHEMA / a partitioned table (ReindexMultipleInternal), and the
// CONCURRENTLY forms' qualified end-of-command report
// (ReindexRelationConcurrently). Expected lines are PostgreSQL 18.3's with the
// CPU figures and the TOAST OID masked.
func TestPort_ReindexVerbose(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "reindexverbose")
	n.Start()

	n.SafePSQL("postgres", `create table vt(a int primary key, b int unique, c text);
create index vt_c on vt(c);
create schema s58; create table s58.w(a int primary key);
create table pt(a int primary key) partition by range(a); create table pt1 partition of pt for values from (0) to (10)`)
	mask := regexp.MustCompile(`[0-9]+\.[0-9]{2} s|pg_toast_[0-9]+`)
	for _, tc := range []struct{ sql, want string }{
		{"reindex (verbose) index vt_c", `INFO:  index "vt_c" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #`},
		{"reindex (verbose) table vt", `INFO:  index "#_index" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #
INFO:  index "vt_pkey" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #
INFO:  index "vt_b_key" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #
INFO:  index "vt_c" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #`},
		{"reindex (verbose) schema s58", `INFO:  index "w_pkey" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #
INFO:  table "s58.w" was reindexed`},
		{"reindex (verbose) table concurrently vt", `INFO:  index "public.vt_pkey" was reindexed
INFO:  index "public.vt_b_key" was reindexed
INFO:  index "public.vt_c" was reindexed
INFO:  index "pg_toast.#_index" was reindexed
INFO:  table "public.vt" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #.`},
		{"reindex (verbose) table pt", `INFO:  index "pt1_pkey" was reindexed
DETAIL:  CPU: user: # system: # elapsed: #
INFO:  table "public.pt1" was reindexed`},
	} {
		_, stderr, _ := n.PSQLCommands(n.ConnStr(), tc.sql)
		got := strings.TrimSpace(strings.ReplaceAll(mask.ReplaceAllString(stderr, "#"), "#,", "#"))
		if got != tc.want {
			t.Errorf("%s:\ngot\n%s\nwant\n%s", tc.sql, got, tc.want)
		}
	}
}
