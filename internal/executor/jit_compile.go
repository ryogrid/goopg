package executor

import (
	"encoding/binary"
	"maps"
	"math"
	"slices"
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// The programs of the JIT, made from compiled quals as ExecInitExpr makes an ExprState
// (docs/design/jit/03-programs-and-kernels.md §3). A program does what evalFastExpr does
// for the same row, or says redo. So a node is accepted only if the type of its columns
// fixes the kind of its operands, and everything not named here is refused.

// The kernels read the list of visible tuples as []jit.Row.
var (
	_ [unsafe.Sizeof(jit.Row{})]byte            = [unsafe.Sizeof(visibleTuple{})]byte{}
	_ [unsafe.Offsetof(jit.Row{}.Natts)]byte    = [unsafe.Offsetof(visibleTuple{}.natts)]byte{}
	_ [unsafe.Offsetof(jit.Row{}.Bitmap)]byte   = [unsafe.Offsetof(visibleTuple{}.bitmap)]byte{}
	_ [unsafe.Offsetof(jit.Row{}.Data)]byte     = [unsafe.Offsetof(visibleTuple{}.data)]byte{}
	_ [unsafe.Offsetof(jit.Row{}.End)]byte      = [unsafe.Offsetof(visibleTuple{}.end)]byte{}
	_ [unsafe.Offsetof(jit.Row{}.External)]byte = [unsafe.Offsetof(visibleTuple{}.external)]byte{}
	_ [jit.MaxRows]byte                         = [storage.MaxHeapTuplesPerPage]byte{}
	_ [jit.PageSize]byte                        = [storage.BlockSize]byte{}
)

// scanProgram is the program of a scan's qual and of the columns that the scan reads.
type scanProgram struct {
	prog   *jit.KernelProgram
	values []jit.Value // of the constants; those of params are NULL
	params []jitParam

	// The program has the first conjuncts of the qual. The rest are nodes of the slab, to
	// be evaluated in this order for a row that passes.
	conjuncts int
	rest      []int32
	// results are the columns of the program's results, in their order. extracts is false
	// if a column that the scan reads is not among them, and then there are none.
	results  []int
	extracts bool
	kinds    []jit.ColumnKind // of the results
	tstz     []bool           // the result is a timestamptz

	agg bool // the program does the transitions of an aggregate, for all of the qual

	refused string // the first construct that is not supported
}

// jitParam is a parameter that the program has as a constant.
type jitParam struct {
	num   int // the constant
	class jit.Class
	expr  optimizer.Expr // ParamRef, ExecParamRef or OuterColumnRef
}

// jitBuilder is the state of ExecInitExprRec.
type jitBuilder struct {
	ctx  *Context
	cols []catalog.Column
	info []colTypeInfo

	prog    jit.KernelProgram
	values  []jit.Value
	params  []jitParam
	loaded  map[int]jit.Reg  // the columns that every way to the next step has loaded
	kinds   []jit.ColumnKind // of the columns that the steps read
	need    int              // the columns that the steps so far read, up to the last one
	fetched int              // those that are fetched
	elems   int              // of all IN lists
	join    *joinProgram     // of a join filter: cols are those of the pair
	asKey   bool             // only the bytes of the columns matter: colTypeInfo.stored does not

	refused string
}

// jitOperand is the value of an expression: a register, or a constant that no step has
// loaded yet.
type jitOperand struct {
	class jit.Class // ClassNone for an untyped NULL
	reg   jit.Reg
	value *jit.Value
	// asInt: a ClassDec for which evalFastExpr can have a KindInt.
	asInt bool
	col   int // the column, or -1
}

func newJitBuilder(ctx *Context, cols []catalog.Column, info []colTypeInfo) *jitBuilder {
	return &jitBuilder{ctx: ctx, cols: cols, info: info, loaded: map[int]jit.Reg{}, kinds: make([]jit.ColumnKind, len(cols))}
}

// conjunctsOf compiles the leading conjuncts of the qual, which is slab[idx] too. It returns
// the others.
func (p *scanProgram) conjunctsOf(b *jitBuilder, slab exprTreeSlab, idx int32, qual optimizer.Expr) (rest []optimizer.Expr) {
	var walk func(e optimizer.Expr, idx int32)
	walk = func(e optimizer.Expr, idx int32) {
		if n := &slab[idx]; n.Kind == ExprBinaryOp && parser.OpCode(n.payload[0]) == parser.OpAnd {
			if x, ok := e.(*optimizer.BinaryOp); ok && n.childA != noExpr && n.childB != noExpr {
				walk(x.Left, n.childA)
				walk(x.Right, n.childB)
				return
			}
		}
		if len(p.rest) == 0 && b.section(func() bool { return b.qual(slab, idx, e) }) {
			p.conjuncts++
			return
		}
		p.rest, rest = append(p.rest, idx), append(rest, e)
	}
	if idx != noExpr {
		walk(qual, idx)
	}
	p.refused = b.refused
	b.refused = ""
	return rest
}

// finish makes the program of what b has compiled.
func (p *scanProgram) finish(b *jitBuilder) (*scanProgram, string) {
	b.step(jit.Step{Op: jit.EEOP_DONE_RETURN})
	for i := range b.fetched {
		n, _ := jitColumnLen(&b.info[i])
		b.prog.Columns = append(b.prog.Columns, jit.Column{Len: n, Align: uint8(b.info[i].align), Kind: b.kinds[i]})
	}
	for i := range b.values {
		b.prog.Consts = append(b.prog.Consts, b.values[i].Const())
	}
	prog, err := jit.NewKernelProgram(b.prog)
	if err != nil {
		return nil, err.Error()
	}
	p.prog, p.values, p.params = prog, b.values, b.params
	return p, p.refused
}

// planScanProgram compiles the leading conjuncts of the qual, which is slab[idx] too, and
// the columns that read marks or the rest of the qual needs. It returns nil if there is
// nothing to compile.
func planScanProgram(ctx *Context, slab exprTreeSlab, idx int32, qual optimizer.Expr, cols []catalog.Column, info []colTypeInfo, read []bool) (*scanProgram, string) {
	b := newJitBuilder(ctx, cols, info)
	p := &scanProgram{}
	if rest := p.conjunctsOf(b, slab, idx, qual); len(rest) > 0 {
		used := deformScanReadSet(len(cols), rest...)
		all := make([]bool, len(cols))
		for i := range all { // nil is all columns
			all[i] = used == nil && !cols[i].Dropped || i < len(used) && used[i] || i < len(read) && read[i]
		}
		read = all
	}
	p.extracts = b.section(func() bool { return b.extract(read, p) })
	if !p.extracts {
		p.results, p.kinds, p.tstz = nil, nil, nil
	}
	if p.conjuncts == 0 && len(p.results) == 0 {
		return nil, p.refused
	}
	return p.finish(b)
}

// section compiles a part that every row reaches: a conjunct, or the output columns. If fn
// refuses it, or the program would pass a limit, nothing of it is left. The columns that
// it reads are fetched before it.
func (b *jitBuilder) section(fn func() bool) bool {
	old := *b
	old.loaded = maps.Clone(b.loaded)
	old.kinds = slices.Clone(b.kinds)
	old.prog.Regs = slices.Clip(b.prog.Regs)
	start := len(b.prog.Steps)
	ok := fn()
	for i := b.fetched; ok && i < b.need; i++ {
		if _, known := jitColumnLen(&b.info[i]); !known {
			ok = b.refuse("a column of type " + b.info[i].lower + " to step over")
		}
	}
	if ok && b.need > b.fetched {
		b.prog.Steps = slices.Insert(b.prog.Steps, start, jit.Step{Op: jit.EEOP_SCAN_FETCHSOME, Num: b.need})
		for i := start + 1; i < len(b.prog.Steps); i++ {
			if s := &b.prog.Steps[i]; s.Jump != 0 {
				s.Jump++
			}
		}
		b.fetched = b.need
	}
	if ok && (len(b.prog.Steps) >= jit.MaxSteps || len(b.prog.Results) > jit.MaxResults || b.need > jit.MaxColumns || b.elems > jit.MaxListElems) {
		ok = b.refuse("above the limits")
	}
	if !ok {
		old.refused = b.refused
		*b = old
	}
	return ok
}

// refuse notes the first construct that is not supported.
func (b *jitBuilder) refuse(what string) bool {
	if b.refused == "" {
		b.refused = what
	}
	return false
}

func (b *jitBuilder) no(what string) (jitOperand, bool) { return jitOperand{}, b.refuse(what) }

func (b *jitBuilder) step(s jit.Step) int {
	b.prog.Steps = append(b.prog.Steps, s)
	return len(b.prog.Steps) - 1
}

// here makes the jumps go to the next step.
func (b *jitBuilder) here(jumps ...int) {
	for _, i := range jumps {
		b.prog.Steps[i].Jump = len(b.prog.Steps)
	}
}

func (b *jitBuilder) newReg(c jit.Class) jit.Reg {
	b.prog.Regs = append(b.prog.Regs, c)
	return jit.Reg(len(b.prog.Regs) - 1)
}

// result appends a step that gives a value of the class.
func (b *jitBuilder) result(c jit.Class, s jit.Step) jitOperand {
	s.Out = b.newReg(c)
	b.step(s)
	return jitOperand{class: c, reg: s.Out, col: -1}
}

// constant adds a constant, which steps name by its number.
func (b *jitBuilder) constant(v jit.Value) int {
	b.values = append(b.values, v)
	b.elems += v.Elems()
	return len(b.values) - 1
}

// load returns the register of o.
func (b *jitBuilder) load(o jitOperand) jit.Reg {
	if o.value == nil {
		return o.reg
	}
	return b.result(o.class, jit.Step{Op: jit.EEOP_CONST, Num: b.constant(*o.value)}).reg
}

// conditional compiles a part that not every row reaches. The columns that it loads are
// not known to be loaded after it.
func (b *jitBuilder) conditional(fn func() bool) bool {
	loaded := maps.Clone(b.loaded)
	ok := fn()
	b.loaded = loaded
	return ok
}

// qual is ExecInitQual for one conjunct.
func (b *jitBuilder) qual(slab exprTreeSlab, idx int32, e optimizer.Expr) bool {
	o, ok := b.expr(slab, idx, e)
	if !ok {
		return false
	}
	if o.class != jit.ClassBool {
		return b.refuse("a condition that is not boolean")
	}
	b.step(jit.Step{Op: jit.EEOP_QUAL, Args: [2]jit.Reg{b.load(o)}})
	return true
}

// extract loads the columns that read marks as results.
func (b *jitBuilder) extract(read []bool, p *scanProgram) bool {
	for i, r := range read {
		if !r {
			continue
		}
		if i >= len(b.cols) {
			return b.refuse("a system column")
		}
		o, ok := b.column(i)
		if !ok {
			return false
		}
		b.prog.Results = append(b.prog.Results, o.reg)
		p.results = append(p.results, i)
		p.kinds = append(p.kinds, b.kinds[i])
		p.tstz = append(p.tstz, b.info[i].isTSTZ)
	}
	return true
}

// jitColumnLen is attlen as decodeRowRangeInfo steps over a column. It is not known for
// the types that the decoder has to read for that.
func jitColumnLen(ci *colTypeInfo) (n int16, ok bool) {
	if ci.skipLen != 0 {
		return ci.skipLen, true
	}
	switch ci.lower { // passed by reference
	case "uuid", "interval":
		return 16, true
	case "name":
		return 64, true
	}
	return 0, false
}

// jitColumnKind is the kind of the values that decodeRowRangeInfo gives for a column.
func jitColumnKind(t *catalog.Type, ci *colTypeInfo) jit.ColumnKind {
	if t.IsArray || t.Class != 0 || ci.stored {
		return jit.ColumnOpaque
	}
	switch ci.intWidth {
	case 2:
		return jit.ColumnInt2
	case 4:
		return jit.ColumnInt4
	case 8:
		return jit.ColumnInt8
	}
	if ci.isNumeric {
		return jit.ColumnNumeric
	}
	switch ci.lower {
	case "bool", "boolean":
		return jit.ColumnBool
	case "oid", "regproc", "regprocedure", "regclass", "regtype", "regrole", "regcollation":
		return jit.ColumnOid
	case "date":
		return jit.ColumnDate
	case "timestamp", "timestamptz":
		return jit.ColumnTimestamp
	case "text", "varchar", "character varying", "bpchar", "character":
		return jit.ColumnText
	case "char":
		if ci.isVarlena {
			return jit.ColumnText // char(n)
		}
		return jit.ColumnChar
	case "name":
		return jit.ColumnName
	}
	return jit.ColumnOpaque
}

// jitDatum is the Datum that decodeRowRangeInfo gives for the value of result i in entry k
// of the selection vector. A string is copied to sctx.
func (p *scanProgram) jitDatum(st *jit.State, i, k int, page []byte, sctx *mmgr.Context) Datum {
	c := st.Result(i)
	if c.Null[k] != 0 {
		return NullDatum
	}
	if p.kinds[i].Class() != jit.ClassStr {
		return jitScalar(p.kinds[i], p.tstz[i], c.Val[k], c.Aux[k])
	}
	off, n := sctx.AllocBytes(page[c.Val[k]:][:c.Aux[k]])
	return newStringArenaDatum(sctx, off, n)
}

// jitScalar is the Datum of a value that is not a string.
func jitScalar(kind jit.ColumnKind, tstz bool, v int64, scale int32) Datum {
	switch kind {
	case jit.ColumnBool:
		return NewBoolDatum(v != 0)
	case jit.ColumnNumeric:
		return Datum{Kind: KindNumeric, Int: v, Scale: int16(scale)}
	case jit.ColumnDate:
		return Datum{Kind: KindTime, Int: v, TimeSub: TimeSubDate}
	case jit.ColumnTimestamp:
		if tstz && v != math.MaxInt64 && v != math.MinInt64 { // an infinity has no TimeSub
			return Datum{Kind: KindTime, Int: v, TimeSub: TimeSubTimestampTZ}
		}
		return Datum{Kind: KindTime, Int: v}
	}
	return Datum{Kind: KindInt, Int: v}
}

// column loads a column by its value.
func (b *jitBuilder) column(i int) (jitOperand, bool) {
	if i < 0 || i >= len(b.cols) {
		return b.no("a system column")
	}
	kind := jitColumnKind(&b.cols[i].Type, &b.info[i])
	if b.info[i].stored && b.asKey {
		ci := b.info[i]
		ci.stored = false
		kind = jitColumnKind(&b.cols[i].Type, &ci)
	}
	if kind == jit.ColumnOpaque {
		return b.no("a column of type " + b.cols[i].Type.Name)
	}
	if b.join != nil {
		return b.joinColumn(i, kind), true
	}
	if r, ok := b.loaded[i]; ok {
		return jitOperand{class: kind.Class(), reg: r, col: i}, true
	}
	b.need = max(b.need, i+1)
	b.kinds[i] = kind
	o := b.result(kind.Class(), jit.Step{Op: jit.EEOP_SCAN_VAR, Num: i})
	o.col = i
	b.loaded[i] = o.reg
	return o, true
}

// jitConstantCall reports whether e is made of literals and calls of to_date, which is
// stable but has one value in a statement.
func jitConstantCall(e optimizer.Expr) bool {
	calls, others := 0, 0
	optimizer.WalkExprTree(e, func(sub optimizer.Expr) {
		switch x := sub.(type) {
		case *optimizer.FuncCall:
			if x.Name != "to_date" || x.RoutineOID != 0 {
				others++
			}
			calls++
		case *optimizer.BinaryOp, *optimizer.CastExpr, *optimizer.StringConst, *optimizer.IntegerConst, *optimizer.IntervalLit:
		default:
			others++
		}
	})
	return calls > 0 && others == 0
}

// param makes a parameter a constant, whose value loadParams finds at each scan.
func (b *jitBuilder) param(e optimizer.Expr, t *catalog.Type, op jit.Op) (jitOperand, bool) {
	cols := []catalog.Column{{Type: *t}}
	class := jitColumnKind(t, &resolveColTypeInfo(cols)[0]).Class()
	if class == jit.ClassNone {
		return b.no("a parameter of type " + t.Name)
	}
	num := b.constant(jit.Value{Class: class, Null: true})
	b.params = append(b.params, jitParam{num: num, class: class, expr: e})
	o := b.result(class, jit.Step{Op: op, Num: num})
	o.asInt = class == jit.ClassDec
	return o, true
}

// loadParams gives the program the values that its parameters have now. ok is false if
// one is not of the kind that the program expects, or not set: then the scan has to do
// without the program until its next rescan.
func (p *scanProgram) loadParams(ctx *Context) (ok bool) {
	return loadJitParams(ctx, p.params, p.values)
}

func loadJitParams(ctx *Context, params []jitParam, values []jit.Value) (ok bool) {
	for i := range params {
		m := &params[i]
		var d *Datum
		switch x := m.expr.(type) {
		case *optimizer.ParamRef:
			if ctx != nil && x.Number >= 1 && x.Number <= len(ctx.Params) {
				d = &ctx.Params[x.Number-1]
			}
		default:
			var s exprTreeSlab
			if n := s.buildExpr(m.expr); s[n].Kind == ExprOuterColumnRef || s[n].Kind == ExprExecParamRef {
				d = fastRefOperand(&s[n], ctx)
			} else if ctx != nil {
				// With an error the ordinary code fails in its turn, if there is a tuple.
				if v, err := evalExprSlot(m.expr, nil, ctx); err == nil {
					d = &v
				}
			}
		}
		if d == nil {
			return false
		}
		v := jit.Value{Class: m.class, Null: true}
		if !d.IsNull() {
			if v, ok = jitValue(d); ok && v.Class == jit.ClassInt && m.class == jit.ClassDec {
				v.Class = jit.ClassDec
			}
			if !ok || v.Class != m.class {
				return false
			}
		}
		values[m.num] = v
	}
	return true
}

// jitValue is a Datum that is not NULL as a constant.
func jitValue(d *Datum) (jit.Value, bool) {
	switch d.Kind {
	case KindBool:
		v := jit.Value{Class: jit.ClassBool}
		if d.BoolValue() {
			v.Int = 1
		}
		return v, true
	case KindInt:
		return jit.Value{Class: jit.ClassInt, Int: d.Int}, true
	case KindTime:
		date := d.TimeSub == TimeSubDate || d.TimeSub == TimeSubTimestamp || d.TimeSub == TimeSubTimestampTZ
		return jit.Value{Class: jit.ClassTime, Int: d.Int}, date && d.Scale == 0
	case KindNumeric:
		return jit.Value{Class: jit.ClassDec, Int: d.Int, Scale: int32(d.Scale)}, d.Flags == 0 && d.Scale >= 0
	case KindString:
		return jit.Value{Class: jit.ClassStr, Str: string([]byte(d.StringValue()))}, true
	}
	return jit.Value{}, false
}

// toDec is the promotion of an integer by the numeric operators (promoteIntOperand).
func (b *jitBuilder) toDec(o jitOperand) jitOperand {
	if o.class != jit.ClassInt {
		return o
	}
	if o.value != nil {
		v := *o.value
		v.Class = jit.ClassDec
		return jitOperand{class: jit.ClassDec, value: &v, asInt: true, col: -1}
	}
	o = b.result(jit.ClassDec, jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_1, Fn: jit.FnIntToDec, Args: [2]jit.Reg{o.reg}})
	o.asInt = true
	return o
}

