package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// checkPlanPermissions is ExecCheckPermissions: it checks every relation that
// the statement names before anything runs, for EXPLAIN too, and at each
// execution, since one plan serves all users. A relation fails with the same
// error whether its columns or its table are what the role has no right to.
func checkPlanPermissions(ctx *Context, node optimizer.Node) error {
	perms, ok := optimizer.PlanPermissions(node)
	if !ok {
		if len(optimizer.PlanRelations(node)) > 0 {
			return &ExecError{Code: "XX000", Message: fmt.Sprintf("the plan of a statement has lost its permissions (%T)", node)}
		}
		return nil
	}
	for i := range perms {
		if p := &perms[i]; !relPermitted(ctx, p) {
			return permissionDenied(p.Table)
		}
	}
	ctx.permsChecked = true
	return nil
}

func permissionDenied(tbl *catalog.Table) error {
	kind := "table"
	switch {
	case tbl.ForeignServerName != "":
		kind = "foreign table"
	case tbl.IsMatView:
		kind = "materialized view"
	case tbl.IsSequence:
		kind = "sequence"
	case tbl.View != nil || publicRevokedViewFunctions[tbl.Name] != "" && isPublicRevokedCatalog(tbl):
		kind = "view"
	}
	return &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for %s %s", kind, tbl.Name)}
}

// relPermitted is ExecCheckOneRelPerms.
func relPermitted(ctx *Context, p *optimizer.RelPermission) bool {
	role := ctx.NonSuperuserRole
	if p.RoleSet {
		role = p.Role
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if role == "" || !ok {
		return true
	}
	oid, known := im.RoleOID(role)
	if known && im.IsSuperuser(oid) {
		return true
	}
	if p.Table.Virtual && p.Table.View == nil && !p.Table.IsSequence && !isPublicRevokedCatalog(p.Table) {
		return true // a system view, which initdb lets everyone read
	}
	obj := relationACLObject(im, p.Table, p.Table.OID)
	column := func(want []privWant, i int) bool {
		return known && aclAnyHeld(im, oid, columnACLObject(im, obj, p.Table.OID, int16(p.Table.Columns[i].Ordinal+1)), want)
	}
	// all of cols, or any column at all if the statement names none
	columns := func(want []privWant, cols []int, every bool) bool {
		if len(cols) == 0 || every {
			for i, c := range p.Table.Columns {
				if !c.Dropped && column(want, i) != every {
					return !every
				}
			}
			return every
		}
		for _, i := range cols {
			if !column(want, i) {
				return false
			}
		}
		return true
	}
	relation := func(letter byte) bool { return known && aclAnyHeld(im, oid, obj, []privWant{{letter: letter}}) }
	if p.Delete && !relation('d') {
		return false
	}
	if p.Select && !relation('r') &&
		(p.SystemColumn || !columns([]privWant{{letter: 'r'}}, p.Selected, p.AllColumns)) {
		return false
	}
	if p.Insert && !relation('a') && !columns([]privWant{{letter: 'a'}}, p.Inserted, false) {
		return false
	}
	return !p.Update || relation('w') || columns([]privWant{{letter: 'w'}}, p.Updated, false)
}
