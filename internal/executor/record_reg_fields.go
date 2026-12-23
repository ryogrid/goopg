package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// isRegTypeName reports whether name is one of the OID alias types whose
// output function prints an object name.
func isRegTypeName(name string) bool {
	switch strings.ToLower(name) {
	case "regclass", "regtype", "regproc", "regprocedure", "regoper", "regoperator",
		"regrole", "regnamespace", "regcollation", "regconfig", "regdictionary":
		return true
	}
	return false
}

// routineOutTypes lists the types of a routine's output parameters (OUT and INOUT)
// in declaration order — the columns of its result record.
func routineOutTypes(r *catalog.Routine) []catalog.Type {
	var out []catalog.Type
	for i, m := range r.ArgModes {
		if m != "o" && m != "b" {
			continue
		}
		var t catalog.Type
		if i < len(r.ArgTypes) {
			t = catalog.Type{Name: r.ArgTypes[i].Name}
		}
		out = append(out, t)
	}
	return out
}
