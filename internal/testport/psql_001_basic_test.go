package testport

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// psql001BasicAssertions is the number of assertions
// postgres/src/bin/psql/t/001_basic.pl makes: 9 from program_help_ok (4),
// program_version_ok (3) and program_options_handling_ok (2); 6 from the
// --help=commands/variables loop; then the body — 18 psql_like calls (3
// each), 14 psql_fails_like calls (2 each), the \timing-error block (3),
// the server-crash block (4), three \errverbose likes, 7 command_ok /
// command_fails each followed by an `is` (14), and the 5 likes/unlikes over
// the \g pipe output: 126.
const psql001BasicAssertions = 9 + 6 + 18*3 + 14*2 + 3 + 4 + 3 + 14 + 5

// TestPort_Psql001BasicWire is the M0095-0004c re-port of
// postgres/src/bin/psql/t/001_basic.pl: the real psql against a running goopg
// node initialised as the .pl initialises it (--locale=C --encoding=UTF8,
// wal_level logical, 4 slots, 4 WAL senders). Every upstream assertion is
// made, in order, and counted ("tap 001_basic: a/n"); a failed one does not
// stop the run. $node->psql is Cluster.pm's psql(): --no-psqlrc --no-align
// --tuples-only --quiet, the SQL on stdin, ON_ERROR_STOP=1 unless the call
// says otherwise, one trailing newline chomped from stdout and stderr.
//
// TestPort_Psql001Basic stays the must-pass function until this one passes
// and replaces it (re-port rule). Set GOOPG_TAP_P001=1 to run it.
func TestPort_Psql001BasicWire(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	if os.Getenv("GOOPG_TAP_P001") == "" {
		t.Skip("M0095-0004c re-port in progress; set GOOPG_TAP_P001=1 to run")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := filepath.Join(tapnode.BinDir(repo), "psql")

	passed, seen := 0, 0
	defer func() {
		t.Logf("tap 001_basic %s: %d/%d assertions passed (%d reached)", t.Name(), passed, psql001BasicAssertions, seen)
		if !t.Failed() && seen != psql001BasicAssertions {
			t.Errorf("reached %d assertions, the .pl makes %d", seen, psql001BasicAssertions)
		}
	}()
	ok := func(cond bool, name string, detail ...string) {
		t.Helper()
		seen++
		if cond {
			passed++
			return
		}
		t.Errorf("not ok %d: %s %s", seen, name, strings.Join(detail, " "))
	}
	is := func(got, want, name string) {
		t.Helper()
		ok(got == want, name, fmt.Sprintf("got %q, want %q", got, want))
	}
	like := func(got, re, name string) {
		t.Helper()
		ok(perlRegexp(re).MatchString(got), name, fmt.Sprintf("%q !~ /%s/", got, re))
	}
	unlike := func(got, re, name string) {
		t.Helper()
		ok(!perlRegexp(re).MatchString(got), name, fmt.Sprintf("%q =~ /%s/", got, re))
	}

	var env []string
	run := func(stdin string, args ...string) (stdout, stderr string, exit int) {
		t.Helper()
		var o, e bytes.Buffer
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C", "PGPASSWORD=",
			"LD_LIBRARY_PATH="+filepath.Join(repo, "postgres", "local_install", "lib"))
		cmd.Env = append(cmd.Env, env...)
		cmd.Stdin = strings.NewReader(stdin)
		cmd.Stdout, cmd.Stderr = &o, &e
		done := make(chan error, 1)
		if err := cmd.Start(); err != nil {
			t.Fatalf("psql: %v", err)
		}
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if ee, isExit := err.(*exec.ExitError); isExit {
				exit = ee.ExitCode()
			} else if err != nil {
				t.Fatalf("psql: %v", err)
			}
		case <-time.After(3 * time.Minute):
			_ = cmd.Process.Kill()
			<-done
			t.Fatalf("psql %v timed out; stdout %q stderr %q", args, o.String(), e.String())
		}
		return o.String(), e.String(), exit
	}

	// program_help_ok / program_version_ok / program_options_handling_ok.
	out, errOut, code := run("", "--help")
	ok(code == 0, "psql --help exit code 0", errOut)
	ok(out != "", "psql --help goes to stdout")
	ok(errOut == "", "psql --help nothing to stderr", errOut)
	var long []string
	for _, l := range strings.Split(out, "\n") {
		if len(l) > 95 {
			long = append(long, l)
		}
	}
	ok(len(long) == 0, "psql --help maximum line length", strings.Join(long, "\n"))
	out, errOut, code = run("", "--version")
	ok(code == 0, "psql --version exit code 0", errOut)
	ok(out != "", "psql --version goes to stdout")
	ok(errOut == "", "psql --version nothing to stderr", errOut)
	_, errOut, code = run("", "--not-a-valid-option")
	ok(code != 0, "psql with invalid option nonzero exit code")
	ok(errOut != "", "psql with invalid option prints error message")

	// --help=foo, analogous to program_help_ok().
	for _, arg := range []string{"commands", "variables"} {
		out, errOut, code = run("", "--help="+arg)
		ok(code == 0, "psql --help="+arg+" exit code 0", errOut)
		ok(out != "", "psql --help="+arg+" goes to stdout")
		ok(errOut == "", "psql --help="+arg+" nothing to stderr", errOut)
	}

	node := tapnode.NewGoopg(t, repo, "main", "--locale=C", "--encoding=UTF8")
	for _, l := range []string{"wal_level = 'logical'", "max_replication_slots = 4", "max_wal_senders = 4"} {
		node.AppendConf(l)
	}
	node.Start()
	env = []string{"PGHOST=" + node.Host(), "PGPORT=" + node.Port(), "PGUSER=" + node.User(), "PGDATABASE=postgres"}
	connstr := fmt.Sprintf("port=%s host=%s user=%s dbname=postgres", node.Port(), node.Host(), node.User())
	chomp := func(s string) string { return strings.TrimSuffix(s, "\n") }

	// $node->psql('postgres', $sql, on_error_stop => …, replication => …).
	nodePSQL := func(sql string, onErrorStop bool, replication string) (ret int, stdout, stderr string) {
		t.Helper()
		cs := connstr
		if replication != "" {
			cs += " replication=" + replication
		}
		args := []string{"--no-psqlrc", "--no-align", "--tuples-only", "--quiet", "--dbname", cs, "--file", "-"}
		if onErrorStop {
			args = append(args, "--variable", "ON_ERROR_STOP=1")
		}
		o, e, c := run(sql, args...)
		return c, chomp(o), chomp(e)
	}
	psqlLike := func(sql, re, name string) {
		t.Helper()
		ret, o, e := nodePSQL(sql, true, "")
		ok(ret == 0, name+": exit code 0", fmt.Sprintf("exit %d stderr %q", ret, e))
		is(e, "", name+": no stderr")
		like(o, re, name+": matches")
	}
	psqlFailsLike := func(sql, re, name, replication string) {
		t.Helper()
		ret, _, e := nodePSQL(sql, true, replication)
		ok(ret != 0, name+": exit code not 0")
		like(e, re, name+": matches")
	}

	psqlLike(`\copyright`, `Copyright`, `\copyright`)
	psqlLike(`\help`, `ALTER`, `\help without arguments`)
	psqlLike(`\help SELECT`, `SELECT`, `\help with argument`)

	psqlFailsLike(`START_REPLICATION 0/0`, `unexpected PQresultStatus: 8$`,
		"handling of unexpected PQresultStatus", "database")

	psqlLike("\\timing on\nSELECT 1", `(?m)^1$\n^Time: \d+[.,]\d\d\d ms`, `\timing with successful query`)
	{
		ret, o, _ := nodePSQL("\\timing on\nSELECT error", true, "")
		ok(ret != 0, `\timing with query error: query failed`)
		like(o, `(?m)^Time: \d+[.,]\d\d\d ms`, `\timing with query error: timing output appears`)
		unlike(o, `(?m)^Time: 0[.,]000 ms`, `\timing with query error: timing was updated`)
	}

	psqlLike("\\echo :ENCODING\nset client_encoding = LATIN1;\n\\echo :ENCODING",
		`(?m)^UTF8$\n^LATIN1$`, "ENCODING variable is set and updated")

	psqlLike("LISTEN foo;\nNOTIFY foo;",
		`^Asynchronous notification "foo" received from server process with PID \d+\.$`, "notification")
	psqlLike("LISTEN foo;\nNOTIFY foo, 'bar';",
		`^Asynchronous notification "foo" with payload "bar" received from server process with PID \d+\.$`,
		"notification with payload")

	{
		ret, o, e := nodePSQL("SELECT 'before' AS running;\n"+
			"SELECT pg_terminate_backend(pg_backend_pid());\n"+
			"SELECT 'AFTER' AS not_running;\n", true, "")
		is(fmt.Sprint(ret), "2", "server crash: psql exit code")
		like(o, `before`, "server crash: output before crash")
		ok(!strings.Contains(o, "AFTER"), "server crash: no output after crash", o)
		is(e, "psql:<stdin>:2: FATAL:  terminating connection due to administrator command\n"+
			"psql:<stdin>:2: server closed the connection unexpectedly\n"+
			"\tThis probably means the server terminated abnormally\n"+
			"\tbefore or while processing the request.\n"+
			"psql:<stdin>:2: error: connection to server was lost", "server crash: error message")
	}

	psqlLike("SELECT 1;\n\\errverbose", `^1\nThere is no previous error\.$`, `\errverbose with no previous error`)
	errv := func(sql string) string { _, _, e := nodePSQL(sql, false, ""); return e }
	like(errv("SELECT error;\n\\errverbose"),
		`(?m)\A^psql:<stdin>:1: ERROR:  .*$\n^LINE 1: SELECT error;$\n^ *^.*$\n^psql:<stdin>:2: error: ERROR:  [0-9A-Z]{5}: .*$\n^LINE 1: SELECT error;$\n^ *^.*$\n^LOCATION: .*$`,
		`\errverbose after normal query with error`)
	like(errv("\\set FETCH_COUNT 1\nSELECT error;\n\\errverbose"),
		`(?m)\A^psql:<stdin>:2: ERROR:  .*$\n^LINE 1: SELECT error;$\n^ *^.*$\n^psql:<stdin>:3: error: ERROR:  [0-9A-Z]{5}: .*$\n^LINE 1: SELECT error;$\n^ *^.*$\n^LOCATION: .*$`,
		`\errverbose after FETCH_COUNT query with error`)
	like(errv("SELECT error\\gdesc\n\\errverbose"),
		`(?m)\A^psql:<stdin>:1: ERROR:  .*$\n^LINE 1: SELECT error$\n^ *^.*$\n^psql:<stdin>:2: error: ERROR:  [0-9A-Z]{5}: .*$\n^LINE 1: SELECT error$\n^ *^.*$\n^LOCATION: .*$`,
		`\errverbose after \gdesc with error`)

	// Multiple -c and -f switches.
	tempdir := t.TempDir()
	node.SafePSQL("postgres", "CREATE TABLE tab_psql_single (a int);")
	commandOK := func(name string, args ...string) {
		t.Helper()
		_, e, c := run("", args...)
		ok(c == 0, name, e)
	}
	commandFails := func(name string, args ...string) {
		t.Helper()
		_, _, c := run("", args...)
		ok(c != 0, name)
	}
	count := func() string { return node.SafePSQL("postgres", "SELECT count(*) FROM tab_psql_single") }
	nonexistent := filepath.Join(tempdir, "nonexistent")

	commandOK("ON_ERROR_STOP, --single-transaction and multiple -c switches",
		"--no-psqlrc", "--single-transaction", "--set", "ON_ERROR_STOP=1",
		"--command", "INSERT INTO tab_psql_single VALUES (1)",
		"--command", "INSERT INTO tab_psql_single VALUES (2)")
	is(count(), "2", "--single-transaction commits transaction, ON_ERROR_STOP and multiple -c switches")
	commandFails("ON_ERROR_STOP, --single-transaction and multiple -c switches, error",
		"--no-psqlrc", "--single-transaction", "--set", "ON_ERROR_STOP=1",
		"--command", "INSERT INTO tab_psql_single VALUES (3)",
		"--command", `\copy tab_psql_single FROM '`+nonexistent+`'`)
	is(count(), "2", "client-side error rolls back transaction, ON_ERROR_STOP and multiple -c switches")

	copySQL := filepath.Join(tempdir, "tab_copy.sql")
	insertSQL := filepath.Join(tempdir, "tab_insert.sql")
	if err := os.WriteFile(copySQL, []byte(`\copy tab_psql_single FROM '`+nonexistent+`';`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(insertSQL, []byte("INSERT INTO tab_psql_single VALUES (4);"), 0o644); err != nil {
		t.Fatal(err)
	}
	commandOK("ON_ERROR_STOP, --single-transaction and multiple -f switches",
		"--no-psqlrc", "--single-transaction", "--set", "ON_ERROR_STOP=1",
		"--file", insertSQL, "--file", insertSQL)
	is(count(), "4", "--single-transaction commits transaction, ON_ERROR_STOP and multiple -f switches")
	commandFails("ON_ERROR_STOP, --single-transaction and multiple -f switches, error",
		"--no-psqlrc", "--single-transaction", "--set", "ON_ERROR_STOP=1",
		"--file", insertSQL, "--file", copySQL)
	is(count(), "4", "client-side error rolls back transaction, ON_ERROR_STOP and multiple -f switches")
	commandFails("no ON_ERROR_STOP, --single-transaction and multiple -f/-c switches",
		"--no-psqlrc", "--single-transaction", "--file", insertSQL, "--file", insertSQL,
		"--command", `\copy tab_psql_single FROM '`+nonexistent+`'`)
	is(count(), "6", "client-side error commits transaction, no ON_ERROR_STOP and multiple -f/-c switches")
	commandOK("no ON_ERROR_STOP, --single-transaction and multiple -f switches",
		"--no-psqlrc", "--single-transaction", "--file", insertSQL, "--file", insertSQL, "--file", copySQL)
	is(count(), "8", "client-side error commits transaction, no ON_ERROR_STOP and multiple -f switches")
	commandOK("no ON_ERROR_STOP, --single-transaction and multiple -c switches",
		"--no-psqlrc", "--single-transaction",
		"--command", "INSERT INTO tab_psql_single VALUES (5)",
		"--file", copySQL,
		"--command", "INSERT INTO tab_psql_single VALUES (6)")
	is(count(), "10", "client-side error commits transaction, no ON_ERROR_STOP and multiple -c switches")

	// \copy from with DEFAULT.
	node.SafePSQL("postgres", `CREATE TABLE copy_default (
		id integer PRIMARY KEY,
		text_value text NOT NULL DEFAULT 'test',
		ts_value timestamp without time zone NOT NULL DEFAULT '2022-07-05'
	)`)
	copyDefault := filepath.Join(tempdir, "copy_default.csv")
	if err := os.WriteFile(copyDefault, []byte("1,value,2022-07-04\n2,placeholder,2022-07-03\n3,placeholder,placeholder\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	psqlLike(`\copy copy_default from `+copyDefault+` with (format 'csv', default 'placeholder');
	SELECT * FROM copy_default`,
		`1\|value\|2022-07-04 00:00:00
2|test|2022-07-03 00:00:00
3|test|2022-07-05 00:00:00`, `\copy from with DEFAULT`)

	// \watch.
	psqlLike(`SELECT 1 \watch c=3 i=0.01`, `1\n1\n1`, `\watch with 3 iterations, interval of 0.01`)
	psqlLike(`SELECT 1 \watch c=3 i=0.0001`, `1\n1\n1`, `\watch with 3 iterations, interval of 0.0001`)
	psqlLike("\\set WATCH_INTERVAL 0\nSELECT 1 \\watch c=3", `1\n1\n1`, `\watch with 3 iterations, interval of 0`)
	psqlFailsLike(`SELECT 3 \watch m=x`, `incorrect minimum row count`, `\watch, invalid minimum row setting`, "")
	psqlFailsLike(`SELECT 3 \watch m=1 min_rows=2`, `minimum row count specified more than once`,
		`\watch, minimum rows is specified more than once`, "")
	psqlLike(`with x as (
		select now()-backend_start AS howlong
		from pg_stat_activity
		where pid = pg_backend_pid()
	  ) select 123 from x where howlong < '2 seconds' \watch i=0.5 m=2`, `^123$`, `\watch, 2 minimum rows`)
	psqlFailsLike(`SELECT 1 \watch -10`, `incorrect interval value "-10"`, `\watch, negative interval`, "")
	psqlFailsLike(`SELECT 1 \watch 10ab`, `incorrect interval value "10ab"`, `\watch, incorrect interval`, "")
	psqlFailsLike(`SELECT 1 \watch 10e400`, `incorrect interval value "10e400"`, `\watch, out-of-range interval`, "")
	psqlFailsLike(`SELECT 1 \watch 1 1`, `interval value is specified more than once`,
		`\watch, interval value is specified more than once`, "")
	psqlFailsLike(`SELECT 1 \watch c=1 c=1`, `iteration count is specified more than once`,
		`\watch, iteration count is specified more than once`, "")
	psqlLike("\\echo :WATCH_INTERVAL\n\\set WATCH_INTERVAL 10\n\\echo :WATCH_INTERVAL\n\\unset WATCH_INTERVAL\n\\echo :WATCH_INTERVAL",
		`(?m)^2$\n^10$\n^2$`, "WATCH_INTERVAL variable is set and updated")
	psqlFailsLike(`\set WATCH_INTERVAL 1e500`, `is out of range`, "WATCH_INTERVAL variable is out of range", "")

	// \g output piped into a program (perl -pe '' copies input to output).
	gFile := filepath.Join(tempdir, "g_file_1.out")
	pipeCmd := "perl -pe '' >" + gFile
	slurp := func() string { b, _ := os.ReadFile(gFile); return string(b) }
	psqlLike(`SELECT 'one' \g | `+pipeCmd, ``, `one command \g`)
	like(slurp(), `one`, "")
	psqlLike(`SELECT 'two' \; SELECT 'three' \g | `+pipeCmd, ``, `two commands \g`)
	like(slurp(), `(?s)two.*three`, "")
	psqlLike("\\set SHOW_ALL_RESULTS 0\nSELECT 'four' \\; SELECT 'five' \\g | "+pipeCmd, ``,
		`two commands \g with only last result`)
	c3 := slurp()
	like(c3, `five`, "")
	unlike(c3, `four`, "")
	psqlLike(`copy (values ('foo'),('bar')) to stdout \g | `+pipeCmd, ``, `copy output passed to \g pipe`)
	like(slurp(), `(?s)foo.*bar`, "")

	// COPY within pipelines aborts the connection from the frontend.
	node.SafePSQL("postgres", "CREATE TABLE psql_pipeline()")
	logLocation := node.LogSize()
	psqlFailsLike("\\startpipeline\nCOPY psql_pipeline FROM STDIN;\nSELECT 'val1';\n\\syncpipeline\n\\endpipeline",
		`COPY in a pipeline is not supported, aborting connection`, "COPY FROM in pipeline: fails", "")
	// $node->wait_for_log: not an assertion; the .pl dies when it times out.
	logRE := regexp.MustCompile(`FATAL: .*terminating connection because protocol synchronization was lost`)
	deadline := time.Now().Add(60 * time.Second)
	for !logRE.MatchString(node.LogFrom(logLocation)) {
		if time.Now().After(deadline) {
			t.Fatalf("wait_for_log timed out: %q", node.LogFrom(logLocation))
		}
		time.Sleep(100 * time.Millisecond)
	}
	psqlFailsLike("\\startpipeline\nCOPY psql_pipeline TO STDOUT;\nSELECT 'val1';\n\\endpipeline",
		`COPY in a pipeline is not supported, aborting connection`, "COPY TO in pipeline: fails", "")
	psqlFailsLike("\\startpipeline\n\\copy psql_pipeline from stdin;\nSELECT 'val1';\n\\syncpipeline\n\\endpipeline",
		`COPY in a pipeline is not supported, aborting connection`, `\copy from in pipeline: fails`, "")
	psqlFailsLike("\\startpipeline\n\\copy psql_pipeline to stdout;\n\\syncpipeline\n\\endpipeline",
		`COPY in a pipeline is not supported, aborting connection`, `\copy to in pipeline: fails`, "")

	psqlFailsLike("\\restrict test\n\\! should_fail",
		`backslash commands are restricted; only \\unrestrict is allowed`, "meta-command in restrict mode fails", "")
}

// perlRegexp compiles a .pl pattern with Perl's meaning of a final `$`:
// without /m, `$` also matches before a newline that ends the string
// (`qr/^123$/` matches "123\n"), where Go's `$` matches only at the end.
func perlRegexp(re string) *regexp.Regexp {
	if !strings.HasPrefix(re, "(?m)") && strings.HasSuffix(re, "$") && !strings.HasSuffix(re, `\$`) {
		re = strings.TrimSuffix(re, "$") + `\n?\z`
	}
	return regexp.MustCompile(re)
}
