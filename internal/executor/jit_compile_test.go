package executor

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The programs of planScanProgram, run by jit.Interpreter, are compared with the
// evaluation in Go: a row that the program accepts or rejects is one that Go accepts or
// rejects without an error, with the same column values. Where Go has an error, the
// program says redo.

// jitChecker compares one scan after another and counts.
type jitChecker struct {
	ctx    *Context
	damage *rand.Rand // if set, damages the pages

	scans, whole, leading    int
	passed, rejected, redone int
	errors                   int // rows for which Go has an error
	external                 int // rows with values out of line
}

// check compares the scans of a query. It returns the program of the last one, or nil and
// what has been refused.
func (c *jitChecker) check(t testing.TB, sql string) (p *scanProgram, refused string) {
	t.Helper()
	advanceStmtCounter(c.ctx)
	stmts, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	plan, err := optimizer.Plan(stmts[0], c.ctx.Catalog)
	if e := (*optimizer.PlanError)(nil); errors.As(err, &e) && e.Code == "22003" {
		return nil, "" // an overflow of literals
	}
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	op, err := Build(plan)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	for _, scan := range seqScans(op) {
		if err := scan.Open(c.ctx); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		p, refused = c.checkScan(t, sql, scan)
		if err := scan.Close(); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return p, refused
}

func (c *jitChecker) checkScan(t testing.TB, sql string, scan *seqScanOp) (*scanProgram, string) {
	t.Helper()
	read := scan.skipReadSet()
	if read == nil {
		read = slices.Repeat([]bool{true}, len(scan.cols))
	}
	p, refused := planScanProgram(c.ctx, scan.pfSlab, scan.pfIdx, scan.qual, scan.cols, scan.colInfo, read)
	c.scans++
	defer func(poison, disabled bool) {
		seqScanDeformPoison, skipColumnRunDisabled = poison, disabled
	}(seqScanDeformPoison, skipColumnRunDisabled)
	seqScanDeformPoison, skipColumnRunDisabled = true, true // tells a NULL from a column that is stepped over
	if p == nil {
		return nil, refused
	}
	if len(p.rest) == 0 {
		c.whole++
	} else if p.conjuncts > 0 {
		c.leading++
	}
	if !p.loadParams(c.ctx) {
		t.Fatalf("%s: the parameters are not of the types of the program", sql)
	}
	code, err := testJitProvider.Compile(p.prog, 0, &jit.Instrumentation{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := (&jit.Kernel{Program: p.prog, Code: code}).NewState(p.values)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	defer st.Free()

	quals := conjunctsOf(scan.pfSlab, scan.pfIdx, scan.qual)
	if len(quals) != p.conjuncts+len(p.rest) {
		t.Fatalf("%s: %d conjuncts, %d compiled and %d not", sql, len(quals), p.conjuncts, len(p.rest))
	}
	for i, idx := range p.rest {
		if quals[p.conjuncts+i].idx != idx {
			t.Fatalf("%s: the rest is %v", sql, p.rest)
		}
	}
	if !p.extracts {
		read = nil // the scan decodes the row that is accepted
	}
	for blk := range scan.nBlocks {
		slot, err := c.ctx.Pool.Pin(storage.BufferTag{Rel: scan.rel, Block: blk})
		if err != nil {
			t.Fatal(err)
		}
		page := slices.Clone(slot.Page())
		c.ctx.Pool.Unpin(slot)
		scan.vis = scan.vis[:0]
		if _, err := scan.collectVisible(page); err != nil {
			t.Fatal(err)
		}
		if len(scan.vis) == 0 {
			continue
		}
		if c.damage != nil {
			damagePage(c.damage, page, scan.vis)
		}
		sel := st.Run(page, unsafe.Pointer(&scan.vis[0]), 0, len(scan.vis))
		k := 0
		for i := range scan.vis {
			row, passes, err := scanInGo(scan, quals[:p.conjuncts], read, page, &scan.vis[i])
			if err != nil {
				c.errors++
			}
			if scan.vis[i].external {
				c.external++
			}
			at := func() string { return fmt.Sprintf("%s: block %d, row %d %+v", sql, blk, i, scan.vis[i]) }
			switch {
			case k == len(sel) || int(sel[k]&^jit.SelRedo) != i:
				c.rejected++
				if passes || err != nil {
					t.Fatalf("%s: rejected, but Go says %v, %v\n%v", at(), passes, err, p.prog)
				}
				continue
			case sel[k]&jit.SelRedo != 0:
				c.redone++
			default:
				c.passed++
				if !passes || err != nil {
					t.Fatalf("%s: accepted, but Go says %v, %v\n%v", at(), passes, err, p.prog)
				}
				for j, col := range p.results {
					if got := p.jitDatum(st, j, k, page, scan.sctx); !sameDatum(got, row[col]) {
						t.Fatalf("%s: column %s is %+v, not %+v", at(), scan.cols[col].Name, got, row[col])
					}
				}
			}
			k++
		}
		if k != len(sel) {
			t.Fatalf("%s: selected %v of %d rows", sql, sel, len(scan.vis))
		}
		scan.sctx.Reset()
	}
	return p, refused
}

type jitConjunct struct {
	idx  int32
	expr optimizer.Expr
}

func conjunctsOf(slab exprTreeSlab, idx int32, e optimizer.Expr) []jitConjunct {
	if idx == noExpr {
		return nil
	}
	if n := &slab[idx]; n.Kind == ExprBinaryOp && parser.OpCode(n.payload[0]) == parser.OpAnd {
		x := e.(*optimizer.BinaryOp)
		return append(conjunctsOf(slab, n.childA, x.Left), conjunctsOf(slab, n.childB, x.Right)...)
	}
	return []jitConjunct{{idx, e}}
}

// goRow evaluates the qual and the columns of a tuple as a scan without a program does,
// but reads a column only when it is needed. As in PostgreSQL, the value of a column that
// is only tested for NULL may be damaged, and an error in one that is not reached is none.
type goRow struct {
	scan         *seqScanOp
	info         []colTypeInfo
	natts        int
	data, bitmap []byte
	tested       []bool // the columns that a NULL test names
}

// decode reads the columns that read marks, all before column to.
func (r *goRow) decode(read []bool, to int) (Row, error) {
	for i := range r.info {
		r.info[i].skip = !read[i]
	}
	row := make(Row, len(r.info))
	_, err := decodeRowRangeInfo(row, r.scan.cols, r.info, r.data, r.bitmap, r.natts, r.scan.sctx, array.DefaultOutputStyle(), 0, to, 0)
	return row, err
}

func (r *goRow) IsNull(col int) bool { return r.Get(col).IsNull() }

func (r *goRow) Get(col int) Datum {
	read := make([]bool, len(r.info))
	read[col] = true
	row, err := r.decode(read, col+1)
	if err != nil && r.tested[col] {
		read[col] = false
		if row, err = r.decode(read, col+1); err == nil {
			return NewBoolDatum(true)
		}
	}
	if err != nil {
		panic(err)
	}
	return row[col]
}

func scanInGo(scan *seqScanOp, quals []jitConjunct, read []bool, page []byte, v *visibleTuple) (row Row, passes bool, err error) {
	defer func() {
		if r := recover(); r != nil { // the tuple is damaged
			row, passes, err = nil, false, fmt.Errorf("panic: %v", r)
		}
	}()
	data, bitmap := v.body(page)
	r := &goRow{scan: scan, info: slices.Clone(scan.colInfo), natts: int(v.natts), data: data, bitmap: bitmap}
	for _, q := range quals {
		own, to := make([]bool, len(scan.cols)), 0
		r.tested = make([]bool, len(scan.cols))
		optimizer.WalkExprDeep(q.expr, func(e optimizer.Expr) {
			if n, ok := e.(*optimizer.IsNullExpr); ok {
				if c, ok := n.Operand.(*optimizer.ColumnRef); ok {
					r.tested[c.Index] = true
				}
			} else if c, ok := e.(*optimizer.ColumnRef); ok {
				own[c.Index], to = true, max(to, c.Index+1)
			}
		})
		var slot SlotView = r
		if row, err := r.decode(own, to); err == nil {
			slot = rowSlotView(row) // the usual form
		}
		d, err := evalFastExpr(scan.pfSlab, q.idx, slot, scan.ctx)
		if err != nil || d.Kind != KindBool || !d.BoolValue() {
			return nil, false, err
		}
	}
	if read == nil {
		return nil, true, nil
	}
	last := len(read)
	for last > 0 && !read[last-1] {
		last--
	}
	row, err = r.decode(read, last)
	return row, err == nil, err
}

func sameDatum(a, b Datum) bool {
	if a.IsNull() || b.IsNull() {
		return a.IsNull() && b.IsNull()
	}
	if a.Kind != b.Kind {
		return false
	}
	if a.Kind == KindString {
		return a.StringValue() == b.StringValue()
	}
	return a.Int == b.Int && a.Scale == b.Scale && a.Flags == b.Flags && a.TimeSub == b.TimeSub
}

// damagePage changes some of the tuples: bytes, the length, the number of attributes, the
// place of the bitmap.
func damagePage(rnd *rand.Rand, page []byte, rows []visibleTuple) {
	for i := range rows {
		v := &rows[i]
		for range rnd.Intn(3) {
			switch size := int(v.end - v.data); rnd.Intn(8) {
			case 0:
				v.natts = uint16(rnd.Intn(30))
			case 1:
				v.end = v.data + uint16(rnd.Intn(size+1))
			case 2:
				if v.bitmap != 0 {
					page[v.bitmap+uint16(rnd.Intn(3))] ^= 1 << rnd.Intn(8)
				}
			case 3:
				if v.bitmap == 0 {
					v.bitmap = v.data - uint16(rnd.Intn(5))
				}
			default:
				if size > 0 {
					page[int(v.data)+rnd.Intn(min(size, 120))] = []byte{0, 1, 2, 3, 5, 18, 0x80, 0xC0, byte(rnd.Intn(256))}[rnd.Intn(9)]
				}
			}
		}
	}
}

// jitProgramFixture makes the table jq, which has all supported types and others between them.
func jitProgramFixture(t *testing.T) *Context {
	t.Helper()
	ctx := deformW8Fixture(t)
	run := func(sql string) { runSQL(t, ctx, sql) }
	run(`CREATE TABLE jq (i4 int4 NOT NULL, b bool, i2 int2, x text, i8 int8, n numeric, gone text, n2 numeric(12,2), d date, ts timestamp,
		ch "char", tz timestamptz, v varchar(20), c char(12), nm name, u uuid, o oid, f float8, iv interval, ia int[], c1 char, d2 date, n3 numeric(30,20), i4b int4)`)
	run(`INSERT INTO jq SELECT x % 40 - 20, nullif(x % 3, 2) = 0, nullif(x % 7, 3),
		CASE x % 6 WHEN 0 THEN repeat('long ', 600) WHEN 1 THEN 'a  ' WHEN 2 THEN '' WHEN 3 THEN 'MAIL' WHEN 4 THEN repeat('y', 150) END,
		nullif(x % 31 - 15, 2), round(nullif(x % 23, 5) / 4.0, 2), 'g' || x, (x % 600) / 100.0,
		nullif(DATE '2020-01-01' + x % 40, DATE '2020-01-09'), TIMESTAMP '2020-01-01' + x % 40 * interval '1 day' + x % 2 * interval '1 hour',
		(ARRAY['a','b',''])[1 + x % 3]::"char", TIMESTAMPTZ '2020-01-01' + x % 50 * interval '1 day', nullif('v' || x % 9, 'v4'),
		nullif((ARRAY['MAIL','SHIP','AIR','RE G','x/y'])[1 + x % 5], 'AIR'), 'n' || x % 11, '00000000-0000-0000-0000-000000000001', x % 9, x % 5,
		x % 5 * interval '1 day', ARRAY[x, 2], (ARRAY['N','R',NULL])[1 + x % 3], DATE '2020-01-01' + x % 13, x % 5, x % 8
		FROM generate_series(1, 400) x`)
	for _, row := range []string{
		"(i4, n, d, ts, tz, x, c) VALUES (1, 'NaN', 'infinity', '-infinity', 'infinity', 'q', '')",
		"(i4, n, d, ts, tz, x, c) VALUES (2, 'Infinity', '-infinity', 'infinity', '-infinity', '', ' ')",
		"(i4, n, d, ts, x, c) VALUES (3, 12345678901234567890123456789, '5874897-12-31', '294276-12-31', NULL, NULL)",
		"(i4, n, d, ts) VALUES (4, -0.00000000000000000001, '4714-11-24 BC', '4714-11-24 BC')",
		"(i4, i2, i8, n, n3) VALUES (2147483647, 32767, 9223372036854775807, 9223372036854775807, 0.00000000000000000001)",
		"(i4, i2, i8, n, n3) VALUES (-2147483648, -32768, -9223372036854775808, -9223372036854775808, 9.99999999999999999999)",
		"(i4, i8, n) VALUES (5, 3037000500, 922337203685477580.7)",
		"(i4, i8, n, o) VALUES (65536, 4294967296, 100000000000000000, 4294967295)",
		"(i4, n) VALUES (7, 0.000), (8, 1000000), (9, 1e40), (10, 123456.789012345678)",
	} {
		run("INSERT INTO jq " + row)
	}
	run("INSERT INTO jq (i4, x, n, c) SELECT 11, string_agg(md5(i::text), ''), 1, 'MAIL' FROM generate_series(1, 300) i") // out of line
	run("ALTER TABLE jq DROP COLUMN gone")
	run("ALTER TABLE jq ADD COLUMN late int DEFAULT 4")
	run("ALTER TABLE jq ADD COLUMN late2 text")
	run("INSERT INTO jq (i4, n, late, late2) SELECT x % 9, x % 9, x % 6, 'l' || x % 3 FROM generate_series(1, 60) x")
	return ctx
}

// What the builder takes, what it does not, and how many rows it leaves to Go.
func TestJitPrograms(t *testing.T) {
	ctx := jitProgramFixture(t)
	ctx.Params = []Datum{NewIntDatum(3), NewStringDatum("MAIL"), NullDatum}
	c := &jitChecker{ctx: ctx}
	for _, tc := range []struct {
		cond    string
		refused string // "" if the whole condition is taken
	}{
		{"i4 = 1", ""}, {"i2 <> i4", ""}, {"i8 < 3", ""}, {"i8 >= i2 AND o <= 4", ""}, {"1 > i4", ""},
		{"n = 1.5", ""}, {"n2 > 3", ""}, {"n < n2", ""}, {"n >= i4", ""}, {"n3 = 1", ""}, {"i4 = 1.0", ""}, {"n = '1.25'", ""}, {"i4 = '3'", ""},
		{"d = '2020-01-05'", ""}, {"d >= DATE '2020-01-05' AND d < DATE '2020-01-05' + interval '10 days'", ""}, {"d < d2", ""}, {"d <= ts", ""},
		{"ts > TIMESTAMP '2020-01-05 01:00'", ""}, {"ts = 'infinity'", ""}, {"d = 'infinity'", ""}, {"tz <= TIMESTAMPTZ '2020-01-20'", ""},
		{"x = 'a'", ""}, {"x = 'a  '", ""}, {"c = 'MAIL'", ""}, {"c = 'MAIL   '", ""}, {"c < 'SHIP'", ""}, {"c = c1", ""}, {"c = x", ""}, {"v >= 'v3'", ""}, {"x <> ''", ""},
		{"c1 = 'R'", ""}, {"nm = 'n3'", ""},
		{"i4 + 1 = i8", ""}, {"i4 + 1 > 0", ""}, {"i2 * i2 > 5::int2", ""}, {"i8 - 1 < 0", ""}, {"-i4 > 3", ""}, {"-i8 > 3", ""}, {"i4 * i8 > 0", ""},
		{"n * 2 > 3", ""}, {"n + n2 = 4", ""}, {"n2 * (1 - n) > 0.5", ""}, {"-n < 0", ""}, {"n - i4 > 0", ""}, {"+i4 = 3", ""},
		{"b", ""}, {"NOT b", ""}, {"b IS TRUE", ""}, {"b IS NOT TRUE", ""}, {"b IS FALSE", ""}, {"b IS NOT FALSE", ""}, {"b IS UNKNOWN", ""}, {"(n > 2) IS NOT UNKNOWN", ""},
		{"n IS NULL", ""}, {"x IS NOT NULL", ""}, {"f IS NULL", ""}, {"ia IS NOT NULL AND u IS NOT NULL", ""}, {"i4b IS NULL", ""}, {"iv IS NULL", ""}, {"i4 + i2 IS NULL", ""},
		{"i4 = 1 OR n = 2", ""}, {"i4 = 1 OR n > 2 OR c = 'MAIL' AND d IS NULL", ""}, {"(i4 = 1 OR b) AND (n = 1 OR NOT b)", ""},
		{"i4 IN (1, 2, 3)", ""}, {"i4 NOT IN (1, NULL)", ""}, {"i8 IN (1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11)", ""}, {"i4 IN ('5', '6')", ""}, {"i4 IN (1, 2.5)", ""},
		{"n IN (1, 2.50, 3)", ""}, {"n2 NOT IN (0.01, 1)", ""}, {"d IN ('2020-01-05', '2020-01-06')", ""}, {"i2 = ANY ('{1,2}')", ""},
		{"c IN ('MAIL', 'SHIP ')", ""}, {"x IN ('a  ', 'MAIL', NULL)", ""}, {"v NOT IN ('v1', 'v2')", ""},
		{"x IN ('a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'MAIL', '')", ""},
		{"CASE WHEN i4 > 0 THEN n ELSE 2 END > 1", ""}, {"CASE i2 WHEN 1 THEN d WHEN 2 THEN d2 END = DATE '2020-01-03'", ""}, {"CASE c WHEN 'MAIL' THEN 1 ELSE 0 END = 1", ""},
		{"CASE WHEN b THEN i4 = 1 END", ""}, {"coalesce(i4b, i4, 0) = 0", ""}, {"coalesce(n, 0) < 1", ""}, {"coalesce(x, 'q') = 'MAIL'", ""},
		{"i4 BETWEEN 1 AND 5 AND NOT (n > 2 OR x IS NULL)", ""},
		{"i4::int8 = 1", ""}, {"i8::int4 = 3", ""}, {"i4::int2 > 0", ""}, {"i4::numeric = 3", ""}, {"n::numeric > 1", ""}, {"CASE WHEN b THEN n ELSE i4 END > 1", ""},
		{"i4::numeric * 0.5 > 1", ""}, {"i4 > '2'::numeric(4,1)", ""}, {"d > CAST('2020-01-05' AS date)", ""},
		{"late = 4", ""}, {"late2 = 'l1'", ""},

		{"f > 2", "a column of type float8"}, {"i4 / 2 = 1", "operator /"}, {"i4 % 2 = 1", "operator %"}, {"x LIKE 'a%'", "operator LIKE"},
		{"length(x) < 9", "function length"}, {"i4::numeric(5,1) = 1", "a cast to numeric"}, {"n::int4 = 1", "a cast of another type to int4"}, {"o::int4 = 1", "a cast of oid to int4"}, {"i4::float8 = 1", "a cast to float8"}, {"i4 = (SELECT a FROM w WHERE b = i8)", "a sublink"},
		{"u = '00000000-0000-0000-0000-000000000001'", "a column of type uuid"}, {"ia = '{1,2}'", "operator ="},
		{"ts - ts > interval '1 day'", "operator - of other types"}, {"b = (i4 = 1)", "a comparison of other types"}, {"ts IN ('2020-01-05', '2020-01-06')", "IN with items of another type"},
		{"x IN ('a'::char(3), 'MAIL'::char(5))", "IN with items of another type"},
		{"i4 IS DISTINCT FROM 1", "another expression"}, {"x COLLATE \"C\" < 'b'", "another expression"}, {"jq IS NULL", "another expression"},
	} {
		c.redone = 0
		p, refused := c.check(t, "SELECT i4 FROM jq WHERE "+tc.cond)
		switch {
		case tc.refused != "":
			if p != nil && p.conjuncts > 0 || !strings.HasPrefix(refused, tc.refused) {
				t.Errorf("%s: refused for %q, want %q", tc.cond, refused, tc.refused)
			}
		case p == nil || len(p.rest) > 0 || refused != "":
			t.Errorf("%s: refused for %q", tc.cond, refused)
		case c.redone > 80 && !strings.Contains(tc.cond, "late") && !strings.Contains(tc.cond, "x ") && !strings.Contains(tc.cond, "n3"):
			t.Errorf("%s: %d rows left to Go", tc.cond, c.redone)
		}
	}
	p, refused := c.check(t, "SELECT n, d, c FROM jq WHERE i4 > 0 AND n > 1 AND f > 2 AND i2 = 1")
	if p == nil || p.conjuncts != 2 || len(p.rest) != 2 || !strings.Contains(refused, "float8") || p.extracts {
		t.Errorf("the leading part: %+v, %s", p, refused)
	}
	p, _ = c.check(t, "SELECT n, d, c FROM jq WHERE i4 > 0 AND n > 1")
	if p == nil || !p.extracts || len(p.results) != 4 {
		t.Errorf("the results: %+v", p)
	}
	if c.passed == 0 || c.rejected == 0 || c.external == 0 {
		t.Errorf("%+v", c)
	}
}

// Conjuncts above the limits are left to Go, and those before them are not.
func TestJitProgramLimits(t *testing.T) {
	ctx := jitProgramFixture(t)
	c := &jitChecker{ctx: ctx}
	list := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprint(3 * i)
		}
		return "i4 IN (" + strings.Join(items, ", ") + ")"
	}
	sum := func(n int) string { return "i4" + strings.Repeat(" + i2", n) + " > 0" }
	for _, tc := range []struct {
		cond string
		want int
	}{
		{"i4 > 0 AND " + sum(100), 2},
		{"i4 > 0 AND " + sum(600), 1},
		{"i4 > 0 AND " + sum(600) + " AND i8 > 0", 2}, // the planner has put the long one last
		{list(4096), 1},
		{"i4 > 0 AND " + list(4097), 1},
		{list(3000) + " AND " + list(3000), 1},
	} {
		p, refused := c.check(t, "SELECT i4 FROM jq WHERE "+tc.cond)
		if p == nil || p.conjuncts != tc.want || len(p.rest) > 0 && refused != "above the limits" {
			t.Errorf("%.40s...: %+v, %s", tc.cond, p, refused)
		}
	}
	cols := make([]string, 201)
	for i := range cols {
		cols[i] = fmt.Sprintf("c%d int DEFAULT %d", i, i)
	}
	runSQL(t, ctx, "CREATE TABLE jw ("+strings.Join(cols, ", ")+")")
	runSQL(t, ctx, "INSERT INTO jw (c0) SELECT x FROM generate_series(1, 20) x")
	for _, tc := range []struct {
		sql                string
		conjuncts, results int
	}{
		{"SELECT c0 FROM jw WHERE c199 > 0", 1, 2},
		{"SELECT c0 FROM jw WHERE c0 > 3 AND c200 > 0", 1, 0}, // c200 is a result too
		{"SELECT * FROM jw WHERE c0 > 3", 1, 0},
	} {
		if p, refused := c.check(t, tc.sql); p == nil || p.conjuncts != tc.conjuncts || len(p.results) != tc.results {
			t.Errorf("%s: %+v, %s", tc.sql, p, refused)
		}
	}
}

// Parameters are constants that loadParams sets, and does not if the value is of another
// type than the one declared.
func TestJitProgramParams(t *testing.T) {
	ctx := jitProgramFixture(t)
	plan, err := testPlanDeform(t, ctx, "SELECT * FROM jq WHERE i4 > 0")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		col    string
		value  Datum
		loaded bool
		passes bool // some rows do
	}{
		{"i4", NewIntDatum(3), true, true},
		{"i4", NullDatum, true, false},
		{"i4", NewStringDatum("3"), false, false},
		{"n2", NewIntDatum(3), true, true},
		{"n2", Datum{Kind: KindNumeric, Int: 250, Scale: 2}, true, true},
		{"n2", NewStringDatum("NaN"), false, false},
		{"c", NewStringDatum("MAIL  "), true, true},
		{"v", NewStringDatum("v1"), true, true},
		{"d", tryParseStringAs(KindTime, "2020-01-05"), true, true},
		{"d", NewIntDatum(3), false, false},
	} {
		ctx.Params = []Datum{tc.value}
		ctx.OuterRows = []Row{{NullDatum, tc.value}}
		ctx.ParamExec, ctx.ParamSet = []Datum{tc.value}, []bool{true}
		scan := seqScans(mustBuildDeform(t, plan))[0]
		at := slices.IndexFunc(scan.cols, func(c catalog.Column) bool { return c.Name == tc.col })
		typ := scan.cols[at].Type
		for _, param := range []optimizer.Expr{
			&optimizer.ParamRef{Number: 1, Type: typ},
			&optimizer.OuterColumnRef{Level: 1, Index: 1, Type: typ},
			&optimizer.ExecParamRef{ID: 0, Type: typ},
		} {
			scan := seqScans(mustBuildDeform(t, plan))[0]
			scan.qual = &optimizer.BinaryOp{Op: parser.OpEq, Left: &optimizer.ColumnRef{Index: at, Name: tc.col, Type: typ}, Right: param}
			if err := scan.Open(ctx); err != nil {
				t.Fatal(err)
			}
			p, refused := planScanProgram(ctx, scan.pfSlab, scan.pfIdx, scan.qual, scan.cols, scan.colInfo, nil)
			if p == nil || len(p.params) != 1 {
				t.Fatalf("%s = %T: %s", tc.col, param, refused)
			}
			if got := p.loadParams(ctx); got != tc.loaded {
				t.Errorf("%s = %T %+v: loaded %v", tc.col, param, tc.value, got)
			}
			if p.loadParams(NewContext()) {
				t.Errorf("%T: a value is loaded, but there is none", param)
			}
			if tc.loaded {
				c := &jitChecker{ctx: ctx}
				if c.checkScan(t, tc.col, scan); c.passed > 0 != tc.passes {
					t.Errorf("%s = %T %+v: %+v", tc.col, param, tc.value, c)
				}
			}
			if err := scan.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// jitQuals makes random conditions on jq.
type jitQuals struct{ *rand.Rand }

func (g jitQuals) pick(s ...string) string { return s[g.Intn(len(s))] }

func (g jitQuals) number(depth int) string {
	if depth > 0 {
		switch g.Intn(8) {
		case 0, 1:
			return "(" + g.number(depth-1) + g.pick(" + ", " - ", " * ") + g.number(depth-1) + ")"
		case 2:
			return "(- " + g.number(depth-1) + ")"
		case 3:
			return "coalesce(" + g.number(depth-1) + ", " + g.number(depth-1) + ")"
		case 4:
			return "CASE WHEN " + g.bool(depth-1) + " THEN " + g.number(depth-1) + g.pick("", " ELSE "+g.number(depth-1)) + " END"
		case 5:
			return "CASE " + g.number(depth-1) + " WHEN " + g.number(depth-1) + " THEN " + g.number(depth-1) + " ELSE " + g.number(depth-1) + " END"
		}
	}
	return g.pick("i2", "i4", "i8", "n", "n2", "n3", "i4b", "late", "3", "0", "1", "4.5", "2.50", "-7", "0.001", "2147483647", "1000000000000", "NULL::int", "3::int2", "9.99999999999999999")
}

func (g jitQuals) str() string {
	return g.pick("c", "c1", "v", "x", "late2", "'MAIL'", "'a'", "'a  '", "''", "'v3'", "'MAIL '::text", "'v3'::varchar", "'RE G'::char(7)")
}

func (g jitQuals) time() string {
	return g.pick("d", "d2", "ts", "DATE '2020-01-08'", "TIMESTAMP '2020-01-09 01:00'", "DATE 'infinity'", "DATE '2020-01-08' + interval '1 day'",
		"to_date('2020-01-08', 'YYYY-MM-DD')", "(to_date('2020-01-07', 'YYYY-MM-DD') + interval '1 day')")
}

func (g jitQuals) bool(depth int) string {
	op := " " + g.pick("=", "<>", "<", "<=", ">", ">=") + " "
	not := g.pick(" IN ", " NOT IN ")
	if depth > 0 {
		switch g.Intn(5) {
		case 0, 1:
			return "(" + g.bool(depth-1) + g.pick(" AND ", " OR ") + g.bool(depth-1) + ")"
		case 2:
			return "(NOT " + g.bool(depth-1) + ")"
		case 3:
			return "((" + g.bool(depth-1) + ")" + g.pick(" IS TRUE", " IS NOT TRUE", " IS FALSE", " IS NOT FALSE", " IS UNKNOWN", " IS NOT UNKNOWN") + ")"
		}
	}
	switch g.Intn(10) {
	case 0, 1, 2:
		return "(" + g.number(depth) + op + g.number(depth) + ")"
	case 3:
		return "(" + g.time() + op + g.time() + ")"
	case 4:
		return "(" + g.str() + op + g.str() + ")"
	case 5:
		return "(" + g.pick("c", "c1", "v", "x", "late2") + not + g.pick("('MAIL', 'a')", "('MAIL ', '', 'v3')", "('x', NULL)", "('v1', 'v2', 'v3', 'v5', 'v6', 'N', 'R', 'SHIP', 'l1')") + ")"
	case 6:
		return "(" + g.pick("i2", "i4", "i8", "n", "n2", "late") + not + g.pick("(1, 2, 3)", "(4, NULL)", "('5', 6)", "(-1, 4.5)", "(1, 2, 3, 4, 5, 6, 7, 8, 1000000)", "(0.25, 0.1)") + ")"
	case 7:
		return "(" + g.pick("d", "d2") + not + g.pick("('2020-01-05')", "(DATE '2020-01-05', '2020-01-06')", "(NULL, '2020-01-07')") + ")"
	case 8:
		return g.pick("b", "(tz"+op+"TIMESTAMPTZ '2020-01-20')")
	}
	return "(" + g.pick("i2", "n", "x", "f", "ia", "u", "late", "c", "d") + g.pick(" IS NULL", " IS NOT NULL") + ")"
}

func (g jitQuals) query() string {
	conds := make([]string, 1+g.Intn(4))
	for i := range conds {
		conds[i] = g.bool(g.Intn(4))
	}
	if g.Intn(6) == 0 {
		conds[g.Intn(len(conds))] = g.pick("i4 % 3 = 1", "f > 2", "length(x) < 9", "x LIKE 'a%'")
	}
	return "SELECT " + g.pick("*", "i4", "n, d, x, c", "b, i2, i8, n2, ts, tz, v, nm, ch, o, c1, d2, late", "count(*)") + " FROM jq WHERE " + strings.Join(conds, " AND ")
}

func TestJitProgramsAgreeWithGo(t *testing.T) {
	ctx := jitProgramFixture(t)
	g := jitQuals{rand.New(rand.NewSource(5))}
	for _, damaged := range []bool{false, true} {
		c := &jitChecker{ctx: ctx}
		if damaged {
			c.damage = g.Rand
		}
		for range 1000 {
			c.check(t, g.query())
		}
		t.Logf("damaged %v: %d scans, %d whole, %d in part; rows: %d accepted, %d rejected, %d left to Go, %d of them errors",
			damaged, c.scans, c.whole, c.leading, c.passed, c.rejected, c.redone, c.errors)
		if c.whole < 500 || c.passed < 10000 || c.rejected < 10000 || c.redone == 0 || c.errors == 0 || c.redone < c.errors {
			t.Errorf("%+v", c)
		}
	}
}

func FuzzJitPrograms(f *testing.F) {
	f.Add(int64(1), false)
	f.Add(int64(2), true)
	f.Fuzz(func(t *testing.T, seed int64, damaged bool) {
		g := jitQuals{rand.New(rand.NewSource(seed))}
		c := &jitChecker{ctx: jitProgramFixture(t)}
		if damaged {
			c.damage = g.Rand
		}
		for range 50 {
			c.check(t, g.query())
		}
	})
}
