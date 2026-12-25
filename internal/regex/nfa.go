package regex

import (
	"math"
	"slices"
)

// NFA utilities (regc_nfa.c).

type arc struct {
	typ  int
	co   color // color the arc matches (possibly rainbowCo), or number of a lookaround constraint
	from *state
	to   *state

	outchain      *arc // link in from's outs chain, or free chain
	outchainRev   *arc
	inchain       *arc // link in to's ins chain
	inchainRev    *arc
	colorchain    *arc // link in color's arc chain
	colorchainRev *arc
}

type state struct {
	no    int // state number, zero and up; or freeState
	flag  byte
	nins  int
	nouts int
	ins   *arc
	outs  *arc
	tmp   *state // temporary for traversal algorithms
	next  *state // chain of all live states, or of free ones
	prev  *state
}

const freeState = -1

// The size of a pattern is limited by what the C code would allocate for its
// states and arcs, in batches of doubling size (regguts.h).
const (
	sizeofArc       = 72
	sizeofState     = 56
	sizeofBatch     = 16
	firstArcs       = 64
	firstStates     = 32
	maxBatch        = 1024
	maxCompileSpace = 500000 * (sizeofState + 4*sizeofArc)
)

// Flags of an nfa and a cnfa.
const (
	hasLacons    = 1 // uses lookaround constraints
	matchAll     = 2 // matches all strings of a range of lengths
	hasCantMatch = 4 // contains tCANTMATCH arcs; never in a cnfa
)

const (
	dupMax = 255 // the largest number in {}
	dupInf = dupMax + 1
)

type nfa struct {
	pre, init, final, post *state

	nstates    int
	states     *state // chain of live states
	slast      *state
	freestates *state
	freearcs   *arc
	statebatch []state // the rest of the last batch
	arcbatch   []arc
	nsb, nab   int // sizes of the last batches
	space      int // what this nfa has added to v.spaceused

	cm          *colormap
	bos, eos    [2]color // colors, if any, assigned to BOS and BOL, EOS and EOL
	flags       int
	minmatchall int // min number of chrs to match, if matchall
	maxmatchall int // max number of chrs to match, or dupInf
	v           *vars
	parent      *nfa
}

func (v *vars) newnfa(parent *nfa) *nfa {
	nfa := &nfa{
		cm: v.cm, v: v, parent: parent,
		bos: [2]color{colorless, colorless}, eos: [2]color{colorless, colorless},
		minmatchall: -1, maxmatchall: -1,
	}
	// Precreate a few states (they'd be needed anyway).
	nfa.post = nfa.newstate()
	nfa.post.flag = '@'
	nfa.pre = nfa.newstate()
	nfa.pre.flag = '>'
	nfa.init = nfa.newstate() // may become invalid later
	nfa.final = nfa.newstate()
	nfa.rainbow(tPLAIN, colorless, nfa.pre, nfa.init)
	nfa.newarc('^', 1, nfa.pre, nfa.init)
	nfa.newarc('^', 0, nfa.pre, nfa.init)
	nfa.rainbow(tPLAIN, colorless, nfa.final, nfa.post)
	nfa.newarc('$', 1, nfa.final, nfa.post)
	nfa.newarc('$', 0, nfa.final, nfa.post)
	return nfa
}

func (nfa *nfa) free() { nfa.v.spaceused -= nfa.space }

// batch accounts for the next batch of n elements of the given size.
func (nfa *nfa) batch(last *int, first, size int) int {
	if nfa.v.spaceused >= maxCompileSpace {
		fail(regETooBig)
	}
	*last = max(first, min(*last*2, maxBatch))
	n := sizeofBatch + *last*size
	nfa.v.spaceused += n
	nfa.space += n
	return *last
}

func (nfa *nfa) newstate() *state {
	nfa.v.interrupt()
	var s *state
	if nfa.freestates != nil {
		s = nfa.freestates
		nfa.freestates = s.next
	} else {
		if len(nfa.statebatch) == 0 {
			nfa.statebatch = make([]state, nfa.batch(&nfa.nsb, firstStates, sizeofState))
		}
		s = &nfa.statebatch[0]
		nfa.statebatch = nfa.statebatch[1:]
	}
	*s = state{no: nfa.nstates, prev: nfa.slast}
	nfa.nstates++
	if nfa.states == nil {
		nfa.states = s
	}
	if nfa.slast != nil {
		nfa.slast.next = s
	}
	nfa.slast = s
	return s
}

// dropstate deletes a state's inarcs and outarcs and frees it.
func (nfa *nfa) dropstate(s *state) {
	for s.ins != nil {
		nfa.freearc(s.ins)
	}
	for s.outs != nil {
		nfa.freearc(s.outs)
	}
	nfa.freestate(s)
}

// freestate frees a state, which has no in-arcs or out-arcs.
func (nfa *nfa) freestate(s *state) {
	s.no = freeState
	s.flag = 0
	if s.next != nil {
		s.next.prev = s.prev
	} else {
		nfa.slast = s.prev
	}
	if s.prev != nil {
		s.prev.next = s.next
	} else {
		nfa.states = s.next
	}
	s.prev = nil
	s.next = nfa.freestates // don't delete it, put it on the free list
	nfa.freestates = s
}

// newarc sets up a new arc within an NFA. It checks against duplicates.
func (nfa *nfa) newarc(t int, co color, from, to *state) {
	nfa.v.interrupt()
	// Check for a duplicate arc, using whichever chain is shorter.
	if from.nouts <= to.nins {
		for a := from.outs; a != nil; a = a.outchain {
			if a.to == to && a.co == co && a.typ == t {
				return
			}
		}
	} else {
		for a := to.ins; a != nil; a = a.inchain {
			if a.from == from && a.co == co && a.typ == t {
				return
			}
		}
	}
	nfa.createarc(t, co, from, to)
}

