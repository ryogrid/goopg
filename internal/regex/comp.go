package regex

// Compilation (regcomp.c). parse builds the NFA of the whole expression and,
// where captures, back references or mixed preferences need it, a tree of
// subexpressions whose NFAs find out afterwards what each part matched.

// Lookaround constraint types; bit 0 is positive, bit 1 lookahead.
const (
	latypeBehindNeg = 0
	latypeBehindPos = 1
	latypeAheadNeg  = 2
	latypeAheadPos  = 3
)

// Flags of a subre.
const (
	longer  = 0o1                  // prefers longer match
	shorter = 0o2                  // prefers shorter match
	mixed   = 0o4                  // mixed preference below
	fcap    = 0o10                 // capturing parens here or below
	backr   = 0o20                 // back reference here or below
	bruse   = 0o40                 // is referenced by a back reference
	upprop  = mixed | fcap | backr // flags which should propagate up
)

// up: which of a child's flags its parent gets.
func up(f int) int     { return f&upprop | (f<<2)&(f<<1)&mixed }
func messy(f int) bool { return f&(mixed|fcap|backr) != 0 }
func pref(f int) int   { return f & (longer | shorter) }
func combineFlags(f1, f2 int) int {
	p := pref(f1)
	if p == 0 {
		p = pref(f2)
	}
	return up(f1|f2) | p
}

// subre is a node of the subexpression tree. Its operator is one of
//
//	'='  plain regex without interesting substructure (implemented as DFA)
//	'b'  back reference (has no substructure either)
//	'('  no-op capture node: captures the match of its single child
//	'.'  concatenation: matches a match for first child, then second child
//	'|'  alternation: matches a match for any of its children
//	'*'  iteration: matches some number of matches of its single child
type subre struct {
	op       byte
	flags    int
	latype   int // latype code, if lookaround constraint
	id       int // 1..ntree-1
	capno    int // if capture node, subno to capture into
	backno   int // if backref node, subno it refers to
	min, max int // repetitions for iteration or backref
	child    *subre
	sibling  *subre // next child of same parent, if any
	begin    *state // outarcs from here...
	end      *state // ...ending in inarcs here
	cnfa     cnfa
}

// vars is the state of a compilation.
type vars struct {
	pat       []chr
	now       int // scan pointer into pat
	cflags    int
	lasttype  int // type of previous token
	nexttype  int // type of next token
	nextvalue chr // value (if any) of next token
	lexcon    int // lexical context type
	ctype     *Ctype

	nsubexp   int      // number of the last capturing parentheses
	subs      []*subre // subRE pointer vector
	nfa       *nfa
	cm        *colormap
	nlcolor   color  // color of newline
	wordchars *state // state in nfa holding word-char outarcs
	lacons    []*subre
	info      int

	spaceused int
	depth     float64
	ticks     int
	check     Interrupter
}

// The C code asks whether the stack is too deep. Its limit of 2MB is about this
// many levels of the functions that walk through an NFA; those that parse need
// more of it, 8000 to 10000 nested parentheses.
const (
	maxDepth  = 45000
	parseCost = 1.5
)

func (v *vars) enter() {
	if v.depth++; v.depth > maxDepth {
		fail(regETooBig)
	}
}

func (v *vars) leave() { v.depth-- }

func (v *vars) enterParse() {
	if v.depth += parseCost; v.depth > maxDepth {
		fail(regETooBig)
	}
}

func (v *vars) leaveParse() { v.depth -= parseCost }

func (v *vars) interrupt() {
	if v.ticks++; v.ticks&0xfff == 0 && v.check != nil {
		if err := v.check.Err(); err != nil {
			panic(interrupted{err})
		}
	}
}

