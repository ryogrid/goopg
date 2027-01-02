package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// PRIMARY KEY / UNIQUE (… , period WITHOUT OVERLAPS) — a temporal key
// (M0110-0001j). PostgreSQL backs it with a GiST index whose last column uses
// the overlaps operator and the others equality (conexclop {=, &&},
// conperiod, indisexclusion), and checks it as an exclusion constraint
// (check_exclusion_or_unique_constraint) after ExecWithoutOverlapsNotEmpty.
// goopg's GiST indexes have no storage, so the check scans the heap, as the
// GiST overlap exclusion on box does (checkGistOverlapExclusion).

// checkWithoutOverlapsKey is transformIndexConstraint's and
// ComputeIndexAttrs' validation of a WITHOUT OVERLAPS key.
func (o *ddlOp) checkWithoutOverlapsKey(tbl *catalog.Table, cols []string, pos int) error {
	if len(cols) < 2 {
		return &ExecError{Code: "42601", Message: "constraint using WITHOUT OVERLAPS needs at least two columns"}
	}
	for i, name := range cols {
		col, ok := o.ctx.Catalog.LookupColumn(tbl, name)
		if !ok {
			continue // reported as "named in key does not exist" elsewhere
		}
		if newRangeCalc(o.ctx, columnTypeName(o.ctx, col.Type)) != nil {
			continue
		}
		if i == len(cols)-1 {
			return &ExecError{Code: "42804", Pos: pos, Message: fmt.Sprintf("column %q in WITHOUT OVERLAPS is not a range or multirange type", name)}
		}
		// The equality columns need a GiST operator class with an equality
		// strategy; without btree_gist only the range and multirange ones
		// have it.
		typ := functionCatalog(o.ctx).FormatTypeBE(recordTypeOID(functionCatalog(o.ctx), col.Type))
		if opfamily := gistOpfamilyOf(col.Type.Name); opfamily != "" {
			return &ExecError{Code: "42704", Message: "could not identify an equality operator for type " + typ,
				Detail: fmt.Sprintf("There is no suitable operator in operator family %q for access method \"gist\".", opfamily)}
		}
		return &ExecError{Code: "42704", Message: fmt.Sprintf("data type %s has no default operator class for access method \"gist\"", typ),
			Hint: "You must specify an operator class for the index or define a default operator class for the data type."}
	}
	return nil
}

// gistOpfamilyOf names the default GiST operator family of a built-in type
// whose family has no equality strategy, "" for the others.
func gistOpfamilyOf(typ string) string {
	switch strings.ToLower(typ) {
	case "box":
		return "box_ops"
	case "point":
		return "point_ops"
	case "polygon":
		return "poly_ops"
	case "circle":
		return "circle_ops"
	case "tsvector":
		return "tsvector_ops"
	case "tsquery":
		return "tsquery_ops"
	}
	return ""
}

// createWithoutOverlapsIndex makes the GiST index of a WITHOUT OVERLAPS key:
// unique, primary for a PRIMARY KEY, the constraint's own index.
func (o *ddlOp) createWithoutOverlapsIndex(pos int, name parser.ObjectName, tbl *catalog.Table, k parser.TableConstraintDef) error {
	if err := o.checkWithoutOverlapsKey(tbl, k.Columns, pos); err != nil {
		return err
	}
	tsOID, err := resolveTablespaceClause(o.ctx, pos, k.IndexTablespace)
	if err != nil {
		return err
	}
	idx, err := o.ctx.Catalog.CreateIndex(name, tbl, k.Columns, true, "gist", k.IsPrimary, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return &ExecError{Code: "42P07", Pos: pos, Message: err.Error()}
		}
		return &ExecError{Code: "XX000", Pos: pos, Message: err.Error()}
	}
	idx.IsConstraint = true
	idx.WithoutOverlaps = true
	idx.IncludeColumns = k.IncludeColumns
	idx.Tablespace = tsOID
	idx.Deferrable, idx.InitiallyDeferred = k.Deferrable, k.InitiallyDeferred
	if sess, ok := o.ctx.Session.(*BasicSession); ok {
		sess.RecordDDLCreate(DDLUndoEntry{Name: name, RelOID: idx.OID, IsIndex: true})
	}
	if catalogHeapSyncAvailable(o.ctx) {
		if err := syncIndexToCatalogHeap(o.ctx, idx); err != nil {
			return fmt.Errorf("DDL catalog sync: %w", err)
		}
	}
	return nil
}