// createarc creates a new arc; its caller knows that there is none like it.
func (nfa *nfa) createarc(t int, co color, from, to *state) {
	var a *arc
	if nfa.freearcs != nil {
		a = nfa.freearcs
		nfa.freearcs = a.outchain
	} else {
		if len(nfa.arcbatch) == 0 {
			nfa.arcbatch = make([]arc, nfa.batch(&nfa.nab, firstArcs, sizeofArc))
		}
		a = &nfa.arcbatch[0]
		nfa.arcbatch = nfa.arcbatch[1:]
	}
	*a = arc{typ: t, co: co, from: from, to: to}
	a.linkin()
	a.linkout()
	if nfa.parent == nil && a.colored() {
		nfa.cm.colorchain(a)
	}
}

// colored: the parent NFA keeps its arcs in the chains of their colors.
func (a *arc) colored() bool {
	return a.co >= 0 && (a.typ == tPLAIN || a.typ == tAHEAD || a.typ == tBEHIND)
}

// linkin puts the arc in front of the chain of a.to, linkout of a.from.
func (a *arc) linkin() {
	to := a.to
	a.inchain, a.inchainRev = to.ins, nil
	if to.ins != nil {
		to.ins.inchainRev = a
	}
	to.ins = a
	to.nins++
}

func (a *arc) linkout() {
	from := a.from
	a.outchain, a.outchainRev = from.outs, nil
	if from.outs != nil {
		from.outs.outchainRev = a
	}
	from.outs = a
	from.nouts++
}

func (a *arc) unlinkin() {
	if a.inchainRev == nil {
		a.to.ins = a.inchain
	} else {
		a.inchainRev.inchain = a.inchain
	}
	if a.inchain != nil {
		a.inchain.inchainRev = a.inchainRev
	}
	a.to.nins--
}

func (a *arc) unlinkout() {
	if a.outchainRev == nil {
		a.from.outs = a.outchain
	} else {
		a.outchainRev.outchain = a.outchain
	}
	if a.outchain != nil {
		a.outchain.outchainRev = a.outchainRev
	}
	a.from.nouts--
}

func (nfa *nfa) freearc(a *arc) {
	if nfa.parent == nil && a.colored() {
		nfa.cm.uncolorchain(a)
	}
	a.unlinkout()
	a.unlinkin()
	*a = arc{outchain: nfa.freearcs}
	nfa.freearcs = a
}

// changearcsource flips an arc to have a different from state. The caller must
// have verified that there is no pre-existing duplicate arc.
func (a *arc) changesource(newfrom *state) {
	a.unlinkout()
	a.from = newfrom
	a.linkout()
}

func (a *arc) changetarget(newto *state) {
	a.unlinkin()
	a.to = newto
	a.linkin()
}

func (s *state) hasnonemptyout() bool {
	for a := s.outs; a != nil; a = a.outchain {
		if a.typ != tEMPTY {
			return true
		}
	}
	return false
}

// findarc finds an out-arc of the given type and color, if any.
func (s *state) findarc(typ int, co color) *arc {
	for a := s.outs; a != nil; a = a.outchain {
		if a.typ == typ && a.co == co {
			return a
		}
	}
	return nil
}

// cparc allocates a new arc within an NFA, copying details from another.
func (nfa *nfa) cparc(oa *arc, from, to *state) { nfa.newarc(oa.typ, oa.co, from, to) }

func cmpArc(a, b *arc, an, bn int) int {
	if an != bn {
		return an - bn
	}
	if a.co != b.co {
		return int(a.co) - int(b.co)
	}
	return a.typ - b.typ
}

func sortinsCmp(a, b *arc) int  { return cmpArc(a, b, a.from.no, b.from.no) }
func sortoutsCmp(a, b *arc) int { return cmpArc(a, b, a.to.no, b.to.no) }

func (s *state) sortins() {
	if s.nins <= 1 {
		return
	}
	arr := make([]*arc, 0, s.nins)
	for a := s.ins; a != nil; a = a.inchain {
		arr = append(arr, a)
	}
	slices.SortFunc(arr, sortinsCmp)
	s.ins = arr[0]
	var prev *arc
	for i, a := range arr {
		a.inchainRev, a.inchain = prev, nil
		if i+1 < len(arr) {
			a.inchain = arr[i+1]
		}
		prev = a
	}
}

func (s *state) sortouts() {
	if s.nouts <= 1 {
		return
	}
	arr := make([]*arc, 0, s.nouts)
	for a := s.outs; a != nil; a = a.outchain {
		arr = append(arr, a)
	}
	slices.SortFunc(arr, sortoutsCmp)
	s.outs = arr[0]
	var prev *arc
	for i, a := range arr {
		a.outchainRev, a.outchain = prev, nil
		if i+1 < len(arr) {
			a.outchain = arr[i+1]
		}
		prev = a
	}
}

// bulkUseSort decides whether to use the sort-merge logic of the operations
// that move many arcs; the other way costs the product of both numbers.
func bulkUseSort(nsrc, ndest int) bool { return nsrc >= 4 && (nsrc > 32 || ndest > 32) }

// moveins moves all in arcs of a state to another state.
func (nfa *nfa) moveins(oldState, newState *state) {
	if newState.nins == 0 { // no need for de-duplication
		for a := oldState.ins; a != nil; a = oldState.ins {
			nfa.createarc(a.typ, a.co, a.from, newState)
			nfa.freearc(a)
		}
		return
	}
	if !bulkUseSort(oldState.nins, newState.nins) {
		for a := oldState.ins; a != nil; a = oldState.ins {
			nfa.cparc(a, a.from, newState)
			nfa.freearc(a)
		}
		return
	}
	// Both lists sorted, they are merged. An arc that changes over goes to the
	// front of the new list, which leaves na alone.
	nfa.v.interrupt()
	oldState.sortins()
	newState.sortins()
	oa, na := oldState.ins, newState.ins
	for oa != nil && na != nil {
		a := oa
		switch c := sortinsCmp(oa, na); {
		case c < 0:
			oa = oa.inchain
			a.changetarget(newState)
		case c == 0:
			oa = oa.inchain
			na = na.inchain
			nfa.freearc(a)
		default:
			na = na.inchain
		}
	}
	for oa != nil {
		a := oa
		oa = oa.inchain
		a.changetarget(newState)
	}
}

