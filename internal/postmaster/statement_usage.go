package postmaster

// statement_usage.go — log_statement_stats (postgres.c ResetUsage /
// ShowUsage). M0149-0080g.

import (
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/misc"
)

// statementUsage is ResetUsage's snapshot, taken when a message starts.
// getrusage(RUSAGE_SELF) covers the process, which in PG is one backend. In
// goopg it is the whole server, and a connection's goroutine is not tied to
// a thread that could be measured instead. So everything but the elapsed
// time includes the work of other sessions running at the same time.
type statementUsage struct {
	r  syscall.Rusage
	at time.Time
}

// startStatementUsage returns a snapshot when log_statement_stats is on,
// else nil. A message uses the setting it started with
// (save_log_statement_stats): the statement that turns it off is still
// logged, the one that turns it on is not.
func startStatementUsage(sess *misc.SessionRegistry) *statementUsage {
	if sess == nil {
		return nil
	}
	if _, v, ok := sess.Get("log_statement_stats"); !ok || v != "on" {
		return nil
	}
	u := &statementUsage{at: time.Now()}
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u.r); err != nil {
		return nil
	}
	return u
}

// showUsage is ShowUsage: LOG title, with the usage since u as its DETAIL.
// Callers call it only when the message succeeded; in PG an ERROR jumps
// past it. A nil u logs nothing.
func (s *Server) showUsage(u *statementUsage, title string, sess *misc.SessionRegistry, connTx *connTxState) {
	if u == nil {
		return
	}
	var now syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &now); err != nil {
		return
	}
	detail := formatUsage(&u.r, &now, time.Since(u.at))
	// DETAIL's further lines are tab-indented, as send_message_to_server_log
	// writes them.
	s.cfg.Logger.Info(title+"\nDETAIL:  "+strings.ReplaceAll(detail, "\n", "\n\t"), s.prefixAttr(sess, connTx)...)
}

// formatUsage is ShowUsage's text for the usage from before to now.
func formatUsage(before, now *syscall.Rusage, elapsed time.Duration) string {
	const perSec = int64(time.Second / time.Microsecond)
	usec := func(t syscall.Timeval) int64 { return int64(t.Sec)*perSec + int64(t.Usec) }
	sec := func(us int64) string { return fmt.Sprintf("%d.%06d", us/perSec, us%perSec) }
	user, sys := usec(now.Utime), usec(now.Stime)
	var b strings.Builder
	b.WriteString("! system usage stats:\n")
	fmt.Fprintf(&b, "!\t%s s user, %s s system, %s s elapsed\n",
		sec(user-usec(before.Utime)), sec(sys-usec(before.Stime)), sec(elapsed.Microseconds()))
	fmt.Fprintf(&b, "!\t[%s s user, %s s system total]\n", sec(user), sec(sys))
	fmt.Fprintf(&b, "!\t%d kB max resident size\n", now.Maxrss)
	fmt.Fprintf(&b, "!\t%d/%d [%d/%d] filesystem blocks in/out\n",
		now.Inblock-before.Inblock, now.Oublock-before.Oublock, now.Inblock, now.Oublock)
	fmt.Fprintf(&b, "!\t%d/%d [%d/%d] page faults/reclaims, %d [%d] swaps\n",
		now.Majflt-before.Majflt, now.Minflt-before.Minflt, now.Majflt, now.Minflt,
		now.Nswap-before.Nswap, now.Nswap)
	fmt.Fprintf(&b, "!\t%d [%d] signals rcvd, %d/%d [%d/%d] messages rcvd/sent\n",
		now.Nsignals-before.Nsignals, now.Nsignals,
		now.Msgrcv-before.Msgrcv, now.Msgsnd-before.Msgsnd, now.Msgrcv, now.Msgsnd)
	fmt.Fprintf(&b, "!\t%d/%d [%d/%d] voluntary/involuntary context switches",
		now.Nvcsw-before.Nvcsw, now.Nivcsw-before.Nivcsw, now.Nvcsw, now.Nivcsw)
	return b.String()
}

// nonSuperuserName returns role, or "" when it is a superuser, as
// SessionRegistry.SetPrivilegeHook's currentRole expects. A role the catalog
// does not know is not a superuser. Without a role catalog (embedded and
// protocol-only servers) nothing is checked.
func (s *Server) nonSuperuserName(role string) string {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok || im == nil || role == "" || isSuperuserRoleName(role) {
		return ""
	}
	if oid, found := im.RoleOID(role); found && im.IsSuperuser(oid) {
		return ""
	}
	return role
}

// settingsRole is the role a SET of a superuser-only parameter is checked
// against: the SET ROLE / SET SESSION AUTHORIZATION role when there is one,
// else the session user. connTx.NonSuperuserRole alone is not enough: it is
// empty after a direct login, whoever logged in (M0149-0119).
func (s *Server) settingsRole(connTx *connTxState) string {
	if connTx.NonSuperuserRole != "" || connTx.SetRoleIsActive {
		return connTx.NonSuperuserRole
	}
	return s.nonSuperuserName(connTx.SessionUser)
}
