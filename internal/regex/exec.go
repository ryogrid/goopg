package regex

import "strings"

// Execution (regexec.c). The search DFA finds out quickly whether there is a
// match at all and about where; then the DFA of the whole expression gives its
// bounds, and dissection finds the parts of it that captures and back
// references need. Positions are numbers of characters, -1 stands for none.

// matcher is the state of an execution. Its DFAs stay with the compiled
// expression and are used again.
type matcher struct {
	re      *Regex
	text    Text
	pmatch  []Span
	own     []Span // room for pmatch, if the caller has not enough
	search  *dfa
	whole   *dfa
	subdfas []*dfa // per tree node
	ladfas  []*dfa // per lookaround constraint
	behind  []lastBehind
	depth   int
	ticks   int
	check   Interrupter
}

func (m *matcher) enter() {
	if m.depth++; m.depth > maxDepth {
		fail(regETooBig)
	}
}

func (m *matcher) interrupt() {
	if m.ticks++; m.ticks&0xff == 0 && m.check != nil {
		if err := m.check.Err(); err != nil {
			panic(interrupted{err})
		}
	}
}

func (re *Regex) getMatcher(check Interrupter) *matcher {
	m, _ := re.matcher.Get().(*matcher)
	if m == nil {
		m = &matcher{
			re: re, subdfas: make([]*dfa, re.ntree), ladfas: make([]*dfa, len(re.lacons)),
			behind: make([]lastBehind, len(re.lacons)),
		}
	}
	m.check, m.depth = check, 0
	for i := range m.behind {
		m.behind[i].cp = -1
	}
	return m
}

// putMatcher is not reached after an error: a DFA could be left half built.
func (re *Regex) putMatcher(m *matcher) {
	m.check, m.pmatch = nil, nil
	r := m.text.r
	if cap(r) > 1<<16 {
		r = nil
	}
	m.text = Text{r: r[:0]}
	re.matcher.Put(m)
}

// MatchString tells whether s has a match.
func (re *Regex) MatchString(s string, check Interrupter) (matched bool, err error) {
	if re.info&uImpossible != 0 {
		return false, nil
	}
	// The literal at the beginning of a match often decides alone.
	start := 0
	if lit := &re.lit; lit.anchored {
		if !strings.HasPrefix(s, lit.s) || lit.closed && len(s) > len(lit.s) {
			return false, nil
		}
		if lit.open {
			return true, nil
		}
	} else if lit.s != "" {
		if start = strings.Index(s, lit.s); start < 0 {
			return false, nil
		}
		if lit.open {
			return true, nil
		}
	}
	defer recoverError(&err)
	m := re.getMatcher(check)
	m.text.set(s)
	if m.text.wide {
		start = 0 // it counts bytes
	}
	matched = m.exec(start, nil)
	re.putMatcher(m)
	return matched, nil
}

// Exec looks for the first match in t at start or later. The bounds of the match
// go to pmatch[0], those of the captures to the others; with NoSub, only
// pmatch[0] is of use.
func (re *Regex) Exec(t *Text, start int, pmatch []Span, check Interrupter) (matched bool, err error) {
	if start > t.n || re.info&uImpossible != 0 {
		return false, nil
	}
	if lit := &re.lit; lit.s != "" && !lit.anchored && !t.wide {
		i := strings.Index(t.s[start:], lit.s)
		if i < 0 {
			zap(pmatch)
			return false, nil
		}
		start += i
	}
	defer recoverError(&err)
	m := re.getMatcher(check)
	keep := m.text.r
	m.text = *t
	matched = m.exec(start, pmatch)
	m.text.r = keep
	re.putMatcher(m)
	return matched, nil
}

func zap(p []Span) {
	for i := range p {
		p[i] = Span{-1, -1}
	}
}

func (m *matcher) exec(start int, pmatch []Span) bool {
	re := m.re
	if m.search == nil {
		m.search = newdfa(&re.search, re.cm)
	}
	zap(pmatch)
	backref := re.info&uBackref != 0
	m.pmatch = pmatch[:min(len(pmatch), re.NSub+1)]
	if backref && len(pmatch) <= re.NSub { // need larger work area
		if m.own == nil {
			m.own = make([]Span, re.NSub+1)
		}
		zap(m.own)
		m.pmatch = m.own
	}
	if len(pmatch) == 0 && !backref {
		return m.shortest(m.search, start, start, m.text.n, nil) >= 0
	}
	if m.whole == nil {
		m.whole = newdfa(&re.tree.cnfa, re.cm)
	}
	var matched bool
	if backref {
		matched = m.cfind(start)
	} else {
		matched = m.find(start)
	}
	if !matched {
		return false
	}
	copy(pmatch, m.pmatch)
	if re.flags&NoSub != 0 && len(pmatch) > 1 { // don't expose possibly-partial sub-match results to caller
		zap(pmatch[1:])
	}
	return true
}

