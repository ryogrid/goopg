package catalog

import "testing"

// TestRestoreObjectACL: an ACL read back from its column renders as it was and
// leaves the owner with the rights it had. M0146-0161.
func TestRestoreObjectACL(t *testing.T) {
	const oid = FirstUserOID + 1
	for _, c := range []struct {
		name, owner string
		entries     []ACLEntry
		text        string
		ownerInsert bool
	}{
		{"default owner entry", "d", []ACLEntry{{"d", "d", "arwdDxtm"}, {"r", "d", "ar*"}, {"", "x", "r"}},
			"{d=arwdDxtm/d,r=ar*/d,=r/x}", true},
		{"reduced owner entry", "d", []ACLEntry{{"d", "d", "rwdDxtm"}}, "{d=rwdDxtm/d}", false},
		{"only the owner's full entry", "postgres", []ACLEntry{{"postgres", "postgres", "arwdDxtm"}}, "{postgres=arwdDxtm/postgres}", true},
		{"owner revoked, one grantee", "postgres", []ACLEntry{{"r", "postgres", "r"}}, "{r=r/postgres}", false},
		{"emptied", "d", nil, "{}", false},
		{"entry for postgres on another role's object", "d", []ACLEntry{{"d", "d", "r"}, {"postgres", "d", "arwdDxtm"}}, "{d=r/d,postgres=arwdDxtm/d}", false},
		{"two grantors, owner's entry last", "d", []ACLEntry{{"r", "d", "r*"}, {"x", "r", "r"}, {"x", "d", "r"}, {"d", "d", "arwdDxtm"}},
			"{r=r*/d,x=r/r,x=r/d,d=arwdDxtm/d}", true},
	} {
		im := NewInMemory()
		im.GrantTablePrivilege(oid, "stale", "SELECT")
		im.RestoreObjectACL(oid, ACLKindTable, c.owner, c.entries)
		if got := im.RelaclText(oid, c.owner); got != c.text {
			t.Errorf("%s: %s, want %s", c.name, got, c.text)
		}
		if got := !im.IsOwnerACLRevoked(oid) || im.HasOwnerPrivilege(oid, "INSERT"); got != c.ownerInsert {
			t.Errorf("%s: owner INSERT = %v, want %v", c.name, got, c.ownerInsert)
		}
	}
}

func TestRestoreColumnACL(t *testing.T) {
	im := NewInMemory()
	im.GrantColumnPrivilege(FirstUserOID, 1, "stale", "SELECT")
	im.RestoreColumnACL(FirstUserOID, 1, []ACLEntry{{"r", "d", "r*w"}, {"", "d", "r"}})
	if got := im.AttrACLText(FirstUserOID, 1); got != "{r=r*w/d,=r/d}" {
		t.Errorf("attacl = %s", got)
	}
	im.RestoreColumnACL(FirstUserOID, 1, nil)
	if got := im.AttrACLText(FirstUserOID, 1); got != "" {
		t.Errorf("after a NULL column: %s", got)
	}
}
