package catalog

import "testing"

// TestRoleNameForOID pins the OID→name reverse resolver the pg_type.typacl
// heap-decode path uses to render grantee/grantor role NAMES back from the
// stored AclItem OIDs (M0119-0004-ACLHEAP). OID 0 = PUBLIC (empty grantee),
// OID 10 = the bootstrap superuser "postgres", a registered role resolves to
// its case-preserved spelling, and an unknown OID falls back to its numeric
// form (PG's rendering of a since-dropped role).
func TestRoleNameForOID(t *testing.T) {
	c := NewInMemory()
	if got := c.RoleNameForOID(0); got != "" {
		t.Errorf("RoleNameForOID(0) = %q, want \"\" (PUBLIC)", got)
	}
	if got := c.RoleNameForOID(10); got != "postgres" {
		t.Errorf("RoleNameForOID(10) = %q, want \"postgres\"", got)
	}
	c.RegisterRole("typg_grantee")
	oid, ok := c.RoleOID("typg_grantee")
	if !ok || oid == 0 {
		t.Fatalf("RoleOID(typg_grantee) = %d, %v; want a non-zero OID", oid, ok)
	}
	if got := c.RoleNameForOID(oid); got != "typg_grantee" {
		t.Errorf("RoleNameForOID(%d) = %q, want \"typg_grantee\"", oid, got)
	}
	// A case-significant (double-quoted) role keeps its original spelling.
	c.RegisterRole("MixedCase")
	mc, _ := c.RoleOID("MixedCase")
	if got := c.RoleNameForOID(mc); got != "MixedCase" {
		t.Errorf("RoleNameForOID(%d) = %q, want \"MixedCase\" (case-preserved)", mc, got)
	}
	if got := c.RoleNameForOID(4242); got != "4242" {
		t.Errorf("RoleNameForOID(4242) = %q, want \"4242\" (numeric fallback)", got)
	}
}

// TestRoleNameForOIDOrUnknown pins pg_get_userbyid's exact PG fallback text
// ("unknown (OID=n)"), distinct from RoleNameForOID's bare-numeral fallback
// which serves a different internal caller (ACL-text rendering).
// M0119-0004-ACLHEAP (parameter ACL half).
func TestRoleNameForOIDOrUnknown(t *testing.T) {
	c := NewInMemory()
	if got := c.RoleNameForOIDOrUnknown(10); got != "postgres" {
		t.Errorf("RoleNameForOIDOrUnknown(10) = %q, want \"postgres\"", got)
	}
	c.RegisterRole("paramgrantee")
	oid, ok := c.RoleOID("paramgrantee")
	if !ok || oid == 0 {
		t.Fatalf("RoleOID(paramgrantee) = %d, %v; want a non-zero OID", oid, ok)
	}
	if got := c.RoleNameForOIDOrUnknown(oid); got != "paramgrantee" {
		t.Errorf("RoleNameForOIDOrUnknown(%d) = %q, want \"paramgrantee\"", oid, got)
	}
	if got := c.RoleNameForOIDOrUnknown(4242); got != "unknown (OID=4242)" {
		t.Errorf("RoleNameForOIDOrUnknown(4242) = %q, want \"unknown (OID=4242)\"", got)
	}
}
