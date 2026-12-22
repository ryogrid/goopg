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
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgbench001Part6 transcribes .pl lines 1477-1828 of
// postgres/src/bin/pgbench/t/001_pgbench_with_server.pl: throttling, logs
// (sampling rate, log contents), incomplete transaction block, serialization
// and deadlock retries, --exit-on-abort, COPY in a script, and the final
// DROP TABLESPACE. The .pl's sub list_files / sub check_pgbench_logs
// definitions are the harness's p.checkPgbenchLogs.
//
// Assertions made: 43 =
//
//	pgbench throttling               1+2+1 = 4
//	pgbench late throttling          1+3+1 = 5
//	pgbench logs                     1+2+1 = 4
//	check_pgbench_logs (1 file)      2+2*1 = 4
//	pgbench logs contents            1+2+1 = 4
//	check_pgbench_logs (1 file)      2+2*1 = 4
//	incomplete transaction block     1+1+1 = 3
//	concurrent update with retrying  1+3+1 = 5 (stderr: custom backreference check)
//	deadlock with retrying           1+3+1 = 5
//	test --exit-on-abort             1+0+2 = 3
//	Test copy in script              1+0+1 = 2
func (p *pgb001) pgbench001Part6() {
	p.t.Helper()

	// .pl 1478: throttling
	p.pgbench(
		"-t 100 -S --rate=100000 --latency-limit=1000000 -c 2 -n -r",
		0,
		[]string{`processed: 200/200`, `builtin: select only`},
		[]string{`^$`},
		"pgbench throttling", nil)

	// .pl 1485: given the expected rate and the 2 ms tx duration, at most one is executed
	p.pgbench(
		"-t 10 --rate=100000 --latency-limit=1 -n -r",
		0,
		[]string{
			`processed: [01]/10`,
			`type: .*/001_pgbench_sleep`,
			`above the 1.0 ms latency limit: [01]/`,
		},
		[]string{`^$`},
		"pgbench late throttling",
		map[string]string{"001_pgbench_sleep": `\sleep 2ms`})

	// .pl 1499-1552: sub list_files / sub check_pgbench_logs → p.checkPgbenchLogs.

	// .pl 1554: my $bdir = $node->basedir;
	bdir := p.basedir

	// .pl 1557: Run with sampling rate, 2 clients with 50 transactions each.
	p.pgbench(
		"-n -S -t 50 -c 2 --log --sampling-rate=0.5", 0,
		[]string{`select only`, `processed: 100/100`}, []string{`^$`},
		"pgbench logs", nil,
		"--log-prefix="+bdir+"/001_pgbench_log_2")
	// .pl 1563: The IDs of the clients (1st field) in the logs should be either 0 or 1.
	p.checkPgbenchLogs(bdir, "001_pgbench_log_2", 1, 8, 92,
		`^[01] \d{1,2} \d+ \d \d+ \d+$`)

	// .pl 1567: Run with different read-only option pattern, 1 client with 10 transactions.
	p.pgbench(
		"-n -b select-only -t 10 -l", 0,
		[]string{`select only`, `processed: 10/10`}, []string{`^$`},
		"pgbench logs contents", nil,
		"--log-prefix="+bdir+"/001_pgbench_log_3")
	// .pl 1573: The ID of a single client (1st field) should match 0.
	p.checkPgbenchLogs(bdir, "001_pgbench_log_3", 1, 10, 10,
		`^0 \d{1,2} \d+ \d \d+ \d+$`)

	// .pl 1577: abortion of the client if the script contains an incomplete transaction block
	p.pgbench(
		"--no-vacuum",
		2,
		[]string{`processed: 1/10`},
		[]string{
			`client 0 aborted: end of script reached without completing the last transaction`,
		},
		"incomplete transaction block",
		map[string]string{"001_pgbench_incomplete_transaction_block": `BEGIN;SELECT 1;`})

	// .pl 1589: Test the concurrent update in the table row and deadlocks.
	p.safePSQL(
		"CREATE UNLOGGED TABLE first_client_table (value integer); " +
			"CREATE UNLOGGED TABLE xy (x integer, y integer); " +
			"INSERT INTO xy VALUES (1, 2);")

	// .pl 1596: Serialization error and retry
	p.setEnv("PGOPTIONS", `-c default_transaction_isolation=repeatable\ read`)

	// .pl 1600: Check that we have a serialization error and the same random value of the
	// delta variable in the next try
	errPattern :=
		`(client (0|1) sending UPDATE xy SET y = y \+ -?\d+\b).*` +
			`client \2 got an error in command 3 \(SQL\) of script 0; ` +
			`ERROR:  could not serialize access due to concurrent update\b.*` +
			`\1`

	// .pl 1606: [qr/$err_pattern/s] uses backreferences (\1, \2), which RE2
	// cannot compile; part6SerializationErrMatch reproduces the Perl match.
	p.part6PgbenchCustomStderr(
		"-n -c 2 -t 1 --debug --verbose-errors --max-tries 2",
		0,
		[]string{
			`processed: 2/2\b`,
			`number of transactions retried: 1\b`,
			`total number of retries: 1\b`,
		},
		"concurrent update with retrying",
		map[string]string{
			"001_pgbench_serialization": `
-- What's happening:
-- The first client starts the transaction with the isolation level Repeatable
-- Read:
--
-- BEGIN;
-- UPDATE xy SET y = ... WHERE x = 1;
--
-- The second client starts a similar transaction with the same isolation level:
--
-- BEGIN;
-- UPDATE xy SET y = ... WHERE x = 1;
-- <waiting for the first client>
--
-- The first client commits its transaction, and the second client gets a
-- serialization error.

\set delta random(-5000, 5000)

-- The second client will stop here
SELECT pg_advisory_lock(0);

-- Start transaction with concurrent update
BEGIN;
UPDATE xy SET y = y + :delta WHERE x = 1 AND pg_advisory_lock(1) IS NOT NULL;

-- Wait for the second client
DO $$
DECLARE
  exists boolean;
  waiters integer;
BEGIN
  -- The second client always comes in second, and the number of rows in the
  -- table first_client_table reflect this. Here the first client inserts a row,
  -- so the second client will see a non-empty table when repeating the
  -- transaction after the serialization error.
  SELECT EXISTS (SELECT * FROM first_client_table) INTO STRICT exists;
  IF NOT exists THEN
	-- Let the second client begin
	PERFORM pg_advisory_unlock(0);
	-- And wait until the second client tries to get the same lock
	LOOP
	  SELECT COUNT(*) INTO STRICT waiters FROM pg_locks WHERE
	  locktype = 'advisory' AND objsubid = 1 AND
	  ((classid::bigint << 32) | objid::bigint = 1::bigint) AND NOT granted;
	  IF waiters = 1 THEN
		INSERT INTO first_client_table VALUES (1);

		-- Exit loop
		EXIT;
	  END IF;
	END LOOP;
  END IF;
END$$;

COMMIT;
SELECT pg_advisory_unlock_all();
`,
		},
		"(?s)"+errPattern, part6SerializationErrMatch)

	// .pl 1679: Clean up
	p.safePSQL(`DELETE FROM first_client_table;`)

	// .pl 1681
	p.setEnv("PGOPTIONS", `-c default_transaction_isolation=read\ committed`)

	// .pl 1683: Deadlock error and retry

	// .pl 1686: Check that we have a deadlock error
	errPattern =
		`client (0|1) got an error in command (3|5) \(SQL\) of script 0; ` +
			`ERROR:  deadlock detected\b`

	// .pl 1690
	p.pgbench(
		"-n -c 2 -t 1 --max-tries 2 --verbose-errors",
		0,
		[]string{
			`processed: 2/2\b`,
			`number of transactions retried: 1\b`,
			`total number of retries: 1\b`,
		},
		[]string{errPattern},
		"deadlock with retrying",
		map[string]string{
			"001_pgbench_deadlock": `
-- What's happening:
-- The first client gets the lock 2.
-- The second client gets the lock 3 and tries to get the lock 2.
-- The first client tries to get the lock 3 and one of them gets a deadlock
-- error.
--
-- A client that does not get a deadlock error must hold a lock at the
-- transaction start. Thus in the end it releases all of its locks before the
-- client with the deadlock error starts a retry (we do not want any errors
-- again).

-- Since the client with the deadlock error has not released the blocking locks,
-- let's do this here.
SELECT pg_advisory_unlock_all();

-- The second client and the client with the deadlock error stop here
SELECT pg_advisory_lock(0);
SELECT pg_advisory_lock(1);

-- The second client and the client with the deadlock error always come after
-- the first and the number of rows in the table first_client_table reflects
-- this. Here the first client inserts a row, so in the future the table is
-- always non-empty.
DO $$
DECLARE
  exists boolean;
BEGIN
  SELECT EXISTS (SELECT * FROM first_client_table) INTO STRICT exists;
  IF exists THEN
	-- We are the second client or the client with the deadlock error

	-- The first client will take care by itself of this lock (see below)
	PERFORM pg_advisory_unlock(0);

	PERFORM pg_advisory_lock(3);

	-- The second client can get a deadlock here
	PERFORM pg_advisory_lock(2);
  ELSE
	-- We are the first client

	-- This code should not be used in a new transaction after an error
	INSERT INTO first_client_table VALUES (1);

	PERFORM pg_advisory_lock(2);
  END IF;
END$$;

DO $$
DECLARE
  num_rows integer;
  waiters integer;
BEGIN
  -- Check if we are the first client
  SELECT COUNT(*) FROM first_client_table INTO STRICT num_rows;
  IF num_rows = 1 THEN
	-- This code should not be used in a new transaction after an error
	INSERT INTO first_client_table VALUES (2);

	-- Let the second client begin
	PERFORM pg_advisory_unlock(0);
	PERFORM pg_advisory_unlock(1);

	-- Make sure the second client is ready for deadlock
	LOOP
	  SELECT COUNT(*) INTO STRICT waiters FROM pg_locks WHERE
	  locktype = 'advisory' AND
	  objsubid = 1 AND
	  ((classid::bigint << 32) | objid::bigint = 2::bigint) AND
	  NOT granted;

	  IF waiters = 1 THEN
	    -- Exit loop
		EXIT;
	  END IF;
	END LOOP;

	PERFORM pg_advisory_lock(0);
    -- And the second client took care by itself of the lock 1
  END IF;
END$$;

-- The first client can get a deadlock here
SELECT pg_advisory_lock(3);

SELECT pg_advisory_unlock_all();
`,
		})

	// .pl 1792: Clean up
	p.safePSQL(`DROP TABLE first_client_table, xy;`)

	// .pl 1795: Test --exit-on-abort
	p.safePSQL(`CREATE TABLE counter(i int); ` + `INSERT INTO counter VALUES (0);`)

	// .pl 1798
	p.pgbench(
		"-t 10 -c 2 -j 2 --exit-on-abort",
		2,
		[]string{},
		[]string{`division by zero`, `Run was aborted due to an error in thread`},
		"test --exit-on-abort",
		map[string]string{
			"001_exit_on_abort": `
update counter set i = i+1 returning i \gset
\if :i = 5
\set y 1/0
\endif
`,
		})

	// .pl 1814: Test copy in pgbench
	p.pgbench(
		"-t 10",
		2,
		[]string{},
		[]string{`COPY is not supported in pgbench, aborting`},
		"Test copy in script",
		map[string]string{
			"001_copy": ` COPY pgbench_accounts FROM stdin `,
		})

	// .pl 1825: Clean up
	p.safePSQL(`DROP TABLE counter;`)

	// .pl 1828: done
	p.safePSQL(`DROP TABLESPACE regress_pgbench_tap_1_ts`)
}

