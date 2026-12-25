package regex

import (
	"math/bits"
	"slices"
)

// The DFA routines (rege_dfa.c): the deterministic automaton of a cnfa is built
// while it runs, one state set at a time, and kept in a cache of limited size.

// Flags of a state set.
const (
	starter    = 1 // the initial state set
	postState  = 2 // includes the goal state
	locked     = 4 // locked in cache
	noProgress = 8 // zero-progress state set
)

// Entries of dfa.outs that are not the number of a state set.
const (
	unknownSet = int32(-1) // not computed yet
	deadSet    = int32(-2) // no way on
)

type arcp struct {
	ss int32 // -1 ends a chain
	co int32
}

// sset is a state set.
type sset struct {
	hash uint64
	ins  arcp // chain of inarcs pointing here
}

type dfa struct {
	cnfa     *cnfa
	cm       *colormap
	nssets   int // size of cache
	nstates  int
	wordsper int  // length of state-set bitvectors
	shift    uint // log2 of the length of a row of outs and inchain

	// Per state set.
	ssets    []sset
	flags    []uint8
	lastseen []int    // last entered on arrival here; -1 if never
	states   []uint64 // bitvectors
	outs     []int32  // transitions
	inchain  []arcp   // chains of the inarcs

	work     []uint64
	lastpost int // location of last cache-flushed success, or -1
	lastnopr int // location of last cache-flushed noProgress
	search   int // replacement-search point

	// If this DFA is for a backref, we use these; backno < 0 if not.
	backno           int
	backmin, backmax int
}

// newdfa: the C code allows for twice as many state sets as there are states.
// Here a DFA serves many executions, so that a little more pays off.
func newdfa(cnfa *cnfa, cm *colormap) *dfa {
	n := len(cnfa.states)
	d := &dfa{
		cnfa: cnfa, cm: cm, nssets: max(2*n, 64), nstates: n, wordsper: (n + 63) / 64,
		shift: uint(bits.Len(uint(cnfa.ncolors - 1))), backno: -1, lastpost: -1, lastnopr: -1,
	}
	d.work = make([]uint64, d.wordsper)
	return d
}

func (d *dfa) set(ss int32) []uint64 { return d.states[int(ss)*d.wordsper:][:d.wordsper] }

// step runs the DFA over the characters from cp up to stop and gives the last
// state set, or -1 when it died, and how far it came. With until, it also ends
// at the first state set with the goal, if at least min characters are read.
//
// lastseen is kept up to date only if keep is set: without it, no one asks
// where the DFA was. The state set in use must be known as such, though, when
// one is replaced.
func (m *matcher) step(d *dfa, css int32, cp, stop, start, minEnd int, until, keep bool) (int32, int) {
	t := &m.text
	for cp < stop {
		outs, shift := d.outs, d.shift
		ss := css
		if t.wide {
			text := t.r[:stop]
			for ; cp < len(text); cp++ {
				ss = outs[int(css)<<(shift&31)|int(d.cm.getcolor(text[cp]))]
				if ss < 0 {
					break
				}
				css = ss
				if keep {
					d.lastseen[ss] = cp + 1
				}
				if until && d.flags[ss]&postState != 0 && cp+1 >= minEnd {
					return ss, cp + 1
				}
			}
		} else {
			lo := &d.cm.lo
			text := t.s[:stop]
			if keep {
				lastseen := d.lastseen
				flags := d.flags
				for ; cp < len(text); cp++ {
					ss = outs[int(css)<<(shift&31)|int(lo[text[cp]])]
					if ss < 0 {
						break
					}
					css = ss
					lastseen[ss] = cp + 1
					if until && flags[ss]&postState != 0 && cp+1 >= minEnd {
						return ss, cp + 1
					}
				}
			} else {
				flags := d.flags
				for ; cp < len(text); cp++ {
					ss = outs[int(css)<<(shift&31)|int(lo[text[cp]])]
					if ss < 0 {
						break
					}
					css = ss
					if until && flags[ss]&postState != 0 && cp+1 >= minEnd {
						return ss, cp + 1
					}
				}
			}
		}
		if cp >= stop {
			break
		}
		if ss == deadSet {
			return -1, cp
		}
		if !keep {
			if len(d.ssets) == d.nssets {
				d.forget()
			}
			d.lastseen[css] = cp
		}
		ss = m.miss(d, css, d.cm.getcolor(t.at(cp)), cp+1, start)
		if ss < 0 {
			return -1, cp
		}
		cp++
		d.lastseen[ss] = cp
		css = ss
		if until && d.flags[ss]&postState != 0 && cp >= minEnd {
			return ss, cp
		}
	}
	return css, cp
}

