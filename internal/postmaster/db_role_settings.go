package postmaster

import (
	"errors"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// dbRoleSettingSource is the catalog surface applyDbRoleSettings reads:
// pg_db_role_setting's per-database and per-role setconfig lists.
type dbRoleSettingSource interface {
	DatabaseDisplayOIDByName(name string) (uint32, bool)
	RoleOID(name string) (uint32, bool)
	DatabaseConfigEntries(dbOid uint32) []string
	RoleConfigEntries(roleOid, dbOid uint32) []string
}

// applyDbRoleSettings applies the ALTER DATABASE / ALTER ROLE ... SET values
// stored in pg_db_role_setting to a new session, as PG's process_settings
// (utils/init/postinit.c) does through ApplySetting
// (catalog/pg_db_role_setting.c). PG applies four rows with four GUC sources
// whose priority is, from highest: (database, role) PGC_S_DATABASE_USER,
// (0, role) PGC_S_USER, (database, 0) PGC_S_DATABASE, (0, 0) PGC_S_GLOBAL,
// and every one of them ranks below the startup packet's PGC_S_CLIENT
// values. goopg's session has one start layer, so the rows are applied
// lowest-priority first and the startup packet's options after them; each
// value also becomes the RESET target, as reset_val does in PG.
//
// ApplySetting runs at PGC_SUSET (the value was checked when the ALTER was
// run), so this is called before the session's SET-privilege hook is
// installed. An entry the session rejects is skipped: PG reports it as a
// WARNING and keeps the connection (ProcessGUCArray).
func (s *Server) applyDbRoleSettings(sess *misc.SessionRegistry, dbName, user string) {
	src, ok := s.cfg.Catalog.(dbRoleSettingSource)
	if !ok || user == "" {
		return
	}
	dbOid, haveDB := src.DatabaseDisplayOIDByName(dbName)
	roleOid, haveRole := src.RoleOID(user)
	apply := func(entries []string) {
		for _, e := range entries {
			name, val, ok := strings.Cut(e, "=")
			if !ok || name == "" {
				continue
			}
			_ = sess.SetStartup(name, val)
		}
	}
	apply(src.RoleConfigEntries(0, 0))
	if haveDB {
		apply(src.DatabaseConfigEntries(dbOid))
	}
	if haveRole {
		apply(src.RoleConfigEntries(roleOid, 0))
		if haveDB {
			apply(src.RoleConfigEntries(roleOid, dbOid))
		}
	}
}

// settingDatabaseOid resolves the database an ALTER DATABASE / ALTER ROLE ...
// IN DATABASE ... SET names to the pg_database oid its pg_db_role_setting
// row is keyed by. A quoted name is taken as written; an unquoted one is the
// identifier the parser already case-folded.
func (s *Server) settingDatabaseOid(dbName string) (uint32, bool) {
	src, ok := s.cfg.Catalog.(dbRoleSettingSource)
	if !ok {
		return 0, false
	}
	name := strings.Trim(dbName, `"`)
	if oid, ok := src.DatabaseDisplayOIDByName(name); ok {
		return oid, true
	}
	if !strings.HasPrefix(dbName, `"`) {
		return src.DatabaseDisplayOIDByName(strings.ToLower(name))
	}
	return 0, false
}

// settingChecks are the checks of a session on a setting that is stored
// (validate_option_array_item): may it name the parameter, and may it set it.
// nil ones are not made.
type settingChecks struct {
	name, privilege func(name string) error
}

func sessionSettingChecks(sess *misc.SessionRegistry) settingChecks {
	if sess == nil {
		return settingChecks{}
	}
	return settingChecks{name: sess.CheckAssignableName, privilege: sess.CheckSetPrivilege}
}

// check returns the name under which the setting is stored. value is nil for
// RESET, which may name a parameter under a reserved prefix.
func (c settingChecks) check(name string, value *string) (string, error) {
	if value != nil && c.name != nil {
		if err := c.name(name); err != nil {
			return "", err
		}
	}
	stored, err := misc.ConfigArrayItem(name, nil)
	if err == nil && c.privilege != nil {
		err = c.privilege(stored)
	}
	if err == nil && value != nil {
		_, err = misc.ConfigArrayItem(name, value)
	}
	return stored, err
}

// settingStore changes one row of pg_db_role_setting.
type settingStore struct {
	set      func(name, value string)
	reset    func(name string)
	resetAll func()
}

// alterSetting is AlterSetting (pg_db_role_setting.c) on the row that has
// entries now.
func alterSetting(entries []string, name, value string, reset, resetAll bool, checks settingChecks, row settingStore) *extendedQueryError {
	if resetAll {
		// GUCArrayReset: what the role may not set stays.
		kept := false
		for _, e := range entries {
			n, _, _ := strings.Cut(e, "=")
			if checks.privilege != nil && checks.privilege(n) != nil {
				kept = true
				continue
			}
			row.reset(n)
		}
		if !kept {
			row.resetAll()
		}
		return nil
	}
	if reset && len(entries) == 0 {
		return nil // the parameter is not looked at then
	}
	v := &value
	if reset {
		v = nil
	}
	stored, err := checks.check(name, v)
	if err != nil {
		return storedSettingError(err)
	}
	if reset {
		row.reset(stored)
	} else {
		row.set(stored, value)
	}
	return nil
}

func storedSettingError(err error) *extendedQueryError {
	var e *misc.AlterSystemError
	if errors.As(err, &e) {
		return &extendedQueryError{Code: errcodes.Code(e.Code), Message: e.Msg, Detail: e.Detail, Hint: e.Hint}
	}
	return gucSetError(err)
}

// dbSettingDropper is the catalog surface dropDatabaseSettings needs.
type dbSettingDropper interface {
	ResetAllDatabaseConfig(dbOid uint32)
	ResetAllRoleConfig(roleOid, dbOid uint32)
	AllRoleConfigRows() []catalog.RoleConfigRow
}

// dropDatabaseSettings removes every pg_db_role_setting row of a dropped
// database — its ALTER DATABASE row and each ALTER ROLE ... IN DATABASE row —
// from the registry and the heap, as dropdb's DropSetting(db_id, InvalidOid)
// does (commands/dbcommands.c, catalog/pg_db_role_setting.c). Without it a
// later database that reused the oid would inherit the settings.
func (s *Server) dropDatabaseSettings(dbOid uint32) error {
	cat, ok := s.cfg.Catalog.(dbSettingDropper)
	if !ok || dbOid == 0 {
		return nil
	}
	cat.ResetAllDatabaseConfig(dbOid)
	if err := s.syncDbRoleSettingHeap(dbOid, 0, nil); err != nil {
		return err
	}
	for _, row := range cat.AllRoleConfigRows() {
		if row.DBOid != dbOid {
			continue
		}
		cat.ResetAllRoleConfig(row.RoleOID, dbOid)
		if err := s.syncDbRoleSettingHeap(dbOid, row.RoleOID, nil); err != nil {
			return err
		}
	}
	return nil
}
