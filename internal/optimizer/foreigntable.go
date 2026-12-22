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
func RequireForeignRoutine(cat catalog.Catalog, tbl *catalog.Table) error {
	if tbl == nil || tbl.ForeignServerName == "" {
		return nil
	}
	_, _, err := foreignRoutine(cat, tbl)
	return err
}

// ForeignRoutineOf returns the server and the routine of a foreign table.
func ForeignRoutineOf(cat catalog.Catalog, tbl *catalog.Table) (*catalog.ForeignServer, FdwPlanRoutine, error) {
	return foreignRoutine(cat, tbl)
}

// foreignRoutine returns the server and the routine of a foreign table.
func foreignRoutine(cat catalog.Catalog, tbl *catalog.Table) (*catalog.ForeignServer, FdwPlanRoutine, error) {
	// get_relation_info checks the restriction before it looks at the wrapper.
	if scanToggleDisabled(cat, func(c any) (bool, bool) {
		r, ok := c.(interface{ ForeignTableRestricted() bool })
		return ok && r.ForeignTableRestricted(), ok
	}) {
		return nil, nil, &PlanError{Code: "55000", Message: "access to non-system foreign table is restricted"}
	}
	im := inMemoryCat(cat)
	if im == nil {
		return nil, nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("foreign table %q: catalog unavailable", tbl.Name)}
	}
	// Servers and wrappers are registered under the namespace oid of the
	// database, which is not the connection's oid in the default database.
	srv, ok := im.LookupForeignServer(tbl.ForeignServerName, catalog.NamespaceDBOid(tbl.DBOid))
	if !ok || srv == nil {
		return nil, nil, &PlanError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for foreign server %q", tbl.ForeignServerName)}
	}
	routine, err := ServerRoutine(im, srv)
	return srv, routine, err
}

// WithSchemaOnly returns cat for planning a query only to learn its row type
// (view validation): what the query would do when run is not required to be
// possible.
func WithSchemaOnly(cat catalog.Catalog) catalog.Catalog {
	cat = withPlanState(cat)
	planStateOf(cat).schemaOnly = true
	return cat
}

// Messages of CheckValidResultRel for a wrapper that cannot modify tables.
const (
	ForeignInsertRefused = "cannot insert into foreign table \"%s\""
	ForeignUpdateRefused = "cannot update foreign table \"%s\""
	ForeignDeleteRefused = "cannot delete from foreign table \"%s\""
)

// foreignTargetError refuses a data-modifying statement on a foreign table,
// the target itself or an inheritance child. No wrapper can modify tables yet.
// The executor checks a partitioned target's partitions when it gets to them.
func foreignTargetError(cat catalog.Catalog, tbl *catalog.Table, only bool, refused string) error {
	check := func(t *catalog.Table) error {
		if t.ForeignServerName == "" || planStateOf(cat).schemaOnlyPlan() {
			return nil
		}
		if err := RequireForeignRoutine(cat, t); err != nil {
			return err
		}
		return &PlanError{Code: "0A000", Message: fmt.Sprintf(refused, t.Name)}
	}
	if err := check(tbl); err != nil || only {
		return err
	}
	im := inMemoryCat(cat)
	if im == nil {
		return nil
	}
	for _, child := range collectInheritanceDescendants(im, tbl.OID, catalog.NamespaceDBOid(tbl.DBOid), currentTempOwner(cat)) {
		if err := check(child); err != nil {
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
		if !planStateOf(cat).schemaOnlyPlan() {
			if err := RequireForeignRoutine(cat, child); err != nil {
				return err
			}
		}
		return unsupported(child)
	}
	return nil
}
