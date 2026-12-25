package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

const (
	unixPathMax = len(syscall.RawSockaddrUnix{}.Path) // UNIXSOCK_PATH_BUFLEN: 108 on Linux, 104 on macOS

	sqlstateAppnameUnknown   = "42704"
	sqlstateCannotConnectNow = "57P03"
	sqlstateInvalidPassword  = "28P01"
)

// attempt is the state that belongs to one physical connection and starts over
// with the next one (pqDropConnection and pqDropServerData).
type attempt struct {
	raw    *socket
	tls    *tls.Conn // nil without TLS
	stream io.ReadWriter
	br     *bufio.Reader

	host hostSpec
	addr address

	certRequested, certSent bool
	clientFinished          bool // client_finished_auth
	passwordNeeded          bool
	scram                   *scramClient

	protocol      uint32
	params        map[string]string
	serverVersion int
	pid           int
	cancelKey     []byte
	lastSQLState  string

	defaultReadOnly triBool
	inHotStandby    triBool
}

// address is one socket address to try.
type address struct {
	ip   netip.Addr // invalid for a Unix-domain socket
	port int
	path string
}

func (a address) unix() bool { return !a.ip.IsValid() }

func (a address) dialArgs() (network, addr string) {
	if a.unix() {
		return "unix", a.path
	}
	return "tcp", netip.AddrPortFrom(a.ip, uint16(a.port)).String()
}

// Connect is PQconnectdbParams: it connects to the first acceptable server of
// params and honours connect_timeout, which applies to each address separately.
//
// If ctx ends first the result is ctx.Err(); every other failure is an *Error
// with libpq's message, which has one or more lines per server tried.
func Connect(ctx context.Context, params []KV) (*Conn, error) {
	return connect(ctx, params, true)
}

// ConnectPoll is Connect without connect_timeout. That is what a program gets
// that drives PQconnectStartParams and PQconnectPoll itself, like
// libpqsrv_connect_params and with it postgres_fdw and dblink: the option is
// accepted, not even validated, and has no effect.
func ConnectPoll(ctx context.Context, params []KV) (*Conn, error) {
	return connect(ctx, params, false)
}

func connect(ctx context.Context, params []KV, useTimeout bool) (*Conn, error) {
	c := &Conn{}
	if c.cfg = newConfig(params, &c.msg); c.cfg == nil {
		return nil, c.msg.err()
	}
	if !useTimeout {
		delete(c.cfg.opts, "connect_timeout")
	}
	if err := c.connectAny(ctx); err != nil {
		c.dropConnection()
		return nil, err
	}
	// Nothing needs the passwords from here on.
	c.cfg.dropPasswords()
	return c, nil
}

// outcome says how connecting goes on after one address.
type outcome int

const (
	connected outcome = iota
	nextAddress
	nextHost
	giveUp
	reconnect // to the same address, with other settings
)

func (c *Conn) connectAny(ctx context.Context) error {
	target := c.cfg.target
	for {
	hosts:
		for i := range c.cfg.hosts {
			h := &c.cfg.hosts[i]
			addrs, how := c.resolve(ctx, h)
			if err := ctx.Err(); err != nil {
				return err
			}
			if how == giveUp {
				return c.msg.err()
			}
			for _, addr := range addrs {
				how := c.tryAddress(ctx, h, addr, target)
				if err := ctx.Err(); err != nil {
					return err
				}
				switch how {
				case connected:
					return nil
				case giveUp:
					return c.msg.err()
				case nextHost:
					continue hosts
				}
			}
		}
		if target != targetPreferStandby {
			return c.msg.err()
		}
		target = targetPreferStandbyPass2
	}
}