// part6PgbenchCustomStderr is p.pgbench (Cluster.pm pgbench →
// command_checks_all) with exactly one stderr assertion whose pattern RE2
// cannot express: errMatch decides it, and it is reported under the name
// command_checks_all would give it ("<name> stderr /<errPattern>/"). The
// assertion count is the same as p.pgbench with one stderr pattern.
func (p *pgb001) part6PgbenchCustomStderr(opts string, stat int, out []string, name string, files map[string]string, errPattern string, errMatch func(string) bool, args ...string) {
	p.t.Helper()
	cmdArgs := strings.Fields(opts)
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

	bin := filepath.Join(tapnode.BinDir(p.repo), "pgbench")
	p.t.Logf("# Running: %s %s", filepath.Base(bin), strings.Join(cmdArgs, " "))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, cmdArgs...)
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
	p.assert(errMatch(stderr), fmt.Sprintf("%s stderr /%s/", name, errPattern), "pattern "+errPattern, stderr)
}

var (
	part6SendingRE = regexp.MustCompile(`client (0|1) sending UPDATE xy SET y = y \+ -?\d+\b`)
	part6SerErrRE  = [2]*regexp.Regexp{
		regexp.MustCompile(`client 0 got an error in command 3 \(SQL\) of script 0; ERROR:  could not serialize access due to concurrent update\b`),
		regexp.MustCompile(`client 1 got an error in command 3 \(SQL\) of script 0; ERROR:  could not serialize access due to concurrent update\b`),
	}
)

