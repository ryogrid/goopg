package regex

import "slices"

// Colors: characters that a pattern does not tell apart have the same color,
// and the automatons work on colors (regc_color.c).

const (
	maxColor  = 32767
	colorless = color(-1) // impossible color
	rainbowCo = color(-2) // represents all colors except pseudocolors
	white     = color(0)  // default color, parent of all others
	noSub     = colorless

	chrMax       = 0x7ffffffe
	maxSimpleChr = 0x7ff // characters up to here have a table of their own
)

// Flags of a colordesc.
const (
	freeCol = 1 // currently free
	pseudo  = 2 // pseudocolor, no real chars
	colMark = 4 // temporary marker
)

type colordesc struct {
	nschrs   int   // number of simple chars of this color
	nuchrs   int   // number of upper map entries of this color
	sub      color // open subcolor, if any; or free-chain ptr
	arcs     *arc  // chain of all arcs of this color
	firstchr chr   // simple char first assigned to this color
	flags    int
}

type cmrange struct {
	cmin, cmax chr
	rownum     int // row index in hicolormap (>= 1)
}

// colormap: the characters above maxSimpleChr have a two-dimensional map. Its
// rows are the ranges the pattern names, its columns the combinations of
// character classes the pattern uses.
type colormap struct {
	ctype *Ctype
	cd    []colordesc // up to the highest color in use
	free  color       // beginning of free chain (if non-0)

	lo [maxSimpleChr + 1]color

	classbits   [numCClasses]int
	classes     []int // those with a bit
	cmranges    []cmrange
	hicolormap  []color
	hiarrayrows int
	hiarraycols int
}

func newColormap(l *Ctype) *colormap {
	return &colormap{
		ctype:       l,
		cd:          []colordesc{{nschrs: maxSimpleChr + 1, nuchrs: 1, sub: noSub}},
		hicolormap:  []color{white},
		hiarrayrows: 1,
		hiarraycols: 1,
	}
}

func (cm *colormap) getcolor(c chr) color {
	if c <= maxSimpleChr {
		return cm.lo[c]
	}
	return cm.hicolor(c)
}

// hicolor is pg_reg_getcolor.
func (cm *colormap) hicolor(c chr) color {
	row := 0 // if no match
	low, high := 0, len(cm.cmranges)
	for low < high {
		middle := low + (high-low)/2
		cmr := &cm.cmranges[middle]
		if c < cmr.cmin {
			high = middle
		} else if c > cmr.cmax {
			low = middle + 1
		} else {
			row = cmr.rownum
			break
		}
	}
	if cm.hiarraycols > 1 {
		return cm.hicolormap[row*cm.hiarraycols+cm.cclassColumnIndex(c)]
	}
	return cm.hicolormap[row]
}

func (cm *colormap) newcolor() color {
	if cm.free != 0 {
		co := cm.free
		cd := &cm.cd[co]
		cm.free = cd.sub
		*cd = colordesc{sub: noSub}
		return co
	}
	if len(cm.cd) > maxColor {
		fail(regEColors)
	}
	cm.cd = append(cm.cd, colordesc{sub: noSub})
	return color(len(cm.cd) - 1)
}

func (cm *colormap) freecolor(co color) {
	if co == white {
		return
	}
	cd := &cm.cd[co]
	cd.flags = freeCol
	if int(co) < len(cm.cd)-1 {
		cd.sub = cm.free
		cm.free = co
		return
	}
	top := len(cm.cd) - 1
	for top > 0 && cm.cd[top].flags&freeCol != 0 {
		top--
	}
	// Take the colors that are gone out of the free chain.
	link := &cm.free
	for *link != 0 {
		if int(*link) > top {
			*link = cm.cd[*link].sub
		} else {
			link = &cm.cd[*link].sub
		}
	}
	cm.cd = cm.cd[:top+1]
}

// pseudocolor allocates a false color, to be managed by other means.
func (cm *colormap) pseudocolor() color {
	co := cm.newcolor()
	cm.cd[co] = colordesc{nuchrs: 1, sub: noSub, flags: pseudo}
	return co
}

// subcolor allocates a new subcolor (if necessary) to this chr. It works only
// for chrs that map into the low color map.
func (cm *colormap) subcolor(c chr) color {
	co := cm.lo[c]
	sco := cm.newsub(co)
	if co == sco { // already in an open subcolor
		return co
	}
	cm.cd[co].nschrs--
	if cm.cd[sco].nschrs == 0 {
		cm.cd[sco].firstchr = c
	}
	cm.cd[sco].nschrs++
	cm.lo[c] = sco
	return sco
}