// startup gives the state set at start, before the first character: what is
// before start decides whether it is the beginning of the text or a line.
func (m *matcher) startup(d *dfa, start int) int32 {
	css := m.initialize(d, start)
	co := d.cnfa.bos[1]
	if start > 0 {
		co = d.cm.getcolor(m.text.at(start - 1))
	}
	css = m.miss(d, css, co, start, start)
	if css >= 0 {
		d.lastseen[css] = start
	}
	return css
}

// longest is the longest-preferred matching engine: the end of the longest
// match that begins at start and ends at stop at the latest, or -1.
func (m *matcher) longest(d *dfa, start, stop int) int {
	n := m.text.n
	// if this is a backref to a known string, just match against that
	if d.backno >= 0 && m.pmatch[d.backno].So >= 0 {
		return m.dfaBackref(d, start, start, stop, false)
	}
	// fast path for matchall NFAs
	if d.cnfa.flags&matchAll != 0 {
		nchr := stop - start
		if nchr < d.cnfa.minmatchall {
			return -1
		}
		if d.cnfa.maxmatchall != dupInf && nchr > d.cnfa.maxmatchall {
			return start + d.cnfa.maxmatchall
		}
		return stop
	}

	css := m.startup(d, start)
	if css < 0 {
		return -1
	}
	// One character after the end is read, for the constraints there.
	realstop := min(stop+1, n)
	ss, cp := m.step(d, css, start, realstop, start, 0, false, true)

	// shutdown
	if ss >= 0 && cp == n && stop == n {
		ss = m.miss(d, ss, d.cnfa.eos[1], cp, start)
		// special case: match ended at eol?
		if ss >= 0 {
			if d.flags[ss]&postState != 0 {
				return cp
			}
			d.lastseen[ss] = cp // to be tidy
		}
	}

	// find last match, if any
	post := d.lastpost
	for i, f := range d.flags {
		if f&postState != 0 {
			post = max(post, d.lastseen[i])
		}
	}
	if post >= 0 { // found one
		return post - 1
	}
	return -1
}

// shortest is the shortest-preferred matching engine: the first end of a match
// that begins at start, between minEnd and maxEnd, or -1. With cold, it stores
// there the point before which no match can begin.
func (m *matcher) shortest(d *dfa, start, minEnd, maxEnd int, cold *int) int {
	n := m.text.n
	if cold != nil {
		*cold = -1
	}
	if d.backno >= 0 && m.pmatch[d.backno].So >= 0 {
		cp := m.dfaBackref(d, start, minEnd, maxEnd, true)
		if cp >= 0 && cold != nil {
			*cold = start
		}
		return cp
	}
	if d.cnfa.flags&matchAll != 0 {
		nchr := minEnd - start
		if d.cnfa.maxmatchall != dupInf && nchr > d.cnfa.maxmatchall {
			return -1
		}
		if maxEnd-start < d.cnfa.minmatchall {
			return -1
		}
		if nchr < d.cnfa.minmatchall {
			minEnd = start + d.cnfa.minmatchall
		}
		if cold != nil {
			*cold = start
		}
		return minEnd
	}

	css := m.startup(d, start)
	if css < 0 {
		return -1
	}
	ss, cp := m.step(d, css, start, min(maxEnd+1, n), start, min(minEnd+1, n), true, cold != nil)
	if ss < 0 {
		return -1
	}
	if cold != nil { // report last no-progress state set, if any
		*cold = d.lastcold()
	}
	if d.flags[ss]&postState != 0 && cp > minEnd {
		cp--
	} else if cp == n && maxEnd == n {
		ss = m.miss(d, ss, d.cnfa.eos[1], cp, start)
	}
	if ss < 0 || d.flags[ss]&postState == 0 {
		return -1
	}
	return cp
}

// matchuntil is the incremental matching engine for lookbehind constraints:
// does a match end at probe? It continues where the last call for the same
// constraint ended, as long as probe does not go back.
func (m *matcher) matchuntil(d *dfa, probe int, last *lastBehind) bool {
	if d.cnfa.flags&matchAll != 0 {
		return probe >= d.cnfa.minmatchall // it's a search NFA, without a maximum
	}
	if last.cp < 0 || last.cp > probe { // initialize and startup, or restart, if necessary
		last.css = m.startup(d, 0)
		last.cp = 0
	}
	if last.css < 0 {
		return false // we previously found that no match is possible beyond cp
	}
	last.css, last.cp = m.step(d, last.css, last.cp, probe, 0, 0, false, true)
	if last.css < 0 {
		return false
	}
	// We need to process one more chr, or the EOS symbol, to check match
	co := d.cnfa.eos[1]
	next := last.cp
	if last.cp < m.text.n {
		co = d.cm.getcolor(m.text.at(last.cp))
		next++
	}
	ss := m.miss(d, last.css, co, next, 0)
	return ss >= 0 && d.flags[ss]&postState != 0
}

