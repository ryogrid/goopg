package postmaster

import (
	"fmt"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

func (s *Server) hasTemplateObjects(oid uint32, name string) bool {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	return ok && im.HasTemplateObjects(oid, name)
}

// copyTemplateObjects copies the template's routines, operators, foreign-data
// objects and extensions, and stores the foreign-data ones. The other rows are
// storeTemplateObjects'.
func (s *Server) copyTemplateObjects(src, dst uint32, srcName, dstName string) (*catalog.TemplateObjects, error) {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok || src == 0 {
		return nil, nil
	}
	t, err := im.CopyTemplateObjects(src, dst, srcName, dstName)
	if err != nil {
		return nil, templateNotCopied(err)
	}
	return t, s.runCopiedCatalogHeapTxn(dst, func(ctx *executor.Context) error {
		return executor.StoreTemplateForeignObjects(ctx, t)
	})
}

// storeTemplateObjects stores the rows that refer to the copied relations.
func (s *Server) storeTemplateObjects(src, dst uint32, dstName string, t *catalog.TemplateObjects) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok || t == nil {
		return nil
	}
	if err := executor.CheckTemplateTypes(im, t, src); err != nil {
		return templateNotCopied(err)
	}
	newOID := func(old catalog.ObjectAddress) uint32 {
		// Views and sequences get a new OID, and so do their row types.
		var rel *catalog.Table
		var isArray, ok bool
		if old.Class == catalog.TypeRelationId {
			rel, isArray, ok = im.LookupTableByRowTypeOID(old.OID)
		} else {
			rel, ok = im.LookupTableByOID(old.OID, src)
		}
		if !ok {
			return 0
		}
		n, ok := im.LookupTable(parser.ObjectName{Schema: rel.Schema, Name: rel.Name}, dst)
		switch {
		case !ok:
			return 0
		case old.Class != catalog.TypeRelationId:
			return n.OID
		case isArray:
			return n.RowTypeOID - 1
		}
		return n.RowTypeOID
	}
	if err := im.AddRelationMembers(t, dst, newOID); err != nil {
		return templateNotCopied(err)
	}
	im.CopyComments(t, dst, newOID)
	return s.runCopiedCatalogHeapTxn(dst, func(ctx *executor.Context) error {
		ctx.CurrentDatabase = dstName
		return executor.StoreTemplateObjects(ctx, t)
	})
}

// checkTemplateObjects refuses a template whose objects would not all be
// copied, before anything of the new database exists.
func (s *Server) checkTemplateObjects(name string) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	oid, ok := im.ResolveDatabaseOid(name)
	if !ok {
		return nil
	}
	return s.runCopiedCatalogHeapTxn(oid, func(ctx *executor.Context) error {
		if err := executor.CheckTemplateObjects(ctx); err != nil {
			err := templateNotCopied(err)
			err.(*databaseDDLError).hint = "Copy the database with pg_dump."
			return err
		}
		return nil
	})
}

// copyTemplateToast copies the TOAST relation of the table whose file is src to
// the copy of the table.
func (s *Server) copyTemplateToast(src, dst storage.RelFileNode) error {
	from, to := executor.ToastRelFor(src), executor.ToastRelFor(dst)
	if src.RelOid == dst.RelOid && from.RelOid != to.RelOid {
		executor.RegisterToastRelOverride(dst, from.RelOid)
		to.RelOid = from.RelOid
	}
	if err := s.copyTemplateRelationFile(from, to); err != nil {
		return err
	}
	index := executor.ToastIndexFor(src)
	if src.RelOid == dst.RelOid {
		executor.RegisterToastIndexOverride(dst, index.RelOid)
	}
	return s.copyTemplateRelationFile(index, executor.ToastIndexFor(dst))
}

func templateNotCopied(err error) error {
	return &databaseDDLError{code: errcodes.FeatureNotSupported, msg: "CREATE DATABASE ... TEMPLATE: " + err.Error()}
}

// copyRelationOwner gives the copy of a view or sequence, which has a new OID,
// the owner and the privileges of the original.
func copyRelationOwner(im *catalog.InMemory, src, dst *catalog.Table) {
	dst.Owner = src.Owner
	im.CopyObjectACL(catalog.ObjectACLKey(src.DBOid, src.OID), catalog.ObjectACLKey(dst.DBOid, dst.OID))
}

// otherBackendsStay is CountOtherDBBackends: sessions of the database other than
// this one get 5 seconds to end. It returns the number of those that stay.
func (s *Server) otherBackendsStay(name, liveDBName string) int32 {
	own := int32(0)
	if name == liveDBName {
		own = 1
	}
	for tries := 0; ; tries++ {
		n := s.cfg.Activity.CountByDatName(name) - own
		if n <= 0 || tries == 50 {
			return max(n, 0)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// busyDatabaseDetail is errdetail_busy_db.
func busyDatabaseDetail(sessions int32) string {
	if sessions == 1 {
		return "There is 1 other session using the database."
	}
	return fmt.Sprintf("There are %d other sessions using the database.", sessions)
}
