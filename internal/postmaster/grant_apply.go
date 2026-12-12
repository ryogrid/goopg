package postmaster

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// aclChange is one GRANT or REVOKE: the database its object names are looked
// up in, and the objects whose ACL it changed, for persistACLChange.
// M0146-0161.
type aclChange struct {
	dbOid   uint32
	objects []executor.ACLObject
}

func aclChangeOf(changes []*aclChange) *aclChange {
	if len(changes) > 0 && changes[0] != nil {
		return changes[0]
	}
	return &aclChange{dbOid: catalog.DefaultDBOid}
}

// aclPrivs is the privilege half of the statement, applied object by object
// with the on... methods. Objects that do not resolve are skipped.
type aclPrivs struct {
	ch              *aclChange
	roles           []string
	privPart        string
	revoke          bool
	withGrantOption bool
	grantor         string
}

func (ch *aclChange) privs(rolePart, privPart string, revoke, withGrantOption bool, grantor string) aclPrivs {
	return aclPrivs{ch: ch, roles: splitRoleGrantList(rolePart), privPart: privPart,
		revoke: revoke, withGrantOption: withGrantOption, grantor: grantor}
}

// apply is merge_acl_with_grant for one object. all is the object class's full
// privilege set, which is also the owner's default. aclText is the present
// ACL: while it is empty (NULL), acldefault applies, and the first change
// starts from it. worldDefault classes also give PUBLIC their privileges there.
//
// The store keeps the owner's entry under "postgres" whoever the owner is, so
// on another role's object a grantee that really is postgres is skipped; a
// superuser needs no entry.
func (p aclPrivs) apply(cat catalog.Catalog, obj executor.ACLObject, owner string, all []string, worldDefault bool, aclText string) {
	privs := parseGrantPrivileges(p.privPart, all)
	known := privs[:0]
	for _, priv := range privs {
		for _, a := range all {
			if strings.EqualFold(priv, a) {
				known = append(known, priv)
				break
			}
		}
	}
	if len(known) == 0 || len(p.roles) == 0 {
		return
	}
	if worldDefault && aclText == "" {
		if p.revoke {
			cat.MaterializeOwnerACL(obj.OID, aclOwnerRole, all)
		}
		for _, a := range all {
			cat.GrantTablePrivilege(obj.OID, "PUBLIC", a)
		}
	}
	owner = effectiveRelOwner(owner)
	grantor := p.grantor
	if strings.EqualFold(grantor, owner) {
		grantor = aclOwnerRole
	}
	for _, role := range p.roles {
		if strings.EqualFold(role, owner) {
			role = aclOwnerRole
			cat.MaterializeOwnerACL(obj.OID, aclOwnerRole, all)
		} else if strings.EqualFold(role, aclOwnerRole) {
			continue
		}
		for _, priv := range known {
			if p.revoke {
				cat.RevokeTablePrivilege(obj.OID, role, priv)
			} else {
				cat.GrantTablePrivilegeAs(obj.OID, role, priv, p.withGrantOption, grantor)
			}
		}
	}
	p.ch.objects = append(p.ch.objects, obj)
}

// onTables also covers sequences, views and foreign tables.
func (p aclPrivs) onTables(s *Server, objPart string, isSequence bool, lookup catalog.Catalog) {
	for _, name := range splitGrantList(objPart) {
		tbl, ok := lookup.LookupTable(objectNameFromIdent(name), p.ch.dbOid)
		if !ok {
			continue
		}
		all := allTablePrivileges
		if isSequence || tbl.IsSequence {
			all = allSequencePrivileges
		}
		p.apply(s.cfg.Catalog, executor.ACLObject{Kind: executor.ACLRelation, OID: tbl.OID}, tbl.Owner, all, false, "")
	}
}

func (p aclPrivs) onSchemas(s *Server, objPart string) {
	im := s.roleCatalog()
	if im == nil {
		return
	}
	for _, name := range splitGrantList(objPart) {
		name = strings.Trim(strings.TrimSpace(name), `"`)
		if oid := im.SchemaOID(name, p.ch.dbOid); oid != 0 {
			owner := im.RoleNameForOID(im.SchemaOwnerOID(name, p.ch.dbOid))
			p.apply(im, executor.ACLObject{Kind: executor.ACLSchema, OID: oid, Name: name}, owner, allSchemaPrivileges, false, "")
		}
	}
}

