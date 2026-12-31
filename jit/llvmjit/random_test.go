package llvmjit

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/jit"
)

// Random programs, and tuples for them. Values come from small sets, so that comparisons
// are often true, rows pass, and the edges are met.

// columnTypes are the attlen and attalignby of the types with a value.
var columnTypes = map[jit.ColumnKind]struct {
	len   int16
	align uint8
}{
	jit.ColumnBool: {1, 1}, jit.ColumnInt2: {2, 2}, jit.ColumnInt4: {4, 4}, jit.ColumnInt8: {8, 8}, jit.ColumnOid: {4, 4},
	jit.ColumnDate: {4, 4}, jit.ColumnTimestamp: {8, 8}, jit.ColumnNumeric: {-1, 4}, jit.ColumnText: {-1, 4},
	jit.ColumnName: {64, 1}, jit.ColumnChar: {1, 1},
}

var kindsOf = map[jit.Class][]jit.ColumnKind{
	jit.ClassBool: {jit.ColumnBool},
	jit.ClassInt:  {jit.ColumnInt4, jit.ColumnInt2, jit.ColumnInt8, jit.ColumnOid},
	jit.ClassTime: {jit.ColumnDate, jit.ColumnTimestamp},
	jit.ClassDec:  {jit.ColumnNumeric},
	jit.ClassStr:  {jit.ColumnText, jit.ColumnText, jit.ColumnName, jit.ColumnChar},
}

var valueClasses = []jit.Class{jit.ClassBool, jit.ClassInt, jit.ClassTime, jit.ClassDec, jit.ClassStr}

func pick[T any](r *rand.Rand, from []T) T { return from[r.Intn(len(from))] }

// generator makes a program.
type generator struct {
	*rand.Rand
	p       jit.KernelProgram
	values  []jit.Value
	fetched int
}

type shape struct {
	columns   int // at most
	conjuncts int
	depth     int // of an expression
	results   int
}

func randomColumn(r *rand.Rand) jit.Column {
	if r.Intn(5) == 0 {
		c := jit.Column{Len: pick(r, []int16{-1, 1, 2, 3, 4, 6, 8, 12, 16, 24, 64}), Align: 1 << r.Intn(4)}
		return c
	}
	k := pick(r, kindsOf[pick(r, valueClasses)])
	t := columnTypes[k]
	c := jit.Column{Len: t.len, Align: t.align, Kind: k}
	if r.Intn(20) == 0 {
		c.Align = 1 << r.Intn(4)
	}
	return c
}

func randomProgram(r *rand.Rand, sh shape) (jit.KernelProgram, []jit.Value) {
	g := &generator{Rand: r}
	columns := make([]jit.Column, 1+r.Intn(sh.columns))
	for i := range columns {
		columns[i] = randomColumn(r)
	}
	g.p.Columns = columns
	for range r.Intn(sh.conjuncts + 1) {
		if g.fetched == 0 || g.fetched < len(columns) && r.Intn(2) == 0 {
			g.fetch(g.fetched + 1 + r.Intn(len(columns)-g.fetched))
		}
		q := g.expr(jit.ClassBool, 1+r.Intn(sh.depth))
		if r.Intn(4) > 0 {
			// Most conjuncts let most rows pass, or no other is reached.
			q = g.mostlyTrue(q)
		}
		g.step(jit.Step{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{q}})
	}
	if n := r.Intn(sh.results + 1); n > 0 && len(columns) > 0 {
		if g.fetched < len(columns) {
			g.fetch(g.fetched + 1 + r.Intn(len(columns)-g.fetched))
		}
		for range n {
			if c := r.Intn(g.fetched); columns[c].Kind != jit.ColumnOpaque {
				g.p.Results = append(g.p.Results, g.column(c))
			}
		}
	}
	g.p.Columns = columns[:g.fetched]
	g.step(jit.Step{Op: jit.EEOP_DONE_RETURN})
	return g.p, g.values
}

