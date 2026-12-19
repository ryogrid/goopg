package testport

// pgbench001Part2 transcribes postgres/src/bin/pgbench/t/001_pgbench_with_server.pl
// lines 293-433: "# Verify server logging of query parameters." through
// "# Restore default logging config" and its reload.
func (p *pgb001) pgbench001Part2() {
	// Assertions: 6 pgbench calls x (1 + 0 out + 2 err) = 18,
	// plus 1 unlike + 2 like = 3; total 18 + 3 = 21.

	// Verify server logging of query parameters.
	// (This doesn't really belong here, but pgbench is a convenient way
	// to issue commands using extended query mode with parameters.)

	// 1. Logging neither with errors nor with statements
	// .pl 298:
	p.appendConf("log_min_duration_statement = 0\n" +
		"log_parameter_max_length = 0\n" +
		"log_parameter_max_length_on_error = 0")
	// .pl 302:
	p.reload()
	// .pl 303:
	p.pgbench(
		"-n -t1 -c1 -M prepared",
		2,
		[]string{},
		[]string{
			`ERROR:  invalid input syntax for type json`,
			`(?!unnamed portal with parameters)`,
		},
		"server parameter logging",
		map[string]string{
			"001_param_1": `select '{ invalid ' as value \gset
select $$'Valame Dios!' dijo Sancho; 'no le dije yo a vuestra merced que mirase bien lo que hacia?'$$ as long \gset
select column1::jsonb from (values (:value), (:long)) as q;
`,
		})
	// .pl 318:
	log := p.logContents()
	// .pl 319:
	p.unlike(
		log,
		`DETAIL:  Parameters: \$1 = '\{ invalid ',`,
		"no parameters logged")
	// .pl 323:
	log = ""

	// 2. Logging truncated parameters on error, full with statements
	// .pl 326:
	p.appendConf("log_parameter_max_length = -1\n" +
		"log_parameter_max_length_on_error = 64")
	// .pl 329:
	p.reload()
	// .pl 330:
	p.pgbench(
		"-n -t1 -c1 -M prepared",
		2,
		[]string{},
		[]string{
			`ERROR:  division by zero`,
			`CONTEXT:  unnamed portal with parameters: \$1 = '1', \$2 = NULL`,
		},
		"server parameter logging",
		map[string]string{
			"001_param_2": `select '1' as one \gset
SELECT 1 / (random() / 2)::int, :one::int, :two::int;
`,
		})
	// .pl 344:
	p.pgbench(
		"-n -t1 -c1 -M prepared",
		2,
		[]string{},
		[]string{
			`ERROR:  invalid input syntax for type json`,
			`(?m)CONTEXT:  JSON data, line 1: \{ invalid\.\.\.[\r\n]+unnamed portal with parameters: \$1 = '\{ invalid ', \$2 = '''Valame Dios!'' dijo Sancho; ''no le dije yo a vuestra merced que \.\.\.'`,
		},
		"server parameter logging",
		map[string]string{
			"001_param_3": `select '{ invalid ' as value \gset
select $$'Valame Dios!' dijo Sancho; 'no le dije yo a vuestra merced que mirase bien lo que hacia?'$$ as long \gset
select column1::jsonb from (values (:value), (:long)) as q;
`,
		})
	// .pl 359:
	log = p.logContents()
	// .pl 360:
	p.like(
		log,
		`DETAIL:  Parameters: \$1 = '\{ invalid ', \$2 = '''Valame Dios!'' dijo Sancho; ''no le dije yo a vuestra merced que mirase bien lo que hacia\?'''`,
		"parameter report does not truncate")
	// .pl 364:
	log = ""

	// 3. Logging full parameters on error, truncated with statements
	// .pl 367:
	p.appendConf("log_min_duration_statement = -1\n" +
		"log_parameter_max_length = 7\n" +
		"log_parameter_max_length_on_error = -1")
	// .pl 371:
	p.reload()
	// .pl 372:
	p.pgbench(
		"-n -t1 -c1 -M prepared",
		2,
		[]string{},
		[]string{
			`ERROR:  division by zero`,
			`CONTEXT:  unnamed portal with parameters: \$1 = '1', \$2 = NULL`,
		},
		"server parameter logging",
		map[string]string{
			"001_param_4": `select '1' as one \gset
SELECT 1 / (random() / 2)::int, :one::int, :two::int;
`,
		})

	// .pl 387:
	p.appendConf("log_min_duration_statement = 0")
	// .pl 388:
	p.reload()
	// .pl 389:
	p.pgbench(
		"-n -t1 -c1 -M prepared",
		2,
		[]string{},
		[]string{
			`ERROR:  invalid input syntax for type json`,
			`(?m)CONTEXT:  JSON data, line 1: \{ invalid\.\.\.[\r\n]+unnamed portal with parameters: \$1 = '\{ invalid ', \$2 = '''Valame Dios!'' dijo Sancho; ''no le dije yo a vuestra merced que mirase bien lo que hacia\?'`,
		},
		"server parameter logging",
		map[string]string{
			"001_param_5": `select '{ invalid ' as value \gset
select $$'Valame Dios!' dijo Sancho; 'no le dije yo a vuestra merced que mirase bien lo que hacia?'$$ as long \gset
select column1::jsonb from (values (:value), (:long)) as q;
`,
		})
	// .pl 404:
	log = p.logContents()
	// .pl 405:
	p.like(
		log,
		`DETAIL:  Parameters: \$1 = '\{ inval\.\.\.', \$2 = '''Valame\.\.\.'`,
		"parameter report truncates")
	// .pl 409:
	log = ""
	_ = log

	// Check that bad parameters are reported during typinput phase of BIND
	// .pl 412:
	p.pgbench(
		"-n -t1 -c1 -M prepared",
		2,
		[]string{},
		[]string{
			`ERROR:  invalid input syntax for type smallint: "1a"`,
			`CONTEXT:  unnamed portal parameter \$2 = '1a'`,
		},
		"server parameter logging",
		map[string]string{
			"001_param_6": `select 42 as value1, '1a' as value2 \gset
select :value1::smallint, :value2::smallint;
`,
		})

	// Restore default logging config
	// .pl 428:
	p.appendConf("log_min_duration_statement = -1\n" +
		"log_parameter_max_length_on_error = 0\n" +
		"log_parameter_max_length = -1")
	// .pl 432:
	p.reload()
}
