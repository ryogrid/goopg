package postmaster

import (
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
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
	err := im.AddRelationMembers(t, dst, func(old catalog.ObjectAddress) uint32 {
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
	})
	if err != nil {
		return templateNotCopied(err)
	}
	return s.runCopiedCatalogHeapTxn(dst, func(ctx *executor.Context) error {
		ctx.CurrentDatabase = dstName
		return executor.StoreTemplateObjects(ctx, t)
	})
}

func templateNotCopied(err error) error {
	return &databaseDDLError{code: errcodes.FeatureNotSupported, msg: "CREATE DATABASE ... TEMPLATE: " + err.Error()}
}

// copyRelationOwner gives the copy of a view or sequence, which has a new OID,
// the owner and the privileges of the original.
func copyRelationOwner(im *catalog.InMemory, src, dst *catalog.Table) {
	dst.Owner = src.Owner
	im.CopyObjectACL(src.OID, dst.OID)
}

// otherBackendsStay is CountOtherDBBackends: sessions of the template other
// than this one get 5 seconds to end.
func (s *Server) otherBackendsStay(name, liveDBName string) bool {
	own := int32(0)
	if name == liveDBName {
		own = 1
	}
	for tries := 0; s.cfg.Activity.CountByDatName(name) > own; tries++ {
		if tries == 50 {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}
