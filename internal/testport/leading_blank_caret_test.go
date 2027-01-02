package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_LeadingBlankErrorCaret pins M0150-0155: the error position of a
// simple Query whose text starts with blanks is the offset in the query
// string (scanner_errposition / parser_errposition), so psql's caret sits
// under the token, not the number of blanks to its left. Expected carets
// are PostgreSQL 18.3's.
func TestPort_LeadingBlankErrorCaret(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "leadingblankcaret")
	n.Start()

	for _, tc := range []struct{ sql, line, caret string }{
		{"  blah;", "LINE 1:   blah;", "          ^"},
		{"   select 1 fromm x;", "LINE 1:    select 1 fromm x;", "                          ^"},
		{"   select nosuchcol from pg_class", "LINE 1:    select nosuchcol from pg_class", "                  ^"},
		{"\n\n  blah", "LINE 3:   blah", "          ^"},
	} {
		_, stderr, _ := n.PSQLCommands(n.ConnStr(), tc.sql) // -c keeps the blanks
		lines := strings.Split(stderr, "\n")
		found := false
		for i, l := range lines {
			if strings.HasSuffix(l, tc.line) && i+1 < len(lines) && lines[i+1] == tc.caret {
				found = true
			}
		}
		if !found {
			t.Errorf("%q: want %q then %q in\n%s", tc.sql, tc.line, tc.caret, stderr)
		}
	}
}
