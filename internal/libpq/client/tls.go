package client

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"

	// Digests for tls-server-end-point.
	_ "crypto/sha256"
	_ "crypto/sha512"
)

const alpnProtocol = "postgresql" // PG_ALPN_PROTOCOL

// tlsVersion is ssl_protocol_version_to_openssl; 0 means unknown.
func tlsVersion(name string) uint16 {
	switch strings.ToLower(name) {
	case "tlsv1":
		return tls.VersionTLS10
	case "tlsv1.1":
		return tls.VersionTLS11
	case "tlsv1.2":
		return tls.VersionTLS12
	case "tlsv1.3":
		return tls.VersionTLS13
	}
	return 0
}

// tlsError is a failure whose text is that of OpenSSL's reason string.
type tlsError struct{ reason string }

func (e *tlsError) Error() string { return e.reason }

var errVerify = &tlsError{"certificate verify failed"}

// startTLS is pgtls_open_client: it does the handshake on c.raw and verifies
// the server as sslmode demands. On failure the reason is in c.msg.
func (c *Conn) startTLS(direct bool) bool {
	cfg, errText := c.tlsConfig()
	if errText != "" {
		c.msg.appendf("%s", errText)
		return false
	}
	tc := tls.Client(c.raw, cfg)
	// The caller interrupts the handshake through the socket's deadline.
	if err := tc.HandshakeContext(context.Background()); err != nil {
		c.handshakeFailure(err)
		return false
	}
	state := tc.ConnectionState()
	if direct && state.NegotiatedProtocol == "" {
		c.msg.appendf("direct SSL connection was established without ALPN protocol negotiation extension")
		return false
	}
	if c.cfg.opts["sslmode"] == "verify-full" {
		if errText := verifyHostName(state.PeerCertificates[0], c.host.host); errText != "" {
			c.msg.appendf("%s", errText)
			return false
		}
	}
	c.tls = tc
	c.stream = tc
	c.br.Reset(tc)
	return true
}

func (c *Conn) handshakeFailure(err error) {
	if connectionReset(err) {
		c.msg.appendf("%s", serverClosedMsg)
		c.msg.appendf("SSL SYSCALL error: %s", strerror(err))
		return
	}
	reason, version := opensslReason(err)
	if reason == "" {
		c.msg.appendf("SSL SYSCALL error: %s", strerror(err))
		return
	}
	c.msg.appendf("SSL error: %s", reason)
	if version {
		lo, hi := c.cfg.opts["ssl_min_protocol_version"], c.cfg.opts["ssl_max_protocol_version"]
		if lo == "" {
			lo = "TLSv1"
		}
		if hi == "" {
			hi = "TLSv1.3"
		}
		c.msg.appendf("This may indicate that the server does not support any SSL protocol version between %s and %s.", lo, hi)
	}
}

// tlsFailure is the text for a failed read or write on an established TLS
// connection (pgtls_read, pgtls_write).
func (c *Conn) tlsFailure(err error) string {
	switch {
	case connectionReset(err):
		return serverClosedMsg + "\n"
	case errors.Is(err, io.EOF) && !c.raw.sawEOF:
		return "SSL connection has been closed unexpectedly\n"
	}
	if reason, _ := opensslReason(err); reason != "" {
		return "SSL error: " + reason + "\n"
	}
	return "SSL SYSCALL error: " + strerror(err) + "\n"
}

// alertReasons are OpenSSL 3.0's texts for alerts received from the peer.
var alertReasons = map[uint64]string{
	10:  "sslv3 alert unexpected message",
	20:  "sslv3 alert bad record mac",
	21:  "tlsv1 alert decryption failed",
	22:  "tlsv1 alert record overflow",
	30:  "sslv3 alert decompression failure",
	40:  "sslv3 alert handshake failure",
	41:  "sslv3 alert no certificate",
	42:  "sslv3 alert bad certificate",
	43:  "sslv3 alert unsupported certificate",
	44:  "sslv3 alert certificate revoked",
	45:  "sslv3 alert certificate expired",
	46:  "sslv3 alert certificate unknown",
	47:  "sslv3 alert illegal parameter",
	48:  "tlsv1 alert unknown ca",
	49:  "tlsv1 alert access denied",
	50:  "tlsv1 alert decode error",
	51:  "tlsv1 alert decrypt error",
	60:  "tlsv1 alert export restriction",
	70:  "tlsv1 alert protocol version",
	71:  "tlsv1 alert insufficient security",
	80:  "tlsv1 alert internal error",
	86:  "tlsv1 alert inappropriate fallback",
	90:  "tlsv1 alert user cancelled",
	100: "tlsv1 alert no renegotiation",
	109: "tlsv13 alert missing extension",
	110: "tlsv1 unsupported extension",
	111: "tlsv1 certificate unobtainable",
	112: "tlsv1 unrecognized name",
	113: "tlsv1 bad certificate status response",
	114: "tlsv1 bad certificate hash value",
	116: "tlsv13 alert certificate required",
	120: "no application protocol",
}

