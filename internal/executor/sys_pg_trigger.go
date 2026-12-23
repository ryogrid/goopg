package executor

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// Triggers as pg_trigger heap rows (commands/trigger.c), handled like the
// policies in sys_pg_policy.go: CREATE and DROP TRIGGER write or delete one row,
// every other change of the table writes all of them with its other rows.

const pgTriggerRelOID = 2620

// PGTriggerColumnsPG18 mirrors FormData_pg_trigger. Exported for the reload.
func PGTriggerColumnsPG18() []catalog.Column {
	col := func(name, typ string) catalog.Column {
		return catalog.Column{Name: name, Type: catalog.Type{Name: typ}}
	}
	return []catalog.Column{
		col("oid", "oid"), col("tgrelid", "oid"), col("tgparentid", "oid"), col("tgname", "name"),
		col("tgfoid", "oid"), col("tgtype", "int2"), col("tgenabled", "char"), col("tgisinternal", "bool"),
		col("tgconstrrelid", "oid"), col("tgconstrindid", "oid"), col("tgconstraint", "oid"),
		col("tgdeferrable", "bool"), col("tginitdeferred", "bool"), col("tgnargs", "int2"),
		col("tgattr", "int2vector"), col("tgargs", "bytea"), col("tgqual", "pg_node_tree"),
		col("tgoldtable", "name"), col("tgnewtable", "name"),
	}
}

func pgTriggerRel(dbOid uint32) storage.RelFileNode {
	return storage.RelFileNode{DBOid: dbOid, RelOid: pgTriggerRelOID, Fork: storage.MainFork}
}

// writeTriggerRow writes one trigger of tbl.
func writeTriggerRow(ctx *Context, tbl *catalog.Table, t *catalog.Trigger) error {
	if t.StoredWhen == "" && t.WhenExpr != nil {
		tree, err := encodeTriggerWhen(ctx, tbl, t.WhenExpr, t.WhenSQL)
		if err != nil {
			return err
		}
		t.StoredWhen = tree
	}
	if t.FuncOID == 0 {
		if r := lookupTriggerRoutine(ctx, t); r != nil {
			t.FuncOID = r.OID
		}
	}
	attrs := make([]int16, len(t.UpdateColumns))
	for i, c := range t.UpdateColumns {
		attrs[i] = int16(columnNumber(tbl, c) + 1)
		if attrs[i] == 0 {
			return fmt.Errorf("trigger %q: table %q has no column %q", t.Name, tbl.Name, c)
		}
	}
	constraint := uint32(0)
	if t.IsConstraint || t.Internal {
		constraint = t.ConstraintOID
	}
	name := func(s string) Datum {
		if s == "" {
			return NullDatum
		}
		return NewStringDatum(s)
	}
	when := NullDatum
	if t.StoredWhen != "" {
		when = nodeTreeDatum(t.StoredWhen)
	}
	row := Row{
		NewIntDatum(int64(t.OID)), NewIntDatum(int64(tbl.OID)), NewIntDatum(int64(t.ParentOID)), NewStringDatum(t.Name),
		NewIntDatum(int64(t.FuncOID)), NewIntDatum(int64(t.TGType())), NewStringDatum(string(t.FireMode())), NewBoolDatum(t.Internal),
		NewIntDatum(int64(t.ConstrRelOID)), NewIntDatum(int64(t.ConstrIndOID)), NewIntDatum(int64(constraint)),
		NewBoolDatum(t.Deferrable), NewBoolDatum(t.InitDeferred), NewIntDatum(int64(len(t.Args))),
		NewBytesDatum(pgInt2VectorBytes(attrs)), NewBytesDatum(t.TGArgs()), when,
		name(t.OldTransitionTable), name(t.NewTransitionTable),
	}
	_, err := writeHeapRowCanonical(ctx, pgTriggerRel(tableCatalogHeapDBOid(ctx)), PGTriggerColumnsPG18(), row)
	return err
}

