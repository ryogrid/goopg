package client

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/libpq/auth"
)

const (
	scramKeyLen       = 32 // SCRAM_SHA_256_KEY_LEN
	scramRawNonceLen  = 18 // SCRAM_RAW_NONCE_LEN
	scramSHA256       = "SCRAM-SHA-256"
	scramSHA256Plus   = "SCRAM-SHA-256-PLUS"
	oauthBearer       = "OAUTHBEARER"
	authKRB4          = 1
	authKRB5          = 2
	authCrypt         = 4
	authSSPI          = 9
	noPasswordMessage = "fe_sendauth: no password supplied\n" // PQnoPasswordSupplied
)

// authMethod is a set of authentication methods named by require_auth.
type authMethod uint

const (
	methodPassword authMethod = 1 << iota
	methodMD5
	methodGSS
	methodSSPI
	methodSCRAM
	methodOAuth

	methodsAll = methodPassword | methodMD5 | methodGSS | methodSSPI | methodSCRAM | methodOAuth
)

var authMethodNames = map[string]authMethod{
	"password": methodPassword, "md5": methodMD5, "gss": methodGSS, "sspi": methodSSPI,
	"scram-sha-256": methodSCRAM, "oauth": methodOAuth,
}

// authPolicy is the parsed require_auth option.
type authPolicy struct {
	value    string // the option as written
	set      bool
	required bool // the server must authenticate us
	allowed  authMethod
}

// parse is the require_auth part of pqConnectOptions2.
func (p *authPolicy) parse(value string, msg *errBuf) bool {
	if value == "" {
		return true
	}
	*p = authPolicy{value: value, set: true, required: true}
	negated := false
	for i, part := range strings.Split(value, ",") {
		method, neg := strings.CutPrefix(part, "!")
		switch {
		case neg && i == 0:
			p.required, p.allowed, negated = false, methodsAll, true
		case neg && !negated:
			msg.appendf("negative require_auth method \"%s\" cannot be mixed with non-negative methods", part)
			return false
		case !neg && negated:
			msg.appendf("require_auth method \"%s\" cannot be mixed with negative methods", part)
			return false
		}

		var duplicate bool
		if method == "none" {
			duplicate = p.required == negated
			p.required = negated
		} else {
			bit, ok := authMethodNames[method]
			if !ok {
				msg.appendf("invalid %s value: \"%s\"", "require_auth", method)
				return false
			}
			duplicate = (p.allowed&bit != 0) != negated
			p.allowed ^= bit
		}
		if duplicate {
			msg.appendf("require_auth method \"%s\" is specified more than once", part)
			return false
		}
	}
	return true
}

// expected is check_expected_areq: whether the client accepts the request.
func (c *Conn) expected(areq uint32) bool {
	opts := c.cfg.opts
	if opts["sslcertmode"] == "require" && areq == libpq.AuthenticationOK {
		if !c.certRequested {
			c.msg.appendf("server did not request an SSL certificate")
			return false
		}
		if !c.certSent {
			c.msg.appendf("server accepted connection without a valid SSL certificate")
			return false
		}
	}

	if p := &c.cfg.auth; p.set {
		reason := ""
		switch areq {
		case libpq.AuthenticationOK:
			if p.required && !c.clientFinished {
				reason = "server did not complete authentication"
			}
		case libpq.AuthenticationCleartextPasswd:
			if p.allowed&methodPassword == 0 {
				reason = "server requested a cleartext password"
			}
		case libpq.AuthenticationMD5Passwd:
			if p.allowed&methodMD5 == 0 {
				reason = "server requested a hashed password"
			}
		case libpq.AuthenticationGSS:
			if p.allowed&methodGSS == 0 {
				reason = "server requested GSSAPI authentication"
			}
		case libpq.AuthenticationGSSCont:
			if p.allowed&(methodGSS|methodSSPI) == 0 {
				reason = "server requested GSSAPI authentication"
			}
		case authSSPI:
			if p.allowed&methodSSPI == 0 {
				reason = "server requested SSPI authentication"
			}
		case libpq.AuthenticationSASL, libpq.AuthenticationSASLCont, libpq.AuthenticationSASLFinal:
			if p.allowed&(methodSCRAM|methodOAuth) == 0 {
				reason = "server requested SASL authentication"
			}
		default:
			reason = "server requested an unknown authentication type"
		}
		if reason != "" {
			c.msg.appendf("authentication method requirement \"%s\" failed: %s", p.value, reason)
			return false
		}
	}

	if opts["channel_binding"] == "require" {
		switch areq {
		case libpq.AuthenticationSASL, libpq.AuthenticationSASLCont, libpq.AuthenticationSASLFinal:
		case libpq.AuthenticationOK:
			if c.scram == nil || !c.scram.channelBound() {
				c.msg.appendf("channel binding required, but server authenticated client without channel binding")
				return false
			}
		default:
			c.msg.appendf("channel binding required but not supported by server's authentication request")
			return false
		}
	}
	return true
}