// find finds a match for the main NFA (no-complications case).
func (m *matcher) find(start int) bool {
	n := m.text.n
	short := m.re.tree.flags&shorter != 0

	// first, a shot with the search RE
	var cold int
	end := m.shortest(m.search, start, start, n, &cold)
	if end < 0 { // not found
		return false
	}
	// find starting point and match
	var begin, stop int
	for begin = cold; begin <= end; begin++ {
		if short {
			stop = m.shortest(m.whole, begin, begin, n, nil)
		} else {
			stop = m.longest(m.whole, begin, n)
		}
		if stop >= 0 {
			break // Note break out
		}
	}
	if stop < 0 { // search RE succeeded so loop should
		fail(regAssert)
	}
	m.pmatch[0] = Span{begin, stop}
	if len(m.pmatch) == 1 { // no need for submatches
		return true
	}
	return m.cdissect(m.re.tree, begin, stop)
}

// cfind finds a match for the main NFA (with complications): the DFA, which
// takes a back reference for a repetition of its pattern, only proposes one.
func (m *matcher) cfind(start int) bool {
	n := m.text.n
	short := m.re.tree.flags&shorter != 0
	end := start
	for {
		// Search with the search RE for match range at/beyond "end"
		var cold int
		if end = m.shortest(m.search, end, end, n, &cold); end < 0 {
			return false // no more possible match anywhere
		}
		for begin := cold; begin <= end; begin++ {
			estart, estop := begin, n
			for {
				// Here we use the top node's detailed RE
				var stop int
				if short {
					stop = m.shortest(m.whole, begin, estart, estop, nil)
				} else {
					stop = m.longest(m.whole, begin, estop)
				}
				if stop < 0 {
					break // no match with this begin point, try next
				}
				if m.cdissect(m.re.tree, begin, stop) {
					m.pmatch[0] = Span{begin, stop}
					return true
				}
				// Try next longer/shorter match with same begin point
				if short {
					if stop == estop {
						break // no more, so try next begin point
					}
					estart = stop + 1
				} else {
					if stop == begin {
						break
					}
					estop = stop - 1
				}
			}
		}
		// If we get here, we need to continue the search after "end"
		if end++; end >= n {
			return false
		}
	}
}

// zaptreesubs initializes subexpressions within subtree to "no match".
func (m *matcher) zaptreesubs(t *subre) {
	if t.capno > 0 && t.capno < len(m.pmatch) {
		m.pmatch[t.capno] = Span{-1, -1}
	}
	for t2 := t.child; t2 != nil; t2 = t2.sibling {
		m.zaptreesubs(t2)
	}
}

func (m *matcher) subdfa(t *subre) *dfa {
	d := m.subdfas[t.id]
	if d == nil {
		d = newdfa(&t.cnfa, m.re.cm)
		if t.op == 'b' {
			d.backno, d.backmin, d.backmax = t.backno, t.min, t.max
		}
		m.subdfas[t.id] = d
	}
	return d
}

// cdissect checks backrefs and determines subexpression matches: the match of t
// is exactly from begin to end, and its DFA has agreed already. Only back
// references can still object.
func (m *matcher) cdissect(t *subre, begin, end int) bool {
	m.interrupt()
	m.enter()
	var ok bool
	switch t.op {
	case '=': // terminal node
		ok = true // no action, parent did the work
	case 'b':
		ok = m.cbrdissect(t, begin, end)
	case '.':
		if t.child.flags&shorter != 0 { // reverse scan
			ok = m.crevcondissect(t, begin, end)
		} else {
			ok = m.ccondissect(t, begin, end)
		}
	case '|':
		ok = m.caltdissect(t, begin, end)
	case '*':
		if t.child.flags&shorter != 0 {
			ok = m.creviterdissect(t, begin, end)
		} else {
			ok = m.citerdissect(t, begin, end)
		}
	case '(': // no-op capture node
		ok = m.cdissect(t.child, begin, end)
	default:
		fail(regAssert)
	}
	m.depth--
	if ok && t.capno > 0 && t.capno < len(m.pmatch) {
		m.pmatch[t.capno] = Span{begin, end}
	}
	return ok
}

