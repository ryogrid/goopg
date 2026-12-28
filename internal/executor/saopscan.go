package executor

import (
	"errors"
	"fmt"
	"sort"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// saopWindow is the part of the index with the entries of one combination of the
// values of the arrays, in index order.
type saopWindow struct {
	lo, hi         []byte
	loExcl, hiExcl bool
}

// saopElem is a value of an array: the expression, the values of the columns up to
// there and the key of them.
type saopElem struct {
	kes   []optimizer.Expr
	parts []indexProbeKeyPart
	key   []byte
	// clamped: the element lies beyond the column's range, on the side
	// where an inequality with it holds for every value.
	clamped bool
}

// saopScan goes through the windows of a ScalarArrayOp probe, shared by
// indexScanOp, indexOnlyScanOp and bitmapIndexScanOp so that they cannot disagree
// (M0148-0001c3a4 (h)). As _bt_advance_array_keys it makes one combination after
// the other, and leaves out those that the index has no entry for.
//
//   - Each element's probe key is the prefix's parts plus the element
//     (M0148-0001c3a4 (b)), as _bt_first's scan keys are.
//   - The elements descend in INDEX order, each once:
//     _bt_preprocess_array_keys sorts the array with the column's ordering
//     proc and drops duplicates (_bt_sort_array_elements). The path claims
//     the index's pathkeys, so list order would deliver `IN (182, 183, 5)`'s
//     rows out of order under an elided Sort.
//   - A bound on the next column (PG `((a = ANY (...)) AND (b > 1))`) makes
//     each window indexRangeBounds with prefix + element as the equality
//     prefix, so the DESC swap and the NULL-group stop apply and the bounds
//     are exact index quals (M0148-0001c3a4 (c)).
type saopScan struct {
	ctx  *Context
	sp   saopProbeSpec
	tree *nbtree.BTree
	slot SlotView

	prefix []indexProbeKeyPart
	// cols are the values of each column from the array's on; at is the combination.
	cols    [][]saopElem
	at      []int
	started bool
	done    bool

	empty int    // windows without an entry since the last one with some
	hi    []byte // the end of the last window
	seek  nbtree.ScanCursor
}

// saopSeekAfter is the number of windows in a row without an entry after which the
// next entry of the index says where to go on.
const saopSeekAfter = 4

// newSAOPScan is nil if nothing can match: a prefix value is NULL, or a column has
// no value that is not.
func (ctx *Context) newSAOPScan(sp saopProbeSpec, tree *nbtree.BTree, outerSlot SlotView) (*saopScan, error) {
	np := len(sp.prefix)
	if np >= len(sp.index.Columns) {
		return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("SAOP probe on %q: an equality prefix of %d keys leaves no array column", sp.index.Name, np)}
	}
	bounded := sp.low != nil || sp.high != nil
	if len(sp.index.Columns) < np+1+len(sp.tail) || bounded && len(sp.index.Columns) < np+2+len(sp.tail) {
		return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("SAOP probe on %q carries more conditions than the index has columns", sp.index.Name)}
	}
	s := &saopScan{ctx: ctx, sp: sp, tree: tree, slot: outerSlot, prefix: make([]indexProbeKeyPart, 0, np)}
	for i, pe := range sp.prefix {
		pcol, pfound := indexKeyColumnAt(ctx, sp.table, sp.index, i)
		if !pfound {
			return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("indexed column %q not found on table %q", sp.index.Columns[i], sp.table.Name)}
		}
		pv, _, perr := ctx.evalProbeBound(pcol, parser.OpEq, pe, outerSlot)
		if perr != nil {
			return nil, perr
		}
		if pv.IsNull() {
			// `col = NULL` matches nothing.
			return nil, nil
		}
		s.prefix = append(s.prefix, indexProbeKeyPart{col: pcol, val: pv, pos: pe.Pos()})
	}
	elems, err := ctx.saopColumnElems(sp, np, s.prefix, sp.elems, sp.op, sp.colQuals, tree, outerSlot)
	if err != nil || len(elems) == 0 {
		return nil, err
	}
	s.cols = append(s.cols, elems)
	before := elems[0].parts
	for i, t := range sp.tail {
		// The values of a column do not depend on those before it, so the first
		// combination does for all.
		next, err := ctx.saopColumnElems(sp, np+1+i, before, t.Keys, parser.OpUnknown, t.ColQuals, tree, outerSlot)
		if err != nil || len(next) == 0 {
			return nil, err
		}
		s.cols = append(s.cols, next)
		before = next[0].parts
	}
	s.at = make([]int, len(s.cols))
	return s, nil
}