// answerAuth is pg_fe_sendauth: it answers one authentication request. On
// failure the reason is in c.msg.
func (c *Conn) answerAuth(h *hostSpec, areq uint32, r *payloadReader) bool {
	if !c.expected(areq) {
		return false
	}
	switch areq {
	case libpq.AuthenticationOK:
		return true
	case authKRB4:
		c.msg.appendf("Kerberos 4 authentication not supported")
	case authKRB5:
		c.msg.appendf("Kerberos 5 authentication not supported")
	case libpq.AuthenticationGSS, libpq.AuthenticationGSSCont:
		c.msg.appendf("GSSAPI authentication not supported")
	case authSSPI:
		c.msg.appendf("SSPI authentication not supported")
	case authCrypt:
		c.msg.appendf("Crypt authentication not supported")
	case libpq.AuthenticationCleartextPasswd, libpq.AuthenticationMD5Passwd:
		c.passwordNeeded = true
		var salt [4]byte
		if areq == libpq.AuthenticationMD5Passwd {
			copy(salt[:], r.bytes(4))
			if r.bad {
				c.msg.appendRaw("fe_sendauth: error sending password authentication\n")
				return false
			}
		}
		password := c.cfg.password(h)
		if password == "" {
			c.msg.appendRaw(noPasswordMessage)
			return false
		}
		if areq == libpq.AuthenticationMD5Passwd {
			password = auth.MD5ChallengeResponse(password, c.cfg.opts["user"], salt)
		}
		c.sendAuth(append([]byte(password), 0))
		c.clientFinished = true
		return true
	case libpq.AuthenticationSASL:
		return c.startSASL(h, r)
	case libpq.AuthenticationSASLCont, libpq.AuthenticationSASLFinal:
		if c.scram == nil {
			c.msg.appendRaw("fe_sendauth: invalid authentication request from server: AUTH_REQ_SASL_CONT without AUTH_REQ_SASL\n")
			return false
		}
		return c.continueSASL(string(r.bytes(len(r.buf))), areq == libpq.AuthenticationSASLFinal)
	default:
		c.msg.appendf("authentication method %d not supported", areq)
	}
	return false
}

func (c *Conn) sendAuth(payload []byte) {
	b := &outBuffer{}
	b.start(libpq.MsgPasswordMessage)
	b.buf = append(b.buf, payload...)
	b.end()
	c.write(b.buf)
}

