package rexpr

// Operator and function resolution, after parse_oper.c, parse_func.c and
// namespace.c. Function names follow the C ones.

import "slices"

type candidate struct {
	oid      uint32
	args     []uint32
	pathpos  int
	nvargs   int // arguments collected into a VARIADIC array, 0 = none
	ndefault int
}

// operators returns the visible operators named name, those of an earlier
// schema hiding later ones with the same operands (OpernameGetCandidates).
func (c *Catalog) operators(name string, kind byte) []candidate {
	var out []candidate
	add := func(o *OperInfo) {
		pos := c.schemaPosition(o.Schema)
		if o.Kind != kind || pos < 0 {
			return
		}
		for i := range out {
			if out[i].args[0] == o.Left && out[i].args[1] == o.Right {
				if pos < out[i].pathpos {
					out[i].oid, out[i].pathpos = o.OID, pos
				}
				return
			}
		}
		out = append(out, candidate{oid: o.OID, args: []uint32{o.Left, o.Right}, pathpos: pos})
	}
	for _, o := range c.operByName[name] {
		add(o)
	}
	if c.mem != nil {
		for _, u := range c.mem.UserOperatorsByName(name, c.db) {
			if c.schemaPosition(c.schemaName(u.NamespaceOID)) < 0 {
				continue
			}
			o := c.userOper(u)
			if o == nil {
				fail("a user operator of this name cannot be identified")
			}
			add(o)
		}
	}
	return out
}

func exactOper(cands []candidate, left, right uint32) uint32 {
	for _, cd := range cands {
		if cd.args[0] == left && cd.args[1] == right {
			return cd.oid
		}
	}
	return 0
}

// oper is oper(): the binary operator for the operand types.
func (c *Catalog) oper(name string, left, right uint32) *OperInfo {
	cands := c.operators(name, 'b')
	l, r, wasUnknown := left, right, false
	if l == unknownOID {
		l, wasUnknown = r, true
	} else if r == unknownOID {
		r, wasUnknown = l, true
	}
	oid := exactOper(cands, l, r)
	if oid == 0 && wasUnknown {
		if base := c.getBaseType(l); base != l {
			oid = exactOper(cands, base, base)
		}
	}
	if oid == 0 {
		oid = c.selectCandidate([]uint32{left, right}, cands)
	}
	o := c.Oper(oid)
	if o == nil || o.Code == 0 {
		fail("no operator " + name)
	}
	return o
}

// leftOper is left_oper(): the prefix operator for the operand type.
func (c *Catalog) leftOper(name string, arg uint32) *OperInfo {
	cands := c.operators(name, 'l')
	oid := exactOper(cands, 0, arg)
	if oid == 0 {
		for i := range cands {
			cands[i].args = cands[i].args[1:]
		}
		oid = c.selectCandidate([]uint32{arg}, cands)
	}
	o := c.Oper(oid)
	if o == nil || o.Code == 0 {
		fail("no prefix operator " + name)
	}
	return o
}

// selectCandidate is func_match_argtypes followed by func_select_candidate; 0
// when no candidate, or more than one, fits best.
func (c *Catalog) selectCandidate(input []uint32, cands []candidate) uint32 {
	var match []candidate
	for _, cd := range cands {
		if c.canCoerceType(input, cd.args[:len(input)], coerceImplicit) {
			match = append(match, cd)
		}
	}
	if len(match) == 0 {
		return 0
	}
	if len(match) > 1 {
		if match = c.funcSelectCandidate(input, match); match == nil {
			return 0
		}
	}
	return match[0].oid
}

