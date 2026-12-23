package parsefunc

import "slices"

// FuncCandidate is func_get_detail for a function that is not a cast in
// disguise; nil when none fits. It calls Fail when several fit equally well.
func (c *Catalog) FuncCandidate(schema, name string, types []uint32) (*Candidate, *ProcInfo) {
	cands := c.Functions(schema, name, len(types), true)
	var best *Candidate
	for i := range cands {
		if slices.Equal(cands[i].Args[:len(types)], types) {
			best = &cands[i]
			break
		}
	}
	if best == nil {
		match := c.matchArgTypes(types, cands)
		if len(match) > 1 {
			if match = c.FuncSelectCandidate(types, match); match == nil {
				Fail("function " + name + " is not unique")
			}
		}
		if len(match) == 0 {
			return nil, nil
		}
		best = &match[0]
	}
	p := c.Proc(best.OID)
	if best.OID == 0 || p == nil || best.NDefault > 0 {
		Fail("function " + name)
	}
	return best, p
}

// matchArgTypes is func_match_argtypes.
func (c *Catalog) matchArgTypes(types []uint32, cands []Candidate) []Candidate {
	var match []Candidate
	for _, cd := range cands {
		if c.CanCoerceType(types, cd.Args[:len(types)], CoerceImplicit) {
			match = append(match, cd)
		}
	}
	return match
}

// ExactFunction reports whether a visible function takes exactly these types.
func (c *Catalog) ExactFunction(schema, name string, types []uint32) bool {
	for _, cd := range c.Functions(schema, name, len(types), true) {
		if slices.Equal(cd.Args[:len(types)], types) {
			return true
		}
	}
	return false
}

// CastInDisguise is the type a one-argument call named after a type converts
// to (FUNCDETAIL_COERCION), or nil. No function may take exactly this type.
func (c *Catalog) CastInDisguise(name string, arg Arg) *TypeInfo {
	t := c.typeByName[name]
	if t == nil || t.TypType != 'b' && t.TypType != 'r' {
		return nil
	}
	if arg.Type == UnknownOID && arg.UnknownLiteral {
		return t
	}
	switch path, _ := c.FindCoercionPathway(t.OID, arg.Type, CoerceExplicit); path {
	case PathRelabel:
	case PathViaIO:
		if c.IsRowType(arg.Type) && t.Category == 'S' {
			return nil
		}
	default:
		return nil
	}
	return t
}