// Compile compiles a pattern. check, which can be nil, is asked now and
// then; its error ends the compilation.
func Compile(pattern string, flags int, l *Ctype, check Interrupter) (re *Regex, err error) {
	defer recoverError(&err)
	if flags&Quote != 0 && flags&(Advanced|Expanded|Newline) != 0 ||
		flags&Extended == 0 && flags&advF != 0 {
		fail(regInvArg)
	}
	v := &vars{
		pat: []chr(pattern), cflags: flags, ctype: l, cm: newColormap(l),
		nlcolor: colorless, check: check, subs: make([]*subre, 1, 10),
	}
	v.nfa = v.newnfa(nil)

	// parsing
	v.lexstart() // also handles prefixes
	if v.cflags&Newline != 0 {
		// assign newline a unique color
		v.nlcolor = v.cm.subcolor('\n')
		v.nfa.okcolors()
	}
	tree := v.parse(tEOS, tPLAIN, v.nfa.init, v.nfa.final)

	// finish setup of nfa and its subre tree
	v.nfa.specialcolors()
	if v.cflags&NoSub != 0 {
		tree.removecaptures()
	}
	ntree := tree.numst(1)

	// build compacted NFAs for tree and lacons
	v.info |= v.nfatree(tree)
	for _, la := range v.lacons[min(1, len(v.lacons)):] {
		v.nfanode(la, la.latype&2 == 0)
	}

	// build compacted NFA for the search
	v.nfa.optimize()
	v.makesearch(v.nfa)
	re = &Regex{
		NSub: v.nsubexp, flags: v.cflags, info: v.info, tree: tree,
		search: v.nfa.compact(), ntree: ntree, cm: v.cm, lacons: v.lacons, ctype: l,
	}
	re.size = re.measure()
	re.lit = re.findprefix()
	return re, nil
}

// makesearch turns an NFA into a search NFA (implicit prepend of .*?). The NFA
// must have been optimize()d already.
func (v *vars) makesearch(nfa *nfa) {
	pre := nfa.pre

	// no loops are needed if it's anchored
	a := pre.outs
	for a != nil && (a.co == nfa.bos[0] || a.co == nfa.bos[1]) {
		a = a.outchain
	}
	if a != nil {
		// add implicit .* in front
		nfa.rainbow(tPLAIN, colorless, pre, pre)
		// and ^* and \A* too -- not always necessary, but harmless
		nfa.newarc(tPLAIN, nfa.bos[0], pre, pre)
		nfa.newarc(tPLAIN, nfa.bos[1], pre, pre)
		// The pattern is still MATCHALL if it was before, but the max match
		// length is now infinity.
		if nfa.flags&matchAll != 0 {
			nfa.maxmatchall = dupInf
		}
	}

	// A state that has an arc from pre and others from elsewhere must be split,
	// so that being in it by the first means that no progress was made: only
	// then the place where a match may begin is known.
	var slist *state
	for a := pre.outs; a != nil; a = a.outchain {
		s := a.to
		b := s.ins
		for b != nil && b.from == pre {
			b = b.inchain
		}
		if b != nil && s.tmp == nil {
			// Must split if not already in the list, since arcs from pre can be
			// several. The last state's tmp points to itself.
			s.tmp = s
			if slist != nil {
				s.tmp = slist
			}
			slist = s
		}
	}
	for s := slist; s != nil; {
		s2 := nfa.newstate()
		nfa.copyouts(s, s2)
		var b *arc
		for a := s.ins; a != nil; a = b {
			b = a.inchain
			if a.from != pre {
				nfa.cparc(a, a.from, s2)
				nfa.freearc(a)
			}
		}
		next := s.tmp
		if next == s {
			next = nil
		}
		s.tmp = nil // clean up while we're at it
		s = next
	}
}

func newSubre(op byte, flags int, begin, end *state) *subre {
	return &subre{op: op, flags: flags, latype: -1, min: 1, max: 1, begin: begin, end: end}
}

func (v *vars) emptyarc(x, y *state) { v.nfa.newarc(tEMPTY, 0, x, y) }

// parse parses an RE: a bunch of branches separated by '|'. stopper is ')' or
// tEOS, typ is tLACON inside of a lookaround constraint, else tPLAIN.
func (v *vars) parse(stopper, typ int, init, final *state) *subre {
	v.enterParse()
	defer v.leaveParse()
	branches := newSubre('|', longer, init, final)
	var last *subre
	for {
		// a branch
		left, right := v.nfa.newstate(), v.nfa.newstate()
		v.emptyarc(init, left)
		v.emptyarc(right, final)
		branch := v.parsebranch(stopper, typ, left, right)
		if last != nil {
			last.sibling = branch
		} else {
			branches.child = branch
		}
		branches.flags |= up(branches.flags | branch.flags)
		last = branch
		if !v.eat('|') {
			break
		}
	}
	if !v.see(stopper) {
		fail(regEParen)
	}

	// optimize out simple cases
	if last == branches.child { // only one branch
		return last
	}
	if !messy(branches.flags) { // no interesting innards
		branches.child = nil
		branches.op = '='
	}
	return branches
}

