package client

import (
	"bufio"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
)

const (
	defPort     = 5432
	defPortStr  = "5432"
	defaultHost = "localhost"

	// defaultSocketDir is DEFAULT_PGSOCKET_DIR (pg_config_manual.h).
	defaultSocketDir = "/tmp"
	// defaultSysconfDir is SYSCONFDIR of a build with the default prefix.
	defaultSysconfDir = "/usr/local/pgsql/etc"

	maxPgPath = 1024 // MAXPGPATH
)

// Option is one connection option, as PQconninfoOption.
type Option struct {
	Keyword     string
	EnvVar      string // "" when the option has no environment variable
	Compiled    string // compiled-in default, valid when HasCompiled
	HasCompiled bool
	Label       string
	DispChar    string // "" normal, "*" password-like, "D" debug (hidden by option.c)
	DispSize    int

	// Val is the current default as ConnDefaults found it; nil when there is none.
	Val *string
}

// conninfoOptions is PQconninfoOptions[] of fe-connect.c for a build with SSL
// and without GSSAPI. TestOptionTableMatchesUpstream compares it with the C source.
var conninfoOptions = []Option{
	{Keyword: "service", EnvVar: "PGSERVICE", Label: "Database-Service", DispSize: 20},
	{Keyword: "user", EnvVar: "PGUSER", Label: "Database-User", DispSize: 20},
	{Keyword: "password", EnvVar: "PGPASSWORD", Label: "Database-Password", DispChar: "*", DispSize: 20},
	{Keyword: "passfile", EnvVar: "PGPASSFILE", Label: "Database-Password-File", DispSize: 64},
	{Keyword: "channel_binding", EnvVar: "PGCHANNELBINDING", Compiled: "prefer", HasCompiled: true, Label: "Channel-Binding", DispSize: 8},
	{Keyword: "connect_timeout", EnvVar: "PGCONNECT_TIMEOUT", Label: "Connect-timeout", DispSize: 10},
	{Keyword: "dbname", EnvVar: "PGDATABASE", Label: "Database-Name", DispSize: 20},
	{Keyword: "host", EnvVar: "PGHOST", Label: "Database-Host", DispSize: 40},
	{Keyword: "hostaddr", EnvVar: "PGHOSTADDR", Label: "Database-Host-IP-Address", DispSize: 45},
	{Keyword: "port", EnvVar: "PGPORT", Compiled: defPortStr, HasCompiled: true, Label: "Database-Port", DispSize: 6},
	{Keyword: "client_encoding", EnvVar: "PGCLIENTENCODING", Label: "Client-Encoding", DispSize: 10},
	{Keyword: "options", EnvVar: "PGOPTIONS", Compiled: "", HasCompiled: true, Label: "Backend-Options", DispSize: 40},
	{Keyword: "application_name", EnvVar: "PGAPPNAME", Label: "Application-Name", DispSize: 64},
	{Keyword: "fallback_application_name", Label: "Fallback-Application-Name", DispSize: 64},
	{Keyword: "keepalives", Label: "TCP-Keepalives", DispSize: 1},
	{Keyword: "keepalives_idle", Label: "TCP-Keepalives-Idle", DispSize: 10},
	{Keyword: "keepalives_interval", Label: "TCP-Keepalives-Interval", DispSize: 10},
	{Keyword: "keepalives_count", Label: "TCP-Keepalives-Count", DispSize: 10},
	{Keyword: "tcp_user_timeout", Label: "TCP-User-Timeout", DispSize: 10},
	{Keyword: "sslmode", EnvVar: "PGSSLMODE", Compiled: "prefer", HasCompiled: true, Label: "SSL-Mode", DispSize: 12},
	{Keyword: "sslnegotiation", EnvVar: "PGSSLNEGOTIATION", Compiled: "postgres", HasCompiled: true, Label: "SSL-Negotiation", DispSize: 9},
	{Keyword: "sslcompression", EnvVar: "PGSSLCOMPRESSION", Compiled: "0", HasCompiled: true, Label: "SSL-Compression", DispSize: 1},
	{Keyword: "sslcert", EnvVar: "PGSSLCERT", Label: "SSL-Client-Cert", DispSize: 64},
	{Keyword: "sslkey", EnvVar: "PGSSLKEY", Label: "SSL-Client-Key", DispSize: 64},
	{Keyword: "sslcertmode", EnvVar: "PGSSLCERTMODE", Label: "SSL-Client-Cert-Mode", DispSize: 8},
	{Keyword: "sslpassword", Label: "SSL-Client-Key-Password", DispChar: "*", DispSize: 20},
	{Keyword: "sslrootcert", EnvVar: "PGSSLROOTCERT", Label: "SSL-Root-Certificate", DispSize: 64},
	{Keyword: "sslcrl", EnvVar: "PGSSLCRL", Label: "SSL-Revocation-List", DispSize: 64},
	{Keyword: "sslcrldir", EnvVar: "PGSSLCRLDIR", Label: "SSL-Revocation-List-Dir", DispSize: 64},
	{Keyword: "sslsni", EnvVar: "PGSSLSNI", Compiled: "1", HasCompiled: true, Label: "SSL-SNI", DispSize: 1},
	{Keyword: "requirepeer", EnvVar: "PGREQUIREPEER", Label: "Require-Peer", DispSize: 10},
	{Keyword: "require_auth", EnvVar: "PGREQUIREAUTH", Label: "Require-Auth", DispSize: 14},
	{Keyword: "min_protocol_version", EnvVar: "PGMINPROTOCOLVERSION", Label: "Min-Protocol-Version", DispSize: 6},
	{Keyword: "max_protocol_version", EnvVar: "PGMAXPROTOCOLVERSION", Label: "Max-Protocol-Version", DispSize: 6},
	{Keyword: "ssl_min_protocol_version", EnvVar: "PGSSLMINPROTOCOLVERSION", Compiled: "TLSv1.2", HasCompiled: true, Label: "SSL-Minimum-Protocol-Version", DispSize: 8},
	{Keyword: "ssl_max_protocol_version", EnvVar: "PGSSLMAXPROTOCOLVERSION", Label: "SSL-Maximum-Protocol-Version", DispSize: 8},
	{Keyword: "gssencmode", EnvVar: "PGGSSENCMODE", Compiled: "disable", HasCompiled: true, Label: "GSSENC-Mode", DispSize: 8},
	{Keyword: "krbsrvname", EnvVar: "PGKRBSRVNAME", Compiled: "postgres", HasCompiled: true, Label: "Kerberos-service-name", DispSize: 20},
	{Keyword: "gsslib", EnvVar: "PGGSSLIB", Label: "GSS-library", DispSize: 7},
	{Keyword: "gssdelegation", EnvVar: "PGGSSDELEGATION", Compiled: "0", HasCompiled: true, Label: "GSS-delegation", DispSize: 1},
	{Keyword: "replication", Label: "Replication", DispChar: "D", DispSize: 5},
	{Keyword: "target_session_attrs", EnvVar: "PGTARGETSESSIONATTRS", Compiled: "any", HasCompiled: true, Label: "Target-Session-Attrs", DispSize: 15},
	{Keyword: "load_balance_hosts", EnvVar: "PGLOADBALANCEHOSTS", Compiled: "disable", HasCompiled: true, Label: "Load-Balance-Hosts", DispSize: 8},
	{Keyword: "scram_client_key", Label: "SCRAM-Client-Key", DispChar: "D", DispSize: 64},
	{Keyword: "scram_server_key", Label: "SCRAM-Server-Key", DispChar: "D", DispSize: 64},
	{Keyword: "oauth_issuer", Label: "OAuth-Issuer", DispSize: 40},
	{Keyword: "oauth_client_id", Label: "OAuth-Client-ID", DispSize: 40},
	{Keyword: "oauth_client_secret", Label: "OAuth-Client-Secret", DispChar: "*", DispSize: 40},
	{Keyword: "oauth_scope", Label: "OAuth-Scope", DispSize: 15},
	{Keyword: "sslkeylogfile", Label: "SSL-Key-Log-File", DispChar: "D", DispSize: 64},
}