// withoutOverlapsKey is the new row's key: the values of the index columns,
// nil when one is NULL (no row conflicts with it).
func withoutOverlapsKey(ctx *Context, tbl *catalog.Table, idx *catalog.Index, cols []catalog.Column, row Row) ([]spans, []int, error) {
	out := make([]spans, len(idx.Columns))
	at := make([]int, len(idx.Columns))
	calcs := make([]*rangeCalc, len(idx.Columns))
	null := false
	for i, name := range idx.Columns {
		ci := -1
		for j := range cols {
			if cols[j].Name == name {
				ci = j
				break
			}
		}
		if ci < 0 || ci >= len(row) {
			return nil, nil, nil
		}
		if calcs[i] = newRangeCalc(ctx, columnTypeName(ctx, cols[ci].Type)); calcs[i] == nil {
			return nil, nil, nil
		}
		at[i] = ci
		null = null || row[ci].IsNull()
	}
	if null {
		return nil, at, nil // at is complete: the caller still checks the period for empty
	}
	for i := range idx.Columns {
		s, err := calcs[i].spansOf(row[at[i]])
		if err != nil {
			return nil, nil, err
		}
		out[i] = s
	}
	return out, at, nil
}

// checkWithoutOverlaps checks row against the rows already in tbl: none may
// be equal in the leading columns and overlap in the last one.
func checkWithoutOverlaps(ctx *Context, tbl *catalog.Table, idx *catalog.Index, cols []catalog.Column, row Row, rel storage.RelFileNode, pos int) error {
	key, at, err := withoutOverlapsKey(ctx, tbl, idx, cols, row)
	if err != nil || at == nil {
		return err
	}
	last := len(idx.Columns) - 1
	if key == nil {
		if !row[at[last]].IsNull() {
			if s, err := newRangeCalc(ctx, columnTypeName(ctx, cols[at[last]].Type)).spansOf(row[at[last]]); err == nil && len(s) == 0 {
				return emptyWithoutOverlaps(idx, tbl)
			}
		}
		return nil // a NULL key column: = and && are NULL, nothing conflicts
	}
	if len(key[last]) == 0 {
		return emptyWithoutOverlaps(idx, tbl)
	}
	// The heap columns the index columns name, for the rows already there.
	heapAt := make([]int, len(idx.Columns))
	for i, name := range idx.Columns {
		heapAt[i] = -1
		for j := range tbl.Columns {
			if tbl.Columns[j].Name == name {
				heapAt[i] = j
				break
			}
		}
		if heapAt[i] < 0 {
			return nil
		}
	}
	holds := func(h *storage.HeapTupleHeader) bool { return tupleHoldsUniqueKey(ctx, *h) }
	var own storage.ItemPointer
	detail := func(old Row) string {
		return buildWithoutOverlapsDetail(ctx, idx, cols, row, tbl, old)
	}
	once := func() error {
		return scanHeap(ctx, rel, tbl.Columns, holds, func(ptr storage.ItemPointer, tup storage.HeapTuple, old Row) (bool, error) {
			if own.Offset != 0 && ptr == own {
				return false, nil
			}
			oldKey, _, err := withoutOverlapsKey(ctx, tbl, idx, tbl.Columns, old)
			if err != nil || oldKey == nil {
				return false, err
			}
			for i := range last {
				if c, err := spansCmp(key[i], oldKey[i]); err != nil || c != 0 {
					return false, err
				}
			}
			if ok, err := spansOverlap(nil, key[last], oldKey[last]); err != nil || !ok {
				return false, err
			}
			noteExclusionHolder(ctx, tup.Header, ptr, rel)
			return true, (&ExecError{
				Code:    "23P01",
				Pos:     pos,
				Message: fmt.Sprintf("conflicting key value violates exclusion constraint %q", idx.Name),
				Detail:  detail(old),
			}).aboutConstraint(tbl, idx.Name)
		})
	}
	// Overlapping keys are not equal, so the whole index is one stripe.
	p := beginUniqueProbe(ctx, idx, cols, nil)
	p.check = func() error { return waitForKeyHolders(ctx, once) }
	if err := p.check(); err != nil {
		return err
	}
	p.free, p.own = func() bool { return once() == nil }, &own
	keepUniqueProbe(ctx, row, p)
	return nil
}

