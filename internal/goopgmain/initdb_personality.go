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
	"bytes"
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

// initdbShortOpts is initdb's getopt string (initdb.c main).
const initdbShortOpts = "A:c:dD:E:gkL:nNsST:U:WX:"

// initdbLongOpts is initdb.c's long_options table, in its order (getopt
// lists ambiguous candidates that way): name and whether it takes a value.
var initdbLongOpts = []struct {
	name  string
	value bool
}{
	{"pgdata", true}, {"encoding", true}, {"locale", true}, {"lc-collate", true}, {"lc-ctype", true},
	{"lc-monetary", true}, {"lc-numeric", true}, {"lc-time", true}, {"lc-messages", true}, {"no-locale", false},
	{"text-search-config", true}, {"auth", true}, {"auth-local", true}, {"auth-host", true}, {"pwprompt", false},
	{"pwfile", true}, {"username", true}, {"help", false}, {"version", false}, {"debug", false}, {"show", false},
	{"noclean", false}, {"no-clean", false}, {"nosync", false}, {"no-sync", false}, {"no-instructions", false},
	{"set", true}, {"sync-only", false}, {"waldir", true}, {"wal-segsize", true}, {"data-checksums", false},
	{"allow-group-access", false}, {"discard-caches", false}, {"locale-provider", true}, {"builtin-locale", true},
	{"icu-locale", true}, {"icu-rules", true}, {"sync-method", true}, {"no-data-checksums", false},
	{"no-sync-data-files", false},
}

// checkInitdbOptions walks args as glibc's getopt_long walks initdb's
// options: a long option may be abbreviated to a unique prefix (which is
// expanded here), an unknown or ambiguous one and an unknown short option
// are refused with getopt's own message, prefixed by argv0 as getopt does.
// "--" ends the options. It returns the expanded arguments, or a message.
func checkInitdbOptions(argv0 string, args []string) ([]string, string) {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(out, args[i:]...), ""
		case strings.HasPrefix(a, "--"):
			name, val, hasVal := strings.Cut(a[2:], "=")
			full, takes, exact := "", false, false
			var cands []string
			for _, o := range initdbLongOpts {
				if o.name == name {
					full, takes, exact = o.name, o.value, true
					break
				}
				if strings.HasPrefix(o.name, name) {
					cands = append(cands, o.name)
					full, takes = o.name, o.value
				}
			}
			if !exact {
				switch len(cands) {
				case 0:
					return nil, fmt.Sprintf("%s: unrecognized option '%s'", argv0, a)
				case 1:
				default:
					return nil, fmt.Sprintf("%s: option '--%s' is ambiguous; possibilities: '--%s'", argv0, name, strings.Join(cands, "' '--"))
				}
			}
			if hasVal && !takes {
				return nil, fmt.Sprintf("%s: option '--%s' doesn't allow an argument", argv0, full)
			}
			if hasVal {
				out = append(out, "--"+full+"="+val)
				continue
			}
			out = append(out, "--"+full)
			if takes {
				if i+1 >= len(args) {
					return nil, fmt.Sprintf("%s: option '--%s' requires an argument", argv0, full)
				}
				out = append(out, args[i+1])
				i++
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			out = append(out, a)
			for j := 1; j < len(a); j++ {
				k := strings.IndexByte(initdbShortOpts, a[j])
				if a[j] == ':' || k < 0 {
					return nil, fmt.Sprintf("%s: invalid option -- '%c'", argv0, a[j])
				}
				if k+1 < len(initdbShortOpts) && initdbShortOpts[k+1] == ':' {
					if j == len(a)-1 {
						if i+1 >= len(args) {
							return nil, fmt.Sprintf("%s: option requires an argument -- '%c'", argv0, a[j])
						}
						out = append(out, args[i+1])
						i++
					}
					break // the rest of the cluster is the value
				}
			}
		default:
			out = append(out, a)
		}
	}
	return out, ""
}

// runAsInitdb answers as PostgreSQL's initdb; argv0 is how it was invoked.
func runAsInitdb(argv0 string, args []string, stdout, stderr io.Writer) int {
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
	// getopt_long comes before setup_pgdata (initdb.c main). M0150-0104.
	args, msg := checkInitdbOptions(argv0, args)
	if msg != "" {
		fmt.Fprintf(stderr, "%s\ninitdb: hint: Try \"initdb --help\" for more information.\n", msg)
		return 1
	}
	translated, ok := translateInitdbArgs(args, os.Getenv)
	if !ok {
		// initdb.c setup_pgdata.
		fmt.Fprintf(stderr, "initdb: error: no data directory specified\n"+
			"initdb: hint: You must identify the directory where the data for this database system will reside.  "+
			"Do this with either the invocation option -D or the environment variable PGDATA.\n")
		return 1
	}
	pe := &initdbErrorWriter{w: stderr}
	code := runInit(translated, stdout, pe)
	pe.flush()
	return code
}

// initdbErrorWriter relabels goopg init's error lines as initdb's pg_fatal
// prints them: "goopg init: msg" becomes "initdb: error: msg". Every line
// runInit writes to stderr is an error. M0150-0105.
type initdbErrorWriter struct {
	w       io.Writer
	partial []byte
}

func (e *initdbErrorWriter) Write(p []byte) (int, error) {
	e.partial = append(e.partial, p...)
	for {
		i := bytes.IndexByte(e.partial, '\n')
		if i < 0 {
			return len(p), nil
		}
		if _, err := io.WriteString(e.w, relabelInitdbError(string(e.partial[:i+1]))); err != nil {
			return len(p), err
		}
		e.partial = e.partial[i+1:]
	}
}

func (e *initdbErrorWriter) flush() {
	if len(e.partial) > 0 {
		_, _ = io.WriteString(e.w, relabelInitdbError(string(e.partial)))
		e.partial = nil
	}
}

func relabelInitdbError(line string) string {
	if rest, ok := strings.CutPrefix(line, "goopg init: "); ok {
		return "initdb: error: " + rest
	}
	return line
}
