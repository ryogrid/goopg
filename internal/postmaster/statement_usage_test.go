package postmaster

import (
	"bytes"
	"log/slog"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/misc"
)

// TestFormatUsage pins ShowUsage's text (postgres.c), with the differences
// borrowed across the second boundary. M0149-0080g.
func TestFormatUsage(t *testing.T) {
	before := &syscall.Rusage{
		Utime: syscall.Timeval{Sec: 1, Usec: 900000}, Stime: syscall.Timeval{Sec: 0, Usec: 5},
		Inblock: 1, Oublock: 2, Majflt: 3, Minflt: 4, Nswap: 5, Nsignals: 6, Msgrcv: 7, Msgsnd: 8, Nvcsw: 9, Nivcsw: 10,
	}
	now := &syscall.Rusage{
		Utime: syscall.Timeval{Sec: 2, Usec: 100000}, Stime: syscall.Timeval{Sec: 0, Usec: 12}, Maxrss: 11624,
		Inblock: 11, Oublock: 22, Majflt: 33, Minflt: 44, Nswap: 55, Nsignals: 66, Msgrcv: 77, Msgsnd: 88, Nvcsw: 99, Nivcsw: 110,
	}
	want := strings.Join([]string{
		"! system usage stats:",
		"!\t0.200000 s user, 0.000007 s system, 1.000098 s elapsed",
		"!\t[2.100000 s user, 0.000012 s system total]",
		"!\t11624 kB max resident size",
		"!\t10/20 [11/22] filesystem blocks in/out",
		"!\t30/40 [33/44] page faults/reclaims, 50 [55] swaps",
		"!\t60 [66] signals rcvd, 70/80 [77/88] messages rcvd/sent",
		"!\t90/100 [99/110] voluntary/involuntary context switches",
	}, "\n")
	if got := formatUsage(before, now, time.Second+98*time.Microsecond); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestShowUsageUsesTheStartingSetting: nothing is measured or logged while
// log_statement_stats is off, and a message uses the setting it started
// with (save_log_statement_stats).
func TestShowUsageUsesTheStartingSetting(t *testing.T) {
	r := misc.BuildDefaultRegistry()
	sess := misc.NewSessionRegistry(r)
	var log bytes.Buffer
	s := &Server{cfg: Config{Logger: slog.New(slog.NewTextHandler(&log, nil)), Registry: r}}

	off := startStatementUsage(sess)
	if err := sess.Set("log_statement_stats", "on", false); err != nil {
		t.Fatal(err)
	}
	s.showUsage(off, "QUERY STATISTICS", sess, nil)
	if off != nil || log.Len() != 0 {
		t.Errorf("logged %q for a message that started with the setting off", log.String())
	}
	on := startStatementUsage(sess)
	if err := sess.Set("log_statement_stats", "off", false); err != nil {
		t.Fatal(err)
	}
	s.showUsage(on, "QUERY STATISTICS", sess, nil)
	if got := log.String(); !strings.Contains(got, `QUERY STATISTICS\nDETAIL:  ! system usage stats:\n\t!\t`) {
		t.Errorf("log = %q", got)
	}
}

// TestSettingsRole: a SET of a superuser-only parameter is checked against
// the session user after a direct login, which leaves
// connTx.NonSuperuserRole empty, and against the role in effect after SET
// ROLE. A role the catalog does not know is not a superuser. M0149-0080g.
func TestSettingsRole(t *testing.T) {
	im := catalog.NewInMemory()
	im.RegisterRole("plain")
	im.RegisterRole("boss")
	im.SetRoleAttrs("boss", catalog.RoleAttrs{Superuser: true})
	s := &Server{cfg: Config{Catalog: im}}
	for _, c := range []struct {
		name string
		tx   *connTxState
		want string
	}{
		{"bootstrap superuser", &connTxState{SessionUser: "postgres"}, ""},
		{"direct login", &connTxState{SessionUser: "plain"}, "plain"},
		{"direct login as a superuser role", &connTxState{SessionUser: "boss"}, ""},
		{"unknown role", &connTxState{SessionUser: "ghost"}, "ghost"},
		{"SET ROLE", &connTxState{SessionUser: "postgres", NonSuperuserRole: "plain", SetRoleIsActive: true}, "plain"},
		{"SET ROLE postgres", &connTxState{SessionUser: "boss", SetRoleIsActive: true}, ""},
	} {
		if got := s.settingsRole(c.tx); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := (&Server{}).nonSuperuserName("anyone"); got != "" {
		t.Errorf("without a role catalog: %q, want no check", got)
	}
}
