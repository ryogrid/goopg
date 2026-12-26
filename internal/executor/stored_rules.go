package executor

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/storage"
)

// storedRule is a pg_rewrite row that holds a query tree over a table which is
// about to lose a column, with the action it needs then.
type storedRule struct {
	row    Row
	action string
}

// storedRulesOver finds the rules whose query trees read tbl, those of views
// that goopg cannot use included: PostgreSQL would go on with them and read
// other columns. A rule that uses the column refuses the drop
// (reportDependentObjects, dependency.c).
func storedRulesOver(ctx *Context, tbl *catalog.Table, drop int) ([]storedRule, error) {
	if !catalogHeapSyncAvailable(ctx) {
		return nil, nil
	}
	for _, c := range tbl.Columns {
		if nodes.IsOutOfLine(c.StoredExpr) {
			return nil, outOfLineError(tbl, "column "+c.Name)
		}
	}
	for _, c := range tbl.NamedChecks {
		if nodes.IsOutOfLine(c.StoredExpr) {
			return nil, outOfLineError(tbl, "constraint "+c.Name)
		}
	}
	rel := pgRewriteRel(ctx)
	cols := PGRewriteColumnsPG18()
	mentions := []byte(fmt.Sprintf(":relid %d ", tbl.OID))
	var out []storedRule
	var failed error
	stampCatalogRowsTuple(ctx, rel, storage.InvalidTransactionID, func(ht storage.HeapTuple) bool {
		const typeOffset = pgRewriteEvClassOffset + 4 // ev_type, ev_enabled, is_instead
		if failed != nil || len(ht.Data) < typeOffset+3 {
			return false
		}
		class := binary.LittleEndian.Uint32(ht.Data[pgRewriteEvClassOffset:])
		if class < catalog.FirstUserOID {
			return false
		}
		data := bytes.Clone(ht.Data)
		row := make(Row, len(cols))
		err := DecodeRowIntoMctxPGTuple(row, cols, data, bytes.Clone(ht.Bitmap), int(ht.Header.Infomask2&storage.HeapNattsMask), nil)
		if err != nil {
			failed = fmt.Errorf("a rule of relation %d cannot be read: %w", class, err)
			return false
		}
		action := row[7].StringValue()
		if nodes.IsOutOfLine(action) {
			if dependsOnTable(ctx, uint32(row[0].Int), tbl.OID) {
				failed = outOfLineError(tbl, "a view or rule")
			}
			return false
		}
		if !strings.HasPrefix(action, "({") || !bytes.Contains([]byte(action), mentions) {
			return false
		}
		if class == tbl.OID && row[6].StringValue() != "<>" {
			failed = &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot drop a column of table %s, which has a rule with a condition", tbl.Name)}
			return false
		}
		renumbered, used, err := nodes.RenumberRule(action, tbl.OID, drop+1)
		if err != nil {
			failed = err
			return false
		}
		if used {
			failed = columnUsedByRule(ctx, tbl, drop, class, row[1].StringValue())
			return false
		}
		row[3], row[4] = NewIntDatum(int64(data[typeOffset])), NewIntDatum(int64(data[typeOffset+1]))
		out = append(out, storedRule{row, renumbered})
		return false
	})
	return out, failed
}

// viewStoredAsTree reports whether the query of view is a node tree in
// pg_rewrite, not SQL text.
func viewStoredAsTree(ctx *Context, view uint32) bool {
	if !catalogHeapSyncAvailable(ctx) {
		return false
	}
	cols := PGRewriteColumnsPG18()
	tree := false
	stampCatalogRowsTuple(ctx, pgRewriteRel(ctx), storage.InvalidTransactionID, func(ht storage.HeapTuple) bool {
		if len(ht.Data) < pgRewriteEvClassOffset+4 || binary.LittleEndian.Uint32(ht.Data[pgRewriteEvClassOffset:]) != view {
			return false
		}
		row := make(Row, len(cols))
		err := DecodeRowIntoMctxPGTuple(row, cols, bytes.Clone(ht.Data), bytes.Clone(ht.Bitmap), int(ht.Header.Infomask2&storage.HeapNattsMask), nil)
		if err == nil && row[1].StringValue() == viewRuleName {
			action := row[7].StringValue()
			tree = strings.HasPrefix(action, "({") || nodes.IsOutOfLine(action)
		}
		return false
	})
	return tree
}