// randomAgg makes a program with aggregates.
func randomAgg(r *rand.Rand, sh shape) (jit.KernelProgram, []jit.Value) {
	results := sh.results
	sh.results = 0
	kp, values := randomProgram(r, sh)
	g := &generator{Rand: r, p: kp, values: values, fetched: len(kp.Columns)}
	g.p.Kind = jit.KernelAgg
	g.p.Steps = g.p.Steps[:len(g.p.Steps)-1]
	if g.fetched == 0 {
		g.p.Columns = []jit.Column{randomColumn(r), randomColumn(r)}
		g.fetch(2)
	}
	g.aggregates(results)
	return g.p, g.values
}

// aggregates ends the program with at most n aggregates.
func (g *generator) aggregates(n int) {
	r := g.Rand
	var trans []jit.Step
	for n := range 1 + r.Intn(n) {
		a := jit.Agg{Fn: jit.AggFn(r.Intn(5))}
		switch a.Fn {
		case jit.AggCount:
			a.Class = jit.ClassBool
		case jit.AggSum:
			a.Class = pick(r, []jit.Class{jit.ClassInt, jit.ClassDec, jit.ClassDec})
		case jit.AggMin, jit.AggMax:
			a.Class = pick(r, []jit.Class{jit.ClassInt, jit.ClassTime, jit.ClassDec})
		}
		s := jit.Step{Op: jit.EEOP_AGG_PLAIN_TRANS, Num: n}
		if a.Class != jit.ClassNone {
			s.Args[0] = g.expr(a.Class, r.Intn(2))
		}
		g.p.Aggs = append(g.p.Aggs, a)
		trans = append(trans, s)
	}
	for _, s := range trans {
		g.step(s)
	}
	g.step(jit.Step{Op: jit.EEOP_DONE_RETURN})
}

// randomGroups makes a program with aggregates and keys.
func randomGroups(r *rand.Rand, sh shape) (jit.KernelProgram, []jit.Value) {
	kp, values := randomAgg(r, sh)
	g := &generator{Rand: r, p: kp, values: values, fetched: len(kp.Columns)}
	at := len(g.p.Steps) - 1 - len(g.p.Aggs)
	trans := slices.Clone(g.p.Steps[at:])
	g.p.Steps = g.p.Steps[:at]
	if r.Intn(10) == 0 {
		g.p.Aggs, trans = nil, trans[len(trans)-1:]
	}
	g.p.Groups = 4 << r.Intn(7)
	var columns []int
	for i, c := range g.p.Columns {
		if c.Kind != jit.ColumnOpaque {
			columns = append(columns, i)
		}
	}
	for range 1 + r.Intn(3) {
		if len(columns) > 0 && r.Intn(4) > 0 {
			g.p.Keys = append(g.p.Keys, g.column(pick(r, columns)))
		} else {
			g.p.Keys = append(g.p.Keys, g.expr(pick(r, valueClasses[:4]), r.Intn(2)))
		}
	}
	g.step(jit.Step{Op: jit.EEOP_GROUP_LOOKUP})
	for _, s := range trans {
		g.step(s)
	}
	return g.p, g.values
}

// randomState is a state of the aggregate before a page, often near an overflow.
func randomState(r *rand.Rand, a jit.Agg) (st jit.AggState) {
	if r.Intn(4) == 0 {
		return st
	}
	st.Count = int64(1 + r.Intn(1000))
	switch {
	case a.Fn == jit.AggCountStar || a.Fn == jit.AggCount:
	case a.Class == jit.ClassDec:
		d := randomDecimal(r)
		st.Val, st.Scale = d.Mantissa, d.Scale
	case a.Class == jit.ClassTime:
		st.Val = randomDay(r) * 86400000000
	default:
		st.Val = randomInt(r)
	}
	return st
}

// randomBatch makes a program with aggregates for blocks.
func randomBatch(r *rand.Rand, sh shape) (jit.KernelProgram, []jit.Value) {
	g := &generator{Rand: r}
	g.p.Kind = jit.KernelAggBatch
	g.p.Groups = 1 << r.Intn(8)
	g.blockColumns(sh)
	g.aggregates(sh.results)
	return g.p, g.values
}

