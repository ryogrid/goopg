package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The PostgreSQL build that the tests use may lack OpenSSL, so TLS is tested
// against a scripted server on crypto/tls.

func sha256Of(b []byte) []byte { s := sha256.Sum256(b); return s[:] }

type testCert struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	chn  [][]byte
}

var testSerial int64 = 100

// issue makes a certificate signed by issuer, or a self-signed CA for nil.
func issue(t *testing.T, issuer *testCert, cn string, edit func(*x509.Certificate)) *testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	testSerial++
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(testSerial),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
	}
	parent, signer := tmpl, key
	if issuer == nil {
		tmpl.IsCA = true
		tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	} else {
		parent, signer = issuer.cert, issuer.key
	}
	if edit != nil {
		edit(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, key.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCert{cert: cert, key: key, chn: [][]byte{der}}
}

func isCA(c *x509.Certificate) {
	c.IsCA = true
	c.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
}

func dnsNames(names ...string) func(*x509.Certificate) {
	return func(c *x509.Certificate) { c.DNSNames = names }
}

func (c *testCert) tls() tls.Certificate {
	return tls.Certificate{Certificate: c.chn, PrivateKey: c.key}
}

func pemOf(typ string, ders ...[]byte) string {
	var b strings.Builder
	for _, der := range ders {
		b.Write(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}))
	}
	return b.String()
}

func (c *testCert) certFile(t *testing.T) string {
	return writeFile(t, filepath.Join(t.TempDir(), "cert.pem"), pemOf("CERTIFICATE", c.chn...), 0o644)
}

func (c *testCert) keyFile(t *testing.T) string {
	der, err := x509.MarshalPKCS8PrivateKey(c.key)
	if err != nil {
		t.Fatal(err)
	}
	return writeFile(t, filepath.Join(t.TempDir(), "key.pem"), pemOf("PRIVATE KEY", der), 0o600)
}

func (c *testCert) crl(t *testing.T, next time.Duration, revoked ...*testCert) string {
	t.Helper()
	testSerial++
	list := &x509.RevocationList{Number: big.NewInt(testSerial), ThisUpdate: time.Now().Add(-2 * time.Hour), NextUpdate: time.Now().Add(next)}
	for _, r := range revoked {
		list.RevokedCertificateEntries = append(list.RevokedCertificateEntries,
			x509.RevocationListEntry{SerialNumber: r.cert.SerialNumber, RevocationTime: time.Now().Add(-time.Hour)})
	}
	der, err := x509.CreateRevocationList(rand.Reader, list, c.cert, c.key)
	if err != nil {
		t.Fatal(err)
	}
	return pemOf("X509 CRL", der)
}

// serveTLS answers logins over TLS; a client that insists on plaintext gets it.
func serveTLS(t *testing.T, cfg *tls.Config, session func(s *fakeSession)) *fakeServer {
	if session == nil {
		session = func(s *fakeSession) { s.welcome(); s.drain() }
	}
	return serve(t, func(_ int, s *fakeSession) {
		code, _ := s.startup()
		if code == 80877103 {
			s.raw("S")
			if s.startTLS(cfg) != nil {
				return
			}
			if code, _ = s.startup(); code != protocol30 {
				return
			}
		}
		session(s)
	})
}

