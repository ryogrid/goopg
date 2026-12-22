package testport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// This file mirrors the PostgreSQL::Test::Utils helpers
// (postgres/src/test/perl/PostgreSQL/Test/Utils.pm) that node-less TAP
// tests such as postgres/src/bin/initdb/t/001_initdb.pl call, as methods on
// pgb001 so each assertion is counted by p.assert in the .pl's order. Every
// helper makes exactly the assertions its Perl sub makes, with the same test
// names.

// tapUtilsDeletedEnv is what Utils.pm's BEGIN block deletes from %ENV
// before any test runs: LANGUAGE, LC_ALL and the libpq/PG environment list
// kept in sync with pg_regress.c. A key the test itself sets with p.setEnv
// is kept (the test assigned it after BEGIN). LC_ALL is re-added by
// commandEnv as C, which is the locale Utils.pm's deletion falls back to
// under LANG=C.
var tapUtilsDeletedEnv = map[string]bool{
	"LANGUAGE":         true,
	"PGCHANNELBINDING": true, "PGCLIENTENCODING": true, "PGCONNECT_TIMEOUT": true,
	"PGDATA": true, "PGDATABASE": true, "PGGSSDELEGATION": true, "PGGSSENCMODE": true,
	"PGGSSLIB": true, "PGHOSTADDR": true, "PGKRBSRVNAME": true, "PGPASSFILE": true,
	"PGPASSWORD": true, "PGREQUIREPEER": true, "PGREQUIRESSL": true, "PGSERVICE": true,
	"PGSERVICEFILE": true, "PGSSLCERT": true, "PGSSLCRL": true, "PGSSLCRLDIR": true,
	"PGSSLKEY": true, "PGSSLMAXPROTOCOLVERSION": true, "PGSSLMINPROTOCOLVERSION": true,
	"PGSSLMODE": true, "PGSSLROOTCERT": true, "PGSSLSNI": true, "PGTARGETSESSIONATTRS": true,
	"PGUSER": true, "PGPORT": true, "PGHOST": true, "PG_COLOR": true,
}

// utilsEnv is the environment a Utils.pm helper's child sees: commandEnv()
// deduplicated (last value wins, as os/exec does), minus the keys Utils.pm
// deletes unless the test set them itself via p.setEnv. It is built
// explicitly so the PATH used to look the program up (utilsLookPath) is the
// very PATH the child gets.
func (p *pgb001) utilsEnv() []string {
	vals := map[string]string{}
	var order []string
	for _, kv := range p.commandEnv() {
		k, v, _ := strings.Cut(kv, "=")
		if _, seen := vals[k]; !seen {
			order = append(order, k)
		}
		vals[k] = v
	}
	env := make([]string, 0, len(order))
	for _, k := range order {
		if _, own := p.env[k]; tapUtilsDeletedEnv[k] && !own {
			continue
		}
		env = append(env, k+"="+vals[k])
	}
	return env
}

// utilsLookPath is IPC::Run's _search_path: a name without a slash is
// searched for in the PATH of env (not this process's PATH), the first
// executable regular file winning. The child is then exec'd with that full
// path as argv[0] (IPC::Run's _exec does `exec { $path } $path, @args`).
func (p *pgb001) utilsLookPath(name string, env []string) string {
	p.t.Helper()
	if strings.Contains(name, "/") {
		return name
	}
	path := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
			return cand
		}
	}
	// IPC::Run croaks "file not found" — the test dies.
	p.t.Fatalf("IPC::Run: file not found: %s (PATH=%s)", name, path)
	return ""
}

// utilsRun is IPC::Run::run $cmd, '>' => \$stdout, '2>' => \$stderr: it
// returns the captured output and run's result, true only when the child
// exited 0.
func (p *pgb001) utilsRun(cmdArgs []string) (stdout, stderr string, result bool) {
	p.t.Helper()
	stdout, stderr, code := p.utilsRunCode(cmdArgs)
	return stdout, stderr, code == 0
}

// utilsRunCode is utilsRun returning the child's exit status instead of
// run's result: -1 when a signal ended it (exec.ExitError.ExitCode).
func (p *pgb001) utilsRunCode(cmdArgs []string) (stdout, stderr string, code int) {
	p.t.Helper()
	env := p.utilsEnv()
	bin := p.utilsLookPath(cmdArgs[0], env)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, cmdArgs[1:]...)
	cmd.Env = env
	var so, se strings.Builder
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	stdout, stderr = so.String(), se.String()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			p.t.Fatalf("IPC::Run %s: %v", strings.Join(cmdArgs, " "), err)
		}
		if ctx.Err() != nil {
			p.t.Fatalf("IPC::Run %s: timed out", strings.Join(cmdArgs, " "))
		}
		if stderr != "" {
			p.t.Logf("%s", stderr)
		}
		return stdout, stderr, ee.ExitCode()
	}
	if stderr != "" {
		p.t.Logf("%s", stderr)
	}
	return stdout, stderr, 0
}

