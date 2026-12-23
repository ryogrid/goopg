package executor

import (
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// renumberedCatalogs says for each catalog column that holds column numbers how
// renumberAttributes follows a DROP COLUMN.
var renumberedCatalogs = map[string]string{
	"pg_attribute.attnum":            "written from the table",
	"pg_attribute.attacl":            "InMemory.RemoveColumnACL, written with pg_attribute",
	"pg_attrdef.adnum":               "written from the table",
	"pg_attrdef.adbin":               "renumberStoredExprs, if it is a node tree",
	"pg_constraint.conbin":           "renumberStoredExprs, if it is a node tree",
	"pg_index.indexprs":              "renumberStoredExprs, if it is a node tree",
	"pg_index.indpred":               "renumberStoredExprs, if it is a node tree",
	"pg_constraint.conkey":           "written from the table",
	"pg_constraint.confkey":          "rows of the foreign keys that reference the table",
	"pg_constraint.confdelsetcols":   "written from the table",
	"pg_depend.refobjsubid":          "sequences owned by a column",
	"pg_description.objsubid":        "InMemory.SetComment",
	"pg_index.indkey":                "rows of the table's indexes",
	"pg_partitioned_table.partattrs": "written from the table",
	"pg_publication_rel.prattrs":     "rows of the publications with a column list",
	"pg_rewrite.ev_action":           "rules stored as query trees",
	"pg_statistic.staattnum":         "rows of the columns behind the dropped one",
	"pg_statistic_ext.stxkeys":       "rows of the statistics objects",
	"pg_statistic_ext.stxexprs":      "renumberStoredExprs, if it is a node tree",
	"pg_statistic_ext_data":          "deleted, ANALYZE builds them",
	"pg_trigger.tgattr":              "no rows yet, computed from the column names",
}

// renumberAttributes follows a column out of tbl. PostgreSQL leaves the number
// of a dropped column unused (RemoveAttributeById); goopg takes the column out
// of the rows, and those behind it move up by one. Whatever stores a column by
// its number has to move with them, or it means another column: at once if
// goopg reads it that way, else after a restart. tbl.Columns is already the
// new list; the columns up to drop have kept their numbers.
//
// renumberedCatalogs names the catalogs concerned.
func (o *ddlOp) renumberAttributes(tbl *catalog.Table, drop int) error {
	ctx := o.ctx
	gone, last := int16(drop+1), int16(len(tbl.Columns)+1)
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	renumberStoredExprs(ctx, tbl, drop+1)
	im, isIM := underlyingInMemory(ctx.Catalog)
	if isIM {
		recordCatalogUndo(ctx, im.RemoveColumnACL(tbl.OID, gone, last))
		var comments []string
		for n := gone; n <= last; n++ {
			c, _ := im.GetComment(catalog.RelationRelationId, tbl.OID, int32(n), dbOid)
			comments = append(comments, c)
		}
		recordCatalogUndo(ctx, func() {
			for i, c := range comments {
				im.SetComment(catalog.RelationRelationId, tbl.OID, int32(gone)+int32(i), c, dbOid)
			}
		})
		for i := range comments {
			next := ""
			if i+1 < len(comments) {
				next = comments[i+1]
			}
			im.SetComment(catalog.RelationRelationId, tbl.OID, int32(gone)+int32(i), next, dbOid)
		}
	}
	// pg_class, pg_attribute, pg_attrdef, pg_partitioned_table and the table's
	// own pg_constraint rows are written from tbl.
	if err := o.syncConstraintCatalogRow(tbl); err != nil {
		return err
	}
	if err := o.rewriteTableIndexRows(tbl); err != nil {
		return err
	}
	if err := o.removeColumnFromStatistics(tbl, drop); err != nil {
		return err
	}
	if !isIM || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	moved := func(columns []string) bool {
		return slices.ContainsFunc(tbl.Columns[drop:], func(c catalog.Column) bool {
			return slices.ContainsFunc(columns, func(name string) bool { return strings.EqualFold(name, c.Name) })
		})
	}
	for _, st := range im.StatisticsObjectsForTable(tbl.OID) {
		if !moved(st.Columns) && st.StoredExprs == "" {
			continue
		}
		stampStatisticExtRows(ctx, st.OID, ctx.Tx.XID)
		if err := syncStatisticExtRow(ctx, st); err != nil {
			return err
		}
		// The numbers are inside the pg_ndistinct and pg_dependencies values
		// too; ANALYZE builds them again.
		stampStatisticExtDataRows(ctx, st.OID, ctx.Tx.XID)
	}
	for _, t := range im.AllTables(dbOid) {
		if t == tbl {
			continue
		}
		for _, fk := range t.ForeignKeys {
			if im.LookupTableByNameAnySchema(fk.RefTable, dbOid) != tbl {
				continue
			}
			if err := o.resyncForeignKeyCatalogRow(t, fk); err != nil {
				return err
			}
		}
	}
	if ctx.PubSub != nil {
		for _, pub := range ctx.PubSub.PublicationsForDBOid(dbOid) {
			for name, columns := range pub.Columns {
				if !moved(columns) || publicationTable(im, ctx, name) != tbl {
					continue
				}
				deletePublicationMemberRows(ctx, pub.OID, []string{name})
				if err := writePublicationMemberRowsFor(ctx, pub, []string{name}); err != nil {
					return err
				}
			}
		}
	}
	if err := o.renumberOwnedSequences(tbl, drop); err != nil {
		return err
	}
	return o.renumberViewRules(im, tbl)
}

// removeColumnFromStatistics takes the column out of the planner statistics
// and gives the pg_statistic rows of those behind it their new numbers.
func (o *ddlOp) removeColumnFromStatistics(tbl *catalog.Table, drop int) error {
	ctx, old := o.ctx, tbl.Stats
	if old == nil {
		return nil
	}
	without := func(cols []catalog.ColumnStats) []catalog.ColumnStats {
		if drop >= len(cols) {
			return cols
		}
		return slices.Delete(slices.Clone(cols), drop, drop+1)
	}
	st := *old
	st.Columns, st.InhColumns = without(old.Columns), without(old.InhColumns)
	recordCatalogUndo(ctx, func() { tbl.Stats = old })
	tbl.Stats = &st
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := removeStatisticsFrom(ctx, tbl.OID, int16(drop+1)); err != nil {
		return err
	}
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: catalog.StatisticRelationId, Fork: storage.MainFork}
	for i := drop; i < len(tbl.Columns); i++ {
		for _, s := range []struct {
			cols []catalog.ColumnStats
			inh  bool
		}{{st.Columns, false}, {st.InhColumns, true}} {
			if i >= len(s.cols) || reflect.ValueOf(s.cols[i]).IsZero() {
				continue
			}
			if err := writeColumnStatRow(ctx, rel, pgStatisticColumnsPG18(), tbl, tbl.Columns[i], s.cols[i], s.inh); err != nil {
				return err
			}
		}
	}
	return nil
}

