package postmaster

import (
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Declared parameter types — PREPARE's type list and the Parse message's type
// OIDs — reach the planner through the planning catalog
// (catalog.SearchPathCatalog.ParamTypes), so a ParamRef records its type as
// PG's Param does. Undeclared parameters stay "unknown" there.

// declaredParamType is the type a resolved PREPARE spelling names
// (`integer`, `varchar(10)`, `"char"`, `mood[]`). The typmod is dropped, as
// PrepareQuery keeps only typenameTypeId's OID. The unquoted CHAR keyword is
// bpchar; only the quoted name is the one-byte type.
func declaredParamType(spelled string) catalog.Type {
	s := strings.TrimSpace(spelled)
	isArray := false
	for strings.HasSuffix(s, "]") {
		i := strings.LastIndexByte(s, '[')
		if i < 0 {
			break
		}
		isArray = true
		s = strings.TrimSpace(s[:i])
	}
	if strings.HasPrefix(s, `"`) {
		return catalog.Type{Name: strings.ReplaceAll(strings.Trim(s, `"`), `""`, `"`), IsArray: isArray}
	}
	if i := strings.IndexByte(s, '('); i >= 0 {
		rest := ""
		if j := strings.IndexByte(s[i:], ')'); j >= 0 {
			rest = s[i+j+1:]
		}
		s = strings.TrimSpace(s[:i]) + rest
	}
	s = strings.Join(strings.Fields(s), " ")
	if s == "char" || s == "character" {
		s = "bpchar"
	}
	return catalog.Type{Name: s, IsArray: isArray}
}

func declaredParamTypes(spelled []string) []catalog.Type {
	if len(spelled) == 0 {
		return nil
	}
	out := make([]catalog.Type, len(spelled))
	for i, s := range spelled {
		if s != "" && !strings.EqualFold(s, "unknown") {
			out[i] = declaredParamType(s)
		}
	}
	return out
}

// paramTypesFromOIDs is declaredParamTypes for the Parse message: 0 and
// unknown (705) leave the parameter untyped, and so does an OID goopg cannot
// name.
func paramTypesFromOIDs(cat catalog.Catalog, oids []uint32) []catalog.Type {
	var out []catalog.Type
	for i, oid := range oids {
		t, ok := typeFromOID(cat, oid)
		if !ok {
			continue
		}
		if out == nil {
			out = make([]catalog.Type, len(oids))
		}
		out[i] = t
	}
	return out
}

func typeFromOID(cat catalog.Catalog, oid uint32) (catalog.Type, bool) {
	const unknownOID = 705
	if oid == 0 || oid == unknownOID {
		return catalog.Type{}, false
	}
	if name, ok := catalog.BuiltinFormatTypeName(oid); ok {
		elem, isArray := strings.CutSuffix(name, "[]")
		if isArray {
			if oid, ok = catalog.BuiltinTypeOIDByFormatName(elem); !ok {
				return catalog.Type{}, false
			}
		}
		// OIDToTypeName answers "text" for what it does not know.
		if n := catalog.OIDToTypeName(oid); n != "text" || oid == catalog.OIDText {
			return catalog.Type{Name: n, IsArray: isArray}, true
		}
		return catalog.Type{Name: strings.Trim(elem, `"`), IsArray: isArray}, true
	}
	if im, ok := executor.UnderlyingInMemory(cat); ok {
		if name, isArray, kind := executor.UserTypeByOID(im, oid); kind != 0 {
			return catalog.Type{Name: name, IsArray: isArray}, true
		}
	}
	return catalog.Type{}, false
}

// withParamTypes returns cat carrying the declared types of $1..$n. The
// catalog is copied: a statement's types must not outlive it.
func withParamTypes(cat catalog.Catalog, types []catalog.Type) catalog.Catalog {
	if len(types) == 0 {
		return cat
	}
	if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
		cp := *sp
		cp.ParamTypes, cp.ParamValueOf = types, nil
		return &cp
	}
	w := catalog.WithSearchPath(cat, nil)
	w.ParamTypes = types
	return w
}

// paramValuesOf returns the values a planning catalog carries.
func paramValuesOf(cat catalog.Catalog) func(int) *catalog.ParamValue {
	if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
		return sp.ParamValueOf
	}
	return nil
}

// paramTypesOf returns the declared types a planning catalog carries.
func paramTypesOf(cat catalog.Catalog) []catalog.Type {
	if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
		return sp.ParamTypes
	}
	return nil
}

// boundParamTypes returns the declared types the bound parameters carry, nil
// when none was declared.
func boundParamTypes(params []boundParam) []catalog.Type {
	var out []catalog.Type
	for i, p := range params {
		if p.Type.Name == "" {
			continue
		}
		if out == nil {
			out = make([]catalog.Type, len(params))
		}
		out[i] = p.Type
	}
	return out
}

// extendedPlanFingerprint is sessionPlannerFingerprint plus the declared
// parameter types: the plan records them, so two statements with one text and
// different Parse type OIDs must not share a cache entry. Without declared
// types it is the session's fingerprint alone, which keeps those statements
// sharing entries with the simple protocol.
func extendedPlanFingerprint(sess *misc.SessionRegistry, declared []catalog.Type) string {
	fp := sessionPlannerFingerprint(sess)
	if len(declared) == 0 {
		return fp
	}
	var b strings.Builder
	b.WriteString(fp)
	b.WriteString("\x01")
	for _, t := range declared {
		b.WriteString(strconv.Itoa(len(t.Name)) + ":" + t.Name)
		if t.IsArray {
			b.WriteString("[]")
		}
		b.WriteByte(',')
	}
	return b.String()
}