// runLog is Utils.pm run_log(@cmd): note the command, run it (output not
// captured; here it is captured only to log it), pass the result through.
func (p *pgb001) runLog(cmdArgs []string) bool {
	p.t.Helper()
	p.t.Logf("# Running: %s", strings.Join(cmdArgs, " "))
	stdout, _, result := p.utilsRun(cmdArgs)
	if stdout != "" {
		p.t.Logf("%s", stdout)
	}
	return result
}

// commandOK is Utils.pm command_ok(cmd, test_name): one ok().
func (p *pgb001) commandOK(cmdArgs []string, name string) {
	p.t.Helper()
	p.ok(p.runLog(cmdArgs), name)
}

// commandFails is Utils.pm command_fails(cmd, test_name): one ok().
func (p *pgb001) commandFails(cmdArgs []string, name string) {
	p.t.Helper()
	p.ok(!p.runLog(cmdArgs), name)
}

// commandLike is Utils.pm command_like(cmd, expected_stdout, test_name):
// ok(exit 0), is(stderr, ""), like(stdout) — three assertions.
func (p *pgb001) commandLike(cmdArgs []string, pattern, name string) {
	p.t.Helper()
	p.t.Logf("# Running: %s", strings.Join(cmdArgs, " "))
	stdout, stderr, result := p.utilsRun(cmdArgs)
	p.ok(result, name+": exit code 0")
	p.is(stderr, "", name+": no stderr")
	p.like(stdout, pattern, name+": matches")
}

// commandFailsLike is Utils.pm command_fails_like(cmd, expected_stderr,
// test_name): ok(!exit 0), like(stderr) — two assertions.
func (p *pgb001) commandFailsLike(cmdArgs []string, pattern, name string) {
	p.t.Helper()
	p.t.Logf("# Running: %s", strings.Join(cmdArgs, " "))
	_, stderr, result := p.utilsRun(cmdArgs)
	p.ok(!result, name+": exit code not 0")
	p.like(stderr, pattern, name+": matches")
}

// isnt is Test::More isnt() on strings.
func (p *pgb001) isnt(got, dontWant, name string) {
	p.t.Helper()
	p.assert(got != dontWant, name, "got "+got, "expected anything else")
}

// programHelpOK is Utils.pm program_help_ok(cmd): ok(exit 0),
// isnt(stdout, ""), is(stderr, ""), is(#lines longer than 95, 0) — four
// assertions. Perl's length counts the (undecoded) bytes.
func (p *pgb001) programHelpOK(cmd string) {
	p.t.Helper()
	p.t.Logf("# Running: %s --help", cmd)
	stdout, stderr, result := p.utilsRun([]string{cmd, "--help"})
	p.ok(result, cmd+" --help exit code 0")
	p.isnt(stdout, "", cmd+" --help goes to stdout")
	p.is(stderr, "", cmd+" --help nothing to stderr")
	const maxLineLength = 95
	var longLines []string
	for _, l := range perlSplitLines(stdout) {
		if len(l) > maxLineLength {
			longLines = append(longLines, l)
		}
	}
	p.is(fmt.Sprint(len(longLines)), "0", cmd+" --help maximum line length")
	if len(longLines) > 0 {
		p.t.Logf("These lines are too long (>%d):\n%s", maxLineLength, strings.Join(longLines, "\n"))
	}
}

// programVersionOK is Utils.pm program_version_ok(cmd): ok(exit 0),
// isnt(stdout, ""), is(stderr, "") — three assertions.
func (p *pgb001) programVersionOK(cmd string) {
	p.t.Helper()
	p.t.Logf("# Running: %s --version", cmd)
	stdout, stderr, result := p.utilsRun([]string{cmd, "--version"})
	p.ok(result, cmd+" --version exit code 0")
	p.isnt(stdout, "", cmd+" --version goes to stdout")
	p.is(stderr, "", cmd+" --version nothing to stderr")
}

// programOptionsHandlingOK is Utils.pm program_options_handling_ok(cmd):
// ok(!exit 0), isnt(stderr, "") — two assertions.
func (p *pgb001) programOptionsHandlingOK(cmd string) {
	p.t.Helper()
	p.t.Logf("# Running: %s --not-a-valid-option", cmd)
	_, stderr, result := p.utilsRun([]string{cmd, "--not-a-valid-option"})
	p.ok(!result, cmd+" with invalid option nonzero exit code")
	p.isnt(stderr, "", cmd+" with invalid option prints error message")
}

