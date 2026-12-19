package testport

import (
	"fmt"
	"math/rand"
	"strings"
)

// pgbench001Part4 transcribes postgres/src/bin/pgbench/t/
// 001_pgbench_with_server.pl lines 721-1215: "# random determinism when
// seeded" through "# Working \startpipeline in prepared query mode with
// serializable" (seeded random, backslash commands, \gset/\aset, pipelines).
//
// Assertions: 77 =
//
//	seeded loop 2*(1+1+1)=6; psql oks 6                           -> 12
//	backslash 1+3+1=5; gset 1+2+6=9; gset two rows 1+2+1=4         -> 30
//	aset 1+2+2=5; aset empty 1+2+2=5                               -> 40
//	pipeline, pipeline_sync, pipeline_prep 3 each = 9              -> 49
//	pipeline_2..7 2 each = 12; set_local_1..3 2 each = 6           -> 67
//	reindex_1/2, vacuum_1/2, subtrans, lock_1/2 1 each = 7         -> 74
//	serializable 1+2=3                                             -> 77
func (p *pgb001) pgbench001Part4() {
	// .pl 721: random determinism when seeded
	p.safePSQL(`CREATE UNLOGGED TABLE seeded_random(seed INT8 NOT NULL, rand TEXT NOT NULL, val INTEGER NOT NULL);`)

	// .pl 727: same value to check for determinism
	seed := fmt.Sprint(rand.Intn(1000000000))
	for _, i := range []int{1, 2} {
		// .pl 730
		p.pgbench(
			"--random-seed="+seed+" -t 1",
			0,
			[]string{`processed: 1/1`},
			[]string{`setting random seed to ` + seed + `\b`},
			"random seeded with "+seed,
			map[string]string{
				fmt.Sprintf("001_pgbench_random_seed_%d", i): `-- test random functions
\set ur random(1000, 1999)
\set er random_exponential(2000, 2999, 2.0)
\set gr random_gaussian(3000, 3999, 3.0)
\set zr random_zipfian(4000, 4999, 1.5)
INSERT INTO seeded_random(seed, rand, val) VALUES
  (:random_seed, 'uniform', :ur),
  (:random_seed, 'exponential', :er),
  (:random_seed, 'gaussian', :gr),
  (:random_seed, 'zipfian', :zr);
`,
			})
	}

	// .pl 752: check that all runs generated the same 4 values
	ret, out, errOut := p.psql(`SELECT seed, rand, val, COUNT(*) FROM seeded_random GROUP BY seed, rand, val`)

	// .pl 756
	p.ok(ret == 0, "psql seeded_random count ok")
	// .pl 757
	p.ok(errOut == "", "psql seeded_random count stderr is empty")
	// .pl 758
	p.ok(perlMatch(perlRE(p.t, `\b`+seed+`\|uniform\|1\d\d\d\|2`), out),
		"psql seeded_random count uniform")
	// .pl 760
	p.ok(perlMatch(perlRE(p.t, `\b`+seed+`\|exponential\|2\d\d\d\|2`), out),
		"psql seeded_random count exponential")
	// .pl 762
	p.ok(perlMatch(perlRE(p.t, `\b`+seed+`\|gaussian\|3\d\d\d\|2`), out),
		"psql seeded_random count gaussian")
	// .pl 764
	p.ok(perlMatch(perlRE(p.t, `\b`+seed+`\|zipfian\|4\d\d\d\|2`), out),
		"psql seeded_random count zipfian")

	// .pl 767
	p.safePSQL(`DROP TABLE seeded_random;`)

	// .pl 769: backslash commands
	p.pgbench(
		"-t 1", 0,
		[]string{
			`type: .*/001_pgbench_backslash_commands`,
			`processed: 1/1`,
			`shell-echo-output`,
		},
		[]string{`command=8.: int 1\b`},
		"pgbench backslash commands",
		map[string]string{
			"001_pgbench_backslash_commands": `-- run set
\set zero 0
\set one 1.0
-- sleep
\sleep :one ms
\sleep 100 us
\sleep 0 s
\sleep :zero
-- setshell and continuation
\setshell another_one\
  echo \
    :one
\set n debug(:another_one)
-- shell
\shell echo shell-echo-output
`,
		})

	// .pl 797: working \gset
	p.pgbench(
		"-t 1", 0,
		[]string{`type: .*/001_pgbench_gset`, `processed: 1/1`},
		[]string{
			`command=3.: int 0\b`,
			`command=5.: int 1\b`,
			`command=6.: int 2\b`,
			`command=8.: int 3\b`,
			`command=10.: int 4\b`,
			`command=12.: int 5\b`,
		},
		"pgbench gset command",
		map[string]string{
			"001_pgbench_gset": `-- test gset
-- no columns
SELECT \gset
-- one value
SELECT 0 AS i0 \gset
\set i debug(:i0)
-- two values
SELECT 1 AS i1, 2 AS i2 \gset
\set i debug(:i1)
\set i debug(:i2)
-- with prefix
SELECT 3 AS i3 \gset x_
\set i debug(:x_i3)
-- overwrite existing variable
SELECT 0 AS i4, 4 AS i4 \gset
\set i debug(:i4)
-- work on the last SQL command under \;
\; \; SELECT 0 AS i5 \; SELECT 5 AS i5 \; \; \gset
\set i debug(:i5)
`,
		})
	// .pl 832: \gset cannot accept more than one row, causing command to fail.
	p.pgbench(
		"-t 1", 2,
		[]string{`type: .*/001_pgbench_gset_two_rows`, `processed: 0/1`},
		[]string{`expected one row, got 2\b`},
		"pgbench gset command with two rows",
		map[string]string{
			"001_pgbench_gset_two_rows": `
SELECT 5432 AS fail UNION SELECT 5433 ORDER BY 1 \gset
`,
		})

	// .pl 844: working \aset
	// Valid cases.
	p.pgbench(
		"-t 1", 0,
		[]string{`type: .*/001_pgbench_aset`, `processed: 1/1`},
		[]string{`command=3.: int 8\b`, `command=4.: int 7\b`},
		"pgbench aset command",
		map[string]string{
			"001_pgbench_aset": `
-- test aset, which applies to a combined query
\; SELECT 6 AS i6 \; SELECT 7 AS i7 \; \aset
-- unless it returns more than one row, last is kept
SELECT 8 AS i6 UNION SELECT 9 ORDER BY 1 DESC \aset
\set i debug(:i6)
\set i debug(:i7)
`,
		})
	// .pl 861: Empty result set with \aset, causing command to fail.
	p.pgbench(
		"-t 1", 2,
		[]string{`type: .*/001_pgbench_aset_empty`, `processed: 0/1`},
		[]string{
			`undefined variable \"i8\"`,
			`evaluation of meta-command failed\b`,
		},
		"pgbench aset command with empty result",
		map[string]string{
			"001_pgbench_aset_empty": `
-- empty result
\; SELECT 5432 AS i8 WHERE FALSE \; \aset
\set i debug(:i8)
`,
		})

	// .pl 878: Working \startpipeline
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{`type: .*/001_pgbench_pipeline`, `actually processed: 1/1`},
		[]string{},
		`working \startpipeline`,
		map[string]string{
			"001_pgbench_pipeline": `
-- test startpipeline
\startpipeline
` + strings.Repeat("select 1;\n", 10) + `
\endpipeline
`,
		})

	// .pl 893: Working \startpipeline with \syncpipeline
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{`type: .*/001_pgbench_pipeline_sync`, `actually processed: 1/1`},
		[]string{},
		`working \startpipeline with \syncpipeline`,
		map[string]string{
			"001_pgbench_pipeline_sync": `
-- test startpipeline
\startpipeline
select 1;
\syncpipeline
\syncpipeline
select 2;
\syncpipeline
select 3;
\endpipeline
`,
		})

	// .pl 914: Working \startpipeline in prepared query mode
	p.pgbench(
		"-t 1 -n -M prepared",
		0,
		[]string{`type: .*/001_pgbench_pipeline_prep`, `actually processed: 1/1`},
		[]string{},
		`working \startpipeline`,
		map[string]string{
			"001_pgbench_pipeline_prep": `
-- test startpipeline
\startpipeline
\endpipeline
\startpipeline
` + strings.Repeat("select 1;\n", 10) + `
\endpipeline
`,
		})

	// .pl 931: Try \startpipeline twice
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{`already in pipeline mode`},
		`error: call \startpipeline twice`,
		map[string]string{
			"001_pgbench_pipeline_2": `
-- startpipeline twice
\startpipeline
\startpipeline
`,
		})

	// .pl 945: Try to end a pipeline that hasn't started
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{`not in pipeline mode`},
		`error: \endpipeline with no start`,
		map[string]string{
			"001_pgbench_pipeline_3": `
-- pipeline not started
\endpipeline
`,
		})

	// .pl 958: Try \gset in pipeline mode
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{`gset is not allowed in pipeline mode`},
		`error: \gset not allowed in pipeline mode`,
		map[string]string{
			"001_pgbench_pipeline_4": `
\startpipeline
select 1 \gset f
\endpipeline
`,
		})

	// .pl 972: Try \startpipeline without \endpipeline in a single transaction
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{`end of script reached with pipeline open`},
		`error: call \startpipeline without \endpipeline in a single transaction`,
		map[string]string{
			"001_pgbench_pipeline_5": `
-- startpipeline only with single transaction
\startpipeline
`,
		})

	// .pl 985: Try \startpipeline without \endpipeline
	p.pgbench(
		"-t 2 -n -M extended",
		2,
		[]string{},
		[]string{`end of script reached with pipeline open`},
		`error: call \startpipeline without \endpipeline`,
		map[string]string{
			"001_pgbench_pipeline_6": `
-- startpipeline only
\startpipeline
`,
		})

	// .pl 998: Try \startpipeline with \syncpipeline without \endpipeline
	p.pgbench(
		"-t 2 -n -M extended",
		2,
		[]string{},
		[]string{`end of script reached with pipeline open`},
		`error: call \startpipeline and \syncpipeline without \endpipeline`,
		map[string]string{
			"001_pgbench_pipeline_7": `
-- startpipeline with \syncpipeline only
\startpipeline
\syncpipeline
`,
		})

	// .pl 1012: Try SET LOCAL as first pipeline command.  This succeeds and the first
	// command is not executed inside an implicit transaction block, causing
	// a WARNING.
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{},
		[]string{`WARNING:  SET LOCAL can only be used in transaction blocks`},
		"SET LOCAL outside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_set_local_1": `
\startpipeline
SET LOCAL statement_timeout='1h';
\endpipeline
`,
		})

	// .pl 1029: Try SET LOCAL as second pipeline command.  This succeeds and the second
	// command does not cause a WARNING to be generated.
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{},
		[]string{`^$`},
		"SET LOCAL inside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_set_local_2": `
\startpipeline
SELECT 1;
SET LOCAL statement_timeout='1h';
\endpipeline
`,
		})

	// .pl 1047: Try SET LOCAL with \syncpipeline.  This succeeds and the command
	// launched after the sync is outside the implicit transaction block
	// of the pipeline, causing a WARNING.
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{},
		[]string{`WARNING:  SET LOCAL can only be used in transaction blocks`},
		`SET LOCAL and \syncpipeline`,
		map[string]string{
			"001_pgbench_pipeline_set_local_3": `
\startpipeline
SELECT 1;
\syncpipeline
SET LOCAL statement_timeout='1h';
\endpipeline
`,
		})

	// .pl 1066: Try REINDEX CONCURRENTLY as first pipeline command.  This succeeds
	// as the first command is outside the implicit transaction block of
	// a pipeline.
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{},
		[]string{},
		"REINDEX CONCURRENTLY outside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_reindex_1": `
\startpipeline
REINDEX TABLE CONCURRENTLY pgbench_accounts;
SELECT 1;
\endpipeline
`,
		})

	// .pl 1083: Try REINDEX CONCURRENTLY as second pipeline command.  This fails
	// as the second command is inside an implicit transaction block.
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{},
		"error: REINDEX CONCURRENTLY inside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_reindex_2": `
\startpipeline
SELECT 1;
REINDEX TABLE CONCURRENTLY pgbench_accounts;
\endpipeline
`,
		})

	// .pl 1099: Try VACUUM as first pipeline command.  Like REINDEX CONCURRENTLY, this
	// succeeds as this is outside the implicit transaction block of a pipeline.
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{},
		[]string{},
		"VACUUM outside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_vacuum_1": `
\startpipeline
VACUUM pgbench_accounts;
\endpipeline
`,
		})

	// .pl 1114: Try VACUUM as second pipeline command.  This fails, as the second command
	// of a pipeline is inside an implicit transaction block.
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{},
		"error: VACUUM inside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_vacuum_2": `
\startpipeline
SELECT 1;
VACUUM pgbench_accounts;
\endpipeline
`,
		})

	// .pl 1130: Try subtransactions in a pipeline.  These are forbidden in implicit
	// transaction blocks.
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{},
		"error: subtransactions not allowed in pipeline",
		map[string]string{
			"001_pgbench_pipeline_subtrans": `
\startpipeline
SAVEPOINT a;
SELECT 1;
ROLLBACK TO SAVEPOINT a;
SELECT 2;
\endpipeline
`,
		})

	// .pl 1148: Try LOCK TABLE as first pipeline command.  This fails as LOCK is outside
	// an implicit transaction block.
	p.pgbench(
		"-t 1 -n -M extended",
		2,
		[]string{},
		[]string{},
		"error: LOCK TABLE outside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_lock_1": `
\startpipeline
LOCK pgbench_accounts;
SELECT 1;
\endpipeline
`,
		})

	// .pl 1164: Try LOCK TABLE as second pipeline command.  This succeeds as LOCK is inside
	// an implicit transaction block.
	p.pgbench(
		"-t 1 -n -M extended",
		0,
		[]string{},
		[]string{},
		"LOCK TABLE inside implicit transaction block of pipeline",
		map[string]string{
			"001_pgbench_pipeline_lock_2": `
\startpipeline
SELECT 1;
LOCK pgbench_accounts;
\endpipeline
`,
		})

	// .pl 1180: Working \startpipeline in prepared query mode with serializable
	p.pgbench(
		"-c4 -t 10 -n -M prepared",
		0,
		[]string{
			`type: .*/001_pgbench_pipeline_serializable`,
			`actually processed: (\d+)/\1`, // backreference: the harness's perlLike
		},
		[]string{},
		`working \startpipeline with serializable`,
		map[string]string{
			"001_pgbench_pipeline_serializable": `
-- test startpipeline with serializable
\startpipeline
BEGIN ISOLATION LEVEL SERIALIZABLE;
` + strings.Repeat("select 1;\n", 10) + `
END;
\endpipeline
`,
		})
}
