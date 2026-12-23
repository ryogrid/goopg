package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// checkDropRoles makes the permission checks of DropRole (commands/user.c)
// for the whole list before any role goes.
func (o *ddlOp) checkDropRoles(s *parser.DropCompatStmt) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	current := o.currentRoleOID()
	super := im.IsSuperuser(current)
	attrs, _ := im.LookupRoleAttrs(o.ctx.EffectiveUserName())
	refuse := func(detail string) error {
		return &ExecError{Code: "42501", Message: "permission denied to drop role", Detail: detail}
	}
	if !super && !attrs.CreateRole {
		return refuse("Only roles with the CREATEROLE attribute and the ADMIN option on the target roles may drop roles.")
	}
	session, _ := im.RoleOID(o.ctx.SessionUserName())
	for _, n := range s.Names {
		oid, found := im.RoleOID(strings.ToLower(n.Name))
		if !found {
			// DropRole stops at the first missing role, before it looks at
			// those after it.
			if !s.IfExists {
				return nil
			}
			o.ctx.AddNotice(fmt.Sprintf("role %q does not exist, skipping", n.Name))
			continue
		}
		switch oid {
		case current:
			return &ExecError{Code: "55006", Message: "current user cannot be dropped"}
		case session:
			return &ExecError{Code: "55006", Message: "session user cannot be dropped"}
		}
		if im.IsSuperuser(oid) && !super {
			return refuse("Only roles with the SUPERUSER attribute may drop roles with the SUPERUSER attribute.")
		}
		if !im.IsAdminOfRole(current, oid) {
			return refuse(fmt.Sprintf("Only roles with the CREATEROLE attribute and the ADMIN option on role %q may drop this role.",
				im.RoleNameForOID(oid)))
		}
	}
	return nil
}

// currentRoleOID is GetUserId(): 0, which has no privilege, when the role was
// dropped under the session. currentDDLOwnerOID would answer the bootstrap
// superuser.
func (o *ddlOp) currentRoleOID() uint32 {
	oid, _ := o.ctx.Catalog.RoleOID(o.ctx.EffectiveUserName())
	return oid
}