// resolve turns a host specification into addresses.
func (c *Conn) resolve(ctx context.Context, h *hostSpec) ([]address, outcome) {
	port := defPort
	if h.port != "" {
		var ok bool
		if port, ok = parseIntParam(h.port, "port", &c.msg); !ok {
			return nil, giveUp
		}
		if port < 1 || port > 65535 {
			c.msg.appendf("invalid port number: \"%s\"", h.port)
			return nil, nextHost
		}
	}

	var addrs []address
	switch h.typ {
	case hostUnixSocket:
		path := h.host + "/.s.PGSQL." + strconv.Itoa(port)
		if len(path) >= unixPathMax {
			c.msg.appendf("Unix-domain socket path \"%s\" is too long (maximum %d bytes)", path, unixPathMax-1)
			return nil, nextHost
		}
		return []address{{path: path}}, connected
	case hostAddress:
		ip, ok := parseIP(h.hostaddr)
		if !ok {
			c.msg.appendf("could not parse network address \"%s\": %s", h.hostaddr, "Name or service not known")
			return nil, nextHost
		}
		return []address{{ip: ip, port: port}}, connected
	default:
		if ip, ok := parseIP(h.host); ok {
			return []address{{ip: ip, port: port}}, connected
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", h.host)
		if err != nil || len(ips) == 0 {
			// The texts of gai_strerror.
			reason := "Name or service not known"
			var dnsErr *net.DNSError
			if errors.As(err, &dnsErr) && !dnsErr.IsNotFound && (dnsErr.IsTemporary || dnsErr.IsTimeout) {
				reason = "Temporary failure in name resolution"
			}
			c.msg.appendf("could not translate host name \"%s\" to address: %s", h.host, reason)
			return nil, nextHost
		}
		for _, ip := range ips {
			addrs = append(addrs, address{ip: ip.Unmap(), port: port})
		}
	}
	if c.cfg.random {
		rand.Shuffle(len(addrs), func(i, j int) { addrs[i], addrs[j] = addrs[j], addrs[i] })
	}
	return addrs, connected
}

// parseIP accepts what getaddrinfo accepts as a numeric address.
func parseIP(s string) (netip.Addr, bool) {
	if ip, ok := inetAton(s); ok {
		return ip, true
	}
	ip, err := netip.ParseAddr(s)
	return ip, err == nil && ip.Is6()
}

// inetAton is inet_aton(3): one to four parts in decimal, octal or hex.
func inetAton(s string) (netip.Addr, bool) {
	parts := strings.Split(s, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var v uint32
	for i, p := range parts {
		if p == "" || p[0] < '0' || p[0] > '9' || strings.Contains(p, "_") {
			return netip.Addr{}, false
		}
		if len(p) > 1 && p[0] == '0' && p[1] != 'x' && p[1] != 'X' {
			p = "0o" + p[1:]
		}
		bits := 8
		if i == len(parts)-1 {
			bits = 32 - 8*i
		}
		n, err := strconv.ParseUint(p, 0, bits)
		if err != nil {
			return netip.Addr{}, false
		}
		v |= uint32(n) << (32 - 8*i - bits)
	}
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), true
}

// identity is emitHostIdentityInfo.
func identity(h *hostSpec, addr address) string {
	if addr.unix() {
		return "connection to server on socket \"" + addr.path + "\" failed: "
	}
	shown := h.host
	if h.typ == hostAddress {
		shown = h.hostaddr
	}
	text := "connection to server at \"" + shown + "\""
	if ip := addr.ip.WithZone("").String(); h.typ != hostAddress && shown != ip {
		text += " (" + ip + ")"
	}
	return text + ", port " + h.displayPort() + " failed: "
}

// encryption methods, a subset of ENC_*.
type encMethod int

const (
	encPlain encMethod = 1 << iota
	encSSL
)

// encryptionChoice walks through the methods sslmode allows for an address.
type encryptionChoice struct {
	allowed, failed, current encMethod
	plainFirst               bool // sslmode=allow
}

func (cfg *config) encryption(addr address) *encryptionChoice {
	e := &encryptionChoice{allowed: encPlain}
	mode := cfg.opts["sslmode"]
	if !addr.unix() && mode != "disable" {
		e.allowed = encSSL
		if mode == "allow" || mode == "prefer" {
			e.allowed |= encPlain
		}
		e.plainFirst = mode == "allow"
	}
	e.next()
	return e
}

// next selects the preferred method that has not failed; false if none is left.
func (e *encryptionChoice) next() bool {
	left := e.allowed &^ e.failed
	switch {
	case left&encPlain != 0 && (e.plainFirst || left&encSSL == 0):
		e.current = encPlain
	case left&encSSL != 0:
		e.current = encSSL
	default:
		return false
	}
	return true
}

func (e *encryptionChoice) fail() bool {
	e.failed |= e.current
	return e.next()
}

// tryAddress runs the connection attempts against one address.
func (c *Conn) tryAddress(ctx context.Context, h *hostSpec, addr address, target targetType) outcome {
	parent := ctx
	if v, ok := c.cfg.opts["connect_timeout"]; ok {
		seconds, ok := parseIntParam(v, "connect_timeout", &errBuf{})
		if !ok {
			// Upstream looks at the value only once it has started to connect.
			c.msg.appendRaw(identity(h, addr))
			parseIntParam(v, "connect_timeout", &c.msg)
			return giveUp
		}
		if seconds > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
			defer cancel()
		}
	}
	enc := c.cfg.encryption(addr)
	sendAppname := true
	for {
		how := c.openStream(ctx, h, addr, enc)
		if how == connected {
			how = c.startSession(ctx, enc, &sendAppname)
		}
		if how == connected {
			how = c.checkTarget(ctx, target)
		}
		switch {
		case how == connected:
			if c.scram != nil {
				c.scram.forget()
			}
			c.msg.clear()
			return connected
		case parent.Err() != nil:
			return giveUp
		case ctx.Err() != nil:
			c.msg.appendf("timeout expired")
			return nextAddress
		case how != reconnect:
			return how
		}
	}
}

