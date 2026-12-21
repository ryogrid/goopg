package client

import (
	"encoding/base64"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
)

type hostType int

const (
	hostName hostType = iota
	hostAddress
	hostUnixSocket
)

// hostSpec is pg_conn_host.
type hostSpec struct {
	typ      hostType
	host     string
	hostaddr string
	port     string
	password string // from the password file
	fromFile bool
}

// displayPort is the port as messages show it.
func (h *hostSpec) displayPort() string {
	if h.port == "" {
		return defPortStr
	}
	return h.port
}

type targetType int

const (
	targetAny targetType = iota
	targetReadWrite
	targetReadOnly
	targetPrimary
	targetStandby
	targetPreferStandby
	targetPreferStandbyPass2
)

var targetTypes = map[string]targetType{
	"any": targetAny, "read-write": targetReadWrite, "read-only": targetReadOnly,
	"primary": targetPrimary, "standby": targetStandby, "prefer-standby": targetPreferStandby,
}

const (
	protocol30 uint32 = 3 << 16
	protocol31 uint32 = 3<<16 | 1
	protocol32 uint32 = 3<<16 | 2

	protocolLatest = protocol32
)

// config is the validated set of options. It does not change once the
// connection is established, so Cancel can use it from another goroutine.
type config struct {
	opts  optionValues
	hosts []hostSpec
	auth  authPolicy

	target   targetType
	random   bool // load_balance_hosts=random
	minProto uint32
	maxProto uint32
	encoding string // client_encoding with "auto" resolved
	passfile string

	scramCKey, scramSKey []byte // SCRAM keys that replace the password
}

// newConfig is conninfo_array_parse followed by pqConnectOptions2. On failure
// the messages are in msg.
func newConfig(params []KV, msg *errBuf) *config {
	opts, ok := parseParams(params, msg)
	if !ok {
		return nil
	}
	cfg := &config{opts: opts}
	if !cfg.resolveHosts(msg) || !cfg.resolveUser(msg) {
		return nil
	}
	cfg.readPasswords()
	if !cfg.auth.parse(opts["require_auth"], msg) ||
		!cfg.checkEnum("channel_binding", "prefer", msg, "disable", "prefer", "require") ||
		!cfg.checkSSL(msg) ||
		!cfg.checkGSS(msg) ||
		!cfg.checkTarget(msg) ||
		!cfg.checkScramKeys(msg) ||
		!cfg.checkLoadBalance(msg) ||
		!cfg.checkProtocol(msg) {
		return nil
	}
	cfg.encoding = opts["client_encoding"]
	if cfg.encoding == "auto" {
		cfg.encoding = encodingFromLocale()
	}
	return cfg
}

func (cfg *config) resolveHosts(msg *errBuf) bool {
	var addrs, names []string
	n := 1
	if cfg.opts.set("hostaddr") {
		addrs = strings.Split(cfg.opts["hostaddr"], ",")
		n = len(addrs)
	}
	if cfg.opts.set("host") {
		names = strings.Split(cfg.opts["host"], ",")
		if addrs == nil {
			n = len(names)
		} else if len(names) != n {
			msg.appendf("could not match %d host names to %d hostaddr values", len(names), n)
			return false
		}
	}
	cfg.hosts = make([]hostSpec, n)
	for i := range cfg.hosts {
		h := &cfg.hosts[i]
		if addrs != nil {
			h.hostaddr = addrs[i]
		}
		if names != nil {
			h.host = names[i]
		}
		switch {
		case h.hostaddr != "":
			h.typ = hostAddress
		case h.host == "":
			h.host, h.typ = defaultSocketDir, hostUnixSocket
		case isUnixSocketPath(h.host):
			h.typ = hostUnixSocket
		}
	}
	if cfg.opts.set("port") {
		ports := strings.Split(cfg.opts["port"], ",")
		if len(ports) != 1 && len(ports) != n {
			msg.appendf("could not match %d port numbers to %d hosts", len(ports), n)
			return false
		}
		for i := range cfg.hosts {
			cfg.hosts[i].port = ports[i%len(ports)]
		}
	}
	return true
}

