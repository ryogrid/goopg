package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/jit"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// joinProgram is the program of a join filter (jit.KernelJoin), or that of an aggregate over
// rows in blocks (jit.KernelAggBatch). The columns of the outer row are constants of it,
// those of the inner side, and all of the aggregate, come from blocks.
type joinProgram struct {
	prog   *jit.KernelProgram
	values []jit.Value
	params []jitParam

	lw    int          // the columns of the outer side
	outer []joinColumn // by constant
	inner []joinColumn // by column of the program
	whole bool         // the program is all of the filter, not only its first conjuncts

	// exact is set for aggregates: a value has to be of the kind that a scan has for the type
	// of the column, so that the kernel's results are of the same kind as Go's.
	exact bool
}

// joinColumn is a column of a side, with the constant or column of the program it is.
type joinColumn struct {
	col  int
	num  int
	kind jit.ColumnKind
	tstz bool // it is a timestamptz
}

// planJoinProgram compiles the leading conjuncts of the filter qual, over pairs whose
// first lw columns are of the outer side. It returns nil if the first is not supported, and
// what is not supported.
func planJoinProgram(ctx *Context, qual optimizer.Expr, cols []catalog.Column, lw int) (*joinProgram, string) {
	// The nodes have the constants folded, unlike those with which the pairs are judged in
	// Go: that they have the same value is what folding is about.
	var slab exprTreeSlab
	idx := slab.buildQual(qual, ctx)
	if idx == noExpr {
		return nil, "no condition"
	}
	p := &joinProgram{lw: lw, whole: true}
	b := newJitBuilder(ctx, cols, ctx.resolveColTypes(cols))
	b.join = p
	b.prog.Kind = jit.KernelJoin
	var walk func(e optimizer.Expr, idx int32)
	walk = func(e optimizer.Expr, idx int32) {
		if n := &slab[idx]; n.Kind == ExprBinaryOp && parser.OpCode(n.payload[0]) == parser.OpAnd {
			if x, ok := e.(*optimizer.BinaryOp); ok && n.childA != noExpr && n.childB != noExpr {
				walk(x.Left, n.childA)
				walk(x.Right, n.childB)
				return
			}
		}
		outer, inner := len(p.outer), len(p.inner)
		if p.whole && !b.section(func() bool { return b.qual(slab, idx, e) }) {
			p.outer, p.inner, p.whole = p.outer[:outer], p.inner[:inner], false
		}
	}
	walk(qual, idx)
	if len(b.prog.Steps) == 0 || len(p.inner) == 0 {
		return nil, b.refused
	}
	return p.finish(b)
}

// finish makes the program of what b has compiled.
func (p *joinProgram) finish(b *jitBuilder) (*joinProgram, string) {
	b.step(jit.Step{Op: jit.EEOP_DONE_RETURN})
	for _, c := range p.inner {
		b.prog.Columns = append(b.prog.Columns, jit.Column{Kind: c.kind})
	}
	for i := range b.values {
		b.prog.Consts = append(b.prog.Consts, b.values[i].Const())
	}
	prog, err := jit.NewKernelProgram(b.prog)
	if err != nil {
		return nil, err.Error()
	}
	p.prog, p.values, p.params = prog, b.values, b.params
	return p, b.refused
}

// joinColumn loads column i of the pair. The type of a column above a scan does not say
// whether a number is a KindInt or a KindNumeric.
func (b *jitBuilder) joinColumn(i int, kind jit.ColumnKind) jitOperand {
	o := jitOperand{class: kind.Class(), col: i, asInt: kind.Class() == jit.ClassDec && !b.join.exact}
	if r, ok := b.loaded[i]; ok {
		o.reg = r
		return o
	}
	p := b.join
	b.kinds[i] = kind
	var s jit.Step
	if i < p.lw {
		s = jit.Step{Op: jit.EEOP_OUTER_VAR, Num: b.constant(jit.Value{Class: o.class, Null: true})}
		p.outer = append(p.outer, joinColumn{i, s.Num, kind, b.info[i].isTSTZ})
	} else {
		s = jit.Step{Op: jit.EEOP_INNER_VAR}
		at := -1
		for k := range p.inner { // loaded in a part that not every pair reaches
			if p.inner[k].col == i-p.lw {
				at = k
			}
		}
		if at < 0 {
			at = len(p.inner)
			p.inner = append(p.inner, joinColumn{i - p.lw, at, kind, b.info[i].isTSTZ})
		} else if kind != jit.ColumnOpaque {
			p.inner[at].kind = kind
		}
		s.Num = at
	}
	o.reg = b.result(o.class, s).reg
	b.loaded[i] = o.reg
	return o
}

// value is the value of the column in a row. ok is false if it is not of the kind that the
// type of the column stands for.
func (c *joinColumn) value(row Row) (v jit.Value, ok bool) {
	if c.col >= len(row) {
		return v, false
	}
	d := &row[c.col]
	class := c.kind.Class()
	if d.IsNull() {
		return jit.Value{Class: class, Null: true}, true
	}
	if class == jit.ClassStr && d.Kind == KindString {
		return jit.Value{Class: class, Str: stringValueInline(d)}, true // it is copied
	}
	v, ok = jitValue(d)
	if v.Class == jit.ClassInt && class == jit.ClassDec {
		v.Class = class
	}
	if c.kind == jit.ColumnDate && d.TimeSub != TimeSubDate {
		ok = false
	}
	return v, ok && v.Class == class
}

// loadOuter makes an outer row the one that the program is about.
func (p *joinProgram) loadOuter(row Row) (ok bool) {
	for i := range p.outer {
		c := &p.outer[i]
		if p.values[c.num], ok = c.value(row); !ok {
			return false
		}
	}
	return true
}

// add copies an inner row into the block.
func (p *joinProgram) add(b *jit.RowBlock, row Row) {
	for i := range p.inner {
		c := &p.inner[i]
		v, ok := c.value(row)
		b.Set(i, b.Rows, &v)
		if !ok {
			b.Columns[i].State[b.Rows] = jit.CellRedo
		}
	}
	b.Rows++
}