// interruptible makes blocking socket calls fail when ctx ends. The returned
// function ends that, and reports whether ctx has ended.
func interruptible(ctx context.Context, conn net.Conn) (done func() bool) {
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0))
		close(finished)
	})
	return func() bool {
		if stop() {
			return false
		}
		<-finished
		return true
	}
}

// openStream connects the socket and negotiates encryption: the part of
// PQconnectPoll from CONNECTION_NEEDED to the second CONNECTION_MADE.
func (c *Conn) openStream(ctx context.Context, h *hostSpec, addr address, enc *encryptionChoice) outcome {
	c.dropConnection()
	c.attempt = attempt{host: *h, addr: addr, protocol: c.cfg.maxProto, params: map[string]string{}}
	c.async, c.xact, c.class, c.query = asyncIdle, TxIdle, queryNone, ""
	c.writeFailed, c.writeErrMsg = false, ""
	c.clearResult()

	c.msg.appendRaw(identity(h, addr))
	var optErr errBuf
	d := net.Dialer{KeepAlive: -1, Control: func(_, _ string, rc syscall.RawConn) error {
		if addr.unix() {
			return nil
		}
		var ok bool
		if err := rc.Control(func(fd uintptr) { ok = c.cfg.setSocketOptions(int(fd), &optErr) }); err != nil {
			return err
		}
		if !ok {
			return errSocketOption
		}
		return nil
	}}
	network, target := addr.dialArgs()
	nc, err := d.DialContext(ctx, network, target)
	if err != nil {
		switch {
		case ctx.Err() != nil:
		case errors.Is(err, errSocketOption):
			c.msg.appendRaw(optErr.text)
		case errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.EAFNOSUPPORT):
			c.msg.appendf("could not create socket: %s", strerror(err))
		default:
			c.msg.appendRaw(strerror(err) + "\n")
			if addr.unix() {
				c.msg.appendf("\tIs the server running locally and accepting connections on that socket?")
			} else {
				c.msg.appendf("\tIs the server running on that host and accepting TCP/IP connections?")
			}
		}
		return nextAddress
	}
	c.raw = &socket{Conn: nc}
	c.stream = c.raw
	c.br = bufio.NewReader(c.raw)
	c.open.Store(true)

	if want := c.cfg.opts["requirepeer"]; want != "" && addr.unix() && !c.checkPeer(want) {
		return giveUp
	}
	if enc.current != encSSL {
		return connected
	}

	mark := len(c.msg.text)
	done := interruptible(ctx, nc)
	how := c.negotiateTLS(enc)
	if done() {
		c.msg.text = c.msg.text[:mark] // the i/o timeout is only our signal
		return giveUp                  // tryAddress sees that ctx ended
	}
	return how
}

var errSocketOption = errors.New("could not set socket options")

// setSocketOptions applies the keepalive and timeout options.
func (cfg *config) setSocketOptions(fd int, msg *errBuf) bool {
	on := 1
	if v, ok := cfg.opts["keepalives"]; ok {
		if on, ok = parseIntParam(v, "keepalives", msg); !ok {
			return false
		}
	}
	if on == 0 {
		return true
	}
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_KEEPALIVE, 1); err != nil {
		msg.appendf("%s(%s) failed: %s", "setsockopt", "SO_KEEPALIVE", strerror(err))
		return false
	}
	for _, o := range tcpOptions {
		v, ok := cfg.opts[o.keyword]
		if !ok {
			continue
		}
		n, ok := parseIntParam(v, o.keyword, msg)
		if !ok {
			return false
		}
		if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_TCP, o.opt, max(n, 0)); err != nil {
			msg.appendf("%s(%s) failed: %s", "setsockopt", o.name, strerror(err))
			return false
		}
	}
	return true
}

