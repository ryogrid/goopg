package testport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgbench001Part1 transcribes postgres/src/bin/pgbench/t/
// 001_pgbench_with_server.pl lines 47-292: the tablespace, concurrent OID
// generation, concurrent GRANT/VACUUM (TODO), connection errors, -i
// initialization, the builtin scripts, the threads probe and the custom
// scripts.
//
// Assertions: 91 =
//
//	concurrent OID generation       1+1+1 =  3
//	concurrent GRANT/VACUUM (TODO)  1+1+1 =  3
//	no such database                1+1+2 =  4
//	run without init                1+0+1 =  2
//	pgbench scale 1 initialization  1+1+4 =  6
//	check_data_state client-side            4
//	all-options initialization      1+1+8 = 10
//	pgbench --init-steps            1+1+8 = 10
//	check_data_state server-side            4
//	pgbench tpcb-like               1+5+1 =  7
//	pgbench simple update           1+5+1 =  7
//	pgbench select only             1+5+6 = 12
//	pgbench custom scripts          1+7+1 =  9
//	pgbench custom script (3)       1+3+1 =  5
//	pgbench custom script (4)       1+3+1 =  5
func (p *pgb001) pgbench001Part1() {
	p.t.Helper()

	// .pl 50-51: my $ts = $node->basedir . '/regress_pgbench_tap_1_ts_dir';
	// mkdir $ts or die "cannot create directory $ts";
	ts := p.basedir + "/regress_pgbench_tap_1_ts_dir"
	if err := os.Mkdir(ts, 0o777); err != nil {
		p.t.Fatalf("cannot create directory %s: %v", ts, err)
	}

	// .pl 53-55
	p.safePSQL("CREATE TABLESPACE regress_pgbench_tap_1_ts LOCATION '" + ts + "';")

	// .pl 59: my $labels = join ',', map { "'l$_'" } 1 .. 1000;
	labelList := make([]string, 0, 1000)
	for i := 1; i <= 1000; i++ {
		labelList = append(labelList, fmt.Sprintf("'l%d'", i))
	}
	labels := strings.Join(labelList, ",")
	// .pl 60-69
	p.pgbench(
		"--no-vacuum --client=5 --protocol=prepared --transactions=25",
		0,
		[]string{`processed: 125/125`},
		[]string{`^$`},
		"concurrent OID generation",
		map[string]string{
			"001_pgbench_concurrent_insert": "CREATE TYPE pg_temp.e AS ENUM (" + labels + "); DROP TYPE pg_temp.e;",
		})

	// .pl 75
	p.todoStart("PROC_IN_VACUUM scan breakage")
	// .pl 76
	p.safePSQL("CREATE TABLE ddl_target ()")
	// .pl 77-96
	p.pgbench(
		"--no-vacuum --client=5 --protocol=prepared --transactions=50",
		0,
		[]string{`processed: 250/250`},
		[]string{`^$`},
		"concurrent GRANT/VACUUM",
		map[string]string{
			"001_pgbench_grant@9": `
			DO $$
			BEGIN
				PERFORM pg_advisory_xact_lock(42);
				FOR i IN 1 .. 10 LOOP
					GRANT SELECT ON ddl_target TO PUBLIC;
					REVOKE SELECT ON ddl_target FROM PUBLIC;
				END LOOP;
			END
			$$;
`,
			"001_pgbench_vacuum_ddl_target@1": "VACUUM ddl_target;",
		})
	// .pl 97
	p.todoEnd()

	// .pl 100-108: Trigger various connection errors
	p.pgbench(
		"no-such-database",
		1,
		[]string{`^$`},
		[]string{
			`connection to server .* failed`,
			`FATAL:  database "no-such-database" does not exist`,
		},
		"no such database", nil)

	// .pl 110-113
	p.pgbench(
		"-S -t 1", 1, []string{},
		[]string{`Perhaps you need to do initialization`},
		"run without init", nil)

	// .pl 116-125: Initialize pgbench tables scale 1
	p.pgbench(
		"-i", 0,
		[]string{`^$`},
		[]string{
			`creating tables`,
			`vacuuming`,
			`creating primary keys`,
			`done in \d+\.\d\d s `,
		},
		"pgbench scale 1 initialization", nil)

	// .pl 128: check_data_state($node, 'client-side');
	p.checkDataState("client-side")

	// .pl 131-145: Again, with all possible options
	p.pgbench(
		"--initialize --init-steps=dtpvg --scale=1 --unlogged-tables --fillfactor=98 --foreign-keys --quiet --tablespace=regress_pgbench_tap_1_ts --index-tablespace=regress_pgbench_tap_1_ts --partitions=2 --partition-method=hash",
		0,
		[]string{`(?i)^$`},
		[]string{
			`dropping old tables`,
			`creating tables`,
			`creating 2 partitions`,
			`vacuuming`,
			`creating primary keys`,
			`creating foreign keys`,
			`(?!vacuuming)`, // no vacuum
			`done in \d+\.\d\d s `,
		},
		"pgbench scale 1 initialization", nil)

	// .pl 148-162: Test interaction of --init-steps with legacy step-selection options
	p.pgbench(
		"--initialize --init-steps=dtpvGvv --no-vacuum --foreign-keys --unlogged-tables --partitions=3",
		0,
		[]string{`^$`},
		[]string{
			`dropping old tables`,
			`creating tables`,
			`creating 3 partitions`,
			`creating primary keys`,
			`generating data \(server-side\)`,
			`creating foreign keys`,
			`(?!vacuuming)`, // no vacuum
			`done in \d+\.\d\d s `,
		},
		"pgbench --init-steps", nil)

	// .pl 165: check_data_state($node, 'server-side');
	p.checkDataState("server-side")

	// .pl 168-180: Run all builtin scripts, for a few transactions each
	p.pgbench(
		"--transactions=5 -Dfoo=bla --client=2 --protocol=simple --builtin=t"+
			" --connect -n -v -n",
		0,
		[]string{
			`builtin: TPC-B`,
			`clients: 2\b`,
			`processed: 10/10`,
			`mode: simple`,
			`maximum number of tries: 1`,
		},
		[]string{`^$`},
		"pgbench tpcb-like", nil)

	// .pl 182-193
	p.pgbench(
		"--transactions=20 --client=5 -M extended --builtin=si -C --no-vacuum -s 1",
		0,
		[]string{
			`builtin: simple update`,
			`clients: 5\b`,
			`threads: 1\b`,
			`processed: 100/100`,
			`mode: extended`,
		},
		[]string{`scale option ignored`},
		"pgbench simple update", nil)

	// .pl 195-209
	p.pgbench(
		"-t 100 -c 7 -M prepared -b se --debug",
		0,
		[]string{
			`builtin: select only`,
			`clients: 7\b`,
			`threads: 1\b`,
			`processed: 700/700`,
			`mode: prepared`,
		},
		[]string{
			`vacuum`, `client 0`, `client 1`, `sending`,
			`receiving`, `executing`,
		},
		"pgbench select only", nil)

	// .pl 211-218: check if threads are supported
	nthreads := 2
	{
		// run_log([ 'pgbench', '--jobs' => '2', '--bad-option' ], '2>' => \$stderr);
		// (run_log's result is not checked: not an assertion.)
		cmd := exec.Command(filepath.Join(tapnode.BinDir(p.repo), "pgbench"), "--jobs", "2", "--bad-option")
		cmd.Env = p.commandEnv()
		var se strings.Builder
		cmd.Stderr = &se
		_ = cmd.Run()
		stderr := se.String()
		if regexp.MustCompile(`threads are not supported on this platform`).MatchString(stderr) {
			nthreads = 1
		}
	}

	// .pl 220-249: run custom scripts
	p.pgbench(
		fmt.Sprintf("-t 100 -c 1 -j %d -M prepared -n", nthreads),
		0,
		[]string{
			`type: multiple scripts`,
			`mode: prepared`,
			`script 1: .*/001_pgbench_custom_script_1`,
			`weight: 2`,
			`script 2: .*/001_pgbench_custom_script_2`,
			`weight: 1`,
			`processed: 100/100`,
		},
		[]string{`^$`},
		"pgbench custom scripts",
		map[string]string{
			"001_pgbench_custom_script_1@1": `-- select only
\set aid random(1, :scale * 100000)
SELECT abalance::INTEGER AS balance
  FROM pgbench_accounts
  WHERE aid=:aid;
`,
			"001_pgbench_custom_script_2@2": `-- special variables
BEGIN;
\set foo 1
-- cast are needed for typing under -M prepared
SELECT :foo::INT + :scale::INT * :client_id::INT AS bla;
COMMIT;
`,
		})

	// .pl 251-270
	p.pgbench(
		"-n -t 10 -c 1 -M simple",
		0,
		[]string{
			`type: .*/001_pgbench_custom_script_3`,
			`processed: 10/10`,
			`mode: simple`,
		},
		[]string{`^$`},
		"pgbench custom script",
		map[string]string{
			"001_pgbench_custom_script_3": `-- select only variant
\set aid random(1, :scale * 100000)
BEGIN;
SELECT abalance::INTEGER AS balance
  FROM pgbench_accounts
  WHERE aid=:aid;
COMMIT;
`,
		})

	// .pl 272-291
	p.pgbench(
		"-n -t 10 -c 2 -M extended",
		0,
		[]string{
			`type: .*/001_pgbench_custom_script_4`,
			`processed: 20/20`,
			`mode: extended`,
		},
		[]string{`^$`},
		"pgbench custom script",
		map[string]string{
			"001_pgbench_custom_script_4": `-- select only variant
\set aid random(1, :scale * 100000)
BEGIN;
SELECT abalance::INTEGER AS balance
  FROM pgbench_accounts
  WHERE aid=:aid;
COMMIT;
`,
		})
}