// funcSelectCandidate is func_select_candidate; nil when none is best.
func (c *Catalog) funcSelectCandidate(input []uint32, cands []candidate) []candidate {
	n := len(input)
	base := make([]uint32, n)
	unknowns := 0
	for i, t := range input {
		if t == unknownOID {
			base[i] = unknownOID
			unknowns++
		} else {
			base[i] = c.getBaseType(t)
		}
	}
	// best keeps the candidates with the most matching arguments.
	best := func(matches func(i int, t uint32) bool) {
		var keep []candidate
		most := 0
		for _, cd := range cands {
			m := 0
			for i := range base {
				if base[i] != unknownOID && matches(i, cd.args[i]) {
					m++
				}
			}
			if m > most || keep == nil {
				most, keep = m, []candidate{cd}
			} else if m == most {
				keep = append(keep, cd)
			}
		}
		cands = keep
	}
	best(func(i int, t uint32) bool { return t == base[i] })
	if len(cands) == 1 {
		return cands
	}
	slot := make([]byte, n)
	for i, t := range base {
		slot[i], _ = c.category(t)
	}
	best(func(i int, t uint32) bool { return t == base[i] || c.isPreferred(slot[i], t) })
	if len(cands) == 1 {
		return cands
	}
	if unknowns == 0 {
		return nil
	}

	slotPreferred := make([]bool, n)
	resolved := false
	for i := range base {
		if base[i] != unknownOID {
			continue
		}
		resolved = true
		slot[i] = 0
		conflict := false
		for _, cd := range cands {
			cat, pref := c.category(cd.args[i])
			switch {
			case slot[i] == 0:
				slot[i], slotPreferred[i] = cat, pref
			case cat == slot[i]:
				slotPreferred[i] = slotPreferred[i] || pref
			case cat == 'S':
				slot[i], slotPreferred[i] = cat, pref
			default:
				conflict = true
			}
		}
		if conflict && slot[i] != 'S' {
			resolved = false
			break
		}
	}
	if resolved {
		var keep []candidate
		for _, cd := range cands {
			ok := true
			for i := range base {
				if base[i] != unknownOID {
					continue
				}
				cat, pref := c.category(cd.args[i])
				if cat != slot[i] || slotPreferred[i] && !pref {
					ok = false
					break
				}
			}
			if ok {
				keep = append(keep, cd)
			}
		}
		if len(keep) > 0 {
			cands = keep
		}
		if len(keep) == 1 {
			return keep
		}
	}

	if unknowns < n {
		known := uint32(unknownOID)
		for _, t := range base {
			if t == unknownOID {
				continue
			}
			if known == unknownOID {
				known = t
			} else if known != t {
				known = unknownOID
				break
			}
		}
		if known != unknownOID {
			for i := range base {
				base[i] = known
			}
			var keep []candidate
			for _, cd := range cands {
				if c.canCoerceType(base, cd.args[:n], coerceImplicit) {
					keep = append(keep, cd)
				}
			}
			if len(keep) == 1 {
				return keep
			}
		}
	}
	return nil
}

// functions is FuncnameGetCandidates for a call with positional arguments. An
// empty schema searches the path.
func (c *Catalog) functions(schema, name string, nargs int, expandVariadic bool) []candidate {
	var out []candidate
	add := func(p *ProcInfo) {
		pos := 0
		if schema != "" {
			have := p.Schema
			if have == "" {
				have = "pg_catalog"
			}
			if have != schema {
				return
			}
		} else if pos = c.schemaPosition(p.Schema); pos < 0 {
			return
		}
		want := len(p.ArgTypes)
		variadic := want <= nargs && expandVariadic && p.Variadic != 0
		cd := candidate{oid: p.OID, args: slices.Clone(p.ArgTypes), pathpos: pos}
		if want > nargs {
			if nargs+p.Defaults < want {
				return
			}
			cd.ndefault = want - nargs
		} else if want != nargs && !variadic {
			return
		}
		if variadic {
			cd.nvargs = nargs - want + 1
			cd.args = cd.args[:want-1]
			for len(cd.args) < nargs {
				cd.args = append(cd.args, p.Variadic)
			}
		}
		for i := range out {
			prev := &out[i]
			if len(prev.args)-prev.ndefault != len(cd.args)-cd.ndefault || !slices.Equal(prev.args[:nargs], cd.args[:nargs]) {
				continue
			}
			prefer := cd.pathpos - prev.pathpos
			if prefer == 0 {
				if cd.nvargs > 0 && prev.nvargs == 0 {
					prefer = 1
				} else if cd.nvargs == 0 && prev.nvargs > 0 {
					prefer = -1
				}
			}
			switch {
			case prefer < 0:
				*prev = cd
			case prefer == 0:
				prev.oid = 0 // ambiguous
			}
			return
		}
		out = append(out, cd)
	}
	for _, p := range c.procByName[name] {
		add(p)
	}
	for _, r := range c.userRoutines(name) {
		s := r.Schema
		if s == "" {
			s = "public"
		}
		if schema != "" && s != schema || schema == "" && c.schemaPosition(s) < 0 {
			continue
		}
		p := c.routine(r)
		if p == nil {
			fail("a user function of this name cannot be identified")
		}
		add(p)
	}
	if c.mem != nil {
		if a, ok := c.mem.LookupUserAggregateByName(name); ok && a != nil {
			s := c.schemaName(a.NamespaceOID)
			if schema != "" && s == schema || schema == "" && c.schemaPosition(s) >= 0 {
				p := c.userAggregate(a)
				if p == nil {
					fail("a user aggregate of this name cannot be identified")
				}
				add(p)
			}
		}
	}
	return out
}