// checkPeer implements requirepeer.
func (c *Conn) checkPeer(want string) bool {
	uid, errText := peerUID(c.raw.Conn)
	if errText != "" {
		c.msg.appendf("%s", errText)
		return false
	}
	name, errText := osUserName(uid)
	if errText != "" {
		c.msg.appendf("%s", errText)
		return false
	}
	if name != want {
		c.msg.appendf("requirepeer specifies \"%s\", but actual peer user name is \"%s\"", want, name)
		return false
	}
	return true
}

// negotiateTLS asks the server for TLS, unless it is started directly, and does
// the handshake.
func (c *Conn) negotiateTLS(enc *encryptionChoice) outcome {
	direct := c.cfg.opts["sslnegotiation"] == "direct"
	if !direct {
		c.write(binary.BigEndian.AppendUint32([]byte{0, 0, 0, 8}, libpq.NegotiateSSLCode))
		answer, err := c.br.ReadByte()
		if err != nil {
			c.msg.appendRaw(c.readFailure(err))
			return giveUp
		}
		switch answer {
		case 'S':
			// Whatever follows was not encrypted, so somebody may have injected it.
			if c.br.Buffered() > 0 {
				c.msg.appendf("received unencrypted data after SSL response")
				return giveUp
			}
		case 'N':
			if !enc.fail() {
				c.msg.appendf("server does not support SSL, but SSL was required")
				return giveUp
			}
			return connected
		case 'E':
			c.msg.appendf("server sent an error response during SSL exchange")
			return giveUp
		default:
			c.msg.appendf("received invalid response to SSL negotiation: %c", answer)
			return giveUp
		}
	}
	if !c.startTLS(direct) {
		if enc.fail() {
			return reconnect
		}
		return giveUp
	}
	return connected
}

// startSession sends the startup packet, authenticates, and waits for the
// first ReadyForQuery. On success the reader goroutine is running.
func (c *Conn) startSession(ctx context.Context, enc *encryptionChoice, sendAppname *bool) outcome {
	alloc := &blockAllocator{}
	fr := libpq.NewFrameReader(c.br)

	mark := len(c.msg.text)
	done := interruptible(ctx, c.raw.Conn)
	c.write(c.startupPacket(*sendAppname))
	how := c.authenticate(fr, alloc, enc)
	if done() {
		c.msg.text = c.msg.text[:mark]
		return giveUp
	}
	if how != connected {
		return how
	}

	fr.PayloadBuffer = alloc.payload
	c.inbox = newInbox()
	c.batch, c.next, c.readErr = nil, 0, nil
	go readLoop(fr, c.inbox)
	c.status, c.async = StatusOK, asyncBusy

	r, err := c.getResult(ctx)
	switch {
	case err != nil:
		return giveUp
	case r == nil:
		return connected
	case r.Status != FatalError:
		c.msg.appendf("unexpected message from server during startup")
	case *sendAppname && r.Err != nil && r.Err.SQLState == sqlstateAppnameUnknown && c.cfg.applicationName() != "":
		*sendAppname = false
		return reconnect
	}
	c.msg.endWithNewline()
	return giveUp
}

func (cfg *config) applicationName() string {
	if name, ok := cfg.opts["application_name"]; ok {
		return name
	}
	return cfg.opts["fallback_application_name"]
}

// startupPacket is build_startup_packet.
func (c *Conn) startupPacket(sendAppname bool) []byte {
	b := &outBuffer{buf: make([]byte, 4, 256)}
	b.int32(c.protocol)
	add := func(name, value string) {
		if value != "" {
			b.cstring(name)
			b.cstring(value)
		}
	}
	opts := c.cfg.opts
	add("user", opts["user"])
	add("database", opts["dbname"])
	add("replication", opts["replication"])
	add("options", opts["options"])
	if sendAppname {
		add("application_name", c.cfg.applicationName())
	}
	add("client_encoding", c.cfg.encoding)
	for _, e := range [][2]string{{"PGDATESTYLE", "datestyle"}, {"PGTZ", "timezone"}, {"PGGEQO", "geqo"}} {
		if v, ok := os.LookupEnv(e[0]); ok && !strings.EqualFold(v, "default") {
			b.cstring(e[1])
			b.cstring(v)
		}
	}
	b.buf = append(b.buf, 0)
	b.end()
	return b.buf
}