// expr is ExecInitExprRec for e, which is slab[idx] too.
func (b *jitBuilder) expr(slab exprTreeSlab, idx int32, e optimizer.Expr) (jitOperand, bool) {
	if idx == noExpr || e == nil {
		return b.no("an empty expression")
	}
	n := &slab[idx]
	if (n.Kind == ExprAdapter || n.Kind == ExprBinaryOp) && jitConstantCall(e) {
		t := optimizer.ExprType(e)
		return b.param(e, &t, jit.EEOP_PARAM_EXEC)
	}
	switch n.Kind {
	case ExprConstVal:
		if n.constVal.IsNull() {
			return jitOperand{col: -1}, true
		}
		v, ok := jitValue(n.constVal)
		if !ok {
			return b.no("a constant of another type")
		}
		return jitOperand{class: v.Class, value: &v, col: -1}, true
	case ExprIntConst:
		return jitOperand{class: jit.ClassInt, value: &jit.Value{Class: jit.ClassInt, Int: int64(binary.LittleEndian.Uint64(n.payload[:]))}, col: -1}, true
	case ExprBoolConst:
		return jitOperand{class: jit.ClassBool, value: &jit.Value{Class: jit.ClassBool, Int: int64(n.payload[0])}, col: -1}, true
	case ExprNullConst:
		return jitOperand{col: -1}, true
	case ExprColumnRef:
		return b.column(n.column())
	case ExprOuterColumnRef:
		if x, ok := e.(*optimizer.OuterColumnRef); ok {
			return b.param(x, &x.Type, jit.EEOP_PARAM_EXEC)
		}
	case ExprExecParamRef:
		if x, ok := e.(*optimizer.ExecParamRef); ok {
			return b.param(x, &x.Type, jit.EEOP_PARAM_EXEC)
		}
	case ExprBinaryOp:
		x, ok := e.(*optimizer.BinaryOp)
		if !ok || n.childA == noExpr || n.childB == noExpr {
			break
		}
		switch op := parser.OpCode(n.payload[0]); op {
		case parser.OpAnd, parser.OpOr:
			return b.boolean(slab, idx, x, op)
		case parser.OpAdd, parser.OpSub, parser.OpMul:
			return b.arithmetic(slab, n, x, op)
		default:
			if !isComparisonOpCode(op) {
				return b.no("operator " + op.String())
			}
			return b.comparison(slab, n, x, op)
		}
	case ExprUnaryOp:
		if x, ok := e.(*optimizer.UnaryOp); ok {
			return b.unary(slab, n, x)
		}
	case ExprNullTest:
		x, ok := e.(*optimizer.IsNullExpr)
		if !ok || n.childA == noExpr {
			break
		}
		op := jit.EEOP_NULLTEST_ISNULL
		if n.payload[0] == 1 {
			op = jit.EEOP_NULLTEST_ISNOTNULL
		}
		return b.nullTest(slab, n.childA, x.Operand, op)
	case ExprCase:
		if x, ok := e.(*optimizer.CaseExpr); ok && len(x.Whens) == len(n.caseInfo.whens) {
			return b.caseExpr(slab, n.caseInfo, x)
		}
	case ExprCoalesce:
		if x, ok := e.(*optimizer.FuncCall); ok {
			return b.coalesce(slab, idx, x)
		}
	case ExprAdapter:
		return b.adapter(e)
	}
	return b.no(jitExprName(e))
}

