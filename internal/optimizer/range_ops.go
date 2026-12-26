package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// isRangeType tells a range or multirange type.
func isRangeType(cat catalog.Catalog, t catalog.Type) bool {
	if t.IsArray || t.Name == "" || t.Name == "text" {
		return false
	}
	if parsefunc.IsBuiltinType(t.Name) {
		return catalog.IsBuiltinRangeType(t.Name)
	}
	if cat == nil || catalog.TypeNameToOID(t.Name) != catalog.OIDText {
		return false
	}
	_, ok := cat.LookupRangeType(t.Name)
	if !ok {
		_, ok = cat.LookupRangeTypeByMultirangeName(t.Name)
	}
	return ok
}

const multirangeUnnestOID = 1293

// multirangeOf is the multirange type of a range type, and another type itself.
func multirangeOf(cat catalog.Catalog, t catalog.Type) catalog.Type {
	if parsefunc.IsBuiltinType(t.Name) {
		if name, ok := strings.CutSuffix(t.Name, "range"); ok && !strings.HasSuffix(name, "multi") {
			t.Name = name + "multirange"
		}
	} else if r, ok := cat.LookupRangeType(t.Name); ok {
		t.Name = typeReference(cat, r.MultirangeNamespaceOID, r.MultirangeName)
	}
	return t
}

func typeReference(cat catalog.Catalog, ns uint32, name string) string {
	if im := catalog.BaseInMemory(cat); im != nil {
		return im.TypeReference(ns, name)
	}
	return name
}

// multirangeElement is the range type of a multirange type, "" for another type.
func multirangeElement(cat catalog.Catalog, t catalog.Type) (out catalog.Type) {
	if t.IsArray || t.Name == "" || t.Name == "text" {
		return out
	}
	if parsefunc.IsBuiltinType(t.Name) {
		if name, ok := strings.CutSuffix(t.Name, "multirange"); ok && !strings.HasPrefix(name, "any") {
			out.Name = name + "range"
		}
	} else if cat != nil {
		if r, ok := cat.LookupRangeTypeByMultirangeName(t.Name); ok {
			out.Name = typeReference(cat, r.NamespaceOID, r.Name)
		}
	}
	return out
}

// unnestType is the type of a row of unnest(e).
func unnestType(cat catalog.Catalog, e Expr) catalog.Type {
	if t := multirangeElement(cat, exprType(e)); t.Name != "" {
		return t
	}
	return unnestElemType(e)
}

// containsUnknown tells x @> y and x <@ y where one operand has no type and the other a
// type without own operators of these names: ranges and multiranges have both.
func containsUnknown(code parser.OpCode, args []Expr) bool {
	if len(args) != 2 || code != parser.OpContains && code != parser.OpContainedBy {
		return false
	}
	unknown := func(e Expr) bool {
		return isUntypedLiteral(e) || exprType(e).Name == UnknownTypeName
	}
	a, b := args[0], args[1]
	if unknown(a) {
		a, b = b, a
	}
	if unknown(a) || !unknown(b) {
		return false
	}
	switch t := exprType(a); t.Name {
	case "int2", "int4", "int8", "numeric", "float4", "float8", "text", "varchar", "bpchar", "date", "timestamp", "timestamptz", "bool":
		return !t.IsArray
	}
	return false
}

// mixedRanges tells a range or multirange next to an operand of another type.
func mixedRanges(cat catalog.Catalog, args []Expr) bool {
	if len(args) != 2 || !isRangeType(cat, exprType(args[0])) && !isRangeType(cat, exprType(args[1])) {
		return false
	}
	for _, e := range args {
		if t := exprType(e); isUntypedLiteral(e) || t.Name == "" || t.Name == UnknownTypeName {
			return false
		}
	}
	return exprType(args[0]).Name != exprType(args[1]).Name
}
