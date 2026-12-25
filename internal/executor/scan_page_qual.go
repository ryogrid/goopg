package executor

import (
	"encoding/binary"
	"math"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// pageQual is the leading conjuncts of a scan's qual that compare columns with
// constants or with each other, evaluated on the bytes of the tuple in the page.
// A row that they reject costs no Datum and no copy, as in PG, whose slot has
// pointers into the page. What it cannot judge is left to the qual itself, so each
// step has the rule of evalFastExpr for the same operands.
type pageQual struct {
	steps []pageStep
	info  []colTypeInfo // of the columns up to the last one that a step reads
	offs  []int32       // where each of them starts in this tuple, -1 for NULL
	whole bool          // the steps are the whole qual

	// A qual that rejects few of the first scanLeadProbeRows rows is switched off:
	// the columns of the rows that it passes are read twice.
	seen, rejected int
}

// pageQualDisabled is for the tests of what comes after it.
var pageQualDisabled bool

type pageStep struct {
	kind   pageStepKind
	op     parser.OpCode
	a, b   pageOperand
	need   int // the columns before this one must be located
	text   *inListText
	ints   []int64
	null   bool // the list has a NULL
	negate bool
}

type pageStepKind uint8

const (
	pageCompareInt pageStepKind = iota // also dates and timestamps
	pageCompareNumeric
	pageCompareText
	pageInText
	pageInInt
	pageNullTest
)

// pageOperand is a column, or a constant if col is -1.
type pageOperand struct {
	col   int
	load  pageLoad
	trim  bool // compares without trailing blanks
	value Datum
	text  string
}

type pageLoad uint8

const (
	loadNone pageLoad = iota
	loadInt2
	loadInt4
	loadInt8
	loadTimestamp
	loadDate
	loadNumeric
	loadText
)

func (l pageLoad) isInt() bool  { return l >= loadInt2 && l <= loadInt8 }
func (l pageLoad) isTime() bool { return l == loadTimestamp || l == loadDate }

type pageVerdict uint8

const (
	pageUnknown pageVerdict = iota // the qual has to decide
	pageReject
	pagePass
)

func pageLoadOf(ci *colTypeInfo, t catalog.Type) pageLoad {
	if t.IsArray {
		return loadNone
	}
	switch ci.intWidth {
	case 2:
		return loadInt2
	case 4:
		return loadInt4
	case 8:
		return loadInt8
	}
	switch ci.lower {
	case "timestamp", "timestamptz":
		return loadTimestamp
	case "date":
		return loadDate
	case "text", "varchar", "character varying", "bpchar", "char", "character":
		if ci.isVarlena {
			return loadText
		}
	}
	if ci.isNumeric {
		return loadNumeric
	}
	return loadNone
}

// planPageQual compiles the qual, which is slab[idx] too. It returns nil if the first
// conjunct is not one for the page.
func planPageQual(ctx *Context, slab exprTreeSlab, idx int32, qual optimizer.Expr, cols []catalog.Column, info []colTypeInfo) *pageQual {
	q := &pageQual{whole: true}
	var walk func(e optimizer.Expr, idx int32) bool
	walk = func(e optimizer.Expr, idx int32) bool {
		if idx == noExpr {
			return false
		}
		n := &slab[idx]
		if b, ok := e.(*optimizer.BinaryOp); ok && b.Op == parser.OpAnd && n.Kind == ExprBinaryOp && n.constVal == nil {
			return walk(b.Left, n.childA) && walk(b.Right, n.childB)
		}
		s, ok := pageStepOf(ctx, slab, n, e, cols, info)
		if !ok {
			return false
		}
		s.need = max(s.a.col, s.b.col) + 1
		for i := range info[:s.need] {
			if info[i].skipLen == 0 {
				return false
			}
		}
		q.steps = append(q.steps, s)
		if s.need > len(q.info) {
			q.info = info[:s.need]
		}
		return true
	}
	q.whole = walk(qual, idx)
	if len(q.steps) == 0 {
		return nil
	}
	q.offs = make([]int32, len(q.info))
	return q
}

func pageStepOf(ctx *Context, slab exprTreeSlab, n *ExprNode, e optimizer.Expr, cols []catalog.Column, info []colTypeInfo) (s pageStep, ok bool) {
	column := func(i int) (pageOperand, bool) {
		if i < 0 || i >= len(info) {
			return pageOperand{}, false
		}
		o := pageOperand{col: i, load: pageLoadOf(&info[i], cols[i].Type)}
		return o, o.load != loadNone
	}
	s.b.col = -1
	switch n.Kind {
	case ExprNullTest:
		s.kind, s.negate = pageNullTest, n.payload[0] == 1
		if n.childA != noExpr {
			s.a.col = slab[n.childA].column()
		}
		return s, n.childA != noExpr && s.a.col >= 0 && s.a.col < len(info)
	case ExprAdapter:
		x, isIn := e.(*optimizer.InExpr)
		if !isIn || x.AnyOp != 0 || x.NotEqualAny || x.UnknownEqFalse || !inListIsLiteral(x) {
			return s, false
		}
		col, isCol := x.Operand.(*optimizer.ColumnRef)
		if !isCol {
			return s, false
		}
		if s.a, ok = column(col.Index); !ok {
			return s, false
		}
		values, _, _, c, err := inListItems(x, nil, ctx)
		if err != nil || c == nil || len(values) == 0 {
			return s, false
		}
		s.negate = x.Negated
		if c.text != nil && s.a.load == loadText {
			s.kind, s.text = pageInText, c.text
			return s, true
		}
		if !s.a.load.isInt() || len(values) >= minHashedInListItems {
			return s, false
		}
		s.kind = pageInInt
		for _, v := range values {
			switch {
			case v.IsNull():
				s.null = true
			case v.Kind == KindInt:
				s.ints = append(s.ints, v.Int)
			default:
				return s, false
			}
		}
		return s, true
	case ExprBinaryOp:
	default:
		return s, false
	}
	s.op = parser.OpCode(n.payload[0])
	if !s.op.IsComparison() || n.childA == noExpr || n.childB == noExpr {
		return s, false
	}
	operand := func(idx int32, literal bool) (pageOperand, bool) {
		if literal && n.constVal != nil {
			return pageOperand{col: -1, value: *n.constVal}, true
		}
		if c := &slab[idx]; c.Kind == ExprConstVal && !c.constVal.IsNull() {
			return pageOperand{col: -1, value: *c.constVal}, true
		}
		return column(slab[idx].column())
	}
	if s.a, ok = operand(n.childA, n.payload[16]&1 != 0); !ok {
		return s, false
	}
	if s.b, ok = operand(n.childB, n.payload[16]&2 != 0); !ok || s.a.col < 0 && s.b.col < 0 {
		return s, false
	}
	is := func(o *pageOperand, load func(pageLoad) bool, k DatumKind) bool {
		return o.col >= 0 && load(o.load) || o.col < 0 && o.value.Kind == k && o.value.Scale == 0
	}
	lbp, rbp := binary.LittleEndian.Uint32(n.payload[8:]), binary.LittleEndian.Uint32(n.payload[12:])
	if n.payload[16]&4 != 0 { // two character strings
		text := func(l pageLoad) bool { return l == loadText }
		if n.constVal != nil || !is(&s.a, text, KindString) || !is(&s.b, text, KindString) {
			return s, false
		}
		if lbp > 0 || rbp > 0 {
			s.a.trim = lbp > 0 || n.payload[16]&1 != 0
			s.b.trim = rbp > 0 || n.payload[16]&2 != 0
		}
		for _, o := range []*pageOperand{&s.a, &s.b} {
			if o.col < 0 {
				if o.text = strings.Clone(o.value.StringValue()); o.trim {
					o.text = bcTrimRight(o.text)
				}
			}
		}
		s.kind = pageCompareText
		return s, true
	}
	if lbp != 0 || rbp != 0 {
		return s, false
	}
	switch {
	case is(&s.a, pageLoad.isInt, KindInt) && is(&s.b, pageLoad.isInt, KindInt),
		is(&s.a, pageLoad.isTime, KindTime) && is(&s.b, pageLoad.isTime, KindTime):
		s.kind = pageCompareInt
		return s, true
	}
	for _, o := range []*pageOperand{&s.a, &s.b} {
		switch {
		case o.col >= 0 && (o.load == loadNumeric || o.load.isInt()):
		case o.col < 0 && (o.value.Kind == KindInt || o.value.Kind == KindNumeric && !isBigNumeric(o.value)):
		default:
			return s, false
		}
	}
	s.kind = pageCompareNumeric
	return s, true
}

// locate walks the tuple from column i at off to the column end, as skipColumnRun
// does, and notes where each column starts. It returns -1 for a tuple that the decoder
// has to read: a value out of line, or one that is cut off.
func (q *pageQual) locate(data, bitmap []byte, i, end, off int) int {
	offs := q.offs[:end]
	for ; i < end; i++ {
		if len(bitmap) > 0 && bitmap[i>>3]>>(uint(i)&7)&1 == 0 {
			offs[i] = -1
			continue
		}
		ci := &q.info[i]
		n := int(ci.skipLen)
		if n > 0 {
			if a := ci.align; a > 1 {
				off = (off + a - 1) &^ (a - 1)
			}
			if len(data)-off < n {
				return -1
			}
			offs[i] = int32(off)
			off += n
			continue
		}
		if off >= len(data) {
			return -1
		}
		b := data[off]
		if b == 0 {
			if a := ci.align; a > 1 {
				off = (off + a - 1) &^ (a - 1)
			}
			if off >= len(data) {
				return -1
			}
			b = data[off]
		}
		if b&1 != 0 {
			if n = int(b >> 1); n == 0 {
				return -1 // a TOAST pointer
			}
		} else {
			if len(data)-off < 4 {
				return -1
			}
			if n = int(binary.LittleEndian.Uint32(data[off:]) >> 2); n < 4 {
				return -1
			}
		}
		if n > len(data)-off {
			return -1
		}
		offs[i] = int32(off)
		off += n
	}
	return off
}

// judge evaluates the steps. As in ExecQual the first conjunct that is FALSE or NULL
// rejects the row.
func (q *pageQual) judge(data, bitmap []byte, natts int) pageVerdict {
	if natts < len(q.info) {
		return pageUnknown
	}
	at, off := 0, 0
	for i := range q.steps {
		s := &q.steps[i]
		if s.need > at {
			if off = q.locate(data, bitmap, at, s.need, off); off < 0 {
				return pageUnknown
			}
			at = s.need
		}
		if v := q.step(s, data); v != pagePass {
			return v
		}
	}
	return pagePass
}

func (q *pageQual) step(s *pageStep, data []byte) pageVerdict {
	null := s.a.col >= 0 && q.offs[s.a.col] < 0
	if s.kind == pageNullTest {
		return passIf(null != s.negate)
	}
	if null || s.b.col >= 0 && q.offs[s.b.col] < 0 {
		return pageReject
	}
	switch s.kind {
	case pageCompareInt:
		a, okA := q.int(&s.a, data)
		b, okB := q.int(&s.b, data)
		if !okA || !okB {
			return pageUnknown
		}
		c := 0
		if a < b {
			c = -1
		} else if a > b {
			c = 1
		}
		return passIf(cmpResult(s.op, c))
	case pageCompareNumeric:
		a, okA := q.numeric(&s.a, data)
		b, okB := q.numeric(&s.b, data)
		if !okA || !okB {
			return pageUnknown
		}
		c, ok := fastCompareDatum(&a, &b)
		if !ok {
			return pageUnknown
		}
		return passIf(cmpResult(s.op, c))
	case pageCompareText:
		a, okA := q.text(&s.a, data)
		b, okB := q.text(&s.b, data)
		if !okA || !okB {
			return pageUnknown
		}
		switch s.op {
		case parser.OpEq:
			return passIf(a == b)
		case parser.OpNe:
			return passIf(a != b)
		}
		return passIf(cmpResult(s.op, strings.Compare(a, b)))
	case pageInText:
		a, ok := q.text(&s.a, data)
		if !ok {
			return pageUnknown
		}
		if s.text.trimOperand {
			a = bcTrimRight(a)
		}
		for _, item := range s.text.items {
			if item == a {
				return passIf(!s.negate)
			}
		}
		return passIf(s.negate && !s.text.hasNull)
	case pageInInt:
		a, _ := q.int(&s.a, data)
		for _, v := range s.ints {
			if v == a {
				return passIf(!s.negate)
			}
		}
		return passIf(s.negate && !s.null)
	}
	return pageUnknown
}

func passIf(ok bool) pageVerdict {
	if ok {
		return pagePass
	}
	return pageReject
}

// int is what the Datum of the operand has in Int. ok is false for the dates that need
// newDateDatumFromPGDays.
func (q *pageQual) int(o *pageOperand, data []byte) (v int64, ok bool) {
	if o.col < 0 {
		return o.value.Int, true
	}
	data = data[q.offs[o.col]:]
	switch o.load {
	case loadInt2:
		return int64(int16(binary.LittleEndian.Uint16(data))), true
	case loadInt4:
		return int64(int32(binary.LittleEndian.Uint32(data))), true
	case loadDate:
		days := int32(binary.LittleEndian.Uint32(data))
		if days == math.MinInt32 || days < pgDateMinDay || days >= pgDateFarDay {
			return 0, false
		}
		return int64(days) * 86400 * timeCarrierUnitsPerSecond, true
	}
	return int64(binary.LittleEndian.Uint64(data)), true
}

func (q *pageQual) numeric(o *pageOperand, data []byte) (Datum, bool) {
	if o.col < 0 {
		return o.value, true
	}
	if o.load != loadNumeric {
		v, _ := q.int(o, data)
		return Datum{Kind: KindInt, Int: v}, true
	}
	payload, ok := varlenaInPlace(data[q.offs[o.col]:])
	if !ok {
		return Datum{}, false
	}
	v, scale, ok := nodes.NumericInt64FromStoredPayload(payload)
	return Datum{Kind: KindNumeric, Int: v, Scale: scale}, ok
}

// text aliases the page: it is for a comparison only.
func (q *pageQual) text(o *pageOperand, data []byte) (string, bool) {
	if o.col < 0 {
		return o.text, true
	}
	payload, ok := varlenaInPlace(data[q.offs[o.col]:])
	if !ok {
		return "", false
	}
	d := Datum{Buf: payload}
	s := stringValueInline(&d)
	if o.trim {
		s = bcTrimRight(s)
	}
	return s, true
}

// varlenaInPlace is the payload of a value that locate measured, not ok if it is
// compressed.
func varlenaInPlace(data []byte) ([]byte, bool) {
	if b := data[0]; b&1 != 0 {
		return data[1:b>>1], true
	} else if b&3 != 0 {
		return nil, false
	}
	return data[4 : binary.LittleEndian.Uint32(data)>>2], true
}

// pageQualJudges asks the page qual about a tuple. While it is probed it counts, and a
// qual that rejects too little is given up.
func (o *seqScanOp) pageQualJudges(data, bitmap []byte, natts int) pageVerdict {
	q := o.pageQual
	v := q.judge(data, bitmap, natts)
	if q.seen < scanLeadProbeRows {
		q.seen++
		if v == pageReject {
			q.rejected++
		}
		if q.seen == scanLeadProbeRows && q.rejected*4 < q.seen {
			o.pageQual = nil
		}
	}
	return v
}
