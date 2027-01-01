package executor

import (
	"bytes"
	"encoding/binary"
	"hash/maphash"

	"github.com/goopg/goopg/internal/parser"
)

// A plain nested loop reads its cached inner rows again for each outer row, and its join
// filter mostly begins with the equality of two columns. nlFilter keeps a hash of that
// column for each cached row, and finds with it the next row that can be equal. The rows
// between are those whose join filter is false or NULL at this conjunct, so nothing else
// of the filter would run for them. A row that it finds is judged as without it.

const (
	// nlFilterBlock is the number of rows that are filled at once, or fewer at the start.
	nlFilterBlock = 1024
	// nlFilterRowBytes is what the filter keeps of a row.
	nlFilterRowBytes = 8 + 1
)

type nlFilter struct {
	outer, inner int     // the columns, by their number on their side
	str          bool    // strings; otherwise numbers, or dates and timestamps
	trim         [2]bool // compare the outer, the inner string without trailing blanks
	kind         DatumKind

	// Of the first rows of the cache. A tag is a byte of the hash, or 0 for a NULL.
	tags []uint8
	keys []uint64

	// The key of the outer row.
	ready bool
	null  bool
	tag   uint8
	key   uint64

	looked, found int
	off           bool
}

var (
	nlFilterDisabled bool // for tests
	nlFilterSeed     = maphash.MakeSeed()
)

// newNLFilter returns nil if the join filter has no conjunct for it.
func newNLFilter(o *joinOp, mat *materializeOp, lw int) *nlFilter {
	if nlFilterDisabled || mat == nil || lw <= 0 || o.plan.Predicate == nil || o.probeQual != nil {
		return nil
	}
	o.compilePredicate()
	var f *nlFilter
	// walk goes through the conjuncts up to one that serves, or that could raise an error.
	var walk func(idx int32) bool
	walk = func(idx int32) bool {
		if idx == noExpr {
			return false
		}
		n := &o.predExprs[idx]
		if n.Kind != ExprBinaryOp || n.childA == noExpr || n.childB == noExpr {
			return false
		}
		op := parser.OpCode(n.payload[0])
		if op == parser.OpAnd {
			return walk(n.childA) && walk(n.childB)
		}
		l, r := o.predExprs[n.childA].column(), o.predExprs[n.childB].column()
		if !op.IsComparison() || l < 0 || r < 0 || n.constVal != nil {
			return false
		}
		str := n.payload[16]&4 != 0
		lbp, rbp := binary.LittleEndian.Uint32(n.payload[8:]), binary.LittleEndian.Uint32(n.payload[12:])
		if !str && (lbp != 0 || rbp != 0) {
			return false
		}
		if op == parser.OpEq && (l < lw) != (r < lw) {
			f = &nlFilter{outer: l, inner: r, str: str}
			if lbp > 0 || rbp > 0 {
				f.trim = [2]bool{lbp > 0 || n.payload[16]&1 != 0, rbp > 0 || n.payload[16]&2 != 0}
			}
			if r < lw {
				f.outer, f.inner, f.trim = r, l, [2]bool{f.trim[1], f.trim[0]}
			}
			f.inner -= lw
			return false
		}
		return str || o.isIntColumn(l, lw) && o.isIntColumn(r, lw)
	}
	walk(o.predIdx)
	return f
}

// isIntColumn reports whether column i of the joined row is an integer.
func (o *joinOp) isIntColumn(i, lw int) bool {
	s := o.left.Schema()
	if i >= lw {
		s, i = o.right.Schema(), i-lw
	}
	if i >= len(s) || s[i].Type.IsArray {
		return false
	}
	switch s[i].Type.Name {
	case "int2", "smallint", "int4", "int", "integer", "int8", "bigint", "smallserial", "serial", "bigserial":
		return true
	}
	return false
}

// hash gives the key of a value. ok is false for a value of another kind than the filter
// is for: its comparison has rules of its own.
func (f *nlFilter) hash(d *Datum, trim bool) (key uint64, tag uint8, ok bool) {
	kind := d.Kind
	switch {
	case kind == KindNull:
		return 0, 0, true
	case f.str:
		if kind != KindString {
			return 0, 0, false
		}
		s := stringValueInline(d)
		if trim {
			s = bcTrimRight(s)
		}
		key = maphash.String(nlFilterSeed, s)
		return key, uint8(key>>56)%255 + 1, true
	case kind == KindInt || kind == KindNumeric && !isBigNumeric(*d):
		// Equal numbers of any scale have the same key.
		kind = KindNumeric
		m, scale := d.Int, int64(0)
		if d.Kind == KindNumeric {
			scale = int64(d.Scale)
		}
		for m != 0 && m%10 == 0 {
			m, scale = m/10, scale-1
		}
		if m == 0 {
			scale = 0
		}
		key = uint64(m) ^ uint64(scale)<<48
	case kind == KindTime && d.Scale == 0:
		key = uint64(d.Int)
	default:
		return 0, 0, false
	}
	if f.kind == KindNull {
		f.kind = kind
	}
	return key, uint8(key*0x9E3779B97F4A7C15>>56)%255 + 1, kind == f.kind
}