// randomJoin makes a program for a join.
func randomJoin(r *rand.Rand, sh shape) (jit.KernelProgram, []jit.Value) {
	g := &generator{Rand: r}
	g.p.Kind = jit.KernelJoin
	g.blockColumns(sh)
	for range r.Intn(sh.conjuncts + 1) {
		q := g.expr(jit.ClassBool, 1+r.Intn(sh.depth))
		if r.Intn(3) > 0 {
			q = g.mostlyTrue(q)
		}
		g.step(jit.Step{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{q}})
	}
	g.step(jit.Step{Op: jit.EEOP_DONE_RETURN})
	return g.p, g.values
}

// blockColumns makes the columns of a block, which are all there from the start.
func (g *generator) blockColumns(sh shape) {
	r := g.Rand
	for range r.Intn(sh.columns + 1) {
		c := jit.Column{}
		if r.Intn(8) > 0 {
			c.Kind = pick(r, kindsOf[pick(r, valueClasses)])
		}
		g.p.Columns = append(g.p.Columns, c)
	}
	g.fetched = len(g.p.Columns)
}

func (g *generator) step(s jit.Step) int {
	g.p.Steps = append(g.p.Steps, s)
	return len(g.p.Steps) - 1
}

func (g *generator) fetch(n int) {
	g.fetched = n
	g.step(jit.Step{Op: jit.EEOP_SCAN_FETCHSOME, Num: n})
}

func (g *generator) reg(c jit.Class) jit.Reg {
	g.p.Regs = append(g.p.Regs, c)
	return jit.Reg(len(g.p.Regs) - 1)
}

// emit adds a step with a new register for its result.
func (g *generator) emit(c jit.Class, s jit.Step) jit.Reg {
	s.Out = g.reg(c)
	g.step(s)
	return s.Out
}

func (g *generator) column(n int) jit.Reg {
	return g.emit(g.p.Columns[n].Kind.Class(), jit.Step{Op: g.columnOp(), Num: n})
}

func (g *generator) columnOp() jit.Op {
	if g.p.Kind.OverBlock() {
		return jit.EEOP_INNER_VAR
	}
	return jit.EEOP_SCAN_VAR
}

func (g *generator) constant(v jit.Value) int {
	g.values = append(g.values, v)
	g.p.Consts = append(g.p.Consts, v.Const())
	return len(g.values) - 1
}

// mostlyTrue is q OR (constant that is mostly true).
func (g *generator) mostlyTrue(q jit.Reg) jit.Reg {
	c := g.emit(jit.ClassBool, jit.Step{Op: jit.EEOP_CONST, Num: g.constant(jit.Value{Class: jit.ClassBool, Int: int64(min(1, g.Intn(4)))})})
	return g.logic(jit.EEOP_BOOL_OR_STEP_FIRST, func(i int) jit.Reg { return []jit.Reg{q, c}[i] }, 2)
}

// logic is an AND or OR of n arguments.
func (g *generator) logic(first jit.Op, arg func(i int) jit.Reg, n int) jit.Reg {
	out, anynull := g.reg(jit.ClassBool), g.reg(jit.ClassBool)
	var jumps []int
	for i := range n {
		op := first + 1
		if i == 0 {
			op = first
		} else if i == n-1 {
			op = first + 2
		}
		a := arg(i)
		at := g.step(jit.Step{Op: op, Out: out, Args: [2]jit.Reg{a, anynull}})
		if i < n-1 {
			jumps = append(jumps, at)
		}
	}
	for _, at := range jumps {
		g.p.Steps[at].Jump = len(g.p.Steps)
	}
	return out
}

// leaf is a column or a constant.
func (g *generator) leaf(class jit.Class) jit.Reg {
	if g.Intn(5) > 0 {
		var fit []int
		for i, c := range g.p.Columns[:g.fetched] {
			if c.Kind != jit.ColumnOpaque && c.Kind.Class() == class {
				fit = append(fit, i)
			}
		}
		if len(fit) > 0 {
			return g.column(pick(g.Rand, fit))
		}
	}
	op := pick(g.Rand, []jit.Op{jit.EEOP_CONST, jit.EEOP_PARAM_EXEC, jit.EEOP_PARAM_EXTERN})
	if g.p.Kind == jit.KernelJoin && g.Intn(4) > 0 {
		op = jit.EEOP_OUTER_VAR
	}
	return g.emit(class, jit.Step{Op: op, Num: g.constant(g.value(class))})
}

