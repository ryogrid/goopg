package executor

import (
	"slices"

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

// foreignPrivNames is convert_foreign_data_wrapper_priv_string's table and
// convert_server_priv_string's.
var foreignPrivNames = map[string]byte{"USAGE": 'U'}

// evalHasForeignPrivilege is has_foreign_data_wrapper_privilege and
// has_server_privilege in their six forms: the object by name (42704 when
// missing) or by OID (NULL when missing).
func evalHasForeignPrivilege(fn string, args []Datum, ctx *Context, pos int) (Datum, error) {
	if anyNull(args) {
		return NullDatum, nil
	}
	im, err := privilegeCatalog(fn, ctx, pos)
	if err != nil {
		return Datum{}, err
	}
	role, objArg, privs, err := privilegeArgs(fn, args, im, ctx, pos)
	if err != nil {
		return Datum{}, err
	}
	obj, found := aclObject{}, false
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	if fn == "has_server_privilege" {
		var srv *catalog.ForeignServer
		if objArg.Kind == KindInt {
			srv = im.LookupForeignServerByOID(uint32(objArg.Int))
		} else if srv, found = im.LookupForeignServer(objArg.StringValue(), dbOid); !found {
			return Datum{}, undefinedObject("server \"%s\" does not exist", objArg.StringValue())
		}
		if found = srv != nil && srv.DBOid == dbOid; found {
			obj = foreignServerACLObject(im, srv)
		}
	} else {
		var fdw *catalog.ForeignDataWrapper
		if objArg.Kind == KindInt {
			fdw = im.LookupForeignDataWrapperByOID(uint32(objArg.Int))
		} else if fdw, found = im.LookupForeignDataWrapper(objArg.StringValue(), dbOid); !found {
			return Datum{}, undefinedObject("foreign-data wrapper \"%s\" does not exist", objArg.StringValue())
		}
		if found = fdw != nil && fdw.DBOid == dbOid; found {
			obj = fdwACLObject(im, fdw)
		}
	}
	if !found {
		return missingObjectResult(im, role, privs, foreignPrivNames)
	}
	want, err := parsePrivList(privs, foreignPrivNames)
	if err != nil {
		return Datum{}, err
	}
	return NewBoolDatum(aclAnyHeld(im, role, obj, want)), nil
}

// changeACLOwner is aclnewowner: every mention of the old owner becomes the
// new one, and entries that turn out the same are merged. t is the object
// before the change; one with the default ACL keeps it.
func (d *foreignDDL) changeACLOwner(t aclTarget, newOwner uint32) error {
	if t.aclText(d.im) == "" {
		return nil
	}
	if err := claimACLChange(d.ctx, d.im, t.obj.OID); err != nil {
		return err
	}
	items, err := t.items(d.im, 0)
	if err != nil {
		return err
	}
	var merged []aclItem
	for _, it := range items {
		if it.Grantee == t.owner {
			it.Grantee = newOwner
		}
		if it.Grantor == t.owner {
			it.Grantor = newOwner
		}
		i := slices.IndexFunc(merged, func(m aclItem) bool { return m.Grantee == it.Grantee && m.Grantor == it.Grantor })
		if i < 0 {
			merged = append(merged, it)
		} else {
			merged[i].Mode |= it.Mode
		}
	}
	t.owner = newOwner
	t.store(d.ctx, d.im, merged)
	return nil
}
