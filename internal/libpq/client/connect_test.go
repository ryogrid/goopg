package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartupPacket(t *testing.T) {
	t.Setenv("PGTZ", "UTC")
	t.Setenv("PGDATESTYLE", "Default")
	got := make(chan map[string]string, 1)
	srv := serve(t, func(_ int, s *fakeSession) {
		got <- s.plainStartup()
		s.welcome()
		s.drain()
	})
	c, err := Connect(testContext(t), srv.kv("dbname=d", "options=-c a=b", "fallback_application_name=fb", "client_encoding=UTF8"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	want := map[string]string{"user": "u", "database": "d", "options": "-c a=b", "application_name": "fb", "client_encoding": "UTF8", "timezone": "UTC"}
	if g := <-got; fmt.Sprint(g) != fmt.Sprint(want) {
		t.Errorf("startup parameters %v, want %v", g, want)
	}
	if c.ServerVersion() != 180003 || c.BackendPID() != 4711 || c.UsedPassword() || c.SSLInUse() ||
		c.TransactionStatus() != TxIdle || c.Status() != StatusOK || c.ParameterStatus("client_encoding") != "UTF8" {
		t.Errorf("state after connecting: %d %d %v", c.ServerVersion(), c.BackendPID(), c.TransactionStatus())
	}
}

func TestServerVersionNumber(t *testing.T) {
	for s, want := range map[string]int{"18.3": 180003, "18beta1": 180000, "9.6.5": 90605, "9.6": 90600, "9.6devel": 90600, "x": 0} {
		if got := parseServerVersion(s); got != want {
			t.Errorf("%s: %d, want %d", s, got, want)
		}
	}
}

func TestUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "sock")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, ".s.PGSQL.77"))
	if err != nil {
		t.Fatal(err)
	}
	serveOn(t, ln, func(_ int, s *fakeSession) {
		// sslmode=require has no effect on a Unix-domain socket.
		if code, _ := s.startup(); code != protocol30 {
			return
		}
		s.welcome()
		s.drain()
	})
	c, err := Connect(testContext(t), kvs("host="+dir, "port=77", "sslmode=require"))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	sock := dir + "/.s.PGSQL.77"
	if CanDetectPeerClose { // SO_PEERCRED has the same platforms
		if got, want := connectFails(t, kvs("host="+dir, "port=77", "requirepeer=no such user")),
			`connection to server on socket "`+sock+`" failed: requirepeer specifies "no such user", but actual peer user name is "`; !strings.HasPrefix(got, want) {
			t.Errorf("requirepeer: %s", got)
		}
	}
	if got, want := connectFails(t, kvs("host="+dir, "port=78")), `connection to server on socket "`+dir+`/.s.PGSQL.78" failed: No such file or directory`+
		"\n\tIs the server running locally and accepting connections on that socket?"; got != want {
		t.Errorf("missing socket: %s", got)
	}
	long := "/" + strings.Repeat("x", 100)
	if got, want := connectFails(t, kvs("host="+long)), `Unix-domain socket path "`+long+`/.s.PGSQL.5432" is too long (maximum 107 bytes)`; got != want {
		t.Errorf("long path: %s", got)
	}
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestHostListAndMessages(t *testing.T) {
	refused := closedPort(t)
	srv := serve(t, func(_ int, s *fakeSession) {
		s.plainStartup()
		s.welcome()
		s.drain()
	})
	c, err := Connect(testContext(t), kvs("host=127.0.0.1,127.0.0.1,127.0.0.1", fmt.Sprintf("port=70000,%d,%d", refused, srv.Port)))
	if err != nil {
		t.Fatalf("the third host must be used: %v", err)
	}
	if c.ErrorMessage() != "" {
		t.Errorf("messages about other hosts remain: %q", c.ErrorMessage())
	}
	c.Close()

	got := connectFails(t, kvs("host=127.0.0.1,localhost", "hostaddr=,127.0.0.1", fmt.Sprintf("port=70000,%d", refused)))
	want := fmt.Sprintf("invalid port number: \"70000\"\n"+
		"connection to server at \"127.0.0.1\", port %d failed: Connection refused\n"+
		"\tIs the server running on that host and accepting TCP/IP connections?", refused)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := connectFails(t, kvs("hostaddr=300.1.1.1")); got != `could not parse network address "300.1.1.1": Name or service not known` {
		t.Error(got)
	}
}