// parsebranch parses one branch of an RE. This mostly manages concatenation,
// working closely with parseqatom(). Concatenated things are bundled up as much
// as possible, with separate '.' nodes introduced only when necessary due to
// substructure.
func (v *vars) parsebranch(stopper, typ int, left, right *state) *subre {
	v.enterParse()
	defer v.leaveParse()
	lp := left
	seencontent := false
	t := newSubre('=', 0, left, right) // op '=' is tentative
	for !v.see('|') && !v.see(stopper) && !v.see(tEOS) {
		if seencontent { // implicit concat operator
			lp = v.nfa.newstate()
			v.nfa.moveins(right, lp)
		}
		seencontent = true
		// NB, recursion in parseqatom() may swallow rest of branch
		t = v.parseqatom(stopper, typ, lp, right, t)
	}
	if !seencontent { // empty branch
		v.emptyarc(left, right)
	}
	return t
}

// parseqatom parses one quantified atom or constraint of an RE. The bookkeeping
// near the end cooperates very closely with parsebranch(); in particular, it
// contains a recursion that can involve parsing the rest of the branch, making
// this function's name somewhat inaccurate.
//
// Usually, the return value is just "top", but in some cases where we have
// parsed the rest of the branch, we may deem "top" redundant and return a
// child.
func (v *vars) parseqatom(stopper, typ int, lp, rp *state, top *subre) *subre {
	v.enterParse()
	defer v.leaveParse()
	nfa := v.nfa
	var (
		atom     *subre
		capture  bool
		subno    int
		atomtype = v.nexttype
	)

	// an atom or constraint...
	switch atomtype {
	// first, constraints, which end by returning
	case '^':
		nfa.newarc('^', 1, lp, rp)
		if v.cflags&NLAnch != 0 {
			nfa.newarc(tBEHIND, v.nlcolor, lp, rp)
		}
		v.next()
		return top
	case '$':
		nfa.newarc('$', 1, lp, rp)
		if v.cflags&NLAnch != 0 {
			nfa.newarc(tAHEAD, v.nlcolor, lp, rp)
		}
		v.next()
		return top
	case tSBEGIN:
		nfa.newarc('^', 1, lp, rp) // BOL
		nfa.newarc('^', 0, lp, rp) // or BOS
		v.next()
		return top
	case tSEND:
		nfa.newarc('$', 1, lp, rp) // EOL
		nfa.newarc('$', 0, lp, rp) // or EOS
		v.next()
		return top
	case '<', '>', tWBDRY, tNWBDRY:
		v.wordchrs()
		boundary := func(behind, ahead func(int, *state, *state)) {
			s := nfa.newstate()
			behind(tBEHIND, lp, s)
			ahead(tAHEAD, s, rp)
		}
		switch atomtype {
		case '<':
			boundary(v.nonword, v.word)
		case '>':
			boundary(v.word, v.nonword)
		case tWBDRY:
			boundary(v.nonword, v.word)
			boundary(v.word, v.nonword)
		case tNWBDRY:
			boundary(v.word, v.word)
			boundary(v.nonword, v.nonword)
		}
		v.next()
		return top
	case tLACON: // lookaround constraint
		latype := int(v.nextvalue)
		v.next()
		s, s2 := nfa.newstate(), nfa.newstate()
		v.parse(')', tLACON, s, s2) // internal structure irrelevant
		v.next()
		v.processlacon(s, s2, latype, lp, rp)
		return top

	// then errors, to get them out of the way
	case '*', '+', '?', '{':
		fail(regBadRpt)
	default:
		fail(regAssert)

	// then plain characters, and minor variants on that theme
	case ')': // unbalanced paren
		if v.cflags&Advanced != Extended {
			fail(regEParen)
		}
		// legal in EREs due to specification botch
		v.onechr(v.nextvalue, lp, rp)
		nfa.okcolors()
		v.next()
	case tPLAIN:
		v.onechr(v.nextvalue, lp, rp)
		nfa.okcolors()
		v.next()
	case '[':
		if v.nextvalue == 1 {
			v.bracket(lp, rp)
		} else {
			v.cbracket(lp, rp)
		}
		v.next()
	case tCCLASSS:
		v.charclass(int(v.nextvalue), lp, rp)
		nfa.okcolors()
		v.next()
	case tCCLASSC:
		v.charclasscomplement(int(v.nextvalue), lp, rp)
		// charclasscomplement() did okcolors() internally
		v.next()
	case '.':
		but := colorless
		if v.cflags&NLStop != 0 {
			but = v.nlcolor
		}
		nfa.rainbow(tPLAIN, but, lp, rp)
		v.next()

	// and finally the ugly stuff
	case '(': // value flags as capturing or non
		capture = typ != tLACON && v.nextvalue != 0
		if capture {
			v.nsubexp++
			subno = v.nsubexp
			v.subs = append(v.subs, nil)
		} else {
			atomtype = tPLAIN // something that's not '('
		}
		v.next()
		// Make separate endpoint states to keep this sub-NFA distinct from what
		// surrounds it. We need to be sure that when we duplicate the sub-NFA
		// for a backref, we get the right states/arcs and no others.
		s, s2 := nfa.newstate(), nfa.newstate()
		// We may not need these arcs, but keep things connected for now.
		v.emptyarc(lp, s)
		v.emptyarc(s2, rp)
		atom = v.parse(')', typ, s, s2)
		v.next()
		if capture {
			if atom.capno != 0 { // generate no-op wrapper node
				atom = &subre{op: '(', flags: atom.flags | fcap, latype: -1, min: 1, max: 1, begin: s, end: s2, child: atom}
			}
			atom.flags |= fcap
			atom.capno = subno
			v.subs[subno] = atom
		}
		// postpone everything else pending possible {0}
	case tBACKREF: // the Feature From The Black Lagoon
		subno = int(v.nextvalue)
		if typ == tLACON || subno >= len(v.subs) || v.subs[subno] == nil {
			fail(regESubreg)
		}
		atom = newSubre('b', backr, lp, rp)
		atom.backno = subno
		v.subs[subno].flags |= bruse
		v.info |= uBackref
		v.emptyarc(lp, rp) // temporarily, so there's something
		v.next()
	}

	// ...and an atom may be followed by a quantifier
	m, n, qprefer := 1, 1, 0
	greedy := func() int {
		if v.nextvalue != 0 {
			return longer
		}
		return shorter
	}
	switch v.nexttype {
	case '*':
		m, n, qprefer = 0, dupInf, greedy()
		v.next()
	case '+':
		m, n, qprefer = 1, dupInf, greedy()
		v.next()
	case '?':
		m, n, qprefer = 0, 1, greedy()
		v.next()
	case '{':
		v.next()
		m = v.scannum()
		n = m
		if v.eat(',') {
			n = dupInf
			if v.see(tDIGIT) {
				n = v.scannum()
			}
			if m > n {
				fail(regBadBr)
			}
			// {m,n} exercises preference, even if it's {m,m}
			qprefer = greedy()
		} // else {m} passes operand's preference through
		if !v.see('}') { // catches errors too
			fail(regBadBr)
		}
		v.next()
	}

	// annoying special case: {0} or {0,0} cancels everything
	if m == 0 && n == 0 {
		// If we had capturing subexpression(s) within the atom, we don't want to
		// destroy them, because it's legal (if useless) to back-ref them later.
		// Hence, just unlink the atom from lp/rp and then ignore it.
		if atom != nil && atom.flags&fcap != 0 {
			nfa.delsub(lp, atom.begin)
			nfa.delsub(atom.end, rp)
		} else { // Otherwise, we can clean up any subre infrastructure we made
			nfa.delsub(lp, rp)
		}
		v.emptyarc(lp, rp)
		return top
	}

	// If not a messy case, avoid hard part. "top" represents only the branch so
	// far; its flags must stay without MESSY bits.
	f := top.flags | qprefer
	if atom != nil {
		f |= atom.flags
	}
	if atomtype != '(' && atomtype != tBACKREF && !messy(up(f)) {
		if !(m == 1 && n == 1) {
			v.repeat(lp, rp, m, n)
		}
		top.flags = f
		return top
	}

	// hard part: something messy. That is, capturing parens, back reference,
	// short/long clash, or an atom with substructure containing one of those.

	// now we'll need a subre for the contents even if they're boring
	if atom == nil {
		atom = newSubre('=', 0, lp, rp)
	}

	// Prepare a general-purpose state skeleton.
	//
	// In the no-backrefs case, we want this:
	//
	// [lp] ---> [s] ---prefix---> ---begin---atom---end---> ...rest... [rp]
	//
	// where prefix is some repetitions of atom, and "rest" is the remainder of
	// the branch. In the general case we need:
	//
	// [lp] ---> [s] ---iterator---> [s2] ---> ...rest... [rp]
	//
	// where the iterator wraps around [begin] ---atom---> [end].
	//
	// We make the s state here for both cases; s2 is made below if needed.
	if atom.begin == lp || atom.end == rp {
		// The atom's own states are the branch's: give it new ones.
		s, s2 := nfa.newstate(), nfa.newstate()
		nfa.moveouts(lp, s)
		nfa.moveins(rp, s2)
		atom.begin = s
		atom.end = s2
	} else {
		// The atom's OK, but we must temporarily disconnect it from lp and rp.
		nfa.delsub(lp, atom.begin)
		nfa.delsub(atom.end, rp)
	}

	s := nfa.newstate() // set up starting state
	v.emptyarc(lp, s)

	// break remaining subRE into x{...} and what follows
	t := newSubre('.', combineFlags(qprefer, atom.flags), lp, rp)
	t.child = atom
	atomp := &t.child // where to put a replacement of atom

	// Here we should recurse to fill t.child.sibling ... but we must postpone
	// that to the end.

	// Convert top node to a concatenation of the prefix (top.child, covering
	// whatever we parsed previously) and remaining (t). Note that the prefix
	// could be empty, in which case this concatenation node is unnecessary. To
	// keep things simple, we operate in a general way for now, and get rid of
	// unnecessary subres below.
	top.child = newSubre('=', top.flags, top.begin, lp)
	top.op = '.'
	top.child.sibling = t
	// top.flags will get updated later

	// If it's a backref, now is the time to replicate the subNFA.
	if atomtype == tBACKREF {
		nfa.delsub(atom.begin, atom.end)
		nfa.dupnfa(v.subs[subno].begin, v.subs[subno].end, atom.begin, atom.end)
		// The backref node's NFA should not enforce any constraints.
		nfa.removeconstraints(atom.begin, atom.end)
	}

	// It's quantifier time.
	var s2 *state // the end of the iterated atom
	switch {
	case atomtype == tBACKREF:
		// Special case: iteration on a backref needs no '*' node: "b" does it.
		v.emptyarc(s, atom.begin) // empty prefix
		v.repeat(atom.begin, atom.end, m, n)
		atom.min, atom.max = m, n
		atom.flags |= combineFlags(qprefer, atom.flags)
		// rest of branch can be strung starting from atom.end
		s2 = atom.end
	case m == 1 && n == 1 &&
		(qprefer == 0 || atom.flags&(longer|shorter|mixed) == 0 || qprefer == atom.flags&(longer|shorter|mixed)):
		// No/vacuous quantifier: done. If the quantifier would change the
		// preference, a node of its own is needed after all.
		v.emptyarc(s, atom.begin) // empty prefix
		s2 = atom.end
	case atom.flags&(fcap|backr) == 0:
		// If there are no captures nor backrefs in the atom being repeated, we
		// don't really care where the submatches of the iteration are, so we
		// don't need an iteration node. Make a plain DFA node instead.
		v.emptyarc(s, atom.begin) // empty prefix
		v.repeat(atom.begin, atom.end, m, n)
		t = newSubre('=', combineFlags(qprefer, atom.flags), atom.begin, atom.end)
		*atomp = t
		s2 = t.end
	case m > 0 && atom.flags&backr == 0:
		// If there's no backrefs involved, we can turn x{m,n} into
		// x{m-1,n-1}x, with capturing parens in only the second x. This is
		// valid because we only care about capturing matches from the final
		// iteration of the quantifier. It's a win because we can implement the
		// backref-free left side as a plain DFA node.
		nfa.dupnfa(atom.begin, atom.end, s, atom.begin)
		rest := n - 1
		if n == dupInf {
			rest = n
		}
		v.repeat(s, atom.begin, m-1, rest)
		f = combineFlags(qprefer, atom.flags)
		t = newSubre('.', f, s, atom.end) // prefix and atom
		t.child = newSubre('=', pref(f), s, atom.begin)
		t.child.sibling = atom
		*atomp = t
		// rest of branch can be strung starting from atom.end
		s2 = atom.end
	default:
		// general case: need an iteration node
		s2 = nfa.newstate()
		nfa.moveouts(atom.end, s2)
		nfa.dupnfa(atom.begin, atom.end, s, s2)
		v.repeat(s, s2, m, n)
		t = newSubre('*', combineFlags(qprefer, atom.flags), s, s2)
		t.min, t.max = m, n
		t.child = atom
		*atomp = t
		// rest of branch is to be strung from iteration's end state
	}

	// and finally, look after that postponed recursion
	t = top.child.sibling
	if !(v.see('|') || v.see(stopper) || v.see(tEOS)) {
		// parse all the rest of the branch, and insert in t.child.sibling
		t.child.sibling = v.parsebranch(stopper, typ, s2, rp)

		// Here's the promised update of the flags
		t.flags |= combineFlags(t.flags, t.child.sibling.flags)
		top.flags |= combineFlags(top.flags, t.flags)

		// If top's prefix is empty, the concatenation top is not needed, and
		// likewise t if its two children need not be told apart.
		if top.child.begin == top.child.end {
			top.child = t.child
		} else if t.child.op == '=' && t.child.sibling.op == '=' &&
			!messy(up(t.child.flags|t.child.sibling.flags)) {
			t.op = '='
			t.flags = combineFlags(t.child.flags, t.child.sibling.flags)
			t.child = nil
		}
		return top
	}

	// There's nothing left in the branch, so we don't need the second
	// concatenation node 't'. Just link s2 straight to rp.
	v.emptyarc(s2, rp)
	top.child.sibling = t.child
	top.flags |= combineFlags(top.flags, top.child.sibling.flags)
	// Again, it could be that top.child is vacuous (if the messy atom was in
	// fact the only thing in the branch).
	if top.child.begin == top.child.end {
		return top.child.sibling
	}
	return top
}

