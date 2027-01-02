package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CommentOnQualifiedDomain pins M0150-0152: COMMENT ON DOMAIN and
// COMMENT ON CONSTRAINT … ON DOMAIN resolve a schema-qualified domain in its
// schema (get_object_address_type → LookupTypeNameOid), not the same-named
// domain on the search path, and the missing-constraint error names the
// domain as format_type_be does. Expected values are PostgreSQL 18.3's.
func TestPort_CommentOnQualifiedDomain(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "commentqualdomain")
	n.Start()

	n.SafePSQL("postgres", `CREATE SCHEMA dump_test;
CREATE DOMAIN dump_test.us_postal_code AS text CONSTRAINT nn NOT NULL;
CREATE DOMAIN public.us_postal_code AS text CONSTRAINT ck CHECK (VALUE <> '');
COMMENT ON CONSTRAINT nn ON DOMAIN dump_test.us_postal_code IS 'x';
COMMENT ON CONSTRAINT ck ON DOMAIN public.us_postal_code IS 'y';
COMMENT ON DOMAIN dump_test.us_postal_code IS 'dd';
COMMENT ON DOMAIN us_postal_code IS 'pd'`)
	if _, err := n.PSQL("postgres", "COMMENT ON CONSTRAINT ck ON DOMAIN dump_test.us_postal_code IS 'z'"); err == nil ||
		!strings.Contains(err.Error(), `constraint "ck" for domain dump_test.us_postal_code does not exist`) {
		t.Errorf("ck is public's: got %v", err)
	}
	for _, tc := range []struct{ sql, want string }{
		{"select string_agg(t.typnamespace::regnamespace || '=' || d.description, ',' order by t.typnamespace::regnamespace::text) from pg_description d join pg_type t on t.oid = d.objoid where d.classoid = 'pg_type'::regclass and t.typname = 'us_postal_code'",
			"dump_test=dd,public=pd"},
		{"select string_agg(c.conname || '=' || d.description, ',' order by c.conname) from pg_description d join pg_constraint c on c.oid = d.objoid", "ck=y,nn=x"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
}
