package misc

import (
	"errors"
	"testing"
)

// TestSetStartupPrivilege: a superuser-only parameter in the startup packet
// needs the same privilege as SET (process_startup_options passes
// PGC_BACKEND for a non-superuser). A refused one is not applied, and
// ordinary parameters are not affected. M0149-0080g.
func TestSetStartupPrivilege(t *testing.T) {
	for _, c := range []struct {
		name, role string
		granted    bool
		refused    bool
	}{
		{"superuser", "", false, false},
		{"plain role", "d", false, true},
		{"role with SET privilege", "g", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := BuildDefaultRegistry()
			s := NewSessionRegistry(r)
			s.SetPrivilegeHook(func() string { return c.role }, func(string, string) bool { return c.granted })
			err := s.SetStartup("log_statement_stats", "on")
			_, got, _ := s.Get("log_statement_stats")
			if !c.refused {
				if err != nil || got != "on" {
					t.Errorf("value %q, %v; want on", got, err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.SQLState() != "42501" || ve.Msg != `permission denied to set parameter "log_statement_stats"` {
				t.Errorf("error %v, want 42501 permission denied", err)
			}
			if got != "off" {
				t.Errorf("a refused parameter was set to %q", got)
			}
			if err := s.SetStartup("datestyle", "Postgres, MDY"); err != nil {
				t.Errorf("an ordinary parameter was refused: %v", err)
			}
		})
	}
}