// writeTriggerRows writes all triggers of tbl.
func writeTriggerRows(ctx *Context, tbl *catalog.Table) error {
	for _, list := range [][]catalog.Trigger{tbl.Triggers, tbl.InternalTriggers} {
		for i := range list {
			if err := writeTriggerRow(ctx, tbl, &list[i]); err != nil {
				return fmt.Errorf("pg_trigger %q: %w", list[i].Name, err)
			}
		}
	}
	return nil
}

func stampTriggerRowsOfTable(ctx *Context, dbOid, relOID uint32, xmax storage.TransactionID) {
	stampCatalogRows(ctx, pgTriggerRel(dbOid), xmax, func(data []byte) bool {
		return len(data) >= 8 && binary.LittleEndian.Uint32(data[4:8]) == relOID
	})
}

// replaceTriggerRows writes the pg_trigger rows of tbl anew.
func replaceTriggerRows(ctx *Context, tbl *catalog.Table) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampTriggerRowsOfTable(ctx, tableCatalogHeapDBOid(ctx), tbl.OID, ctx.Tx.XID)
	return writeTriggerRows(ctx, tbl)
}

// encodeTriggerWhen is tgqual for a WHEN condition. sql is its text as written,
// "" when unknown.
func encodeTriggerWhen(ctx *Context, tbl *catalog.Table, e parser.Expr, sql string) (string, error) {
	text := triggerWhenSQL(e, sql)
	if rel, ok := relationInfoForTable(ctx.Catalog, tbl); ok {
		names := make([]string, len(tbl.Columns))
		for i, c := range tbl.Columns {
			names[i] = c.Name
		}
		if tree, ok := nodes.EncodeTriggerQual(e, rel); ok {
			if back, _, err := nodes.DecodeTriggerQual(tree, names); err == nil && defaultExprToSQL(back) == text {
				return tree, nil
			}
		}
	}
	if back, err := parser.ParseExpr(text); err != nil || !sameParse(reflect.ValueOf(&back), reflect.ValueOf(&e)) {
		return "", &ExecError{Code: "0A000", Message: "this WHEN condition of a trigger is not supported", Detail: "WHEN (" + text + ")"}
	}
	return nodes.EncodeTriggerQualText(text), nil
}

// triggerWhenSQL deparses a WHEN condition, or returns it as written where
// goopg cannot deparse it.
func triggerWhenSQL(e parser.Expr, sql string) string {
	text := defaultExprToSQL(e)
	if sql != "" {
		if back, err := parser.ParseExpr(text); err != nil || !sameParse(reflect.ValueOf(&back), reflect.ValueOf(&e)) {
			return sql
		}
	}
	return text
}

// Trigger functions of PostgreSQL that goopg has no code for.
var builtinTriggerFunctions = map[string]uint32{
	"suppress_redundant_updates_trigger": 1291,
	"tsvector_update_trigger":            3752,
	"tsvector_update_trigger_column":     3753,
}

const uniqueKeyRecheckOID = 1250

// IsConstraintTriggerFunction reports unique_key_recheck and the RI_FKey_*
// functions, whose work goopg does from pg_constraint.
func IsConstraintTriggerFunction(oid uint32) bool {
	return oid == uniqueKeyRecheckOID || oid >= 1644 && oid <= 1655
}

// BuiltinTriggerFunctionName returns "" for another function.
func BuiltinTriggerFunctionName(oid uint32) string {
	for name, f := range builtinTriggerFunctions {
		if f == oid {
			return name
		}
	}
	return ""
}