// jitExprName names an expression that is not supported.
func jitExprName(e optimizer.Expr) string {
	switch x := e.(type) {
	case *optimizer.FuncCall:
		return "function " + x.Name
	case *optimizer.BinaryOp:
		return "operator " + x.Op.String()
	case *optimizer.CastExpr:
		return "a cast to " + x.TargetType
	case *optimizer.InExpr:
		return "IN"
	case *optimizer.SubqueryExpr, *optimizer.ExistsExpr, *optimizer.ArraySubqueryExpr:
		return "a sublink"
	}
	return "another expression"
}

// adapter compiles the expressions that the slab leaves to evalExprSlot.
func (b *jitBuilder) adapter(e optimizer.Expr) (jitOperand, bool) {
	switch x := e.(type) {
	case *optimizer.ParamRef:
		if x.Type.IsArray || isUnknownOperand(x) {
			break
		}
		return b.param(x, &x.Type, jit.EEOP_PARAM_EXTERN)
	case *optimizer.CastExpr:
		return b.cast(x)
	case *optimizer.InExpr:
		return b.inList(x)
	case *optimizer.IsBoolExpr:
		var slab exprTreeSlab
		idx := slab.buildExprCtx(x.Operand, b.ctx)
		if !x.TestTrue && !x.TestFalse { // IS UNKNOWN
			if x.Negated {
				return b.nullTest(slab, idx, x.Operand, jit.EEOP_NULLTEST_ISNOTNULL)
			}
			return b.nullTest(slab, idx, x.Operand, jit.EEOP_NULLTEST_ISNULL)
		}
		o, ok := b.expr(slab, idx, x.Operand)
		if !ok || o.class != jit.ClassBool {
			return b.no("a truth test")
		}
		op := jit.EEOP_BOOLTEST_IS_TRUE
		switch {
		case x.TestTrue && x.Negated:
			op = jit.EEOP_BOOLTEST_IS_NOT_TRUE
		case x.TestFalse && x.Negated:
			op = jit.EEOP_BOOLTEST_IS_NOT_FALSE
		case x.TestFalse:
			op = jit.EEOP_BOOLTEST_IS_FALSE
		}
		return b.result(jit.ClassBool, jit.Step{Op: op, Args: [2]jit.Reg{b.load(o)}}), true
	}
	return b.no(jitExprName(e))
}

