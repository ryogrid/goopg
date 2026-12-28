package parsefunc

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// ddlType is the type of a parameter in a statement or in the catalog. The
// parameter of an old function can have a type that is not certain; it is equal
// to one of the same spelling only.
func (c *Catalog) ddlType(t catalog.Type, oids []uint32, i int, schemas []string) uint32 {
	if o := c.paramType(t, oids, i, schemas); o != 0 {
		return o
	}
	h := fnv.New32a()
	h.Write([]byte(t.Name))
	return h.Sum32() | 0xf0000000
}

// ddlFunction is a function as the statements about functions see it.
type ddlFunction struct {
	oid     uint32
	kind    byte
	in, all []uint32
	pos     int
}

// namedFunctions returns the functions of the name in schema, or in those of the
// search path for "". Unlike a call, a statement never finds one elsewhere.
func (c *Catalog) namedFunctions(schema, name string) []ddlFunction {
	schema = c.realSchema(schema)
	var out []ddlFunction
	where := func(s string) int {
		if schema != "" {
			if s != schema {
				return -1
			}
			return 0
		}
		if strings.HasPrefix(s, "pg_temp") {
			return -1 // FuncnameGetCandidates ignores the temporary schema
		}
		return c.schemaPosition(s)
	}
	for _, p := range c.procByName[name] {
		if pos := where("pg_catalog"); pos >= 0 {
			f := ddlFunction{oid: p.OID, kind: p.Kind, in: p.ArgTypes, all: p.ArgTypes, pos: pos}
			if p.OutTypes != nil {
				f.all = p.OutTypes
			}
			out = append(out, f)
		}
	}
	if c.cat == nil {
		return out
	}
	schemas := []string{schema}
	if schema == "" {
		schemas = slices.Clone(c.path)
		if !slices.Contains(schemas, "pg_catalog") {
			schemas = append(schemas, "pg_catalog")
		}
	}
	if rs := c.cat.Routines(); rs != nil {
		rs = rs.InDB(c.db)
		for i, s := range schemas {
			pos := where(s)
			if pos < 0 || slices.Contains(schemas[:i], s) || schema == "" && c.session != nil && c.session.Hides(s, name) {
				continue
			}
			for _, r := range rs.LookupByName(parser.ObjectName{Schema: s, Name: name}) {
				if r.Name != name {
					continue
				}
				f := ddlFunction{oid: r.OID, kind: 'f', pos: pos}
				if r.IsProcedure {
					f.kind = 'p'
				} else if r.IsWindow {
					f.kind = 'w'
				}
				for i, t := range r.ArgTypes {
					o := c.ddlType(t, r.ArgTypeOIDs, i, r.ArgTypeSchemas)
					f.all = append(f.all, o)
					if i >= len(r.ArgModes) || r.ArgModes[i] != "o" && r.ArgModes[i] != "t" {
						f.in = append(f.in, o)
					}
				}
				out = append(out, f)
			}
		}
	}
	if c.mem != nil {
		for _, a := range c.mem.UserAggregatesNamed(parser.ObjectName{Name: name}, c.db) {
			s := c.schemaName(a.NamespaceOID)
			pos := where(s)
			if pos < 0 || schema == "" && c.session != nil && c.session.Hides(s, name) {
				continue
			}
			f := ddlFunction{oid: a.OID, kind: 'a', pos: pos}
			for _, t := range a.ArgTypes {
				f.in = append(f.in, c.ddlType(catalog.Type{Name: t}, nil, 0, nil))
			}
			f.all = f.in
			out = append(out, f)
		}
	}
	return out
}

// lookupFuncName is LookupFuncNameInternal; args is nil when none are given.
func (c *Catalog) lookupFuncName(kind string, name parser.ObjectName, args []uint32, all bool) (oid uint32, found byte, ambiguous bool) {
	types := func(f *ddlFunction) []uint32 {
		if all {
			return f.all
		}
		return f.in
	}
	var cands []ddlFunction
	for _, f := range c.namedFunctions(name.Schema, name.Name) {
		if args != nil && !slices.Equal(types(&f), args) {
			continue
		}
		if i := slices.IndexFunc(cands, func(g ddlFunction) bool { return slices.Equal(types(&g), types(&f)) }); i >= 0 {
			switch prev := &cands[i]; {
			case f.pos < prev.pos:
				*prev = f
			case f.pos == prev.pos:
				prev.oid = 0
			}
			continue
		}
		cands = append(cands, f)
	}
	for _, f := range cands {
		if f.oid == 0 {
			return 0, 0, true
		}
		if kind != "routine" && (f.kind == 'p') != (kind == "procedure") {
			continue
		}
		if oid != 0 {
			return 0, 0, true
		}
		oid, found = f.oid, f.kind
	}
	return oid, found, false
}

