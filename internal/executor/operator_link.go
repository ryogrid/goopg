package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

// builtinOperatorOID is the pg_catalog operator with these operand types, or 0.
func builtinOperatorOID(name string, left, right uint32) uint32 {
	for _, e := range catalog.BuiltinOperatorsByName(name) {
		if e.LeftType == left && e.RightType == right {
			return e.OID
		}
	}
	return 0
}

// linkOperator is OperatorUpd: the commutator or negator of op gets op as its
// own, and must not have another one. A built-in operator has no row to update.
func linkOperator(im *catalog.InMemory, op *catalog.UserOperator, otherOID uint32, commutator bool) error {
	word := "negator"
	if commutator {
		word = "commutator"
	}
	var name string
	var has uint32
	other := im.LookupUserOperatorByOID(otherOID)
	if other != nil {
		name, has = other.Name, other.NegatorOID
		if commutator {
			has = other.CommutatorOID
		}
	} else if e, ok := catalog.BuiltinOperatorEntryByOID(otherOID); ok {
		name, has = e.Name, e.Negator
		if commutator {
			has = e.Commutator
		}
	}
	if has == op.OID {
		return nil
	}
	if has != 0 {
		third := fmt.Sprint(has)
		if u := im.LookupUserOperatorByOID(has); u != nil {
			third = u.Name
		} else if e, ok := catalog.BuiltinOperatorEntryByOID(has); ok {
			third = e.Name
		}
		return &ExecError{Code: "42P13", Message: fmt.Sprintf("%[1]s operator %[2]s is already the %[1]s of operator %[3]s", word, name, third)}
	}
	if other == nil {
		return nil
	}
	catalog.Track(im, other)
	im.Assign(func() {
		if commutator {
			other.CommutatorOID = op.OID
		} else {
			other.NegatorOID = op.OID
		}
	})
	return nil
}
