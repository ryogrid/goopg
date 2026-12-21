package client

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq/auth"
)

// scramServer runs the server side of SCRAM on s and reports what the client
// did. The hooks change what is sent.
type scramServer struct {
	password    string
	mechanisms  string // default SCRAM-SHA-256
	serverFirst func(clientNonce string) string
	serverFinal func(right string) string
	binding     []byte // expected channel binding data

	// Results.
	mechanism string
	gs2       string
	proofOK   bool
}

const (
	testSalt  = "salt-salt-salt-1"
	testIters = 4096
)

func (v *scramServer) run(s *fakeSession) bool {
	mechs := v.mechanisms
	if mechs == "" {
		mechs = scramSHA256 + "\x00"
	}
	s.auth(10, mechs+"\x00")
	typ, body := s.recv()
	if typ != 'p' {
		return false
	}
	var first string
	v.mechanism, first, _ = strings.Cut(body, "\x00")
	first = first[4:]
	i := strings.Index(first, "n=,r=")
	v.gs2 = first[:i]
	bare := first[i:]
	nonce := bare[len("n=,r="):]

	serverFirst := "r=" + nonce + "server,s=" + base64.StdEncoding.EncodeToString([]byte(testSalt)) + ",i=4096"
	if v.serverFirst != nil {
		serverFirst = v.serverFirst(nonce)
	}
	s.auth(11, serverFirst)
	typ, final := s.recv()
	if typ != 'p' {
		return false
	}
	withoutProof, proof, _ := strings.Cut(final, ",p=")
	salted := auth.SCRAMSaltedPassword(auth.SASLPrepOrOriginal(v.password), []byte(testSalt), testIters)
	authMessage := []byte(bare + "," + serverFirst + "," + withoutProof)
	v.proofOK = proof == clientProof(salted, authMessage) &&
		withoutProof == "c="+base64.StdEncoding.EncodeToString(append([]byte(v.gs2), v.binding...))+",r="+nonce+"server"

	reply := "v=" + base64.StdEncoding.EncodeToString(auth.HMACSHA256(auth.SCRAMServerKey(salted), authMessage))
	if v.serverFinal != nil {
		reply = v.serverFinal(reply)
	}
	s.auth(12, reply)
	return true
}

func clientProof(salted, authMessage []byte) string {
	key := auth.SCRAMClientKey(salted)
	sig := auth.HMACSHA256(sha256Of(key), authMessage)
	for i := range sig {
		sig[i] ^= key[i]
	}
	return base64.StdEncoding.EncodeToString(sig)
}

func TestSCRAM(t *testing.T) {
	for _, password := range []string{"pencil", "pa\u00adss\u2168"} { // the second changes under SASLprep
		v := &scramServer{password: password}
		srv := serve(t, func(_ int, s *fakeSession) {
			s.plainStartup()
			if v.run(s) {
				s.welcome()
				s.drain()
			}
		})
		c, err := Connect(testContext(t), srv.kv("sslmode=disable", "password="+password))
		if err != nil {
			t.Fatal(err)
		}
		if !v.proofOK || v.gs2 != "n,," || !c.UsedPassword() {
			t.Errorf("proof %v, gs2 %q, used password %v", v.proofOK, v.gs2, c.UsedPassword())
		}
		if c.scram.password != "" || c.scram.salted != nil || c.cfg.opts["password"] != "" {
			t.Error("the password is kept after the login")
		}
		c.Close()
	}
}

