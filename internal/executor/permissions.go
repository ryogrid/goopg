package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/lmgr"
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
	if ctx.NonSuperuserRole != "" {
		if err := checkSchemaRefs(ctx, optimizer.PlanSchemas(node)); err != nil {
			return err
		}
	}
	for i := range perms {
		if err := checkSystemViewTarget(&perms[i]); err != nil {
			return err
		}
	}
	for i := range perms {
		if p := &perms[i]; !relPermitted(ctx, p) {
			return permissionDenied(p.Table)
		}
	}
	for i := range perms {
		if err := checkValidTarget(&perms[i]); err != nil {
			return err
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
	case tbl.View != nil || catalog.IsSystemView(tbl):
		kind = "view"
	}
	return &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied for %s %s", kind, tbl.Name)}
}

// checkSystemViewTarget is error_view_not_updatable for a system view, which
// is a virtual table here. Only pg_settings has a rule, for UPDATE.
func checkSystemViewTarget(p *optimizer.RelPermission) error {
	if !catalog.IsSystemView(p.Table) || p.Copy {
		return nil
	}
	var verb, ing, cmd string
	switch {
	case p.Insert:
		verb, ing, cmd = "insert into", "inserting into", "INSERT"
	case p.Delete:
		verb, ing, cmd = "delete from", "deleting from", "DELETE"
	case p.Update && !p.RowLock && p.Table.Name != "pg_settings":
		verb, ing, cmd = "update", "updating", "UPDATE"
	default:
		return nil
	}
	return &ExecError{Code: "55000", Message: fmt.Sprintf("cannot %s view \"%s\"", verb, p.Table.Name),
		Hint: fmt.Sprintf("To enable %s the view, provide an INSTEAD OF %s trigger or an unconditional ON %s DO INSTEAD rule.", ing, cmd, cmd)}
}

// checkValidTarget is CheckValidResultRel, CheckValidRowMarkRel and the check
// of BeginCopyFrom for the kinds of relation that a statement cannot change.
func checkValidTarget(p *optimizer.RelPermission) error {
	var kind, hint string
	switch {
	case p.Table.IsSequence:
		kind = "sequence"
	case p.Table.IsMatView:
		kind = "materialized view"
	case catalog.IsSystemView(p.Table) && p.Copy:
		kind, hint = "view", "To enable copying to a view, provide an INSTEAD OF INSERT trigger."
	default:
		return nil
	}
	verb := "change"
	switch {
	case p.Insert && p.Copy:
		verb = "copy to"
	case p.Copy && p.Table.IsMatView:
		return nil
	case p.Copy:
		verb, hint = "copy from", ""
		if kind == "view" {
			hint = "Try the COPY (SELECT ...) TO variant."
		}
	case p.Update && p.RowLock:
		verb = "lock rows in"
	case !p.Insert && !p.Update && !p.Delete:
		return nil
	}
	return &ExecError{Code: "42809", Message: fmt.Sprintf("cannot %s %s \"%s\"", verb, kind, p.Table.Name), Hint: hint, AfterCopyIn: p.Insert && p.Copy}
}

// checkLockTable is LockTableAclCheck, and LockViewRecurse for a view: what it
// selects from is locked with the rights of its owner.
func checkLockTable(ctx *Context, tbl *catalog.Table, mode lmgr.Mode) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	want := []privWant{{letter: 'm'}, {letter: 'w'}, {letter: 'd'}, {letter: 'D'}}
	switch mode {
	case lmgr.AccessShareLock:
		want = append(want, privWant{letter: 'r'}, privWant{letter: 'a'})
	case lmgr.RowShareLock, lmgr.RowExclusiveLock:
		want = append(want, privWant{letter: 'a'})
	}
	user := currentRoleOID(im, ctx)
	seen := map[uint32]bool{}
	var check func(tbl *catalog.Table, role uint32) error
	check = func(tbl *catalog.Table, role uint32) error {
		obj := relationACLObject(im, tbl, tbl.OID)
		if !aclAnyHeld(im, role, obj, want) {
			return permissionDenied(tbl)
		}
		if tbl.View == nil || tbl.IsMatView || seen[tbl.OID] {
			return nil
		}
		seen[tbl.OID] = true
		role = obj.owner
		if tbl.SecurityInvoker {
			role = user
		}
		for _, ref := range collectSelectTableRefs(tbl.View) {
			dep, ok := lookupTableOnSearchPath(ctx, parser.ObjectName{Schema: ref.Schema, Name: ref.Name}, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
			if ok {
				if err := check(dep, role); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return check(tbl, user)
}

// relPermitted is ExecCheckOneRelPerms.
// relationACLStored reports whether a GRANT or REVOKE gave the relation an
// ACL of its own; a system view's initdb grant to PUBLIC no longer applies
// then (M0110-0001s).
func relationACLStored(im *catalog.InMemory, tbl *catalog.Table) bool {
	if tbl.OID == 0 {
		return false
	}
	_, ok := im.ObjectACL(catalog.ObjectACLKey(tbl.DBOid, tbl.OID))
	return ok
}

func relPermitted(ctx *Context, p *optimizer.RelPermission) bool {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || !p.RoleSet && ctx.NonSuperuserRole == "" {
		return true
	}
	oid := selectPrivilegeCheckRole(ctx, p.RoleSet, p.Role)
	const letters = "arwd"
	compute := func() uint64 {
		if im.IsSuperuser(oid) {
			return ^uint64(0)
		}
		held, obj := uint64(0), relationACLObject(im, p.Table, p.Table.OID)
		for i := range len(letters) {
			if aclAnyHeld(im, oid, obj, []privWant{{letter: letters[i]}}) {
				held |= 1 << i
			}
		}
		return held
	}
	var rights uint64
	if p.Table.OID == 0 {
		rights = compute()
	} else {
		rights = im.Rights(catalog.RightsKey{Role: oid, Rel: p.Table.OID, DB: p.Table.DBOid, Owner: p.Table.OwnerOID()}, compute)
	}
	if rights == ^uint64(0) {
		return true
	}
	if p.Table.Virtual && p.Table.View == nil && !p.Table.IsSequence && !p.Insert && !p.Update && !p.Delete && !isPublicRevokedCatalog(p.Table) && !relationACLStored(im, p.Table) {
		return true // a system view, which initdb lets everyone read
	}
	var obj aclObject
	known := false
	attribute := func(want []privWant, attNum int16) bool {
		if !known {
			obj, known = relationACLObject(im, p.Table, p.Table.OID), true
		}
		return aclAnyHeld(im, oid, columnACLObjectFor(ctx, im, obj, p.Table, attNum), want)
	}
	column := func(want []privWant, i int) bool { return attribute(want, int16(p.Table.Columns[i].Ordinal+1)) }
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
	relation := func(letter byte) bool { return rights>>strings.IndexByte(letters, letter)&1 != 0 }
	if p.Delete && !relation('d') {
		return false
	}
	if p.Select && !relation('r') {
		sel := []privWant{{letter: 'r'}}
		for _, name := range p.SystemColumns {
			if !attribute(sel, systemAttNums[name]) {
				return false
			}
		}
		if (len(p.Selected) > 0 || p.AllColumns || len(p.SystemColumns) == 0) && !columns(sel, p.Selected, p.AllColumns) {
			return false
		}
	}
	if p.Insert && !relation('a') && !columns([]privWant{{letter: 'a'}}, p.Inserted, false) {
		return false
	}
	return !p.Update || relation('w') || columns([]privWant{{letter: 'w'}}, p.Updated, false)
}
