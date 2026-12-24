package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// catalogWithRoles is an empty catalog with the given roles: a GRANT or REVOKE
// refuses one that does not exist.
func catalogWithRoles(roles ...string) *catalog.InMemory {
	cat := catalog.NewInMemory()
	for _, r := range roles {
		cat.RegisterRole(r)
	}
	return cat
}

// attrACLTestTable creates a minimal one-column table for execObjectACLChange
// tests, mirroring the CreateTable fixture shape used across the executor
// package (e.g. applyworker_test.go's TestPrimaryKeyOnlyRow).
func attrACLTestTable(t *testing.T, cat *catalog.InMemory, name string) *catalog.Table {
	t.Helper()
	tbl, err := cat.CreateTable(parser.ObjectName{Name: name}, []catalog.Column{
		{Name: "a", Type: catalog.Type{Name: "int4"}},
	})
	if err != nil {
		t.Fatalf("CreateTable: %v", err)
	}
	return tbl
}

// TestExecTypeACLChangeStampsActingRoleAsGrantor confirms execTypeACLChange's
// grantor-wiring follow-up (M0119-0004-ACLHEAP): a GRANT ON TYPE issued while
// impersonating a non-superuser role (o.ctx.NonSuperuserRole, the SET
// ROLE/SET SESSION AUTHORIZATION-tracked effective role) stamps that role as
// the aclitem's grantor instead of the hardcoded owner.
func TestExecTypeACLChangeStampsActingRoleAsGrantor(t *testing.T) {
	cat := catalogWithRoles("alice", "bob", "charlie", "r1", "grantee_p")
	et, err := cat.RegisterEnum("acl_grantor_enum", []string{"a", "b"})
	if err != nil {
		t.Fatalf("RegisterEnum: %v", err)
	}
	// A non-owner grantor needs the grant option (aclchk.c
	// restrict_and_check_grant); without it PG grants nothing and warns
	// (M0148-0001j3). The owner gives bob USAGE WITH GRANT OPTION first.
	if err := (&ddlOp{ctx: &Context{Catalog: cat}}).execTypeACLChange(&parser.TypeACLChange{
		Privileges: []string{"USAGE"}, TypeNames: []parser.ObjectName{{Name: "acl_grantor_enum"}},
		Grantees: []string{"bob"}, WithGrantOption: true,
	}); err != nil {
		t.Fatalf("owner GRANT … WITH GRANT OPTION to bob: %v", err)
	}
	op := &ddlOp{ctx: &Context{Catalog: cat, NonSuperuserRole: "bob"}}

	tc := &parser.TypeACLChange{
		Privileges: []string{"USAGE"},
		TypeNames:  []parser.ObjectName{{Name: "acl_grantor_enum"}},
		Grantees:   []string{"charlie"},
	}
	if err := op.execTypeACLChange(tc); err != nil {
		t.Fatalf("execTypeACLChange: %v", err)
	}

	want := "{=U/postgres,postgres=U/postgres,bob=U*/postgres,charlie=U/bob}"
	if got := cat.ObjectACLText(catalog.ObjectACLKey(catalog.DefaultDBOid, et.OID)); got != want {
		t.Fatalf("typacl after impersonated GRANT = %q; want %q", got, want)
	}
}

