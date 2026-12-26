package postmaster

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// The permission checks of commands/dbcommands.c. actingRole follows
// connTxState.actingRole: "" is the bootstrap superuser.

// alterDatabaseNameRe takes the name of any ALTER DATABASE.
var alterDatabaseNameRe = regexp.MustCompile(`(?is)^\s*alter\s+database\s+("(?:[^"]|"")+"|[^\s;"]+)\s`)

var alterDatabaseOwnerRe = regexp.MustCompile(`(?is)^\s*alter\s+database\s+("(?:[^"]|"")+"|[^\s;"]+)\s+owner\s+to\s+("(?:[^"]|"")+"|[^\s;"]+)\s*;?\s*$`)

var createDatabaseOwnerRe = regexp.MustCompile(`(?i)\bowner\s*=?\s*(?:"([^"]*)"|'([^']*)'|([A-Za-z_][A-Za-z0-9_$]*))`)

func parseAlterDatabaseOwner(sql string) (db, owner string, ok bool) {
	m := alterDatabaseOwnerRe.FindStringSubmatch(sql)
	if m == nil {
		return "", "", false
	}
	return sqlIdentName(m[1]), m[2], true
}

// settingDatabaseName is the name settingDatabaseOid finds the database under.
func (s *Server) settingDatabaseName(dbName string) string {
	if cat, ok := s.cfg.Catalog.(databaseRegistry); ok && !strings.HasPrefix(dbName, `"`) && !cat.HasDatabase(dbName) {
		return strings.ToLower(dbName)
	}
	return strings.Trim(dbName, `"`)
}

func undefinedDatabaseErr(name string) error {
	return &databaseDDLError{code: errcodes.UndefinedDatabase, msg: fmt.Sprintf("database %q does not exist", name)}
}

// checkDatabaseOwner is get_database_oid followed by object_ownercheck.
func (s *Server) checkDatabaseOwner(name, actingRole string) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok || im == nil {
		return nil
	}
	if _, known := im.ResolveDatabaseOid(name); !known {
		return undefinedDatabaseErr(name)
	}
	if role := s.resolveActingRoleOID(actingRole); role == 0 || !im.HasPrivsOfRole(role, im.DatabaseOwner(name)) {
		return &databaseDDLError{code: errcodes.InsufficientPrivilege, msg: fmt.Sprintf("must be owner of database %s", name)}
	}
	return nil
}

// mayCreateDatabases is have_createdb_privilege.
func (s *Server) mayCreateDatabases(actingRole string) bool {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return true
	}
	r := rightsOf(im, roleActor{acting: actingRole})
	return r.super || r.attrs.CreateDB
}

// databaseOwnerRole is get_rolespec_oid for a role token as written.
func (s *Server) databaseOwnerRole(token string, who roleActor) (uint32, error) {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return s.resolveActingRoleOID(who.acting), nil
	}
	name := sqlIdentName(token)
	switch name {
	case "current_role", "current_user", "session_user":
		if !strings.HasPrefix(token, `"`) {
			name = who.resolve(name, name)
		}
	}
	oid, found := im.RoleOID(name)
	if !found {
		return 0, &databaseDDLError{code: errcodes.UndefinedObject, msg: fmt.Sprintf("role %q does not exist", name)}
	}
	return oid, nil
}

func (s *Server) checkCanSetRole(actingRole string, role uint32) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok || im.MemberCanSetRole(s.resolveActingRoleOID(actingRole), role) {
		return nil
	}
	return &databaseDDLError{code: errcodes.InsufficientPrivilege,
		msg: fmt.Sprintf("must be able to SET ROLE %q", im.RoleNameForOID(role))}
}

// checkCreateDatabase makes createdb's permission checks and returns the new
// database's owner.
func (s *Server) checkCreateDatabase(sql, actingRole string) (uint32, error) {
	owner := s.resolveActingRoleOID(actingRole)
	if name, ok := createDatabaseOptionValue(sql, createDatabaseOwnerRe); ok && name != "default" {
		var err error
		if owner, err = s.databaseOwnerRole(`"`+strings.ReplaceAll(name, `"`, `""`)+`"`, roleActor{acting: actingRole}); err != nil {
			return 0, err
		}
	}
	if !s.mayCreateDatabases(actingRole) {
		return 0, &databaseDDLError{code: errcodes.InsufficientPrivilege, msg: "permission denied to create database"}
	}
	return owner, s.checkCanSetRole(actingRole, owner)
}

// checkCopyDatabase: a database that is not a template may be copied by its
// owner and superusers only.
func (s *Server) checkCopyDatabase(template, actingRole string) error {
	if template == "template0" || template == "template1" {
		return nil
	}
	if s.checkDatabaseOwner(template, actingRole) != nil {
		return &databaseDDLError{code: errcodes.InsufficientPrivilege,
			msg: fmt.Sprintf("permission denied to copy database %q", template)}
	}
	return nil
}

// alterDatabaseOwner is AlterDatabaseOwner (commands/dbcommands.c).
func (s *Server) alterDatabaseOwner(name, ownerToken string, who roleActor) error {
	actingRole := who.acting
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	owner, err := s.databaseOwnerRole(ownerToken, who)
	if err != nil {
		return err
	}
	if _, known := im.ResolveDatabaseOid(name); !known {
		return undefinedDatabaseErr(name)
	}
	if im.DatabaseOwner(name) == owner {
		return nil
	}
	if err := s.checkDatabaseOwner(name, actingRole); err != nil {
		return err
	}
	if err := s.checkCanSetRole(actingRole, owner); err != nil {
		return err
	}
	if !s.mayCreateDatabases(actingRole) {
		return &databaseDDLError{code: errcodes.InsufficientPrivilege, msg: "permission denied to change owner of database"}
	}
	oid, _ := im.ResolveDatabaseOid(name)
	if err := s.runPgDatabaseHeapTxn(func(ectx *executor.Context) error {
		return executor.SetPgDatabaseOwnerCatalogRow(ectx, catalog.PgDatabaseRowOid(oid), owner)
	}); err != nil {
		return err
	}
	im.SetDatabaseOwner(name, owner)
	return nil
}