// next is the next window; found tells whether the last one had an entry. ok is false
// at the end, and for a nil s.
func (s *saopScan) next(found bool) (w saopWindow, ok bool, err error) {
	if s == nil || s.done {
		return saopWindow{}, false, nil
	}
	switch s.sp.op {
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
		s.done = true
		return s.inequalityWindow()
	}
	if s.started {
		if found {
			s.empty = 0
		} else {
			s.empty++
		}
		if !s.step(len(s.cols) - 1) {
			return saopWindow{}, false, nil
		}
		if s.empty >= saopSeekAfter && s.tree != nil {
			if err := s.toNextEntry(); err != nil || s.done {
				return saopWindow{}, false, err
			}
			s.empty = 0
		}
	}
	s.started = true
	key, err := s.key(len(s.cols), nil)
	if err != nil {
		return saopWindow{}, false, err
	}
	w = saopWindow{lo: key, hi: key}
	n := len(s.sp.prefix) + len(s.cols)
	if len(s.sp.index.Columns) > n {
		w.hi = s.ctx.compositeUpperBound(s.sp.index, key)
	}
	s.hi = w.hi
	if s.sp.low != nil || s.sp.high != nil {
		prefix := append(make([]optimizer.Expr, 0, n), s.sp.prefix...)
		for j, i := range s.at {
			prefix = append(prefix, s.cols[j][i].kes...)
		}
		w.lo, w.hi, w.loExcl, w.hiExcl, ok, err = s.ctx.indexRangeBounds(indexRangeSpec{
			table: s.sp.table, index: s.sp.index, prefix: prefix,
			low: s.sp.low, high: s.sp.high, lowOp: s.sp.lowOp, highOp: s.sp.highOp, pos: s.sp.pos,
		}, s.slot)
		if err != nil || !ok {
			// A NULL bound matches nothing for any element.
			s.done = true
			return saopWindow{}, false, err
		}
	}
	return w, true, nil
}

// step goes to the next value of column j, and to the first ones of those behind it.
func (s *saopScan) step(j int) bool {
	for i := j + 1; i < len(s.at); i++ {
		s.at[i] = 0
	}
	for ; j >= 0; j-- {
		if s.at[j]++; s.at[j] < len(s.cols[j]) {
			return true
		}
		s.at[j] = 0
	}
	s.done = true
	return false
}

// key is the key of the combination up to column n, whose last value is last if not nil.
func (s *saopScan) key(n int, last *saopElem) ([]byte, error) {
	if last == nil {
		last = &s.cols[n-1][s.at[n-1]]
	}
	if n == 1 {
		return last.key, nil
	}
	parts := append(make([]indexProbeKeyPart, 0, len(s.prefix)+n), s.prefix...)
	for j := 0; j < n-1; j++ {
		el := &s.cols[j][s.at[j]]
		parts = append(parts, el.parts[len(el.parts)-1])
	}
	key, err := s.ctx.indexProbeKey(s.sp.index, append(parts, last.parts[len(last.parts)-1]))
	if err != nil { // not a plain error
		return nil, err
	}
	return key, nil
}