// KV is one connection parameter. A keyword may be repeated; the last
// non-empty value wins, and empty values are ignored (conninfo_array_parse).
type KV struct {
	Key   string
	Value string
}

// String hides secret values, so that a parameter list can be printed.
func (kv KV) String() string {
	if o := findOption(kv.Key); o == nil || o.DispChar == "" {
		return kv.Key + "=" + kv.Value
	}
	return kv.Key + "=********"
}

// GoString is String for the %#v verb.
func (kv KV) GoString() string { return kv.String() }

func findOption(keyword string) *Option {
	for i := range conninfoOptions {
		if conninfoOptions[i].Keyword == keyword {
			return &conninfoOptions[i]
		}
	}
	return nil
}

// ConnDefaults is PQconndefaults: every known option with the default it has in
// this process (service file, environment, compiled-in value). Problems with
// the service file are ignored, as upstream does.
func ConnDefaults() []Option {
	vals := optionValues{}
	_ = vals.addDefaults(nil)
	out := make([]Option, len(conninfoOptions))
	copy(out, conninfoOptions)
	for i := range out {
		if v, ok := vals[out[i].Keyword]; ok {
			out[i].Val = &v
		}
	}
	return out
}

// optionValues holds the merged option values; an absent key is C's NULL.
type optionValues map[string]string