// opensslReason translates an error of crypto/tls to OpenSSL's wording as far as
// there is a counterpart. version is set for the reasons after which libpq
// suggests a protocol version mismatch. The result is "" for system errors.
func opensslReason(err error) (reason string, version bool) {
	var (
		own    *tlsError
		op     *net.OpError
		header tls.RecordHeaderError
		errno  syscall.Errno
	)
	switch {
	case errors.As(err, &own):
		return own.reason, false
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected eof while reading", false
	case errors.As(err, &header):
		return "wrong version number", true
	case errors.As(err, &errno):
		return "", false
	case errors.As(err, &op) && op.Op == "remote error":
		// The alert type is not exported, but its number identifies it.
		if v := reflect.ValueOf(op.Err); v.Kind() == reflect.Uint8 {
			if text, ok := alertReasons[v.Uint()]; ok {
				return text, v.Uint() == 70
			}
		}
		return strings.TrimPrefix(op.Err.Error(), "tls: "), false
	case errors.As(err, &op):
		return "", false
	}
	text := strings.TrimPrefix(err.Error(), "tls: ")
	if strings.Contains(text, "unsupported protocol version") || strings.Contains(text, "no supported versions") {
		return "unsupported protocol", true
	}
	return text, false
}

// tlsConfig is initialize_SSL.
func (c *Conn) tlsConfig() (cfg *tls.Config, errText string) {
	opts := c.cfg.opts
	cfg = &tls.Config{
		// Verification depends on sslmode and on which files exist, see
		// serverVerifier; crypto/tls's own would always be verify-full.
		InsecureSkipVerify: true,
		MinVersion:         tlsVersion(opts["ssl_min_protocol_version"]),
		MaxVersion:         tlsVersion(opts["ssl_max_protocol_version"]),
		NextProtos:         []string{alpnProtocol},
	}

	verifier, errText := c.serverVerifier()
	if errText != "" {
		return nil, errText
	}
	if verifier != nil {
		cfg.VerifyConnection = verifier.verify
	}

	cert, errText := c.clientCertificate()
	if errText != "" {
		return nil, errText
	}
	cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		c.certRequested = true
		if cert == nil {
			return &tls.Certificate{}, nil
		}
		c.certSent = true
		return cert, nil
	}

	if name := opts["sslkeylogfile"]; name != "" {
		cfg.KeyLogWriter = keyLog(name)
	}
	// Host addresses must not be sent as SNI.
	if host := c.host.host; strings.HasPrefix(opts["sslsni"], "1") &&
		strings.Trim(host, "0123456789.") != "" && !strings.Contains(host, ":") {
		cfg.ServerName = host
	}
	return cfg, ""
}

// keyLog appends the secrets of a session to a file, opening it for every line
// as upstream does.
type keyLog string

func (name keyLog) Write(line []byte) (int, error) {
	f, err := os.OpenFile(string(name), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "WARNING: could not open SSL key logging file \"%s\": %s\n", string(name), strerror(err))
		return len(line), nil
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		fmt.Fprintf(os.Stderr, "WARNING: could not write to SSL key logging file \"%s\": %s\n", string(name), strerror(err))
	}
	return len(line), nil
}

// ---- the server's certificate ----

// serverVerifier checks the chain of the server certificate.
type serverVerifier struct {
	roots, intermediates *x509.CertPool
	checkCRL             bool
	crls                 []*x509.RevocationList
}