func TestTLSVerifyModes(t *testing.T) {
	root := issue(t, nil, "root", nil)
	other := issue(t, nil, "other", nil)
	inter := issue(t, root, "inter", isCA)
	leaf := issue(t, root, "ignored", dnsNames("good.test", "*.wild.test"))
	chained := issue(t, inter, "x", dnsNames("good.test"))
	chained.chn = append(chained.chn, inter.chn...)
	bare := issue(t, inter, "x", dnsNames("good.test"))
	expired := issue(t, root, "x", func(c *x509.Certificate) {
		c.DNSNames, c.NotAfter = []string{"good.test"}, time.Now().Add(-time.Minute)
	})
	clientOnly := issue(t, root, "x", func(c *x509.Certificate) {
		c.DNSNames, c.ExtKeyUsage = []string{"good.test"}, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	})
	selfSigned := issue(t, nil, "good.test", dnsNames("good.test"))

	const verifyFailed = "SSL error: certificate verify failed"
	rootFile, otherFile := root.certFile(t), other.certFile(t)
	both := writeFile(t, t.TempDir()+"/both", pemOf("CERTIFICATE", other.chn[0], root.chn[0]), 0o644)
	withInter := writeFile(t, t.TempDir()+"/ri", pemOf("CERTIFICATE", root.chn[0], inter.chn[0]), 0o644)
	onlyInter := inter.certFile(t)

	for _, c := range []struct {
		name            string
		cert            *testCert
		mode, root, hst string
		want            string
	}{
		{"full", leaf, "verify-full", rootFile, "good.test", ""},
		{"wildcard", leaf, "verify-full", rootFile, "a.WILD.test", ""},
		{"wildcard two labels", leaf, "verify-full", rootFile, "a.b.wild.test", `server certificate for "good.test" (and 1 other name) does not match host name "a.b.wild.test"`},
		{"wrong name", leaf, "verify-full", rootFile, "bad.test", `server certificate for "good.test" (and 1 other name) does not match host name "bad.test"`},
		{"wrong name, verify-ca", leaf, "verify-ca", rootFile, "bad.test", ""},
		{"no host name", leaf, "verify-full", rootFile, "", "host name must be specified for a verified SSL connection"},
		{"wrong root", leaf, "verify-full", otherFile, "good.test", verifyFailed},
		{"wrong root, verify-ca", leaf, "verify-ca", otherFile, "good.test", verifyFailed},
		{"wrong root, require", leaf, "require", otherFile, "good.test", verifyFailed},
		{"no root, require", leaf, "require", "", "good.test", ""},
		{"several roots", leaf, "verify-full", both, "good.test", ""},
		{"chain", chained, "verify-full", rootFile, "good.test", ""},
		{"chain incomplete", bare, "verify-full", rootFile, "good.test", verifyFailed},
		{"intermediate in root file", bare, "verify-full", withInter, "good.test", ""},
		{"intermediate is no anchor", chained, "verify-full", onlyInter, "good.test", verifyFailed},
		{"expired", expired, "verify-ca", rootFile, "good.test", verifyFailed},
		{"not a server certificate", clientOnly, "verify-ca", rootFile, "good.test", verifyFailed},
		{"self-signed", selfSigned, "verify-ca", rootFile, "good.test", verifyFailed},
		{"self-signed, trusted", selfSigned, "verify-full", selfSigned.certFile(t), "good.test", ""},
		{"system roots", leaf, "verify-full", "system", "good.test", verifyFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{c.cert.tls()}}, nil)
			params := kvs("user=u", "hostaddr=127.0.0.1", "sslmode="+c.mode, "sslrootcert="+c.root, "host="+c.hst)
			params = append(params, srv.kv()[1])
			conn, err := Connect(testContext(t), params)
			if c.want != "" {
				wantError(t, err, srv.prefix()+c.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !conn.SSLInUse() {
				t.Error("not encrypted")
			}
			conn.Close()
		})
	}

	home := os.Getenv("HOME")
	got := connectFails(t, serveTLS(t, &tls.Config{Certificates: []tls.Certificate{leaf.tls()}}, nil).kv("sslmode=verify-ca"))
	if want := `root certificate file "` + home + `/.postgresql/root.crt" does not exist` + "\nEither provide the file,"; !strings.Contains(got, want) {
		t.Errorf("missing root file: %s", got)
	}
}