func (g *generator) value(class jit.Class) jit.Value {
	v := jit.Value{Class: class, Null: g.Intn(15) == 0}
	switch class {
	case jit.ClassBool:
		v.Int = int64(g.Intn(2))
	case jit.ClassInt:
		v.Int = randomInt(g.Rand)
	case jit.ClassTime:
		v.Int = randomDay(g.Rand) * 86400000000
	case jit.ClassDec:
		d := randomDecimal(g.Rand)
		v.Int, v.Scale = d.Mantissa, d.Scale
	case jit.ClassStr:
		v.Str = randomString(g.Rand)
	}
	return v
}

func randomInt(r *rand.Rand) int64 {
	switch r.Intn(8) {
	case 0:
		return pick(r, []int64{math.MinInt16, math.MaxInt16, math.MinInt32, math.MaxInt32, math.MinInt64, math.MaxInt64, math.MaxUint32, math.MinInt64 + 1})
	case 1:
		return int64(r.Uint64()) >> r.Intn(64)
	}
	return int64(r.Intn(7) - 3)
}

func randomDay(r *rand.Rand) int64 {
	if r.Intn(12) == 0 {
		return pick(r, []int64{-2451545, 106751982, 100000})
	}
	return int64(r.Intn(4))
}

func randomDecimal(r *rand.Rand) jit.Decimal {
	d := jit.Decimal{Mantissa: int64(r.Intn(9) - 4), Scale: int32(r.Intn(3))}
	switch r.Intn(10) {
	case 0:
		d.Mantissa = randomInt(r)
	case 1:
		d.Scale = int32(r.Intn(24))
	case 2:
		d.Scale = pick(r, []int32{16383, 255, 64, 18, 19})
	case 3, 4, 5:
		d.Mantissa *= 100
	}
	return d
}

var someStrings = []string{"", "a", "b", "ab", "a ", "a  ", " ", "abcdefg", "abcdefgh", "abcdefgh        ", "abcdefghi", "abcdefghij",
	"abcdefgi", "abcdefg\xff", "abcdefgh\x00", "0123456789abcdef", "0123456789abcdef    ", "0123456789abcdeg", "0123456789abcdefgh", "R", "é", "x\x00y"}

func randomString(r *rand.Rand) string {
	switch r.Intn(12) {
	case 0:
		return strings.Repeat(pick(r, []string{"a", " ", "ab", "é"}), r.Intn(100))
	case 1:
		b := make([]byte, r.Intn(24))
		for i := range b {
			b[i] = pick(r, []byte{'a', 'b', ' ', 0, 0xff})
		}
		return string(b)
	}
	return pick(r, someStrings)
}

// expr adds steps for a random expression of the class.
func (g *generator) expr(class jit.Class, depth int) jit.Reg {
	if len(g.p.Steps) > jit.MaxSteps/2 {
		depth = 0
	}
	if depth > 0 && g.Intn(5) == 0 {
		if g.Intn(2) == 0 {
			return g.caseExpr(class, depth-1)
		}
		return g.coalesce(class, depth-1)
	}
	if class == jit.ClassBool && depth > 0 {
		return g.boolean(depth)
	}
	if depth > 0 && (class == jit.ClassInt || class == jit.ClassDec) && g.Intn(2) == 0 {
		s := jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: pick(g.Rand, []jit.Fn{jit.FnAdd, jit.FnSub, jit.FnMul}), Width: pick(g.Rand, []uint8{2, 4, 8, 8})}
		switch n := g.Intn(8); {
		case n == 1 && class == jit.ClassInt:
			s = jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_1, Fn: jit.FnIntToInt, Width: s.Width, Args: [2]jit.Reg{g.expr(class, depth-1)}}
		case n == 0:
			s = jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_1, Fn: jit.FnNeg, Width: s.Width, Args: [2]jit.Reg{g.expr(class, depth-1)}}
		case n == 1 && class == jit.ClassDec:
			s = jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_1, Fn: jit.FnIntToDec, Args: [2]jit.Reg{g.expr(jit.ClassInt, depth-1)}}
		default:
			s.Args = [2]jit.Reg{g.expr(class, depth-1), g.expr(class, depth-1)}
		}
		return g.emit(class, s)
	}
	return g.leaf(class)
}