// fill adds rows of the cache: not all, as the join can find its match in the first ones.
// The filter is given up if the cache has gone to disk, or if there is no room in work_mem
// for both.
func (f *nlFilter) fill(b *materialBuffer) {
	from := len(f.keys)
	to := min(b.count, from+min(max(from, 64), nlFilterBlock))
	if b.onDisk() || b.limit > 0 && b.bytes+int64(to*nlFilterRowBytes) > b.limit {
		f.giveUp()
		return
	}
	for i := from; i < to; i++ {
		row, err := b.rowAt(i)
		if err != nil || f.inner >= len(row) {
			f.giveUp()
			return
		}
		key, tag, ok := f.hash(&row[f.inner], f.trim[1])
		if !ok {
			f.giveUp()
			return
		}
		f.keys = append(f.keys, key)
		f.tags = append(f.tags, tag)
	}
}

func (f *nlFilter) giveUp() { f.off, f.keys, f.tags = true, nil, nil }

// next returns the first row from number at on that can be equal, or the number of the row
// up to which there is none.
func (f *nlFilter) next(at int) int {
	end := min(len(f.keys), at+16*nlFilterBlock)
	if f.null {
		return end
	}
	for at < end {
		i := bytes.IndexByte(f.tags[at:end], f.tag)
		if i < 0 {
			return end
		}
		if at += i; f.keys[at] == f.key {
			break
		}
		at++
	}
	return at
}

// skipInner moves the inner side to the next cached row that can match the outer row. It
// is false if it only came to the end of a block.
func (m *nlJoinStream) skipInner() bool {
	f, at := m.filter, m.innerIdx
	if at == len(f.keys) {
		if f.fill(&m.mat.buf); f.off {
			return true
		}
	}
	if !f.ready {
		if f.outer >= len(m.outerRow) || len(m.outerRow) != m.lw {
			f.giveUp()
			return true
		}
		var ok bool
		if f.key, f.tag, ok = f.hash(&m.outerRow[f.outer], f.trim[0]); !ok {
			f.giveUp()
			return true
		}
		f.ready, f.null = true, f.tag == 0
	}
	to := f.next(at)
	m.rejectInner(to)
	f.looked += to - at
	if to == len(f.keys) || f.keys[to] != f.key || f.null {
		return false
	}
	f.looked++
	f.found++
	if f.looked >= nlFilterBlock {
		if f.found > f.looked/2 {
			f.giveUp()
		}
		f.looked, f.found = 0, 0
	}
	return true
}

// rejectInner passes over the cached rows before number to, for which the join filter is
// not true.
func (m *nlJoinStream) rejectInner(to int) {
	n := to - m.innerIdx
	if n == 0 {
		return
	}
	m.innerIdx, m.mat.pos = to, to
	if m.o.joinFilterRemoved != nil {
		*m.o.joinFilterRemoved += int64(n)
	}
	if m.innerStats != nil {
		m.innerStats.skipped(n)
	}
}

// nlInnerStats returns the node under EXPLAIN ANALYZE that counts the rows of the inner
// side, or nil.
func nlInnerStats(op Operator) *instrumentedOp {
	for {
		switch t := op.(type) {
		case *instrumentedOp:
			return t
		case *opNodeOperator:
			if t.tree == nil || t.idx < 0 || int(t.idx) >= len(t.tree.ops) {
				return nil
			}
			st, ok := t.tree.ops[t.idx].state.(*opAdapterState)
			if !ok {
				return nil
			}
			op = st.op
		default:
			return nil
		}
	}
}

// skipped counts rows that the parent took from the node without calling Next.
func (o *instrumentedOp) skipped(rows int) {
	o.read = true
	o.stats.rowsOut += int64(rows)
}

// compilePredicate prepares the join filter for joinPredicateMatch.
func (o *joinOp) compilePredicate() {
	if !o.predCompiled {
		o.predExprs = o.predExprs[:0]
		o.predIdx = o.predExprs.buildQual(o.plan.Predicate, nil)
		o.predCompiled = true
	}
}