// toNextEntry leaves out the combinations before the first entry of the index behind
// the last window (_bt_advance_array_keys with that tuple).
func (s *saopScan) toNextEntry() error {
	var entry []byte
	if err := s.tree.NextWindow(&s.seek, s.hi, nil, true, false, nil); err != nil {
		return &ExecError{Code: "XX000", Pos: s.sp.pos, Message: err.Error()}
	}
	for entry == nil {
		more, err := s.seek.Next(func(key []byte, _ storage.ItemPointer, _ nbtree.ScanPos) (bool, error) {
			entry = append([]byte{}, key...)
			return false, nil
		})
		if err != nil {
			return &ExecError{Code: "XX000", Pos: s.sp.pos, Message: err.Error()}
		}
		if !more && entry == nil {
			s.done = true
			return nil
		}
	}
	for j := range s.cols {
		var failed error
		// before tells whether the entries with the value i in column j, and the
		// current ones before it, are all before entry.
		before := func(i int) bool {
			key, err := s.key(j+1, &s.cols[j][i])
			if err != nil {
				failed = errors.Join(failed, err)
				return false
			}
			return s.tree.CompareHighBound(entry, s.ctx.compositeUpperBound(s.sp.index, key)) > 0
		}
		from := s.at[j]
		i := from + sort.Search(len(s.cols[j])-from, func(d int) bool { return !before(from + d) })
		if failed != nil {
			return failed
		}
		if i == len(s.cols[j]) {
			s.step(j - 1)
			return nil
		}
		if i > from {
			s.at[j] = i
			clear(s.at[j+1:])
		}
		key, err := s.key(j+1, nil)
		if err != nil {
			return err
		}
		if s.tree.CompareLowBound(entry, key) < 0 {
			return nil // the entry is before this value
		}
	}
	return nil
}

// inequalityWindow is the window of `col < ANY (a, b)`, that is `col < max(a, b)`: the
// extreme element in VALUE order — the last in index order, or the first on a DESC
// column, whose index order is reversed.
func (s *saopScan) inequalityWindow() (w saopWindow, ok bool, err error) {
	sp, elems := s.sp, s.cols[len(s.cols)-1]
	if sp.low != nil || sp.high != nil {
		return w, false, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("inequality ScalarArrayOp probe on %q carries a bound on the next column", sp.index.Name)}
	}
	if s.tree == nil {
		return w, false, &ExecError{Code: "XX000", Pos: sp.pos, Message: "inequality ScalarArrayOp probe without an index tree to order its elements"}
	}
	wantMax := sp.op == parser.OpLt || sp.op == parser.OpLe
	ext := elems[0]
	if wantMax != rangeColumnReversed(s.ctx, sp.index, len(sp.prefix)+len(sp.tail)) {
		ext = elems[len(elems)-1]
	}
	spec := indexRangeSpec{table: sp.table, index: sp.index, prefix: sp.prefix, pos: sp.pos}
	if wantMax {
		spec.high, spec.highOp = ext.kes[0], sp.op
	} else {
		spec.low, spec.lowOp = ext.kes[0], sp.op
	}
	w.lo, w.hi, w.loExcl, w.hiExcl, ok, err = s.ctx.indexRangeBounds(spec, s.slot)
	return w, ok, err
}

