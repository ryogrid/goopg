package goopgmain

// M0095-0004b1: goopg as the `postgres` executable.
//
// PostgreSQL's client tools start a server through pg_ctl, and pg_ctl execs
// the `postgres` binary that sits beside it (after find_other_exec checked
// `postgres -V`). pg_createsubscriber, the pg_ctl TAP tests and every
// Cluster.pm-driven script rely on that. When goopg is invoked under the
// name `postgres` (a symlink in a tool directory), it answers like
// PostgreSQL's postmaster: `-V`, `--help`, `-C name`, and the postmaster
// command line (postmaster.c's getopt string "B:bC:c:D:d:EeFf:h:ijk:lN:nOPp:r:S:sTt:W:-:"
// for the options goopg can honour), translated into `goopg start`.

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/goopg/goopg/internal/utils/misc"
)

// pgBackendVersion is PG_BACKEND_VERSIONSTR: what `postgres -V` prints and
// pg_ctl / pg_createsubscriber compare against their own version.
func pgBackendVersion() string {
	return "postgres (PostgreSQL) " + pgServerVersion()
}

// pgServerVersion is PG_VERSION, the server_version goopg reports; every
// tool's -V prints it after "<tool> (PostgreSQL) ".
func pgServerVersion() string {
	v := "18.3"
	if r := misc.BuildDefaultRegistry(); r != nil {
		if sv, ok := r.Get("server_version"); ok {
			v = sv.Display()
		}
	}
	return v
}

// invokedAsPostgres reports whether argv[0] names the postgres executable.
func invokedAsPostgres(argv0 string) bool {
	return filepath.Base(argv0) == "postgres"
}

// postgresOptions is the parsed postmaster command line.
type postgresOptions struct {
	dataDir  string
	settings [][2]string // name, value in command-line order (PGC_S_ARGV)
	show     string      // -C name
}

// parsePostgresArgs parses the postmaster options goopg honours. A short
// option takes its value attached (-p5432) or as the next argument, as
// getopt does; --name=value and -c name=value set a GUC, with '-' in the
// name read as '_' (ParseLongOption).
func parsePostgresArgs(args []string) (postgresOptions, error) {
	var o postgresOptions
	set := func(name, value string) {
		o.settings = append(o.settings, [2]string{strings.ReplaceAll(name, "-", "_"), value})
	}
	nameValue := func(arg string) error {
		name, value, ok := strings.Cut(arg, "=")
		if !ok {
			if strings.HasPrefix(arg, "-") {
				return fmt.Errorf("--%s requires a value", arg)
			}
			return fmt.Errorf("-c %s requires a value", arg)
		}
		set(name, value)
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") {
			if err := nameValue(a[2:]); err != nil {
				return o, err
			}
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			return o, fmt.Errorf("invalid command-line argument for server process: %s", a)
		}
		opt, val := a[1], a[2:]
		needsValue := strings.IndexByte("BCcDdfhkNprStW", opt) >= 0
		if needsValue && val == "" {
			if i+1 >= len(args) {
				return o, fmt.Errorf("option requires an argument -- '%c'", opt)
			}
			i++
			val = args[i]
		}
		switch opt {
		case 'D':
			o.dataDir = val
		case 'C':
			o.show = val
		case 'c':
			if err := nameValue(val); err != nil {
				return o, err
			}
		case 'p':
			set("port", val)
		case 'h':
			set("listen_addresses", val)
		case 'k':
			set("unix_socket_directories", val)
		case 'B':
			set("shared_buffers", val)
		case 'N':
			set("max_connections", val)
		case 'F':
			set("fsync", "off")
		case 'i':
			set("listen_addresses", "*")
		case 'S':
			set("work_mem", val)
		case 'd', 'r', 't', 'W', 'f':
			// Debug level, single-user output file, timing and planner
			// switches: accepted and ignored, as goopg has no equivalent.
		default:
			return o, fmt.Errorf("invalid option -- '%c'", opt)
		}
	}
	if o.dataDir == "" {
		if d := os.Getenv("PGDATA"); d != "" {
			o.dataDir = d
		}
	}
	return o, nil
}