// serverVerifier returns nil when the server is not to be verified, which is
// the case without a root certificate file unless sslmode is verify-*. When the
// file exists the chain is verified even for sslmode=require.
func (c *Conn) serverVerifier() (*serverVerifier, string) {
	opts := c.cfg.opts
	name := opts["sslrootcert"]
	if name == "system" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, "could not load system root certificate paths: " + strerror(err)
		}
		return &serverVerifier{roots: roots, intermediates: x509.NewCertPool()}, ""
	}
	if name == "" {
		name, _ = homeFile("root.crt")
	}
	if _, err := os.Stat(name); name == "" || err != nil {
		if !strings.HasPrefix(opts["sslmode"], "verify-") {
			return nil, ""
		}
		const advice = "\nEither provide the file, use the system's trusted roots with sslrootcert=system, or change sslmode to disable server certificate verification."
		if name == "" {
			return nil, "could not get home directory to locate root certificate file" + advice
		}
		return nil, "root certificate file \"" + name + "\" does not exist" + advice
	}

	fail := func(reason string) (*serverVerifier, string) {
		return nil, "could not read root certificate file \"" + name + "\": " + reason
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return fail(strerror(err))
	}
	v := &serverVerifier{roots: x509.NewCertPool(), intermediates: x509.NewCertPool()}
	n := 0
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		switch block.Type {
		case "CERTIFICATE", "X509 CERTIFICATE", "TRUSTED CERTIFICATE":
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return fail(strings.TrimPrefix(err.Error(), "x509: "))
			}
			// OpenSSL accepts only a chain that ends in a self-signed certificate.
			// A pool of roots would make every certificate of the file an anchor.
			if string(cert.RawSubject) == string(cert.RawIssuer) {
				v.roots.AddCert(cert)
			} else {
				v.intermediates.AddCert(cert)
			}
			n++
		case "X509 CRL":
			if crl, err := x509.ParseRevocationList(block.Bytes); err == nil {
				v.crls = append(v.crls, crl)
			}
			n++
		}
	}
	if n == 0 {
		return fail("no certificate or crl found")
	}
	v.loadCRLs(opts["sslcrl"], opts["sslcrldir"])
	return v, ""
}

var crlFileName = regexp.MustCompile(`^[0-9a-f]{8}\.r[0-9]+$`)

// loadCRLs switches revocation checking on if there are revocation lists. A
// file that cannot be read is ignored: upstream does the same, on purpose.
func (v *serverVerifier) loadCRLs(file, dir string) {
	if file == "" && dir == "" {
		file, _ = homeFile("root.crl")
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return
		}
		n := 0
		for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
			if block.Type != "X509 CRL" {
				continue
			}
			if crl, err := x509.ParseRevocationList(block.Bytes); err == nil {
				v.crls = append(v.crls, crl)
				n++
			}
		}
		if n == 0 {
			return
		}
	}
	if dir != "" {
		// OpenSSL finds the files by the hash of the issuer name. Reading all of
		// them gives the same answer, since issuers are compared later.
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !crlFileName.MatchString(e.Name()) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
				if crl, err := x509.ParseRevocationList(block.Bytes); err == nil {
					v.crls = append(v.crls, crl)
				}
			}
		}
	}
	v.checkCRL = file != "" || dir != ""
}

// verify is the VerifyConnection callback.
func (v *serverVerifier) verify(state tls.ConnectionState) error {
	inter := v.intermediates.Clone()
	for _, cert := range state.PeerCertificates[1:] {
		inter.AddCert(cert)
	}
	now := time.Now()
	chains, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots:         v.roots,
		Intermediates: inter,
		CurrentTime:   now,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err != nil {
		return errVerify
	}
	if !v.checkCRL {
		return nil
	}
	for _, chain := range chains {
		if v.notRevoked(chain, now) {
			return nil
		}
	}
	return errVerify
}