// nonword generates arcs for non-word-character ahead or behind.
func (v *vars) nonword(dir int, lp, rp *state) {
	anchor := int('^')
	if dir == tAHEAD {
		anchor = '$'
	}
	v.nfa.newarc(anchor, 1, lp, rp)
	v.nfa.newarc(anchor, 0, lp, rp)
	v.nfa.colorcomplement(dir, v.wordchars, lp, rp)
	// (no need for special attention to \n)
}

// word generates arcs for word character ahead or behind.
func (v *vars) word(dir int, lp, rp *state) { v.nfa.cloneouts(v.wordchars, lp, rp, dir) }

func (v *vars) charclass(cls int, lp, rp *state) {
	v.subcolorcvec(v.cclasscvec(cls, v.cflags&ICase != 0), lp, rp)
}

// charclasscomplement generates arcs for a complemented character class.
func (v *vars) charclasscomplement(cls int, lp, rp *state) {
	// make dummy state to hang temporary arcs on
	cstate := v.nfa.newstate()
	v.charclass(cls, cstate, cstate)
	v.nfa.okcolors()
	v.nfa.colorcomplement(tPLAIN, cstate, lp, rp)
	v.nfa.dropstate(cstate)
}

func (v *vars) scannum() int {
	n := 0
	for v.see(tDIGIT) && n < dupMax {
		n = n*10 + int(v.nextvalue)
		v.next()
	}
	if v.see(tDIGIT) || n > dupMax {
		fail(regBadBr)
	}
	return n
}

