package postmaster

import (
	"bytes"
	"regexp"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/utils/misc"
)

// TestLogExtendedDuration checks check_log_duration's extended-protocol
// lines: "duration: N ms  bind <unnamed>/p: query" plus errdetail_params'
// DETAIL, clipped by log_parameter_max_length and left out at 0, and no line
// at all while log_min_duration_statement is -1. M0095-0004i4c.
func TestLogExtendedDuration(t *testing.T) {
	var buf bytes.Buffer
	reg := misc.BuildDefaultRegistry()
	s := &Server{cfg: Config{Registry: reg, ServerLog: &buf}}
	set := func(name, val string) {
		t.Helper()
		if err := reg.Set(name, val, misc.SourceConfigFile); err != nil {
			t.Fatal(err)
		}
	}
	set("log_line_prefix", "")
	params := []boundParam{{Text: "{ invalid "}, {IsNull: true}}

	s.logExtendedDuration(time.Now(), "bind", "", "p", "select $1, $2", params, true, misc.NewSessionRegistry(reg))
	if buf.Len() != 0 {
		t.Fatalf("log_min_duration_statement = -1 must log nothing: %q", buf.String())
	}
	set("log_min_duration_statement", "0")
	set("log_parameter_max_length", "7")
	s.logExtendedDuration(time.Now(), "bind", "", "p", "select $1, $2", params, true, misc.NewSessionRegistry(reg))
	want := regexp.MustCompile(`^LOG:  duration: \d+\.\d{3} ms  bind <unnamed>/p: select \$1, \$2\nDETAIL:  Parameters: \$1 = '\{ inval\.\.\.', \$2 = NULL\n$`)
	if !want.MatchString(buf.String()) {
		t.Errorf("bind line: %q", buf.String())
	}
	buf.Reset()
	set("log_parameter_max_length", "0")
	s.logExtendedDuration(time.Now(), "execute", "S1", "", "select $1, $2", params, true, misc.NewSessionRegistry(reg))
	if got := buf.String(); !regexp.MustCompile(`^LOG:  duration: \d+\.\d{3} ms  execute S1: select \$1, \$2\n$`).MatchString(got) {
		t.Errorf("max length 0 leaves DETAIL out: %q", got)
	}
}
