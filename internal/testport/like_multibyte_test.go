package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_LikeUnderscoreMatchesOneCharacter: under a UTF-8 server encoding
// LIKE's '_' matches one character, not one byte, and a '%' retry restarts on
// a character boundary (MatchText advances by NextChar). bytea LIKE stays
// bytewise (bytealike). goopg's walk advanced one byte, so 'é' LIKE '_' was
// false and 'é' LIKE '__' true. The PG 18.3 arm is the oracle. P0-E13.
func TestPort_LikeUnderscoreMatchesOneCharacter(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	checks := []struct{ query, want string }{
		{"SELECT 'é' LIKE '_', 'é' LIKE '__', 'aéb' LIKE 'a_b', 'é' ILIKE '_'", "t|f|t|t"},
		{"SELECT '日本語' LIKE '___', '日本語' LIKE '%_', '日本語' LIKE '_%_', '日本語' LIKE '%本_', 'x日本語y' LIKE '%_語_'", "t|t|t|t|t"},
		{"SELECT 'é' NOT LIKE '_', 'aé' LIKE 'a\\é', 'a_é' LIKE 'a\\__'", "f|t|t"},
		{"SELECT '\\xc3a9'::bytea LIKE '_', '\\xc3a9'::bytea LIKE '__', '\\x41c3a942'::bytea LIKE 'A__B', '\\x41c3a942'::bytea LIKE 'A_B'", "f|t|t|f"},
		{"SELECT count(*) FROM (VALUES ('café'), ('cafe'), ('caf'), ('cafés')) v(s) WHERE s LIKE 'caf_'", "2"},
	}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			// The PG node needs a UTF-8 database; initdb's default in the
			// test environment is SQL_ASCII, where LIKE is bytewise.
			var initArgs []string
			if kind.name == "pg18" {
				initArgs = []string{"--encoding=UTF8", "--locale=C"}
			}
			n := kind.new(t, repo, "n", initArgs...)
			n.Start()
			for _, c := range checks {
				if got := n.SafePSQL("postgres", c.query); got != c.want {
					t.Errorf("[%s] %s = %q, want %q", kind.name, c.query, got, c.want)
				}
			}
		})
	}
}