// cast compiles the casts between integers and to numeric without a typmod, as evalCast
// does them. A cast of a constant is one.
func (b *jitBuilder) cast(x *optimizer.CastExpr) (jitOperand, bool) {
	if b.ctx != nil && exprFoldable(x) && floatDecimalDigits(x.TargetType) == 0 {
		d, err := evalExprSlot(x, nil, b.ctx)
		if err != nil { // raised by the ordinary code, if a tuple gets there
			return b.no("a cast that fails")
		}
		if d.IsNull() {
			return jitOperand{col: -1}, true
		}
		v, ok := jitValue(&d)
		if !ok {
			return b.no("a constant of another type")
		}
		return jitOperand{class: v.Class, value: &v, col: -1}, true
	}
	width, numeric := uint8(0), false
	switch x.TargetType {
	case "int2", "smallint":
		width = 2
	case "int4", "integer", "int":
		width = 4
	case "int8", "bigint":
		width = 8
	case "numeric", "decimal":
		numeric = true
	}
	if width == 0 && !numeric || x.Typmod != 0 || x.Elem != nil || x.Assigned != nil || x.DomainBase != "" {
		return b.no(jitExprName(x))
	}
	switch x.SourceType {
	case "", "int2", "smallint", "int4", "integer", "int", "int8", "bigint", "numeric", "decimal":
	default: // oid and int4 share their bits
		return b.no("a cast of " + x.SourceType + " to " + x.TargetType)
	}
	var slab exprTreeSlab
	o, ok := b.expr(slab.buildExprOperand(x.Operand, b.ctx))
	switch {
	case !ok:
		return o, false
	case numeric && (o.class == jit.ClassInt || o.class == jit.ClassDec):
		o = b.toDec(o)
		o.asInt = false
		return o, true
	case o.class != jit.ClassInt:
		return b.no("a cast of another type to " + x.TargetType)
	case width == 8:
		return o, true
	}
	return b.result(jit.ClassInt, jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_1, Fn: jit.FnIntToInt, Width: width, Args: [2]jit.Reg{b.load(o)}}), true
}