// ccondissect dissects match for concatenation node.
func (m *matcher) ccondissect(t *subre, begin, end int) bool {
	left := t.child
	right := left.sibling
	d, d2 := m.subdfa(left), m.subdfa(right)

	// pick a tentative midpoint
	mid := m.longest(d, begin, end)
	for mid >= 0 {
		// try this midpoint on for size
		if m.longest(d2, mid, end) == end {
			if m.cdissect(left, begin, mid) {
				if m.cdissect(right, mid, end) {
					return true // satisfaction
				}
				// Reset left's matches (right should have done so itself)
				m.zaptreesubs(left)
			}
		}
		// that midpoint didn't work, find a new one
		if mid == begin {
			return false // all possibilities exhausted
		}
		mid = m.longest(d, begin, mid-1)
	}
	return false
}

// crevcondissect dissects match for concatenation node, shortest-first.
func (m *matcher) crevcondissect(t *subre, begin, end int) bool {
	left := t.child
	right := left.sibling
	d, d2 := m.subdfa(left), m.subdfa(right)
	mid := m.shortest(d, begin, begin, end, nil)
	for mid >= 0 {
		if m.longest(d2, mid, end) == end {
			if m.cdissect(left, begin, mid) {
				if m.cdissect(right, mid, end) {
					return true
				}
				m.zaptreesubs(left)
			}
		}
		if mid == end {
			return false
		}
		mid = m.shortest(d, begin, mid+1, end, nil)
	}
	return false
}

func (m *matcher) equal(a, b, n int) bool {
	t := &m.text
	if m.re.flags&ICase == 0 && !t.wide {
		return t.s[a:a+n] == t.s[b:b+n]
	}
	for i := 0; i < n; i++ {
		x, y := t.at(a+i), t.at(b+i)
		if x != y && (m.re.flags&ICase == 0 || m.re.ctype.tolower(x) != m.re.ctype.tolower(y)) {
			return false
		}
	}
	return true
}

// cbrdissect dissects match for backref node. The string matched by the
// referenced subexpression is known by now.
func (m *matcher) cbrdissect(t *subre, begin, end int) bool {
	br := m.pmatch[t.backno]
	if br.So == -1 { // it has no match
		return false
	}
	brlen := br.Eo - br.So
	// special cases for zero-length strings
	if brlen == 0 {
		// matches only if target is zero length, but any number of repetitions
		// can be considered to be present
		return begin == end && t.min <= t.max
	}
	if begin == end {
		// matches only if zero repetitions are okay
		return t.min == 0
	}
	// check target length to see if it could possibly be an allowed number of
	// repetitions of brstring
	if (end-begin)%brlen != 0 {
		return false
	}
	numreps := (end - begin) / brlen
	if numreps < t.min || numreps > t.max && t.max != dupInf {
		return false
	}
	for p := begin; p < end; p += brlen {
		if !m.equal(br.So, p, brlen) {
			return false
		}
	}
	return true
}

// caltdissect dissects match for alternation node.
func (m *matcher) caltdissect(t *subre, begin, end int) bool {
	for t = t.child; t != nil; t = t.sibling {
		if m.longest(m.subdfa(t), begin, end) == end && m.cdissect(t, begin, end) {
			return true
		}
	}
	return false
}