// copyins copies in arcs of a state to another state, which has none yet.
func (nfa *nfa) copyins(oldState, newState *state) {
	for a := oldState.ins; a != nil; a = a.inchain {
		nfa.createarc(a.typ, a.co, a.from, newState)
	}
}

// mergeins merges a list of inarcs into a state. The arcs may contain
// duplicates and are not changed themselves.
func (nfa *nfa) mergeins(s *state, arcs []*arc) {
	if len(arcs) == 0 {
		return
	}
	nfa.v.interrupt()
	s.sortins()
	slices.SortFunc(arcs, sortinsCmp)
	arcs = slices.CompactFunc(arcs, func(a, b *arc) bool { return sortinsCmp(a, b) == 0 })

	na := s.ins
	i := 0
	for i < len(arcs) && na != nil {
		a := arcs[i]
		switch c := sortinsCmp(a, na); {
		case c < 0:
			nfa.createarc(a.typ, a.co, a.from, s)
			i++
		case c == 0:
			i++
			na = na.inchain
		default:
			na = na.inchain
		}
	}
	for ; i < len(arcs); i++ {
		a := arcs[i]
		nfa.createarc(a.typ, a.co, a.from, s)
	}
}

// moveouts moves all out arcs of a state to another state.
func (nfa *nfa) moveouts(oldState, newState *state) {
	if newState.nouts == 0 {
		for a := oldState.outs; a != nil; a = oldState.outs {
			nfa.createarc(a.typ, a.co, newState, a.to)
			nfa.freearc(a)
		}
		return
	}
	if !bulkUseSort(oldState.nouts, newState.nouts) {
		for a := oldState.outs; a != nil; a = oldState.outs {
			nfa.cparc(a, newState, a.to)
			nfa.freearc(a)
		}
		return
	}
	nfa.v.interrupt()
	oldState.sortouts()
	newState.sortouts()
	oa, na := oldState.outs, newState.outs
	for oa != nil && na != nil {
		a := oa
		switch c := sortoutsCmp(oa, na); {
		case c < 0:
			oa = oa.outchain
			a.changesource(newState)
		case c == 0:
			oa = oa.outchain
			na = na.outchain
			nfa.freearc(a)
		default:
			na = na.outchain
		}
	}
	for oa != nil {
		a := oa
		oa = oa.outchain
		a.changesource(newState)
	}
}

// copyouts copies out arcs of a state to another state, which has none yet.
func (nfa *nfa) copyouts(oldState, newState *state) {
	for a := oldState.outs; a != nil; a = a.outchain {
		nfa.createarc(a.typ, a.co, newState, a.to)
	}
}

// cloneouts copies out arcs of a state to another state pair, modifying the
// type to tAHEAD or tBEHIND.
func (nfa *nfa) cloneouts(old, from, to *state, typ int) {
	for a := old.outs; a != nil; a = a.outchain {
		nfa.newarc(typ, a.co, from, to)
	}
}

// delsub deletes a sub-NFA, updating subre pointers if necessary. It is cut
// off by lp and rp, which are not deleted themselves.
func (nfa *nfa) delsub(lp, rp *state) {
	rp.tmp = rp // mark end
	nfa.deltraverse(lp)
	rp.tmp = nil
	lp.tmp = nil
}

func (nfa *nfa) deltraverse(s *state) {
	nfa.v.enter()
	defer nfa.v.leave()
	if s.nouts == 0 {
		return // nothing to do
	}
	if s.tmp != nil {
		return // already in progress
	}
	s.tmp = s // mark as in progress
	for a := s.outs; a != nil; a = s.outs {
		to := a.to
		nfa.deltraverse(to)
		nfa.freearc(a)
		if to.nins == 0 && to.tmp == nil {
			nfa.freestate(to)
		}
	}
	s.tmp = nil // we're done here
}

// dupnfa duplicates a sub-NFA from start through stop, between from and to.
func (nfa *nfa) dupnfa(start, stop, from, to *state) {
	if start == stop {
		nfa.newarc(tEMPTY, 0, from, to)
		return
	}
	stop.tmp = to
	nfa.duptraverse(start, from)
	// done, except for clearing out the tmp pointers
	stop.tmp = nil
	nfa.cleartraverse(start)
}

// duptraverse gives s a duplicate: stmp, or a new state.
func (nfa *nfa) duptraverse(s, stmp *state) {
	nfa.v.enter()
	if s.tmp == nil {
		if stmp == nil {
			stmp = nfa.newstate()
		}
		s.tmp = stmp
		for a := s.outs; a != nil; a = a.outchain {
			nfa.duptraverse(a.to, nil)
			nfa.cparc(a, s.tmp, a.to.tmp)
		}
	}
	nfa.v.leave()
}

// removeconstraints removes any constraints in an NFA: they become empty arcs.
func (nfa *nfa) removeconstraints(start, stop *state) {
	if start == stop {
		return
	}
	stop.tmp = stop
	nfa.removetraverse(start)
	stop.tmp = nil
	nfa.cleartraverse(start)
}

func (nfa *nfa) removetraverse(s *state) {
	nfa.v.enter()
	defer nfa.v.leave()
	if s.tmp != nil {
		return
	}
	s.tmp = s
	var oa *arc
	for a := s.outs; a != nil; a = oa {
		nfa.removetraverse(a.to)
		oa = a.outchain
		switch a.typ {
		case tPLAIN, tEMPTY, tCANTMATCH:
		case tAHEAD, tBEHIND, '^', '$', tLACON:
			nfa.newarc(tEMPTY, 0, s, a.to)
			nfa.freearc(a)
		default:
			fail(regAssert)
		}
	}
}