// repeat replicates the sub-NFA between lp and rp for quantifiers. The general
// approach is to divide up the possibilities into some simple cases, and then
// work recursively.
func (v *vars) repeat(lp, rp *state, m, n int) {
	v.enter()
	defer v.leave()
	nfa := v.nfa
	switch {
	case n == 0: // empty string
		nfa.delsub(lp, rp)
		v.emptyarc(lp, rp)
	case m == 0 && n == 1: // do as x|
		v.emptyarc(lp, rp)
	case m == 0 && n < dupInf: // do as x{1,n}|
		v.repeat(lp, rp, 1, n)
		v.emptyarc(lp, rp)
	case m == 0: // loop x around
		s := nfa.newstate()
		nfa.moveouts(lp, s)
		nfa.moveins(rp, s)
		v.emptyarc(lp, s)
		v.emptyarc(s, rp)
	case m == 1 && n == 1: // no action required
	case m == 1 && n < dupInf: // do as x{0,n-1}x = (x{1,n-1}|)x
		s := nfa.newstate()
		nfa.moveouts(lp, s)
		nfa.dupnfa(s, rp, lp, s)
		v.repeat(lp, s, 1, n-1)
		v.emptyarc(lp, s)
	case m == 1: // add loopback arc
		s, s2 := nfa.newstate(), nfa.newstate()
		nfa.moveouts(lp, s)
		nfa.moveins(rp, s2)
		v.emptyarc(lp, s)
		v.emptyarc(s2, rp)
		v.emptyarc(s2, s)
	default: // do as x{m-1,n-1}x
		s := nfa.newstate()
		nfa.moveouts(lp, s)
		nfa.dupnfa(s, rp, lp, s)
		if n < dupInf {
			n--
		}
		v.repeat(lp, s, m-1, n)
	}
}