func TestParseIPLikeInetAton(t *testing.T) {
	for in, want := range map[string]string{
		"127.1": "127.0.0.1", "2130706433": "127.0.0.1", "0x7f.0.0.1": "127.0.0.1", "010.0.0.1": "8.0.0.1", "1.2.3.4": "1.2.3.4", "::1": "::1",
		"1.2.3.4.5": "", "256.1.1.1": "", "a": "", "1..2": "", "08.1.1.1": "", "": "",
	} {
		ip, ok := parseIP(in)
		if ok != (want != "") || ok && ip.String() != want {
			t.Errorf("%q: %v %v, want %q", in, ip, ok, want)
		}
	}
}

func TestCannotConnectNowTriesNextHost(t *testing.T) {
	srv := serve(t, func(n int, s *fakeSession) {
		s.plainStartup()
		if n == 0 {
			s.send('E', errorBody("FATAL", "57P03", "the database system is starting up"))
			return
		}
		s.welcome()
		s.drain()
	})
	c, err := Connect(testContext(t), kvs("host=127.0.0.1,127.0.0.1", fmt.Sprint("port=", srv.Port), "sslmode=disable"))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

// Any other error ends the attempt, further hosts are not tried.
func TestLoginErrorIsFinal(t *testing.T) {
	srv := serve(t, func(n int, s *fakeSession) {
		if n > 0 {
			t.Error("the second host was tried")
		}
		s.plainStartup()
		s.send('E', errorBody("FATAL", "3D000", "database \"x\" does not exist"))
	})
	got := connectFails(t, kvs("host=127.0.0.1,127.0.0.1", fmt.Sprint("port=", srv.Port), "sslmode=disable"))
	if want := srv.prefix() + "FATAL:  database \"x\" does not exist"; got != want {
		t.Errorf("got %s", got)
	}
}

func TestSSLModeFallback(t *testing.T) {
	// The server refuses SSL and then the login: prefer has nothing left to try.
	srv := serve(t, func(n int, s *fakeSession) {
		s.plainStartup()
		s.send('E', errorBody("FATAL", "28000", "no"))
	})
	if got, want := connectFails(t, srv.kv()), srv.prefix()+"FATAL:  no"; got != want {
		t.Errorf("prefer: %s", got)
	}
	if got, want := connectFails(t, srv.kv("sslmode=require")), srv.prefix()+"server does not support SSL, but SSL was required"; got != want {
		t.Errorf("require: %s", got)
	}
	// allow starts without SSL and tries it after a failure.
	if got, want := connectFails(t, srv.kv("sslmode=allow")), srv.prefix()+"FATAL:  no\n"+srv.prefix()+"server does not support SSL, but SSL was required"; got != want {
		t.Errorf("allow: %s", got)
	}
}

func TestApplicationNameRetry(t *testing.T) {
	srv := serve(t, func(n int, s *fakeSession) {
		p := s.plainStartup()
		if _, ok := p["application_name"]; ok {
			s.auth(0, "")
			s.send('E', errorBody("FATAL", "42704", "unrecognized configuration parameter \"application_name\""))
			return
		}
		s.welcome()
		s.drain()
	})
	c, err := Connect(testContext(t), srv.kv("application_name=x"))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestTargetSessionAttrs(t *testing.T) {
	type server struct {
		params  []string
		answers map[string]string
	}
	primary := server{params: []string{"default_transaction_read_only=off", "in_hot_standby=off"}}
	standby := server{params: []string{"default_transaction_read_only=off", "in_hot_standby=on"}}
	oldStandby := server{answers: map[string]string{"SHOW transaction_read_only": "on", "SELECT pg_catalog.pg_is_in_recovery()": "t"}}

	for _, c := range []struct {
		target  string
		servers []server
		wantIdx int // of the server chosen, -1 for failure
		errText string
	}{
		{"any", []server{standby, primary}, 0, ""},
		{"read-write", []server{standby, primary}, 1, ""},
		{"read-write", []server{oldStandby, primary}, 1, ""},
		{"read-only", []server{primary, standby}, 1, ""},
		{"primary", []server{oldStandby, primary}, 1, ""},
		{"standby", []server{primary, oldStandby}, 1, ""},
		{"prefer-standby", []server{primary, standby}, 1, ""},
		{"prefer-standby", []server{primary, primary}, 0, ""},
		{"primary", []server{standby}, -1, "server is in hot standby mode"},
		{"standby", []server{primary}, -1, "server is not in hot standby mode"},
		{"read-write", []server{standby}, -1, "session is read-only"},
		{"read-only", []server{primary}, -1, "session is not read-only"},
	} {
		var hosts, ports []string
		for i, sv := range c.servers {
			srv := serve(t, func(_ int, s *fakeSession) {
				s.plainStartup()
				s.auth(0, "")
				s.param("server_version", "13.0")
				s.param("index", fmt.Sprint(i))
				for _, p := range sv.params {
					k, v, _ := strings.Cut(p, "=")
					s.param(k, v)
				}
				s.raw(readyIdle)
				for {
					typ, q := s.recv()
					if typ != 'Q' {
						return
					}
					s.raw(rowDescription("x") + dataRow(sv.answers[strings.TrimRight(q, "\x00")]) + msg('C', "SELECT 1\x00") + readyIdle)
				}
			})
			hosts, ports = append(hosts, "127.0.0.1"), append(ports, fmt.Sprint(srv.Port))
		}
		conn, err := Connect(testContext(t), kvs("host="+strings.Join(hosts, ","), "port="+strings.Join(ports, ","), "target_session_attrs="+c.target))
		if c.wantIdx < 0 {
			if err == nil || !strings.HasSuffix(err.Error(), "failed: "+c.errText) {
				t.Errorf("%s: %v, want %s", c.target, err, c.errText)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.target, err)
			continue
		}
		if got := conn.ParameterStatus("index"); got != fmt.Sprint(c.wantIdx) {
			t.Errorf("%s: connected to server %s, want %d", c.target, got, c.wantIdx)
		}
		conn.Close()
	}
}

func TestConnectTimeout(t *testing.T) {
	srv := serve(t, func(_ int, s *fakeSession) { s.drain() }) // never answers
	start := time.Now()
	got := connectFails(t, srv.kv("connect_timeout=1"))
	if want := srv.prefix() + "timeout expired"; got != want {
		t.Errorf("got %s", got)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 10*time.Second {
		t.Errorf("took %v", d)
	}

	// ConnectPoll ignores the option, only the context ends it.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if _, err := ConnectPoll(ctx, srv.kv("connect_timeout=1")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ConnectPoll: %v, want the context's error", err)
	}
	ctx, cancel2 := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel2)
	if _, err := Connect(ctx, srv.kv()); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestStartupGarbage(t *testing.T) {
	for _, c := range []struct{ reply, want string }{
		{"HTTP/1.1 400", "expected authentication request from server, but received H"},
		{"R\x00\x00\x00\x07abc", "received invalid authentication request"},
		{"R\x7f\xff\xff\xffabc", "received invalid authentication request"},
		{"v\x00\x00\x00\x04", "received invalid protocol negotiation message"},
		{"Ecould not fork new process\n\x00", "could not fork new process"},
		{"", "server closed the connection unexpectedly\n\tThis probably means the server terminated abnormally\n\tbefore or while processing the request."},
		{msg('R', be32(0)) + rowDescription("x") + msg('C', "SELECT 0\x00"), "unexpected message from server during startup"},
		{msg('v', be32(2<<16)+be32(0)), "received invalid protocol negotiation message: server requested downgrade to pre-3.0 protocol version"},
		{msg('v', be32(protocol30)+be32(0)), "received invalid protocol negotiation message: server negotiated but asks for no changes"},
		{msg('v', be32(protocol32)+be32(0)), "received invalid protocol negotiation message: server requested downgrade to a higher-numbered version"},
		{msg('v', be32(protocol30)+be32(1)+"_pq_.x\x00"), `received invalid protocol negotiation message: server reported an unsupported parameter that was not requested ("_pq_.x")`},
	} {
		srv := serve(t, func(_ int, s *fakeSession) {
			s.plainStartup()
			s.raw(c.reply)
		})
		if got, want := connectFails(t, srv.kv("sslmode=disable")), srv.prefix()+c.want; got != want {
			t.Errorf("%q:\ngot  %s\nwant %s", c.reply, got, want)
		}
	}
}

func TestProtocolNegotiation(t *testing.T) {
	longKey := strings.Repeat("k", 32)
	srv := serve(t, func(n int, s *fakeSession) {
		code, _ := s.startup()
		if code != protocol32 {
			t.Errorf("version %x requested", code)
		}
		if n == 0 { // a 3.0 server
			s.send('v', be32(protocol30)+be32(0))
		}
		s.auth(0, "")
		if n == 0 {
			s.send('K', be32(1)+"abcd")
		} else {
			s.send('K', be32(1)+longKey)
		}
		s.raw(readyIdle)
		s.drain()
	})
	for _, wantKey := range []string{"abcd", longKey} {
		c, err := Connect(testContext(t), srv.kv("sslmode=disable", "max_protocol_version=latest"))
		if err != nil {
			t.Fatal(err)
		}
		if string(c.cancelKey) != wantKey {
			t.Errorf("cancel key %q", c.cancelKey)
		}
		c.Close()
	}
}

func TestCancelKeyTooLongForProtocol30(t *testing.T) {
	srv := serve(t, func(_ int, s *fakeSession) {
		s.plainStartup()
		s.auth(0, "")
		s.send('K', be32(1)+"abcde")
		s.raw(readyIdle)
	})
	if got, want := connectFails(t, srv.kv()), srv.prefix()+"received invalid BackendKeyData message: cancel key with length 5 not allowed in protocol version 3.0 (must be 4 bytes)"; got != want {
		t.Errorf("got %s", got)
	}
}

func TestKeepaliveOptions(t *testing.T) {
	srv := serve(t, func(_ int, s *fakeSession) {
		if s.plainStartup() != nil {
			s.welcome()
			s.drain()
		}
	})
	if got, want := connectFails(t, srv.kv("keepalives=x")), srv.prefix()+`invalid integer value "x" for connection option "keepalives"`; got != want {
		t.Errorf("got %s", got)
	}
	c, err := Connect(testContext(t), srv.kv("keepalives_idle=17", "keepalives_interval=3", "keepalives_count=4", "tcp_user_timeout=1234"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	checkKeepalive(t, c.raw.Conn, 17, 3, 4, 1234)
}

func TestCancelRequest(t *testing.T) {
	sent := make(chan []byte, 1)
	srv := serve(t, func(n int, s *fakeSession) {
		switch n {
		case 0:
			s.plainStartup()
			s.welcome()
			s.drain()
		case 1:
			code, body := s.startup()
			if code == 80877103 {
				s.raw("N")
				code, body = s.startup()
			}
			if code != 80877102 {
				t.Errorf("code %d instead of a cancel request", code)
			}
			sent <- body
		case 2:
			s.raw("Nx")
			s.drain()
		default:
			s.drain()
		}
	})
	c, err := Connect(testContext(t), srv.kv())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if got := <-sent; !bytes.Equal(got, []byte(be32(4711)+"\x01\x02\x03\x04")) {
		t.Errorf("cancel request %x", got)
	}
	wantError(t, c.Cancel(testContext(t)), srv.prefix()+"unexpected response from server")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	wantError(t, c.Cancel(ctx), "cancel request timed out")
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if err := c.Cancel(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: %v", err)
	}
	c.Close()
	wantError(t, c.Cancel(testContext(t)), "connection not open")
	if !c.PeerClosed() {
		t.Error("PeerClosed must be true for a closed connection")
	}
}

func TestCloseSendsTerminate(t *testing.T) {
	got := make(chan byte, 1)
	srv := serve(t, func(_ int, s *fakeSession) {
		s.plainStartup()
		s.welcome()
		typ, _ := s.recv()
		got <- typ
		if _, err := s.br.ReadByte(); err != io.EOF {
			t.Errorf("after Terminate: %v, want EOF", err)
		}
	})
	c, err := Connect(testContext(t), srv.kv())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	c.Close()
	if typ := <-got; typ != 'X' {
		t.Errorf("got message %q", typ)
	}
	if c.Status() != StatusBad || c.TransactionStatus() != TxUnknown || c.BackendPID() != 0 {
		t.Error("state after Close")
	}
}
