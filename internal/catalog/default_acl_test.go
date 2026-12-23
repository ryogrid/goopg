package catalog

import "testing"

// The rows of pg_default_acl and pg_parameter_acl: a key has one row; databases have their own defaults and share the parameters.
func TestACLRowRegistries(t *testing.T) {
	c := NewInMemory()
	c.RegisterRole("alice")
	alice, _ := c.RoleOID("alice")
	items := []ACLItem{{Grantee: 10, Grantor: 10, Mode: 1<<1 | 1<<2}, {Grantee: alice, Grantor: 10, Mode: 1 << 1}}

	d := c.SetDefaultACL(DefaultACL{RoleOID: 10, ObjType: DefaultACLObjTypeLargeObject, Items: items})
	if d.OID < FirstUserOID || c.AllocOID() == d.OID {
		t.Fatalf("default ACL oid %d", d.OID)
	}
	d.Items = items[:1]
	c.SetDefaultACL(d)
	other := c.SetDefaultACL(DefaultACL{DBOid: 16999, RoleOID: 10, ObjType: DefaultACLObjTypeLargeObject, Items: items})
	if len(c.DefaultACLs(0)) != 1 || len(c.DefaultACLs(16999)) != 1 || other.OID == d.OID {
		t.Fatal("defaults of two databases are not separate")
	}
	if got := c.ACLItemsText(items); got != "{postgres=rw/postgres,alice=r/postgres}" {
		t.Fatalf("items = %s", got)
	}
	c.DropDefaultACL(d)
	if _, ok := c.DefaultACL(0, 10, 0, DefaultACLObjTypeLargeObject); ok {
		t.Fatal("row still there after the drop")
	}

	p := c.SetParameterACL(ParameterACL{Name: "work_mem", Items: items})
	p.Items = items[:1]
	c.SetParameterACL(p)
	c.SetParameterACL(ParameterACL{Name: "statement_timeout", Items: items})
	if rows := c.ParameterACLs(); len(rows) != 2 {
		t.Fatalf("parameter rows = %+v", rows)
	}
	c.DropParameterACL("work_mem")
	if _, ok := c.ParameterACL("work_mem"); ok {
		t.Fatal("parameter row still there after the drop")
	}
}
