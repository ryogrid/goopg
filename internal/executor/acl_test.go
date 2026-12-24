package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// grantOn gives role a privilege on a relation as its owner would.
func grantOn(im *catalog.InMemory, tbl *catalog.Table, role, priv string) {
	changeTestACL(im, tbl, role, priv, true)
}

func revokeOn(im *catalog.InMemory, tbl *catalog.Table, role, priv string) {
	changeTestACL(im, tbl, role, priv, false)
}

func changeTestACL(im *catalog.InMemory, tbl *catalog.Table, role, priv string, add bool) {
	im.RegisterRole(role)
	oid, _ := im.RoleOID(role)
	t := aclRelationTarget(im, tbl)
	items, err := aclUpdateItems(im, t.items(&Context{}, im), aclItem{Grantee: oid, Grantor: t.owner, Mode: aclPrivBits[priv]}, add, false, t.owner)
	if err != nil {
		panic(err)
	}
	im.SetObjectACL(t.key(&Context{}), items)
}

// grantCreateOnDatabase makes role's CREATE the only privilege on a database.
func grantCreateOnDatabase(im *catalog.InMemory, dbOid uint32, role string) {
	oid, _ := im.RoleOID(role)
	im.SetObjectACL(catalog.ACLKey{OID: dbOid}, []aclItem{{Grantee: oid, Grantor: catalog.BootstrapSuperuserOID, Mode: aclPrivBits["CREATE"]}})
}

// A renamed role keeps what it was granted, a role created under the old name
// gets nothing of it, and ALTER ... OWNER TO moves the owner's entries.
func TestACLFollowsRoleOID(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	im := cat.(*catalog.InMemory)
	for _, r := range []string{"alice", "bob"} {
		im.RegisterRole(r)
	}
	for _, sql := range []string{"CREATE TABLE r1 (a int, b int)", "GRANT SELECT ON r1 TO alice", "GRANT UPDATE (b) ON r1 TO alice"} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	tbl, ok := im.LookupTable(parser.ObjectName{Name: "r1"})
	if !ok {
		t.Fatal("r1 not found")
	}
	im.RenameRole("alice", "carol")
	im.RegisterRole("alice")
	acl := func() [2]string {
		return [2]string{im.ObjectACLText(catalog.ObjectACLKey(tbl.DBOid, tbl.OID)), im.ObjectACLText(catalog.ColumnACLKey(tbl.DBOid, tbl.OID, 2))}
	}
	if got, want := acl(), [2]string{"{postgres=arwdDxtm/postgres,carol=r/postgres}", "{carol=w/postgres}"}; got != want {
		t.Errorf("after the rename: %q, want %q", got, want)
	}
	for role, want := range map[string]bool{"alice": false, "carol": true} {
		ctx.NonSuperuserRole = role
		if got := dmlPrivilegePermitted(ctx, tbl, "SELECT"); got != want {
			t.Errorf("SELECT for %s = %v", role, got)
		}
	}
	ctx.NonSuperuserRole = ""
	if err := runDDL(t, ctx, "ALTER TABLE r1 OWNER TO bob"); err != nil {
		t.Fatal(err)
	}
	if got, want := acl(), [2]string{"{bob=arwdDxtm/bob,carol=r/bob}", "{carol=w/bob}"}; got != want {
		t.Errorf("after OWNER TO: %q, want %q", got, want)
	}
}

// ownerName is the owner of tbl, "" for the bootstrap superuser.
func ownerName(ctx *Context, tbl *catalog.Table) string {
	if tbl.OwnerOID() == catalog.BootstrapSuperuserOID {
		return ""
	}
	return ctx.Catalog.(*catalog.InMemory).RoleNameForOID(tbl.Owner)
}

func roleOID(ctx *Context, name string) uint32 {
	oid, _ := ctx.Catalog.(*catalog.InMemory).RoleOID(name)
	return oid
}