// notRevoked applies X509_V_FLAG_CRL_CHECK_ALL: every certificate of the chain,
// the root included, needs a current revocation list that does not name it.
func (v *serverVerifier) notRevoked(chain []*x509.Certificate, now time.Time) bool {
	for i, cert := range chain {
		issuer := chain[min(i+1, len(chain)-1)]
		covered := false
		for _, crl := range v.crls {
			if string(crl.RawIssuer) != string(cert.RawIssuer) || crl.CheckSignatureFrom(issuer) != nil ||
				now.Before(crl.ThisUpdate) || !crl.NextUpdate.IsZero() && now.After(crl.NextUpdate) {
				continue
			}
			covered = true
			for _, entry := range crl.RevokedCertificateEntries {
				if entry.SerialNumber.Cmp(cert.SerialNumber) == 0 {
					return false
				}
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

var (
	oidSubjectAltName = asn1.ObjectIdentifier{2, 5, 29, 17}
	oidCommonName     = asn1.ObjectIdentifier{2, 5, 4, 3}
)

const (
	sanDNS = 2 // GEN_DNS
	sanIP  = 7 // GEN_IPADD
)

// verifyHostName is pq_verify_peer_name_matches_certificate. It returns "" if
// the certificate was issued for host.
func verifyHostName(cert *x509.Certificate, host string) (errText string) {
	if host == "" {
		return "host name must be specified for a verified SSL connection"
	}
	hostIP, hostIsIP := parseIP(host)
	hostKind := sanDNS
	if hostIsIP {
		hostKind = sanIP
	}

	var names []string
	checkCN := true
	// The names are taken from the extension itself because their order and
	// malformed entries matter, which x509.Certificate does not preserve.
	for _, name := range altNames(cert) {
		if name.Tag == hostKind {
			checkCN = false
		}
		switch name.Tag {
		case sanDNS:
			match, errText := matchHostName(string(name.Bytes), host)
			if match || errText != "" {
				return errText
			}
			names = append(names, string(name.Bytes))
		case sanIP:
			ip, ok := netip.AddrFromSlice(name.Bytes)
			if !ok {
				return fmt.Sprintf("certificate contains IP address with invalid length %d", len(name.Bytes))
			}
			if hostIsIP && ip == hostIP {
				return ""
			}
			names = append(names, ip.String())
		}
	}
	if checkCN {
		if cn, ok := commonName(cert); ok {
			match, errText := matchHostName(cn, host)
			if match || errText != "" {
				return errText
			}
			names = append(names, cn)
		}
	}

	switch len(names) {
	case 0:
		return "could not get server's host name from server certificate"
	case 1:
		return fmt.Sprintf("server certificate for \"%s\" does not match host name \"%s\"", names[0], host)
	case 2:
		return fmt.Sprintf("server certificate for \"%s\" (and 1 other name) does not match host name \"%s\"", names[0], host)
	}
	return fmt.Sprintf("server certificate for \"%s\" (and %d other names) does not match host name \"%s\"", names[0], len(names)-1, host)
}

func altNames(cert *x509.Certificate) []asn1.RawValue {
	for _, ext := range cert.Extensions {
		if !ext.Id.Equal(oidSubjectAltName) {
			continue
		}
		var names []asn1.RawValue
		if rest, err := asn1.Unmarshal(ext.Value, &names); err == nil && len(rest) == 0 {
			return names
		}
	}
	return nil
}

// commonName returns the first CN of the subject. Certificate.Subject has the last.
func commonName(cert *x509.Certificate) (string, bool) {
	var rdns pkix.RDNSequence
	if _, err := asn1.Unmarshal(cert.RawSubject, &rdns); err != nil {
		return "", false
	}
	for _, rdn := range rdns {
		for _, a := range rdn {
			if s, ok := a.Value.(string); ok && a.Type.Equal(oidCommonName) {
				return s, true
			}
		}
	}
	return "", false
}

// matchHostName is pq_verify_peer_name_matches_certificate_name.
func matchHostName(name, host string) (match bool, errText string) {
	if strings.IndexByte(name, 0) >= 0 {
		return false, "SSL certificate's name contains embedded null"
	}
	if asciiEqualFold(name, host) {
		return true, ""
	}
	// A wildcard stands for exactly one label, the first.
	if len(name) < 3 || name[:2] != "*." || len(name) > len(host) {
		return false, ""
	}
	label := len(host) - len(name) + 1
	return asciiEqualFold(name[1:], host[label:]) && strings.IndexByte(host, '.') >= label, ""
}

// asciiEqualFold avoids strings.EqualFold's Unicode folding, by which for
// example the Kelvin sign equals "k".
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	lower := func(c byte) byte {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		return c
	}
	for i := range len(a) {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

// endPointHash is pgtls_get_peer_certificate_hash, the channel binding data
// tls-server-end-point of RFC 5929.
func endPointHash(tc *tls.Conn) (hash []byte, errText string) {
	cert := tc.ConnectionState().PeerCertificates[0]
	var h crypto.Hash
	switch cert.SignatureAlgorithm {
	case x509.MD5WithRSA, x509.SHA1WithRSA, x509.DSAWithSHA1, x509.ECDSAWithSHA1, // too weak, replaced by the RFC
		x509.SHA256WithRSA, x509.DSAWithSHA256, x509.ECDSAWithSHA256, x509.SHA256WithRSAPSS:
		h = crypto.SHA256
	case x509.SHA384WithRSA, x509.ECDSAWithSHA384, x509.SHA384WithRSAPSS:
		h = crypto.SHA384
	case x509.SHA512WithRSA, x509.ECDSAWithSHA512, x509.SHA512WithRSAPSS:
		h = crypto.SHA512
	case x509.PureEd25519:
		return nil, "could not find digest for NID UNDEF"
	default:
		return nil, "could not determine server certificate signature algorithm"
	}
	d := h.New()
	d.Write(cert.Raw)
	return d.Sum(nil), ""
}

// ---- the client's certificate ----

func (c *Conn) clientCertificate() (*tls.Certificate, string) {
	opts := c.cfg.opts
	if opts["sslcertmode"] == "disable" {
		return nil, ""
	}
	certFile := opts["sslcert"]
	if certFile == "" {
		certFile, _ = homeFile("postgresql.crt")
	}
	if certFile == "" {
		return nil, ""
	}
	if _, err := os.Stat(certFile); err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, ""
		}
		return nil, fmt.Sprintf("could not open certificate file \"%s\": %s", certFile, strerror(err))
	}
	cert := &tls.Certificate{}
	failCert := func(reason string) (*tls.Certificate, string) {
		return nil, fmt.Sprintf("could not read certificate file \"%s\": %s", certFile, reason)
	}
	data, err := os.ReadFile(certFile)
	if err != nil {
		return failCert(strerror(err))
	}
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" || block.Type == "X509 CERTIFICATE" || block.Type == "TRUSTED CERTIFICATE" {
			cert.Certificate = append(cert.Certificate, block.Bytes)
		}
	}
	if len(cert.Certificate) == 0 {
		return failCert("no start line")
	}
	if cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
		return failCert(strings.TrimPrefix(err.Error(), "x509: "))
	}

	keyFile := opts["sslkey"]
	if engine, _, ok := strings.Cut(keyFile, ":"); ok {
		// There are no engines here; this is what OpenSSL says without the module.
		return nil, fmt.Sprintf("could not load SSL engine \"%s\": %s", engine, "could not load the shared library")
	}
	if keyFile == "" {
		keyFile, _ = homeFile("postgresql.key")
	}
	st, err := os.Stat(keyFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Sprintf("certificate present, but not private key file \"%s\"", keyFile)
	case err != nil:
		return nil, fmt.Sprintf("could not stat private key file \"%s\": %s", keyFile, strerror(err))
	case !st.Mode().IsRegular():
		return nil, fmt.Sprintf("private key file \"%s\" is not a regular file", keyFile)
	}
	forbidden := fs.FileMode(0o077)
	if ownedByRoot(st) {
		forbidden = 0o037
	}
	if st.Mode().Perm()&forbidden != 0 {
		return nil, fmt.Sprintf("private key file \"%s\" has group or world access; file must have permissions u=rw (0600) or less if owned by the current user, or permissions u=rw,g=r (0640) or less if owned by root", keyFile)
	}
	failKey := func(reason string) (*tls.Certificate, string) {
		return nil, fmt.Sprintf("could not load private key file \"%s\": %s", keyFile, reason)
	}
	if data, err = os.ReadFile(keyFile); err != nil {
		return failKey(strerror(err))
	}
	key, reason := parsePrivateKey(data, opts["sslpassword"])
	if reason != "" {
		return failKey(reason)
	}
	pub, ok := cert.Leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(key.Public()) {
		return failKey("key values mismatch")
	}
	cert.PrivateKey = key
	return cert, ""
}

func ownedByRoot(st fs.FileInfo) bool {
	sys, ok := st.Sys().(*syscall.Stat_t)
	return ok && sys.Uid == 0
}
