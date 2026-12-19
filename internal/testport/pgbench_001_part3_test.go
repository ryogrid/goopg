package testport

// pgbench001Part3 transcribes postgres/src/bin/pgbench/t/001_pgbench_with_server.pl
// lines 434-720: "# test expressions" and "# test nested \if constructs".
func (p *pgb001) pgbench001Part3() {
	// Assertions: 76 =
	//   pgbench expressions: 1 status + 2 stdout + 70 stderr (seed + 69 command=) = 73
	//   nested ifs:          1 status + 1 stdout + 1 stderr                      = 3

	// .pl 434: test expressions
	p.pgbench(
		`--random-seed=5432 -t 1 -Dfoo=-10.1 -Dbla=false -Di=+3 -Dn=null -Dt=t -Df=of -Dd=1.0`,
		0,
		[]string{`type: .*/001_pgbench_expressions`, `processed: 1/1`},
		[]string{
			`setting random seed to 5432\b`,

			// After explicit seeding, the four random checks (1-3,20) are
			// deterministic; but see also magic values in checks 111,113.
			`command=1.: int 17\b`,   // uniform random
			`command=2.: int 104\b`,  // exponential random
			`command=3.: int 1498\b`, // gaussian random
			`command=4.: int 4\b`,
			`command=5.: int 5\b`,
			`command=6.: int 6\b`,
			`command=7.: int 7\b`,
			`command=8.: int 8\b`,
			`command=9.: int 9\b`,
			`command=10.: int 10\b`,
			`command=11.: int 11\b`,
			`command=12.: int 12\b`,
			`command=15.: double 15\b`,
			`command=16.: double 16\b`,
			`command=17.: double 17\b`,
			`command=20.: int 3\b`, // zipfian random
			`command=21.: double -27\b`,
			`command=22.: double 1024\b`,
			`command=23.: double 1\b`,
			`command=24.: double 1\b`,
			`command=25.: double -0.125\b`,
			`command=26.: double -0.125\b`,
			`command=27.: double -0.00032\b`,
			`command=28.: double 8.50705917302346e\+0?37\b`,
			`command=29.: double 1e\+0?30\b`,
			`command=30.: boolean false\b`,
			`command=31.: boolean true\b`,
			`command=32.: int 32\b`,
			`command=33.: int 33\b`,
			`command=34.: double 34\b`,
			`command=35.: int 35\b`,
			`command=36.: int 36\b`,
			`command=37.: double 37\b`,
			`command=38.: int 38\b`,
			`command=39.: int 39\b`,
			`command=40.: boolean true\b`,
			`command=41.: null\b`,
			`command=42.: null\b`,
			`command=43.: boolean true\b`,
			`command=44.: boolean true\b`,
			`command=45.: boolean true\b`,
			`command=46.: int 46\b`,
			`command=47.: boolean true\b`,
			`command=48.: boolean true\b`,
			`command=49.: int -5817877081768721676\b`,
			`command=50.: boolean true\b`,
			`command=51.: int -7793829335365542153\b`,
			`command=52.: int -?\d+\b`,
			`command=53.: boolean true\b`,
			`command=65.: int 65\b`,
			`command=74.: int 74\b`,
			`command=83.: int 83\b`,
			`command=86.: int 86\b`,
			`command=93.: int 93\b`,
			`command=95.: int 0\b`,
			`command=96.: int 1\b`,                    // :scale
			`command=97.: int 0\b`,                    // :client_id
			`command=98.: int 5432\b`,                 // :random_seed
			`command=99.: int -9223372036854775808\b`, // min int
			`command=100.: int 9223372036854775807\b`, // max int
			// pseudorandom permutation tests
			`command=101.: boolean true\b`,
			`command=102.: boolean true\b`,
			`command=103.: boolean true\b`,
			`command=104.: boolean true\b`,
			`command=105.: boolean true\b`,
			`command=109.: boolean true\b`,
			`command=110.: boolean true\b`,
			`command=111.: boolean true\b`,
			`command=113.: boolean true\b`,
		},
		"pgbench expressions",
		map[string]string{
			"001_pgbench_expressions": `-- integer functions
\set i1 debug(random(10, 19))
\set i2 debug(random_exponential(100, 199, 10.0))
\set i3 debug(random_gaussian(1000, 1999, 10.0))
\set i4 debug(abs(-4))
\set i5 debug(greatest(5, 4, 3, 2))
\set i6 debug(11 + least(-5, -4, -3, -2))
\set i7 debug(int(7.3))
-- integer arithmetic and bit-wise operators
\set i8 debug(17 / (4|1) + ( 4 + (7 >> 2)))
\set i9 debug(- (3 * 4 - (-(~ 1) + -(~ 0))) / -1 + 3 % -1)
\set ia debug(10 + (0 + 0 * 0 - 0 / 1))
\set ib debug(:ia + :scale)
\set ic debug(64 % (((2 + 1 * 2 + (1 # 2) | 4 * (2 & 11)) - (1 << 2)) + 2))
-- double functions and operators
\set d1 debug(sqrt(+1.5 * 2.0) * abs(-0.8E1))
\set d2 debug(double(1 + 1) * (-75.0 / :foo))
\set pi debug(pi() * 4.9)
\set d4 debug(greatest(4, 2, -1.17) * 4.0 * Ln(Exp(1.0)))
\set d5 debug(least(-5.18, .0E0, 1.0/0) * -3.3)
-- reset variables
\set i1 0
\set d1 false
-- yet another integer function
\set id debug(random_zipfian(1, 9, 1.3))
--- pow and power
\set poweri debug(pow(-3,3))
\set powerd debug(pow(2.0,10))
\set poweriz debug(pow(0,0))
\set powerdz debug(pow(0.0,0.0))
\set powernegi debug(pow(-2,-3))
\set powernegd debug(pow(-2.0,-3.0))
\set powernegd2 debug(power(-5.0,-5.0))
\set powerov debug(pow(9223372036854775807, 2))
\set powerov2 debug(pow(10,30))
-- comparisons and logical operations
\set c0 debug(1.0 = 0.0 and 1.0 != 0.0)
\set c1 debug(0 = 1 Or 1.0 = 1)
\set c4 debug(case when 0 < 1 then 32 else 0 end)
\set c5 debug(case when true then 33 else 0 end)
\set c6 debug(case when false THEN -1 when 1 = 1 then 13 + 19 + 2.0 end )
\set c7 debug(case when (1 > 0) and (1 >= 0) and (0 < 1) and (0 <= 1) and (0 != 1) and (0 = 0) and (0 <> 1) then 35 else 0 end)
\set c8 debug(CASE \
                WHEN (1.0 > 0.0) AND (1.0 >= 0.0) AND (0.0 < 1.0) AND (0.0 <= 1.0) AND \
                     (0.0 != 1.0) AND (0.0 = 0.0) AND (0.0 <> 1.0) AND (0.0 = 0.0) \
                  THEN 36 \
                  ELSE 0 \
              END)
\set c9 debug(CASE WHEN NOT FALSE THEN 3 * 12.3333334 END)
\set ca debug(case when false then 0 when 1-1 <> 0 then 1 else 38 end)
\set cb debug(10 + mod(13 * 7 + 12, 13) - mod(-19 * 11 - 17, 19))
\set cc debug(NOT (0 > 1) AND (1 <= 1) AND NOT (0 >= 1) AND (0 < 1) AND \
    NOT (false and true) AND (false OR TRUE) AND (NOT :f) AND (NOT FALSE) AND \
    NOT (NOT TRUE))
-- NULL value and associated operators
\set n0 debug(NULL + NULL * exp(NULL))
\set n1 debug(:n0)
\set n2 debug(NOT (:n0 IS NOT NULL OR :d1 IS NULL))
\set n3 debug(:n0 IS NULL AND :d1 IS NOT NULL AND :d1 NOTNULL)
\set n4 debug(:n0 ISNULL AND NOT :n0 IS TRUE AND :n0 IS NOT FALSE)
\set n5 debug(CASE WHEN :n IS NULL THEN 46 ELSE NULL END)
-- use a variables of all types
\set n6 debug(:n IS NULL AND NOT :f AND :t)
-- conditional truth
\set cs debug(CASE WHEN 1 THEN TRUE END AND CASE WHEN 1.0 THEN TRUE END AND CASE WHEN :n THEN NULL ELSE TRUE END)
-- hash functions
\set h0 debug(hash(10, 5432))
\set h1 debug(:h0 = hash_murmur2(10, 5432))
\set h3 debug(hash_fnv1a(10, 5432))
\set h4 debug(hash(10))
\set h5 debug(hash(10) = hash(10, :default_seed))
-- lazy evaluation
\set zy 0
\set yz debug(case when :zy = 0 then -1 else (1 / :zy) end)
\set yz debug(case when :zy = 0 or (1 / :zy) < 0 then -1 else (1 / :zy) end)
\set yz debug(case when :zy > 0 and (1 / :zy) < 0 then (1 / :zy) else 1 end)
-- substitute variables of all possible types
\set v0 NULL
\set v1 TRUE
\set v2 5432
\set v3 -54.21E-2
SELECT :v0, :v1, :v2, :v3;
-- if tests
\set nope 0
\if 1 > 0
\set id debug(65)
\elif 0
\set nope 1
\else
\set nope 1
\endif
\if 1 < 0
\set nope 1
\elif 1 > 0
\set ie debug(74)
\else
\set nope 1
\endif
\if 1 < 0
\set nope 1
\elif 1 < 0
\set nope 1
\else
\set if debug(83)
\endif
\if 1 = 1
\set ig debug(86)
\elif 0
\set nope 1
\endif
\if 1 = 0
\set nope 1
\elif 1 <> 0
\set ih debug(93)
\endif
-- must be zero if false branches where skipped
\set nope debug(:nope)
-- check automatic variables
\set sc debug(:scale)
\set ci debug(:client_id)
\set rs debug(:random_seed)
-- minint constant parsing
\set min debug(-9223372036854775808)
\set max debug(-(:min + 1))
-- parametric pseudorandom permutation function
\set t debug(permute(0, 2) + permute(1, 2) = 1)
\set t debug(permute(0, 3) + permute(1, 3) + permute(2, 3) = 3)
\set t debug(permute(0, 4) + permute(1, 4) + permute(2, 4) + permute(3, 4) = 6)
\set t debug(permute(0, 5) + permute(1, 5) + permute(2, 5) + permute(3, 5) + permute(4, 5) = 10)
\set t debug(permute(0, 16) + permute(1, 16) + permute(2, 16) + permute(3, 16) + \
             permute(4, 16) + permute(5, 16) + permute(6, 16) + permute(7, 16) + \
             permute(8, 16) + permute(9, 16) + permute(10, 16) + permute(11, 16) + \
             permute(12, 16) + permute(13, 16) + permute(14, 16) + permute(15, 16) = 120)
-- random sanity checks
\set size random(2, 1000)
\set v random(0, :size - 1)
\set p permute(:v, :size)
\set t debug(0 <= :p and :p < :size and :p = permute(:v + :size, :size) and :p <> permute(:v + 1, :size))
-- actual values
\set t debug(permute(:v, 1) = 0)
\set t debug(permute(0, 2, 5431) = 0 and permute(1, 2, 5431) = 1 and \
             permute(0, 2, 5433) = 1 and permute(1, 2, 5433) = 0)
-- check permute's portability across architectures
\set size debug(:max - 10)
\set t debug(permute(:size-1, :size, 5432) = 520382784483822430 and \
             permute(:size-2, :size, 5432) = 1143715004660802862 and \
             permute(:size-3, :size, 5432) = 447293596416496998 and \
             permute(:size-4, :size, 5432) = 916527772266572956 and \
             permute(:size-5, :size, 5432) = 2763809008686028849 and \
             permute(:size-6, :size, 5432) = 8648551549198294572 and \
             permute(:size-7, :size, 5432) = 4542876852200565125)
`,
		})

	// .pl 670: test nested \if constructs
	p.pgbench(
		`--no-vacuum --client=1 --exit-on-abort --transactions=1`,
		0,
		[]string{`actually processed`},
		[]string{`^$`},
		"nested ifs",
		map[string]string{
			"pgbench_nested_if": `
			\if false
				SELECT 1 / 0;
				\if true
					SELECT 1 / 0;
				\elif true
					SELECT 1 / 0;
				\else
					SELECT 1 / 0;
				\endif
				SELECT 1 / 0;
			\elif false
				\if true
					SELECT 1 / 0;
				\elif true
					SELECT 1 / 0;
				\else
					SELECT 1 / 0;
				\endif
			\else
				\if false
					SELECT 1 / 0;
				\elif false
					SELECT 1 / 0;
				\else
					SELECT 'correct';
				\endif
			\endif
			\if true
				SELECT 'correct';
			\else
				\if true
					SELECT 1 / 0;
				\elif true
					SELECT 1 / 0;
				\else
					SELECT 1 / 0;
				\endif
			\endif
		`,
		})
}
