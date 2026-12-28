package parsefunc

import (
	"cmp"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// FuncCandidate is func_get_detail for a function that is not a cast in
// disguise; nil when none fits. It calls Fail when several fit equally well.
// variadic says that the last argument is the array of a VARIADIC parameter.
func (c *Catalog) FuncCandidate(schema, name string, types []uint32, variadic bool) (*Candidate, *ProcInfo) {
	best, ambiguous := c.selectFunction(FuncName{Schema: schema, Name: name, NArgs: len(types), Variadic: variadic}, types)
	if ambiguous {
		Fail("function " + name + " is not unique")
	}
	if best == nil {
		return nil, nil
	}
	p := c.Proc(best.OID)
	if p == nil || best.NDefault > 0 || p.Kind == 'p' {
		Fail("function " + name)
	}
	return best, p
}

// selectFunction is func_get_detail without the casts.
func (c *Catalog) selectFunction(f FuncName, types []uint32) (best *Candidate, ambiguous bool) {
	cands := c.functions(f)
	if best = exactFunc(cands, types); best == nil {
		match := c.matchArgTypes(types, cands)
		if len(match) > 1 {
			if match = c.FuncSelectCandidate(types, match); match == nil {
				return nil, true
			}
		}
		if len(match) == 0 {
			return nil, false
		}
		best = &match[0]
	}
	if best.OID == 0 {
		return nil, true
	}
	if n := f.NArgs - 1; f.ArgNames != nil && f.Variadic && best.Params[n] != n {
		return nil, false
	}
	return best, false
}

func exactFunc(cands []Candidate, types []uint32) *Candidate {
	for i := range cands {
		if slices.Equal(cands[i].Args[:len(types)], types) {
			return &cands[i]
		}
	}
	return nil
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
	return exactFunc(c.functions(FuncName{Schema: schema, Name: name, NArgs: len(types)}), types) != nil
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

// Function is what ParseFuncOrColumn finds out about a call.
type Function struct {
	// Coercion is set, and the rest not, for a cast written as a call.
	Coercion *TypeInfo
	*ProcInfo
	// NVArgs is the number of last arguments to collect into an array.
	NVArgs int
	// Params is the parameter each argument belongs to, followed by the
	// parameters that take their default.
	Params []int
	// Declared is parallel to Params: the types to coerce to. They and Result
	// may be polymorphic until Enforce.
	Declared []uint32
	Result   uint32
}

// ResolveFunction is func_get_detail with the errors that ParseFuncOrColumn
// makes of its results. The error is an *Error.
func (c *Catalog) ResolveFunction(f FuncName, args []Arg) (fn *Function, err error) {
	defer recoverUnresolved("function "+f.String(), &err)
	if f.Schema != "" && f.Schema != "pg_catalog" && !catalog.IsStoredName(f.Schema) && c.cat != nil && !c.cat.SchemaExists(f.Schema, c.db) {
		return nil, &Error{Code: "3F000", Message: `schema "` + f.Schema + `" does not exist`}
	}
	f.NArgs = len(args)
	types := make([]uint32, len(args))
	for i, a := range args {
		types[i] = a.Type
	}
	if len(args) == 1 && f.ArgNames == nil && (f.Schema == "" || f.Schema == "pg_catalog") {
		if t := c.CastInDisguise(f.Name, args[0]); t != nil && exactFunc(c.functions(f), types) == nil {
			if f.Call {
				return nil, c.wrongKind(f, types, "%s is not a procedure", "To call a function, use SELECT.")
			}
			return &Function{Coercion: t, Result: t.OID}, nil
		}
	}
	best, ambiguous := c.selectFunction(f, types)
	kind := "function"
	if f.Call {
		kind = "procedure"
	}
	if ambiguous {
		return nil, &Error{Code: "42725", Message: kind + " " + c.signature(f, types) + " is not unique",
			Hint: "Could not choose a best candidate " + kind + ". You might need to add explicit type casts."}
	}
	if best == nil {
		return nil, &Error{Code: "42883", Message: kind + " " + c.signature(f, types) + " does not exist",
			Hint: "No " + kind + " matches the given name and argument types. You might need to add explicit type casts."}
	}
	p := c.Proc(best.OID)
	if p == nil {
		Fail("its catalog entry is gone")
	}
	switch {
	case f.Call && p.Kind != 'p':
		return nil, c.wrongKind(f, types, "%s is not a procedure", "To call a function, use SELECT.")
	case !f.Call && p.Kind == 'p':
		return nil, c.wrongKind(f, types, "%s is a procedure", "To call a procedure, use CALL.")
	}
	fn = &Function{ProcInfo: p, NVArgs: best.NVArgs, Params: best.Params, Declared: best.Args, Result: p.RetType}
	if fn.Params == nil {
		fn.Params = make([]int, len(best.Args))
		for i := range fn.Params {
			fn.Params[i] = i
		}
	}
	return fn, nil
}

func (c *Catalog) wrongKind(f FuncName, types []uint32, message, hint string) *Error {
	return &Error{Code: "42809", Message: strings.Replace(message, "%s", c.signature(f, types), 1), Hint: hint}
}

func (f *FuncName) String() string {
	if f.Schema != "" && !catalog.IsStoredName(f.Schema) {
		return f.Schema + "." + f.Name
	}
	return f.Name
}

// shownName is f as the user knows it: the schema of a function that was looked up when
// an expression was stored is shown if the search path does not lead to it.
func (c *Catalog) shownName(f FuncName) string {
	oid, stored := catalog.StoredOID(f.Schema)
	if !stored || c.cat == nil || c.cat.Routines() == nil {
		return f.String()
	}
	r := c.cat.Routines().LookupByOID(oid)
	if r == nil {
		return f.Name
	}
	if schema := cmp.Or(r.Schema, "public"); c.schemaPosition(schema) < 0 {
		return schema + "." + r.Name
	}
	return r.Name
}

// signature is func_signature_string.
func (c *Catalog) signature(f FuncName, types []uint32) string {
	var b strings.Builder
	b.WriteString(c.shownName(f) + "(")
	for i, t := range types {
		if i > 0 {
			b.WriteString(", ")
		}
		if n := i - (len(types) - len(f.ArgNames)); n >= 0 {
			b.WriteString(f.ArgNames[n] + " => ")
		}
		b.WriteString(c.FormatTypeBE(t))
	}
	b.WriteString(")")
	return b.String()
}

// Enforce replaces the polymorphic types of Declared and Result by what the
// types of the arguments, parallel to Declared, make of them.
func (c *Catalog) Enforce(fn *Function, actual []uint32) (err error) {
	defer recoverUnresolved("function "+fn.Name, &err)
	ret, e := c.enforceGenericTypeConsistency(actual, fn.Declared, fn.Result, false)
	if e != nil {
		return e
	}
	fn.Result = ret
	return nil
}