// lastBehind is where a lookbehind constraint was tested last.
type lastBehind struct {
	css int32
	cp  int // -1 at the start
}

// dfaBackref finds the best match for a backref whose capture is known.
func (m *matcher) dfaBackref(d *dfa, start, minEnd, maxEnd int, shortest bool) int {
	so := m.pmatch[d.backno].So
	brlen := m.pmatch[d.backno].Eo - so
	// special-case zero-length backreference to avoid divide by zero
	if brlen == 0 {
		// matches only a zero-length string, but any number of repetitions can
		// be considered to be present
		if minEnd == start && d.backmin <= d.backmax {
			return start
		}
		return -1
	}
	// convert min and max into numbers of possible repetitions of the backref
	// string, rounding appropriately
	minreps := 0
	if minEnd > start {
		minreps = (minEnd-start-1)/brlen + 1
	}
	maxreps := (maxEnd - start) / brlen
	minreps = max(minreps, d.backmin)
	if d.backmax != dupInf {
		maxreps = min(maxreps, d.backmax)
	}
	if maxreps < minreps {
		return -1
	}
	// quick exit if zero-repetitions match is valid and preferred
	if shortest && minreps == 0 {
		return start
	}
	// okay, compare the actual string contents
	p := start
	numreps := 0
	for numreps < maxreps && m.equal(so, p, brlen) {
		p += brlen
		numreps++
		if shortest && numreps >= minreps {
			break
		}
	}
	if numreps >= minreps {
		return p
	}
	return -1
}

// lastcold determines last point at which no progress had been made.
func (d *dfa) lastcold() int {
	nopr := max(d.lastnopr, 0)
	for i, f := range d.flags {
		if f&noProgress != 0 {
			nopr = max(nopr, d.lastseen[i])
		}
	}
	return nopr
}

func hashSet(uv []uint64) uint64 {
	var h uint64
	for i, u := range uv {
		h ^= bits.RotateLeft64(u, i)
	}
	return h
}

func (d *dfa) forget() {
	for i := range d.lastseen {
		d.lastseen[i] = -1
	}
}

// initialize sets up the DFA for a run: the starter is always state set 0.
func (m *matcher) initialize(d *dfa, start int) int32 {
	if len(d.ssets) == 0 {
		ss := m.getvacant(d, start, start)
		set := d.set(ss)
		clear(set)
		set[d.cnfa.pre>>6] |= 1 << (d.cnfa.pre & 63)
		d.ssets[ss].hash = hashSet(set)
		d.flags[ss] = starter | locked | noProgress
		// lastseen dealt with below
	}
	d.forget()
	d.lastseen[0] = start
	d.lastpost, d.lastnopr = -1, -1
	return 0
}

// miss handles a stateset cache miss: it gives the state set reached from css by
// a character (or pseudocolor) of color co, or a negative number if there is
// none. cp is the position after the character, start the start of the attempt.
func (m *matcher) miss(d *dfa, css int32, co color, cp, start int) int32 {
	entry := int(css)<<d.shift | int(co)
	// for convenience, we can be called even if it might not be a miss
	if ss := d.outs[entry]; ss != unknownSet {
		return ss
	}
	m.interrupt()

	// First, what set of states would we end up in?
	cnfa := d.cnfa
	work := d.work
	clear(work)
	ispseudo := d.cm.cd[co].flags&pseudo != 0
	flags := uint8(noProgress)
	gotstate := false
	enter := func(to int32) {
		work[to>>6] |= 1 << (to & 63)
		gotstate = true
		if to == cnfa.post {
			flags |= postState
		}
		if !cnfa.noprogress[to] {
			flags &^= noProgress
		}
	}
	for w, word := range d.set(css) {
		for ; word != 0; word &= word - 1 {
			for _, ca := range cnfa.states[w<<6|bits.TrailingZeros64(word)] {
				if ca.co == co || ca.co == rainbowCo && !ispseudo {
					enter(ca.to)
				}
			}
		}
	}
	if !gotstate { // no path to anywhere
		d.outs[entry] = deadSet
		return deadSet
	}
	sawlacons := false
	for dolacons := cnfa.flags&hasLacons != 0; dolacons; { // transitive closure
		dolacons = false
		for i := 0; i < d.nstates; i++ {
			if work[i>>6]&(1<<(i&63)) == 0 {
				continue
			}
			for _, ca := range cnfa.states[i] {
				if int(ca.co) < cnfa.ncolors {
					continue // not a LACON arc
				}
				if work[ca.to>>6]&(1<<(ca.to&63)) != 0 {
					continue // arc would be a no-op anyway
				}
				sawlacons = true // this LACON affects our result
				if !m.lacon(int(ca.co)-cnfa.ncolors, cp) {
					continue // LACON arc cannot be traversed
				}
				enter(ca.to)
				dolacons = true
			}
		}
	}

	// Next, is that in the cache?
	h := hashSet(work)
	p := int32(-1)
	for i := range d.ssets {
		if d.ssets[i].hash == h && slices.Equal(d.set(int32(i)), work) {
			p = int32(i)
			break
		}
	}
	if p < 0 { // nope, need a new cache entry
		p = m.getvacant(d, cp, start)
		copy(d.set(p), work)
		d.ssets[p].hash = h
		d.flags[p] = flags
		// lastseen to be dealt with by caller
	}

	// Link new state set to old, unless a LACON affected the result, as we don't
	// create the link. That forces future transitions across this same arc (same
	// prior state set and character color) to come through miss() again, so that
	// we can recheck the LACON(s), which might or might not pass since context
	// will be different.
	if !sawlacons {
		d.outs[entry] = p
		d.inchain[entry] = d.ssets[p].ins
		d.ssets[p].ins = arcp{css, int32(co)}
	}
	return p
}