func (g *generator) boolean(depth int) jit.Reg {
	is := func(s jit.Step) jit.Reg { return g.emit(jit.ClassBool, s) }
	some := func() jit.Class { return pick(g.Rand, valueClasses[1:]) }
	switch n := g.Intn(16); {
	case n < 7:
		class := some()
		s := jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnEq + jit.Fn(g.Intn(6)), Args: [2]jit.Reg{g.expr(class, depth-1), g.expr(class, depth-1)}}
		if class == jit.ClassStr {
			s.Trim = [2]bool{g.Intn(2) == 0, g.Intn(2) == 0}
		}
		return is(s)
	case n < 9:
		op := pick(g.Rand, []jit.Op{jit.EEOP_NULLTEST_ISNULL, jit.EEOP_NULLTEST_ISNOTNULL, jit.EEOP_NULLTEST_ISNOTNULL})
		c := g.Intn(max(g.fetched, 1))
		if g.fetched == 0 || g.Intn(2) == 0 {
			return is(jit.Step{Op: op, Args: [2]jit.Reg{g.expr(some(), depth-1)}})
		}
		a := g.emit(jit.ClassNone, jit.Step{Op: g.columnOp(), Num: c})
		return is(jit.Step{Op: op, Args: [2]jit.Reg{a}})
	case n < 11:
		first := pick(g.Rand, []jit.Op{jit.EEOP_BOOL_AND_STEP_FIRST, jit.EEOP_BOOL_OR_STEP_FIRST})
		return g.logic(first, func(int) jit.Reg { return g.expr(jit.ClassBool, depth-1) }, 2+g.Intn(3))
	case n == 11:
		return is(jit.Step{Op: jit.EEOP_BOOL_NOT_STEP, Args: [2]jit.Reg{g.expr(jit.ClassBool, depth-1)}})
	case n == 12:
		op := jit.EEOP_BOOLTEST_IS_TRUE + jit.Op(g.Intn(4))
		return is(jit.Step{Op: op, Args: [2]jit.Reg{g.expr(jit.ClassBool, depth-1)}})
	case n < 15:
		class := some()
		s := jit.Step{Op: jit.EEOP_SCALARARRAYOP, Negate: g.Intn(3) == 0, Num: g.constant(g.list(class)), Args: [2]jit.Reg{g.expr(class, depth-1)}}
		s.Trim[0] = class == jit.ClassStr && g.Intn(2) == 0
		return is(s)
	}
	return g.leaf(jit.ClassBool)
}

func (g *generator) list(class jit.Class) jit.Value {
	n := g.Intn(jit.MaxLinearElems + 1)
	if g.Intn(3) == 0 {
		n = 9 + g.Intn(60)
	}
	null := g.Intn(6) == 0
	switch class {
	case jit.ClassStr:
		elems := make([]string, n)
		for i := range elems {
			elems[i] = randomString(g.Rand)
		}
		return jit.StrList(elems, null)
	case jit.ClassDec:
		elems := make([]jit.Decimal, n)
		for i := range elems {
			elems[i] = jit.Decimal{Mantissa: int64(g.Intn(400) - 200), Scale: int32(g.Intn(3))}
			if g.Intn(20) == 0 {
				elems[i].Scale = 12
			}
		}
		v, ok := jit.DecList(elems, null)
		if !ok {
			panic("a list of decimals")
		}
		return v
	}
	elems := make([]int64, n)
	for i := range elems {
		if class == jit.ClassTime {
			elems[i] = randomDay(g.Rand) * 86400000000
		} else if elems[i] = randomInt(g.Rand); n > 8 {
			elems[i] = int64(g.Intn(100) - 5)
		}
	}
	return jit.IntList(class, elems, null)
}

