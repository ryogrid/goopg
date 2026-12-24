package tsearch

import (
	"math"
	"slices"
	"sort"
	"strings"
)

// answer is TSTernaryValue. maybe comes from a word without positions in a phrase.
type answer int

const (
	no answer = iota
	yes
	maybe
)

// places is ExecPhraseData: the positions where a part of the query ends, or with not all
// positions but these. width is the number of positions before the last one.
type places struct {
	at    []int
	not   bool
	width int
}

// Match is the operator @@.
func (v Vector) Match(q *Query) bool { return q != nil && v.execute(q) != no }

// execute is TS_execute_recurse: the operators above a phrase, which need no positions.
func (v Vector) execute(q *Query) answer {
	switch q.Op {
	case opValue:
		a, _ := v.find(q, false)
		return a
	case OpNot:
		switch v.execute(q.Right) {
		case no:
			return yes
		case yes:
			return no
		}
		return maybe
	case OpAnd:
		l := v.execute(q.Left)
		if l == no {
			return no
		}
		if r := v.execute(q.Right); r != yes {
			return r
		}
		return l
	case OpOr:
		l := v.execute(q.Left)
		if l == yes {
			return yes
		}
		if r := v.execute(q.Right); r != no {
			return r
		}
		return l
	}
	if a, _ := v.executePhrase(q); a == yes {
		return yes
	}
	return no
}

// find is checkcondition_str.
func (v Vector) find(q *Query, positions bool) (answer, places) {
	i := sort.Search(len(v), func(i int) bool { return v[i].Word >= q.Word })
	if !q.Prefix {
		if i == len(v) || v[i].Word != q.Word {
			return no, places{}
		}
		a, at := v[i].check(q.Weights, positions)
		return a, places{at: at}
	}
	result, all := no, []int(nil)
	for ; i < len(v) && strings.HasPrefix(v[i].Word, q.Word); i++ {
		a, at := v[i].check(q.Weights, positions)
		switch {
		case a == no:
		case !positions:
			return yes, places{}
		case a == maybe:
			return maybe, places{}
		default:
			result, all = yes, append(all, at...)
		}
	}
	slices.Sort(all)
	return result, places{at: slices.Compact(all)}
}

// check is checkclass_str. A word without positions has every weight.
func (l Lexeme) check(weights uint8, positions bool) (answer, []int) {
	if len(l.Positions) == 0 {
		if positions {
			return maybe, nil
		}
		return yes, nil
	}
	var at []int
	for _, p := range l.Positions {
		if weights == 0 || weights&(1<<p.Weight()) != 0 {
			if !positions {
				return yes, nil
			}
			at = append(at, p.Pos())
		}
	}
	if at == nil {
		return no, nil
	}
	return yes, at
}

// executePhrase is TS_phrase_execute.
func (v Vector) executePhrase(q *Query) (answer, places) {
	switch q.Op {
	case opValue:
		return v.find(q, true)
	case OpNot:
		a, p := v.executePhrase(q.Right)
		switch {
		case a == maybe:
			return maybe, places{}
		case a == no:
			return yes, places{not: true, width: p.width}
		case len(p.at) == 0: // everywhere
			return no, places{width: p.width}
		}
		p.not = !p.not
		return yes, p
	}
	la, l := v.executePhrase(q.Left)
	if la == no && q.Op != OpOr {
		return no, places{}
	}
	ra, r := v.executePhrase(q.Right)
	switch {
	case ra == no && (q.Op != OpOr || la == no):
		return no, places{}
	case la == maybe || ra == maybe:
		return maybe, places{}
	}
	if la == no {
		l.width = 0
	}
	if ra == no {
		r.width = 0
	}
	// The narrower part is aligned to the right end of the wider one.
	out := places{width: max(l.width, r.width)}
	leftOffset, rightOffset := out.width-l.width, out.width-r.width
	if q.Op == OpPhrase {
		out.width = q.Distance + l.width + r.width
		leftOffset, rightOffset = q.Distance+r.width, 0
	}
	merge := func(onlyLeft, both, onlyRight bool) {
		out.at = mergePlaces(l.at, r.at, leftOffset, rightOffset, onlyLeft, both, onlyRight)
	}
	if q.Op == OpOr {
		switch {
		case l.not && r.not:
			merge(false, true, false)
		case l.not:
			merge(true, false, false)
		case r.not:
			merge(false, false, true)
		default:
			merge(true, true, true)
		}
		out.not = l.not || r.not
	} else {
		switch {
		case l.not && r.not:
			merge(true, true, true)
			out.not = true
		case l.not:
			merge(false, false, true)
		case r.not:
			merge(true, false, false)
		default:
			merge(false, true, false)
		}
	}
	if len(out.at) == 0 && !out.not {
		return no, places{width: out.width} // !(a <-> b) has the width of the phrase
	}
	return yes, out
}

// mergePlaces is TS_phrase_output.
func mergePlaces(l, r []int, leftOffset, rightOffset int, onlyLeft, both, onlyRight bool) (out []int) {
	for len(l) > 0 || len(r) > 0 {
		lp, rp := math.MaxInt, math.MaxInt
		if len(l) > 0 {
			lp = l[0] + leftOffset
		}
		if len(r) > 0 {
			rp = r[0] + rightOffset
		}
		p, keep := min(lp, rp), both
		if lp < rp {
			keep = onlyLeft
		} else if rp < lp {
			keep = onlyRight
		}
		if lp == p {
			l = l[1:]
		}
		if rp == p {
			r = r[1:]
		}
		if keep && p > 0 {
			out = append(out, p)
		}
	}
	return out
}
