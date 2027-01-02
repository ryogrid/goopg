package executor

import (
	"cmp"
	"fmt"
	"slices"
	"syscall"
	"time"

	"github.com/goopg/goopg/internal/catalog"
)

// REINDEX (VERBOSE) output, M0150-0158: index.c reindex_index reports each
// index as `index "name" was reindexed` with pg_rusage_show's CPU line;
// ReindexMultipleInternal adds `table "schema.name" was reindexed` after each
// table of REINDEX SCHEMA / DATABASE / a partitioned table; and
// ReindexRelationConcurrently reports at its end, qualified, with the rusage
// on the index (REINDEX INDEX) or on the table line (REINDEX TABLE).

// pgRusage is a pg_rusage_init snapshot.
type pgRusage struct {
	wall      time.Time
	user, sys time.Duration
}

func rusageNow() pgRusage {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return pgRusage{wall: time.Now(), user: time.Duration(ru.Utime.Nano()), sys: time.Duration(ru.Stime.Nano())}
}

// show is pg_rusage_show: CPU and elapsed time since r, in hundredths.
func (r pgRusage) show() string {
	now := rusageNow()
	f := func(d time.Duration) string {
		cs := max(d, 0) / (10 * time.Millisecond)
		return fmt.Sprintf("%d.%02d", cs/100, cs%100)
	}
	return fmt.Sprintf("CPU: user: %s s, system: %s s, elapsed: %s s", f(now.user-r.user), f(now.sys-r.sys), f(now.wall.Sub(r.wall)))
}

// verbose reports REINDEX (VERBOSE); the rebuilds a table rewrite or
// CLUSTER runs through a reindexOp have no statement and report nothing.
func (o *reindexOp) verbose() bool { return o.stmt != nil && o.stmt.Verbose }

// info sends an INFO of REINDEX (VERBOSE).
func (o *reindexOp) info(msg, detail string) {
	if o.verbose() && o.ctx.SendNotice != nil {
		o.ctx.SendNotice("INFO", "00000", msg, detail, "", "")
	}
}

// infoIndex is reindex_index's line for the index named name.
func (o *reindexOp) infoIndex(name string, start pgRusage) {
	if o.verbose() {
		o.info(fmt.Sprintf("index \"%s\" was reindexed", name), start.show())
	}
}

// infoTable is ReindexMultipleInternal's line for a table.
func (o *reindexOp) infoTable(tbl *catalog.Table) {
	o.info(fmt.Sprintf("table \"%s.%s\" was reindexed", cmp.Or(tbl.Schema, "public"), tbl.Name), "")
}

// indexesByOID are tbl's indexes in OID order (RelationGetIndexList).
func (o *reindexOp) indexesByOID(tbl *catalog.Table) []*catalog.Index {
	idxs := slices.Clone(o.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)))
	slices.SortStableFunc(idxs, func(a, b *catalog.Index) int { return cmp.Compare(a.OID, b.OID) })
	return idxs
}

// toastIndexName is the name of tbl's TOAST index, qualified or not, "" when
// tbl has no TOAST relation.
func (o *reindexOp) toastIndexName(tbl *catalog.Table, qualified bool) string {
	if !catalog.TableHasToastRelation(tbl) {
		return ""
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return ""
	}
	name, ok := im.ToastRelName(tbl.ToastIndexOID(), catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	if !ok {
		return ""
	}
	if qualified {
		return name
	}
	if dot := indexOfDot(name); dot >= 0 {
		return name[dot+1:]
	}
	return name
}