func TestVerifyHostName(t *testing.T) {
	root := issue(t, nil, "root", nil)
	withIP := func(ips ...string) func(*x509.Certificate) {
		return func(c *x509.Certificate) {
			for _, ip := range ips {
				c.IPAddresses = append(c.IPAddresses, net.ParseIP(ip))
			}
		}
	}
	cn := issue(t, root, "cn.test", nil)
	cnIP := issue(t, root, "10.0.0.1", nil)
	dns := issue(t, root, "cn.test", dnsNames("san.test"))
	ip := issue(t, root, "cn.test", withIP("10.0.0.1", "::1"))
	nul := issue(t, root, "good.test\x00.evil.test", nil)
	three := issue(t, root, "", dnsNames("a.test", "b.test", "c.test"))
	none := issue(t, root, "", nil)
	star := issue(t, root, "*", nil)
	for _, c := range []struct {
		cert *testCert
		host string
		want string
	}{
		{cn, "CN.test", ""},
		{cn, "x.test", `server certificate for "cn.test" does not match host name "x.test"`},
		{cnIP, "10.0.0.1", ""},
		{dns, "san.test", ""},
		{dns, "cn.test", `server certificate for "san.test" does not match host name "cn.test"`},
		{ip, "10.0.0.1", ""},
		{ip, "::1", ""},
		{ip, "10.0.0.2", `server certificate for "10.0.0.1" (and 1 other name) does not match host name "10.0.0.2"`},
		{ip, "cn.test", ""}, // no DNS name, so the common name counts
		{nul, "good.test", "SSL certificate's name contains embedded null"},
		{three, "d.test", `server certificate for "a.test" (and 2 other names) does not match host name "d.test"`},
		{none, "x", "could not get server's host name from server certificate"},
		{star, "x", `server certificate for "*" does not match host name "x"`},
	} {
		if got := verifyHostName(c.cert.cert, c.host); got != c.want {
			t.Errorf("%s: got %q, want %q", c.host, got, c.want)
		}
	}
	for _, c := range []struct {
		pattern, host string
		want          bool
	}{
		{"*.a.b", "x.a.b", true}, {"*.a.b", ".a.b", false}, {"*.a.b", "x.y.a.b", false}, {"*.a.b", "a.b", false},
		{"*.b", "x.b", true}, {"x*.b", "xy.b", false}, {"\u212a.b", "k.b", false},
	} {
		if got, _ := matchHostName(c.pattern, c.host); got != c.want {
			t.Errorf("%s matches %s: %v", c.pattern, c.host, got)
		}
	}
}

func TestTLSRevocation(t *testing.T) {
	root := issue(t, nil, "root", nil)
	inter := issue(t, root, "inter", isCA)
	good := issue(t, inter, "good.test", nil)
	bad := issue(t, inter, "bad.test", nil)
	good.chn, bad.chn = append(good.chn, inter.chn...), append(bad.chn, inter.chn...)
	rootFile := root.certFile(t)
	fake := issue(t, nil, "inter", nil) // same name, another key

	rootCRL, interCRL := root.crl(t, time.Hour), inter.crl(t, time.Hour, bad)
	for _, c := range []struct {
		name string
		cert *testCert
		crl  string
		ok   bool
	}{
		{"not revoked", good, rootCRL + interCRL, true},
		{"revoked", bad, rootCRL + interCRL, false},
		{"intermediate revoked", good, root.crl(t, time.Hour, inter) + interCRL, false},
		{"list missing for one issuer", good, interCRL, false},
		{"list outdated", good, rootCRL + inter.crl(t, -time.Hour), false},
		{"list forged", good, rootCRL + fake.crl(t, time.Hour), false},
	} {
		srv := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{c.cert.tls()}}, nil)
		dir := t.TempDir()
		file := writeFile(t, dir+"/crl", c.crl, 0o644)
		writeFile(t, dir+"/0a1b2c3d.r0", c.crl, 0o644)
		for _, opt := range []string{"sslcrl=" + file, "sslcrldir=" + dir} {
			conn, err := Connect(testContext(t), srv.kv("sslmode=verify-ca", "sslrootcert="+rootFile, opt))
			switch {
			case !c.ok:
				if err == nil || err.Error() != srv.prefix()+"SSL error: certificate verify failed" {
					t.Errorf("%s with %s: %v", c.name, opt[:9], err)
				}
			case err != nil:
				t.Errorf("%s with %s: %v", c.name, opt[:9], err)
			default:
				conn.Close()
			}
		}
	}
}

