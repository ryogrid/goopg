package catalog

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
