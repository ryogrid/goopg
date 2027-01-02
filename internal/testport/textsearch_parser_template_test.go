package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_TextSearchParserTemplate: CREATE TEXT SEARCH PARSER / TEMPLATE in
// a user schema (DefineTSParser, DefineTSTemplate) make catalog rows that
// COMMENT ON, DROP (with the configurations / dictionaries that use them),
// a dictionary's TEMPLATE, a configuration's PARSER, a restart and pg_dump
// all see. They were parsed and discarded, so 002_pg_dump's setup failed on
// COMMENT ON TEXT SEARCH PARSER dump_test.alt_ts_prs1. M0110-0001o; output is
// PG 18.3's.
func TestPort_TextSearchParserTemplate(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "tsparsertemplate")
	n.Start()

	n.SafePSQL("postgres", `create schema dump_test;
CREATE TEXT SEARCH TEMPLATE dump_test.alt_ts_temp1 (lexize=dsimple_lexize);
CREATE TEXT SEARCH PARSER dump_test.alt_ts_prs1 (start = prsd_start, gettoken = prsd_nexttoken, end = prsd_end, lextypes = prsd_lextype);
COMMENT ON TEXT SEARCH PARSER dump_test.alt_ts_prs1 IS 'comment on text search parser';
COMMENT ON TEXT SEARCH TEMPLATE dump_test.alt_ts_temp1 IS 'comment on text search template';
create text search template dump_test.t5 (init = dsimple_init, lexize = dsimple_lexize);
create text search dictionary dump_test.d1 (template = dump_test.t5, stopwords = english);
create text search configuration dump_test.c1 (parser = dump_test.alt_ts_prs1);
alter text search configuration dump_test.c1 add mapping for asciiword with dump_test.d1`)
	for _, tc := range []struct{ sql, want string }{
		{"select prsname, prsnamespace::regnamespace, prsstart, prstoken, prsend, prsheadline, prslextype, obj_description(oid, 'pg_ts_parser') from pg_ts_parser where prsname = 'alt_ts_prs1'",
			"alt_ts_prs1|dump_test|prsd_start|prsd_nexttoken|prsd_end|-|prsd_lextype|comment on text search parser"},
		{"select tmplname, tmplinit, tmpllexize, obj_description(oid, 'pg_ts_template') from pg_ts_template where tmplname = 'alt_ts_temp1'",
			"alt_ts_temp1|-|dsimple_lexize|comment on text search template"},
		{"select ts_lexize('dump_test.d1', 'The'), ts_lexize('dump_test.d1', 'Cats')", "{}|{cats}"},
		{"select to_tsvector('dump_test.c1', 'The Cats sat')", "'cats':2 'sat':3"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}
	for _, tc := range []struct{ sql, want string }{
		{"create text search template dump_test.t2 (init = dsimple_init)", "text search template lexize method is required"},
		{"create text search template dump_test.t3 (foo = dsimple_lexize)", `text search template parameter "foo" not recognized`},
		{"create text search parser dump_test.p2 (start = prsd_start)", "text search parser gettoken method is required"},
		{"create text search template dump_test.alt_ts_temp1 (lexize = dsimple_lexize)", `duplicate key value violates unique constraint "pg_ts_template_tmplname_index"`},
		{"drop text search parser dump_test.alt_ts_prs1", "cannot drop text search parser dump_test.alt_ts_prs1 because other objects depend on it"},
		{"create text search dictionary dump_test.d0 (template = dump_test.alt_ts_temp1, stopwords = english)", `text search template "alt_ts_temp1" does not accept options`},
		{"drop text search parser pg_catalog.default", `cannot drop text search parser "default" because it is required by the database system`},
		{"comment on text search parser dump_test.nosuch is 'x'", `text search parser "dump_test.nosuch" does not exist`},
	} {
		if out, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.sql, out, err, tc.want)
		}
	}

	n.Restart()
	out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x", "-n", "dump_test",
		"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
	if err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, out)
	}
	for _, want := range []string{
		"CREATE TEXT SEARCH PARSER dump_test.alt_ts_prs1 (\n    START = prsd_start,\n    GETTOKEN = prsd_nexttoken,\n    END = prsd_end,\n    LEXTYPES = prsd_lextype );",
		"COMMENT ON TEXT SEARCH PARSER dump_test.alt_ts_prs1 IS 'comment on text search parser';",
		"CREATE TEXT SEARCH TEMPLATE dump_test.alt_ts_temp1 (\n    LEXIZE = dsimple_lexize );",
		"COMMENT ON TEXT SEARCH TEMPLATE dump_test.alt_ts_temp1 IS 'comment on text search template';",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("pg_dump after restart lacks %q", want)
		}
	}
	if got := n.SafePSQL("postgres", "drop text search parser dump_test.alt_ts_prs1 cascade; select count(*) from pg_ts_config where cfgname = 'c1'"); got != "0" {
		t.Errorf("DROP … CASCADE left the configuration: %q", got)
	}
	// DROP SCHEMA reaches the templates too.
	if got := n.SafePSQL("postgres", "drop schema dump_test cascade; select count(*) from pg_ts_template where tmplnamespace > 16000"); got != "0" {
		t.Errorf("DROP SCHEMA CASCADE left templates: %q", got)
	}
}