// subcolorhi does the same for an entry of the high color map.
func (cm *colormap) subcolorhi(i int) color {
	co := cm.hicolormap[i]
	sco := cm.newsub(co)
	if co == sco {
		return co
	}
	cm.cd[co].nuchrs--
	cm.cd[sco].nuchrs++
	cm.hicolormap[i] = sco
	return sco
}

func (cm *colormap) newsub(co color) color {
	sco := cm.cd[co].sub
	if sco == noSub { // color has no open subcolor
		if cm.cd[co].nschrs+cm.cd[co].nuchrs == 1 {
			return co // just one char or entry: no need
		}
		sco = cm.newcolor()
		cm.cd[co].sub = sco
		cm.cd[sco].sub = sco // open subcolor points to self
	}
	return sco
}

// newhicolorrow gets a new row of the high color map, cloning an old one.
func (cm *colormap) newhicolorrow(oldrow int) int {
	newrow := cm.hiarrayrows
	cm.hiarrayrows++
	old := cm.hicolormap[oldrow*cm.hiarraycols:][:cm.hiarraycols]
	for _, co := range old {
		cm.cd[co].nuchrs++
	}
	cm.hicolormap = append(cm.hicolormap, old...)
	return newrow
}

// newhicolorcols doubles the columns: every one gets a twin.
func (cm *colormap) newhicolorcols() {
	n := make([]color, 0, 2*len(cm.hicolormap))
	for r := 0; r < cm.hiarrayrows; r++ {
		row := cm.hicolormap[r*cm.hiarraycols:][:cm.hiarraycols]
		n = append(append(n, row...), row...)
		for _, co := range row {
			cm.cd[co].nuchrs++
		}
	}
	cm.hicolormap = n
	cm.hiarraycols *= 2
}

// subcolorcvec allocates new subcolors to the characters of cv and fills in
// arcs from lp to rp for them.
func (v *vars) subcolorcvec(cv *cvec, lp, rp *state) {
	cm := v.cm
	last := colorless
	arcFor := func(sco color) {
		if sco != last {
			v.nfa.newarc(tPLAIN, sco, lp, rp)
			last = sco
		}
	}
	for _, c := range cv.chrs {
		v.subcoloronechr(c, arcFor)
	}
	for _, r := range cv.ranges {
		from, to := r[0], r[1]
		for ; from <= min(to, maxSimpleChr); from++ {
			arcFor(cm.subcolor(from))
		}
		if from < to {
			v.subcoloronerange(from, to, arcFor)
		} else if from == to {
			v.subcoloronechr(from, arcFor)
		}
	}
	if cv.cclasscode < 0 {
		return
	}
	// The part of the class above the low map.
	if cm.classbits[cv.cclasscode] == 0 {
		cm.classbits[cv.cclasscode] = cm.hiarraycols
		cm.classes = append(cm.classes, cv.cclasscode)
		cm.newhicolorcols()
	}
	classbit := cm.classbits[cv.cclasscode]
	for i := range cm.hicolormap {
		if i%cm.hiarraycols&classbit != 0 {
			arcFor(cm.subcolorhi(i))
		}
	}
}

func (v *vars) subcoloronechr(c chr, arcFor func(color)) {
	cm := v.cm
	if c <= maxSimpleChr {
		arcFor(cm.subcolor(c))
		return
	}
	// The ranges stay sorted and disjoint.
	i := 0
	for i < len(cm.cmranges) && cm.cmranges[i].cmax < c {
		i++
	}
	if i < len(cm.cmranges) && cm.cmranges[i].cmin == c && cm.cmranges[i].cmax == c {
		v.subcoloronerow(cm.cmranges[i].rownum, arcFor)
		return
	}
	var repl []cmrange
	var newrow int
	drop := 0
	if i >= len(cm.cmranges) || cm.cmranges[i].cmin > c {
		newrow = cm.newhicolorrow(0) // the row of what no range covers
		repl = []cmrange{{c, c, newrow}}
	} else { // split the range
		old := cm.cmranges[i]
		drop = 1
		if c > old.cmin {
			repl = append(repl, cmrange{old.cmin, c - 1, old.rownum})
		}
		newrow = cm.newhicolorrow(old.rownum)
		repl = append(repl, cmrange{c, c, newrow})
		if c < old.cmax {
			row := old.rownum
			if c > old.cmin {
				row = cm.newhicolorrow(old.rownum)
			}
			repl = append(repl, cmrange{c + 1, old.cmax, row})
		}
	}
	v.subcoloronerow(newrow, arcFor)
	cm.cmranges = slices.Replace(cm.cmranges, i, i+drop, repl...)
}

