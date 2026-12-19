package testport

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgbench002Assertions is the number of assertions
// postgres/src/bin/pgbench/t/002_pgbench_no_server.pl makes against PG
// 18.3 (prove: Tests=208).
const pgbench002Assertions = 208

// perlSplitWS is Perl split(/\s+/, $s): a leading whitespace run yields a
// leading empty field, trailing empty fields are dropped, and an empty
// string yields an empty list.
func perlSplitWS(s string) []string {
	fields := regexp.MustCompile(`\s+`).Split(s, -1)
	for len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	return fields
}

// TestPort_Pgbench002NoServer is the faithful M0095-0004i port of
// postgres/src/bin/pgbench/t/002_pgbench_no_server.pl, transcribed in
// order over the Test::More mirror in pgbench_001_harness_test.go (with no
// node: PostgreSQL::Test::Utils only). Every assertion is made in .pl
// order and counted ("tap pgbench 002: a/n").
func TestPort_Pgbench002NoServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	// .pl 15-21: $testdir = "$tmp_check/t_${testname}_stuff"; mkdir $testdir
	testdir := t.TempDir()
	p := &pgb001{t: t, repo: repo, basedir: testdir, env: map[string]string{}}
	defer func() {
		t.Logf("tap pgbench 002 %s: %d/%d assertions passed (%d reached, %d TODO passed)",
			t.Name(), p.passed, pgbench002Assertions, p.seen, p.todoPassed)
		if !t.Failed() && p.seen != pgbench002Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, pgbench002Assertions)
		}
	}()
	bin := filepath.Join(tapnode.BinDir(repo), "pgbench")

	// .pl 24-32: sub pgbench
	pgbench := func(opts string, stat int, out, errs []string, name string) {
		t.Helper()
		p.commandChecksAll(bin, perlSplitWS(opts), stat, out, errs, name)
	}

	// .pl 35-58: sub pgbench_scripts
	weight := regexp.MustCompile(`@\d+$`)
	pgbenchScripts := func(opts string, stat int, out, errs []string, name string, files map[string]string) {
		t.Helper()
		cmd := perlSplitWS(opts)
		if files != nil {
			names := make([]string, 0, len(files))
			for fn := range files {
				names = append(names, fn)
			}
			sort.Strings(names)
			for _, fn := range names {
				filename := testdir + "/" + fn
				// cleanup file weight if any
				filename = weight.ReplaceAllString(filename, "")
				// cleanup from prior runs
				_ = os.Remove(filename)
				// append_to_file($filename, $$files{$fn})
				f, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
				if err != nil {
					t.Fatalf("could not open %s: %v", filename, err)
				}
				if _, err := f.WriteString(files[fn]); err != nil {
					t.Fatalf("could not write %s: %v", filename, err)
				}
				if err := f.Close(); err != nil {
					t.Fatalf("could not close %s: %v", filename, err)
				}
				cmd = append(cmd, "--file", filename)
			}
		}
		p.commandChecksAll(bin, cmd, stat, out, errs, name)
	}

	// .pl 64-227: Option various errors
	type optionTest struct {
		name, opts string
		errChecks  []string
	}
	options := []optionTest{
		// name, options, stderr checks
		{
			"bad option",
			"-h home -p 5432 -U calvin ---debug --bad-option",
			[]string{`--help.*more information`},
		},
		{
			"no file",
			"-f no-such-file",
			[]string{`could not open file "no-such-file":`},
		},
		{
			"no builtin",
			"-b no-such-builtin",
			[]string{`no builtin script .* "no-such-builtin"`},
		},
		{
			"invalid weight",
			"--builtin=select-only@one",
			[]string{`invalid weight specification: \@one`},
		},
		{
			"invalid weight",
			"-b select-only@-1",
			[]string{`weight spec.* out of range .*: -1`},
		},
		{"too many scripts", strings.Repeat("-S ", 129), []string{`at most 128 SQL scripts`}},
		{
			"bad #clients", "-c three",
			[]string{`invalid value "three" for option -c/--clients`},
		},
		{
			"bad #threads", "-j eleven",
			[]string{`invalid value "eleven" for option -j/--jobs`},
		},
		{
			"bad scale", "-i -s two",
			[]string{`invalid value "two" for option -s/--scale`},
		},
		{
			"invalid #transactions",
			"-t zil", []string{`invalid value "zil" for option -t/--transactions`},
		},
		{
			"invalid duration",
			"-T ten", []string{`invalid value "ten" for option -T/--time`},
		},
		{
			"-t XOR -T",
			"-N -l --aggregate-interval=5 --log-prefix=notused -t 1000 -T 1",
			[]string{`specify either `},
		},
		{
			"-T XOR -t",
			"-P 1 --progress-timestamp -l --sampling-rate=0.001 -T 10 -t 1000",
			[]string{`specify either `},
		},
		{"bad variable", "--define foobla", []string{`invalid variable definition`}},
		{"invalid fillfactor", "-F 1", []string{`-F/--fillfactor must be in range`}},
		{"invalid query mode", "-M no-such-mode", []string{`invalid query mode`}},
		{
			"invalid progress", "--progress=0",
			[]string{`-P/--progress must be in range`},
		},
		{"invalid rate", "--rate=0.0", []string{`invalid rate limit`}},
		{"invalid latency", "--latency-limit=0.0", []string{`invalid latency limit`}},
		{
			"invalid sampling rate", "--sampling-rate=0",
			[]string{`invalid sampling rate`},
		},
		{
			"invalid aggregate interval",
			"--aggregate-interval=-3",
			[]string{`--aggregate-interval must be in range`},
		},
		{
			"weight zero",
			"-b se@0 -b si@0 -b tpcb@0",
			[]string{`weight must not be zero`},
		},
		{"init vs run", "-i -S", []string{`cannot be used in initialization`}},
		{"run vs init", "-S -F 90", []string{`cannot be used in benchmarking`}},
		{"ambiguous builtin", "-b s", []string{`ambiguous`}},
		{
			"--progress-timestamp => --progress", "--progress-timestamp",
			[]string{`allowed only under`},
		},
		{
			"-I without init option",
			"-I dtg",
			[]string{`cannot be used in benchmarking mode`},
		},
		{
			"invalid init step",
			"-i -I dta",
			[]string{
				`unrecognized initialization step`,
				`Allowed step characters are`,
			},
		},
		{
			"bad random seed",
			"--random-seed=one",
			[]string{
				`unrecognized random seed option "one"`,
				`Expecting an unsigned integer, "time" or "rand"`,
				`error while setting random seed from --random-seed option`,
			},
		},
		{
			"bad partition method",
			"-i --partition-method=BAD",
			[]string{`"range"`, `"hash"`, `"BAD"`},
		},
		{
			"bad partition number",
			"-i --partitions -1",
			[]string{`--partitions must be in range`},
		},
		{
			"partition method without partitioning",
			"-i --partition-method=hash",
			[]string{`partition-method requires greater than zero --partitions`},
		},
		{
			"bad maximum number of tries",
			"--max-tries -10",
			[]string{`invalid number of maximum tries: "-10"`},
		},
		{
			"an infinite number of tries",
			"--max-tries 0",
			[]string{
				`an unlimited number of transaction tries can only be used with --latency-limit or a duration`,
			},
		},

		// logging sub-options
		{
			"sampling => log", "--sampling-rate=0.01",
			[]string{`log sampling .* only when`},
		},
		{
			"sampling XOR aggregate",
			"-l --sampling-rate=0.1 --aggregate-interval=3",
			[]string{`sampling .* aggregation .* cannot be used at the same time`},
		},
		{
			"aggregate => log", "--aggregate-interval=3",
			[]string{`aggregation .* only when`},
		},
		{"log-prefix => log", "--log-prefix=x", []string{`prefix .* only when`}},
		{
			"duration & aggregation",
			"-l -T 1 --aggregate-interval=3",
			[]string{`aggr.* not be higher`},
		},
		{
			"duration % aggregation",
			"-l -T 5 --aggregate-interval=3",
			[]string{`multiple`},
		},
	}

	// .pl 229-234
	for _, o := range options {
		pgbench(o.opts, 1, []string{`^$`}, o.errChecks,
			"pgbench option error: "+o.name)
	}

	// .pl 236-247: Help
	pgbench(
		"--help", 0,
		[]string{
			`benchmarking tool for PostgreSQL`,
			`Usage`,
			`Initialization options:`,
			`Common options:`,
			`Report bugs to`,
		},
		[]string{`^$`},
		"pgbench help")

	// .pl 249-250: Version
	pgbench("-V", 0, []string{`^pgbench .PostgreSQL. `}, []string{`^$`}, "pgbench version")

	// .pl 252-261: list of builtins
	pgbench(
		"-b list",
		0,
		[]string{`^$`},
		[]string{
			`Available builtin scripts:`, `tpcb-like`,
			`simple-update`, `select-only`,
		},
		"pgbench builtin list")

	// .pl 263-272: builtin listing
	pgbench(
		"--show-script se",
		0,
		[]string{`^$`},
		[]string{
			`select-only: `, `SELECT abalance FROM pgbench_accounts WHERE`,
			`(?!UPDATE)`, `(?!INSERT)`,
		},
		"pgbench builtin listing")

	// .pl 274-377
	type scriptTest struct {
		name  string
		err   []string
		files map[string]string
	}
	scriptTests := []scriptTest{
		// name, err, { file => contents }
		{
			"missing endif",
			[]string{`\\if without matching \\endif`},
			map[string]string{"if-noendif.sql": `\if 1`},
		},
		{
			"missing if on elif",
			[]string{`\\elif without matching \\if`},
			map[string]string{"elif-noif.sql": `\elif 1`},
		},
		{
			"missing if on else",
			[]string{`\\else without matching \\if`},
			map[string]string{"else-noif.sql": `\else`},
		},
		{
			"missing if on endif",
			[]string{`\\endif without matching \\if`},
			map[string]string{"endif-noif.sql": `\endif`},
		},
		{
			"elif after else",
			[]string{`\\elif after \\else`},
			map[string]string{"else-elif.sql": "\\if 1\n\\else\n\\elif 0\n\\endif"},
		},
		{
			"else after else",
			[]string{`\\else after \\else`},
			map[string]string{"else-else.sql": "\\if 1\n\\else\n\\else\n\\endif"},
		},
		{
			"if syntax error",
			[]string{`syntax error in command "if"`},
			map[string]string{"if-bad.sql": "\\if\n\\endif\n"},
		},
		{
			"elif syntax error",
			[]string{`syntax error in command "elif"`},
			map[string]string{"elif-bad.sql": "\\if 0\n\\elif +\n\\endif\n"},
		},
		{
			"else syntax error",
			[]string{`unexpected argument in command "else"`},
			map[string]string{"else-bad.sql": "\\if 0\n\\else BAD\n\\endif\n"},
		},
		{
			"endif syntax error",
			[]string{`unexpected argument in command "endif"`},
			map[string]string{"endif-bad.sql": "\\if 0\n\\endif BAD\n"},
		},
		{
			"not enough arguments for least",
			[]string{`at least one argument expected \(least\)`},
			map[string]string{"bad-least.sql": "\\set i least()\n"},
		},
		{
			"not enough arguments for greatest",
			[]string{`at least one argument expected \(greatest\)`},
			map[string]string{"bad-greatest.sql": "\\set i greatest()\n"},
		},
		{
			"not enough arguments for hash",
			[]string{`unexpected number of arguments \(hash\)`},
			map[string]string{"bad-hash-1.sql": "\\set i hash()\n"},
		},
		{
			"too many arguments for hash",
			[]string{`unexpected number of arguments \(hash\)`},
			map[string]string{"bad-hash-2.sql": "\\set i hash(1,2,3)\n"},
		},
		// overflow
		{
			"bigint overflow 1",
			[]string{`bigint constant overflow`},
			map[string]string{"overflow-1.sql": "\\set i 100000000000000000000\n"},
		},
		{
			"double overflow 2",
			[]string{`double constant overflow`},
			map[string]string{"overflow-2.sql": "\\set d 1.0E309\n"},
		},
		{
			"double overflow 3",
			[]string{`double constant overflow`},
			map[string]string{"overflow-3.sql": "\\set d .1E310\n"},
		},
		{
			"set i",
			[]string{`set i 1 `, `\^ error found here`},
			map[string]string{"set_i_op": "\\set i 1 +\n"},
		},
		{
			"not enough arguments to permute",
			[]string{`unexpected number of arguments \(permute\)`},
			map[string]string{"bad-permute-1.sql": "\\set i permute(1)\n"},
		},
		{
			"too many arguments to permute",
			[]string{`unexpected number of arguments \(permute\)`},
			map[string]string{"bad-permute-2.sql": "\\set i permute(1, 2, 3, 4)\n"},
		},
	}

	// .pl 379-384
	for _, st := range scriptTests {
		pgbenchScripts("", 1, []string{`^$`}, st.err, "pgbench option error: "+st.name,
			st.files)
	}

	// .pl 386: done_testing();
}
