package postmaster

import (
	"errors"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
)

// dropTempLeftovers drops what sessions of an older version left behind of
// their temporary schemas, before the first connection: a function of any user
// among it was one of pg_catalog, which every session finds first. A standby
// only leaves these objects out.
func (s *Server) dropTempLeftovers() error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok || im.Routines() == nil {
		return nil
	}
	found, used := executor.FindTempLeftovers(im)
	for _, l := range used {
		s.cfg.Logger.Warn("type in pg_catalog was made in a temporary schema; it stays because other objects use it",
			"type", l.Name, "owner", im.RoleNameForOID(l.Owner), "database", im.DatabaseNameForOID(l.DBOid))
	}
	standby := s.cfg.IsStandby != nil && s.cfg.IsStandby()
	var errs []error
	for _, l := range found {
		if !standby {
			if err := s.runCatalogHeapTxn(l.DBOid, func(ctx *executor.Context) error { return executor.DropTempLeftover(ctx, l) }); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		s.cfg.Logger.Warn("dropped an object that a session left in its temporary schema",
			"object", l.Kind+" "+l.Name, "oid", l.OID, "owner", im.RoleNameForOID(l.Owner), "database", im.DatabaseNameForOID(l.DBOid))
	}
	return errors.Join(errs...)
}
