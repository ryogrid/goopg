package parsefunc

// Operator and function resolution, after parse_oper.c, parse_func.c and
// namespace.c. Function names follow the C ones.

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Candidate is a function or operator that might be meant (FuncCandidateList).
type Candidate struct {
	OID      uint32 // 0 = ambiguous: two that nothing tells apart
	Args     []uint32
	NVArgs   int // arguments collected into a VARIADIC array, 0 = none
	NDefault int // trailing arguments taken from defaults
	// Params is the parameter each argument belongs to if the call names some
	// (argnumbers), else nil.
	Params  []int
	pathpos int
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

// builtinOper is OpernameGetOprid if no user operator has the name. It is what most
// operators of a statement need, without the list of candidates.
func (c *Catalog) builtinOper(name string, left, right uint32) uint32 {
	// binary_oper_exact: an unknown argument has the type of the other.
	if left == UnknownOID {
		left = right
	} else if right == UnknownOID {
		right = left
	}
	if left == UnknownOID {
		return 0
	}
	for _, o := range c.operByName[name] {
		if o.Left == left && o.Right == right && o.Kind == 'b' {
			if c.schemaPosition(o.Schema) < 0 || c.mem != nil && len(c.mem.UserOperatorsByName(name, c.db)) > 0 {
				return 0
			}
			return o.OID
		}
	}
	return 0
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

// FuncName is the part of a call that says which functions it may mean.
type FuncName struct {
	Schema, Name string
	NArgs        int
	ArgNames     []string // of the last arguments (fargnames)
	Variadic     bool     // the last argument is marked VARIADIC
	Call         bool     // CALL gives an argument for each OUT parameter too
}

// functions is FuncnameGetCandidates.
func (c *Catalog) functions(f FuncName) []Candidate {
	var out []Candidate
	f.Schema = c.realSchema(f.Schema)
	add := func(p *ProcInfo) {
		pos := 0
		if f.Schema == "" {
			if pos = c.schemaPosition(p.Schema); pos < 0 {
				pos = len(c.path) + 1 // see userRoutines
			}
		} else if catalog.IsStoredName(f.Schema) {
			if oid, _ := catalog.StoredOID(f.Schema); oid != p.OID {
				return
			}
		} else if have := p.Schema; have != f.Schema && !(have == "" && f.Schema == "pg_catalog") {
			return
		}
		cd, ok := f.candidate(p)
		if !ok {
			return
		}
		cd.pathpos = pos
		same := len(cd.Args) - cd.NDefault
		for i := range out {
			prev := &out[i]
			if len(prev.Args)-prev.NDefault != same || !slices.Equal(prev.Args[:same], cd.Args[:same]) {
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
	for _, p := range c.procByName[f.Name] {
		add(p)
	}
	for _, r := range c.userRoutines(f.Schema, f.Name) {
		p := c.routine(r)
		if p == nil {
			Fail("a user function of this name cannot be identified")
		}
		add(p)
	}
	if c.mem != nil {
		aggName := parser.ObjectName{Name: f.Name}
		if catalog.IsStoredName(f.Schema) {
			aggName.Schema = f.Schema
		}
		for _, a := range c.mem.UserAggregatesNamed(aggName, c.db) {
			s := c.schemaName(a.NamespaceOID)
			if aggName.Schema != "" || f.Schema != "" && s == f.Schema || f.Schema == "" && c.schemaPosition(s) >= 0 {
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

// candidate matches the number and the names of the arguments with p.
func (f *FuncName) candidate(p *ProcInfo) (Candidate, bool) {
	types, names := p.ArgTypes, p.ArgNames
	if f.Call && p.OutTypes != nil {
		types, names = p.OutTypes, p.OutNames
	}
	cd := Candidate{OID: p.OID}
	want := len(types)
	if want > f.NArgs {
		if f.NArgs+p.Defaults < want {
			return cd, false
		}
		cd.NDefault = want - f.NArgs
	}
	if f.ArgNames != nil {
		// The parameters of an expanded VARIADIC array have no names.
		if p.Variadic != 0 && !f.Variadic || want < f.NArgs {
			return cd, false
		}
		var ok bool
		if cd.Params, ok = matchNamedCall(f.NArgs, f.ArgNames, names, want, p.Defaults); !ok {
			return cd, false
		}
		cd.Args = make([]uint32, want)
		for i, n := range cd.Params {
			cd.Args[i] = types[n]
		}
		return cd, true
	}
	if want <= f.NArgs && !f.Variadic && p.Variadic != 0 {
		cd.NVArgs = f.NArgs - want + 1
		cd.Args = slices.Clone(types[:want-1])
		for len(cd.Args) < f.NArgs {
			cd.Args = append(cd.Args, p.Variadic)
		}
		return cd, true
	}
	cd.Args = slices.Clone(types)
	return cd, want >= f.NArgs
}

// matchNamedCall is MatchNamedCall. The parameters that get their default
// follow those of the arguments.
func matchNamedCall(nargs int, argNames, params []string, nparams, defaults int) ([]int, bool) {
	positional := nargs - len(argNames)
	given := make([]bool, nparams)
	out := make([]int, 0, nparams)
	for i := range positional {
		given[i] = true
		out = append(out, i)
	}
	for _, name := range argNames {
		i := slices.Index(params, name)
		if i < 0 || given[i] {
			return nil, false
		}
		given[i] = true
		out = append(out, i)
	}
	for i := positional; i < nparams; i++ {
		if given[i] {
			continue
		}
		if i < nparams-defaults {
			return nil, false
		}
		out = append(out, i)
	}
	return out, true
}
