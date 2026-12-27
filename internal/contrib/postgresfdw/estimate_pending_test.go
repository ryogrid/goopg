package postgresfdw

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
)

// The planner can end without the answer to an EXPLAIN or a START TRANSACTION that it has
// sent (planState.overlapped), and the statement may still succeed.
func TestUnreadEstimate(t *testing.T) {
	pg := startPG(t)
	setTimeouts(t, 10*time.Second, time.Second)
	s := newTestSession(t, executor.SessionInfo{})
	um := s.addServer("s", pg.Port(), nil, nil)
	send := func(c *RemoteConn, sql string) *pendingEstimate {
		t.Helper()
		if err := c.SendQuery(sql); err != nil {
			t.Fatal(err)
		}
		p := &pendingEstimate{conn: c, sql: sql}
		c.PendingAreq = p
		return p
	}
	idle := func(what string, c *RemoteConn) {
		t.Helper()
		if c.PendingAreq != nil || c.TransactionStatus() != client.TxIdle {
			t.Errorf("%s: %v, status %v", what, c.PendingAreq, c.TransactionStatus())
		}
	}

	s.XactCallbacks.Begin()
	c := s.connect(um)
	p := send(c, "EXPLAIN SELECT 1")
	if err := s.XactCallbacks.PreCommit(s.Context); err != nil {
		t.Fatalf("commit: %v", err)
	}
	s.XactCallbacks.Commit()
	idle("commit", c)
	// Its owner still gets the answer.
	if err := p.Process(s.Context); err != nil || p.res == nil {
		t.Errorf("after the commit: %v, %v", p.res, err)
	}

	// The next user of the connection reads the answer, and an error is seen by both.
	s.XactCallbacks.Begin()
	p = send(s.connect(um), "EXPLAIN SELECT nonsense")
	_, first := getConnection(s.Context, um, false, true)
	second := p.Process(s.Context)
	if first == nil || second != first || !strings.Contains(first.Error(), `column "nonsense" does not exist`) {
		t.Errorf("errors: %v, %v", first, second)
	}
	s.XactCallbacks.Abort()
	idle("abort after an error", c)

	// The remote transaction has failed, so the local one must not commit.
	s.XactCallbacks.Begin()
	send(s.connect(um), "EXPLAIN SELECT nonsense")
	if err := s.XactCallbacks.PreCommit(s.Context); err == nil {
		t.Error("the commit succeeds after a failed estimate")
	}
	s.XactCallbacks.Abort()
	idle("abort after a failed commit", c)

	// An abort does not wait for an answer.
	s.XactCallbacks.Begin()
	send(s.connect(um), "SELECT pg_sleep(60)")
	began := time.Now()
	s.XactCallbacks.Abort()
	idle("abort of a slow one", c)
	if took := time.Since(began); took > 9*time.Second {
		t.Errorf("the abort took %v", took)
	}

	// START TRANSACTION, on a good connection and on a dead one.
	start := func() {
		t.Helper()
		if _, err := getConnection(s.Context, um, false, true); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.PendingAreq.(*pendingStart); !ok {
			t.Fatalf("pending: %v", c.PendingAreq)
		}
	}
	s.XactCallbacks.Begin()
	start()
	if err := s.XactCallbacks.PreCommit(s.Context); err != nil {
		t.Fatal(err)
	}
	s.XactCallbacks.Commit()
	idle("commit after START", c)
	if err := syscall.Kill(c.BackendPID(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for !c.PeerClosed() {
		time.Sleep(time.Millisecond)
	}
	s.XactCallbacks.Begin()
	start()
	if err := s.XactCallbacks.PreCommit(s.Context); err != nil {
		t.Errorf("commit with a dead connection that was not used: %v", err)
	}
	s.XactCallbacks.Commit()
	s.XactCallbacks.Begin()
	if c := s.connect(um); c.TransactionStatus() != client.TxInTrans {
		t.Error("no new connection")
	}
	s.XactCallbacks.Abort()
}
