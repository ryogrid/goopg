package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func strs(vals ...string) []*string {
	out := make([]*string, len(vals))
	for i := range vals {
		out[i] = &vals[i]
	}
	return out
}

// fakeServer plays the server side of the protocol from a script.
type fakeServer struct {
	t    *testing.T
	ln   net.Listener
	Port int
}

// serve runs script for every connection; n counts them from 0.
func serve(t *testing.T, script func(n int, s *fakeSession)) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return serveOn(t, ln, script)
}

func serveOn(t *testing.T, ln net.Listener, script func(n int, s *fakeSession)) *fakeServer {
	srv := &fakeServer{t: t, ln: ln}
	if a, ok := ln.Addr().(*net.TCPAddr); ok {
		srv.Port = a.Port
	}
	done := make(chan struct{})
	go func() {
		var sessions sync.WaitGroup
		defer close(done)
		defer sessions.Wait()
		for n := 0; ; n++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
			s := &fakeSession{t: t, conn: conn, br: bufio.NewReader(conn)}
			sessions.Add(1)
			go func() {
				defer sessions.Done()
				script(n, s)
				s.conn.Close()
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("the scripted server is still running")
		}
	})
	return srv
}

// kv returns the parameters to connect, with extra "key=value" settings.
func (s *fakeServer) kv(extra ...string) []KV {
	return append([]KV{{"host", "127.0.0.1"}, {"port", strconv.Itoa(s.Port)}, {"user", "u"}}, kvs(extra...)...)
}

func (s *fakeServer) prefix() string {
	return fmt.Sprintf("connection to server at \"127.0.0.1\", port %d failed: ", s.Port)
}

type fakeSession struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
}

// startup reads a startup-phase packet: its code and the rest.
func (s *fakeSession) startup() (code uint32, body []byte) {
	var head [8]byte
	if _, err := io.ReadFull(s.br, head[:]); err != nil {
		return 0, nil
	}
	body = make([]byte, binary.BigEndian.Uint32(head[:])-8)
	_, _ = io.ReadFull(s.br, body)
	return binary.BigEndian.Uint32(head[4:]), body
}

// startupParams decodes the body of a startup packet.
func startupParams(body []byte) map[string]string {
	parts := strings.Split(strings.TrimRight(string(body), "\x00"), "\x00")
	out := map[string]string{}
	for i := 0; i+1 < len(parts); i += 2 {
		out[parts[i]] = parts[i+1]
	}
	return out
}

// plainStartup refuses encryption and reads the startup packet.
func (s *fakeSession) plainStartup() map[string]string {
	code, body := s.startup()
	if code == 80877103 {
		s.raw("N")
		_, body = s.startup()
	}
	return startupParams(body)
}

// tlsStartup accepts an SSLRequest.
func (s *fakeSession) tlsStartup(cfg *tls.Config) error {
	if code, _ := s.startup(); code != 80877103 {
		return errors.New("no SSLRequest")
	}
	s.raw("S")
	return s.startTLS(cfg)
}

func (s *fakeSession) startTLS(cfg *tls.Config) error {
	tc := tls.Server(bufferedConn{s.conn, s.br}, cfg)
	if err := tc.Handshake(); err != nil {
		return err
	}
	s.conn, s.br = tc, bufio.NewReader(tc)
	return nil
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (s *fakeSession) raw(data string) { _, _ = io.WriteString(s.conn, data) }

func msg(typ byte, body string) string {
	return string(typ) + string(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4))) + body
}

func (s *fakeSession) send(typ byte, body string) { s.raw(msg(typ, body)) }

// recv reads one message; typ is 0 once the client has gone.
func (s *fakeSession) recv() (typ byte, body string) {
	var head [5]byte
	if _, err := io.ReadFull(s.br, head[:]); err != nil {
		return 0, ""
	}
	b := make([]byte, binary.BigEndian.Uint32(head[1:])-4)
	_, _ = io.ReadFull(s.br, b)
	return head[0], string(b)
}

func be32(v uint32) string { return string(binary.BigEndian.AppendUint32(nil, v)) }
func be16(v uint16) string { return string(binary.BigEndian.AppendUint16(nil, v)) }

func (s *fakeSession) auth(code uint32, data string) { s.send('R', be32(code)+data) }

const readyIdle = "Z\x00\x00\x00\x05I"

func errorBody(severity, state, text string) string {
	return "S" + severity + "\x00V" + severity + "\x00C" + state + "\x00M" + text + "\x00\x00"
}

// welcome completes a login.
func (s *fakeSession) welcome(params ...string) {
	s.auth(0, "")
	s.param("server_version", "18.3")
	s.param("client_encoding", "UTF8")
	for _, p := range params {
		k, v, _ := strings.Cut(p, "=")
		s.param(k, v)
	}
	s.send('K', be32(4711)+"\x01\x02\x03\x04")
	s.raw(readyIdle)
}

func (s *fakeSession) param(k, v string) { s.send('S', k+"\x00"+v+"\x00") }

// drain reads until the client goes away.
func (s *fakeSession) drain() { _, _ = io.Copy(io.Discard, s.br) }

func rowDescription(names ...string) string {
	b := be16(uint16(len(names)))
	for _, n := range names {
		b += n + "\x00" + be32(0) + be16(0) + be32(25) + be16(0xffff) + be32(0xffffffff) + be16(0)
	}
	return msg('T', b)
}

func dataRow(cells ...string) string {
	b := be16(uint16(len(cells)))
	for _, c := range cells {
		b += be32(uint32(len(c))) + c
	}
	return msg('D', b)
}

func wantError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %q", want)
	}
	if err.Error() != want {
		t.Fatalf("error:\n%s\nwant:\n%s", err, want)
	}
}

// connectFails connects, which must fail, and returns the message.
func connectFails(t *testing.T, params []KV) string {
	t.Helper()
	c, err := Connect(testContext(t), params)
	if err == nil {
		c.Close()
		t.Fatal("connected, want an error")
	}
	return err.Error()
}
