package postmaster

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// alterDatabaseTablespaceRe matches the two spellings that reach movedb
// (gram.y AlterDatabaseStmt): `ALTER DATABASE name SET TABLESPACE ts` and
// the createdb_opt_list form `ALTER DATABASE name [WITH] TABLESPACE [=] ts`.
var alterDatabaseTablespaceRe = regexp.MustCompile(`(?is)^\s*alter\s+database\s+("(?:[^"]|"")+"|[A-Za-z_][A-Za-z0-9_$]*)\s+(?:set\s+tablespace|(?:with\s+)?tablespace\s*=?)\s*("(?:[^"]|"")+"|[A-Za-z_][A-Za-z0-9_$]*)\s*;?\s*$`)

// sqlIdentName folds an unquoted identifier and unquotes a quoted one.
func sqlIdentName(tok string) string {
	if strings.HasPrefix(tok, `"`) {
		return strings.ReplaceAll(tok[1:len(tok)-1], `""`, `"`)
	}
	return strings.ToLower(tok)
}

// parseAlterDatabaseTablespace recognises ALTER DATABASE … SET TABLESPACE.
func parseAlterDatabaseTablespace(sql string) (db, spc string, ok bool) {
	m := alterDatabaseTablespaceRe.FindStringSubmatch(sql)
	if m == nil {
		return "", "", false
	}
	return sqlIdentName(m[1]), sqlIdentName(m[2]), true
}

// alterDatabaseSetTablespace is movedb (dbcommands.c): it moves database
// name's directory from its tablespace to spcName. Order as in PG:
// existence, ownership, not the current database, the target tablespace
// (pg_global refused), a no-op when unchanged, no other sessions; then a
// checkpoint, DropDatabaseBuffers, the copy, XLOG_DBASE_CREATE_FILE_COPY,
// the pg_database update, a second checkpoint, removal of the old
// directory and XLOG_DBASE_DROP for it. M0149-0030a.
func (s *Server) alterDatabaseSetTablespace(name, spcName, liveDBName, actingRole string) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok || im == nil || !im.HasDatabase(name) {
		return &databaseDDLError{code: errcodes.UndefinedDatabase, msg: fmt.Sprintf("database %q does not exist", name)}
	}
	if err := s.checkDatabaseOwner(name, actingRole); err != nil {
		return err
	}
	if name == liveDBName {
		return &databaseDDLError{code: errcodes.ObjectInUse, msg: "cannot change the tablespace of the currently open database"}
	}
	dstSpc, found := im.LookupTablespaceOID(spcName)
	if !found {
		return &databaseDDLError{code: errcodes.UndefinedObject, msg: fmt.Sprintf("tablespace %q does not exist", spcName)}
	}
	if dstSpc == catalog.GlobalTablespaceOID {
		return &databaseDDLError{code: errcodes.InvalidParameterValue, msg: "pg_global cannot be used as default tablespace"}
	}
	dbOid := im.DatabaseOid(name)
	srcSpc := storage.DatabaseTablespace(dbOid)
	if srcSpc == dstSpc {
		return nil
	}
	if s.cfg.Activity != nil {
		if n := s.otherBackendsStay(name, liveDBName); n > 0 {
			return &databaseDDLError{code: errcodes.ObjectInUse, msg: fmt.Sprintf("database \"%s\" is being accessed by other users", name), detail: busyDatabaseDetail(n)}
		}
	}
	if s.cfg.Pool == nil || s.cfg.Pool.Manager().DataDir() == "" {
		storage.SetDatabaseTablespace(dbOid, dstSpc)
		return nil
	}
	mgr := s.cfg.Pool.Manager()
	dataDir := mgr.DataDir()

	// Every dirty buffer of the database reaches its files, which then
	// no longer need the buffers.
	if s.cfg.Checkpointer != nil {
		if err := s.cfg.Checkpointer.CheckpointNow(); err != nil {
			return err
		}
	}
	s.cfg.Pool.DropDatabaseBuffers(dbOid)
	_ = mgr.CloseDatabaseRelations(dbOid)

	// A non-empty destination holds relations of this database that were
	// placed there explicitly.
	dstDir := filepath.Join(dataDir, storage.DatabaseDir(dbOid, dstSpc))
	if entries, err := os.ReadDir(dstDir); err == nil && len(entries) > 0 {
		return &databaseDDLError{
			code: errcodes.ObjectNotInPrerequisiteState,
			msg:  fmt.Sprintf("some relations of database %q are already in tablespace %q", name, spcName),
			hint: "You must move them back to the database's default tablespace before using this command.",
		}
	}
	if err := initdb.CopyDatabaseDirectory(dataDir, dbOid, srcSpc, dbOid, dstSpc); err != nil {
		_ = os.RemoveAll(dstDir)
		return err
	}
	// Without the record or the row the old directory stays the database's:
	// movedb_failure_callback.
	if err := func() error {
		if s.cfg.WAL != nil {
			rec, err := xlog.EncodeDbaseCreateFileCopyPG(dbOid, dstSpc, dbOid, srcSpc, 0)
			if err != nil {
				return err
			}
			if _, _, err := s.cfg.WAL.Append(rec); err != nil {
				return err
			}
		}
		return s.runPgDatabaseHeapTxn(func(ectx *executor.Context) error {
			return executor.PersistDatTablespace(ectx, catalog.PgDatabaseRowOid(dbOid), dstSpc)
		})
	}(); err != nil {
		_ = os.RemoveAll(dstDir)
		return err
	}
	storage.SetDatabaseTablespace(dbOid, dstSpc)
	// The new directory must be durable before the old one goes: replay
	// must never need the CREATE_FILE_COPY above.
	if s.cfg.Checkpointer != nil {
		_ = s.cfg.Checkpointer.CheckpointNow()
	}
	srcDir := filepath.Join(dataDir, storage.DatabaseDir(dbOid, srcSpc))
	if err := os.RemoveAll(srcDir); err != nil && s.cfg.Logger != nil {
		s.cfg.Logger.Warn(fmt.Sprintf("some useless files may be left behind in old database directory %q", srcDir))
	}
	if s.cfg.WAL != nil {
		rec, err := xlog.EncodeDbaseDropPG(dbOid, []uint32{srcSpc}, 0)
		if err != nil {
			return err
		}
		if _, _, err := s.cfg.WAL.Append(rec); err != nil {
			return err
		}
	}
	return nil
}