// startSASL is pg_SASL_init.
func (c *Conn) startSASL(h *hostSpec, r *payloadReader) bool {
	binding := c.cfg.opts["channel_binding"]
	if binding == "require" && c.tls == nil {
		c.msg.appendf("channel binding required, but SSL not in use")
		return false
	}
	if c.scram != nil {
		c.msg.appendf("duplicate SASL authentication request")
		return false
	}

	selected := ""
	for {
		mech := r.cstring()
		if r.bad {
			c.msg.appendRaw("fe_sendauth: invalid authentication request from server: invalid list of authentication mechanisms\n")
			return false
		}
		if mech == "" {
			break
		}
		switch {
		case mech == scramSHA256Plus:
			if c.tls == nil {
				c.msg.appendf("server offered SCRAM-SHA-256-PLUS authentication over a non-SSL connection")
				return false
			}
			if binding != "disable" {
				selected = mech
			}
		case (mech == scramSHA256 || mech == oauthBearer) && selected == "":
			selected = mech
		}
	}
	if selected == "" {
		c.msg.appendf("none of the server's SASL authentication mechanisms are supported")
		return false
	}
	c.passwordNeeded = selected != oauthBearer

	if p := &c.cfg.auth; p.set {
		need := methodSCRAM
		if selected == oauthBearer {
			need = methodOAuth
		}
		if p.allowed&need == 0 {
			c.msg.appendf("authentication method requirement \"%s\" failed: server requested %s authentication", p.value, selected)
			return false
		}
	}
	if binding == "require" && selected != scramSHA256Plus {
		c.msg.appendf("channel binding is required, but server did not offer an authentication method that supports channel binding")
		return false
	}
	if selected == oauthBearer {
		if !c.cfg.opts.set("oauth_issuer") || !c.cfg.opts.set("oauth_client_id") {
			c.msg.appendf("server requires OAuth authentication, but oauth_issuer and oauth_client_id are not both set")
		} else {
			c.msg.appendf("no OAuth flows are available (try installing the libpq-oauth package)")
		}
		return false
	}

	password := ""
	if c.cfg.scramCKey == nil {
		if password = c.cfg.password(h); password == "" {
			c.msg.appendRaw(noPasswordMessage)
			return false
		}
	}
	s := &scramClient{
		mechanism: selected,
		password:  auth.SASLPrepOrOriginal(password),
		clientKey: c.cfg.scramCKey,
		serverKey: c.cfg.scramSKey,
		gs2:       "n,,",
	}
	switch {
	case selected == scramSHA256Plus:
		s.gs2 = "p=tls-server-end-point,,"
		hash, errText := endPointHash(c.tls)
		if errText != "" {
			c.msg.appendf("%s", errText)
			return false
		}
		s.binding = hash
	case binding != "disable" && c.tls != nil:
		s.gs2 = "y,," // lets the server detect that PLUS was stripped from its offer
	}
	first, err := s.first()
	if err != nil {
		c.msg.appendf("could not generate nonce")
		return false
	}
	c.scram = s

	payload := append([]byte(selected), 0)
	payload = binary.BigEndian.AppendUint32(payload, uint32(len(first)))
	c.sendAuth(append(payload, first...))
	return true
}

// continueSASL is pg_SASL_continue with scram_exchange.
func (c *Conn) continueSASL(challenge string, final bool) bool {
	s := c.scram
	switch {
	case s.state == scramFinished:
		c.msg.appendf("invalid SCRAM exchange state")
		return false
	case challenge == "":
		c.msg.appendf("malformed SCRAM message (empty message)")
		return false
	case strings.IndexByte(challenge, 0) >= 0:
		c.msg.appendf("malformed SCRAM message (length mismatch)")
		return false
	}
	if s.state == scramNonceSent {
		response, errText := s.final(challenge)
		if errText != "" {
			c.msg.appendf("%s", errText)
			return false
		}
		if final {
			c.msg.appendf("AuthenticationSASLFinal received from server, but SASL authentication was not completed")
			return false
		}
		c.sendAuth([]byte(response))
		return true
	}
	if errText := s.verify(challenge); errText != "" {
		c.msg.appendf("%s", errText)
		return false
	}
	c.clientFinished = true
	return true
}

type scramState int

const (
	scramNonceSent scramState = iota
	scramProofSent
	scramFinished
)

// scramClient is the client side of one SCRAM-SHA-256 exchange (fe-auth-scram.c).
type scramClient struct {
	state     scramState
	mechanism string
	password  string
	clientKey []byte // scram_client_key, replaces the password
	serverKey []byte // scram_server_key
	gs2       string // header announcing channel binding
	binding   []byte // tls-server-end-point data

	nonce       string
	firstBare   string
	authMessage string
	salted      []byte
}