// TestExecDatabaseACLChangeStampsActingRoleAsGrantor is the DATABASE-ACL
// analogue of TestExecTypeACLChangeStampsActingRoleAsGrantor — datacl shares
// the same grantor-aware GrantTablePrivilegeAs primitive.
func TestExecDatabaseACLChangeStampsActingRoleAsGrantor(t *testing.T) {
	cat := catalogWithRoles("alice", "bob", "charlie", "r1", "grantee_p")
	dbOid := cat.DBOID()
	if err := (&ddlOp{ctx: &Context{Catalog: cat, CurrentDatabase: "postgres"}}).execDatabaseACLChange(&parser.DatabaseACLChange{
		Privileges: []string{"CONNECT"}, DatabaseNames: []string{"postgres"}, Grantees: []string{"bob"}, WithGrantOption: true,
	}); err != nil {
		t.Fatal(err)
	}
	op := &ddlOp{ctx: &Context{Catalog: cat, CurrentDatabase: "postgres", NonSuperuserRole: "bob"}}

	dc := &parser.DatabaseACLChange{
		Privileges:    []string{"CONNECT"},
		DatabaseNames: []string{"postgres"},
		Grantees:      []string{"charlie"},
	}
	if err := op.execDatabaseACLChange(dc); err != nil {
		t.Fatalf("execDatabaseACLChange: %v", err)
	}

	want := "{=Tc/postgres,postgres=CTc/postgres,bob=c*/postgres,charlie=c/bob}"
	if got := cat.ObjectACLText(catalog.ACLKey{OID: dbOid}); got != want {
		t.Fatalf("datacl after impersonated GRANT = %q; want %q", got, want)
	}
}

// TestExecParameterACLChangeStampsActingRoleAsGrantor is the PARAMETER-ACL
// analogue of TestExecTypeACLChangeStampsActingRoleAsGrantor — paracl shares
// the same grantor-aware GrantTablePrivilegeAs primitive.
func TestExecParameterACLChangeStampsActingRoleAsGrantor(t *testing.T) {
	cat := catalogWithRoles("alice", "bob", "charlie", "r1", "grantee_p")
	if err := (&ddlOp{ctx: &Context{Catalog: cat, GetSetting: sessionGetSetting()}}).execParameterACLChange(&parser.ParameterACLChange{
		Privileges: []string{"SET"}, ParamNames: []string{"work_mem"}, Grantees: []string{"bob"}, WithGrantOption: true,
	}); err != nil {
		t.Fatal(err)
	}
	op := &ddlOp{ctx: &Context{Catalog: cat, GetSetting: sessionGetSetting(), NonSuperuserRole: "bob"}}

	pc := &parser.ParameterACLChange{
		Privileges: []string{"SET"},
		ParamNames: []string{"work_mem"},
		Grantees:   []string{"charlie"},
	}
	if err := op.execParameterACLChange(pc); err != nil {
		t.Fatalf("execParameterACLChange: %v", err)
	}

	row, _ := cat.ParameterACL("work_mem")
	want := "{postgres=sA/postgres,bob=s*/postgres,charlie=s/bob}"
	if got := cat.ACLItemsText(row.Items); got != want {
		t.Fatalf("paracl after impersonated GRANT = %q; want %q", got, want)
	}
}

// TestExecACLChangeGrantedByCurrentUserIsNoop confirms an explicit `GRANTED
// BY <acting role>` clause on a TYPE/DATABASE/PARAMETER GRANT — real, valid
// PostgreSQL grammar restricted to "SQL compatibility" (aclchk.c
// ExecuteGrantStmt) — is accepted as a no-op confirmation exactly like
// omitting the clause, mirroring
// TestTryRecordTableGrantGrantedByCurrentUserIsNoop for the table-ACL path.
func TestExecACLChangeGrantedByCurrentUserIsNoop(t *testing.T) {
	cat := catalogWithRoles("alice", "bob", "charlie", "r1", "grantee_p")
	et, err := cat.RegisterEnum("acl_grantedby_enum", []string{"a", "b"})
	if err != nil {
		t.Fatalf("RegisterEnum: %v", err)
	}
	// A non-owner grantor needs the grant option (aclchk.c
	// restrict_and_check_grant); without it PG grants nothing and warns
	// (M0148-0001j3). The owner gives bob USAGE WITH GRANT OPTION first.
	if err := (&ddlOp{ctx: &Context{Catalog: cat}}).execTypeACLChange(&parser.TypeACLChange{
		Privileges: []string{"USAGE"}, TypeNames: []parser.ObjectName{{Name: "acl_grantedby_enum"}},
		Grantees: []string{"bob"}, WithGrantOption: true,
	}); err != nil {
		t.Fatalf("owner GRANT … WITH GRANT OPTION to bob: %v", err)
	}
	op := &ddlOp{ctx: &Context{Catalog: cat, NonSuperuserRole: "bob"}}

	tc := &parser.TypeACLChange{
		Privileges: []string{"USAGE"},
		TypeNames:  []parser.ObjectName{{Name: "acl_grantedby_enum"}},
		Grantees:   []string{"charlie"},
		GrantedBy:  "bob",
	}
	if err := op.execTypeACLChange(tc); err != nil {
		t.Fatalf("execTypeACLChange with GRANTED BY bob (as bob): %v", err)
	}
	want := "{=U/postgres,postgres=U/postgres,bob=U*/postgres,charlie=U/bob}"
	if got := cat.ObjectACLText(catalog.ObjectACLKey(catalog.DefaultDBOid, et.OID)); got != want {
		t.Fatalf("typacl = %q; want %q", got, want)
	}
}

