package postmaster

import "github.com/goopg/goopg/internal/executor"

// runRoleDDL runs a role statement on the server's catalog, without storage
// and without a transaction.
func (s *Server) runRoleDDL(sql, dbName string, resolve currentGUCResolver, actingRole ...string) error {
	r := &roleRun{s: s, ectx: executor.NewContext(), resolve: resolve}
	r.ectx.Catalog, r.ectx.CurrentDatabase = s.cfg.Catalog, dbName
	if len(actingRole) > 0 {
		r.who.acting = actingRole[0]
	}
	return r.run(sql)
}