func (b *jitBuilder) nullTest(slab exprTreeSlab, idx int32, e optimizer.Expr, op jit.Op) (jitOperand, bool) {
	var arg jit.Reg
	if i := slab[idx].column(); i >= 0 && i < len(b.cols) && b.join != nil && b.join.exact {
		r, ok := b.loaded[i]
		if !ok {
			r = b.joinColumn(i, jit.ColumnOpaque).reg
			delete(b.loaded, i) // it is not the value
		}
		arg = r
	} else if i >= 0 && i < len(b.cols) && b.join == nil {
		// The value is not read, so its type does not matter.
		r, ok := b.loaded[i]
		if !ok {
			b.need = max(b.need, i+1)
			r = b.result(jit.ClassNone, jit.Step{Op: jit.EEOP_SCAN_VAR, Num: i}).reg
		}
		arg = r
	} else {
		o, ok := b.expr(slab, idx, e)
		if !ok || o.class == jit.ClassNone {
			return b.no("a NULL test")
		}
		arg = b.load(o)
	}
	return b.result(jit.ClassBool, jit.Step{Op: op, Args: [2]jit.Reg{arg}}), true
}

// boolean compiles AND and OR with all arguments of nested ones.
func (b *jitBuilder) boolean(slab exprTreeSlab, idx int32, x *optimizer.BinaryOp, op parser.OpCode) (jitOperand, bool) {
	type arg struct {
		idx int32
		e   optimizer.Expr
	}
	var args []arg
	var flatten func(idx int32, e optimizer.Expr)
	flatten = func(idx int32, e optimizer.Expr) {
		if n := &slab[idx]; n.Kind == ExprBinaryOp && parser.OpCode(n.payload[0]) == op && n.childA != noExpr && n.childB != noExpr {
			if x, ok := e.(*optimizer.BinaryOp); ok {
				flatten(n.childA, x.Left)
				flatten(n.childB, x.Right)
				return
			}
		}
		args = append(args, arg{idx, e})
	}
	flatten(idx, x)

	first, next, last := jit.EEOP_BOOL_AND_STEP_FIRST, jit.EEOP_BOOL_AND_STEP, jit.EEOP_BOOL_AND_STEP_LAST
	if op == parser.OpOr {
		first, next, last = jit.EEOP_BOOL_OR_STEP_FIRST, jit.EEOP_BOOL_OR_STEP, jit.EEOP_BOOL_OR_STEP_LAST
	}
	out, anynull := b.newReg(jit.ClassBool), b.newReg(jit.ClassBool)
	var jumps []int
	compile := func(i int) bool {
		o, ok := b.expr(slab, args[i].idx, args[i].e)
		if !ok || o.class != jit.ClassBool {
			return b.refuse("an argument of AND or OR that is not boolean")
		}
		s := jit.Step{Op: next, Out: out, Args: [2]jit.Reg{b.load(o), anynull}}
		switch i {
		case 0:
			s.Op = first
		case len(args) - 1:
			s.Op = last
		}
		if at := b.step(s); s.Op != last {
			jumps = append(jumps, at)
		}
		return true
	}
	if !compile(0) || !b.conditional(func() bool {
		for i := 1; i < len(args); i++ {
			if !compile(i) {
				return false
			}
		}
		return true
	}) {
		return jitOperand{}, false
	}
	b.here(jumps...)
	return jitOperand{class: jit.ClassBool, reg: out, col: -1}, true
}