// TestExecACLChangeGrantedByOtherRoleErrors pins the flip side across all
// three call sites (TYPE, DATABASE, PARAMETER): a GRANTED BY clause naming
// any role other than the acting one is rejected 0A000 ("grantor must be
// current user"), never silently substituted as the recorded grantor.
// Mirrors TestTryRecordTableGrantGrantedByOtherRoleErrors for the table-ACL
// path. Verified against real PG 18.3 (postgres/src/backend/catalog/
// aclchk.c:394-412, the shared InternalGrant check every object-privilege
// GRANT/REVOKE variant runs through).
func TestExecACLChangeGrantedByOtherRoleErrors(t *testing.T) {
	cat := catalogWithRoles("alice", "bob", "charlie", "r1", "grantee_p")
	et, err := cat.RegisterEnum("acl_grantedby_err_enum", []string{"a", "b"})
	if err != nil {
		t.Fatalf("RegisterEnum: %v", err)
	}
	op := &ddlOp{ctx: &Context{Catalog: cat, CurrentDatabase: "postgres", GetSetting: sessionGetSetting(), NonSuperuserRole: "bob"}}

	tc := &parser.TypeACLChange{
		Privileges: []string{"USAGE"},
		TypeNames:  []parser.ObjectName{{Name: "acl_grantedby_err_enum"}},
		Grantees:   []string{"charlie"},
		GrantedBy:  "alice",
	}
	if err := op.execTypeACLChange(tc); err == nil {
		t.Fatal("execTypeACLChange with GRANTED BY alice (as bob): want error, got nil")
	} else if ee, ok := err.(*ExecError); !ok || ee.Code != "0A000" {
		t.Fatalf("execTypeACLChange error = %v; want 0A000 ExecError", err)
	}
	if got := cat.ObjectACLText(catalog.ObjectACLKey(catalog.DefaultDBOid, et.OID)); got != "" {
		t.Fatalf("typacl after rejected GRANT = %q; want \"\" (NULL)", got)
	}

	dc := &parser.DatabaseACLChange{
		Privileges:    []string{"CONNECT"},
		DatabaseNames: []string{"postgres"},
		Grantees:      []string{"charlie"},
		GrantedBy:     "alice",
	}
	dbOid := cat.DBOID()
	if err := op.execDatabaseACLChange(dc); err == nil {
		t.Fatal("execDatabaseACLChange with GRANTED BY alice (as bob): want error, got nil")
	} else if ee, ok := err.(*ExecError); !ok || ee.Code != "0A000" {
		t.Fatalf("execDatabaseACLChange error = %v; want 0A000 ExecError", err)
	}
	if got := cat.ObjectACLText(catalog.ACLKey{OID: dbOid}); got != "" {
		t.Fatalf("datacl after rejected GRANT = %q; want \"\" (NULL)", got)
	}

	pc := &parser.ParameterACLChange{
		Privileges: []string{"SET"},
		ParamNames: []string{"work_mem"},
		Grantees:   []string{"charlie"},
		GrantedBy:  "alice",
	}
	if err := op.execParameterACLChange(pc); err == nil {
		t.Fatal("execParameterACLChange with GRANTED BY alice (as bob): want error, got nil")
	} else if ee, ok := err.(*ExecError); !ok || ee.Code != "0A000" {
		t.Fatalf("execParameterACLChange error = %v; want 0A000 ExecError", err)
	}
}