// renumberOwnedSequences writes the pg_depend rows that tie sequences to the
// columns behind the dropped one.
func (o *ddlOp) renumberOwnedSequences(tbl *catalog.Table, drop int) error {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	written := false
	for i := drop; i < len(tbl.Columns); i++ {
		for _, name := range sequencesOwnedByColumn(tbl, tbl.Columns[i].Name, dbOid) {
			seq := resolveSeqCatalogTable(o.ctx, name, dbOid)
			if seq == nil {
				continue
			}
			deptype := "a"
			if tbl.Columns[i].IdentityColumn {
				deptype = "i"
			}
			if err := writeSequenceOwnedByDependRow(o.ctx, seq.OID, tbl.OID, int32(i+1), deptype); err != nil {
				return err
			}
			written = true
		}
	}
	if written {
		mirrorDependCatalogFiles(o.ctx)
	}
	return nil
}

// renumberViewRules writes the rules of the views over tbl again that are
// stored as query trees: their Vars hold column numbers.
func (o *ddlOp) renumberViewRules(im *catalog.InMemory, tbl *catalog.Table) error {
	ctx := o.ctx
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	for _, name := range viewsDependingOnTable(im, parser.ObjectName{Schema: tbl.Schema, Name: tbl.Name}, dbOid) {
		view, ok := im.LookupTable(name, dbOid)
		if !ok || !view.RuleIsCanonical {
			continue
		}
		action, canonical := canonicalViewEvAction(ctx, view, view.ViewDef)
		if !canonical {
			continue // it uses the dropped column
		}
		if strings.HasPrefix(view.ViewDef, "({") {
			old := view.ViewDef
			recordCatalogUndo(ctx, func() { view.ViewDef = old })
			view.ViewDef = action
		}
		for _, db := range tableCatalogDBOids(ctx) {
			stampViewRewriteRows(ctx, db, view.OID, ctx.Tx.XID)
		}
		if err := writeViewRewriteRow(ctx, view, action); err != nil {
			return err
		}
	}
	return nil
}