// triggerFunction looks up the function of CREATE TRIGGER.
func triggerFunction(ctx *Context, name parser.ObjectName) (oid uint32, r *catalog.Routine, err error) {
	if name.Schema == "" || name.Schema == "pg_catalog" {
		if oid := builtinTriggerFunctions[name.Name]; oid != 0 {
			return oid, nil, nil
		}
	}
	rs := routineRegistry(ctx)
	if rs == nil {
		return 0, nil, nil
	}
	found := slices.DeleteFunc(rs.LookupByName(name), func(r *catalog.Routine) bool { return len(r.ArgTypes) > 0 })
	if len(found) == 0 {
		return 0, nil, &ExecError{Code: "42883", Message: fmt.Sprintf("function %s() does not exist", name.String())}
	}
	r = found[0]
	if name.Schema == "" && len(found) > 1 {
		for _, schema := range slices.Backward(lockTableSearchSchemas(ctx)) {
			for _, f := range found {
				if f.Schema == schema {
					r = f
				}
			}
		}
	}
	return r.OID, r, nil
}

// missingTriggerFunction is the error of firing a trigger whose function goopg
// does not have.
func missingTriggerFunction(t *catalog.Trigger) error {
	name := t.FuncName
	if builtin := BuiltinTriggerFunctionName(t.FuncOID); builtin != "" {
		return &ExecError{Code: "0A000", Message: fmt.Sprintf("trigger function %s is not supported", builtin)}
	}
	if t.FuncSchema != "" {
		name = t.FuncSchema + "." + name
	}
	return &ExecError{Code: "42883", Message: fmt.Sprintf("function %s() does not exist", name),
		Detail: fmt.Sprintf("It is the function of trigger %s.", t.Name)}
}

// removeTriggers takes the triggers for which gone holds from tbl and from
// pg_trigger.
func removeTriggers(ctx *Context, tbl *catalog.Table, gone func(*catalog.Trigger) bool) error {
	was, wasInternal := tbl.Triggers, tbl.InternalTriggers
	keep := func(list []catalog.Trigger) []catalog.Trigger {
		return slices.DeleteFunc(slices.Clone(list), func(t catalog.Trigger) bool { return gone(&t) })
	}
	triggers, internal := keep(was), keep(wasInternal)
	if len(triggers) == len(was) && len(internal) == len(wasInternal) {
		return nil
	}
	recordCatalogUndo(ctx, func() { tbl.Triggers, tbl.InternalTriggers = was, wasInternal })
	tbl.Triggers, tbl.InternalTriggers = triggers, internal
	var dropped []dependObject
	for _, t := range slices.Concat(was, wasInternal) {
		if gone(&t) {
			dropped = append(dropped, dependObject{class: pgTriggerRelOID, oid: t.OID})
		}
	}
	if err := dropDependRows(ctx, dropped...); err != nil {
		return err
	}
	return replaceTriggerRows(ctx, tbl)
}

// removeInternalTriggers drops the kept rows of dropped constraints, which are
// on both tables of a foreign key.
func removeInternalTriggers(ctx *Context, gone func(*catalog.Trigger) bool) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	for _, t := range im.TablesWithTriggers(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		if len(t.InternalTriggers) == 0 {
			continue
		}
		if err := removeTriggers(ctx, t, func(t *catalog.Trigger) bool { return t.Internal && gone(t) }); err != nil {
			return err
		}
	}
	return nil
}

func triggerDesc(ctx *Context, tbl *catalog.Table, t *catalog.Trigger) string {
	named := *tbl
	named.Name = dropCascadeObjectName(parser.ObjectName{Schema: tbl.Schema, Name: tbl.Name}, ctx)
	return "trigger " + t.Name + " on " + relationDependencyDesc(&named)
}

// triggersOfFunction lists the triggers that call the routine, for DROP
// FUNCTION.
func (d *foreignDDL) triggersOfFunction(oid uint32) (out []*dropObject) {
	for _, tbl := range d.im.TablesWithTriggers(d.dbOid) {
		for i := range tbl.Triggers {
			t := tbl.Triggers[i]
			if r := lookupTriggerRoutine(d.ctx, &t); r == nil || r.OID != oid {
				continue
			}
			out = append(out, &dropObject{class: pgTriggerRelOID, oid: t.OID, desc: triggerDesc(d.ctx, tbl, &t),
				drop: func() error {
					return removeTriggers(d.ctx, tbl, func(g *catalog.Trigger) bool { return g.OID == t.OID })
				}})
		}
	}
	return out
}