// arithmetic compiles + - * of integers and numerics. An integer result is checked against
// the type that fastIntOverflow checks.
func (b *jitBuilder) arithmetic(slab exprTreeSlab, n *ExprNode, x *optimizer.BinaryOp, op parser.OpCode) (jitOperand, bool) {
	l, ok := b.expr(slab, n.childA, x.Left)
	if !ok {
		return l, false
	}
	r, ok := b.expr(slab, n.childB, x.Right)
	if !ok {
		return r, false
	}
	number := func(o *jitOperand) bool { return o.class == jit.ClassInt || o.class == jit.ClassDec }
	if !number(&l) || !number(&r) {
		return b.no("operator " + op.String() + " of other types")
	}
	s := jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: jit.FnAdd}
	switch op {
	case parser.OpSub:
		s.Fn = jit.FnSub
	case parser.OpMul:
		s.Fn = jit.FnMul
	}
	class := jit.ClassInt
	if l.class == jit.ClassDec || r.class == jit.ClassDec {
		if n.payload[1] != 0 {
			return b.no("an integer result of numerics")
		}
		l, r, class = b.toDec(l), b.toDec(r), jit.ClassDec
	} else {
		s.Width = jitIntWidth(n)
	}
	s.Args = [2]jit.Reg{b.load(l), b.load(r)}
	o := b.result(class, s)
	o.asInt = class == jit.ClassDec && l.asInt && r.asInt
	return o, true
}

// jitIntWidth is the width of the type of an integer result.
func jitIntWidth(n *ExprNode) uint8 {
	switch n.payload[1] {
	case ovfInt2:
		return 2
	case ovfInt4:
		return 4
	}
	return 8
}

func (b *jitBuilder) unary(slab exprTreeSlab, n *ExprNode, x *optimizer.UnaryOp) (jitOperand, bool) {
	o, ok := b.expr(slab, n.childA, x.Operand)
	if !ok {
		return o, false
	}
	number := o.class == jit.ClassInt || o.class == jit.ClassDec
	switch op := parser.OpCode(n.payload[0]); {
	case op == parser.OpNot && o.class == jit.ClassBool:
		return b.result(jit.ClassBool, jit.Step{Op: jit.EEOP_BOOL_NOT_STEP, Args: [2]jit.Reg{b.load(o)}}), true
	case op == parser.OpUnaryPos && number:
		return o, true
	case op == parser.OpUnaryNeg && number:
		s := jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_1, Fn: jit.FnNeg, Args: [2]jit.Reg{b.load(o)}}
		if o.class == jit.ClassInt {
			s.Width = jitIntWidth(n)
		} else if n.payload[1] != 0 {
			return b.no("an integer result of a numeric")
		}
		r := b.result(o.class, s)
		r.asInt = o.asInt
		return r, true
	default:
		return b.no("operator " + op.String() + " of another type")
	}
}

var jitComparisons = map[parser.OpCode]jit.Fn{
	parser.OpEq: jit.FnEq, parser.OpNe: jit.FnNe, parser.OpLt: jit.FnLt,
	parser.OpLe: jit.FnLe, parser.OpGt: jit.FnGt, parser.OpGe: jit.FnGe,
}

func (b *jitBuilder) comparison(slab exprTreeSlab, n *ExprNode, x *optimizer.BinaryOp, op parser.OpCode) (jitOperand, bool) {
	l, ok := b.expr(slab, n.childA, x.Left)
	if !ok {
		return l, false
	}
	r, ok := b.expr(slab, n.childB, x.Right)
	if !ok {
		return r, false
	}
	if n.constVal != nil && !b.coerceLiteral(n, &l, &r) {
		return b.no("a literal of another type")
	}
	le := binary.LittleEndian
	lbp, rbp := le.Uint32(n.payload[8:]), le.Uint32(n.payload[12:])
	var trim [2]bool
	if n.payload[16]&4 != 0 { // two character strings
		if l.class != jit.ClassStr || r.class != jit.ClassStr {
			return b.no("a comparison of other types")
		}
		if lbp > 0 || rbp > 0 {
			trim = [2]bool{lbp > 0 || n.payload[16]&1 != 0, rbp > 0 || n.payload[16]&2 != 0}
		}
	} else if lbp != 0 || rbp != 0 || l.class == jit.ClassStr || r.class == jit.ClassStr {
		return b.no("a comparison of strings with another type")
	}
	return b.compare(jitComparisons[op], l, r, trim)
}