func (cfg *config) resolveUser(msg *errBuf) bool {
	if !cfg.opts.set("user") {
		name, errText := osUserName(os.Geteuid())
		if errText != "" {
			msg.appendf("%s", errText)
			return false
		}
		cfg.opts["user"] = name
	}
	if !cfg.opts.set("dbname") {
		cfg.opts["dbname"] = cfg.opts["user"]
	}
	return true
}

func (cfg *config) readPasswords() {
	if cfg.opts.set("password") {
		return
	}
	cfg.passfile = cfg.opts["passfile"]
	if cfg.passfile == "" {
		home, ok := homeDirectory()
		if !ok {
			return
		}
		cfg.passfile = home + "/.pgpass"
	}
	for i := range cfg.hosts {
		h := &cfg.hosts[i]
		name := h.host
		if name == "" {
			name = h.hostaddr
		}
		h.password, h.fromFile = passwordFromFile(name, h.port, cfg.opts["dbname"], cfg.opts["user"], cfg.passfile)
	}
}

// password returns the password for a host: from the password file if one was
// looked up, else the option.
func (cfg *config) password(h *hostSpec) string {
	if h.fromFile {
		return h.password
	}
	return cfg.opts["password"]
}

// dropPasswords removes what only authentication needs.
func (cfg *config) dropPasswords() {
	for _, kw := range []string{"password", "scram_client_key", "scram_server_key"} {
		delete(cfg.opts, kw)
	}
	for i := range cfg.hosts {
		cfg.hosts[i].password = ""
	}
	cfg.scramCKey, cfg.scramSKey = nil, nil
}

// checkEnum validates an option with a fixed set of values and applies def if
// the option is absent.
func (cfg *config) checkEnum(keyword, def string, msg *errBuf, allowed ...string) bool {
	v, ok := cfg.opts[keyword]
	if !ok {
		cfg.opts[keyword] = def
		return true
	}
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	msg.appendf("invalid %s value: \"%s\"", keyword, v)
	return false
}

func (cfg *config) checkSSL(msg *errBuf) bool {
	if !cfg.checkEnum("sslmode", "prefer", msg, "disable", "allow", "prefer", "require", "verify-ca", "verify-full") ||
		!cfg.checkEnum("sslnegotiation", "postgres", msg, "postgres", "direct") {
		return false
	}
	mode := cfg.opts["sslmode"]
	if cfg.opts["sslnegotiation"] == "direct" && mode[0] != 'r' && mode[0] != 'v' {
		msg.appendf("weak sslmode \"%s\" may not be used with sslnegotiation=direct (use \"require\", \"verify-ca\", or \"verify-full\")", mode)
		return false
	}
	if cfg.opts["sslrootcert"] == "system" && mode != "verify-full" {
		msg.appendf("weak sslmode \"%s\" may not be used with sslrootcert=system (use \"verify-full\")", mode)
		return false
	}
	for _, kw := range []string{"ssl_min_protocol_version", "ssl_max_protocol_version"} {
		if v := cfg.opts[kw]; v != "" && tlsVersion(v) == 0 {
			msg.appendf("invalid \"%s\" value: \"%s\"", kw, v)
			return false
		}
	}
	lo, hi := tlsVersion(cfg.opts["ssl_min_protocol_version"]), tlsVersion(cfg.opts["ssl_max_protocol_version"])
	if lo != 0 && hi != 0 && lo > hi {
		msg.appendf("invalid SSL protocol version range")
		return false
	}
	return cfg.checkEnum("sslcertmode", "allow", msg, "disable", "allow", "require")
}

func (cfg *config) checkGSS(msg *errBuf) bool {
	if !cfg.checkEnum("gssencmode", "disable", msg, "disable", "prefer", "require") {
		return false
	}
	if cfg.opts["gssencmode"] == "require" {
		msg.appendf("gssencmode value \"%s\" invalid when GSSAPI support is not compiled in", "require")
		return false
	}
	return true
}