// citerdissect dissects match for iteration node.
func (m *matcher) citerdissect(t *subre, begin, end int) bool {
	// For zero matches, the min_matches of 1 is enough: an iteration that
	// matches the empty string can as well be done once, so that captures are
	// set. Only if that fails, zero iterations are considered, at the end.
	minMatches := max(t.min, 1)

	// We need workspace to track the endpoints of each sub-match. Normally we
	// consider only nonzero-length sub-matches, so there can be at most
	// end-begin of them. However, if min is larger than that, we will also
	// consider zero-length sub-matches in order to find enough matches.
	maxMatches := end - begin
	if t.max != dupInf {
		maxMatches = min(maxMatches, t.max)
	}
	maxMatches = max(maxMatches, minMatches)
	endpts := make([]int, 2, min(maxMatches+1, 16))
	endpts[0] = begin
	d := m.subdfa(t.child)

	// Our strategy is to first find a set of sub-match endpoints that are valid
	// according to the child node's DFA, then recursively dissect each sub-match
	// to confirm validity. If any validity check fails, backtrack that sub-match
	// and try again. And, when we next try for a validity check, we need not
	// recheck any successfully verified sub-matches that we didn't move the
	// endpoints of. nverified remembers how many sub-matches are currently known
	// okay.
	nverified := 0
	k := 1
	limit := end
	for k > 0 {
		// try to find an endpoint for the k'th sub-match
		if len(endpts) == k {
			endpts = append(endpts, 0)
		}
		endpts[k] = m.longest(d, endpts[k-1], limit)
		switch {
		case endpts[k] < 0:
			// no match possible, so see if we can shorten previous one
			k--
			goto backtrack
		}
		// k'th sub-match can no longer be considered verified
		if nverified >= k {
			nverified = k - 1
		}
		if endpts[k] != end {
			// haven't reached end yet, try another iteration if allowed
			if k >= maxMatches {
				// must try to shorten some previous match
				k--
				goto backtrack
			}
			// reject zero-length match unless necessary to achieve min
			if endpts[k] == endpts[k-1] && (k >= minMatches || minMatches-k < end-endpts[k]) {
				goto backtrack
			}
			k++
			limit = end
			continue
		}
		// We've identified a way to divide the string into k sub-matches that
		// works so far as the child DFA can tell. If k is an allowed number of
		// matches, start the slow part: recurse to verify each sub-match. We
		// always have k <= max_matches, needn't check that.
		if k < minMatches {
			goto backtrack
		}
		if i := m.verifyIter(t.child, endpts, nverified, k); i > k {
			return true
		} else {
			nverified = i - 1
			// i'th match failed to verify, so try to shorten it
			k = i
		}

	backtrack:
		// Must consider shorter versions of the k'th sub-match. However, we'll
		// only ask for a zero-length match if necessary.
		for k > 0 {
			prev := endpts[k-1]
			if endpts[k] > prev {
				limit = endpts[k] - 1
				if limit > prev || k < minMatches && minMatches-k >= end-prev {
					break // break out of backtrack loop, continue the outer one
				}
			}
			// can't shorten k'th sub-match any more, consider previous one
			k--
		}
	}

	// Now consider the possibility that we can match to a zero-length string by
	// using zero repetitions.
	return t.min == 0 && begin == end
}

// verifyIter dissects the sub-matches from nverified+1 up to k. It gives the
// number of the first that fails, or k+1.
func (m *matcher) verifyIter(child *subre, endpts []int, nverified, k int) int {
	i := nverified + 1
	for ; i <= k; i++ {
		// zap any match data from a non-last iteration
		m.zaptreesubs(child)
		if !m.cdissect(child, endpts[i-1], endpts[i]) {
			break
		}
	}
	return i
}

// creviterdissect dissects match for iteration node, shortest-first.
func (m *matcher) creviterdissect(t *subre, begin, end int) bool {
	// If zero matches are allowed, and target string is empty, just declare
	// victory. OTOH, if target string isn't empty, zero k matches can't work so
	// we pretend the min is 1.
	minMatches := t.min
	if minMatches <= 0 {
		if begin == end {
			return true
		}
		minMatches = 1
	}
	maxMatches := end - begin
	if t.max != dupInf {
		maxMatches = min(maxMatches, t.max)
	}
	maxMatches = max(maxMatches, minMatches)
	endpts := make([]int, 2, min(maxMatches+1, 16))
	endpts[0] = begin
	d := m.subdfa(t.child)

	nverified := 0
	k := 1
	limit := begin
	for k > 0 {
		// disallow zero-length match unless necessary to achieve min
		if limit == endpts[k-1] && limit != end && (k >= minMatches || minMatches-k < end-limit) {
			limit++
		}
		// if this is the last allowed sub-match, it must reach to the end
		if k >= maxMatches {
			limit = end
		}
		// try to find an endpoint for the k'th sub-match
		if len(endpts) == k {
			endpts = append(endpts, 0)
		}
		endpts[k] = m.shortest(d, endpts[k-1], limit, end, nil)
		if endpts[k] < 0 {
			// no match possible, so see if we can lengthen previous one
			k--
			goto backtrack
		}
		// k'th sub-match can no longer be considered verified
		if nverified >= k {
			nverified = k - 1
		}
		if endpts[k] != end {
			// haven't reached end yet, try another iteration if allowed
			if k >= maxMatches {
				// must try to lengthen some previous match
				k--
				goto backtrack
			}
			k++
			limit = endpts[k-1]
			continue
		}
		if k < minMatches {
			goto backtrack
		}
		if i := m.verifyIter(t.child, endpts, nverified, k); i > k {
			return true
		} else {
			nverified = i - 1
			// i'th match failed to verify, so try to lengthen it
			k = i
		}

	backtrack:
		// Must consider longer versions of the k'th sub-match.
		for k > 0 {
			if endpts[k] < end {
				limit = endpts[k] + 1
				break // break out of backtrack loop, continue the outer one
			}
			// can't lengthen k'th sub-match any more, consider previous one
			k--
		}
	}
	return false
}