func TestTLSNegotiationReplies(t *testing.T) {
	for _, c := range []struct{ reply, want string }{
		// Bytes after the answer were not protected (CVE-2021-23222).
		{"S" + msg('R', be32(0)), "received unencrypted data after SSL response"},
		{"E", "server sent an error response during SSL exchange"},
		{"X", "received invalid response to SSL negotiation: X"},
		{"", serverClosedMsg},
	} {
		srv := serve(t, func(_ int, s *fakeSession) {
			s.startup()
			s.raw(c.reply)
		})
		if got := connectFails(t, srv.kv("sslmode=require")); got != srv.prefix()+c.want {
			t.Errorf("%q: %s", c.reply, got)
		}
	}

	// The texts are what libpq prints with OpenSSL 3.0.
	for _, c := range []struct{ reply, want string }{
		{"", "SSL error: unexpected eof while reading"},
		{"\x15\x03\x03\x00\x02\x02\x28", "SSL error: sslv3 alert handshake failure"},
		{"\x15\x03\x03\x00\x02\x02\x46", "SSL error: tlsv1 alert protocol version\nThis may indicate that the server does not support any SSL protocol version between TLSv1.2 and TLSv1.3."},
		{"HTTP/1.1 400 Bad Request", "SSL error: wrong version number\nThis may indicate that the server does not support any SSL protocol version between TLSv1.2 and TLSv1.3."},
	} {
		srv := serve(t, func(_ int, s *fakeSession) {
			s.startup()
			s.raw("S")
			if _, err := s.br.Peek(1); err != nil {
				return
			}
			_, _ = s.br.Discard(s.br.Buffered())
			s.raw(c.reply)
			_ = s.conn.(*net.TCPConn).CloseWrite()
			s.drain()
		})
		if got := connectFails(t, srv.kv("sslmode=require")); got != srv.prefix()+c.want {
			t.Errorf("%q: %s", c.reply, got)
		}
	}
}

func TestTLSVersionRange(t *testing.T) {
	leaf := issue(t, nil, "x", nil)
	srv := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{leaf.tls()}, MinVersion: tls.VersionTLS13}, nil)
	got := connectFails(t, srv.kv("sslmode=require", "ssl_max_protocol_version=TLSv1.2"))
	if want := srv.prefix() + "SSL error: tlsv1 alert protocol version\nThis may indicate that the server does not support any SSL protocol version between TLSv1.2 and TLSv1.2."; got != want {
		t.Errorf("got %s", got)
	}
	c, err := Connect(testContext(t), srv.kv("sslmode=require", "ssl_min_protocol_version=tlsv1.3"))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestSNIAndALPN(t *testing.T) {
	leaf := issue(t, nil, "x", nil)
	hello := make(chan *tls.ClientHelloInfo, 1)
	cfg := &tls.Config{NextProtos: []string{alpnProtocol}, GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		hello <- h
		cert := leaf.tls()
		return &cert, nil
	}}
	srv := serveTLS(t, cfg, nil)
	for _, c := range []struct{ host, sni, want string }{
		{"db.test", "1", "db.test"}, {"db.test", "0", ""}, {"10.1.1.1", "1", ""}, {"::1", "1", ""},
	} {
		conn, err := Connect(testContext(t), append(srv.kv(), kvs("host="+c.host, "hostaddr=127.0.0.1", "sslmode=require", "sslsni="+c.sni)...))
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if h := <-hello; h.ServerName != c.want || len(h.SupportedProtos) != 1 || h.SupportedProtos[0] != "postgresql" {
			t.Errorf("%s: SNI %q, ALPN %v", c.host, h.ServerName, h.SupportedProtos)
		}
	}
}

