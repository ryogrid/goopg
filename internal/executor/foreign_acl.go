package executor

import (
	"github.com/goopg/goopg/internal/catalog"
)

// Privileges on foreign servers and foreign-data wrappers, and who may see a
// user mapping's options.

// foreignServerACLObject is object_aclmask's view of a foreign server:
// acldefault('S') gives PUBLIC nothing.
func foreignServerACLObject(im *catalog.InMemory, srv *catalog.ForeignServer) aclObject {
	owner := aclOwnerOrBootstrap(srv.Owner)
	return aclObject{owner: owner, aclText: im.ForeignServerACLText(srv.OID, im.RoleNameForOID(owner)),
		letters: "U", defaultOwner: "U"}
}

func fdwACLObject(im *catalog.InMemory, f *catalog.ForeignDataWrapper) aclObject {
	owner := aclOwnerOrBootstrap(f.Owner)
	return aclObject{owner: owner, aclText: im.ForeignDataWrapperACLText(f.OID, im.RoleNameForOID(owner)),
		letters: "U", defaultOwner: "U"}
}

// userMappingsViewRows is the pg_user_mappings view (system_views.sql) for the
// current role. A mapping's options are shown to the mapped role if it also
// has the server owner's privileges or USAGE on the server, a PUBLIC mapping's
// to roles with the server owner's privileges, and everything to a superuser.
func userMappingsViewRows(ctx *Context) [][]string {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	role := currentRoleOID(im, ctx)
	super := role != 0 && im.IsSuperuser(role)
	return im.PGUserMappingsRowsForDBOid(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid),
		func(umuser uint32, srv *catalog.ForeignServer) bool {
			if super {
				return true
			}
			if role == 0 || umuser != 0 && umuser != role {
				return false
			}
			if im.HasPrivsOfRole(role, aclOwnerOrBootstrap(srv.Owner)) {
				return true
			}
			return umuser != 0 && aclAnyHeld(im, role, foreignServerACLObject(im, srv), []privWant{{'U', false}})
		})
}