// bracket handles non-complemented bracket expression. Also called from
// cbracket for complemented bracket expressions.
func (v *vars) bracket(lp, rp *state) {
	// We can't process complemented char classes (e.g. \W) immediately while
	// scanning the bracket expression, else color bookkeeping gets confused.
	// Instead, remember whether we saw any in have, and process them at the end.
	var have [numCClasses]bool
	v.next()
	for !v.see(']') {
		v.brackpart(lp, rp, &have)
	}
	v.nfa.okcolors()
	any := false
	for i, h := range have {
		if h {
			v.charclasscomplement(i, lp, rp)
			any = true
		}
	}
	// With complemented classes the bracket may cover everything, which has a
	// simpler arc.
	if any {
		v.optimizebracket(lp, rp)
	}
}

// cbracket handles complemented bracket expression. We do it by calling
// bracket() with dummy endpoints, and then complementing the result.
func (v *vars) cbracket(lp, rp *state) {
	left, right := v.nfa.newstate(), v.nfa.newstate()
	v.bracket(left, right)
	if v.cflags&NLStop != 0 {
		v.nfa.newarc(tPLAIN, v.nlcolor, left, right)
	}
	// Easy part of complementing, and all there is to do since the MCCE code was
	// removed.
	v.nfa.colorcomplement(tPLAIN, left, lp, rp)
	v.nfa.dropstate(left)
	v.nfa.freestate(right)
}