// coerceLiteral is coerceUnknownLit. It needs to know the kind of the other operand.
func (b *jitBuilder) coerceLiteral(n *ExprNode, l, r *jitOperand) bool {
	lit, other := l, r
	if n.payload[16]&2 != 0 {
		lit, other = r, l
	}
	v, ok := jitValue(n.constVal)
	if !ok || lit.value == nil || lit.class != jit.ClassStr || other.class != v.Class || other.asInt || n.constVal.Kind != DatumKind(n.payload[17]) {
		return false
	}
	*lit = jitOperand{class: v.Class, value: &v, col: -1}
	return true
}

// compare is a comparison that evalFastExpr decides by fastCompareDatum, or as text.
func (b *jitBuilder) compare(fn jit.Fn, l, r jitOperand, trim [2]bool) (jitOperand, bool) {
	if l.class == jit.ClassDec || r.class == jit.ClassDec {
		l, r = b.toDec(l), b.toDec(r)
	}
	if l.class != r.class || l.class == jit.ClassNone || l.class == jit.ClassBool {
		return b.no("a comparison of other types")
	}
	for i, o := range []*jitOperand{&l, &r} {
		if trim[i] && o.value != nil {
			v := *o.value
			v.Str = bcTrimRight(v.Str)
			o.value, trim[i] = &v, false
		}
	}
	return b.result(jit.ClassBool, jit.Step{Op: jit.EEOP_FUNCEXPR_STRICT_2, Fn: fn, Trim: trim, Args: [2]jit.Reg{b.load(l), b.load(r)}}), true
}

// jitArms are the alternatives of a CASE or COALESCE. Each has set aside a step that puts
// its value into the common register, whose class is known when all are compiled.
type jitArms struct {
	out  jit.Reg
	vals []jitOperand
	at   []int
}

func (b *jitBuilder) newArms() *jitArms { return &jitArms{out: b.newReg(jit.ClassNone)} }

func (b *jitBuilder) arm(a *jitArms, o jitOperand) {
	if o.class != jit.ClassNone {
		o.reg, o.value = b.load(o), nil
	}
	a.vals = append(a.vals, o)
	a.at = append(a.at, b.step(jit.Step{Op: jit.EEOP_ASSIGN_TMP, Out: a.out, Args: [2]jit.Reg{o.reg}}))
}

// merge gives the arms a common class. An integer beside a numeric becomes one with scale
// 0, which all operators treat alike.
func (b *jitBuilder) merge(a *jitArms) (jitOperand, bool) {
	res := jitOperand{reg: a.out, col: -1}
	for _, o := range a.vals {
		switch {
		case o.class == jit.ClassNone || o.class == res.class:
		case res.class == jit.ClassNone,
			res.class == jit.ClassInt && o.class == jit.ClassDec:
			res.asInt = res.class == jit.ClassInt
			res.class = o.class
		case res.class == jit.ClassDec && o.class == jit.ClassInt:
			res.asInt = true
		default:
			return b.no("a CASE of several types")
		}
		res.asInt = res.asInt || o.asInt
	}
	if res.class == jit.ClassNone {
		return b.no("a CASE without a type")
	}
	b.prog.Regs[a.out] = res.class
	for i, o := range a.vals {
		s := &b.prog.Steps[a.at[i]]
		switch {
		case o.class == jit.ClassNone:
			*s = jit.Step{Op: jit.EEOP_CONST, Out: a.out, Num: b.constant(jit.Value{Class: res.class, Null: true})}
		case o.class != res.class:
			s.Op, s.Fn = jit.EEOP_FUNCEXPR_STRICT_1, jit.FnIntToDec
		}
	}
	return res, true
}

// caseExpr follows evalFastCase: the first WHEN that is true gives the result.
func (b *jitBuilder) caseExpr(slab exprTreeSlab, ci *exprCaseInfo, x *optimizer.CaseExpr) (jitOperand, bool) {
	var operand jitOperand
	if (ci.operand != noExpr) != (x.Operand != nil) || (ci.els != noExpr) != (x.Else != nil) {
		return b.no("CASE")
	}
	if x.Operand != nil {
		o, ok := b.expr(slab, ci.operand, x.Operand)
		if !ok {
			return o, false
		}
		operand = o
	}
	arms := b.newArms()
	var ends []int
	ok := b.conditional(func() bool {
		for i, w := range x.Whens {
			cond, ok := b.expr(slab, ci.whens[i], w.When)
			if !ok {
				return false
			}
			if x.Operand != nil {
				// compareEq, after comparisonOperandsAsBpchar.
				var trim [2]bool
				if operand.class == jit.ClassStr && (ci.opBP > 0 || ci.whenBP[i] > 0) {
					trim = [2]bool{ci.opBP > 0 || ci.opLit, ci.whenBP[i] > 0 || ci.whenLit[i]}
				}
				if operand.class == jit.ClassTime {
					return b.refuse("CASE of a date")
				}
				if cond, ok = b.compare(jit.FnEq, operand, cond, trim); !ok {
					return false
				}
			}
			if cond.class != jit.ClassBool {
				return b.refuse("a WHEN that is not boolean")
			}
			skip := b.step(jit.Step{Op: jit.EEOP_JUMP_IF_NOT_TRUE, Args: [2]jit.Reg{b.load(cond)}})
			if !b.conditional(func() bool {
				then, ok := b.expr(slab, ci.thens[i], w.Then)
				if ok {
					b.arm(arms, then)
				}
				return ok
			}) {
				return false
			}
			ends = append(ends, b.step(jit.Step{Op: jit.EEOP_JUMP}))
			b.here(skip)
		}
		els := jitOperand{col: -1}
		if x.Else != nil {
			var ok bool
			if els, ok = b.expr(slab, ci.els, x.Else); !ok {
				return false
			}
		}
		b.arm(arms, els)
		return true
	})
	if !ok {
		return jitOperand{}, false
	}
	b.here(ends...)
	return b.merge(arms)
}