func (nfa *nfa) cleartraverse(s *state) {
	nfa.v.enter()
	if s.tmp != nil {
		s.tmp = nil
		for a := s.outs; a != nil; a = a.outchain {
			nfa.cleartraverse(a.to)
		}
	}
	nfa.v.leave()
}

// singleColorTransition tells whether getting from s1 to s2 always crosses one
// PLAIN arc. If so, it returns a state whose out arcs are all of these.
func singleColorTransition(s1, s2 *state) *state {
	// Ignore leading and trailing EMPTY arcs, they are common.
	if s1.nouts == 1 && s1.outs.typ == tEMPTY {
		s1 = s1.outs.to
	}
	if s2.nins == 1 && s2.ins.typ == tEMPTY {
		s2 = s2.ins.from
	}
	if s1 == s2 || s1.outs == nil {
		return nil
	}
	for a := s1.outs; a != nil; a = a.outchain {
		if a.typ != tPLAIN || a.to != s2 {
			return nil
		}
	}
	return s1
}

// specialcolors fills in the colors for the BOS, BOL, EOS and EOL arcs.
func (nfa *nfa) specialcolors() {
	if nfa.parent != nil {
		nfa.bos, nfa.eos = nfa.parent.bos, nfa.parent.eos
		return
	}
	nfa.bos[0] = nfa.cm.pseudocolor()
	nfa.bos[1] = nfa.cm.pseudocolor()
	nfa.eos[0] = nfa.cm.pseudocolor()
	nfa.eos[1] = nfa.cm.pseudocolor()
}

// optimize optimizes an NFA: afterwards it has only PLAIN and LACON arcs. It
// returns facts about what it matches.
func (nfa *nfa) optimize() int {
	if nfa.flags&hasCantMatch != 0 {
		nfa.removecantmatch()
		nfa.flags &^= hasCantMatch
	}
	nfa.cleanup() // may simplify situation
	nfa.fixempties()
	nfa.fixconstraintloops()
	nfa.pullback()
	nfa.pushfwd()
	nfa.cleanup() // final tidying
	return nfa.analyze()
}

// pullback pulls back constraints toward the pre state.
func (nfa *nfa) pullback() {
	for progress := true; progress; {
		progress = false
		var nexts *state
		for s := nfa.states; s != nil; s = nexts {
			nexts = s.next
			var intermediates *state
			var nexta *arc
			for a := s.outs; a != nil; a = nexta {
				nexta = a.outchain
				if (a.typ == '^' || a.typ == tBEHIND) && nfa.pull(a, &intermediates) {
					progress = true
				}
			}
			clearIntermediates(intermediates)
			// if s is now useless, get rid of it
			if (s.nins == 0 || s.nouts == 0) && s.flag == 0 {
				nfa.dropstate(s)
			}
		}
	}
	// Any ^ constraints we were able to pull to the start state can now be
	// replaced by PLAIN arcs referencing the BOS or BOL colors.
	var nexta *arc
	for a := nfa.pre.outs; a != nil; a = nexta {
		nexta = a.outchain
		if a.typ == '^' {
			nfa.newarc(tPLAIN, nfa.bos[a.co], a.from, a.to)
			nfa.freearc(a)
		}
	}
}

func clearIntermediates(s *state) {
	for s != nil {
		ns := s.tmp
		s.tmp = nil
		s = ns
	}
}

// pull pulls a back constraint backward past its source state. It returns
// whether it did something. Intermediate states are remembered, since several
// constraints of one state may share them.
func (nfa *nfa) pull(con *arc, intermediates **state) bool {
	from, to := con.from, con.to
	if from.flag != 0 { // can't pull back beyond start
		return false
	}
	if from.nins == 0 { // unreachable
		nfa.freearc(con)
		return true
	}
	// Clone the source state if it has other outarcs, so that we can pull back
	// con without affecting them.
	if from.nouts > 1 {
		s := nfa.newstate()
		nfa.copyins(from, s)
		nfa.cparc(con, s, to)
		nfa.freearc(con)
		from = s
		con = from.outs
	}
	// propagate the constraint into the from state's inarcs
	var nexta *arc
	for a := from.ins; a != nil; a = nexta {
		nexta = a.inchain
		switch nfa.combine(con, a) {
		case incompatible: // destroy the arc
			nfa.freearc(a)
		case satisfied: // no action needed
		case compatible: // swap the two arcs, more or less
			var s *state
			for s = *intermediates; s != nil; s = s.tmp {
				if s.ins.from == a.from && s.outs.to == to {
					break
				}
			}
			if s == nil {
				s = nfa.newstate()
				s.tmp = *intermediates
				*intermediates = s
			}
			nfa.cparc(con, a.from, s)
			nfa.cparc(a, s, to)
			nfa.freearc(a)
		case replaceArc: // replace arc's color
			nfa.newarc(a.typ, con.co, a.from, to)
			nfa.freearc(a)
		}
	}
	// remaining inarcs, if any, incorporate the constraint
	nfa.moveins(from, to)
	nfa.freearc(con)
	// from state is now useless, but we leave it to pullback() to clean up
	return true
}

// pushfwd pushes forward constraints toward the post state.
func (nfa *nfa) pushfwd() {
	for progress := true; progress; {
		progress = false
		var nexts *state
		for s := nfa.states; s != nil; s = nexts {
			nexts = s.next
			var intermediates *state
			var nexta *arc
			for a := s.ins; a != nil; a = nexta {
				nexta = a.inchain
				if (a.typ == '$' || a.typ == tAHEAD) && nfa.push(a, &intermediates) {
					progress = true
				}
			}
			clearIntermediates(intermediates)
			if (s.nins == 0 || s.nouts == 0) && s.flag == 0 {
				nfa.dropstate(s)
			}
		}
	}
	var nexta *arc
	for a := nfa.post.ins; a != nil; a = nexta {
		nexta = a.inchain
		if a.typ == '$' {
			nfa.newarc(tPLAIN, nfa.eos[a.co], a.from, a.to)
			nfa.freearc(a)
		}
	}
}