func TestDirectTLS(t *testing.T) {
	leaf := issue(t, nil, "x", nil)
	for _, alpn := range []bool{true, false} {
		cfg := &tls.Config{Certificates: []tls.Certificate{leaf.tls()}}
		if alpn {
			cfg.NextProtos = []string{alpnProtocol}
		}
		srv := serve(t, func(_ int, s *fakeSession) {
			if s.startTLS(cfg) != nil {
				return
			}
			if code, _ := s.startup(); code == protocol30 {
				s.welcome()
				s.drain()
			}
		})
		c, err := Connect(testContext(t), srv.kv("sslmode=require", "sslnegotiation=direct"))
		if !alpn {
			wantError(t, err, srv.prefix()+"direct SSL connection was established without ALPN protocol negotiation extension")
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
}

func TestSCRAMChannelBinding(t *testing.T) {
	leaf := issue(t, nil, "x", nil)
	cfg := &tls.Config{Certificates: []tls.Certificate{leaf.tls()}}
	plus := scramSHA256Plus + "\x00" + scramSHA256 + "\x00"
	hash := sha256Of(leaf.cert.Raw) // ECDSA with SHA-256
	run := func(v *scramServer, options ...string) (*fakeServer, error) {
		srv := serveTLS(t, cfg, func(s *fakeSession) {
			if v.run(s) {
				s.welcome()
				s.drain()
			}
		})
		c, err := Connect(testContext(t), srv.kv(append(options, "sslmode=require", "password=pw")...))
		if err == nil {
			c.Close()
			if !v.proofOK {
				t.Errorf("%v: wrong proof or channel binding", options)
			}
		}
		return srv, err
	}

	v := &scramServer{password: "pw", mechanisms: plus, binding: hash}
	if _, err := run(v, "channel_binding=require"); err != nil || v.mechanism != scramSHA256Plus || v.gs2 != "p=tls-server-end-point,," {
		t.Errorf("require: %v, %s %s", err, v.mechanism, v.gs2)
	}
	v = &scramServer{password: "pw", mechanisms: plus}
	if _, err := run(v, "channel_binding=disable"); err != nil || v.mechanism != scramSHA256 || v.gs2 != "n,," {
		t.Errorf("disable: %v, %s %s", err, v.mechanism, v.gs2)
	}
	// "y" tells a server that did offer PLUS that somebody removed it.
	v = &scramServer{password: "pw"}
	if _, err := run(v, "channel_binding=prefer"); err != nil || v.gs2 != "y,," {
		t.Errorf("prefer without offer: %v, %s", err, v.gs2)
	}
	srv, err := run(&scramServer{password: "pw"}, "channel_binding=require")
	wantError(t, err, srv.prefix()+"channel binding is required, but server did not offer an authentication method that supports channel binding")
}

// Two PEM forms written by OpenSSL 3.0.13 for the same key, password "secret".
const (
	opensslPKCS8Key = `-----BEGIN ENCRYPTED PRIVATE KEY-----
MIHsMFcGCSqGSIb3DQEFDTBKMCkGCSqGSIb3DQEFDDAcBAja1VV5U+QuLwICCAAw
DAYIKoZIhvcNAgkFADAdBglghkgBZQMEASoEEPLwzrF6AuMDxTir9LuVCi4EgZB1
DelOou7m3+eDy5xKwvbPORW4l5Cn23i4rQdhcyIqFwo7JmTjnUy9z1nd5xOK0ipZ
CERFMUj9VbKdt6CE3jBRIDLoyyamp7CQDshrF1waqYqZ5P7BWMxSEpG39MwS6/rB
WoLXMoO/0SdP4sV1iGM3NGhPVkc1Slq17GSnVO5gtMlEzKvwYLQ+XYuZ6ndogvg=
-----END ENCRYPTED PRIVATE KEY-----
`
	opensslLegacyKey = `-----BEGIN EC PRIVATE KEY-----
Proc-Type: 4,ENCRYPTED
DEK-Info: AES-256-CBC,08C7222FC86718100329D07E68F50663

NnnHNLXzR5c5yVoHHdHA4X2mmnifSsbsB+io7p9OhHnSwSZ6Gd8jgsUavqD/FuPW
SsGLaSPlro7llrsJFk6U8XcBzzX0OgzYPiohWht63NzyU1t+3xeSVbAxEt/fAkJM
vE6EXA7CfRE23cmaKuBbI5Uh1A9vUCmWb1hJZSFrYCI=
-----END EC PRIVATE KEY-----
`
	opensslPlainHash = "4d6267adfc946d8a073d05a3fb860e82f1e2c957cd27d0e2efc6c00f60249b12"
)

func TestEncryptedPrivateKeys(t *testing.T) {
	for name, text := range map[string]string{"PKCS#8": opensslPKCS8Key, "legacy": opensslLegacyKey} {
		key, reason := parsePrivateKey([]byte(text), "secret")
		if reason != "" {
			t.Errorf("%s: %s", name, reason)
			continue
		}
		der, err := x509.MarshalPKIXPublicKey(key.Public())
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(sha256Of(der)); got != opensslPlainHash {
			t.Errorf("%s: another key: %s", name, got)
		}
		if _, reason := parsePrivateKey([]byte(text), "wrong"); reason != badDecrypt {
			t.Errorf("%s, wrong password: %q", name, reason)
		}
		if _, reason := parsePrivateKey([]byte(text), ""); reason != noPassphrase {
			t.Errorf("%s, no password: %q", name, reason)
		}
	}
	if _, reason := parsePrivateKey([]byte("garbage"), ""); reason != unsupportedKey {
		t.Errorf("garbage: %q", reason)
	}
}

func TestClientCertificate(t *testing.T) {
	root := issue(t, nil, "root", nil)
	server := issue(t, root, "server", nil)
	client := issue(t, root, "bob", nil)
	other := issue(t, root, "eve", nil)
	seen := make(chan string, 1)
	cfg := &tls.Config{Certificates: []tls.Certificate{server.tls()}, ClientAuth: tls.RequestClientCert}
	srv := serveTLS(t, cfg, func(s *fakeSession) {
		name := ""
		if peers := s.conn.(*tls.Conn).ConnectionState().PeerCertificates; len(peers) > 0 {
			name = peers[0].Subject.CommonName
		}
		select {
		case seen <- name:
		default:
		}
		s.welcome()
		s.drain()
	})
	cert, key, otherKey := client.certFile(t), client.keyFile(t), other.keyFile(t)
	open := writeFile(t, t.TempDir()+"/open", "x", 0o644)
	bad := writeFile(t, t.TempDir()+"/bad", "x", 0o600)
	der, err := x509.MarshalECPrivateKey(client.key)
	if err != nil {
		t.Fatal(err)
	}
	derKey := writeFile(t, t.TempDir()+"/der", string(der), 0o600)

	for _, c := range []struct{ options, cn, want string }{
		{"", "", ""},
		{"sslcert=" + cert + " sslkey=" + key, "bob", ""},
		{"sslcert=" + cert + " sslkey=" + derKey, "bob", ""},
		{"sslcertmode=require sslcert=" + cert + " sslkey=" + key, "bob", ""},
		{"sslcertmode=disable sslcert=" + cert + " sslkey=" + key, "", ""},
		{"sslcertmode=require", "", "server accepted connection without a valid SSL certificate"},
		{"sslcert=/nonexistent sslkey=" + key, "", ""},
		{"sslcert=" + cert + " sslkey=" + otherKey, "", `could not load private key file "` + otherKey + `": key values mismatch`},
		{"sslcert=" + cert + " sslkey=/nonexistent", "", `certificate present, but not private key file "/nonexistent"`},
		{"sslcert=" + cert + " sslkey=/tmp", "", `private key file "/tmp" is not a regular file`},
		{"sslcert=" + cert + " sslkey=" + open, "", `private key file "` + open + `" has group or world access; file must have permissions u=rw (0600) or less if owned by the current user, or permissions u=rw,g=r (0640) or less if owned by root`},
		{"sslcert=" + cert + " sslkey=" + bad, "", `could not load private key file "` + bad + `": unsupported`},
		{"sslcert=" + bad + " sslkey=" + key, "", `could not read certificate file "` + bad + `": no start line`},
	} {
		conn, err := Connect(testContext(t), srv.kv(append(strings.Fields(c.options), "sslmode=require")...))
		var got string
		select {
		case got = <-seen:
		default:
		}
		if c.want != "" {
			if err == nil || err.Error() != srv.prefix()+c.want {
				t.Errorf("%s:\ngot  %v\nwant %s", c.options, err, c.want)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.options, err)
			continue
		}
		conn.Close()
		if got != c.cn {
			t.Errorf("%s: server saw %q, want %q", c.options, got, c.cn)
		}
	}

	noRequest := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{server.tls()}}, nil)
	if got := connectFails(t, noRequest.kv("sslmode=require", "sslcertmode=require", "sslcert="+cert, "sslkey="+key)); got != noRequest.prefix()+"server did not request an SSL certificate" {
		t.Errorf("no request: %s", got)
	}

	// With TLS 1.3 the rejection arrives after the client's handshake.
	strict := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{server.tls()}, ClientAuth: tls.RequireAnyClientCert}, nil)
	if got := connectFails(t, strict.kv("sslmode=require")); got != strict.prefix()+"SSL error: tlsv13 alert certificate required" {
		t.Errorf("certificate required: %s", got)
	}
}