// set reports a value that is present and not empty.
func (v optionValues) set(keyword string) bool { return v[keyword] != "" }

// parseParams is conninfo_array_parse with use_defaults and without expand_dbname.
func parseParams(params []KV, msg *errBuf) (optionValues, bool) {
	vals := optionValues{}
	for _, kv := range params {
		if kv.Value == "" {
			continue
		}
		if findOption(kv.Key) == nil {
			msg.appendf("invalid connection option \"%s\"", kv.Key)
			return nil, false
		}
		// C strings cannot contain NUL; accepting one here would let a value
		// smuggle further settings into the startup packet.
		if strings.IndexByte(kv.Value, 0) >= 0 {
			msg.appendf("connection option \"%s\" contains a null byte", kv.Key)
			return nil, false
		}
		vals[kv.Key] = kv.Value
	}
	if !vals.addDefaults(msg) {
		return nil, false
	}
	return vals, true
}

// addDefaults is conninfo_add_defaults. A nil msg ignores errors.
func (v optionValues) addDefaults(msg *errBuf) bool {
	var scratch errBuf
	if msg == nil {
		v.parseServiceInfo(&scratch)
	} else if !v.parseServiceInfo(msg) {
		return false
	}

	sslmodeDefaulted := false
	for i := range conninfoOptions {
		o := &conninfoOptions[i]
		if _, ok := v[o.Keyword]; ok {
			continue
		}
		if o.EnvVar != "" {
			if env, ok := os.LookupEnv(o.EnvVar); ok {
				v[o.Keyword] = env
				continue
			}
		}
		if o.Keyword == "sslmode" {
			if strings.HasPrefix(os.Getenv("PGREQUIRESSL"), "1") {
				v[o.Keyword] = "require"
				continue
			}
			sslmodeDefaulted = true
		}
		if o.HasCompiled {
			v[o.Keyword] = o.Compiled
			continue
		}
		if o.Keyword == "user" {
			if name, err := osUserName(os.Geteuid()); err == "" {
				v[o.Keyword] = name
			}
		}
	}

	// sslrootcert=system makes no sense with less than verify-full.
	if sslmodeDefaulted && v["sslrootcert"] == "system" {
		v["sslmode"] = "verify-full"
	}
	return true
}

// osUserName is pg_fe_getusername; errText is libpq's message on failure.
func osUserName(uid int) (name, errText string) {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		if _, unknown := err.(user.UnknownUserIdError); unknown {
			return "", fmt.Sprintf("local user with ID %d does not exist", uid)
		}
		return "", fmt.Sprintf("could not look up local user ID %d: %v", uid, err)
	}
	return u.Username, ""
}

// homeDirectory is pqGetHomeDirectory.
func homeDirectory() (string, bool) {
	if home := os.Getenv("HOME"); home != "" {
		return home, true
	}
	u, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil {
		return "", false
	}
	return u.HomeDir, true
}

// parseServiceInfo fills unset options from the service file (parseServiceInfo).
func (v optionValues) parseServiceInfo(msg *errBuf) bool {
	service, ok := v["service"]
	if !ok {
		service, ok = os.LookupEnv("PGSERVICE")
	}
	if !ok {
		return true
	}

	found := false
	if file, given := os.LookupEnv("PGSERVICEFILE"); given {
		if found, ok = v.parseServiceFile(file, service, msg); found || !ok {
			return ok
		}
	} else if home, have := homeDirectory(); have {
		file = home + "/.pg_service.conf"
		if _, err := os.Stat(file); err == nil {
			if found, ok = v.parseServiceFile(file, service, msg); found || !ok {
				return ok
			}
		}
	}

	dir, given := os.LookupEnv("PGSYSCONFDIR")
	if !given {
		dir = defaultSysconfDir
	}
	file := dir + "/pg_service.conf"
	if _, err := os.Stat(file); err == nil {
		if found, ok = v.parseServiceFile(file, service, msg); !ok {
			return false
		}
	}
	if !found {
		msg.appendf("definition of service \"%s\" not found", service)
		return false
	}
	return true
}

