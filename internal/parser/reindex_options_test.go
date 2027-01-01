package parser

import (
	"errors"
	"testing"
)

// TestReindexOptionList: REINDEX's parenthesised options are gram.y's
// utility_option_list read by ExecReindex's loop — CONCURRENTLY is one of
// them, values follow defGetBoolean, a later option wins, and an unknown
// name is "unrecognized REINDEX option" at the option. M0150-0110 found
// `REINDEX (CONCURRENTLY) TABLE t` a syntax error.
func TestReindexOptionList(t *testing.T) {
	for _, c := range []struct {
		sql                   string
		verbose, concurrently bool
		tablespace            string
	}{
		{"REINDEX (CONCURRENTLY) TABLE t", false, true, ""},
		{"REINDEX (VERBOSE false, CONCURRENTLY) TABLE t", false, true, ""},
		{"REINDEX (CONCURRENTLY true, CONCURRENTLY false) TABLE t", false, false, ""},
		{"REINDEX (CONCURRENTLY 1, VERBOSE on) INDEX i", true, true, ""},
		{"REINDEX (TABLESPACE ts, VERBOSE) SYSTEM", true, false, "ts"},
		{"REINDEX (CONCURRENTLY off) DATABASE", false, false, ""},
	} {
		stmts, err := Parse(c.sql)
		if err != nil || len(stmts) != 1 {
			t.Errorf("%q: %d statements, %v", c.sql, len(stmts), err)
			continue
		}
		r, ok := stmts[0].(*ReindexStmt)
		if !ok {
			t.Errorf("%q: %T, want *ReindexStmt", c.sql, stmts[0])
			continue
		}
		if r.Verbose != c.verbose || r.Concurrently != c.concurrently || r.Tablespace != c.tablespace {
			t.Errorf("%q: verbose=%v concurrently=%v tablespace=%q, want %v %v %q", c.sql, r.Verbose, r.Concurrently, r.Tablespace, c.verbose, c.concurrently, c.tablespace)
		}
	}
	for _, c := range []struct {
		sql, msg string
		pos      int
	}{
		{"REINDEX (FOO) TABLE t", `unrecognized REINDEX option "foo"`, 9},
		{`REINDEX (verbose, "Verbose") TABLE t`, `unrecognized REINDEX option "Verbose"`, 18},
		{"REINDEX (CONCURRENTLY 2) TABLE t", "concurrently requires a Boolean value", -1},
		{"REINDEX (VERBOSE 'yes') TABLE t", "verbose requires a Boolean value", -1},
		{"REINDEX (TABLESPACE) TABLE t", "tablespace requires a parameter", -1},
	} {
		_, err := Parse(c.sql)
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("%q: err %v, want a SyntaxError", c.sql, err)
			continue
		}
		if se.message() != c.msg || se.Pos != c.pos {
			t.Errorf("%q: %q at %d, want %q at %d", c.sql, se.message(), se.Pos, c.msg, c.pos)
		}
	}
}
