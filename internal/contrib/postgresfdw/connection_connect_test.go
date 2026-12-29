package postgresfdw

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
)

// gate passes connections on to a server once it is open.
type gate struct {
	ln       net.Listener
	accepted chan net.Conn // those that wait
	opened   chan struct{}
	open     func()

	mu      sync.Mutex
	breakAt string // cuts one connection at a message with this text
	holdAt  string // swallows one message with this text
}

func newGate(t *testing.T, target string) *gate {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{ln: ln, accepted: make(chan net.Conn, 10), opened: make(chan struct{})}
	g.open = sync.OnceFunc(func() { close(g.opened) })
	t.Cleanup(func() { ln.Close(); g.open() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			g.accepted <- c
			go g.pass(c, target)
		}
	}()
	return g
}

func (g *gate) pass(c net.Conn, target string) {
	defer c.Close()
	<-g.opened
	s, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer s.Close()
	go func() {
		_, _ = io.Copy(c, s)
		c.Close()
	}()
	buf := make([]byte, 8192)
	for {
		n, err := c.Read(buf)
		if err != nil {
			return
		}
		g.mu.Lock()
		cut := g.breakAt != "" && bytes.Contains(buf[:n], []byte(g.breakAt))
		if cut {
			g.breakAt = ""
		}
		held := g.holdAt != "" && bytes.Contains(buf[:n], []byte(g.holdAt))
		if held {
			g.holdAt = ""
		}
		g.mu.Unlock()
		if cut {
			return
		}
		if held {
			continue
		}
		if _, err := s.Write(buf[:n]); err != nil {
			return
		}
	}
}

func (g *gate) breakNext(text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.breakAt = text
}

func (g *gate) holdNext(text string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.holdAt = text
}

func (g *gate) port() int { return g.ln.Addr().(*net.TCPAddr).Port }

// waiting returns the next connection that was made.
func (g *gate) waiting(t *testing.T) net.Conn {
	t.Helper()
	select {
	case c := <-g.accepted:
		return c
	case <-time.After(20 * time.Second):
		t.Fatal("no connection is made")
		return nil
	}
}

