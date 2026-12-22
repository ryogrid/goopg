package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// heapTableAMHandlerOID is pg_proc's heap_tableam_handler (F_HEAP_TABLEAM_HANDLER).
const heapTableAMHandlerOID = 3

// resolveTableAccessMethod is get_table_am_oid(amname, missing_ok=false)
// (amcmds.c get_am_type_oid): the pg_am OID of a TABLE access method, or
// 42704 when it does not exist and 42809 when it is an index AM.
//
// goopg has one storage format, heap. A user access method created with
// `CREATE ACCESS METHOD … TYPE TABLE HANDLER heap_tableam_handler` IS the
// heap AM under another name (its TableAmRoutine is heapam's), so it is
// accepted and recorded as relam; any other handler would need a storage
// engine goopg does not have and stays 0A000. M0110-0001d.
func resolveTableAccessMethod(ctx *Context, pos int, name string) (uint32, error) {
	if oid := catalog.AccessMethodOIDByName(name); oid != 0 {
		if oid != catalog.HeapTableAMOID {
			return 0, &ExecError{Code: "42809", Pos: pos,
				Message: fmt.Sprintf("access method %q is not of type %s", name, "TABLE")}
		}
		return oid, nil
	}
	var am *catalog.AccessMethod
	if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
		am = im.FindAccessMethod(name, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	}
	if am == nil {
		return 0, &ExecError{Code: "42704", Pos: pos,
			Message: fmt.Sprintf("access method %q does not exist", name)}
	}
	if am.AMType != "t" {
		return 0, &ExecError{Code: "42809", Pos: pos,
			Message: fmt.Sprintf("access method %q is not of type %s", name, "TABLE")}
	}
	if am.HandlerOID != heapTableAMHandlerOID {
		return 0, &ExecError{Code: "0A000", Pos: pos,
			Message: fmt.Sprintf("access method %q is not supported", name)}
	}
	return am.OID, nil
}

// defaultTableAccessMethod resolves the default_table_access_method GUC.
func defaultTableAccessMethod(ctx *Context, pos int) (uint32, error) {
	name := "heap"
	if ctx.GetSetting != nil {
		if v, ok := ctx.GetSetting("default_table_access_method"); ok && strings.TrimSpace(v) != "" {
			name = strings.TrimSpace(v)
		}
	}
	return resolveTableAccessMethod(ctx, pos, name)
}

// createTableAccessMethod is DefineRelation's relam choice (tablecmds.c):
// an explicit USING wins; otherwise a partition takes its parent's relam,
// and a relation with a table AM falls back to default_table_access_method.
// A partitioned table without USING keeps InvalidOid. parent is the
// PARTITION OF parent (nil otherwise).
func createTableAccessMethod(ctx *Context, pos int, amName string, partitioned bool, parent *catalog.Table) (uint32, error) {
	if amName != "" {
		return resolveTableAccessMethod(ctx, pos, amName)
	}
	var oid uint32
	if parent != nil {
		oid = parent.AccessMethodOID
	}
	if oid == 0 && !partitioned {
		return defaultTableAccessMethod(ctx, pos)
	}
	return oid, nil
}

// setAccessMethodTarget is ATPrepSetAccessMethod's target: the named AM, or
// for `SET ACCESS METHOD DEFAULT` InvalidOid on a partitioned table and
// default_table_access_method otherwise.
func setAccessMethodTarget(ctx *Context, pos int, amName string, partitioned bool) (uint32, error) {
	if amName != "" {
		return resolveTableAccessMethod(ctx, pos, amName)
	}
	if partitioned {
		return 0, nil
	}
	return defaultTableAccessMethod(ctx, pos)
}