func (s *scramClient) channelBound() bool {
	return s.state == scramFinished && s.mechanism == scramSHA256Plus
}

func (s *scramClient) first() (string, error) {
	raw := make([]byte, scramRawNonceLen)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	s.nonce = base64.StdEncoding.EncodeToString(raw)
	s.firstBare = "n=,r=" + s.nonce
	return s.gs2 + s.firstBare, nil
}

// final consumes the server-first-message and returns the client-final-message.
func (s *scramClient) final(serverFirst string) (response, errText string) {
	rest := serverFirst
	nonce, errText := scramAttr(&rest, 'r')
	if errText != "" {
		return "", errText
	}
	if !strings.HasPrefix(nonce, s.nonce) {
		return "", "invalid SCRAM response (nonce mismatch)"
	}
	saltText, errText := scramAttr(&rest, 's')
	if errText != "" {
		return "", errText
	}
	salt, err := base64.StdEncoding.DecodeString(saltText)
	if err != nil {
		return "", "malformed SCRAM message (invalid salt)"
	}
	iterText, errText := scramAttr(&rest, 'i')
	if errText != "" {
		return "", errText
	}
	iterations, err := strconv.ParseInt(iterText, 10, 32)
	if err != nil || iterations < 1 {
		return "", "malformed SCRAM message (invalid iteration count)"
	}
	// Further attributes are tolerated: upstream only notes "garbage at end" in a
	// message buffer that a successful login clears.

	withoutProof := "c=" + base64.StdEncoding.EncodeToString(append([]byte(s.gs2), s.binding...)) + ",r=" + nonce
	s.authMessage = s.firstBare + "," + serverFirst + "," + withoutProof

	clientKey := s.clientKey
	if clientKey == nil {
		s.salted = auth.SCRAMSaltedPassword(s.password, salt, int(iterations))
		clientKey = auth.SCRAMClientKey(s.salted)
	}
	storedKey := sha256.Sum256(clientKey)
	proof := auth.HMACSHA256(storedKey[:], []byte(s.authMessage))
	for i := range proof {
		proof[i] ^= clientKey[i]
	}
	s.state = scramProofSent
	return withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof), ""
}

// verify checks the server-final-message. This is what authenticates the server
// to us, so there is no way to skip it.
func (s *scramClient) verify(serverFinal string) (errText string) {
	rest := serverFinal
	if strings.HasPrefix(rest, "e") {
		text, errText := scramAttr(&rest, 'e')
		if errText != "" {
			return errText
		}
		return "error received from server in SCRAM exchange: " + text
	}
	sigText, errText := scramAttr(&rest, 'v')
	if errText != "" {
		return errText
	}
	signature, err := base64.StdEncoding.DecodeString(sigText)
	if err != nil || len(signature) != scramKeyLen {
		return "malformed SCRAM message (invalid server signature)"
	}
	serverKey := s.serverKey
	if serverKey == nil {
		if s.salted == nil {
			// Only a client key was given; there is nothing to verify with.
			return "incorrect server signature"
		}
		serverKey = auth.SCRAMServerKey(s.salted)
	}
	if !hmac.Equal(signature, auth.HMACSHA256(serverKey, []byte(s.authMessage))) {
		return "incorrect server signature"
	}
	s.state = scramFinished
	return ""
}

// scramAttr is read_attr_value: it cuts "attr=value" off the front of input.
func scramAttr(input *string, attr byte) (value, errText string) {
	s := *input
	if s == "" || s[0] != attr {
		return "", "malformed SCRAM message (attribute \"" + string(attr) + "\" expected)"
	}
	if len(s) < 2 || s[1] != '=' {
		return "", "malformed SCRAM message (expected character \"=\" for attribute \"" + string(attr) + "\")"
	}
	value, *input, _ = strings.Cut(s[2:], ",")
	return value, ""
}

// forget overwrites key material that is no longer needed.
func (s *scramClient) forget() {
	clear(s.salted)
	s.password, s.salted, s.clientKey, s.serverKey = "", nil, nil, nil
}