// triggerUsesColumn reports whether UPDATE OF or WHEN names the column number
// at of tbl. OLD and NEW as a whole name none, as in PostgreSQL.
func triggerUsesColumn(tbl *catalog.Table, t *catalog.Trigger, at int) bool {
	name := tbl.Columns[at].Name
	if slices.Contains(t.UpdateColumns, name) || slices.Contains(nodes.VarColumns(t.StoredWhen), int16(at+1)) {
		return true
	}
	return whenNamesColumn(t, name)
}

func whenNamesColumn(t *catalog.Trigger, column string) bool {
	used := false
	if t.WhenExpr != nil {
		rewriteParserExpr(t.WhenExpr, func(x parser.Expr) (parser.Expr, bool) {
			r, ok := x.(*parser.ColumnRef)
			used = used || ok && r.Column == column && r.Table != ""
			return nil, false
		})
	}
	return used
}

// dropTriggersOnColumn is what DROP COLUMN does to the triggers that name the
// column: an error, or with CASCADE they go.
func dropTriggersOnColumn(ctx *Context, tbl *catalog.Table, at int, cascade bool) error {
	var using []string
	gone := map[uint32]bool{}
	for i := range tbl.Triggers {
		if t := &tbl.Triggers[i]; triggerUsesColumn(tbl, t, at) {
			using, gone[t.OID] = append(using, triggerDesc(ctx, tbl, t)), true
		}
	}
	if len(using) == 0 {
		return nil
	}
	column := fmt.Sprintf("column %s of %s", tbl.Columns[at].Name, relationDependencyDesc(tbl))
	if !cascade {
		for i := range using {
			using[i] += " depends on " + column
		}
		return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot drop %s because other objects depend on it", column),
			Detail: strings.Join(using, "\n"), Hint: "Use DROP ... CASCADE to drop the dependent objects too."}
	}
	if len(using) == 1 {
		ctx.AddNotice("drop cascades to " + using[0])
	} else {
		ctx.AddNoticeWithDetail(fmt.Sprintf("drop cascades to %d other objects", len(using)), "drop cascades to "+strings.Join(using, "\ndrop cascades to "))
	}
	return removeTriggers(ctx, tbl, func(t *catalog.Trigger) bool { return gone[t.OID] })
}

// checkTriggersOnColumn refuses a new type for a column that a trigger names
// (RememberAllDependentForRebuilding).
func checkTriggersOnColumn(ctx *Context, tbl *catalog.Table, column string) error {
	at := columnNumber(tbl, column)
	for i := range tbl.Triggers {
		if t := &tbl.Triggers[i]; at >= 0 && triggerUsesColumn(tbl, t, at) {
			return &ExecError{Code: "0A000", Message: "cannot alter type of a column used in a trigger definition",
				Detail: fmt.Sprintf("%s depends on column \"%s\"", triggerDesc(ctx, tbl, t), column)}
		}
	}
	return nil
}

// renameInTriggers follows a new column name into UPDATE OF and WHEN.
func renameInTriggers(ctx *Context, tbl *catalog.Table, old, newName string) {
	was := tbl.Triggers
	if len(was) == 0 {
		return
	}
	recordCatalogUndo(ctx, func() { tbl.Triggers = was })
	tbl.Triggers = slices.Clone(was)
	for i := range tbl.Triggers {
		t := &tbl.Triggers[i]
		t.UpdateColumns = renameInList(t.UpdateColumns, old, newName)
		if whenNamesColumn(t, old) {
			t.WhenExpr = renameColumnRefs(reflect.ValueOf(&t.WhenExpr).Elem(), old, newName).Interface().(parser.Expr)
			t.StoredWhen, t.WhenSQL = "", "" // they may hold the name
		}
	}
}