// saopColumnElems are the values that exprs and colQuals leave for column np of the
// index, in its order and each once. prefixParts are values of the columns before.
func (ctx *Context) saopColumnElems(sp saopProbeSpec, np int, prefixParts []indexProbeKeyPart, exprs []optimizer.Expr, op parser.OpCode,
	colQuals []optimizer.SAOPColQual, tree *nbtree.BTree, outerSlot SlotView) ([]saopElem, error) {
	col, ok := indexKeyColumnAt(ctx, sp.table, sp.index, np)
	if !ok {
		return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("indexed column %q not found on table %q", sp.index.Columns[np], sp.table.Name)}
	}
	elemOp := op
	switch elemOp {
	case parser.OpLt, parser.OpLe, parser.OpGt, parser.OpGe:
	default:
		elemOp = parser.OpEq
	}
	elemExprs, err := ctx.saopArrayElems(*col, exprs, outerSlot)
	if err != nil {
		return nil, err
	}
	elems := make([]saopElem, 0, len(elemExprs))
	for _, ke := range elemExprs {
		raw, err := evalExprSlot(ke, outerSlot, ctx)
		if err != nil {
			return nil, err
		}
		v, _, err := ctx.probeBound(col, elemOp, raw, ke)
		if err != nil {
			return nil, err
		}
		if v.IsNull() {
			continue
		}
		parts := append(append(make([]indexProbeKeyPart, 0, np+1), prefixParts...), indexProbeKeyPart{col: col, val: v, pos: ke.Pos()})
		key, encErr := ctx.indexProbeKey(sp.index, parts)
		if encErr != nil {
			return nil, encErr
		}
		elems = append(elems, saopElem{kes: []optimizer.Expr{ke}, parts: parts, key: key, clamped: v.Kind == KindInt && v.Int != raw.Int})
	}
	if tree != nil && len(elems) > 1 {
		sort.SliceStable(elems, func(i, j int) bool { return tree.CompareLowBound(elems[i].key, elems[j].key) < 0 })
		uniq := elems[:1]
		for _, e := range elems[1:] {
			if tree.CompareLowBound(e.key, uniq[len(uniq)-1].key) != 0 {
				uniq = append(uniq, e)
			} else if e.clamped {
				uniq[len(uniq)-1] = e
			}
		}
		elems = uniq
	}
	if len(colQuals) > 0 && len(elems) > 0 {
		// _bt_preprocess_keys merges the column's other quals into the
		// array: another array keeps the intersection, a bound keeps the
		// elements it admits (_bt_merge_arrays, _bt_compare_array_scankey_args).
		if tree == nil {
			return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: "ScalarArrayOp column quals without an index tree to compare them"}
		}
		reversed := rangeColumnReversed(ctx, sp.index, np)
		qualKey := func(op parser.OpCode, e optimizer.Expr) ([]byte, parser.OpCode, bool, error) {
			v, op, err := ctx.evalProbeBound(col, op, e, outerSlot)
			if err != nil || v.IsNull() {
				return nil, op, false, err
			}
			k, encErr := ctx.indexProbeKey(sp.index, append(append(make([]indexProbeKeyPart, 0, np+1), prefixParts...), indexProbeKeyPart{col: col, val: v, pos: e.Pos()}))
			if encErr != nil {
				return nil, op, false, encErr
			}
			return k, op, true, nil
		}
		for _, q := range colQuals {
			var keep []saopElem
			if q.Array != nil {
				var keys [][]byte
				for _, ae := range q.Array {
					k, _, ok, err := qualKey(parser.OpEq, ae)
					if err != nil {
						return nil, err
					}
					if ok {
						keys = append(keys, k)
					}
				}
				for _, el := range elems {
					for _, k := range keys {
						if tree.CompareLowBound(el.key, k) == 0 {
							keep = append(keep, el)
							break
						}
					}
				}
			} else {
				k, op, ok, err := qualKey(q.Op, q.Key)
				if err != nil {
					return nil, err
				}
				if !ok {
					// `col op NULL` admits nothing.
					return nil, nil
				}
				for _, el := range elems {
					c := tree.CompareLowBound(el.key, k)
					if reversed {
						c = -c
					}
					var admit bool
					switch op {
					case parser.OpLt:
						admit = c < 0
					case parser.OpLe:
						admit = c <= 0
					case parser.OpGt:
						admit = c > 0
					case parser.OpGe:
						admit = c >= 0
					case parser.OpEq:
						admit = c == 0
					default:
						return nil, &ExecError{Code: "XX000", Pos: sp.pos, Message: fmt.Sprintf("ScalarArrayOp column qual with operator %v", q.Op)}
					}
					if admit {
						keep = append(keep, el)
					}
				}
			}
			elems = keep
		}
		if len(elems) == 0 {
			return nil, nil
		}
	}
	return elems, nil
}