// hungUp waits until the other side has closed c.
func hungUp(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.Copy(io.Discard, c); errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
		t.Error("the connection is still there")
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func TestConnectIsNotWaitedFor(t *testing.T) {
	pg := startPG(t)
	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(pg.Port()))
	s := newTestSession(t, executor.SessionInfo{})
	later := func(um *optimizer.UserMapping) *RemoteConn {
		t.Helper()
		c, err := getConnection(s.Context, um, false, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := c.PendingAreq.(*pendingConnect); !ok {
			t.Fatalf("pending: %T", c.PendingAreq)
		}
		return c
	}
	entry := func(um *optimizer.UserMapping) *connEntry {
		for _, e := range existingCache(s.Context).entries {
			if e.umid == um.OID {
				return e
			}
		}
		return nil
	}
	commit := func() {
		t.Helper()
		if err := s.XactCallbacks.PreCommit(s.Context); err != nil {
			t.Fatal(err)
		}
		s.XactCallbacks.Commit()
	}
	code := func(err error) string {
		var ee *executor.ExecError
		if errors.As(err, &ee) {
			return ee.Code
		}
		return ""
	}

	// Three servers are asked before the first has answered.
	gates, ums, conns := [3]*gate{}, [3]*optimizer.UserMapping{}, [3]*RemoteConn{}
	for i, name := range []string{"a", "b", "c"} {
		gates[i] = newGate(t, target)
		ums[i] = s.addServer(name, gates[i].port(), nil, nil)
	}
	s.XactCallbacks.Begin()
	for i, um := range ums {
		conns[i] = later(um)
		if later(um) != conns[i] {
			t.Error("a second scan has another connection")
		}
	}
	for i := 2; i >= 0; i-- {
		gates[i].waiting(t)
	}
	for _, g := range gates {
		g.open()
	}
	for i, c := range conns {
		if i == 2 { // GetConnection waits, too
			if s.connect(ums[i]) != c {
				t.Error("GetConnection returns another connection")
			}
		} else if err := c.ProcessPending(s.Context); err != nil {
			t.Fatal(err)
		}
		if e := entry(ums[i]); c.PendingAreq != nil || e.conn != c || e.xactDepth != 1 || c.TransactionStatus() != client.TxInTrans {
			t.Errorf("connection %d: %+v", i, e)
		}
		if res, err := c.ExecQuery(s.Context, "SHOW extra_float_digits"); err != nil || string(res.Value(0, 0)) != "3" {
			t.Errorf("connection %d is not configured: %v, %v", i, res, err)
		}
	}
	commit()
	for i, um := range ums {
		if e := entry(um); e.conn != conns[i] || e.xactDepth != 0 {
			t.Errorf("connection %d after the commit: %+v", i, e)
		}
	}

	// Nobody needed it in the end, or something else failed: it is given up, silently.
	for _, end := range []struct {
		name string
		f    func()
	}{
		{"commit", commit}, {"abort", s.XactCallbacks.Abort},
	} {
		for _, open := range []bool{false, true} {
			g := newGate(t, target)
			um := s.addServer(end.name+map[bool]string{false: "0", true: "1"}[open], g.port(), nil, nil)
			s.XactCallbacks.Begin()
			c := later(um)
			w := g.waiting(t)
			if open {
				g.open()
				<-c.PendingAreq.(*pendingConnect).done
			}
			end.f()
			if entry(um).conn != nil {
				t.Errorf("%s: the connection is kept", end.name)
			}
			if !open {
				hungUp(t, w)
			}
		}
	}
	if len(s.warnings) != 0 {
		t.Errorf("warnings: %q", s.warnings)
	}

	// Cancel.
	g := newGate(t, target)
	um := s.addServer("cancel", g.port(), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	s.Ctx = ctx
	s.XactCallbacks.Begin()
	c := later(um)
	w := g.waiting(t)
	time.AfterFunc(10*time.Millisecond, cancel)
	if err := c.ProcessPending(s.Context); code(err) != "57014" {
		t.Errorf("cancel: %v", err)
	}
	hungUp(t, w)
	s.XactCallbacks.Abort()
	s.Ctx = context.Background()

	// The connection breaks before the transaction has begun: a second attempt. When it is
	// still the one with the configuration that fails, the statement fails.
	g = newGate(t, target)
	g.open()
	um = s.addServer("breaks", g.port(), nil, nil)
	g.breakNext("START TRANSACTION")
	s.XactCallbacks.Begin()
	c = later(um)
	if err := c.ProcessPending(s.Context); err != nil || entry(um).conn != c || c.TransactionStatus() != client.TxInTrans {
		t.Errorf("after a break at START TRANSACTION: %v", err)
	}
	s.XactCallbacks.Abort()
	entry(um).disconnect()
	g.breakNext("SET timezone")
	s.XactCallbacks.Begin()
	if err := later(um).ProcessPending(s.Context); code(err) != "08006" || entry(um).conn != nil {
		t.Errorf("after a break at SET: %v", err)
	}
	s.XactCallbacks.Abort()

	// A server that refuses gives the same error either way.
	um = s.addServer("refuses", pg.Port(), []string{"dbname=nonesuch"}, nil)
	s.XactCallbacks.Begin()
	_, want := GetConnection(s.Context, um, false)
	err := later(um).ProcessPending(s.Context)
	if err == nil || want == nil || err.Error() != want.Error() || code(err) != "08001" || err.(*executor.ExecError).Detail != want.(*executor.ExecError).Detail {
		t.Errorf("error %v, want %v", err, want)
	}
	s.XactCallbacks.Abort()

	// The mapping changes meanwhile: the connection is used until the end of the transaction.
	g = newGate(t, target)
	um = s.addServer("changes", g.port(), nil, nil)
	s.XactCallbacks.Begin()
	c = later(um)
	s.im.RegisterUserMapping(catalog.BootstrapSuperuserOID, "other", nil)
	entry(um).mappingState = catalog.ForeignRowState{}
	existingCache(s.Context).epoch--
	g.open()
	if s.connect(um) != c || !entry(um).invalidated {
		t.Error("the connection is not marked")
	}
	commit()
	if entry(um).conn != nil {
		t.Error("the connection is kept after its mapping has changed")
	}
}

func TestConnectChecksFirst(t *testing.T) {
	s := newTestSession(t, executor.SessionInfo{})
	g := newGate(t, "127.0.0.1:1")
	um := s.addServer("s", g.port(), nil, nil)
	um.UserOID = 12345 // no superuser
	s.XactCallbacks.Begin()
	defer s.XactCallbacks.Abort()
	if _, err := getConnection(s.Context, um, false, true); err == nil || !strings.Contains(err.Error(), "password or GSSAPI") {
		t.Errorf("error = %v", err)
	}
	select {
	case <-g.accepted:
		t.Error("the server is asked although a password is missing")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestConnectPanics(t *testing.T) {
	s := newTestSession(t, executor.SessionInfo{})
	um := s.addServer("s", 1, nil, nil)
	s.XactCallbacks.Begin()
	defer s.XactCallbacks.Abort()
	cc, err := sessionCache(s.Context)
	if err != nil {
		t.Fatal(err)
	}
	e := cc.enterEntry(um.OID)
	p := &pendingConnect{entry: e, user: um, level: 1, cancel: func() {}, done: make(chan struct{})}
	e.conn = &RemoteConn{Conn: &client.Conn{}, PendingAreq: p, cache: cc}
	go p.run(s.Ctx, nil)
	defer func() {
		if recover() == nil || e.conn != nil {
			t.Error("the panic is lost, or the entry kept")
		}
	}()
	_ = p.Process(s.Context)
}

// TestConnectIsLeftBehind has connections that outlive what began them.
func TestConnectIsLeftBehind(t *testing.T) {
	pg := startPG(t)
	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(pg.Port()))
	s := newTestSession(t, executor.SessionInfo{})
	cc, err := sessionCache(s.Context)
	if err != nil {
		t.Fatal(err)
	}
	later := func(um *optimizer.UserMapping) (*connEntry, *RemoteConn) {
		t.Helper()
		c, err := getConnection(s.Context, um, false, true)
		if err != nil {
			t.Fatal(err)
		}
		return cc.enterEntry(um.OID), c
	}

	// The statement that began it has ended, and the next one waits for it.
	g := newGate(t, target)
	um := s.addServer("stopped", g.port(), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	s.Ctx = ctx
	s.XactCallbacks.Begin()
	e, c := later(um)
	g.waiting(t)
	cancel()
	<-c.PendingAreq.(*pendingConnect).done
	s.Ctx = context.Background()
	g.open()
	if err := c.ProcessPending(s.Context); err != nil || e.conn != c || c.TransactionStatus() != client.TxInTrans {
		t.Errorf("a connection of an earlier statement: %v", err)
	}
	s.XactCallbacks.Abort()

	// Everyone who has the connection gets the reason, not only the first.
	um = s.addServer("refuses", pg.Port(), []string{"dbname=nonesuch"}, nil)
	s.XactCallbacks.Begin()
	_, c = later(um)
	first := c.ProcessPending(s.Context)
	if _, second := c.ExecQuery(s.Context, "SELECT 1"); first == nil || second != first {
		t.Errorf("errors %v and %v", first, second)
	}
	s.XactCallbacks.Abort()

	// The server refuses to begin the transaction. As in upstream the connection is lost
	// for the rest of the local transaction, and used no more after it.
	um = s.addServer("begin", pg.Port(), nil, nil)
	s.XactCallbacks.Begin()
	cc.xactGotConnection = true
	e = cc.enterEntry(um.OID)
	k, err := cc.newConnector(s.Context, e, um)
	if err != nil {
		t.Fatal(err)
	}
	p := &pendingConnect{entry: e, user: um, level: 1, begin: []string{"START NONSENSE"}, cancel: func() {}, done: make(chan struct{})}
	e.conn, e.xactDepth = &RemoteConn{Conn: &client.Conn{}, PendingAreq: p, cache: cc}, 1
	go p.run(context.Background(), k)
	if err := p.Process(s.Context); err == nil || err.(*executor.ExecError).Code != "42601" {
		t.Errorf("error %v", err)
	}
	if _, err := GetConnection(s.Context, um, false); err == nil || err.(*executor.ExecError).Code != "08000" {
		t.Errorf("used again: %v", err)
	}
	s.XactCallbacks.Abort()
	if e.conn != nil {
		t.Error("the connection is kept")
	}

	// A subtransaction gives up what it began, and nothing else.
	for _, abort := range []bool{false, true} {
		outer, inner := newGate(t, target), newGate(t, target)
		name := map[bool]string{false: "released", true: "rolled back"}[abort]
		um1, um2 := s.addServer(name+" 1", outer.port(), nil, nil), s.addServer(name+" 2", inner.port(), nil, nil)
		s.XactCallbacks.Begin()
		e1, c1 := later(um1)
		pending := &pendingConnect{entry: nil, level: 2, cancel: func() {}}
		e2 := cc.enterEntry(um2.OID)
		pending.entry = e2
		e2.conn, e2.xactDepth = &RemoteConn{Conn: &client.Conn{}, PendingAreq: pending, cache: cc}, 2
		event := executor.SubXactPreCommit
		if abort {
			event = executor.SubXactAbort
		}
		if err := cc.subxactCallback(context.Background(), event, 2); err != nil {
			t.Error(err)
		}
		if e2.conn != nil || !pending.dropped || e1.conn != c1 {
			t.Errorf("%s: %+v, %+v", name, e1, e2)
		}
		outer.open()
		if err := c1.ProcessPending(s.Context); err != nil {
			t.Error(err)
		}
		s.XactCallbacks.Abort()
	}
	if len(s.warnings) != 0 {
		t.Errorf("warnings: %q", s.warnings)
	}
}

// TestConnectSavepointRefused: the connection is lost for the outer levels, too, as in upstream.
func TestConnectSavepointRefused(t *testing.T) {
	pg := startPG(t)
	s := newTestSession(t, executor.SessionInfo{})
	um := s.addServer("s", pg.Port(), nil, nil)
	cc, err := sessionCache(s.Context)
	if err != nil {
		t.Fatal(err)
	}
	s.XactCallbacks.Begin()
	cc.xactGotConnection = true
	e := cc.enterEntry(um.OID)
	k, err := cc.newConnector(s.Context, e, um)
	if err != nil {
		t.Fatal(err)
	}
	p := &pendingConnect{entry: e, user: um, level: 2, begin: []string{"START TRANSACTION", "SAVEPOINT 1"}, cancel: func() {}, done: make(chan struct{})}
	e.conn, e.xactDepth = &RemoteConn{Conn: &client.Conn{}, PendingAreq: p, cache: cc}, 2
	go p.run(context.Background(), k)
	if err := p.Process(s.Context); err == nil || err.(*executor.ExecError).Code != "42601" || e.xactDepth != 1 {
		t.Errorf("error %v, depth %d", err, e.xactDepth)
	}
	if err := cc.subxactCallback(context.Background(), executor.SubXactAbort, 2); err != nil || e.xactDepth != 1 {
		t.Errorf("rollback to: %v, depth %d", err, e.xactDepth)
	}
	if err := s.XactCallbacks.PreCommit(s.Context); err == nil || err.(*executor.ExecError).Code != "08000" {
		t.Errorf("commit: %v", err)
	}
	s.XactCallbacks.Abort()
	if e.conn != nil {
		t.Error("the connection is kept")
	}
}

// TestUnaskedConnection: only the end of the level that has made it closes one that
// upstream would not have.
func TestUnaskedConnection(t *testing.T) {
	pg := startPG(t)
	s := newTestSession(t, executor.SessionInfo{})
	cc, err := sessionCache(s.Context)
	if err != nil {
		t.Fatal(err)
	}
	for i, end := range []executor.SubXactEvent{executor.SubXactAbort, executor.SubXactPreCommit} {
		um := s.addServer("s"+strconv.Itoa(i), pg.Port(), nil, nil)
		s.XactCallbacks.Begin()
		c := s.connect(um)
		if _, err := c.ExecQuery(s.Context, "SAVEPOINT s2"); err != nil {
			t.Fatal(err)
		}
		e := cc.enterEntry(um.OID)
		e.xactDepth, e.unasked = 2, true
		if err := cc.subxactCallback(context.Background(), end, 3); err != nil || e.conn != c || e.xactDepth != 2 {
			t.Errorf("after level 3: %v, %+v", err, e)
		}
		if err := cc.subxactCallback(context.Background(), end, 2); err != nil || e.conn != nil || e.xactDepth != 0 {
			t.Errorf("after level 2: %v, %+v", err, e)
		}
		s.XactCallbacks.Abort()
	}
	if len(s.warnings) != 0 {
		t.Errorf("warnings: %q", s.warnings)
	}
}

// TestUnaskedConnectionIsAsked: an estimate that counts keeps the connection, also if
// it was made for one that did not.
func TestUnaskedConnectionIsAsked(t *testing.T) {
	pg := startPG(t)
	s := newTestSession(t, executor.SessionInfo{})
	um := s.addServer("s", pg.Port(), nil, nil)
	s.XactCallbacks.Begin()
	defer s.XactCallbacks.Abort()
	s.connect(um)
	e := existingCache(s.Context).enterEntry(um.OID)
	e.unasked = true
	p := &relPrivate{ctx: s.Context, conn: um}
	if _, err := p.remoteEstimate(&optimizer.FdwRelContext{Env: &optimizer.FdwEnv{}}, "EXPLAIN SELECT 1"); err != nil || e.unasked {
		t.Errorf("%v, unasked %v", err, e.unasked)
	}
}

// TestStartIsLostLate: the server ends the connection only when the abort has asked it to
// cancel START TRANSACTION. Nothing was done on it, so there is no warning.
func TestStartIsLostLate(t *testing.T) {
	pg := startPG(t)
	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(pg.Port()))
	for _, parallel := range []string{"false", "true"} {
		s := newTestSession(t, executor.SessionInfo{})
		g := newGate(t, target)
		g.open()
		um := s.addServer("s", g.port(), []string{"parallel_abort=" + parallel}, nil)
		s.XactCallbacks.Begin()
		s.connect(um)
		s.XactCallbacks.Abort()
		held := g.waiting(t)
		g.holdNext("START TRANSACTION")
		s.XactCallbacks.Begin()
		if c, err := getConnection(s.Context, um, false, true); err != nil || c.PendingAreq == nil {
			t.Fatalf("%v, %v", c, err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			select {
			case <-g.accepted: // the cancel request
				held.Close()
			case <-time.After(20 * time.Second):
				t.Error("no cancel request comes")
			}
		}()
		s.XactCallbacks.Abort()
		<-done
		if e := existingCache(s.Context).enterEntry(um.OID); e.conn != nil || len(s.warnings) != 0 {
			t.Errorf("parallel_abort %s: warnings %q, %+v", parallel, s.warnings, e)
		}
	}
}