// postgres_fdw passes the keys of the user's own login on.
func TestSCRAMKeyPassThrough(t *testing.T) {
	salted := auth.SCRAMSaltedPassword("pencil", []byte(testSalt), testIters)
	b64 := base64.StdEncoding.EncodeToString
	clientKey, serverKey := "scram_client_key="+b64(auth.SCRAMClientKey(salted)), "scram_server_key="+b64(auth.SCRAMServerKey(salted))
	v := &scramServer{password: "pencil"}
	srv := serve(t, func(_ int, s *fakeSession) {
		s.plainStartup()
		if v.run(s) {
			s.welcome()
			s.drain()
		}
	})
	c, err := Connect(testContext(t), srv.kv("sslmode=disable", clientKey, serverKey, "require_auth=scram-sha-256"))
	if err != nil {
		t.Fatal(err)
	}
	if !v.proofOK || !c.UsedPassword() {
		t.Error("wrong proof from the client key")
	}
	c.Close()

	wrong := "scram_server_key=" + b64(auth.SCRAMServerKey([]byte("other")))
	for _, extra := range [][]string{{clientKey, wrong}, {clientKey}} {
		if got := connectFails(t, srv.kv(append(extra, "sslmode=disable")...)); got != srv.prefix()+"incorrect server signature" {
			t.Errorf("%d keys: %s", len(extra), got)
		}
	}
}

// Everything the server can get wrong must end the login, above all a wrong
// signature: it shows that the server does not know the password.
func TestSCRAMRejectsServer(t *testing.T) {
	zero := base64.StdEncoding.EncodeToString(make([]byte, 32))
	first := func(s string) func(string) string {
		return func(n string) string { return strings.ReplaceAll(s, "NONCE", n) }
	}
	final := func(s string) func(string) string { return func(string) string { return s } }
	for _, c := range []struct {
		server scramServer
		want   string
	}{
		{scramServer{password: "other"}, "incorrect server signature"},
		{scramServer{serverFinal: final("v=" + zero)}, "incorrect server signature"},
		{scramServer{serverFinal: final("v=")}, "malformed SCRAM message (invalid server signature)"},
		{scramServer{serverFinal: final("v=###")}, "malformed SCRAM message (invalid server signature)"},
		{scramServer{serverFinal: final("e=other-error")}, "error received from server in SCRAM exchange: other-error"},
		{scramServer{serverFinal: final("x")}, `malformed SCRAM message (attribute "v" expected)`},
		{scramServer{serverFinal: final("vx")}, `malformed SCRAM message (expected character "=" for attribute "v")`},
		{scramServer{serverFinal: final("")}, "malformed SCRAM message (empty message)"},
		{scramServer{serverFinal: final("v=a\x00b")}, "malformed SCRAM message (length mismatch)"},
		{scramServer{serverFirst: first("r=abc,s=c2FsdA==,i=1")}, "invalid SCRAM response (nonce mismatch)"},
		{scramServer{serverFirst: first("r=NONCEx,s=#,i=1")}, "malformed SCRAM message (invalid salt)"},
		{scramServer{serverFirst: first("r=NONCEx,s=c2FsdA==,i=0")}, "malformed SCRAM message (invalid iteration count)"},
		{scramServer{serverFirst: first("r=NONCEx,s=c2FsdA==,i=1x")}, "malformed SCRAM message (invalid iteration count)"},
		{scramServer{serverFirst: first("r=NONCEx,i=1")}, `malformed SCRAM message (attribute "s" expected)`},
	} {
		srv := serve(t, func(_ int, s *fakeSession) {
			v := c.server
			if v.password == "" {
				v.password = "pencil"
			}
			s.plainStartup()
			if v.run(s) {
				s.welcome()
			}
		})
		got := connectFails(t, srv.kv("sslmode=disable", "password=pencil"))
		if got != srv.prefix()+c.want {
			t.Errorf("got %s\nwant %s", got, c.want)
		}
		if strings.Contains(got, "pencil") {
			t.Error("the message contains the password")
		}
	}
}