// push pushes a forward constraint forward past its destination state.
func (nfa *nfa) push(con *arc, intermediates **state) bool {
	from, to := con.from, con.to
	if to.flag != 0 { // can't push forward beyond end
		return false
	}
	if to.nouts == 0 { // dead end
		nfa.freearc(con)
		return true
	}
	if to.nins > 1 {
		s := nfa.newstate()
		nfa.copyouts(to, s)
		nfa.cparc(con, from, s)
		nfa.freearc(con)
		to = s
		con = to.ins
	}
	var nexta *arc
	for a := to.outs; a != nil; a = nexta {
		nexta = a.outchain
		switch nfa.combine(con, a) {
		case incompatible:
			nfa.freearc(a)
		case satisfied:
		case compatible:
			var s *state
			for s = *intermediates; s != nil; s = s.tmp {
				if s.ins.from == from && s.outs.to == a.to {
					break
				}
			}
			if s == nil {
				s = nfa.newstate()
				s.tmp = *intermediates
				*intermediates = s
			}
			nfa.cparc(con, s, a.to)
			nfa.cparc(a, from, s)
			nfa.freearc(a)
		case replaceArc:
			nfa.newarc(a.typ, con.co, from, a.to)
			nfa.freearc(a)
		}
	}
	nfa.moveouts(to, from)
	nfa.freearc(con)
	return true
}

// Results of combine.
const (
	incompatible = 1 // destroys arc
	satisfied    = 2 // constraint satisfied
	compatible   = 3 // compatible but not satisfied yet
	replaceArc   = 4 // replace arc's color with constraint color
)

// combine tells what happens when con meets a.
func (nfa *nfa) combine(con, a *arc) int {
	isPseudo := func(co color) bool { return nfa.cm.cd[co].flags&pseudo != 0 }
	switch con.typ {
	case '^', '$':
		switch a.typ {
		case tPLAIN: // newlines are handled separately
			return incompatible
		case con.typ: // collision, similar constraints
			if con.co == a.co {
				return satisfied
			}
			return incompatible
		case '^', '$', tLACON:
			return compatible
		case tBEHIND, tAHEAD: // collision, if of the same direction
			if (con.typ == '^') == (a.typ == tBEHIND) {
				return incompatible
			}
			return compatible
		}
	case tAHEAD, tBEHIND:
		switch a.typ {
		case tPLAIN, con.typ: // color constraints meet colors
			if con.co == a.co {
				return satisfied
			}
			if con.co == rainbowCo {
				// con is satisfied unless arc's color is a pseudocolor
				if !isPseudo(a.co) {
					return satisfied
				}
			} else if a.co == rainbowCo {
				// con is incompatible if it's for a pseudocolor
				if isPseudo(con.co) {
					return incompatible
				}
				return replaceArc
			}
			return incompatible
		case '^', '$': // collision, dissimilar constraints
			if (con.typ == tBEHIND) == (a.typ == '^') {
				return incompatible
			}
			return compatible
		case tAHEAD, tBEHIND, tLACON:
			return compatible
		}
	}
	fail(regAssert)
	return 0
}

// fixempties gets rid of EMPTY arcs.
func (nfa *nfa) fixempties() {
	var nexts *state

	// First, get rid of any states whose sole out-arc is an EMPTY, since
	// they're basically just aliases for their successor.
	for s := nfa.states; s != nil; s = nexts {
		nexts = s.next
		if s.flag != 0 || s.nouts != 1 || s.outs.typ != tEMPTY {
			continue
		}
		if a := s.outs; s != a.to {
			nfa.moveins(s, a.to)
		}
		nfa.dropstate(s)
	}
	// Similarly, get rid of any state with a single EMPTY in-arc.
	for s := nfa.states; s != nil; s = nexts {
		nexts = s.next
		if s.flag != 0 || s.nins != 1 || s.ins.typ != tEMPTY {
			continue
		}
		if a := s.ins; s != a.from {
			nfa.moveouts(s, a.from)
		}
		nfa.dropstate(s)
	}

	// For each remaining NFA state, find all other states from which it is
	// reachable by a chain of one or more EMPTY arcs, and generate new arcs
	// that eliminate the need for each such chain. inarcsorig has the first
	// original in-arc of each state: new arcs are put in front of it, and must
	// not be followed.
	inarcsorig := make([]*arc, nfa.nstates)
	for s := nfa.states; s != nil; s = s.next {
		inarcsorig[s.no] = s.ins
	}
	var arcs []*arc
	for s := nfa.states; s != nil; s = s.next {
		// Ignore non-"fl" states without non-EMPTY out-arcs.
		if s.flag == 0 && !s.hasnonemptyout() {
			continue
		}
		arcs = arcs[:0]
		for s2 := nfa.emptyreachable(s, s, inarcsorig); s2 != s; s2 = nexts {
			for a := inarcsorig[s2.no]; a != nil; a = a.inchain {
				if a.typ != tEMPTY {
					arcs = append(arcs, a)
				}
			}
			nexts = s2.tmp
			s2.tmp = nil
		}
		s.tmp = nil

		prevnins := s.nins
		nfa.mergeins(s, arcs)
		// Update inarcsorig[s], since mergeins may have sorted the arcs.
		a := s.ins
		for nskip := s.nins - prevnins; nskip > 0; nskip-- {
			a = a.inchain
		}
		inarcsorig[s.no] = a
	}

	// Now remove all the EMPTY arcs, and the states they leave useless.
	for s := nfa.states; s != nil; s = s.next {
		var nexta *arc
		for a := s.outs; a != nil; a = nexta {
			nexta = a.outchain
			if a.typ == tEMPTY {
				nfa.freearc(a)
			}
		}
	}
	for s := nfa.states; s != nil; s = nexts {
		nexts = s.next
		if (s.nins == 0 || s.nouts == 0) && s.flag == 0 {
			nfa.dropstate(s)
		}
	}
}

