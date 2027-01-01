package goopgmain

// M0095-0004f1: goopg as the `initdb` executable.
//
// `pg_ctl initdb` (and other PostgreSQL tools) run the `initdb` that sits
// beside them after find_other_exec has checked `initdb -V` against their
// own version. When goopg is invoked under the name `initdb` it answers like
// initdb: `-V`, `--help`, and the initdb command line — goopg init already
// takes initdb's option set, so the personality only adds initdb's own
// spellings (--pgdata, the positional data directory, PGDATA) before
// handing over to `goopg init`.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// invokedAsInitdb reports whether argv[0] names the initdb executable.
func invokedAsInitdb(argv0 string) bool {
	return filepath.Base(argv0) == "initdb"
}

// initdbValuedShort / initdbValuedLong are initdb's options that take a value
// (initdb.c long_options with required_argument, and its getopt string).
var initdbValuedShort = map[string]bool{"A": true, "c": true, "D": true, "E": true, "L": true, "T": true, "U": true, "X": true}

var initdbValuedLong = map[string]bool{
	"auth": true, "auth-host": true, "auth-local": true, "encoding": true, "locale": true,
	"lc-collate": true, "lc-ctype": true, "lc-messages": true, "lc-monetary": true, "lc-numeric": true,
	"lc-time": true, "pgdata": true, "pwfile": true, "text-search-config": true, "username": true,
	"waldir": true, "wal-segsize": true, "set": true, "sync-method": true, "icu-locale": true,
	"icu-rules": true, "locale-provider": true, "builtin-locale": true,
}

// translateInitdbArgs rewrites an initdb command line into goopg init's:
// --pgdata[=]X becomes -D X, a non-option argument is the data directory
// (initdb takes it positionally), and PGDATA supplies it when neither is
// given. It reports false when no data directory is named at all.
func translateInitdbArgs(args []string, getenv func(string) string) ([]string, bool) {
	var out []string
	haveDir := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--pgdata" || a == "-D":
			if i+1 < len(args) {
				out = append(out, "-D", args[i+1])
				i++
				haveDir = true
			} else {
				out = append(out, a)
			}
		case strings.HasPrefix(a, "--pgdata="):
			out = append(out, "-D", strings.TrimPrefix(a, "--pgdata="))
			haveDir = true
		case strings.HasPrefix(a, "-D") && len(a) > 2:
			out = append(out, "-D", a[2:])
			haveDir = true
		case strings.HasPrefix(a, "--"):
			out = append(out, a)
			name := strings.TrimPrefix(a, "--")
			if !strings.Contains(name, "=") && initdbValuedLong[name] && i+1 < len(args) {
				out = append(out, args[i+1])
				i++
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			out = append(out, a)
			if len(a) == 2 && initdbValuedShort[a[1:]] && i+1 < len(args) {
				out = append(out, args[i+1])
				i++
			}
		default:
			// initdb [OPTION]... [DATADIR]
			out = append(out, "-D", a)
			haveDir = true
		}
	}
	if !haveDir {
		if d := getenv("PGDATA"); d != "" {
			out = append([]string{"-D", d}, out...)
			haveDir = true
		}
	}
	return out, haveDir
}

// runAsInitdb answers as PostgreSQL's initdb.
func runAsInitdb(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 {
		switch args[0] {
		case "-V", "--version":
			fmt.Fprintln(stdout, "initdb (PostgreSQL) "+pgServerVersion())
			return 0
		case "-?", "--help":
			fmt.Fprintf(stdout, "initdb initializes a PostgreSQL database cluster (served by goopg).\n\nUsage:\n  initdb [OPTION]... [DATADIR]\n")
			return 0
		}
	}
	translated, ok := translateInitdbArgs(args, os.Getenv)
	if !ok {
		// initdb.c setup_pgdata.
		fmt.Fprintf(stderr, "initdb: error: no data directory specified\n"+
			"initdb: hint: You must identify the directory where the data for this database system will reside.  "+
			"Do this with either the invocation option -D or the environment variable PGDATA.\n")
		return 1
	}
	return runInit(translated, stdout, stderr)
}
