package testport

import "strings"

// pgb001ErrorCase is one row of the .pl's @errors table:
// [ test name, expected status, expected stderr, script, no_prepare ].
type pgb001ErrorCase struct {
	name      string
	status    int
	re        []string
	script    string
	noPrepare bool
}

// pgbench001Part5 transcribes .pl lines 1216-1476: the @errors table
// ("trigger many expression errors") and the `for my $e (@errors)` loop.
//
// Assertions: 53 cases, each pgbench call = 1 (status) + 1 (stdout) +
// len(re) (stderr); 51 cases have one stderr pattern and 2 cases ('sql
// syntax error', 'sleep missing arg') have two, so 53*2 + 51*1 + 2*2 = 161.
func (p *pgb001) pgbench001Part5() {
	// .pl 1216-1458: my @errors = (...)
	errorCases := []pgb001ErrorCase{

		// SQL
		// .pl 1222
		{
			"sql syntax error",
			2,
			[]string{
				`ERROR:  syntax error`,
				`prepared statement .* does not exist`,
			},
			`-- SQL syntax error
    SELECT 1 + ;
`, false,
		},
		// .pl 1233
		{
			"sql too many args", 1,
			[]string{`statement has too many arguments.*\b255\b`},
			`-- MAX_ARGS=256 for prepared
\set i 0
SELECT LEAST(` + strings.Join(pgb001Part5RepeatList(`:i`, 256), ", ") + `)`, false,
		},

		// SHELL
		// .pl 1242
		{
			"shell bad command", 2,
			[]string{`\(shell\) .* meta-command failed`}, `\shell no-such-command`, false,
		},
		// .pl 1246
		{
			"shell undefined variable", 2,
			[]string{`undefined variable ":nosuchvariable"`},
			`-- undefined variable in shell
\shell echo ::foo :nosuchvariable
`, false,
		},
		// .pl 1252
		{"shell missing command", 1, []string{`missing command `}, `\shell`, false},
		// .pl 1254
		{
			"shell too many args", 1, []string{`too many arguments in command "shell"`},
			`-- 256 arguments to \shell
\shell echo ` + strings.Join(pgb001Part5RepeatList(`arg`, 255), " "), false,
		},

		// SET
		// .pl 1261
		{
			"set syntax error", 1,
			[]string{`syntax error in command "set"`}, `\set i 1 +`, false,
		},
		// .pl 1265
		{
			"set no such function", 1,
			[]string{`unexpected function name`}, `\set i noSuchFunction()`, false,
		},
		// .pl 1269
		{
			"set invalid variable name", 2,
			[]string{`invalid variable name`}, `\set . 1`, false,
		},
		// .pl 1272
		{"set division by zero", 2, []string{`division by zero`}, `\set i 1/0`, false},
		// .pl 1274
		{
			"set undefined variable",
			2,
			[]string{`undefined variable "nosuchvariable"`},
			`\set i :nosuchvariable`, false,
		},
		// .pl 1279
		{"set unexpected char", 1, []string{`unexpected character .;.`}, `\set i ;`, false},
		// .pl 1281
		{
			"set too many args",
			2,
			[]string{`too many function arguments`},
			`\set i least(0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16)`, false,
		},
		// .pl 1287
		{
			"set empty random range", 2,
			[]string{`empty range given to random`}, `\set i random(5,3)`, false,
		},
		// .pl 1291
		{
			"set random range too large", 2,
			[]string{`random range is too large`}, `\set i random(:minint, :maxint)`, false,
		},
		// .pl 1295
		{
			"set gaussian param too small",
			2,
			[]string{`gaussian param.* at least 2`},
			`\set i random_gaussian(0, 10, 1.0)`, false,
		},
		// .pl 1301
		{
			"set exponential param greater 0",
			2,
			[]string{`exponential parameter must be greater `},
			`\set i random_exponential(0, 10, 0.0)`, false,
		},
		// .pl 1307
		{
			"set zipfian param to 1",
			2,
			[]string{`zipfian parameter must be in range \[1\.001, 1000\]`},
			`\set i random_zipfian(0, 10, 1)`, false,
		},
		// .pl 1313
		{
			"set zipfian param too large",
			2,
			[]string{`zipfian parameter must be in range \[1\.001, 1000\]`},
			`\set i random_zipfian(0, 10, 1000000)`, false,
		},
		// .pl 1319
		{
			"set non numeric value", 2,
			[]string{`malformed variable "foo" value: "bla"`}, `\set i :foo + 1`, false,
		},
		// .pl 1322
		{"set no expression", 1, []string{`syntax error`}, `\set i`, false},
		// .pl 1323: qr{missing argument}i
		{"set missing argument", 1, []string{`(?i)missing argument`}, `\set`, false},
		// .pl 1325
		{
			"set not a bool", 2,
			[]string{`cannot coerce double to boolean`}, `\set b NOT 0.0`, false,
		},
		// .pl 1329
		{
			"set not an int", 2,
			[]string{`cannot coerce boolean to int`}, `\set i TRUE + 2`, false,
		},
		// .pl 1333
		{
			"set not a double", 2,
			[]string{`cannot coerce boolean to double`}, `\set d ln(TRUE)`, false,
		},
		// .pl 1337
		{
			"set case error",
			1,
			[]string{`syntax error in command "set"`},
			`\set i CASE TRUE THEN 1 ELSE 0 END`, false,
		},
		// .pl 1343
		{
			"set random error", 2,
			[]string{`cannot coerce boolean to int`}, `\set b random(FALSE, TRUE)`, false,
		},
		// .pl 1347
		{
			"set number of args mismatch", 1,
			[]string{`unexpected number of arguments`}, `\set d ln(1.0, 2.0))`, false,
		},
		// .pl 1351
		{
			"set at least one arg", 1,
			[]string{`at least one argument expected`}, `\set i greatest())`, false,
		},

		// SET: ARITHMETIC OVERFLOW DETECTION
		// .pl 1357
		{
			"set double to int overflow", 2,
			[]string{`double to int overflow for 100`}, `\set i int(1E32)`, false,
		},
		// .pl 1361
		{
			"set bigint add overflow", 2,
			[]string{`int add out`}, `\set i (1<<62) + (1<<62)`, false,
		},
		// .pl 1365
		{
			"set bigint sub overflow",
			2, []string{`int sub out`}, `\set i 0 - (1<<62) - (1<<62) - (1<<62)`, false,
		},
		// .pl 1369
		{
			"set bigint mul overflow", 2,
			[]string{`int mul out`}, `\set i 2 * (1<<62)`, false,
		},
		// .pl 1373
		{
			"set bigint div out of range", 2,
			[]string{`bigint div out of range`}, `\set i :minint / -1`, false,
		},

		// SETSHELL
		// .pl 1379
		{
			"setshell not an int", 2,
			[]string{`command must return an integer`}, `\setshell i echo -n one`, false,
		},
		// .pl 1382
		{"setshell missing arg", 1, []string{`missing argument `}, `\setshell var`, false},
		// .pl 1384
		{
			"setshell no such command", 2,
			[]string{`could not read result `}, `\setshell var no-such-command`, false,
		},

		// SLEEP
		// .pl 1390
		{
			"sleep undefined variable", 2,
			[]string{`sleep: undefined variable`}, `\sleep :nosuchvariable`, false,
		},
		// .pl 1394
		{
			"sleep too many args", 1,
			[]string{`too many arguments`}, `\sleep too many args`, false,
		},
		// .pl 1398
		{
			"sleep missing arg", 1,
			[]string{`missing argument`, `\\sleep`}, `\sleep`, false,
		},
		// .pl 1402
		{
			"sleep unknown unit", 1,
			[]string{`unrecognized time unit`}, `\sleep 1 week`, false,
		},

		// MISC
		// .pl 1408
		{
			"misc invalid backslash command", 1,
			[]string{`invalid command .* "nosuchcommand"`}, `\nosuchcommand`, false,
		},
		// .pl 1411
		{"misc empty script", 1, []string{`empty command list for script`}, ``, false},
		// .pl 1413
		{
			"bad boolean", 2,
			[]string{`malformed variable.*trueXXX`}, `\set b :badtrue or true`, false,
		},
		// .pl 1417
		{
			"invalid permute size",
			2,
			[]string{`permute size parameter must be greater than zero`},
			`\set i permute(0, 0)`, false,
		},

		// GSET
		// .pl 1425
		{
			"gset no row", 2,
			[]string{`expected one row, got 0\b`}, `SELECT WHERE FALSE \gset`, false,
		},
		// .pl 1428
		{"gset alone", 1, []string{`gset must follow an SQL command`}, `\gset`, false},
		// .pl 1430
		{
			"gset no SQL", 1,
			[]string{`gset must follow an SQL command`}, `\set i +1
\gset`, false,
		},
		// .pl 1435
		{
			"gset too many arguments", 1,
			[]string{`too many arguments`}, `SELECT 1 \gset a b`, false,
		},
		// .pl 1439
		{
			"gset after gset", 1,
			[]string{`gset must follow an SQL command`}, `SELECT 1 AS i \gset
\gset`, false,
		},
		// .pl 1444
		{
			"gset non SELECT",
			2,
			[]string{`expected one row, got 0`},
			`DROP TABLE IF EXISTS no_such_table \gset`, false,
		},
		// .pl 1450
		{
			"gset bad default name", 2,
			[]string{`error storing into variable \?column\?`}, `SELECT 1 \gset`, false,
		},
		// .pl 1454
		{
			"gset bad name",
			2,
			[]string{`error storing into variable bad name!`},
			`SELECT 1 AS "bad name!" \gset`, false,
		},
	}

	// .pl 1460: for my $e (@errors)
	for _, e := range errorCases {
		// .pl 1463: $status != 0 or die
		if e.status == 0 {
			p.t.Fatalf("invalid expected status for test %q", e.name)
		}
		// .pl 1464-1465: $n = '001_pgbench_error_' . $name; $n =~ s/ /_/g
		n := strings.ReplaceAll("001_pgbench_error_"+e.name, " ", "_")
		// .pl 1466-1474
		opts := "-n -t 1 -Dfoo=bla -Dnull=null -Dtrue=true -Done=1 -Dzero=0.0 -Dbadtrue=trueXXX" +
			" -Dmaxint=9223372036854775807 -Dminint=-9223372036854775808"
		if !e.noPrepare {
			opts += " -M prepared"
		}
		out := `processed: 0/1`
		if e.status == 1 {
			out = `^$`
		}
		p.pgbench(opts, e.status, []string{out}, e.re,
			"pgbench script error: "+e.name,
			map[string]string{n: e.script})
	}
}

// pgb001Part5RepeatList is Perl `(LIST) x N` for a one-element list.
func pgb001Part5RepeatList(s string, n int) []string {
	l := make([]string, n)
	for i := range l {
		l[i] = s
	}
	return l
}
