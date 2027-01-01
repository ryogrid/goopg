package replication

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestLogReplicationCommands: with log_replication_commands on, a walsender
// logs "received replication command: <cmd>" for each replication command
// (the keywords repl_scanner.l recognises, SHOW included) and not for SQL;
// off, it logs nothing. M0150-0098.
func TestLogReplicationCommands(t *testing.T) {
	for _, on := range []bool{true, false} {
		var buf bytes.Buffer
		val := "off"
		if on {
			val = "on"
		}
		h := &Handler{cfg: Config{
			Logger:  slog.New(slog.NewTextHandler(&buf, nil)),
			Setting: func(name string) (string, bool) { return val, name == "log_replication_commands" },
		}}
		for _, cmd := range []string{"IDENTIFY_SYSTEM", "SHOW wal_level", "START_REPLICATION SLOT s LOGICAL 0/0", "SELECT 1", "TIMELINE_HISTORY 2"} {
			h.logReplicationCommand(cmd, strings.ToUpper(cmd))
		}
		out := buf.String()
		got := strings.Count(out, "received replication command: ")
		want := 0
		if on {
			want = 4
		}
		if got != want || strings.Contains(out, "SELECT 1") {
			t.Errorf("log_replication_commands=%s: %d lines, want %d:\n%s", val, got, want, out)
		}
	}
}
