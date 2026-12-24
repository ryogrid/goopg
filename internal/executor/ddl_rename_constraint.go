package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// renameInheritedConstraint is rename_constraint_internal for a CHECK or NOT NULL
// constraint, which has the same name in the tables below.
func (o *ddlOp) renameInheritedConstraint(tbl *catalog.Table, old, name string, only bool) error {
	tree, parents := o.inheritanceTree(tbl)
	check := namedCheck(tbl, old)
	if check != nil && check.NoInherit || check == nil && namedNotNull(tbl, old).NoInherit {
		tree = tree[:1]
	} else if only && len(tree) > 1 {
		return &ExecError{Code: "42P16", Message: fmt.Sprintf("inherited constraint \"%s\" must be renamed in child tables too", old)}
	}
	for _, child := range tree[1:] {
		if err := o.ctx.acquireDDLLockTxn(o.ctx.Catalog.RelFileNode(child), lmgr.AccessExclusiveLock); err != nil {
			return err
		}
	}
	for i := 1; i <= len(tree); i++ {
		t := tree[i%len(tree)] // the named table last
		inherited, count := false, 0
		if c := namedCheck(t, old); c != nil {
			inherited, count = !c.NoInherit, c.InhCount
		} else if c := namedNotNull(t, old); c != nil {
			inherited, count = !c.NoInherit, c.InhCount
		} else {
			return &ExecError{Code: "42704", Message: fmt.Sprintf("constraint \"%s\" for table \"%s\" does not exist", old, t.Name)}
		}
		if inherited && count > parents[t.OID] {
			return &ExecError{Code: "42P16", Message: fmt.Sprintf("cannot rename inherited constraint \"%s\"", old)}
		}
		if constraintNameInUse(o.ctx.Catalog, t, name) {
			return &ExecError{Code: "42710", Message: fmt.Sprintf("constraint \"%s\" for relation \"%s\" already exists", name, t.Name)}
		}
	}
	for _, t := range tree {
		undoColumnsAndConstraints(o.ctx, t)
		if c := namedCheck(t, old); c != nil {
			c.Name = name
		} else {
			namedNotNull(t, old).Name = name
		}
		if err := o.syncConstraintCatalogRow(t); err != nil {
			return err
		}
	}
	return nil
}

func namedNotNull(tbl *catalog.Table, name string) *catalog.NamedNotNullConstraint {
	i := slices.IndexFunc(tbl.NotNullConstraints, func(c catalog.NamedNotNullConstraint) bool { return c.Name == name })
	if i < 0 {
		return nil
	}
	return &tbl.NotNullConstraints[i]
}

// constraintNameInUse is ConstraintNameIsUsed for a constraint of tbl.
func constraintNameInUse(cat catalog.Catalog, tbl *catalog.Table, name string) bool {
	if namedCheck(tbl, name) != nil || namedNotNull(tbl, name) != nil ||
		slices.ContainsFunc(tbl.ForeignKeys, func(fk catalog.ForeignKey) bool { return fk.Name == name }) {
		return true
	}
	for _, idx := range cat.IndexesOnTable(tbl, catalog.NamespaceDBOid(tbl.DBOid)) {
		if idx.Name == name && (idx.Unique && idx.IsConstraint || idx.Primary || idx.IsExclusion) {
			return true
		}
	}
	return false
}
