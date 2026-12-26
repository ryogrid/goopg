package catalog

import "slices"

// OperandOIDs is the operator's oprleft and oprright, 0 for a missing operand.
func (o *UserOperator) OperandOIDs() (left, right uint32) {
	left, right = o.LeftOID, o.RightOID
	if left == 0 && o.LeftType != "" {
		left = TypeNameToOID(o.LeftType)
	}
	if right == 0 && o.RightType != "" {
		right = TypeNameToOID(o.RightType)
	}
	return left, right
}

// UserOperatorNamed reports whether CREATE OPERATOR made an operator of this
// name, in any schema of the database cat reads. A shell, which only a
// commutator or negator clause names, does not count.
func UserOperatorNamed(cat Catalog, name string) bool {
	db := DefaultDBOid
	for cat != nil {
		switch x := cat.(type) {
		case *InMemory:
			return x.hasUserOperator(name, db)
		case *SearchPathCatalog:
			db = NamespaceDBOid(x.DBOid)
		}
		u, ok := cat.(interface{ Unwrap() Catalog })
		if !ok {
			return false
		}
		cat = u.Unwrap()
	}
	return false
}

func (c *InMemory) hasUserOperator(name string, db uint32) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, op := range c.userOperators {
		if op.Name == name && op.DBOid == db && op.FuncOID != 0 {
			return true
		}
	}
	return false
}

// NonStrictUserOperatorNamed reports whether CREATE OPERATOR made an operator of this
// name whose function is called for NULLs too.
func NonStrictUserOperatorNamed(cat Catalog, name string) bool {
	if !UserOperatorNamed(cat, name) {
		return false
	}
	im := BaseInMemory(cat)
	var funcs []uint32
	im.mu.RLock()
	for _, op := range im.userOperators {
		if op.Name == name && op.FuncOID != 0 {
			funcs = append(funcs, op.FuncOID)
		}
	}
	im.mu.RUnlock()
	return slices.ContainsFunc(funcs, func(oid uint32) bool {
		if r := im.routines.LookupByOID(oid); r != nil {
			return !r.Strict
		}
		return !IsStrictProc(oid)
	})
}

// BaseInMemory is the catalog under cat's wrappers, or nil.
func BaseInMemory(cat Catalog) *InMemory {
	for cat != nil {
		if im, ok := cat.(*InMemory); ok {
			return im
		}
		u, ok := cat.(interface{ Unwrap() Catalog })
		if !ok {
			return nil
		}
		cat = u.Unwrap()
	}
	return nil
}
