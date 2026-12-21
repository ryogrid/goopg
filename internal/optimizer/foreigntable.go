package optimizer

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

// RequireForeignRoutine is GetFdwRoutineForRelation (foreign.c): it returns
// nil when the foreign-data wrapper of tbl has a handler this server can run,
// and PostgreSQL's error otherwise. Everything that would read, write or
// maintain a foreign table asks here first, so that no statement falls through
// to local storage, which a foreign table does not have. It is nil for any
// other relation.
//
// No handler is known to be a Go routine yet: a wrapper that has one gets the
// error PostgreSQL gives for a handler that returns something else than an
// FdwRoutine.
func RequireForeignRoutine(cat catalog.Catalog, tbl *catalog.Table) error {
	if tbl == nil || tbl.ForeignServerName == "" {
		return nil
	}
	// get_relation_info checks the restriction before it looks at the wrapper.
	if scanToggleDisabled(cat, func(c any) (bool, bool) {
		r, ok := c.(interface{ ForeignTableRestricted() bool })
		return ok && r.ForeignTableRestricted(), ok
	}) {
		return &PlanError{Code: "55000", Message: "access to non-system foreign table is restricted"}
	}
	im := inMemoryCat(cat)
	if im == nil {
		return &PlanError{Code: "XX000", Message: fmt.Sprintf("foreign table %q: catalog unavailable", tbl.Name)}
	}
	// Servers and wrappers are registered under the namespace oid of the
	// database, which is not the connection's oid in the default database.
	srv, ok := im.LookupForeignServer(tbl.ForeignServerName, catalog.NamespaceDBOid(tbl.DBOid))
	if !ok || srv == nil {
		return &PlanError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for foreign server %q", tbl.ForeignServerName)}
	}
	return RequireServerRoutine(im, srv)
}

// RequireServerRoutine is GetFdwRoutineByServerId.
func RequireServerRoutine(im *catalog.InMemory, srv *catalog.ForeignServer) error {
	fdw, ok := im.LookupForeignDataWrapper(srv.FdwName, srv.DBOid)
	if !ok || fdw == nil {
		return &PlanError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for foreign-data wrapper %q", srv.FdwName)}
	}
	if fdw.HandlerOID == 0 {
		return &PlanError{Code: "55000", Message: fmt.Sprintf("foreign-data wrapper \"%s\" has no handler", fdw.Name)}
	}
	return &PlanError{Code: "XX000", Message: fmt.Sprintf("foreign-data wrapper handler function %d did not return an FdwRoutine struct", fdw.HandlerOID)}
}

// foreignLeafError refuses a scan of tbl, a leaf of a query, unless its
// wrapper can run it. View validation and WITH NO DATA only analyze the query
// in PostgreSQL, which needs no handler.
func foreignLeafError(cat catalog.Catalog, tbl *catalog.Table) error {
	if tbl.ForeignServerName == "" || planStateOf(cat).schemaOnlyPlan() {
		return nil
	}
	return RequireForeignRoutine(cat, tbl)
}

// WithSchemaOnly returns cat for planning a query only to learn its row type
// (view validation): what the query would do when run is not required to be
// possible.
func WithSchemaOnly(cat catalog.Catalog) catalog.Catalog {
	cat = withPlanState(cat)
	planStateOf(cat).schemaOnly = true
	return cat
}

// foreignTargetError refuses a data-modifying statement on a foreign table
// whose wrapper cannot run it, the target itself or an inheritance child.
// The executor checks a partitioned target's partitions when it gets to them.
func foreignTargetError(cat catalog.Catalog, tbl *catalog.Table, only bool) error {
	if err := foreignLeafError(cat, tbl); err != nil || only {
		return err
	}
	im := inMemoryCat(cat)
	if im == nil {
		return nil
	}
	for _, child := range collectInheritanceDescendants(im, tbl.OID, catalog.NamespaceDBOid(tbl.DBOid), currentTempOwner(cat)) {
		if err := foreignLeafError(cat, child); err != nil {
			return err
		}
	}
	return nil
}

// mergeTargetError is transformMergeStmt's relkind check, and make_modifytable's
// for the children of the target.
func mergeTargetError(cat catalog.Catalog, tbl *catalog.Table) error {
	unsupported := func(t *catalog.Table) error {
		return &PlanError{Code: "0A000", Message: fmt.Sprintf("cannot execute MERGE on relation \"%s\"", t.Name),
			Detail: "This operation is not supported for foreign tables."}
	}
	if tbl.ForeignServerName != "" {
		return unsupported(tbl)
	}
	im := inMemoryCat(cat)
	if im == nil {
		return nil
	}
	children := collectInheritanceDescendants(im, tbl.OID, catalog.NamespaceDBOid(tbl.DBOid), currentTempOwner(cat))
	if len(tbl.PartitionKey) > 0 {
		children = append(children, collectAllPartitionLeaves(im, tbl, currentPartitionDetachEpoch(cat))...)
	}
	for _, child := range children {
		if child.ForeignServerName == "" {
			continue
		}
		if err := foreignLeafError(cat, child); err != nil {
			return err
		}
		return unsupported(child)
	}
	return nil
}