// LookupFuncWithArgs finds the function that a statement means. kind is
// function, procedure, aggregate or routine; args is nil when the statement has
// no list. With missingOK it returns 0 instead of an error for a missing one.
func (c *Catalog) LookupFuncWithArgs(kind string, name parser.ObjectName, args []parser.FunctionArg, missingOK bool) (uint32, error) {
	if name.Schema != "" && c.cat != nil && !c.cat.SchemaExists(name.Schema, c.db) {
		if missingOK {
			return 0, nil
		}
		return 0, &Error{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", name.Schema)}
	}
	var in, all []uint32
	modes := false
	if args != nil {
		in, all = []uint32{}, []uint32{}
	}
	for _, a := range args {
		o, err := c.statementType(a.Type)
		if err != nil {
			if missingOK {
				return 0, nil
			}
			return 0, err
		}
		modes = modes || a.ModeExplicit
		all = append(all, o)
		if a.Mode != parser.FuncArgOut {
			in = append(in, o)
		}
	}
	// With a list the wrong kind of object is an error of its own.
	first := kind
	if args != nil {
		first = "routine"
	}
	oid, prokind, ambiguous := c.lookupFuncName(first, name, in, false)
	if (kind == "procedure" || kind == "routine") && len(args) > 0 && !ambiguous && !modes {
		// The SQL standard lists the OUT parameters too.
		p, k, twice := c.lookupFuncName(kind, name, all, true)
		switch {
		case twice || p != 0 && oid != 0 && oid != p:
			oid, ambiguous = 0, true
		case p != 0:
			oid, prokind = p, k
		}
	}
	noun := kind
	if kind == "routine" {
		noun = "function"
	}
	signature := func() string { return c.signature(FuncName{Schema: name.Schema, Name: name.Name}, in) }
	switch {
	case ambiguous:
		e := &Error{Code: "42725", Message: fmt.Sprintf("%s name \"%s\" is not unique", kind, name.String())}
		if args == nil {
			e.Hint = fmt.Sprintf("Specify the argument list to select the %s unambiguously.", kind)
		}
		return 0, e
	case oid == 0 && missingOK:
		return 0, nil
	case oid == 0 && args == nil:
		article := "a"
		if kind == "aggregate" {
			article = "an"
		}
		return 0, &Error{Code: "42883", Message: fmt.Sprintf("could not find %s %s named \"%s\"", article, noun, name.String())}
	case oid == 0 && kind == "aggregate" && len(in) == 0:
		return 0, &Error{Code: "42883", Message: fmt.Sprintf("aggregate %s(*) does not exist", name.String())}
	case oid == 0:
		return 0, &Error{Code: "42883", Message: fmt.Sprintf("%s %s does not exist", noun, signature())}
	case kind == "function" && prokind == 'p', kind == "procedure" && prokind != 'p':
		return 0, &Error{Code: "42809", Message: fmt.Sprintf("%s is not a %s", signature(), kind)}
	case kind == "aggregate" && prokind != 'a':
		return 0, &Error{Code: "42809", Message: fmt.Sprintf("function %s is not an aggregate", signature())}
	}
	return oid, nil
}

// statementType is LookupTypeNameOid.
func (c *Catalog) statementType(t parser.ColumnType) (uint32, error) {
	if i := strings.LastIndexByte(t.Name, '.'); i > 0 && t.Schema == "" && sqlkeywords.IsBuiltinTypeName(t.Name[i+1:]) {
		t.Schema, t.Name = t.Name[:i], t.Name[i+1:]
	}
	typ := catalog.Type{Name: t.Name, IsArray: t.IsArray}
	if t.Schema == "" && t.Name == "char" && len(t.Args) > 0 {
		typ.Name = "bpchar" // not "char"
	}
	if t.Schema != "" {
		if c.cat != nil && !c.cat.SchemaExists(t.Schema, c.db) {
			return 0, &Error{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", t.Schema)}
		}
		typ.Name = t.Schema + "." + t.Name
	}
	if o := c.paramType(typ, nil, 0, nil); o != 0 && (t.Schema != "" || c.typeIsVisible(o) && !catalog.IsSerialTypeName(t.Name)) {
		return o, nil
	}
	name := typ.Name
	if t.IsArray {
		name += "[]"
	}
	return 0, &Error{Code: "42704", Message: fmt.Sprintf("type \"%s\" does not exist", name)}
}

// typeIsVisible reports whether search_path finds the type. Names in goopg's catalog
// entries mean one that it does not find too.
func (c *Catalog) typeIsVisible(oid uint32) bool {
	if c.session == nil || c.session.FindsAnywhere() {
		return true
	}
	t := c.Type(oid)
	if t != nil && t.Elem != 0 && t.Schema == "" {
		if elem := c.Type(t.Elem); elem != nil && elem.Array == oid {
			t = elem
		}
	}
	return t == nil || catalog.IsTempSchemaName(t.Schema) || c.schemaPosition(t.Schema) >= 0
}

// IsShellType reports a type that CREATE TYPE or CREATE FUNCTION only named.
func (c *Catalog) IsShellType(t parser.ColumnType) bool {
	oid, err := c.statementType(t)
	typ := c.Type(oid)
	return err == nil && typ != nil && typ.Shell
}

// PseudoTypeName is the name of a pseudo-type, "" for another type.
func (c *Catalog) PseudoTypeName(t parser.ColumnType) string {
	oid, err := c.statementType(t)
	if err != nil {
		return ""
	}
	if typ := c.Type(oid); typ == nil || typ.TypType != 'p' {
		return ""
	}
	return c.FormatTypeBE(oid)
}

// CheckTypeName returns the error of a type name that means no type.
func (c *Catalog) CheckTypeName(t parser.ColumnType) error {
	_, err := c.statementType(t)
	return err
}

// NamedType is LookupTypeNameOid.
func (c *Catalog) NamedType(t parser.ColumnType) (uint32, error) { return c.statementType(t) }

// TypeNameError is the error of a name that means no type, nil for the name of a type.
// The brackets of an array are part of the name.
func TypeNameError(cat catalog.Catalog, name parser.ObjectName) *Error {
	t := parser.ColumnType{Schema: name.Schema, Name: name.Name}
	for strings.HasSuffix(t.Name, "[]") {
		t.Name, t.IsArray = strings.TrimSuffix(t.Name, "[]"), true
	}
	if _, builtin := catalog.BuiltinTypeOIDByFormatName(t.Name); t.Name == "" || t.Schema == "" && builtin {
		return nil
	}
	c := NewCatalog(cat)
	if t.Schema == "pg_temp" && c.mem != nil {
		t.Schema = c.mem.RealSchemaName(t.Schema)
	}
	err, _ := c.CheckTypeName(t).(*Error)
	return err
}

// StoredTypeName is a type in the way goopg's catalog entries spell it.
func (c *Catalog) StoredTypeName(t parser.ColumnType) (string, error) {
	oid, err := c.statementType(t)
	if err != nil {
		return "", err
	}
	typ := c.Type(oid)
	if typ == nil {
		return t.Name, nil
	}
	name, suffix := typ.Name, ""
	if elem := c.Type(typ.Elem); t.IsArray && elem != nil {
		typ, name, suffix = elem, elem.Name, "[]"
	}
	if typ.OID >= catalog.FirstUserOID {
		name = typ.Schema + "." + name
	}
	return name + suffix, nil
}

// FunctionSignature is funcname_signature_string of the function under a name.
func (c *Catalog) FunctionSignature(oid uint32, name string) string {
	if p := c.Proc(oid); p != nil {
		return c.signature(FuncName{Name: name}, p.ArgTypes)
	}
	return name
}

// LookupFuncName is LookupFuncName for a function with these argument types,
// given by goopg's names.
func (c *Catalog) LookupFuncName(name parser.ObjectName, args ...string) (uint32, error) {
	types := make([]uint32, len(args))
	for i, a := range args {
		types[i] = c.paramType(catalog.Type{Name: a}, nil, 0, nil)
	}
	oid, _, err := c.LookupFuncOIDs(name, types)
	return oid, err
}

// LookupFuncOIDs is LookupFuncName with the types' OIDs. It returns the signature too.
func (c *Catalog) LookupFuncOIDs(name parser.ObjectName, types []uint32) (uint32, string, error) {
	signature := c.signature(FuncName{Schema: name.Schema, Name: name.Name}, types)
	if name.Schema != "" && c.cat != nil && !c.cat.SchemaExists(name.Schema, c.db) {
		return 0, signature, &Error{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", name.Schema)}
	}
	oid, _, _ := c.lookupFuncName("function", name, types, false)
	if oid == 0 {
		return 0, signature, &Error{Code: "42883", Message: fmt.Sprintf("function %s does not exist", signature)}
	}
	return oid, signature, nil
}

// FunctionArgs makes the argument list of a statement of the names of types.
func FunctionArgs(types []string) []parser.FunctionArg {
	if types == nil {
		return nil
	}
	args := make([]parser.FunctionArg, len(types))
	for i, t := range types {
		args[i].Type.Name = t
		if dot := strings.LastIndexByte(t, '.'); dot > 0 {
			args[i].Type.Schema, args[i].Type.Name = t[:dot], t[dot+1:]
		}
	}
	return args
}