func (p aclPrivs) onFunctions(s *Server, objPart string) {
	im := s.roleCatalog()
	if im == nil {
		return
	}
	for _, sig := range splitFunctionList(objPart) {
		if r := s.lookupFunction(sig, p.ch.dbOid); r != nil {
			owner := im.RoleNameForOID(r.OwnerOrDefault())
			p.apply(im, executor.ACLObject{Kind: executor.ACLFunction, OID: r.OID}, owner, allFunctionPrivileges, true, im.ProcACLText(r.OID))
		}
	}
}

func (p aclPrivs) onForeignServers(s *Server, objPart string) {
	im := s.roleCatalog()
	if im == nil {
		return
	}
	for _, name := range splitGrantList(objPart) {
		oid := im.ForeignServerOID(strings.Trim(strings.TrimSpace(name), `"`), p.ch.dbOid)
		if srv := im.LookupForeignServerByOID(oid); oid != 0 && srv != nil {
			p.apply(im, executor.ACLObject{Kind: executor.ACLForeignServer, OID: oid}, aclOwnerName(im, srv.Owner), allForeignServerPrivileges, false, "")
		}
	}
}

func (p aclPrivs) onForeignDataWrappers(s *Server, objPart string) {
	im := s.roleCatalog()
	if im == nil {
		return
	}
	for _, name := range splitGrantList(objPart) {
		oid := im.ForeignDataWrapperOID(strings.Trim(strings.TrimSpace(name), `"`), p.ch.dbOid)
		if fdw := im.LookupForeignDataWrapperByOID(oid); oid != 0 && fdw != nil {
			p.apply(im, executor.ACLObject{Kind: executor.ACLForeignDataWrapper, OID: oid}, aclOwnerName(im, fdw.Owner), allForeignDataWrapperPrivileges, false, "")
		}
	}
}

func aclOwnerName(im *catalog.InMemory, owner uint32) string {
	if owner == 0 {
		return aclOwnerRole
	}
	return im.RoleNameForOID(owner)
}

// execAutocommitACL runs an autocommit GRANT or REVOKE: it changes the ACL
// store and writes the changed objects' catalog rows in one transaction of
// its own. aclMu keeps two of them from rewriting the same row at once. Inside
// a transaction block the statement is still a no-op (M0146-0161a).
func (s *Server) execAutocommitACL(stmt string, connTx *connTxState, searchPath []string, readOnly bool) error {
	tag := strings.ToUpper(firstWordLower(stmt))
	if readOnly || s.cfg.IsStandby != nil && s.cfg.IsStandby() {
		return &executor.ExecError{Code: string(errcodes.ReadOnlySQLTransaction),
			Message: fmt.Sprintf("cannot execute %s in a read-only transaction", tag)}
	}
	ch, acting := &aclChange{dbOid: catalog.DefaultDBOid}, ""
	if connTx != nil {
		acting = connTx.actingRole()
		if im := s.roleCatalog(); im != nil {
			if oid, ok := im.ResolveDatabaseOid(connTx.DBName); ok {
				ch.dbOid = catalog.NamespaceDBOid(oid)
			}
		}
	}
	s.aclMu.Lock()
	defer s.aclMu.Unlock()
	if tag == "REVOKE" {
		s.tryRecordTableRevoke(stmt, searchPath, ch)
	} else if err := s.tryRecordTableGrant(stmt, acting, searchPath, ch); err != nil {
		return err
	}
	return s.persistACLChange(ch)
}

// persistACLChange writes the changed objects' catalog rows.
func (s *Server) persistACLChange(ch *aclChange) error {
	if len(ch.objects) == 0 {
		return nil
	}
	return s.runCatalogHeapTxn(ch.dbOid, func(ectx *executor.Context) error {
		for _, obj := range ch.objects {
			if err := executor.SyncObjectACL(ectx, obj); err != nil {
				return err
			}
		}
		return nil
	})
}