// part6SerializationErrMatch reproduces the Perl match of
//
//	qr/(client (0|1) sending UPDATE xy SET y = y \+ -?\d+\b).*client \2 got an
//	error in command 3 \(SQL\) of script 0; ERROR:  could not serialize access
//	due to concurrent update\b.*\1/s
//
// Perl tries every start position of group 1. Group 1 is fixed by its start
// (\d+ is greedy and the following \b forbids a shorter digit run; -? cannot
// be skipped when a '-' precedes the digits), so for each occurrence of the
// sending line it suffices to find the FIRST error line for the same client
// after it (/s: .* crosses newlines) and then the same sending text anywhere
// after that error line — any later error line would only leave less room
// for the trailing \1.
func part6SerializationErrMatch(s string) bool {
	for _, m := range part6SendingRE.FindAllStringSubmatchIndex(s, -1) {
		g1 := s[m[0]:m[1]]
		client := s[m[2]:m[3]] // (0|1); the whole match is Perl group 1
		errRE := part6SerErrRE[0]
		if client == "1" {
			errRE = part6SerErrRE[1]
		}
		loc := errRE.FindStringIndex(s[m[1]:])
		if loc == nil {
			continue
		}
		if strings.Contains(s[m[1]+loc[1]:], g1) {
			return true
		}
	}
	return false
}