// coalesce follows the chain of ExprCoalesce nodes, which end with the last argument.
func (b *jitBuilder) coalesce(slab exprTreeSlab, idx int32, x *optimizer.FuncCall) (jitOperand, bool) {
	arms := b.newArms()
	var ends []int
	ok := b.conditional(func() bool {
		for i, arg := range x.Args {
			at, last := idx, i == len(x.Args)-1
			if !last {
				if idx == noExpr || slab[idx].Kind != ExprCoalesce {
					return b.refuse("COALESCE")
				}
				at, idx = slab[idx].childA, slab[idx].childB
			}
			o, ok := b.expr(slab, at, arg)
			if !ok {
				return false
			}
			if last {
				b.arm(arms, o)
				return true
			}
			if o.class == jit.ClassNone {
				continue
			}
			o.reg, o.value = b.load(o), nil
			skip := b.step(jit.Step{Op: jit.EEOP_JUMP_IF_NULL, Args: [2]jit.Reg{o.reg}})
			b.arm(arms, o)
			ends = append(ends, b.step(jit.Step{Op: jit.EEOP_JUMP}))
			b.here(skip)
		}
		return false
	})
	if !ok {
		return jitOperand{}, b.refuse("COALESCE")
	}
	b.here(ends...)
	return b.merge(arms)
}

// inList compiles IN and NOT IN with a list of literals (evalInExprScalarRow).
func (b *jitBuilder) inList(x *optimizer.InExpr) (jitOperand, bool) {
	if x.Plan != nil || x.AnyOp != 0 || x.NotEqualAny || x.UnknownEqFalse || b.ctx == nil || !inListIsLiteral(x) {
		return b.no("IN")
	}
	values, itemBP, itemLit, c, err := inListItems(x, nil, b.ctx)
	if err != nil || c == nil || len(values) == 0 {
		return b.no("IN")
	}
	var slab exprTreeSlab
	o, ok := b.expr(slab.buildExprOperand(x.Operand, b.ctx))
	if !ok {
		return o, false
	}
	opBP := declaredBpcharTypmod(x.Operand)
	list, trim, ok := b.listOf(&o, values, itemBP, itemLit, c, opBP)
	if !ok {
		return b.no("IN with items of another type")
	}
	s := jit.Step{Op: jit.EEOP_SCALARARRAYOP, Negate: x.Negated, Trim: [2]bool{trim}, Args: [2]jit.Reg{b.load(o)}, Num: b.constant(list)}
	return b.result(jit.ClassBool, s), true
}

// buildExprOperand compiles an operand of an expression that has no nodes in a slab.
func (s exprTreeSlab) buildExprOperand(e optimizer.Expr, ctx *Context) (exprTreeSlab, int32, optimizer.Expr) {
	idx := s.buildExprCtx(e, ctx)
	return s, idx, e
}

// listOf makes the items of an IN list a constant of the class of its operand o, which
// becomes a numeric if one of the items is. trim is for the operand.
func (b *jitBuilder) listOf(o *jitOperand, values []Datum, itemBP []int64, itemLit []bool, c *inListConst, opBP int64) (list jit.Value, trim, ok bool) {
	var kind DatumKind
	switch o.class {
	case jit.ClassStr:
		// The strings of a column of these types are compared as they are.
		if o.col < 0 || b.kinds[o.col] != jit.ColumnText {
			return list, false, false
		}
	case jit.ClassInt:
		kind = KindInt
	case jit.ClassDec:
		kind = KindNumeric
	case jit.ClassTime:
		// compareEq goes through time.Time, which has all values of a date but not all
		// of a timestamp.
		if o.col < 0 || b.kinds[o.col] != jit.ColumnDate {
			return list, false, false
		}
		kind = KindTime
	default:
		return list, false, false
	}
	coerced := c.coercedItems(kind, opBP, false)
	null := false
	items := make([]jit.Value, 0, len(values))
	for i := range values {
		d := &values[i]
		if d.IsNull() {
			null = true
			continue
		}
		if opBP <= 0 && itemBP[i] > 0 {
			return list, false, false
		}
		if d.Kind == KindString && o.class != jit.ClassStr {
			if d = &coerced[i]; d.Kind != kind || o.asInt {
				return list, false, false
			}
		}
		v, ok := jitValue(d)
		if !ok || d.Kind == KindTime && d.IsTimestampNotFinite() {
			return list, false, false
		}
		if v.Class == jit.ClassDec && o.class == jit.ClassInt {
			*o = b.toDec(*o)
		}
		if v.Class == jit.ClassInt && o.class == jit.ClassDec {
			v.Class = jit.ClassDec
		}
		if o.class == jit.ClassStr && (itemBP[i] > 0 || opBP > 0 && itemLit[i]) {
			v.Str = bcTrimRight(v.Str)
		}
		items = append(items, v)
	}
	var ints []int64
	var decs []jit.Decimal
	var strs []string
	for _, v := range items {
		switch {
		case o.class == jit.ClassDec && (v.Class == jit.ClassDec || v.Class == jit.ClassInt):
			decs = append(decs, jit.Decimal{Mantissa: v.Int, Scale: v.Scale})
		case v.Class != o.class:
			return list, false, false
		case v.Class == jit.ClassStr:
			strs = append(strs, v.Str)
		default:
			ints = append(ints, v.Int)
		}
	}
	switch o.class {
	case jit.ClassStr:
		return jit.StrList(strs, null), opBP > 0, true
	case jit.ClassDec:
		list, ok = jit.DecList(decs, null)
		return list, false, ok
	}
	return jit.IntList(o.class, ints, null), false, true
}