func TestTLSConnectionLost(t *testing.T) {
	leaf := issue(t, nil, "x", nil)
	for _, polite := range []bool{true, false} {
		srv := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{leaf.tls()}}, func(s *fakeSession) {
			s.welcome()
			s.recv()
			if !polite {
				_ = s.conn.(*tls.Conn).NetConn().Close()
			}
		})
		c, err := Connect(testContext(t), srv.kv("sslmode=require"))
		if err != nil {
			t.Fatal(err)
		}
		r, err := c.Exec(testContext(t), "SELECT 1")
		if err != nil {
			t.Fatal(err)
		}
		want := "SSL error: unexpected eof while reading\n"
		if polite {
			want = "SSL connection has been closed unexpectedly\n"
		}
		if r.Status != FatalError || r.Err != nil || r.ErrMsg != want || c.Status() != StatusBad {
			t.Errorf("polite=%v: %q", polite, r.ErrMsg)
		}
		c.Close()
	}
}

func TestCancelOverTLS(t *testing.T) {
	root := issue(t, nil, "root", nil)
	leaf := issue(t, root, "localhost", nil)
	codes := make(chan uint32, 1)
	srv := serve(t, func(n int, s *fakeSession) {
		if s.tlsStartup(&tls.Config{Certificates: []tls.Certificate{leaf.tls()}}) != nil {
			return
		}
		code, _ := s.startup()
		if n == 0 {
			s.welcome()
			s.drain()
			return
		}
		codes <- code
	})
	c, err := Connect(testContext(t), append(srv.kv("sslmode=verify-full", "sslrootcert="+root.certFile(t)), KV{"host", "localhost"}, KV{"hostaddr", "127.0.0.1"}))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Cancel(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if code := <-codes; code != 80877102 {
		t.Errorf("code %d", code)
	}
}

func TestKeyLogFile(t *testing.T) {
	leaf := issue(t, nil, "x", nil)
	srv := serveTLS(t, &tls.Config{Certificates: []tls.Certificate{leaf.tls()}}, nil)
	file := t.TempDir() + "/keys"
	c, err := Connect(testContext(t), srv.kv("sslmode=require", "sslkeylogfile="+file))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	data, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(data), "CLIENT_TRAFFIC_SECRET_0 ") {
		t.Errorf("key log: %v %.60s", err, data)
	}
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode of the key log: %v", st.Mode())
	}
}