// subcoloronerange is for a range above the low map.
func (v *vars) subcoloronerange(from, to chr, arcFor func(color)) {
	cm := v.cm
	ranges := make([]cmrange, 0, len(cm.cmranges)*2+1)
	i := 0
	for ; i < len(cm.cmranges) && cm.cmranges[i].cmax < from; i++ {
		ranges = append(ranges, cm.cmranges[i])
	}
	for ; i < len(cm.cmranges) && cm.cmranges[i].cmin <= to; i++ {
		old := cm.cmranges[i]
		if from < old.cmin {
			row := cm.newhicolorrow(0)
			ranges = append(ranges, cmrange{from, old.cmin - 1, row})
			v.subcoloronerow(row, arcFor)
			from = old.cmin
		}
		var row int
		if from <= old.cmin && to >= old.cmax { // covered entirely
			ranges = append(ranges, old)
			row = old.rownum
		} else {
			if from > old.cmin {
				ranges = append(ranges, cmrange{old.cmin, from - 1, old.rownum})
			}
			row = cm.newhicolorrow(old.rownum)
			ranges = append(ranges, cmrange{from, min(to, old.cmax), row})
			if to < old.cmax {
				rest := old.rownum
				if from > old.cmin {
					rest = cm.newhicolorrow(old.rownum)
				}
				ranges = append(ranges, cmrange{to + 1, old.cmax, rest})
			}
		}
		from = old.cmax + 1
		v.subcoloronerow(row, arcFor)
	}
	if from <= to {
		row := cm.newhicolorrow(0)
		ranges = append(ranges, cmrange{from, to, row})
		v.subcoloronerow(row, arcFor)
	}
	cm.cmranges = append(ranges, cm.cmranges[i:]...)
}

func (v *vars) subcoloronerow(row int, arcFor func(color)) {
	for i := row * v.cm.hiarraycols; i < (row+1)*v.cm.hiarraycols; i++ {
		arcFor(v.cm.subcolorhi(i))
	}
}

// okcolors promotes subcolors to full colors.
func (nfa *nfa) okcolors() {
	cm := nfa.cm
	for co := 0; co < len(cm.cd); co++ {
		cd := &cm.cd[co]
		sco := cd.sub
		if cd.flags&freeCol != 0 || sco == noSub {
			continue // has no subcolor, no further action
		}
		if int(sco) == co {
			continue // is subcolor, let parent deal with it
		}
		cd.sub = noSub
		cm.cd[sco].sub = noSub
		if cd.nschrs == 0 && cd.nuchrs == 0 {
			// The parent is empty: its arcs change over to the subcolor.
			for a := cd.arcs; a != nil; a = cd.arcs {
				cm.uncolorchain(a)
				a.co = sco
				cm.colorchain(a)
			}
			cm.freecolor(color(co))
			continue
		}
		// The parent's arcs must gain parallel subcolor arcs.
		for a := cd.arcs; a != nil; a = a.colorchain {
			nfa.newarc(a.typ, sco, a.from, a.to)
		}
	}
}

func (cm *colormap) colorchain(a *arc) {
	cd := &cm.cd[a.co]
	if cd.arcs != nil {
		cd.arcs.colorchainRev = a
	}
	a.colorchain = cd.arcs
	a.colorchainRev = nil
	cd.arcs = a
}

func (cm *colormap) uncolorchain(a *arc) {
	aa := a.colorchainRev
	if aa == nil {
		cm.cd[a.co].arcs = a.colorchain
	} else {
		aa.colorchain = a.colorchain
	}
	if a.colorchain != nil {
		a.colorchain.colorchainRev = aa
	}
	a.colorchain, a.colorchainRev = nil, nil
}

// rainbow adds arcs of all full colors (but one) between specified states.
func (nfa *nfa) rainbow(typ int, but color, from, to *state) {
	if but == colorless {
		nfa.newarc(typ, rainbowCo, from, to)
		return
	}
	for co := range nfa.cm.cd {
		cd := &nfa.cm.cd[co]
		if cd.flags&(freeCol|pseudo) == 0 && int(cd.sub) != co && color(co) != but {
			nfa.newarc(typ, color(co), from, to)
		}
	}
}

// colorcomplement adds arcs of the colors that the state of has no plain arc
// for.
func (nfa *nfa) colorcomplement(typ int, of, from, to *state) {
	cm := nfa.cm
	if of.findarc(tPLAIN, rainbowCo) != nil {
		// The complement of a rainbow matches nothing, but the NFA must stay
		// connected until it is complete.
		nfa.newarc(tCANTMATCH, 0, from, to)
		nfa.flags |= hasCantMatch
		return
	}
	for a := of.outs; a != nil; a = a.outchain {
		if a.typ == tPLAIN {
			cm.cd[a.co].flags |= colMark
		}
	}
	for co := range cm.cd {
		cd := &cm.cd[co]
		if cd.flags&colMark != 0 {
			cd.flags &^= colMark
		} else if cd.flags&(freeCol|pseudo) == 0 {
			nfa.newarc(typ, color(co), from, to)
		}
	}
}