// caseExpr is CASE WHEN c THEN a ELSE b END.
func (g *generator) caseExpr(class jit.Class, depth int) jit.Reg {
	out := g.reg(class)
	when := g.expr(jit.ClassBool, depth)
	toElse := g.step(jit.Step{Op: jit.EEOP_JUMP_IF_NOT_TRUE, Args: [2]jit.Reg{when}})
	g.step(jit.Step{Op: jit.EEOP_ASSIGN_TMP, Args: [2]jit.Reg{g.expr(class, depth)}, Out: out})
	toEnd := g.step(jit.Step{Op: jit.EEOP_JUMP})
	g.p.Steps[toElse].Jump = len(g.p.Steps)
	g.step(jit.Step{Op: jit.EEOP_ASSIGN_TMP, Args: [2]jit.Reg{g.expr(class, depth)}, Out: out})
	g.p.Steps[toEnd].Jump = len(g.p.Steps)
	return out
}

// coalesce is COALESCE(a, b), or something like it with EEOP_JUMP_IF_NULL.
func (g *generator) coalesce(class jit.Class, depth int) jit.Reg {
	out := g.reg(class)
	a := g.expr(class, depth)
	g.step(jit.Step{Op: jit.EEOP_ASSIGN_TMP, Args: [2]jit.Reg{a}, Out: out})
	op := pick(g.Rand, []jit.Op{jit.EEOP_JUMP_IF_NOT_NULL, jit.EEOP_JUMP_IF_NOT_NULL, jit.EEOP_JUMP_IF_NULL})
	toEnd := g.step(jit.Step{Op: op, Args: [2]jit.Reg{a}})
	g.step(jit.Step{Op: jit.EEOP_ASSIGN_TMP, Args: [2]jit.Reg{g.expr(class, depth)}, Out: out})
	g.p.Steps[toEnd].Jump = len(g.p.Steps)
	return out
}

// Tuples.

var le = binary.LittleEndian

func shortVarlena(b []byte) []byte { return append([]byte{byte(len(b)+1)<<1 | 1}, b...) }

func longVarlena(b []byte) []byte { return append(le.AppendUint32(nil, uint32(len(b)+4)<<2), b...) }

// toastPointer is a varatt_external of a value of n bytes.
func toastPointer(n int) []byte {
	b := le.AppendUint32([]byte{1, 18}, uint32(n+4))
	return append(le.AppendUint32(b, uint32(n)), 1, 2, 3, 4, 5, 6, 7, 8)
}

// encodeNumeric is a NumericData of the value, in the short form if that is possible and
// long is false.
func encodeNumeric(d jit.Decimal, long bool) []byte {
	neg, m := d.Mantissa < 0, uint64(d.Mantissa)
	if neg {
		m = -m
	}
	// The decimal digits, in groups of four around the point.
	digits := fmt.Sprintf("%0*d", d.Scale+1, m)
	whole, frac := digits[:len(digits)-int(d.Scale)], digits[len(digits)-int(d.Scale):]
	whole = strings.Repeat("0", -len(whole)&3) + whole
	frac += strings.Repeat("0", -len(frac)&3)
	weight := len(whole)/4 - 1
	all := whole + frac
	groups := make([]uint16, 0, len(all)/4)
	for i := 0; i < len(all); i += 4 {
		groups = append(groups, uint16(all[i])*1000+uint16(all[i+1])*100+uint16(all[i+2])*10+uint16(all[i+3])-1111*'0')
	}
	for len(groups) > 0 && groups[0] == 0 {
		groups, weight = groups[1:], weight-1
	}
	for len(groups) > 0 && groups[len(groups)-1] == 0 {
		groups = groups[:len(groups)-1]
	}
	if len(groups) == 0 {
		weight, neg = 0, false
	}
	var b []byte
	if !long && d.Scale <= 63 && weight >= -64 && weight <= 63 {
		h := 0x8000 | uint16(d.Scale)<<7 | uint16(weight)&0x7F
		if neg {
			h |= 0x2000
		}
		b = le.AppendUint16(b, h)
	} else {
		h := uint16(d.Scale)
		if neg {
			h |= 0x4000
		}
		b = le.AppendUint16(le.AppendUint16(b, h), uint16(int16(weight)))
	}
	for _, g := range groups {
		b = le.AppendUint16(b, g)
	}
	return b
}

