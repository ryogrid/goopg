package testport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgb001 is the Go mirror of what postgres/src/bin/pgbench/t/
// 001_pgbench_with_server.pl gets from PostgreSQL::Test::Cluster,
// PostgreSQL::Test::Utils and Test::More, so the transcription in
// pgbench_001_with_server_test.go can follow the .pl line by line:
//
//   - pgbench is Cluster.pm pgbench(): opts split on whitespace, the script
//     files written under the node's basedir (an "@weight" suffix is kept in
//     the --file argument and dropped from the file name), then
//     command_checks_all: one status assertion and one like() per stdout and
//     stderr pattern, in order.
//   - ok / is / like / unlike are Test::More's, counted, so the port can check
//     it made exactly as many assertions as the .pl (469).
//   - todoStart / todoEnd are Test::More's todo_start / todo_end: an
//     assertion inside reports but never fails the test.
//
// Patterns are written in Perl syntax and compiled by perlRE (see there for
// the two Perl semantics RE2 lacks).
type pgb001 struct {
	t       *testing.T
	repo    string
	node    *tapnode.Node
	basedir string // Cluster.pm $node->basedir: script files, tablespace, logs
	env     map[string]string

	passed, seen, todoPassed int
	todo                     string
}

func (p *pgb001) assert(cond bool, name string, detail ...string) {
	p.t.Helper()
	p.seen++
	switch {
	case p.todo != "":
		if cond {
			p.todoPassed++
		}
		p.t.Logf("%s %d - %s # TODO %s", map[bool]string{true: "ok", false: "not ok"}[cond], p.seen, name, p.todo)
	case cond:
		p.passed++
	default:
		p.t.Errorf("not ok %d - %s %q", p.seen, name, detail)
	}
}

// ok is Test::More ok().
func (p *pgb001) ok(cond bool, name string) {
	p.t.Helper()
	p.assert(cond, name)
}

// is is Test::More is() on strings.
func (p *pgb001) is(got, want, name string) {
	p.t.Helper()
	p.assert(got == want, name, "got "+got, "want "+want)
}

// like is Test::More like().
func (p *pgb001) like(s, pattern, name string) {
	p.t.Helper()
	p.assert(perlLike(p.t, pattern, s), name, "pattern "+pattern, s)
}

// unlike is Test::More unlike().
func (p *pgb001) unlike(s, pattern, name string) {
	p.t.Helper()
	p.assert(!perlLike(p.t, pattern, s), name, "pattern "+pattern, s)
}

func (p *pgb001) todoStart(why string) { p.todo = why }
func (p *pgb001) todoEnd()             { p.todo = "" }

// setEnv / unsetEnv are `local $ENV{K} = v` for the commands that follow.
func (p *pgb001) setEnv(k, v string) { p.env[k] = v }
func (p *pgb001) unsetEnv(k string)  { delete(p.env, k) }

// commandEnv is Cluster.pm _get_env() (or, with no node, Utils' own
// environment): the caller's environment plus the
// node's PGHOST / PGPORT, with PostgreSQL::Test::Utils' PGDATABASE=postgres
// and C messages.
func (p *pgb001) commandEnv() []string {
	env := append(os.Environ(), "LC_ALL=C", "LANG=C", "LC_MESSAGES=C", "PGPASSWORD=",
		"PGDATABASE=postgres",
		"LD_LIBRARY_PATH="+filepath.Join(p.repo, "postgres", "local_install", "lib"))
	// A test with no node (002_pgbench_no_server.pl uses only
	// PostgreSQL::Test::Utils) runs the client with the caller's environment.
	if p.node != nil {
		env = append(env, "PGHOST="+p.node.Host(), "PGPORT="+p.node.Port(), "PGUSER="+p.node.User())
	}
	keys := make([]string, 0, len(p.env))
	for k := range p.env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+p.env[k])
	}
	return env
}

// pgbench is Cluster.pm pgbench($opts, $stat, $out, $err, $name, $files,
// @args). files may be nil (Perl undef).
func (p *pgb001) pgbench(opts string, stat int, out, errs []string, name string, files map[string]string, args ...string) {
	p.t.Helper()
	cmdArgs := strings.Fields(opts)
	// _pgbench_make_files: sorted for determinism.
	names := make([]string, 0, len(files))
	for fn := range files {
		names = append(names, fn)
	}
	sort.Strings(names)
	for _, fn := range names {
		path := filepath.Join(p.basedir, fn)
		cmdArgs = append(cmdArgs, "--file", path)
		path = regexp.MustCompile(`@\d+$`).ReplaceAllString(path, "")
		if _, err := os.Stat(path); err == nil {
			p.ok(false, path+" must not already exist")
			_ = os.Remove(path)
		}
		if err := os.WriteFile(path, []byte(files[fn]), 0o600); err != nil {
			p.t.Fatalf("write %s: %v", path, err)
		}
	}
	cmdArgs = append(cmdArgs, args...)
	p.commandChecksAll(filepath.Join(tapnode.BinDir(p.repo), "pgbench"), cmdArgs, stat, out, errs, name)
}

