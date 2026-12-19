//go:build linux

package testport

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// psql010TabCompletionAssertions is the number of assertions
// postgres/src/bin/psql/t/010_tab_completion.pl makes: one per
// check_completion call (47 written, the COMP_KEYWORD_CASE loop's two run
// four times), one per clear_query (27, the loop's runs four times) and one
// per clear_line (6): 89.
const psql010TabCompletionAssertions = 89

// ptyPsql is PostgreSQL::Test::BackgroundPsql in interactive mode: psql
// with stdin and stdout on a pseudo-terminal (so it uses readline) and
// stderr on a pipe; queryUntil is its query_until.
type ptyPsql struct {
	t      *testing.T
	cmd    *exec.Cmd
	master *os.File
	mu     sync.Mutex
	out    bytes.Buffer
	errb   bytes.Buffer
	done   chan struct{}
}

func startPtyPsql(t *testing.T, bin, dir string, env, args []string) *ptyPsql {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlockpt: %v", err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("ptsname: %v", err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pty slave: %v", err)
	}
	p := &ptyPsql{t: t, master: master, done: make(chan struct{})}
	p.cmd = exec.Command(bin, args...)
	p.cmd.Dir = dir
	p.cmd.Env = env
	p.cmd.Stdin, p.cmd.Stdout = slave, slave
	p.cmd.Stderr = &lockedWriter{mu: &p.mu, b: &p.errb}
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start psql: %v", err)
	}
	slave.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			k, err := master.Read(buf)
			if k > 0 {
				p.mu.Lock()
				p.out.Write(buf[:k])
				p.mu.Unlock()
			}
			if err != nil {
				close(p.done)
				return
			}
		}
	}()
	t.Cleanup(func() {
		if p.cmd.ProcessState == nil {
			_ = p.cmd.Process.Kill()
			_ = p.cmd.Wait()
		}
		master.Close()
	})
	return p
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// waitFor pumps until stdout (and, when errRE is set, stderr) match; false on
// timeout.
func (p *ptyPsql) waitFor(re, errRE *regexp.Regexp, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		p.mu.Lock()
		okOut := re.Match(p.out.Bytes())
		okErr := errRE == nil || errRE.Match(p.errb.Bytes())
		p.mu.Unlock()
		if okOut && okErr {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// queryUntil is BackgroundPsql::query_until: send, pump until stdout matches
// until, return stdout and clear it. A timeout ends the .pl ("psql query
// timed out").
func (p *ptyPsql) queryUntil(until *regexp.Regexp, send string) string {
	p.t.Helper()
	if _, err := p.master.Write([]byte(send)); err != nil {
		p.t.Fatalf("write to psql: %v", err)
	}
	if !p.waitFor(until, nil, 60*time.Second) {
		p.mu.Lock()
		got := p.out.String()
		p.mu.Unlock()
		p.t.Fatalf("psql query timed out waiting for /%s/ after %q; output %q", until, send, got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ret := p.out.String()
	p.out.Reset()
	return ret
}

// TestPort_Psql010TabCompletionWire is the M0095-0004d re-port of
// postgres/src/bin/psql/t/010_tab_completion.pl: an interactive psql (built
// with readline) on a pseudo-terminal against a goopg node, typing partial
// input with TABs and matching readline's completion, which psql's
// tab-complete.c computes partly from catalog queries it sends to the server.
// Every check_completion / clear_query / clear_line is an assertion, counted
// ("tap 010: a/n"); a query_until timeout ends the run, as in the .pl.
//
// TestPort_Psql010TabCompletionAdapted stays the must-pass function until
// this one passes and replaces it. Set GOOPG_TAP_P010=1 to run it.
func TestPort_Psql010TabCompletionWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_P010") == "" {
		t.Skip("M0095-0004d re-port in progress; set GOOPG_TAP_P010=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := filepath.Join(tapnode.BinDir(repo), "psql")

	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 010 %s: %d/%d assertions passed (%d reached)", t.Name(), passed, psql010TabCompletionAssertions, seen)
		if !t.Failed() && seen != psql010TabCompletionAssertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, psql010TabCompletionAssertions)
		}
	}()

	node := tapnode.NewGoopg(t, repo, "main")
	node.Start()
	node.SafePSQL("postgres", "CREATE TABLE tab1 (c1 int primary key constraint foo not null, c2 text);\n"+
		"CREATE TABLE mytab123 (f1 int, f2 text);\n"+
		"CREATE TABLE mytab246 (f1 int, f2 text);\n"+
		"CREATE TABLE \"mixedName\" (f1 int, f2 text);\n"+
		"CREATE TYPE enum1 AS ENUM ('foo', 'bar', 'baz', 'BLACK');\n"+
		"CREATE PUBLICATION some_publication;\n")

	// Junk files for filename completion, in psql's working directory.
	dir := t.TempDir()
	for name, body := range map[string]string{"somefile": "some stuff\n", "afile123": "more stuff\n", "afile456": "other stuff\n"} {
		if err := os.MkdirAll(filepath.Join(dir, "tab_comp_dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tab_comp_dir", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// interactive_psql: history to a file, no inputrc, no TERM / LS_COLORS.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TERM=") || strings.HasPrefix(kv, "LS_COLORS=") ||
			strings.HasPrefix(kv, "PSQL_HISTORY=") || strings.HasPrefix(kv, "INPUTRC=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PSQL_HISTORY="+filepath.Join(dir, "010_psql_history.txt"), "INPUTRC=/dev/null",
		"LC_MESSAGES=C", "PGPASSWORD=", "PGHOST="+node.Host(), "PGPORT="+node.Port(), "PGUSER="+node.User(),
		"PGDATABASE=postgres", "LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"))
	connstr := fmt.Sprintf("port=%s host=%s user=%s dbname=postgres", node.Port(), node.Host(), node.User())
	h := startPtyPsql(t, bin, dir, env, []string{"--no-psqlrc", "--no-align", "--tuples-only", "--dbname", connstr})

	// BackgroundPsql->new: wait for the banner on stdout and stderr.
	banner := regexp.MustCompile(`background_psql: ready\r?\n`)
	if _, err := h.master.Write([]byte("\\echo 'background_psql: ready'\n\\warn 'background_psql: ready'\n")); err != nil {
		t.Fatal(err)
	}
	if !h.waitFor(banner, banner, 60*time.Second) {
		t.Fatalf("psql never printed its banner; stdout %q stderr %q", h.out.String(), h.errb.String())
	}
	h.mu.Lock()
	h.out.Reset()
	h.errb.Reset()
	h.mu.Unlock()

	check := func(send, pattern, annotation string) {
		t.Helper()
		re := regexp.MustCompile(pattern)
		out := h.queryUntil(re, send)
		seen++
		if re.MatchString(out) {
			passed++
			return
		}
		t.Errorf("not ok %d: %s — output %q did not match /%s/", seen, annotation, out, pattern)
	}
	clearQuery := func() { t.Helper(); check("\\r\n", `(?s)Query buffer reset.*postgres=# `, `\r works`) }
	clearLine := func() { t.Helper(); check("\025\n", `postgres=# `, "control-U works") }

	check("SEL\t", `SELECT `, "complete SEL<tab> to SELECT")
	clearQuery()
	check("sel\t", `select `, "complete sel<tab> to select")
	check("* from t\t", `\* from tab1 `, "complete t<tab> to tab1")
	clearQuery()
	check("select * from my\t", `select \* from my\a?tab`, "complete my<tab> to mytab when there are multiple choices")
	check("\t\t", `mytab123 +mytab246`, "offer multiple table choices")
	check("2\t", `246 `, "finish completion of one of multiple table choices")
	clearQuery()
	check("select * from \"my\t", `select \* from "my\a?tab`, "complete \"my<tab> to \"mytab when there are multiple choices")
	check("\t\t", `"mytab123" +"mytab246"`, "offer multiple quoted table choices")
	check("2\t", `246" `, "finish completion of one of multiple quoted table choices")
	clearQuery()
	check("select * from \"mi\t", `"mixedName" `, "complete a mixed-case name")
	clearQuery()
	check("select * from TAB\t", `tab1 `, "automatically fold case")
	clearQuery()
	check("\\DRD\t", `drds `, "complete \\DRD<tab> to \\drds")
	clearQuery()
	check("select * from pub\t", `public\.`, "complete schema when relevant")
	check("tab\t", `tab1 `, "complete schema-qualified name")
	clearQuery()
	check("select * from PUBLIC.t\t", `public\.tab1 `, "automatically fold case in schema-qualified name")
	clearQuery()
	check("alter table tab1 drop constraint t\t", `tab1_pkey `, "complete index name for referenced table")
	clearQuery()
	check("alter table TAB1 drop constraint t\t", `tab1_pkey `, "complete index name for referenced table, with downcasing")
	clearQuery()
	check("alter table public.\"tab1\" drop constraint t\t", `tab1_pkey `, "complete index name for referenced table, with schema and quoting")
	clearQuery()
	check("comment on constraint tab1_pkey \n on public.\t", `public\.tab1`, "complete qualified name from object reference")
	clearQuery()
	check("\\lo_import tab_comp_dir/some\t", `tab_comp_dir/somefile `, "filename completion with one possibility")
	clearQuery()
	check("\\lo_import tab_comp_dir/af\t", `tab_comp_dir/af\a?ile`, "filename completion with multiple possibilities")
	clearLine()
	check("COPY foo FROM tab_comp_dir/some\t", `'tab_comp_dir/somefile' `, "quoted filename completion with one possibility")
	clearQuery()
	check("COPY foo FROM tab_comp_dir/af\t", `'tab_comp_dir/afile`, "quoted filename completion with multiple possibilities")
	check("\t\t", `afile123'? +'?(tab_comp_dir/)?afile456`, "offer multiple file choices")
	clearLine()
	check("ALTER TYPE enum1 RENAME VALUE 'ba\t\t", `'?bar'? +'?baz'?`, "offer multiple enum choices")
	clearLine()
	check("ALTER TYPE enum1 RENAME VALUE 'B\t", `BLACK`, "enum labels are case sensitive")
	clearLine()
	check("SET timezone TO am\t", `'America/`, "offer partial timezone name")
	check("new_\t", `New_York`, "complete partial timezone name")
	clearLine()
	for _, c := range [][3]string{{"lower", "CO", "column"}, {"upper", "co", "COLUMN"}, {"preserve-lower", "co", "column"}, {"preserve-upper", "CO", "COLUMN"}} {
		check("\\set COMP_KEYWORD_CASE "+c[0]+"\n", `postgres=#`, "set completion case to '"+c[0]+"'")
		check("alter table tab1 rename "+c[1]+"\t\t\t", c[2], "offer keyword "+c[2]+" for input "+c[1]+"<TAB>, COMP_KEYWORD_CASE = "+c[0])
		clearQuery()
	}
	check("DROP TYPE big\t", `DROP TYPE bigint `, "offer keyword from SchemaQuery")
	clearQuery()
	check("CREATE TY\t", `CREATE TYPE `, "check create_command_generator")
	clearQuery()
	check("CREATE TABLE mytab\t\t", `mytab123 +mytab246`, "check words_after_create")
	clearQuery()
	check("DROP PUBLIC\t \t\t", `DROP PUBLICATION\s+some_publication `, "check VersionedQuery")
	clearQuery()
	check("analyze (\n\t\t", `VERBOSE`, "check ANALYZE (VERBOSE ...")
	clearQuery()
	check("set interval\t\t", `intervalstyle TO`, "complete a GUC name")
	check(" iso\t", `iso_8601 `, "complete a GUC enum value")
	clearQuery()
	check("DO $$begin end$$ LANGUAGE plpgsql;\n", `postgres=# `, "load plpgsql extension")
	check("set plpg\t", `plpg\a?sql\.`, "complete prefix of a GUC name")
	check("var\t\t", `variable_conflict TO`, "complete a qualified GUC name")
	check(" USE_C\t", `use_column`, "complete a qualified GUC enum value")
	clearQuery()
	check("\\set VERB\t", `VERBOSITY `, "complete a psql variable name")
	check("def\t", `default `, "complete a psql variable value")
	clearQuery()
	check("\\echo :VERB\t", `:VERBOSITY `, "complete an interpolated psql variable name")
	clearQuery()
	check("\\echo :{?VERB\t", `:\{\?VERBOSITY\} `, "complete a psql variable test")
	clearQuery()
	check("blarg \t\t", ``, "check completion failure path")
	clearQuery()
	check("COPY foo FROM stdin WITH ( DEF\t)", `DEFAULT `, "COPY FROM with DEFAULT completion")
	clearLine()

	// \q, else the pty won't close properly.
	if _, err := h.master.Write([]byte("\\q\n")); err != nil {
		t.Fatal(err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- h.cmd.Wait() }()
	select {
	case err := <-waitErr:
		if err != nil {
			t.Errorf("psql returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Errorf("psql did not exit after \\q")
	}
}