// lacon is the lookaround-constraint checker for miss().
func (m *matcher) lacon(n, cp int) bool {
	m.enter()
	sub := m.re.lacons[n]
	d := m.ladfas[n]
	if d == nil {
		d = newdfa(&sub.cnfa, m.re.cm)
		m.ladfas[n] = d
	}
	var satisfied bool
	if sub.latype&2 != 0 {
		// used to use longest() here, but shortest() could be much cheaper
		satisfied = m.shortest(d, cp, cp, m.text.n, nil) >= 0
	} else {
		// To avoid doing O(N^2) work when repeatedly testing a lookbehind
		// constraint in an N-character string, we use matchuntil() which can
		// cache the DFA state across calls. We only need to restart if the
		// probe point decreases, which is not common.
		satisfied = m.matchuntil(d, cp, &m.behind[n])
	}
	m.depth--
	return satisfied == (sub.latype&1 != 0)
}

// getvacant gets a vacant state set. This routine clears out the inarcs and
// outarcs, but does not otherwise clear the innards of the state set -- that's
// up to the caller.
func (m *matcher) getvacant(d *dfa, cp, start int) int32 {
	if len(d.ssets) < d.nssets {
		row := 1 << d.shift
		ss := int32(len(d.ssets))
		d.ssets = append(d.ssets, sset{ins: arcp{ss: -1}})
		d.flags = append(d.flags, 0)
		d.lastseen = append(d.lastseen, -1)
		d.states = append(d.states, make([]uint64, d.wordsper)...)
		d.outs = append(d.outs, make([]int32, row)...)
		for i := len(d.outs) - row; i < len(d.outs); i++ {
			d.outs[i] = unknownSet
		}
		d.inchain = append(d.inchain, make([]arcp, row)...)
		return ss
	}

	ss := d.pickss(cp, start)
	// clear out its inarcs, including self-referential ones
	for ap := d.ssets[ss].ins; ap.ss >= 0; {
		i := int(ap.ss)<<d.shift | int(ap.co)
		d.outs[i] = unknownSet
		ap = d.inchain[i]
	}
	d.ssets[ss].ins = arcp{ss: -1}

	// take it off the inarc chains of the ssets reached by its outarcs
	for co := 0; co < d.cnfa.ncolors; co++ {
		entry := int(ss)<<d.shift | co
		p := d.outs[entry]
		d.outs[entry] = unknownSet
		if p < 0 {
			continue
		}
		link := &d.ssets[p].ins
		for link.ss != ss || int(link.co) != co {
			link = &d.inchain[int(link.ss)<<d.shift|int(link.co)]
		}
		*link = d.inchain[entry]
	}

	// if ss was a success state, may need to remember location
	if d.flags[ss]&postState != 0 {
		d.lastpost = max(d.lastpost, d.lastseen[ss])
	}
	// likewise for a no-progress state
	if d.flags[ss]&noProgress != 0 {
		d.lastnopr = max(d.lastnopr, d.lastseen[ss])
	}
	return ss
}

// pickss picks the next stateset to be used: one that was not in use for a
// while.
func (d *dfa) pickss(cp, start int) int32 {
	ancient := start
	if cp-start > d.nssets*2/3 { // oldest 33% are expendable
		ancient = cp - d.nssets*2/3
	}
	for i := 0; i < d.nssets; i++ {
		ss := (d.search + i) % d.nssets
		if d.lastseen[ss] < ancient && d.flags[ss]&locked == 0 {
			d.search = ss + 1
			return int32(ss)
		}
	}
	// nobody's old enough?!? -- something's really wrong
	fail(regAssert)
	return 0
}