// emptyreachable recursively finds all states that can reach s by EMPTY arcs.
// They are linked through tmp, starting at the state returned; the last one's
// tmp points to itself.
func (nfa *nfa) emptyreachable(s, lastfound *state, inarcsorig []*arc) *state {
	nfa.v.enter()
	s.tmp = lastfound
	lastfound = s
	for a := inarcsorig[s.no]; a != nil; a = a.inchain {
		if a.typ == tEMPTY && a.from.tmp == nil {
			lastfound = nfa.emptyreachable(a.from, lastfound, inarcsorig)
		}
	}
	nfa.v.leave()
	return lastfound
}

func (a *arc) isconstraint() bool {
	switch a.typ {
	case '^', '$', tBEHIND, tAHEAD, tLACON:
		return true
	}
	return false
}

func (s *state) hasconstraintout() bool {
	for a := s.outs; a != nil; a = a.outchain {
		if a.isconstraint() {
			return true
		}
	}
	return false
}

// fixconstraintloops eliminates loops containing only constraint arcs, on
// which pullback and pushfwd would not end.
func (nfa *nfa) fixconstraintloops() {
	// In the trivial case of a state that loops to itself, just drop the
	// constraint arc altogether.
	hasconstraints := false
	var nexts *state
	for s := nfa.states; s != nil; s = nexts {
		nexts = s.next
		var nexta *arc
		for a := s.outs; a != nil; a = nexta {
			nexta = a.outchain
			if a.isconstraint() {
				if a.to == s {
					nfa.freearc(a)
				} else {
					hasconstraints = true
				}
			}
		}
		// If we removed all the outarcs, the state is useless.
		if s.nouts == 0 && s.flag == 0 {
			nfa.dropstate(s)
		}
	}
	if !hasconstraints {
		return
	}

	// Starting from each remaining NFA state, search outwards for a constraint
	// loop. If we find a loop, break the loop, then start the search over.
restart:
	for s := nfa.states; s != nil; s = s.next {
		if nfa.findconstraintloop(s) {
			goto restart
		}
	}

	// Now remove any states that have become useless.
	for s := nfa.states; s != nil; s = nexts {
		nexts = s.next
		s.tmp = nil // while we're at it
		if (s.nins == 0 || s.nouts == 0) && s.flag == 0 {
			nfa.dropstate(s)
		}
	}
}

// findconstraintloop recursively finds a loop of constraint arcs, breaks it and
// returns true; if there is none, it returns false. tmp is nil in states not
// visited yet, the state itself in those known to be on no loop, and the
// successor in those being worked on.
func (nfa *nfa) findconstraintloop(s *state) bool {
	nfa.v.enter()
	defer nfa.v.leave()
	if s.tmp != nil {
		if s.tmp == s {
			return false
		}
		nfa.breakconstraintloop(s)
		return true
	}
	for a := s.outs; a != nil; a = a.outchain {
		if a.isconstraint() {
			s.tmp = a.to
			if nfa.findconstraintloop(a.to) {
				return true
			}
		}
	}
	s.tmp = s
	return false
}

// breakconstraintloop breaks a loop of constraint arcs; sinitial is any one of
// its members. The comment in regc_nfa.c explains why the result is the same
// language: going around the loop adds nothing to going once.
func (nfa *nfa) breakconstraintloop(sinitial *state) {
	// Start by identifying which loop step we want to break at. Preferentially
	// this is one with only one constraint arc.
	var refarc *arc
	for s := sinitial; ; {
		nexts := s.tmp
		if refarc == nil {
			narcs := 0
			for a := s.outs; a != nil; a = a.outchain {
				if a.to == nexts && a.isconstraint() {
					refarc = a
					narcs++
				}
			}
			if narcs > 1 {
				refarc = nil // multiple constraint arcs here, no good
			}
		}
		s = nexts
		if s == sinitial {
			break
		}
	}
	shead, stail := sinitial, sinitial.tmp
	if refarc != nil {
		shead, stail = refarc.from, refarc.to
	}

	// Reset the tmp fields for clonesuccessorstates.
	for s := nfa.states; s != nil; s = s.next {
		s.tmp = nil
	}

	// Recursively build clone state(s) as needed.
	sclone := nfa.newstate()
	nfa.clonesuccessorstates(stail, sclone, shead, refarc, nil, nil, nfa.nstates)

	if sclone.nouts == 0 { // no successors: no need for it
		nfa.freestate(sclone)
		sclone = nil
	}

	// Move shead's constraint-loop arcs to point to sclone, or just drop them.
	var nexta *arc
	for a := shead.outs; a != nil; a = nexta {
		nexta = a.outchain
		if a.to == stail && a.isconstraint() {
			if sclone != nil {
				nfa.cparc(a, shead, sclone)
			}
			nfa.freearc(a)
		}
	}
}

