package postmaster

import (
	"bytes"
	"testing"

	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// TestLogStatementError checks the server-log lines for a failed statement
// (elog.c send_message_to_server_log, stderr format): ERROR, then DETAIL and
// HINT, with log_line_prefix, and the thresholds and verbosity applied.
// There is no backend slot in a unit test, so no STATEMENT line.
func TestLogStatementError(t *testing.T) {
	var buf bytes.Buffer
	reg := misc.BuildDefaultRegistry()
	s := &Server{cfg: Config{Registry: reg, ServerLog: &buf}}
	set := func(name, val string) {
		t.Helper()
		if err := reg.Set(name, val, misc.SourceConfigFile); err != nil {
			t.Fatal(err)
		}
	}
	set("log_line_prefix", "P ")
	s.logStatementError(errcodes.DivisionByZero, "division by zero", "d", "h", "")
	if want := "P ERROR:  division by zero\nP DETAIL:  d\nP HINT:  h\n"; buf.String() != want {
		t.Errorf("default verbosity: %q, want %q", buf.String(), want)
	}
	buf.Reset()
	set("log_error_verbosity", "terse")
	s.logStatementError(errcodes.DivisionByZero, "division by zero", "d", "h", "")
	if want := "P ERROR:  division by zero\n"; buf.String() != want {
		t.Errorf("terse: %q, want %q", buf.String(), want)
	}
	buf.Reset()
	set("log_error_verbosity", "verbose")
	s.logStatementError(errcodes.DivisionByZero, "division by zero", "", "", "")
	if want := "P ERROR:  22012: division by zero\n"; buf.String() != want {
		t.Errorf("verbose: %q, want %q", buf.String(), want)
	}
	buf.Reset()
	set("log_min_messages", "fatal")
	s.logStatementError(errcodes.DivisionByZero, "division by zero", "", "", "")
	if buf.Len() != 0 {
		t.Errorf("log_min_messages = fatal must drop an ERROR: %q", buf.String())
	}
}