// commandChecksAll is Cluster.pm command_checks_all.
func (p *pgb001) commandChecksAll(bin string, args []string, stat int, out, errs []string, name string) {
	p.t.Helper()
	p.t.Logf("# Running: %s %s", filepath.Base(bin), strings.Join(args, " "))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = p.commandEnv()
	var so, se strings.Builder
	cmd.Stdout, cmd.Stderr = &so, &se
	ret := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() < 0 {
			p.t.Fatalf("%s: command did not exit normally: %v\nstderr: %s", name, err, se.String())
		}
		ret = ee.ExitCode()
	}
	stdout, stderr := so.String(), se.String()
	p.assert(ret == stat, fmt.Sprintf("%s status (got %d vs expected %d)", name, ret, stat), stderr)
	for _, re := range out {
		p.like(stdout, re, fmt.Sprintf("%s stdout /%s/", name, re))
	}
	for _, re := range errs {
		p.like(stderr, re, fmt.Sprintf("%s stderr /%s/", name, re))
	}
}

// safePSQL is Cluster.pm safe_psql('postgres', sql).
func (p *pgb001) safePSQL(sql string) string {
	p.t.Helper()
	return p.node.SafePSQL("postgres", sql)
}

// psql is Cluster.pm psql('postgres', sql) in list context: (ret, out, err).
func (p *pgb001) psql(sql string) (int, string, string) {
	p.t.Helper()
	out, errOut, ret := p.node.PSQLExit("postgres", sql)
	return ret, out, errOut
}

// appendConf + reload are Cluster.pm append_conf('postgresql.conf', s) and
// reload().
func (p *pgb001) appendConf(s string) {
	p.t.Helper()
	for _, l := range strings.Split(s, "\n") {
		if l != "" {
			p.node.AppendConf(l)
		}
	}
}

func (p *pgb001) reload() {
	p.t.Helper()
	p.node.Reload()
}

// logContents is slurp_file($node->logfile).
func (p *pgb001) logContents() string {
	p.t.Helper()
	b, err := os.ReadFile(p.node.LogPath())
	if err != nil {
		p.t.Fatalf("slurp_file(%s): %v", p.node.LogPath(), err)
	}
	return string(b)
}

// checkDataState is the .pl's check_data_state($node, $type).
func (p *pgb001) checkDataState(typ string) {
	p.t.Helper()
	p.is(p.safePSQL(`SELECT count(*) AS null_count FROM pgbench_accounts WHERE filler IS NULL LIMIT 10;`), "0",
		typ+": filler column of pgbench_accounts has no NULL data")
	p.is(p.safePSQL(`SELECT count(*) AS null_count FROM pgbench_branches WHERE filler IS NULL;`), "1",
		typ+": filler column of pgbench_branches has only NULL data")
	p.is(p.safePSQL(`SELECT count(*) AS null_count FROM pgbench_tellers WHERE filler IS NULL;`), "10",
		typ+": filler column of pgbench_tellers has only NULL data")
	p.is(p.safePSQL(`SELECT count(*) AS data_count FROM pgbench_history;`), "0",
		typ+": pgbench_history has no data")
}

// checkPgbenchLogs is the .pl's check_pgbench_logs($dir, $prefix, $nb,
// $min, $max, $re), with list_files.
func (p *pgb001) checkPgbenchLogs(dir, prefix string, nb, min, max int, re string) {
	p.t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		p.t.Fatalf("cannot opendir %s: %v", dir, err)
	}
	nameRE := regexp.MustCompile(`^` + prefix + `\..*$`)
	var logs []string
	for _, e := range ents {
		if nameRE.MatchString(e.Name()) {
			logs = append(logs, dir+"/"+e.Name())
		}
	}
	p.ok(len(logs) == nb, "number of log files")
	fmtRE := regexp.MustCompile(`/` + prefix + `\.\d+(\.\d+)?$`)
	n := 0
	for _, l := range logs {
		if fmtRE.MatchString(l) {
			n++
		}
	}
	p.ok(n == nb, "file name format")
	sort.Strings(logs)
	lineRE := perlRE(p.t, re)
	for _, l := range logs {
		raw, err := os.ReadFile(l)
		if err != nil {
			p.t.Fatalf("slurp_file(%s): %v", l, err)
		}
		contents := perlSplitLines(string(raw))
		clen := len(contents)
		p.ok(min <= clen && clen <= max, fmt.Sprintf("transaction count for %s (%d)", l, clen))
		match := 0
		for _, c := range contents {
			if perlMatch(lineRE, c) {
				match++
			} else {
				p.t.Logf("# Log entry not matching: %s", c)
			}
		}
		p.ok(match == clen, "transaction format for "+prefix)
	}
}