// clonesuccessorstates creates a tree of constraint-arc successor states.
//
// ssource is the state to be cloned, sclone its copy. spredecessor and refarc
// are the source of the arc being broken and that arc, if it is the only one.
// curdonemap marks the states merged into sclone already, outerdonemap those
// of the outer levels.
func (nfa *nfa) clonesuccessorstates(ssource, sclone, spredecessor *state, refarc *arc,
	curdonemap, outerdonemap []bool, nstates int) {
	nfa.v.enter()
	defer nfa.v.leave()

	donemap := curdonemap
	if donemap == nil {
		donemap = make([]bool, nstates)
		if outerdonemap != nil {
			copy(donemap, outerdonemap)
		} else {
			// Not only prevent recursion back to spredecessor.
			donemap[spredecessor.no] = true
		}
	}
	donemap[ssource.no] = true

	// Loop over ssource's outarcs, cloning them and their targets if needed.
	for a := ssource.outs; a != nil; a = a.outchain {
		sto := a.to
		// We do not consider cloning successor states that have no constraint
		// outarcs; just link to them as-is.
		if !a.isconstraint() || !sto.hasconstraintout() {
			nfa.cparc(a, sclone, sto)
			continue
		}
		// Back to this state? Then there is no point in the arc.
		if donemap[sto.no] {
			continue
		}
		// Check whether we already have a child clone of sto.
		var prevclone *state
		for a2 := sclone.outs; a2 != nil; a2 = a2.outchain {
			if a2.to.tmp == sto {
				prevclone = a2.to
				break
			}
		}
		// If this arc is labeled the same as refarc, or the same as any arc we
		// must have traversed to get to sclone, then no additional constraints
		// need to be met to get to sto, so we should just merge its outarcs
		// into sclone.
		canmerge := refarc != nil && a.typ == refarc.typ && a.co == refarc.co
		if !canmerge {
			for s := sclone; s.ins != nil; s = s.ins.from {
				if s.nins == 1 && a.typ == s.ins.typ && a.co == s.ins.co {
					canmerge = true
					break
				}
			}
		}
		switch {
		case canmerge:
			// If we previously made a child clone of sto, drop it. (This
			// assumes that no children of prevclone have been made.)
			if prevclone != nil {
				nfa.dropstate(prevclone)
			}
			nfa.clonesuccessorstates(sto, sclone, spredecessor, refarc, donemap, outerdonemap, nstates)
		case prevclone != nil: // we already have a clone, just add the arc
			nfa.cparc(a, sclone, prevclone)
		default:
			// We need to create a clone successor state, whose outarcs are
			// filled in below.
			stoclone := nfa.newstate()
			stoclone.tmp = sto
			nfa.cparc(a, sclone, stoclone)
		}
	}

	// If we are at outer level for this clone state, recurse to all its child
	// clone states.
	if curdonemap == nil {
		for a := sclone.outs; a != nil; a = a.outchain {
			stoclone := a.to
			if sto := stoclone.tmp; sto != nil {
				stoclone.tmp = nil
				nfa.clonesuccessorstates(sto, stoclone, spredecessor, refarc, nil, donemap, nstates)
			}
		}
	}
}

// removecantmatch removes CANTMATCH arcs, which are no longer useful.
func (nfa *nfa) removecantmatch() {
	for s := nfa.states; s != nil; s = s.next {
		var nexta *arc
		for a := s.outs; a != nil; a = nexta {
			nexta = a.outchain
			if a.typ == tCANTMATCH {
				nfa.freearc(a)
			}
		}
	}
}

// cleanup cleans up NFA after optimizations: it removes unreachable and
// dead-end states and renumbers the others.
func (nfa *nfa) cleanup() {
	nfa.markreachable(nfa.pre, nil, nfa.pre)
	nfa.markcanreach(nfa.post, nfa.pre, nfa.post)
	var nexts *state
	for s := nfa.states; s != nil; s = nexts {
		nexts = s.next
		if s.tmp != nfa.post && s.flag == 0 {
			nfa.dropstate(s)
		}
	}
	nfa.cleartraverse(nfa.pre)
	// the nins==0 (final unreachable) case will be caught later
	n := 0
	for s := nfa.states; s != nil; s = s.next {
		s.no = n
		n++
	}
	nfa.nstates = n
}

func (nfa *nfa) markreachable(s, okay, mark *state) {
	nfa.v.enter()
	if s.tmp == okay {
		s.tmp = mark
		for a := s.outs; a != nil; a = a.outchain {
			nfa.markreachable(a.to, okay, mark)
		}
	}
	nfa.v.leave()
}

func (nfa *nfa) markcanreach(s, okay, mark *state) {
	nfa.v.enter()
	if s.tmp == okay {
		s.tmp = mark
		for a := s.ins; a != nil; a = a.inchain {
			nfa.markcanreach(a.from, okay, mark)
		}
	}
	nfa.v.leave()
}

// analyze ascertains potentially-useful facts about an optimized NFA.
func (nfa *nfa) analyze() int {
	// Detect whether NFA can't match anything.
	if nfa.pre.outs == nil {
		return uImpossible
	}
	// Detect whether NFA matches all strings (possibly with length bounds).
	nfa.checkmatchall()
	// Detect whether NFA can possibly match a zero-length string.
	for a := nfa.pre.outs; a != nil; a = a.outchain {
		for aa := a.to.outs; aa != nil; aa = aa.outchain {
			if aa.to == nfa.post {
				return uEmptyMatch
			}
		}
	}
	return 0
}

// checkmatchall sees whether the NFA represents no more than a string length
// test. Then matching needs no look at the characters at all.
func (nfa *nfa) checkmatchall() {
	// If there are too many states, don't bother trying to detect matchall.
	if nfa.nstates > dupInf*2 {
		return
	}
	// First, scan all the states to verify that only RAINBOW arcs appear, plus
	// pseudocolor arcs adjacent to the pre and post states.
	for s := nfa.states; s != nil; s = s.next {
		for a := s.outs; a != nil; a = a.outchain {
			if a.typ != tPLAIN {
				return // any LACONs make it non-matchall
			}
			if a.co == rainbowCo ||
				s == nfa.pre && (a.co == nfa.bos[0] || a.co == nfa.bos[1]) ||
				a.to == nfa.post && (a.co == nfa.eos[0] || a.co == nfa.eos[1]) {
				continue
			}
			return
		}
	}
	// Next, require that the arcs of the pseudocolors run in parallel to the
	// RAINBOW arcs.
	if !outColorsMatch(nfa.pre, rainbowCo, nfa.bos[0]) || !outColorsMatch(nfa.pre, rainbowCo, nfa.bos[1]) ||
		!inColorsMatch(nfa.post, rainbowCo, nfa.eos[0]) || !inColorsMatch(nfa.post, rainbowCo, nfa.eos[1]) {
		return
	}
	// Find the possible lengths of the paths from pre to post.
	haspaths := make([]*pathLens, nfa.nstates)
	if !nfa.matchallRecurse(nfa.pre, haspaths) {
		return
	}
	// The lengths must be one range without gaps.
	haspath := haspaths[nfa.pre.no]
	minmatch := 0
	for minmatch <= dupInf+1 && !haspath[minmatch] {
		minmatch++
	}
	if minmatch == 0 || minmatch > dupInf+1 {
		return
	}
	maxmatch := minmatch
	for maxmatch < dupInf+1 && haspath[maxmatch+1] {
		maxmatch++
	}
	for i := maxmatch + 1; i <= dupInf+1; i++ {
		if haspath[i] {
			return
		}
	}
	// The first step from pre does not count.
	nfa.minmatchall = minmatch - 1
	nfa.maxmatchall = maxmatch - 1
	nfa.flags |= matchAll
}