// postgresSetting is the effective value of a GUC for this start: the
// command line, then postgresql.auto.conf, then postgresql.conf, then the
// built-in default — the precedence ProcessConfigFile and PGC_S_ARGV give.
func postgresSetting(o postgresOptions, name string) (string, bool) {
	for i := len(o.settings) - 1; i >= 0; i-- {
		if o.settings[i][0] == name {
			return o.settings[i][1], true
		}
	}
	if o.dataDir != "" {
		for _, f := range []string{"postgresql.auto.conf", "postgresql.conf"} {
			entries, err := misc.ParseConfigFile(filepath.Join(o.dataDir, f))
			if err != nil {
				continue
			}
			for i := len(entries) - 1; i >= 0; i-- {
				if entries[i].Name == name {
					return entries[i].Value, true
				}
			}
		}
	}
	// The runtime-computed parameters (data_checksums, wal_segment_size, …)
	// come from the cluster: PostmasterMain reads the control file before it
	// answers -C (xlog.c ReadControlFile sets them), so `postgres -C
	// data_checksums` on an offline cluster reports what pg_checksums last
	// wrote into pg_control. The same setter the server uses at startup
	// fills them in here. M0095-0004l2.
	reg := misc.BuildDefaultRegistry()
	if o.dataDir != "" {
		recordClusterStateGUCs(reg, o.dataDir)
	}
	if v, ok := reg.Get(name); ok {
		return v.Display(), true
	}
	return "", false
}

// postgresListenAddr maps port and listen_addresses onto goopg's single TCP
// listener. "localhost" is the loopback address; "*" every IPv4 address; a
// list uses its first entry (goopg binds one address). An empty list means
// Unix-domain sockets only: the address then carries just the port.
func postgresListenAddr(o postgresOptions) (string, error) {
	port, _ := postgresSetting(o, "port")
	if port == "" {
		port = "5432"
	}
	listen, ok := postgresSetting(o, "listen_addresses")
	if !ok {
		listen = "localhost"
	}
	host := strings.TrimSpace(strings.Split(strings.Trim(listen, "'"), ",")[0])
	switch host {
	case "":
		// Sockets only: goopg start reads listen_addresses = '' and opens
		// no TCP listener; the address only carries the port.
		host = "127.0.0.1"
	case "localhost":
		host = "127.0.0.1"
	case "*":
		host = "0.0.0.0"
	}
	return net.JoinHostPort(host, port), nil
}

// runAsPostgres is goopg's `postgres` entry point.
func runAsPostgres(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 {
		switch args[0] {
		case "-V", "--version":
			fmt.Fprintln(stdout, pgBackendVersion())
			return 0
		case "-?", "--help":
			fmt.Fprintf(stdout, "postgres is the PostgreSQL server (served by goopg).\n\nUsage:\n  postgres [OPTION]...\n")
			return 0
		}
	}
	o, err := parsePostgresArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "postgres: %v\nTry \"postgres --help\" for more information.\n", err)
		return 1
	}
	if o.show != "" {
		// postgres -C: print the parameter's value and exit, without
		// starting a server (pg_ctl reads data_directory this way).
		name := strings.ReplaceAll(o.show, "-", "_")
		if name == "data_directory" {
			if v, ok := postgresSetting(o, name); ok && v != "" {
				fmt.Fprintln(stdout, v)
			} else {
				fmt.Fprintln(stdout, o.dataDir)
			}
			return 0
		}
		v, ok := postgresSetting(o, name)
		if !ok {
			fmt.Fprintf(stderr, "postgres: unrecognized configuration parameter \"%s\"\n", o.show)
			return 1
		}
		fmt.Fprintln(stdout, v)
		return 0
	}
	if o.dataDir == "" {
		fmt.Fprintf(stderr, "postgres does not know where to find the server configuration file.\n"+
			"You must specify the --config-file or -D invocation option or set the PGDATA environment variable.\n")
		return 2
	}
	addr, err := postgresListenAddr(o)
	if err != nil {
		fmt.Fprintf(stderr, "postgres: %v\n", err)
		return 1
	}
	writePostmasterOpts(o.dataDir, args)
	startArgs := []string{"-D", o.dataDir, "-listen", addr}
	for _, kv := range o.settings {
		startArgs = append(startArgs, "-c", kv[0]+"="+kv[1])
	}
	return runStart(startArgs, stdout, stderr)
}

// writePostmasterOpts is postmaster.c's CreateOptsFile: postmaster.opts
// records the executable's full path and its arguments, each in double
// quotes, so `pg_ctl restart` can start the server the same way again and
// `pg_ctl status` can show the command line.
func writePostmasterOpts(dataDir string, args []string) {
	exe := os.Args[0]
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	var b strings.Builder
	b.WriteString(exe)
	for _, a := range args {
		b.WriteString(" \"")
		b.WriteString(a)
		b.WriteString("\"")
	}
	b.WriteString("\n")
	_ = os.WriteFile(filepath.Join(dataDir, "postmaster.opts"), []byte(b.String()), 0o600)
}
