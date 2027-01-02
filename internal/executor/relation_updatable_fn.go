package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// pg_relation_is_updatable(regclass, bool) and pg_column_is_updatable(regclass,
// int2, bool) — utils/adt/misc.c over rewriteHandler.c relation_is_updatable
// (optimizer.RelationIsUpdatableTriggers). Both are strict. A relation that
// does not exist is 0 / false, as try_relation_open's NULL is. M0150-0148.

// systemViewUpdatable are PG 18.3's answers for the initdb views goopg
// serves as virtual relations, which keep no query to analyse: the events
// of pg_relation_is_updatable (the same with and without triggers — initdb
// views have no INSTEAD OF triggers) and the attnums pg_column_is_updatable
// accepts. Every other initdb view is 0 / false (a join, an aggregate, …).
// Read from a PG 18.3 initdb. pg_settings' 4 is its INSTEAD rule on UPDATE.
var systemViewUpdatable = map[string]struct {
	events int
	cols   []int
}{
	"pg_settings":                {events: optimizer.RelUpdatableUpdate},
	"enabled_roles":              {events: optimizer.RelUpdatableDelete},
	"pg_group":                   {events: allUpdatableEvents, cols: []int{1, 2}},
	"pg_stat_database_conflicts": {events: allUpdatableEvents, cols: []int{1, 2}},
}

const allUpdatableEvents = optimizer.RelUpdatableUpdate | optimizer.RelUpdatableInsert | optimizer.RelUpdatableDelete

// seededRelationUpdatable answers for a relation of PG's initdb that goopg
// serves without a stored query (a virtual view, or an OID the catalog does
// not resolve): a table is updatable, a view has PG's answer above.
func seededRelationUpdatable(oid uint32, t *catalog.Table) (events int, cols []int, ok bool) {
	if t != nil && (t.View != nil || !catalog.IsSystemView(t)) {
		return 0, nil, false
	}
	name, relkind, seeded := catalog.SeedRelation(oid)
	if !seeded {
		if t == nil {
			return 0, nil, false
		}
		name, relkind = t.Name, "v"
	}
	switch relkind {
	case "r", "p":
		return allUpdatableEvents, nil, true // every column
	case "v":
		a := systemViewUpdatable[name]
		return a.events, a.cols, true
	}
	return 0, nil, true
}

// updatableRelation is the relation an updatable-test names, or nil.
func updatableRelation(x *optimizer.FuncCall, slot SlotView, ctx *Context) (uint32, *catalog.Table, bool, error) {
	oid, ok, err := resolveRegclassOID(x.Args[0], slot, ctx)
	if err != nil || !ok {
		return 0, nil, ok, err
	}
	im, isMem := underlyingInMemory(ctx.Catalog)
	if !isMem {
		return oid, nil, true, nil
	}
	t, found := im.LookupTableByOID(oid, ctx.CurrentDatabaseOid)
	if !found {
		return oid, nil, true, nil
	}
	return oid, t, true, nil
}

// boolArg is the bool argument i, and false when it is NULL (the function
// then returns NULL).
func boolArg(x *optimizer.FuncCall, i int, slot SlotView, ctx *Context) (bool, bool, error) {
	d, err := evalExprSlot(x.Args[i], slot, ctx)
	if err != nil || d.IsNull() {
		return false, false, err
	}
	if d.Kind == KindBool {
		return d.BoolValue(), true, nil
	}
	b, ok := pgBoolIn(d.StringValue())
	return b, ok, nil
}

func evalPgRelationIsUpdatable(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 2 {
		return NullDatum, nil
	}
	trig, ok, err := boolArg(x, 1, slot, ctx)
	if err != nil || !ok {
		return NullDatum, err
	}
	oid, t, ok, err := updatableRelation(x, slot, ctx)
	if err != nil || !ok {
		return NullDatum, err
	}
	if events, _, ok := seededRelationUpdatable(oid, t); ok {
		return NewIntDatum(int64(events)), nil
	}
	if t == nil {
		return NewIntDatum(0), nil
	}
	return NewIntDatum(int64(optimizer.RelationIsUpdatableTriggers(t, ctx.Catalog, nil, trig))), nil
}

func evalPgColumnIsUpdatable(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 3 {
		return NullDatum, nil
	}
	attD, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil || attD.IsNull() {
		return NullDatum, err
	}
	trig, ok, err := boolArg(x, 2, slot, ctx)
	if err != nil || !ok {
		return NullDatum, err
	}
	oid, t, ok, err := updatableRelation(x, slot, ctx)
	if err != nil || !ok {
		return NullDatum, err
	}
	attnum := int(attD.Int)
	if attnum <= 0 { // system columns are never updatable
		return NewBoolDatum(false), nil
	}
	if events, cols, ok := seededRelationUpdatable(oid, t); ok {
		return NewBoolDatum(events == allUpdatableEvents && (cols == nil || slices.Contains(cols, attnum))), nil
	}
	if t == nil {
		return NewBoolDatum(false), nil
	}
	if k := catalog.TableRelkind(t); k == "r" || k == "p" { // a table: every column
		return NewBoolDatum(true), nil
	}
	// attnum is the heap position + 1 (dropped columns keep theirs).
	pos := -1
	for i := range t.Columns {
		if t.Columns[i].Ordinal+1 == attnum && !t.Columns[i].Dropped {
			pos = i
			break
		}
	}
	if pos < 0 {
		return NewBoolDatum(false), nil
	}
	const req = optimizer.RelUpdatableUpdate | optimizer.RelUpdatableDelete
	events := optimizer.RelationIsUpdatableTriggers(t, ctx.Catalog, []int{pos}, trig)
	return NewBoolDatum(events&req == req), nil
}