// parseServiceFile is parseServiceFile of fe-connect.c, without the LDAP lookup
// that only an LDAP-enabled libpq has.
func (v optionValues) parseServiceFile(file, service string, msg *errBuf) (found, ok bool) {
	f, err := os.Open(file)
	if err != nil {
		msg.appendf("service file \"%s\" not found", file)
		return false, false
	}
	defer f.Close()

	const bufSize = 1024
	r := bufio.NewReader(f)
	for linenr := 1; ; linenr++ {
		line, rerr := r.ReadString('\n')
		if line == "" && rerr != nil {
			return found, true
		}
		if len(line) >= bufSize-1 {
			msg.appendf("line %d too long in service file \"%s\"", linenr, file)
			return found, false
		}
		line = strings.Trim(line, " \t\n\v\f\r")
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] == '[' {
			if found {
				return found, true
			}
			found = strings.HasPrefix(line[1:], service+"]")
			continue
		}
		if !found {
			continue
		}
		key, val, hasEq := strings.Cut(line, "=")
		if !hasEq {
			msg.appendf("syntax error in service file \"%s\", line %d", file, linenr)
			return found, false
		}
		if key == "service" {
			msg.appendf("nested service specifications not supported in service file \"%s\", line %d", file, linenr)
			return found, false
		}
		if findOption(key) == nil {
			msg.appendf("syntax error in service file \"%s\", line %d", file, linenr)
			return found, false
		}
		if _, set := v[key]; !set {
			v[key] = val
		}
	}
}

func isUnixSocketPath(host string) bool {
	return strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@")
}

// passwordFromFile looks a password up in a .pgpass file (passwordFromFile).
func passwordFromFile(host, port, dbname, username, file string) (string, bool) {
	if dbname == "" || username == "" {
		return "", false
	}
	if host == "" || host == defaultSocketDir {
		host = defaultHost
	}
	if port == "" {
		port = defPortStr
	}

	f, err := os.Open(file)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false
	}
	// Like upstream these warnings go to the process's stderr, that is, the server log.
	if !st.Mode().IsRegular() {
		fmt.Fprintf(os.Stderr, "WARNING: password file \"%s\" is not a plain file\n", file)
		return "", false
	}
	if st.Mode().Perm()&0o077 != 0 {
		fmt.Fprintf(os.Stderr, "WARNING: password file \"%s\" has group or world access; permissions should be u=rw (0600) or less\n", file)
		return "", false
	}

	r := bufio.NewReader(f)
	for {
		line, rerr := r.ReadString('\n')
		if line != "" && line[0] != '#' {
			rest, ok := strings.TrimRight(line, "\r\n"), true
			for _, token := range []string{host, port, dbname, username} {
				if rest, ok = matchPassField(rest, token); !ok {
					break
				}
			}
			if ok {
				return unescapePassword(rest), true
			}
		}
		if rerr != nil {
			return "", false
		}
	}
}

// matchPassField is pwdfMatchesString: it matches one ':'-terminated field with
// backslash escapes and returns what follows it.
func matchPassField(buf, token string) (rest string, ok bool) {
	if strings.HasPrefix(buf, "*:") {
		return buf[2:], true
	}
	i, j := 0, 0
	for i < len(buf) {
		escaped := false
		if buf[i] == '\\' {
			i++
			escaped = true
			if i == len(buf) {
				return "", false
			}
		}
		if buf[i] == ':' && j == len(token) && !escaped {
			return buf[i+1:], true
		}
		if j == len(token) || buf[i] != token[j] {
			return "", false
		}
		i++
		j++
	}
	return "", false
}

func unescapePassword(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && s[i] != ':'; i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// homeFile returns ~/.postgresql/name.
func homeFile(name string) (string, bool) {
	home, ok := homeDirectory()
	if !ok {
		return "", false
	}
	return home + "/.postgresql/" + name, true
}
