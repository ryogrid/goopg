package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_UserMappingOptionsVisibility: pg_user_mappings shows a mapping's
// options, which hold remote passwords, only to the roles system_views.sql
// names, and pg_user_mapping itself is closed to everyone but superusers.
func TestPort_UserMappingOptionsVisibility(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.SafePSQL("postgres", `CREATE ROLE u1; CREATE ROLE u2; CREATE ROLE u3; CREATE ROLE su SUPERUSER;
CREATE FOREIGN DATA WRAPPER w; CREATE SERVER s FOREIGN DATA WRAPPER w; GRANT USAGE ON FOREIGN SERVER s TO u1, u3;
CREATE USER MAPPING FOR u1 SERVER s OPTIONS (password 'one');
CREATE USER MAPPING FOR u2 SERVER s OPTIONS (password 'two');
CREATE USER MAPPING FOR PUBLIC SERVER s OPTIONS (password 'pub');`)
	const q = "SELECT usename, coalesce(umoptions::text, '-') FROM pg_user_mappings ORDER BY 1"
	all := "public|{password=pub}\nu1|{password=one}\nu2|{password=two}"
	for _, c := range []struct{ role, want string }{
		{"postgres", all},
		{"su", all},
		{"u1", "public|-\nu1|{password=one}\nu2|-"},
		{"u2", "public|-\nu1|-\nu2|-"}, // its own mapping, but no USAGE on the server
		{"u3", "public|-\nu1|-\nu2|-"},
	} {
		if got := strings.TrimSpace(n.SafePSQL("postgres", "SET ROLE "+c.role+"; "+q)); got != c.want {
			t.Errorf("as %s:\n%s\nwant\n%s", c.role, got, c.want)
		}
	}
	for role, denied := range map[string]bool{"u1": true, "u3": true, "su": false, "postgres": false} {
		_, stderr, exit := n.PSQLExit("postgres", "SET ROLE "+role+"; SELECT umoptions FROM pg_user_mapping")
		if denied != (exit != 0) || denied && !strings.Contains(stderr, "permission denied for table pg_user_mapping") {
			t.Errorf("pg_user_mapping as %s: exit %d, %q", role, exit, stderr)
		}
	}
}