func TestAuthRequests(t *testing.T) {
	sasl := func(m string) string { return be32(10) + m + "\x00\x00" }
	for _, c := range []struct {
		request, options, want string
	}{
		{be32(3), "", "fe_sendauth: no password supplied"},
		{be32(5) + "salt", "", "fe_sendauth: no password supplied"},
		{sasl(scramSHA256), "", "fe_sendauth: no password supplied"},
		{sasl(scramSHA256Plus), "password=x", "server offered SCRAM-SHA-256-PLUS authentication over a non-SSL connection"},
		{sasl("SCRAM-SHA-1"), "password=x", "none of the server's SASL authentication mechanisms are supported"},
		{sasl(oauthBearer), "password=x", "server requires OAuth authentication, but oauth_issuer and oauth_client_id are not both set"},
		{be32(10) + "x", "password=x", "fe_sendauth: invalid authentication request from server: invalid list of authentication mechanisms"},
		{be32(11) + "x", "password=x", "fe_sendauth: invalid authentication request from server: AUTH_REQ_SASL_CONT without AUTH_REQ_SASL"},
		{be32(2), "", "Kerberos 5 authentication not supported"},
		{be32(7), "", "GSSAPI authentication not supported"},
		{be32(9), "", "SSPI authentication not supported"},
		{be32(99), "", "authentication method 99 not supported"},
		{sasl(scramSHA256), "password=x channel_binding=require", "channel binding required, but SSL not in use"},
		{be32(0), "channel_binding=require", "channel binding required, but server authenticated client without channel binding"},
		{be32(3), "password=x channel_binding=require", "channel binding required but not supported by server's authentication request"},

		{be32(0), "require_auth=md5", `authentication method requirement "md5" failed: server did not complete authentication`},
		{be32(0), "require_auth=!none", `authentication method requirement "!none" failed: server did not complete authentication`},
		{be32(3), "password=x require_auth=md5", `authentication method requirement "md5" failed: server requested a cleartext password`},
		{be32(3), "password=x require_auth=!password", `authentication method requirement "!password" failed: server requested a cleartext password`},
		{be32(5) + "salt", "password=x require_auth=scram-sha-256", `authentication method requirement "scram-sha-256" failed: server requested a hashed password`},
		{sasl(scramSHA256), "password=x require_auth=md5,gss", `authentication method requirement "md5,gss" failed: server requested SASL authentication`},
		{sasl(scramSHA256), "password=x require_auth=oauth", `authentication method requirement "oauth" failed: server requested SCRAM-SHA-256 authentication`},
		{be32(7), "require_auth=none", `authentication method requirement "none" failed: server requested GSSAPI authentication`},
	} {
		srv := serve(t, func(_ int, s *fakeSession) {
			s.plainStartup()
			s.send('R', c.request)
			s.drain()
		})
		opts := append(srv.kv("sslmode=disable"), kvs(strings.Fields(c.options)...)...)
		if got := connectFails(t, opts); got != srv.prefix()+c.want {
			t.Errorf("%q with %q:\ngot  %s\nwant %s", c.request, c.options, got, c.want)
		}
	}
}

func TestPasswordAuth(t *testing.T) {
	for _, c := range []struct{ name, request, want string }{
		{"cleartext", be32(3), "pw"},
		{"md5", be32(5) + "\x01\x02\x03\x04", auth.MD5ChallengeResponse("pw", "u", [4]byte{1, 2, 3, 4})},
	} {
		got := make(chan string, 1)
		srv := serve(t, func(_ int, s *fakeSession) {
			s.plainStartup()
			s.send('R', c.request)
			_, body := s.recv()
			got <- body
			s.welcome()
			s.drain()
		})
		conn, err := Connect(testContext(t), srv.kv("sslmode=disable", "password=pw", "require_auth=password,md5"))
		if err != nil {
			t.Fatal(err)
		}
		if g := <-got; g != c.want+"\x00" || !conn.UsedPassword() {
			t.Errorf("%s: sent %q", c.name, g)
		}
		conn.Close()
	}
}

func TestWrongPasswordFromFile(t *testing.T) {
	file := writeFile(t, t.TempDir()+"/pgpass", "*:*:*:u:pw\n", 0o600)
	srv := serve(t, func(_ int, s *fakeSession) {
		s.plainStartup()
		s.auth(3, "")
		s.recv()
		s.send('E', errorBody("FATAL", "28P01", "password authentication failed"))
	})
	got := connectFails(t, srv.kv("sslmode=disable", "passfile="+file))
	if want := srv.prefix() + "FATAL:  password authentication failed\npassword retrieved from file \"" + file + "\""; got != want {
		t.Errorf("got %s", got)
	}
}