func emptyWithoutOverlaps(idx *catalog.Index, tbl *catalog.Table) error {
	return &ExecError{Code: "23514", Message: fmt.Sprintf("empty WITHOUT OVERLAPS value found in column %q in relation %q",
		idx.Columns[len(idx.Columns)-1], tbl.Name)}
}

// buildWithoutOverlapsDetail is the DETAIL of a conflict: the new key and
// the existing one.
func buildWithoutOverlapsDetail(ctx *Context, idx *catalog.Index, cols []catalog.Column, row Row, tbl *catalog.Table, old Row) string {
	names := make([]string, len(idx.Columns))
	newVals := make([]string, len(idx.Columns))
	oldVals := make([]string, len(idx.Columns))
	for i, name := range idx.Columns {
		names[i] = pgQuoteIdent(name)
		for j := range cols {
			if cols[j].Name == name && j < len(row) && !row[j].IsNull() {
				newVals[i] = detailValueText(ctx, cols[j].Type, row[j])
			}
		}
		for j := range tbl.Columns {
			if tbl.Columns[j].Name == name && j < len(old) && !old[j].IsNull() {
				oldVals[i] = detailValueText(ctx, tbl.Columns[j].Type, old[j])
			}
		}
	}
	list := strings.Join(names, ", ")
	return fmt.Sprintf("Key (%s)=(%s) conflicts with existing key (%s)=(%s).", list, strings.Join(newVals, ", "), list, strings.Join(oldVals, ", "))
}

// addWithoutOverlapsIndex is ALTER TABLE ADD PRIMARY KEY / UNIQUE (…
// WITHOUT OVERLAPS): the index, then the check of the rows already there
// that check_exclusion_constraint makes while the index is built.
func (o *ddlOp) addWithoutOverlapsIndex(tbl *catalog.Table, act parser.AlterTableAction, name parser.ObjectName, primary bool) error {
	k := parser.TableConstraintDef{Name: name.Name, Columns: act.Columns, IncludeColumns: act.IncludeColumns, IsPrimary: primary,
		Deferrable: act.Deferrable, InitiallyDeferred: act.InitiallyDeferred, IndexTablespace: act.IndexTablespace, WithoutOverlaps: true}
	if err := o.createWithoutOverlapsIndex(act.Pos(), name, tbl, k); err != nil {
		return err
	}
	idx, ok := o.ctx.Catalog.LookupIndex(name, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	if !ok {
		return nil
	}
	// index_build inserts every row (ExecWithoutOverlapsNotEmpty on each),
	// then IndexCheckExclusion rescans the heap in order: the first row with
	// a conflict is the "new" key of the message, the row it meets the other.
	type seen struct {
		key []spans
		row Row
	}
	var rows []seen
	last := len(idx.Columns) - 1
	if err := o.forEachLiveRow(tbl, func(row Row, _ string) error {
		key, at, err := withoutOverlapsKey(o.ctx, tbl, idx, tbl.Columns, row)
		if err != nil || at == nil {
			return err
		}
		if v := row[at[last]]; !v.IsNull() {
			if s, err := newRangeCalc(o.ctx, columnTypeName(o.ctx, tbl.Columns[at[last]].Type)).spansOf(v); err == nil && len(s) == 0 {
				return emptyWithoutOverlaps(idx, tbl)
			}
		}
		if key != nil {
			rows = append(rows, seen{key, cloneRowOwned(row)})
		}
		return nil
	}); err != nil {
		return err
	}
	for a := range rows {
		for b := range rows {
			if a == b {
				continue
			}
			conflict := true
			for i := range last {
				if c, err := spansCmp(rows[a].key[i], rows[b].key[i]); err != nil || c != 0 {
					conflict = false
					break
				}
			}
			if !conflict {
				continue
			}
			if ok, err := spansOverlap(nil, rows[a].key[last], rows[b].key[last]); err != nil || !ok {
				continue
			}
			d := buildWithoutOverlapsDetail(o.ctx, idx, tbl.Columns, rows[a].row, tbl, rows[b].row)
			return (&ExecError{Code: "23P01", Message: fmt.Sprintf("could not create exclusion constraint %q", idx.Name),
				Detail: strings.Replace(d, "conflicts with existing key", "conflicts with key", 1)}).aboutConstraint(tbl, idx.Name)
		}
	}
	return nil
}
