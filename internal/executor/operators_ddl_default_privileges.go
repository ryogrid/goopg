package executor

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// aclClass is what acldefault and the privilege lists know of a kind of
// object that pg_default_acl has: ACL_ALL_RIGHTS_*, whether PUBLIC has the same
// by default, and the kind's name in messages.
type aclClass struct {
	letters string
	world   bool
	name    string
}

var defaultACLClasses = map[byte]aclClass{
	catalog.DefaultACLObjTypeRelation:    {aclRelationLetters, false, "relation"},
	catalog.DefaultACLObjTypeSequence:    {aclSequenceLetters, false, "sequence"},
	catalog.DefaultACLObjTypeFunction:    {"X", true, "function"},
	catalog.DefaultACLObjTypeType:        {"U", true, "type"},
	catalog.DefaultACLObjTypeNamespace:   {"UC", false, "schema"},
	catalog.DefaultACLObjTypeLargeObject: {"rw", false, "large object"},
}

var defaultACLObjTypes = map[string]byte{
	"table": catalog.DefaultACLObjTypeRelation, "sequence": catalog.DefaultACLObjTypeSequence,
	"function": catalog.DefaultACLObjTypeFunction, "type": catalog.DefaultACLObjTypeType,
	"schema": catalog.DefaultACLObjTypeNamespace, "largeobject": catalog.DefaultACLObjTypeLargeObject,
}

func (c aclClass) all() uint64 {
	mode, _ := aclModeFromPrivLetters(c.letters)
	return mode
}

// acldefault is acl.c's.
func (c aclClass) acldefault(owner uint32) []aclItem {
	var out []aclItem
	if c.world {
		out = append(out, aclItem{Grantor: owner, Mode: c.all()})
	}
	return append(out, aclItem{Grantee: owner, Grantor: owner, Mode: c.all()})
}

// aclItemSort is aclitemsort. It sorts a copy.
func aclItemSort(items []aclItem) []aclItem {
	out := slices.Clone(items)
	slices.SortFunc(out, func(a, b aclItem) int {
		return cmp.Or(cmp.Compare(a.Grantee, b.Grantee), cmp.Compare(a.Grantor, b.Grantor), cmp.Compare(a.Mode, b.Mode))
	})
	return out
}

// execAlterDefaultPrivileges is ExecAlterDefaultPrivilegesStmt (aclchk.c).
func (o *ddlOp) execAlterDefaultPrivileges(s *parser.AlterDefaultPrivilegesStmt) error {
	ctx := o.ctx
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return &ExecError{Code: "0A000", Pos: s.Pos(), Message: "ALTER DEFAULT PRIVILEGES is not supported by this catalog"}
	}
	objType := defaultACLObjTypes[s.ObjType]
	class := defaultACLClasses[objType]
	grantees, err := aclRoleOIDs(ctx, im, s.Grantees)
	if err != nil {
		return err
	}
	spec := aclGrantSpec{revoke: s.Revoke, grantOption: s.WithGrantOption || s.GrantOptionFor, cascade: s.Cascade, grantees: grantees}
	for _, p := range s.Privileges {
		if p == "ALL" || p == "ALL PRIVILEGES" {
			spec.privs = class.all()
			continue
		}
		if strings.Contains(p, "(") {
			return &ExecError{Code: "0LP01", Message: "default privileges cannot be set for columns"}
		}
		bit, known := aclPrivBits[p]
		if !known {
			return &ExecError{Code: "42601", Message: fmt.Sprintf("unrecognized privilege type \"%s\"", strings.ToLower(p))}
		}
		if bit&^class.all() != 0 {
			if p == "TEMP" {
				p = "TEMPORARY"
			}
			return &ExecError{Code: "0LP01", Message: fmt.Sprintf("invalid privilege type %s for %s", p, class.name)}
		}
		spec.privs |= bit
	}
	roles := []uint32{currentRoleOID(im, ctx)}
	if len(s.Roles) > 0 {
		if roles, err = aclRoleOIDs(ctx, im, s.Roles); err != nil {
			return err
		}
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	for _, role := range roles {
		if len(s.Roles) > 0 && !im.HasPrivsOfRole(currentRoleOID(im, ctx), role) {
			return insufficientPrivilege("", "permission denied to change default privileges")
		}
		if len(s.Schemas) == 0 {
			if err := setDefaultACL(ctx, im, role, 0, objType, spec); err != nil {
				return err
			}
		}
		for _, name := range s.Schemas {
			if !im.SchemaExists(name, dbOid) {
				return &ExecError{Code: "3F000", Pos: s.Pos(), Message: fmt.Sprintf("schema %q does not exist", name)}
			}
			if objType == catalog.DefaultACLObjTypeNamespace || objType == catalog.DefaultACLObjTypeLargeObject {
				return &ExecError{Code: "0LP01", Message: "cannot use IN SCHEMA clause when using GRANT/REVOKE ON " + strings.ToUpper(class.name) + "S"}
			}
			if err := setDefaultACL(ctx, im, role, im.SchemaOID(name, dbOid), objType, spec); err != nil {
				return err
			}
		}
	}
	return nil
}