// brackpart handles one item (or range) within a bracket expression.
func (v *vars) brackpart(lp, rp *state, have *[numCClasses]bool) {
	var startc, endc chr
	icase := v.cflags&ICase != 0

	// parse something, get rid of special cases, take shortcuts
	switch v.nexttype {
	case tRANGE: // a-b-c or other botch
		fail(regERange)
	case tPLAIN:
		startc = v.nextvalue
		v.next()
		// shortcut for ordinary chr (not range)
		if !v.see(tRANGE) {
			v.onechr(startc, lp, rp)
			return
		}
	case tCOLLEL:
		startc = v.element(v.scanplain(regECollate))
	case tECLASS:
		startc = v.element(v.scanplain(regECollate))
		v.subcolorcvec(v.eclass(startc, icase), lp, rp)
		return
	case tCCLASS:
		v.charclass(v.lookupcclass(v.scanplain(regECtype)), lp, rp)
		return
	case tCCLASSS:
		v.charclass(int(v.nextvalue), lp, rp)
		v.next()
		return
	case tCCLASSC:
		// we cannot call charclasscomplement() immediately
		have[v.nextvalue] = true
		v.next()
		return
	default:
		fail(regAssert)
	}

	endc = startc
	if v.see(tRANGE) {
		v.next()
		switch v.nexttype {
		case tPLAIN, tRANGE:
			endc = v.nextvalue
			v.next()
		case tCOLLEL:
			endc = v.element(v.scanplain(regECollate))
		default:
			fail(regERange)
		}
	}
	v.subcolorcvec(v.chrrange(startc, endc, icase), lp, rp)
}

// scanplain scans PLAIN contents of [. etc. It leaves the lexer past the
// closing token; an empty name is the error given.
func (v *vars) scanplain(empty errCode) []chr {
	start := v.now
	v.next()
	end := start
	for v.see(tPLAIN) {
		end = v.now
		v.next()
	}
	v.next()
	if start == end {
		fail(empty)
	}
	return v.pat[start:end]
}

// onechr fills in arcs for a plain character, and possible case complements.
func (v *vars) onechr(c chr, lp, rp *state) {
	if v.cflags&ICase == 0 {
		v.subcoloronechr(c, func(co color) { v.nfa.newarc(tPLAIN, co, lp, rp) })
		return
	}
	// rats, need general case anyway...
	v.subcolorcvec(v.allcases(c), lp, rp)
}