// startupError is an unacceptable message header before authentication is over.
type startupError struct{ msg string }

func (e *startupError) Error() string { return e.msg }

// oldStyleError marks an error message of a server older than protocol 3, or
// from a postmaster that could not fork; its text starts in the length word.
type oldStyleError struct{ length [4]byte }

func (e *oldStyleError) Error() string { return "pre-3.0 error message" }

// startupPayload is the PayloadBuffer before AuthenticationOk. The peer may be
// anything at this point, so the lengths are checked strictly.
func (a *blockAllocator) startupPayload(typ byte, length uint32) ([]byte, error) {
	const maxErrLen = 30000
	bad := length < 8 || length > 2000
	switch typ {
	case libpq.MsgAuthentication:
		if bad {
			return nil, &startupError{"received invalid authentication request"}
		}
	case 'v':
		if bad {
			return nil, &startupError{"received invalid protocol negotiation message"}
		}
	case libpq.MsgErrorResponse:
		if length < 8 || length > maxErrLen {
			e := &oldStyleError{}
			binary.BigEndian.PutUint32(e.length[:], length)
			return nil, e
		}
	}
	return a.alloc(int(length) - 4), nil
}

// authenticate handles everything up to AuthenticationOk
// (CONNECTION_AWAITING_RESPONSE).
func (c *Conn) authenticate(fr *libpq.FrameReader, alloc *blockAllocator, enc *encryptionChoice) outcome {
	fr.PayloadBuffer = alloc.startupPayload
	negotiated := false
	for {
		// Look at the type first: another kind of server may not send a whole header.
		switch typ, err := c.br.Peek(1); {
		case err != nil:
			c.msg.appendRaw(c.readFailure(err))
			return giveUp
		case typ[0] != libpq.MsgAuthentication && typ[0] != libpq.MsgErrorResponse && typ[0] != 'v':
			c.msg.appendf("expected authentication request from server, but received %c", typ[0])
			return giveUp
		}
		f, err := fr.ReadFrame()
		var (
			badHeader *startupError
			oldStyle  *oldStyleError
		)
		switch {
		case errors.As(err, &badHeader):
			c.msg.appendf("%s", badHeader.msg)
			return giveUp
		case errors.As(err, &oldStyle):
			c.oldStyleError(oldStyle)
			return giveUp
		case err != nil:
			c.msg.appendRaw(c.readFailure(err))
			return giveUp
		}

		r := &payloadReader{buf: f.Payload}
		switch f.Type {
		case libpq.MsgErrorResponse:
			c.errorOrNotice(r, true)
			if r.bad {
				c.msg.appendf("received invalid error message")
				return giveUp
			}
			if c.lastSQLState == sqlstateCannotConnectNow {
				return nextHost
			}
			if c.passwordNeeded && c.host.fromFile && c.lastSQLState == sqlstateInvalidPassword {
				c.msg.appendf("password retrieved from file \"%s\"", c.cfg.passfile)
			}
			if enc.fail() {
				return reconnect
			}
			return giveUp
		case 'v':
			if negotiated {
				c.msg.appendf("received duplicate protocol negotiation message")
				return giveUp
			}
			if !c.negotiateProtocol(r) {
				return giveUp
			}
			negotiated = true
		default:
			areq := r.uint32()
			if !c.answerAuth(&c.host, areq, r) {
				return giveUp
			}
			if areq == libpq.AuthenticationOK {
				return connected
			}
		}
	}
}

func (c *Conn) oldStyleError(e *oldStyleError) {
	const maxErrLen = 30000
	text := string(e.length[:])
	if i := strings.IndexByte(text, 0); i >= 0 {
		text = text[:i]
	} else {
		rest, err := io.ReadAll(&untilNUL{r: c.br, left: maxErrLen})
		if err != nil {
			c.msg.appendRaw(c.readFailure(err))
			return
		}
		if len(rest) == maxErrLen {
			c.msg.appendf("received invalid error message")
			return
		}
		text += string(rest)
	}
	c.msg.appendRaw(text)
	c.msg.endWithNewline()
}

// untilNUL reads up to a zero byte, but at most left bytes.
type untilNUL struct {
	r    *bufio.Reader
	left int
}