// setDefaultACL is SetDefaultACL.
func setDefaultACL(ctx *Context, im *catalog.InMemory, role, nsp uint32, objType byte, g aclGrantSpec) error {
	var def []aclItem // a schema's entry is added to the others
	if nsp == 0 {
		def = aclItemSort(defaultACLClasses[objType].acldefault(role))
	}
	d, exists := im.DefaultACL(ctx.CurrentDatabaseOid, role, nsp, objType)
	items := d.Items
	if !exists {
		d = catalog.DefaultACL{DBOid: catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), RoleOID: role, SchemaOID: nsp, ObjType: objType}
		items = def
	}
	items, err := aclMergeGrant(im, items, role, role, g.privs, g)
	if err != nil {
		return err
	}
	d.Items = aclItemSort(items)
	drop := slices.Equal(d.Items, def)
	if drop && !exists {
		return nil
	}
	return storeDefaultACL(ctx, im, d, drop)
}

// userDefaultACL is get_user_default_acl: the ACL of a new object of role
// owner in schema nsp, or ok=false for acldefault.
func userDefaultACL(ctx *Context, im *catalog.InMemory, objType byte, owner, nsp uint32) (items []aclItem, ok bool, err error) {
	def := defaultACLClasses[objType].acldefault(owner)
	glob, haveGlob := im.DefaultACL(ctx.CurrentDatabaseOid, owner, 0, objType)
	var schema catalog.DefaultACL
	haveSchema := false
	if nsp != 0 {
		schema, haveSchema = im.DefaultACL(ctx.CurrentDatabaseOid, owner, nsp, objType)
	}
	if !haveGlob && !haveSchema {
		return nil, false, nil
	}
	items = def
	if haveGlob {
		items = glob.Items
	}
	for _, it := range schema.Items { // aclmerge
		if items, err = aclUpdateItems(im, items, it, true, false, owner); err != nil {
			return nil, false, err
		}
	}
	items = aclItemSort(items)
	return items, !slices.Equal(items, aclItemSort(def)), nil
}

// applyDefaultACL gives the new object t its default privileges. The caller
// writes the object's catalog row afterwards.
func applyDefaultACL(ctx *Context, t aclTarget, objType byte, nsp uint32) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	items, ok, err := userDefaultACL(ctx, im, objType, t.owner, nsp)
	if err != nil || !ok {
		return err
	}
	im.SetObjectACL(t.key(ctx), items)
	return nil
}

// applyRelationDefaultACL is applyDefaultACL for a new table, view,
// materialized view or sequence.
func applyRelationDefaultACL(ctx *Context, tbl *catalog.Table) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || tbl == nil || tbl.OID == 0 {
		return nil
	}
	objType := catalog.DefaultACLObjTypeRelation
	if tbl.IsSequence {
		objType = catalog.DefaultACLObjTypeSequence
	}
	nsp := uint32(0) // no entry is for the session's temporary schema
	if !tbl.Temp {
		nsp = namespaceOIDForSchema(ctx.Catalog, tbl.Schema, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	}
	return applyDefaultACL(ctx, aclRelationTarget(im, tbl), objType, nsp)
}

// applyRoutineDefaultACL is applyDefaultACL for a new function or procedure.
func applyRoutineDefaultACL(ctx *Context, r *catalog.Routine) error {
	return applyDefaultACL(ctx, aclRoutineTarget(r), catalog.DefaultACLObjTypeFunction,
		namespaceOIDForSchema(ctx.Catalog, r.Schema, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)))
}

// applyTypeDefaultACL is applyDefaultACL for a new type that has privileges of
// its own: not an array, a multirange or a table's row type.
func applyTypeDefaultACL(ctx *Context, oid, owner, nsp uint32) error {
	return applyDefaultACL(ctx, typeACLTarget("", oid, owner), catalog.DefaultACLObjTypeType, nsp)
}

// ApplySchemaDefaultACL is applyDefaultACL for a new schema, called right after
// RegisterSchema by both CREATE SCHEMA paths. M0149-0001h1a8.
func ApplySchemaDefaultACL(ctx *Context, name string) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	return applyDefaultACL(ctx, schemaACLTarget(im, name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)), catalog.DefaultACLObjTypeNamespace, 0)
}