// dependsOnTable asks the pg_depend rows that PostgreSQL wrote for a rule.
func dependsOnTable(ctx *Context, rule, table uint32) bool {
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: pgDependRelOID, Fork: storage.MainFork}
	found := false
	stampCatalogRows(ctx, rel, storage.InvalidTransactionID, func(data []byte) bool {
		found = found || len(data) >= 20 && binary.LittleEndian.Uint32(data) == pgRewriteRelOID &&
			binary.LittleEndian.Uint32(data[4:]) == rule && binary.LittleEndian.Uint32(data[16:]) == table
		return false
	})
	return found
}

func outOfLineError(tbl *catalog.Table, what string) error {
	return &ExecError{Code: "0A000",
		Message: fmt.Sprintf("cannot drop a column of table %s", tbl.Name),
		Detail:  fmt.Sprintf("The expression of %s is too long for goopg to change it.", what)}
}

// columnUsedByRule is the error for a column that the rule of relation class
// reads. goopg does not drop the view on CASCADE.
func columnUsedByRule(ctx *Context, tbl *catalog.Table, drop int, class uint32, rule string) error {
	user := fmt.Sprintf("rule %s on relation %d", rule, class)
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if t, ok := im.LookupTableByOID(class, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); ok {
			switch {
			case rule != viewRuleName:
				user = fmt.Sprintf("rule %s on table %s", rule, t.Name)
			case t.IsMatView:
				user = "materialized view " + t.Name
			default:
				user = "view " + t.Name
			}
		}
	}
	return &ExecError{Code: "2BP01",
		Message: fmt.Sprintf("cannot drop column %s of table %s because other objects depend on it", tbl.Columns[drop].Name, tbl.Name),
		Detail:  fmt.Sprintf("%s depends on column %s of table %s", user, tbl.Columns[drop].Name, tbl.Name),
		Hint:    "Drop the dependent objects first."}
}

// rewriteStoredRules writes the rules of storedRulesOver with their new actions.
func rewriteStoredRules(ctx *Context, rules []storedRule) error {
	im, _ := underlyingInMemory(ctx.Catalog)
	for _, r := range rules {
		oid, class := uint32(r.row[0].Int), uint32(r.row[2].Int)
		if im != nil && r.row[1].StringValue() == viewRuleName {
			if view, ok := im.LookupTableByOID(class, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); ok && strings.HasPrefix(view.ViewDef, "({") {
				old := view.ViewDef
				recordCatalogUndo(ctx, func() { view.ViewDef = old })
				view.ViewDef = r.action
			}
		}
		if im != nil && r.row[1].StringValue() != viewRuleName {
			if t, ok := im.LookupTableByOID(class, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); ok {
				rules := slices.Clone(t.Rules)
				for i := range rules {
					if rules[i].OID == oid {
						rules[i].Action = r.action
					}
				}
				old := t.Rules
				recordCatalogUndo(ctx, func() { t.Rules = old })
				t.Rules = rules
			}
		}
		if err := ctx.MaterializeWriterXID(); err != nil {
			return err
		}
		for _, db := range tableCatalogDBOids(ctx) {
			rel := storage.RelFileNode{DBOid: db, RelOid: pgRewriteRelOID, Fork: storage.MainFork}
			stampCatalogRows(ctx, rel, ctx.Tx.XID, func(data []byte) bool {
				return len(data) >= 4 && binary.LittleEndian.Uint32(data) == oid
			})
		}
		r.row[7] = NewStringDatum(r.action)
		tid, err := writeHeapRowCanonical(ctx, pgRewriteRel(ctx), PGRewriteColumnsPG18(), r.row)
		if err != nil {
			return err
		}
		if err := insertPgRewriteRelRulenameIndexEntry(ctx, class, r.row[1].StringValue(), tid); err != nil {
			return err
		}
		if err := insertPgRewriteOidIndexEntry(ctx, oid, tid); err != nil {
			return err
		}
	}
	return nil
}