func (u *untilNUL) Read(p []byte) (int, error) {
	if u.left == 0 || len(p) == 0 {
		return 0, io.EOF
	}
	b, err := u.r.ReadByte()
	switch {
	case err == io.EOF:
		return 0, io.ErrUnexpectedEOF
	case err != nil:
		return 0, err
	case b == 0:
		u.left = 0
		return 0, io.EOF
	}
	u.left--
	p[0] = b
	return 1, nil
}

// negotiateProtocol is pqGetNegotiateProtocolVersion3.
func (c *Conn) negotiateProtocol(r *payloadReader) bool {
	const invalid = "received invalid protocol negotiation message: "
	version, n := r.uint32(), int32(r.uint32())
	reject := ""
	switch {
	case r.bad:
		reject = "message too short"
	case int32(version) > int32(c.protocol):
		reject = "server requested downgrade to a higher-numbered version"
	case int32(version) < int32(protocol30):
		reject = "server requested downgrade to pre-3.0 protocol version"
	case version == protocol31:
		reject = "server requested downgrade to non-existent 3.1 protocol version"
	case n < 0:
		reject = "server reported negative number of unsupported parameters"
	case version == c.protocol && n == 0:
		reject = "server negotiated but asks for no changes"
	case version < c.cfg.minProto:
		c.msg.appendf("server only supports protocol version %d.%d, but \"%s\" was set to %d.%d",
			version>>16, version&0xffff, "min_protocol_version", c.cfg.minProto>>16, c.cfg.minProto&0xffff)
		return false
	case n > 0:
		name := r.cstring()
		switch {
		case r.bad:
			reject = "message too short"
		case !strings.HasPrefix(name, "_pq_."):
			reject = "server reported unsupported parameter name without a \"_pq_.\" prefix (\"" + name + "\")"
		default:
			reject = "server reported an unsupported parameter that was not requested (\"" + name + "\")"
		}
	}
	if reject != "" {
		c.msg.appendf("%s%s", invalid, reject)
		return false
	}
	c.protocol = version
	return true
}

// checkTarget implements target_session_attrs (CONNECTION_CHECK_TARGET).
func (c *Conn) checkTarget(ctx context.Context, target targetType) outcome {
	reject := ""
	switch target {
	case targetReadWrite, targetReadOnly:
		if c.defaultReadOnly == triUnknown || c.inHotStandby == triUnknown {
			value, how := c.ask(ctx, "SHOW transaction_read_only", "SHOW transaction_read_only")
			if how != connected {
				return how
			}
			c.defaultReadOnly = triOf(strings.HasPrefix(value, "on"))
			c.inHotStandby = c.defaultReadOnly
		}
		readOnly := c.defaultReadOnly == triYes || c.inHotStandby == triYes
		if target == targetReadWrite && readOnly {
			reject = "session is read-only"
		} else if target == targetReadOnly && !readOnly {
			reject = "session is not read-only"
		}
	case targetPrimary, targetStandby, targetPreferStandby:
		if c.serverVersion < 90000 {
			c.inHotStandby = triNo
		}
		if c.inHotStandby == triUnknown {
			value, how := c.ask(ctx, "SELECT pg_catalog.pg_is_in_recovery()", "SELECT pg_is_in_recovery()")
			if how != connected {
				return how
			}
			c.inHotStandby = triOf(strings.HasPrefix(value, "t"))
		}
		if target == targetPrimary && c.inHotStandby == triYes {
			reject = "server is in hot standby mode"
		} else if target != targetPrimary && c.inHotStandby == triNo {
			reject = "server is not in hot standby mode"
		}
	}
	if reject == "" {
		return connected
	}
	c.msg.appendf("%s", reject)
	c.sendTerminate()
	return nextHost
}

// ask runs a query that returns one value while connecting.
func (c *Conn) ask(ctx context.Context, sql, shown string) (string, outcome) {
	if err := c.sendSimple(sql); err != nil {
		return "", giveUp
	}
	r, err := c.lastResult(ctx, c.getResult)
	switch {
	case err != nil || c.status != StatusOK:
		return "", giveUp
	case r == nil || r.Status != TuplesOK || r.NumRows() != 1 || len(r.Columns) == 0:
		c.msg.appendf("\"%s\" failed", shown)
		c.sendTerminate()
		return "", nextHost
	}
	return string(r.Value(0, 0)), connected
}