// optimizebracket sees if bracket expression can be converted to RAINBOW.
func (v *vars) optimizebracket(lp, rp *state) {
	// Scan lp's out-arcs and transiently mark the mentioned colors. We expect
	// that all of lp's out-arcs are plain, non-RAINBOW arcs to rp.
	cds := v.cm.cd
	for a := lp.outs; a != nil; a = a.outchain {
		cds[a.co].flags |= colMark
	}
	// Scan colors, clear transient marks, check for unmarked live colors.
	israinbow := true
	for i := range cds {
		cd := &cds[i]
		if cd.flags&colMark != 0 {
			cd.flags &^= colMark
		} else if cd.flags&(freeCol|pseudo) == 0 {
			israinbow = false
		}
	}
	if !israinbow {
		return
	}
	for lp.outs != nil {
		v.nfa.freearc(lp.outs)
	}
	v.nfa.newarc(tPLAIN, rainbowCo, lp, rp)
}

// wordchrs sets up word-chr list for word-boundary stuff, if needed. The list
// is kept as a bunch of circular arcs on an otherwise-unused state.
func (v *vars) wordchrs() {
	if v.wordchars != nil {
		return
	}
	cstate := v.nfa.newstate()
	v.charclass(ccWord, cstate, cstate)
	v.nfa.okcolors()
	v.wordchars = cstate
}

// processlacon generates the NFA representation of a lookaround constraint. In
// the general case, we record the constraint in v.lacons and make a LACON arc.
// Constraints on a single character are AHEAD and BEHIND arcs, which are far
// cheaper.
func (v *vars) processlacon(begin, end *state, latype int, lp, rp *state) {
	nfa := v.nfa
	if s1 := singleColorTransition(begin, end); s1 != nil {
		dir, anchor := int(tBEHIND), int('^')
		if latype&2 != 0 {
			dir, anchor = tAHEAD, '$'
		}
		if latype&1 != 0 {
			nfa.cloneouts(s1, lp, rp, dir)
			return
		}
		nfa.colorcomplement(dir, s1, lp, rp)
		nfa.newarc(anchor, 1, lp, rp)
		nfa.newarc(anchor, 0, lp, rp)
		return
	}
	if len(v.lacons) == 0 {
		v.lacons = append(v.lacons, nil) // skip 0th
	}
	n := len(v.lacons)
	if n > maxColor {
		fail(regEColors)
	}
	v.lacons = append(v.lacons, &subre{latype: latype, begin: begin, end: end})
	nfa.newarc(tLACON, color(n), lp, rp)
}

// removecaptures removes unnecessary capture subexpressions: all that are not
// referenced by a backref. This might enable plain DFA nodes.
func (t *subre) removecaptures() {
	if t.flags&bruse == 0 {
		t.capno = 0
		t.flags &^= fcap
	}
	for t2 := t.child; t2 != nil; t2 = t2.sibling {
		t2.removecaptures()
		// Propagate child CAP flag back up, if it's still set
		if t2.flags&fcap != 0 {
			t.flags |= fcap
		}
	}
	// If t now contains neither captures nor backrefs, there's no longer any
	// need to care where its sub-match boundaries are, so we can reduce it to a
	// simple DFA node.
	if t.flags&(fcap|backr) == 0 {
		t.child = nil
		t.op = '='
		t.flags &^= mixed
	}
}

// numst numbers tree nodes (assigning "id" indexes).
func (t *subre) numst(start int) int {
	t.id = start
	i := start + 1
	for t2 := t.child; t2 != nil; t2 = t2.sibling {
		i = t2.numst(i)
	}
	return i
}

// nfatree turns a subRE tree into a tree of compacted NFAs; it returns the facts
// about the root.
func (v *vars) nfatree(t *subre) int {
	for t2 := t.child; t2 != nil; t2 = t2.sibling {
		v.nfatree(t2)
	}
	return v.nfanode(t, false)
}

// nfanode does one NFA for nfatree or lacons.
func (v *vars) nfanode(t *subre, converttosearch bool) int {
	nfa := v.newnfa(v.nfa)
	nfa.dupnfa(t.begin, t.end, nfa.init, nfa.final)
	nfa.flags = v.nfa.flags
	nfa.specialcolors()
	info := nfa.optimize()
	if converttosearch {
		v.makesearch(nfa)
	}
	t.cnfa = nfa.compact()
	nfa.free()
	t.begin, t.end = nil, nil // the states are of no use any more
	return info
}