// pathLens tells for every length up to dupInf+1 whether there is a path of it;
// the last one stands for all longer ones, too.
type pathLens [dupInf + 2]bool

// matchallRecurse computes the lengths of the paths from s to post. It fails
// on a loop of more than one state.
func (nfa *nfa) matchallRecurse(s *state, haspaths []*pathLens) bool {
	nfa.v.enter()
	defer nfa.v.leave()
	nfa.v.interrupt()
	result, foundloop := false, false
	haspath := new(pathLens)
	s.tmp = s // to detect loops
arcs:
	for a := s.outs; a != nil; a = a.outchain {
		switch {
		case a.co != rainbowCo:
			continue // ignore pseudocolor arcs
		case a.to == nfa.post: // we found an all-RAINBOW path to the post state
			result = true
			haspath[0] = true
		case a.to == s: // a rainbow loop from s to itself
			foundloop = true
		case a.to.tmp != nil: // it's busy, so we found a loop
			result = false
			break arcs
		default:
			if haspaths[a.to.no] == nil {
				if result = nfa.matchallRecurse(a.to, haspaths); !result {
					break arcs
				}
			} else {
				result = true
			}
			next := haspaths[a.to.no]
			// Reject the unlikely case of a path of exactly dupInf length
			// without a longer one, or the other way around.
			if next[dupInf] != next[dupInf+1] {
				result = false
				break arcs
			}
			for i := 0; i < dupInf; i++ {
				haspath[i+1] = haspath[i+1] || next[i]
			}
			haspath[dupInf+1] = haspath[dupInf+1] || next[dupInf+1]
		}
	}
	// With a loop here, all longer lengths than the shortest are possible.
	if result && foundloop {
		i := slices.Index(haspath[:dupInf+1], true)
		if i < 0 {
			i = dupInf + 1
		}
		for i++; i <= dupInf+1; i++ {
			haspath[i] = true
		}
	}
	haspaths[s.no] = haspath
	s.tmp = nil
	return result
}

// outColorsMatch: is there an out arc of color co2 to exactly the states that
// one of color co1 leads to?
func outColorsMatch(s *state, co1, co2 color) bool {
	var s1, s2 []*state
	for a := s.outs; a != nil; a = a.outchain {
		if a.co == co1 {
			s1 = append(s1, a.to)
		} else if a.co == co2 {
			s2 = append(s2, a.to)
		}
	}
	return sameStates(s1, s2)
}

func inColorsMatch(s *state, co1, co2 color) bool {
	var s1, s2 []*state
	for a := s.ins; a != nil; a = a.inchain {
		if a.co == co1 {
			s1 = append(s1, a.from)
		} else if a.co == co2 {
			s2 = append(s2, a.from)
		}
	}
	return sameStates(s1, s2)
}

// sameStates compares two sets; there are no duplicates, as an NFA has no two
// equal arcs.
func sameStates(a, b []*state) bool {
	byNo := func(x, y *state) int { return x.no - y.no }
	slices.SortFunc(a, byNo)
	slices.SortFunc(b, byNo)
	return slices.Equal(a, b)
}

// carc is an arc of a compacted NFA.
type carc struct {
	co color // a number from ncolors on is a lookaround constraint
	to int32
}

type cnfa struct {
	ncolors     int
	flags       int
	pre, post   int32
	bos, eos    [2]color
	noprogress  []bool   // per state: still before the match
	states      [][]carc // out arcs
	minmatchall int
	maxmatchall int
}

// compact constructs the compact representation of an NFA.
func (nfa *nfa) compact() cnfa {
	narcs, nstates := 0, 0
	for s := nfa.states; s != nil; s = s.next {
		nstates++
		narcs += s.nouts
	}
	c := cnfa{
		ncolors: len(nfa.cm.cd), flags: nfa.flags,
		pre: int32(nfa.pre.no), post: int32(nfa.post.no), bos: nfa.bos, eos: nfa.eos,
		noprogress: make([]bool, nstates), states: make([][]carc, nstates),
		minmatchall: nfa.minmatchall, maxmatchall: nfa.maxmatchall,
	}
	arcs := make([]carc, 0, narcs)
	for s := nfa.states; s != nil; s = s.next {
		first := len(arcs)
		for a := s.outs; a != nil; a = a.outchain {
			co := a.co
			switch a.typ {
			case tPLAIN:
			case tLACON:
				if c.ncolors+int(co) > math.MaxInt16 {
					fail(regEColors)
				}
				co += color(c.ncolors)
				c.flags |= hasLacons
			default:
				fail(regAssert)
			}
			arcs = append(arcs, carc{co, int32(a.to.no)})
		}
		own := arcs[first:]
		slices.SortFunc(own, func(a, b carc) int {
			if a.co != b.co {
				return int(a.co) - int(b.co)
			}
			return int(a.to - b.to)
		})
		c.states[s.no] = own
	}
	// mark no-progress states
	for a := nfa.pre.outs; a != nil; a = a.outchain {
		c.noprogress[a.to.no] = true
	}
	c.noprogress[nfa.pre.no] = true
	return c
}