// ---- end of the connection, and failures of the stream ----

// dropConnection is pqDropConnection: it closes the socket, which ends the
// reader goroutine. Input that has been taken from the inbox stays available.
func (c *Conn) dropConnection() {
	c.class, c.query = queryNone, "" // pqFreeCommandQueue
	if !c.open.Swap(false) {
		return
	}
	if c.inbox != nil {
		c.inbox.close()
	}
	if c.tls != nil && !c.writeFailed {
		_ = c.tls.Close() // sends close_notify
	}
	_ = c.raw.Close()
}

// sendTerminate says goodbye. The deadline keeps a peer that does not read from
// blocking us.
func (c *Conn) sendTerminate() {
	if !c.open.Load() || c.writeFailed {
		return
	}
	_ = c.raw.SetWriteDeadline(time.Now().Add(time.Second))
	b := &outBuffer{}
	b.start(libpq.MsgTerminate)
	b.end()
	c.write(b.buf)
}

// Close is PQfinish. It may be called in any state, and more than once.
func (c *Conn) Close() {
	if c.status == StatusOK {
		c.sendTerminate()
	}
	c.dropConnection()
	c.status, c.async = StatusBad, asyncIdle
	c.batch, c.next, c.spare = nil, 0, nil
	c.clearResult()
}

// readFailure returns the message for a failed read, with trailing newline.
func (c *Conn) readFailure(err error) string {
	if c.tls != nil {
		return c.tlsFailure(err)
	}
	return rawFailure(err, "could not receive data from server: ")
}

func (c *Conn) writeFailure(err error) string {
	if c.tls != nil {
		return c.tlsFailure(err)
	}
	return rawFailure(err, "could not send data to server: ")
}

func rawFailure(err error, prefix string) string {
	if connectionReset(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return serverClosedMsg + "\n"
	}
	return prefix + strerror(err) + "\n"
}

func connectionReset(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}

// PeerClosed reports whether the server has closed the connection, without
// reading from it (pgfdw_conn_check with POLLRDHUP). It is true for a connection
// already known to be broken. Input still unread does not hide the closing. It
// may be called from any goroutine.
func (c *Conn) PeerClosed() bool {
	return !c.open.Load() || peerClosed(c.raw.Conn)
}

// ---- cancelling ----

// Cancel asks the server to cancel the command in progress (PQcancelBlocking):
// it opens another connection to the same address, with the same encryption
// settings, and waits until the server has closed it. The command itself then
// ends with an error, or normally if the request came too late; its results
// still have to be collected.
//
// The errors have libpq's messages; "cancel request timed out", the text of
// libpqsrv_cancel, stands for an expired deadline of ctx. If ctx was cancelled
// the error is ctx.Err().
//
// Cancel may be called from any goroutine, also while another one is waiting
// in GetResult.
func (c *Conn) Cancel(ctx context.Context) error {
	if !c.open.Load() {
		return &Error{Msg: "connection not open"}
	}
	if len(c.cancelKey) == 0 {
		return &Error{Msg: "no cancellation key received"}
	}
	cc := &Conn{cfg: c.cfg}
	defer cc.dropConnection()
	how := cc.sendCancel(ctx, c)
	if err := ctx.Err(); err != nil && how != connected {
		if errors.Is(err, context.DeadlineExceeded) {
			return &Error{Msg: "cancel request timed out"}
		}
		return err
	}
	if how != connected {
		return cc.msg.err()
	}
	return nil
}

func (c *Conn) sendCancel(ctx context.Context, orig *Conn) outcome {
	enc := c.cfg.encryption(orig.addr)
	how := reconnect
	for how == reconnect {
		how = c.openStream(ctx, &orig.host, orig.addr, enc)
	}
	if how != connected {
		return how
	}
	defer interruptible(ctx, c.raw.Conn)()

	b := &outBuffer{buf: make([]byte, 4, 64)}
	b.int32(libpq.CancelRequestCode)
	b.int32(uint32(orig.pid))
	b.buf = append(b.buf, orig.cancelKey...)
	b.end()
	c.write(b.buf)

	switch _, err := c.br.ReadByte(); {
	case err == nil:
		c.msg.appendf("unexpected response from server")
		return giveUp
	case errors.Is(err, io.EOF):
		return connected
	default:
		c.msg.appendRaw(c.readFailure(err))
		return giveUp
	}
}
