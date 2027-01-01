package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_UnknownColumnTypeRefused: a column type that does not exist is
// refused with 42704 "type ... does not exist" (typenameType), qualified or
// not, as an array, and in ALTER TABLE ADD COLUMN, and no table is created.
// M0150-0069 found the column created as text.
func TestPort_UnknownColumnTypeRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "unktype")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE ok1 (a int)")
	for _, c := range []struct{ q, want string }{
		{"CREATE TABLE nx (a public.nosuch)", `type "public.nosuch" does not exist`},
		{"CREATE TABLE nx2 (a nosuch)", `type "nosuch" does not exist`},
		{"CREATE TABLE nx3 (a nosuch[])", `type "nosuch[]" does not exist`},
		{"CREATE TABLE nx4 (a pg_catalog.nosuch)", `type "pg_catalog.nosuch" does not exist`},
		{"ALTER TABLE ok1 ADD COLUMN b nosuch", `type "nosuch" does not exist`},
	} {
		if _, err := n.PSQL("postgres", "\\set VERBOSITY verbose\n"+c.q); err == nil || !strings.Contains(err.Error(), "42704") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want 42704 %s", c.q, err, c.want)
		}
	}
	if got := n.SafePSQL("postgres", "SELECT count(*) FROM pg_class WHERE relname LIKE 'nx%'"); got != "0" {
		t.Errorf("%s tables created", got)
	}
}