func (cfg *config) checkTarget(msg *errBuf) bool {
	v, ok := cfg.opts["target_session_attrs"]
	if !ok {
		return true
	}
	if cfg.target, ok = targetTypes[v]; !ok {
		msg.appendf("invalid %s value: \"%s\"", "target_session_attrs", v)
	}
	return ok
}

func (cfg *config) checkScramKeys(msg *errBuf) bool {
	for _, k := range []struct {
		keyword, name string
		dst           *[]byte
	}{{"scram_client_key", "client", &cfg.scramCKey}, {"scram_server_key", "server", &cfg.scramSKey}} {
		v, ok := cfg.opts[k.keyword]
		if !ok {
			continue
		}
		key, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			msg.appendf("invalid SCRAM %s key", k.name)
			return false
		}
		if len(key) != scramKeyLen {
			msg.appendf("invalid SCRAM %s key length: %d", k.name, len(key))
			return false
		}
		*k.dst = key
	}
	return true
}

func (cfg *config) checkLoadBalance(msg *errBuf) bool {
	if !cfg.checkEnum("load_balance_hosts", "disable", msg, "disable", "random") {
		return false
	}
	cfg.random = cfg.opts["load_balance_hosts"] == "random"
	if cfg.random {
		rand.Shuffle(len(cfg.hosts), func(i, j int) { cfg.hosts[i], cfg.hosts[j] = cfg.hosts[j], cfg.hosts[i] })
	}
	return true
}

func (cfg *config) checkProtocol(msg *errBuf) bool {
	versions := map[string]uint32{"latest": protocolLatest, "3.0": protocol30, "3.2": protocol32}
	parse := func(keyword string, def uint32) (uint32, bool) {
		s, ok := cfg.opts[keyword]
		if !ok {
			return def, true
		}
		v, ok := versions[s]
		if !ok {
			msg.appendf("invalid %s value: \"%s\"", keyword, s)
		}
		return v, ok
	}
	var ok bool
	if cfg.minProto, ok = parse("min_protocol_version", protocol30); !ok {
		return false
	}
	// 3.0 stays the default because old servers and poolers reject newer versions.
	def := protocol30
	if cfg.minProto > protocol30 {
		def = protocolLatest
	}
	if cfg.maxProto, ok = parse("max_protocol_version", def); !ok {
		return false
	}
	if cfg.minProto > cfg.maxProto {
		msg.appendf("\"%s\" is greater than \"%s\"", "min_protocol_version", "max_protocol_version")
		return false
	}
	return true
}

// parseIntParam is pqParseIntParam: strtol with trailing white space allowed.
func parseIntParam(value, keyword string, msg *errBuf) (int, bool) {
	const space = " \t\n\v\f\r"
	n, err := strconv.ParseInt(strings.Trim(value, space), 10, 32)
	if err != nil {
		msg.appendf("invalid integer value \"%s\" for connection option \"%s\"", value, keyword)
		return 0, false
	}
	return int(n), true
}

// encodingFromLocale resolves client_encoding=auto from the environment, as
// pg_get_encoding_from_locale does for the common code sets.
func encodingFromLocale() string {
	var loc string
	for _, name := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if loc = os.Getenv(name); loc != "" {
			break
		}
	}
	_, codeset, _ := strings.Cut(loc, ".")
	codeset, _, _ = strings.Cut(codeset, "@")
	switch strings.ToUpper(strings.ReplaceAll(codeset, "-", "")) {
	case "UTF8":
		return "UTF8"
	case "EUCJP":
		return "EUC_JP"
	case "EUCKR":
		return "EUC_KR"
	case "EUCCN", "GB2312":
		return "EUC_CN"
	case "EUCTW":
		return "EUC_TW"
	case "ISO88591":
		return "LATIN1"
	case "ISO88592":
		return "LATIN2"
	case "ISO885915":
		return "LATIN9"
	case "KOI8R":
		return "KOI8R"
	case "CP1251":
		return "WIN1251"
	case "CP1252":
		return "WIN1252"
	}
	return "SQL_ASCII"
}