// datum is the stored form of a random value of the column.
func datum(r *rand.Rand, c jit.Column) []byte {
	switch c.Kind {
	case jit.ColumnBool:
		return []byte{pick(r, []byte{0, 1, 1, 1})}
	case jit.ColumnInt2:
		return le.AppendUint16(nil, uint16(randomInt(r)))
	case jit.ColumnInt4, jit.ColumnOid:
		return le.AppendUint32(nil, uint32(randomInt(r)))
	case jit.ColumnInt8:
		return le.AppendUint64(nil, uint64(randomInt(r)))
	case jit.ColumnDate:
		if r.Intn(60) == 0 {
			return le.AppendUint32(nil, uint32(pick(r, []int32{math.MinInt32, math.MaxInt32, -2451546, 106751983})))
		}
		return le.AppendUint32(nil, uint32(randomDay(r)))
	case jit.ColumnTimestamp:
		return le.AppendUint64(nil, uint64(randomDay(r)*86400000000))
	case jit.ColumnName:
		b := make([]byte, 64)
		copy(b, randomString(r))
		return b
	case jit.ColumnChar:
		if r.Intn(30) == 0 {
			return []byte{0xC3}
		}
		return []byte{pick(r, []byte{0, 'a', 'b', 'R', ' '})}
	}
	if c.Len > 0 {
		b := make([]byte, c.Len)
		r.Read(b)
		return b
	}
	payload := []byte(randomString(r))
	if c.Kind == jit.ColumnNumeric {
		payload = encodeNumeric(randomDecimal(r), r.Intn(8) == 0)
		if r.Intn(60) == 0 {
			payload = pick(r, [][]byte{{0, 0xC0}, {0, 0xD0}, {0, 0xF0}, []byte("12.5"), {}})
		}
	}
	switch n := r.Intn(40); {
	case n == 0:
		return toastPointer(3000)
	case n == 1: // compressed
		b := longVarlena(append(make([]byte, 4), payload...))
		b[0] |= 2
		return b
	case n < 6 || len(payload) > 126:
		return longVarlena(payload)
	}
	return shortVarlena(payload)
}

// testPage is a page with its rows, in memory between guard pages.
type testPage struct {
	page  []byte
	rows  []jit.Row
	block *jit.RowBlock // for a join, instead of the page
}

// fill puts random tuples for the columns into the page, from its end, until it is full or
// has n rows.
func (tp *testPage) fill(r *rand.Rand, columns []jit.Column, n int) {
	r.Read(tp.page[:64])
	clear(tp.page[64:])
	tp.rows = tp.rows[:0]
	nulls := r.Intn(3) // none, few, or many
	at := jit.PageSize
	for i := range n {
		natts := len(columns)
		if r.Intn(40) == 0 {
			natts = r.Intn(natts + 1)
		}
		bitmap := make([]byte, (natts+7)/8+r.Intn(2))
		var data []byte
		hasNull := false
		for j, c := range columns[:natts] {
			if nulls > 0 && r.Intn(12) < 1+5*(nulls-1) {
				hasNull = true
				continue
			}
			bitmap[j/8] |= 1 << (j % 8)
			d := datum(r, c)
			if c.Len > 0 || d[0]&1 == 0 {
				for len(data)%int(c.Align) != 0 {
					data = append(data, 0)
				}
			}
			data = append(data, d...)
		}
		if r.Intn(4) == 0 {
			natts += r.Intn(9) // columns that the program does not know
			for len(bitmap) < (natts+7)/8 {
				bitmap = append(bitmap, 0xFF)
			}
			data = append(data, make([]byte, r.Intn(10))...)
		}
		end := at
		if i == 0 && r.Intn(2) == 0 {
			end = jit.PageSize // the last byte of the page belongs to a value
		}
		start := end - len(data)
		if r.Intn(8) > 0 {
			start &^= 7
		}
		row := jit.Row{Slot: uint16(i + 1), Natts: uint16(natts), Data: uint16(start), End: uint16(start + len(data)), Hint: r.Intn(2) == 0}
		if i == 0 && r.Intn(2) == 0 && start+len(data) < jit.PageSize {
			row.End = jit.PageSize
		}
		at = start
		if hasNull || natts > 0 && r.Intn(10) == 0 {
			at -= len(bitmap)
			row.Bitmap = uint16(max(at, 0))
		}
		if at < 64 {
			break
		}
		copy(tp.page[start:], data)
		if row.Bitmap != 0 {
			copy(tp.page[row.Bitmap:], bitmap)
		}
		tp.rows = append(tp.rows, row)
	}
}

