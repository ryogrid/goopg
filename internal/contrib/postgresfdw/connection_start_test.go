package postgresfdw

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
)

func TestStartIsNotWaitedFor(t *testing.T) {
	pg := startPG(t)
	setTimeouts(t, 10*time.Second, time.Second)
	s := newTestSession(t, executor.SessionInfo{})
	um := s.addServer("s", pg.Port(), nil, nil)
	start := func() *RemoteConn {
		t.Helper()
		c, err := getConnection(s.Context, um, false, true)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	isPending := func(c *RemoteConn) bool { _, ok := c.PendingAreq.(*pendingStart); return ok }
	query := func(c *RemoteConn) {
		t.Helper()
		res, err := c.ExecQuery(s.Context, "SELECT 1")
		if err != nil || res == nil || res.Status != client.TuplesOK {
			t.Fatalf("query: %v, %v", res, err)
		}
	}
	commit := func() {
		t.Helper()
		if err := s.XactCallbacks.PreCommit(s.Context); err != nil {
			t.Fatal(err)
		}
		s.XactCallbacks.Commit()
	}
	kill := func(c *RemoteConn) {
		t.Helper()
		if err := syscall.Kill(c.BackendPID(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(10 * time.Second); !c.PeerClosed(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the backend does not end")
			}
		}
	}

	// A server that does not answer holds up only who uses it.
	s.XactCallbacks.Begin()
	c := s.connect(um)
	pid := c.BackendPID()
	query(c)
	commit()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	s.XactCallbacks.Begin()
	if start() != c || start() != c || !isPending(c) {
		t.Error("the second scan does not share the START TRANSACTION of the first")
	}
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if s.connect(um) != c || isPending(c) || c.TransactionStatus() != client.TxInTrans {
		t.Error("GetConnection has not waited for the answer")
	}
	commit()

	// An abort before the answer is read.
	s.XactCallbacks.Begin()
	start()
	s.XactCallbacks.Abort()
	if c.BackendPID() != pid || c.TransactionStatus() != client.TxIdle {
		t.Error("the connection is not kept")
	}

	// A dead connection is replaced, also for the scans that have it already.
	kill(c)
	s.XactCallbacks.Begin()
	a, b := start(), start()
	query(a)
	query(b)
	if a != c || c.BackendPID() == pid || c.TransactionStatus() != client.TxInTrans {
		t.Errorf("the dead connection is not replaced: %v", c)
	}
	commit()

	// Nobody has to know about one that was not used.
	kill(c)
	s.XactCallbacks.Begin()
	start()
	s.XactCallbacks.Abort()
	if len(s.warnings) != 0 {
		t.Errorf("warnings: %q", s.warnings)
	}

	// Another error is that of the statement, and the connection is given up.
	s.XactCallbacks.Begin()
	c = s.connect(um)
	commit()
	e := c.entry()
	s.XactCallbacks.Begin()
	start()
	if _, err := c.PendingAreq.(*pendingStart).end(s.Ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.doSQLCommandBegin("START nonsense"); err != nil {
		t.Fatal(err)
	}
	c.PendingAreq = &pendingStart{entry: e, user: um, sql: "START nonsense"}
	if err := c.ProcessPending(s.Context); err == nil || !strings.Contains(err.Error(), "syntax error") {
		t.Errorf("error = %v", err)
	}
	s.XactCallbacks.Abort()
	if e.conn != nil {
		t.Error("the connection is kept after a failed START TRANSACTION")
	}
}
