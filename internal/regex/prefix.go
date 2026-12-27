package regex

// literal is what is known of the text of a match without running a DFA.
type literal struct {
	s        string // every match begins with this
	anchored bool   // and only at the beginning of the text
	closed   bool   // and nothing follows: the text ends there
	open     bool   // and that suffices: whatever follows, there is a match
}

// findprefix extracts a common prefix of all matches (regprefix.c). The C
// function considers anchored expressions only; for the others, the literal
// serves to skip what is before it.
func (re *Regex) findprefix() (lit literal) {
	if re.info&uImpossible != 0 {
		return
	}
	// This implementation considers only the NFA for the topmost regex tree
	// node. It takes a back reference for a repetition of the pattern, thus a
	// match may still fail.
	c := &re.tree.cnfa
	if c.flags&matchAll != 0 { // matchall NFAs never have a fixed prefix
		return
	}
	isBos := func(co color) bool { return co == c.bos[0] || co == c.bos[1] }
	isEos := func(co color) bool { return co == c.eos[0] || co == c.eos[1] }

	// The "pre" state must have only BOS/BOL outarcs, else pattern isn't
	// anchored left. Also, if we have both BOS and BOL, they must go to the
	// same next state. An expression without constraints at the beginning has
	// a RAINBOW arc as well.
	next := int32(-1)
	lit.anchored = true
	for _, ca := range c.states[c.pre] {
		if ca.co == rainbowCo {
			lit.anchored = false
		} else if !isBos(ca.co) {
			return literal{}
		}
		if next != -1 && next != ca.to {
			return literal{}
		}
		next = ca.to
	}
	if next == -1 {
		return literal{}
	}

	// Scan through successive states, stopping as soon as we find one with more
	// than one acceptable transition character (either multiple colors on
	// out-arcs, or a color with more than one member chr).
	var chars []chr
	st := next
	for {
		st = next
		next = -1
		co := colorless
		for _, ca := range c.states[st] {
			// We can ignore BOS/BOL arcs
			if isBos(ca.co) {
				continue
			}
			// ... but EOS/EOL arcs terminate the search, as do RAINBOW arcs and
			// LACONs
			if isEos(ca.co) || ca.co == rainbowCo || int(ca.co) >= c.ncolors {
				co = colorless
				break
			}
			if co == colorless { // First plain outarc
				co = ca.co
				next = ca.to
			} else if co == ca.co { // Another plain outarc for same color
				next = -1
			} else { // More than one plain outarc color terminates the search
				co = colorless
				break
			}
		}
		if co == colorless { // Done if we didn't find exactly one color on plain outarcs
			break
		}
		// The color must be a singleton, of the low map: there is no reverse
		// mapping of the high one.
		cd := &re.cm.cd[co]
		if cd.nschrs != 1 || cd.nuchrs != 0 || re.cm.getcolor(cd.firstchr) != co {
			break
		}
		chars = append(chars, cd.firstchr)
		// Advance to next state, but only if we have a unique next state
		if next == -1 {
			break
		}
	}

	// If we ended at a state that only has EOS/EOL outarcs leading to the "post"
	// state, then we have an exact-match string. Note this is true even if the
	// string is of zero length.
	next = -1
	for _, ca := range c.states[st] {
		if !isEos(ca.co) || next != -1 && next != ca.to {
			next = -1
			break
		}
		next = ca.to
	}
	lit.s = string(chars)
	lit.closed = next == c.post

	any, end := false, false
	for _, ca := range c.states[st] {
		any = any || ca.co == rainbowCo && ca.to == c.post
		end = end || ca.co == c.eos[1] && ca.to == c.post
	}
	lit.open = any && end && re.info&uBackref == 0
	return lit
}

// Prefix is pg_regprefix: what every match begins with, exact if it is all of the
// text that matches.
func (re *Regex) Prefix() (s string, exact bool) {
	if !re.lit.anchored {
		return "", false
	}
	return re.lit.s, re.lit.closed
}