// checkModeRecursive is Utils.pm check_mode_recursive(dir,
// expected_dir_mode, expected_file_mode) with no ignore list: File::Find
// with follow_fast (symlinks such as pg_wal -> an external WAL directory are
// followed and their targets checked), stat() of every entry including dir
// itself, ENOENT tolerated, regular files must have fileMode, directories
// dirMode, and any other file type dies. A mismatch is printed and makes
// the result false, but the walk continues. It makes no assertion itself.
func (p *pgb001) checkModeRecursive(dir string, dirMode, fileMode fs.FileMode) bool {
	p.t.Helper()
	result := true
	var walk func(name string)
	walk = func(name string) {
		st, err := os.Stat(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				p.t.Logf("unable to stat %s: %v", name, err)
				return
			}
			p.t.Fatalf("unable to stat %s: %v", name, err)
		}
		mode := st.Mode().Perm()
		switch {
		case st.Mode().IsRegular():
			if mode != fileMode {
				p.t.Logf("%s mode must be %04o", name, fileMode)
				result = false
			}
		case st.IsDir():
			if mode != dirMode {
				p.t.Logf("%s mode must be %04o", name, dirMode)
				result = false
			}
			entries, err := os.ReadDir(name)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return
				}
				p.t.Fatalf("read dir %s: %v", name, err)
			}
			for _, e := range entries {
				walk(name + "/" + e.Name())
			}
		default:
			p.t.Fatalf("unknown file type for %s", name)
		}
	}
	walk(dir)
	return result
}

// slurpFile is Utils.pm slurp_file(filename): the whole file; a read
// failure croaks.
func (p *pgb001) slurpFile(filename string) string {
	p.t.Helper()
	b, err := os.ReadFile(filename)
	if err != nil {
		p.t.Fatalf("could not read %q: %v", filename, err)
	}
	return string(b)
}

// checkPgConfig is Utils.pm check_pg_config(regexp): run `pg_config
// --includedir` (found on PATH), and count the lines of its pg_config.h that
// match /^$regexp/. Running pg_config unsuccessfully dies.
func (p *pgb001) checkPgConfig(regexp string) int {
	p.t.Helper()
	stdout, stderr, result := p.utilsRun([]string{"pg_config", "--includedir"})
	if !result {
		p.t.Fatalf("could not execute pg_config: %s", stderr)
	}
	stdout = strings.TrimSuffix(stdout, "\n") // chomp
	stdout = strings.TrimSuffix(stdout, "\r")
	f, err := os.Open(stdout + "/pg_config.h")
	if err != nil {
		p.t.Fatalf("%v", err)
	}
	defer f.Close()
	re := perlRE(p.t, "^"+regexp)
	match := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if perlMatch(re, sc.Text()+"\n") {
			match++
		}
	}
	if err := sc.Err(); err != nil {
		p.t.Fatalf("read pg_config.h: %v", err)
	}
	return match
}

// utilsCommandChecksAll is Utils.pm command_checks_all(cmd, expected_ret,
// out, err, test_name) over the Utils environment (Cluster.pm's
// command_checks_all is the same under the node's environment): a child
// ended by a signal dies; then ok(status), one like() per stdout pattern and
// one per stderr pattern, in order. Test names show each pattern as Perl
// stringifies a qr// ("(?^:...)").
func (p *pgb001) utilsCommandChecksAll(cmdArgs []string, expectedRet int, out, errs []string, name string) {
	p.t.Helper()
	p.t.Logf("# Running: %s", strings.Join(cmdArgs, " "))
	stdout, stderr, ret := p.utilsRunCode(cmdArgs)
	if ret < 0 {
		p.t.Fatalf("command exited with signal: %s", strings.Join(cmdArgs, " "))
	}
	p.assert(ret == expectedRet, fmt.Sprintf("%s status (got %d vs expected %d)", name, ret, expectedRet), stderr)
	for _, re := range out {
		p.like(stdout, re, fmt.Sprintf("%s stdout /%s/", name, perlQRString(re)))
	}
	for _, re := range errs {
		p.like(stderr, re, fmt.Sprintf("%s stderr /%s/", name, perlQRString(re)))
	}
}

// perlQRString is how Perl stringifies qr/pattern/flags: "(?^flags:pattern)".
// Flags are written in the Go pattern as a leading inline group, e.g. (?m).
func perlQRString(pattern string) string {
	flags := ""
	if strings.HasPrefix(pattern, "(?") {
		if end := strings.IndexByte(pattern, ')'); end > 2 {
			f := pattern[2:end]
			if strings.Trim(f, "imsx") == "" {
				flags, pattern = f, pattern[end+1:]
			}
		}
	}
	return "(?^" + flags + ":" + pattern + ")"
}

// appendToFile is Utils.pm append_to_file(filename, str): open for append
// (created 0666 & ~umask), write, close; an open failure croaks.
func (p *pgb001) appendToFile(filename, str string) {
	p.t.Helper()
	f, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		p.t.Fatalf("could not write %q: %v", filename, err)
	}
	if _, err := f.WriteString(str); err != nil {
		p.t.Fatalf("write %q: %v", filename, err)
	}
	if err := f.Close(); err != nil {
		p.t.Fatalf("close %q: %v", filename, err)
	}
}