// perlSplitLines is split(/\n/, $s): trailing empty fields are dropped.
func perlSplitLines(s string) []string {
	f := strings.Split(s, "\n")
	for len(f) > 0 && f[len(f)-1] == "" {
		f = f[:len(f)-1]
	}
	return f
}

// perlRE compiles a Perl pattern as RE2. Two Perl semantics need help:
//   - a pattern that is only a negative lookahead, like qr{(?!vacuuming)},
//     matches every string in Perl (at the end of the string, where the
//     lookahead holds); RE2 has no lookahead, so it compiles to the empty
//     pattern, which also matches everything.
//   - without /m, Perl's $ also matches before a final newline; perlMatch
//     retries without that newline.
//
// Perl flags are written inline: /m as (?m), /s as (?s).
func perlRE(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	if strings.HasPrefix(pattern, "(?!") && strings.HasSuffix(pattern, ")") && strings.Count(pattern, "(") == 1 {
		pattern = ""
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("pattern %q: %v", pattern, err)
	}
	return re
}

// perlLike is `$s =~ /pattern/`, adding the one backreference form the .pl
// uses: \1 back to the first capture group (`actually processed: (\d+)/\1`).
// RE2 has no backreferences, so \1 becomes a second copy of group 1's
// subpattern, and a match counts only when both captures are equal.
func perlLike(t *testing.T, pattern, s string) bool {
	t.Helper()
	if !strings.Contains(pattern, `\1`) {
		return perlMatch(perlRE(t, pattern), s)
	}
	g := firstCaptureGroup(pattern)
	if g == "" {
		t.Fatalf("pattern %q: backreference without a capture group", pattern)
	}
	re := perlRE(t, strings.ReplaceAll(pattern, `\1`, g))
	for _, text := range []string{s, strings.TrimSuffix(s, "\n")} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if m[1] == m[len(m)-1] {
				return true
			}
		}
	}
	return false
}

// firstCaptureGroup returns the first capturing "( ... )" of pattern,
// parentheses included, or "".
func firstCaptureGroup(pattern string) string {
	for i := 0; i < len(pattern); i++ {
		switch {
		case pattern[i] == '\\':
			i++
		case pattern[i] == '(' && !strings.HasPrefix(pattern[i:], "(?"):
			depth := 0
			for j := i; j < len(pattern); j++ {
				switch pattern[j] {
				case '\\':
					j++
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						return pattern[i : j+1]
					}
				}
			}
			return ""
		}
	}
	return ""
}

func perlMatch(re *regexp.Regexp, s string) bool {
	if re.MatchString(s) {
		return true
	}
	return strings.HasSuffix(s, "\n") && re.MatchString(s[:len(s)-1])
}

// TestPgb001PerlLike pins the harness's Perl-pattern semantics, so the port
// cannot pass vacuously: Perl's $ before a final newline, a lone negative
// lookahead matching everything, the \1 backreference, and real non-matches.
func TestPgb001PerlLike(t *testing.T) {
	for _, c := range []struct {
		pattern, s string
		want       bool
	}{
		{`^$`, "", true},
		{`^$`, "\n", true},
		{`^$`, "x\n", false},
		{`(?!vacuuming)`, "vacuuming...", true},
		{`processed: 125/125`, "processed: 125/125\n", true},
		{`processed: 125/125`, "processed: 124/125\n", false},
		{`actually processed: (\d+)/\1`, "number of transactions actually processed: 40/40\n", true},
		{`actually processed: (\d+)/\1`, "number of transactions actually processed: 39/40\n", false},
		{`(?m)^a$`, "x\na\ny", true},
		{`(?s)a.*b`, "a\nb", true},
	} {
		if got := perlLike(t, c.pattern, c.s); got != c.want {
			t.Errorf("perlLike(%q, %q) = %v, want %v", c.pattern, c.s, got, c.want)
		}
	}
}