// damage changes the page and the rows at random.
func (tp *testPage) damage(r *rand.Rand) {
	odd := func() byte { return pick(r, []byte{0, 1, 2, 3, 5, 18, 0x7F, 0x80, 0xFF, byte(r.Intn(256))}) }
	for i := range tp.rows {
		row := &tp.rows[i]
		for range r.Intn(4) {
			if at := int(row.Data) + r.Intn(int(row.End)-int(row.Data)+8); at < jit.PageSize {
				tp.page[at] = odd()
			}
		}
		if row.Bitmap != 0 && r.Intn(4) == 0 {
			tp.page[row.Bitmap] = byte(r.Intn(256))
		}
		if r.Intn(5) != 0 {
			continue
		}
		switch r.Intn(8) {
		case 0:
			row.End = row.Data + uint16(r.Intn(int(row.End-row.Data)+1))
		case 1:
			row.End = uint16(r.Intn(1 << 16))
		case 2:
			row.Data = uint16(r.Intn(1 << 16))
		case 3:
			row.Bitmap = uint16(r.Intn(1 << 16))
		case 4:
			row.Natts = uint16(r.Intn(1 << 16))
		case 5:
			row.Data, row.End = uint16(r.Intn(jit.PageSize)), jit.PageSize
		case 6:
			row.Data++
		case 7: // a string of less than 8 bytes at the start of the page
			row.Data, row.End = uint16(r.Intn(8)), 64
			copy(tp.page[row.Data:], shortVarlena([]byte("abc")))
		}
	}
}

// fillRealistic fills the page with tuples as they are in a real table: aligned, complete,
// not toasted. nulls is the percentage of NULLs.
func (tp *testPage) fillRealistic(r *rand.Rand, columns []jit.Column, nulls int) {
	tp.fillWith(func(j int) []byte {
		switch c := columns[j]; c.Kind {
		case jit.ColumnNumeric:
			return shortVarlena(encodeNumeric(jit.Decimal{Mantissa: int64(r.Intn(1000000)), Scale: 2}, false))
		case jit.ColumnText:
			return shortVarlena([]byte(pick(r, someStrings)))
		default:
			return le.AppendUint64(nil, uint64(r.Intn(10000)))[:c.Len]
		}
	}, columns, func(j int) bool { return j > 0 && r.Intn(100) < nulls })
}

// fillWith fills the page with tuples whose column j is value(j), short if it is a
// varlena, or NULL.
func (tp *testPage) fillWith(value func(j int) []byte, columns []jit.Column, null func(j int) bool) {
	at := jit.PageSize
	for len(tp.rows) < jit.MaxRows {
		bitmap := make([]byte, (len(columns)+7)/8)
		var data []byte
		hasNull := false
		for j, c := range columns {
			if null(j) {
				hasNull = true
				continue
			}
			bitmap[j/8] |= 1 << (j % 8)
			d := value(j)
			for c.Len > 0 && len(data)%int(c.Align) != 0 {
				data = append(data, 0)
			}
			data = append(data, d...)
		}
		header := (23 + 7) &^ 7
		if hasNull {
			header = (23 + len(bitmap) + 7) &^ 7
		}
		size := (header + len(data) + 7) &^ 7
		if at-size < 24+4*(len(tp.rows)+1) {
			return
		}
		at -= size
		row := jit.Row{Slot: uint16(len(tp.rows) + 1), Natts: uint16(len(columns)), Data: uint16(at + header), End: uint16(at + header + len(data))}
		if hasNull {
			row.Bitmap = uint16(at + 23)
			copy(tp.page[at+23:], bitmap)
		}
		copy(tp.page[at+header:], data)
		tp.rows = append(tp.rows, row)
	}
}
