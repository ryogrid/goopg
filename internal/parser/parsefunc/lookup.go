package parsefunc

// Operator and function resolution, after parse_oper.c, parse_func.c and
// namespace.c. Function names follow the C ones.

import "slices"

// Candidate is a function or operator that might be meant (FuncCandidateList).
type Candidate struct {
	OID      uint32 // 0 = ambiguous: two that nothing tells apart
	Args     []uint32
	NVArgs   int // arguments collected into a VARIADIC array, 0 = none
	NDefault int // trailing arguments taken from defaults
	pathpos  int
}

// operators returns the visible operators named name, those of an earlier
// schema hiding later ones with the same operands (OpernameGetCandidates).
func (c *Catalog) operators(name string, kind byte) []Candidate {
	var out []Candidate
	add := func(o *OperInfo) {
		pos := c.schemaPosition(o.Schema)
		if o.Kind != kind || pos < 0 {
			return
		}
		for i := range out {
			if out[i].Args[0] == o.Left && out[i].Args[1] == o.Right {
				if pos < out[i].pathpos {
					out[i].OID, out[i].pathpos = o.OID, pos
				}
				return
			}
		}
		out = append(out, Candidate{OID: o.OID, Args: []uint32{o.Left, o.Right}, pathpos: pos})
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
				Fail("a user operator of this name cannot be identified")
			}
			add(o)
		}
	}
	return out
}

func exactOper(cands []Candidate, left, right uint32) uint32 {
	for _, cd := range cands {
		if cd.Args[0] == left && cd.Args[1] == right {
			return cd.OID
		}
	}
	return 0
}

// FuncSelectCandidate is func_select_candidate; nil when none is best.
func (c *Catalog) FuncSelectCandidate(input []uint32, cands []Candidate) []Candidate {
	n := len(input)
	base := make([]uint32, n)
	unknowns := 0
	for i, t := range input {
		if t == UnknownOID {
			base[i] = UnknownOID
			unknowns++
		} else {
			base[i] = c.GetBaseType(t)
		}
	}
	// best keeps the candidates with the most matching arguments.
	best := func(matches func(i int, t uint32) bool) {
		var keep []Candidate
		most := 0
		for _, cd := range cands {
			m := 0
			for i := range base {
				if base[i] != UnknownOID && matches(i, cd.Args[i]) {
					m++
				}
			}
			if m > most || keep == nil {
				most, keep = m, []Candidate{cd}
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
		slot[i], _ = c.Category(t)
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
		if base[i] != UnknownOID {
			continue
		}
		resolved = true
		slot[i] = 0
		conflict := false
		for _, cd := range cands {
			cat, pref := c.Category(cd.Args[i])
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
		var keep []Candidate
		for _, cd := range cands {
			ok := true
			for i := range base {
				if base[i] != UnknownOID {
					continue
				}
				cat, pref := c.Category(cd.Args[i])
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
		known := uint32(UnknownOID)
		for _, t := range base {
			if t == UnknownOID {
				continue
			}
			if known == UnknownOID {
				known = t
			} else if known != t {
				known = UnknownOID
				break
			}
		}
		if known != UnknownOID {
			for i := range base {
				base[i] = known
			}
			var keep []Candidate
			for _, cd := range cands {
				if c.CanCoerceType(base, cd.Args[:n], CoerceImplicit) {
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

// Functions is FuncnameGetCandidates for a call with positional arguments. An
// empty schema searches the path.
func (c *Catalog) Functions(schema, name string, nargs int, expandVariadic bool) []Candidate {
	var out []Candidate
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
		cd := Candidate{OID: p.OID, Args: slices.Clone(p.ArgTypes), pathpos: pos}
		if want > nargs {
			if nargs+p.Defaults < want {
				return
			}
			cd.NDefault = want - nargs
		} else if want != nargs && !variadic {
			return
		}
		if variadic {
			cd.NVArgs = nargs - want + 1
			cd.Args = cd.Args[:want-1]
			for len(cd.Args) < nargs {
				cd.Args = append(cd.Args, p.Variadic)
			}
		}
		for i := range out {
			prev := &out[i]
			if len(prev.Args)-prev.NDefault != len(cd.Args)-cd.NDefault || !slices.Equal(prev.Args[:nargs], cd.Args[:nargs]) {
				continue
			}
			prefer := cd.pathpos - prev.pathpos
			if prefer == 0 {
				if cd.NVArgs > 0 && prev.NVArgs == 0 {
					prefer = 1
				} else if cd.NVArgs == 0 && prev.NVArgs > 0 {
					prefer = -1
				}
			}
			switch {
			case prefer < 0:
				*prev = cd
			case prefer == 0:
				prev.OID = 0 // ambiguous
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
			Fail("a user function of this name cannot be identified")
		}
		add(p)
	}
	if c.mem != nil {
		if a, ok := c.mem.LookupUserAggregateByName(name); ok && a != nil {
			s := c.schemaName(a.NamespaceOID)
			if schema != "" && s == schema || schema == "" && c.schemaPosition(s) >= 0 {
				p := c.userAggregate(a)
				if p == nil {
					Fail("a user aggregate of this name cannot be identified")
				}
				add(p)
			}
		}
	}
	return out
}