// TestExecAttrACLChangeGrantedByCurrentUserIsNoop is the column-ACL (attacl)
// analogue of TestExecACLChangeGrantedByCurrentUserIsNoop: an explicit
// `GRANTED BY <acting role>` clause on a column GRANT is accepted as a no-op
// confirmation exactly like omitting the clause.
func TestExecAttrACLChangeGrantedByCurrentUserIsNoop(t *testing.T) {
	cat := catalogWithRoles("alice", "bob", "charlie", "r1", "grantee_p")
	tbl := attrACLTestTable(t, cat, "attracl_grantedby_noop")
	tbl.Owner = roleOID(&Context{Catalog: cat}, "bob") // who may not grant on the table of another
	op := &ddlOp{ctx: &Context{Catalog: cat, NonSuperuserRole: "bob"}}

	columns := []parser.ColumnPrivilege{{Privilege: "SELECT", Columns: []string{"a"}}}
	ac := &parser.ObjectACLChange{
		ObjClass:   "table",
		Objects:    []parser.ObjectName{{Name: "attracl_grantedby_noop"}},
		Grantees:   []string{"charlie"},
		GrantedBy:  "bob",
	}
	if err := op.execObjectACLChange(ac, columns); err != nil {
		t.Fatalf("execObjectACLChange with GRANTED BY bob (as bob): %v", err)
	}
	want := "{charlie=r/bob}"
	if got := cat.ObjectACLText(catalog.ColumnACLKey(catalog.DefaultDBOid, tbl.OID, 1)); got != want {
		t.Fatalf("attacl = %q; want %q", got, want)
	}
}

// TestExecAttrACLChangeGrantedByOtherRoleErrors is the column-ACL (attacl)
// analogue of TestExecACLChangeGrantedByOtherRoleErrors: a GRANTED BY clause
// naming a role other than the acting one is rejected 0A000, never silently
// substituted as the recorded grantor.
func TestExecAttrACLChangeGrantedByOtherRoleErrors(t *testing.T) {
	cat := catalogWithRoles("alice", "bob", "charlie", "r1", "grantee_p")
	tbl := attrACLTestTable(t, cat, "attracl_grantedby_err")
	op := &ddlOp{ctx: &Context{Catalog: cat, NonSuperuserRole: "bob"}}

	columns := []parser.ColumnPrivilege{{Privilege: "SELECT", Columns: []string{"a"}}}
	ac := &parser.ObjectACLChange{
		ObjClass:   "table",
		Objects:    []parser.ObjectName{{Name: "attracl_grantedby_err"}},
		Grantees:   []string{"charlie"},
		GrantedBy:  "alice",
	}
	if err := op.execObjectACLChange(ac, columns); err == nil {
		t.Fatal("execObjectACLChange with GRANTED BY alice (as bob): want error, got nil")
	} else if ee, ok := err.(*ExecError); !ok || ee.Code != "0A000" {
		t.Fatalf("execObjectACLChange error = %v; want 0A000 ExecError", err)
	}
	if got := cat.ObjectACLText(catalog.ColumnACLKey(catalog.DefaultDBOid, tbl.OID, 1)); got != "" {
		t.Fatalf("attacl after rejected GRANT = %q; want \"\" (NULL)", got)
	}
}
