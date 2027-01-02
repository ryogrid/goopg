package optimizer

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// Event bits of relation_is_updatable: 1 << CMD_UPDATE, CMD_INSERT, CMD_DELETE.
const (
	RelUpdatableUpdate = 1 << 2
	RelUpdatableInsert = 1 << 3
	RelUpdatableDelete = 1 << 4
	relUpdatableAll    = RelUpdatableUpdate | RelUpdatableInsert | RelUpdatableDelete
)

// RelationIsUpdatable is rewriteHandler.c relation_is_updatable with
// include_triggers false, as information_schema calls it through
// pg_relation_is_updatable(oid, false): the events (RelUpdatable* bits) that
// tbl supports through being a table, unconditional DO INSTEAD rules, a
// foreign table, or an automatically updatable view. includeCols, when not
// nil, limits the view columns that count (positions in tbl.Columns).
func RelationIsUpdatable(tbl *catalog.Table, cat catalog.Catalog, includeCols []int) int {
	return relationIsUpdatable(tbl, cat, includeCols, false, map[uint32]bool{})
}

// RelationIsUpdatableTriggers is relation_is_updatable with its
// include_triggers argument: with it, the INSTEAD OF row triggers of a view
// count as supporting their events, at every level (pg_relation_is_updatable,
// pg_column_is_updatable). M0150-0148.
func RelationIsUpdatableTriggers(tbl *catalog.Table, cat catalog.Catalog, includeCols []int, includeTriggers bool) int {
	return relationIsUpdatable(tbl, cat, includeCols, includeTriggers, map[uint32]bool{})
}

func relationIsUpdatable(tbl *catalog.Table, cat catalog.Catalog, includeCols []int, includeTriggers bool, outer map[uint32]bool) int {
	if tbl == nil || outer[tbl.OID] {
		return 0
	}
	switch catalog.TableRelkind(tbl) {
	case "r", "p":
		return relUpdatableAll
	}
	events := 0
	for _, r := range tbl.Rules {
		if r.Instead && (r.Qual == "" || r.Tree && r.Qual == "<>") {
			switch r.Event {
			case "INSERT":
				events |= RelUpdatableInsert
			case "UPDATE":
				events |= RelUpdatableUpdate
			case "DELETE":
				events |= RelUpdatableDelete
			}
		}
	}
	if events == relUpdatableAll {
		return events
	}
	if includeTriggers {
		for _, ev := range []struct {
			name string
			bit  int
		}{{"insert", RelUpdatableInsert}, {"update", RelUpdatableUpdate}, {"delete", RelUpdatableDelete}} {
			if HasRowTrigger(tbl, catalog.TriggerInsteadOf, ev.name) {
				events |= ev.bit
			}
		}
		if events == relUpdatableAll {
			return events
		}
	}
	switch catalog.TableRelkind(tbl) {
	case "f":
		// postgres_fdw's IsForeignRelUpdatable: every event unless the
		// server or table says updatable 'false'. goopg's only FDW
		// modifies; the option is honoured when the statement runs.
		return events | relUpdatableAll
	case "v":
	default:
		return events
	}
	lvl, base, why := viewLevelOf(tbl, ViewCatalog(cat, tbl), viewCmdDelete)
	if why != "" {
		return events
	}
	var cols []int // updatable view columns, as positions in base
	for i, n := range lvl.next {
		if n < 0 || includeCols != nil && !slices.Contains(includeCols, i) {
			continue
		}
		cols = append(cols, n)
	}
	auto := relUpdatableAll
	if len(cols) == 0 {
		auto = RelUpdatableDelete
	}
	if k := catalog.TableRelkind(base); k != "r" && k != "p" {
		// adjust_view_column_set: an empty set is NULL, all columns.
		outer[tbl.OID] = true
		auto &= relationIsUpdatable(base, cat, cols, includeTriggers, outer)
		delete(outer, tbl.OID)
	}
	return events | auto
}
