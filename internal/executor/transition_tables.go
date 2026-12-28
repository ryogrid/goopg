package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// triggerTable is AfterTriggersTableData: what a query level knows of the changes of
// one kind to a table that its statements name.
type triggerTable struct {
	tbl   *catalog.Table
	event string
	// taken says that a trigger has the rows. Later ones go to another triggerTable,
	// whose statement triggers fire as well.
	taken      bool
	beforeDone bool
	// The rows, in the live columns of tbl; nil if no trigger wants them.
	old, new *tupleStore
}

// knownTable is the entry that takes rows and events now, or nil.
func (q *afterTriggerQuery) knownTable(tbl *catalog.Table, event string) *triggerTable {
	for _, t := range q.tables {
		if !t.taken && t.event == event && t.tbl.OID == tbl.OID && (tbl.OID != 0 || t.tbl == tbl) {
			return t
		}
	}
	return nil
}

// tableOf is GetAfterTriggersTableData.
func (q *afterTriggerQuery) tableOf(tbl *catalog.Table, event string) *triggerTable {
	t := q.knownTable(tbl, event)
	if t == nil {
		t = &triggerTable{tbl: tbl, event: event}
		q.tables = append(q.tables, t)
	}
	return t
}

// endTables gives up the rows. Who still reads them gets an error.
func (q *afterTriggerQuery) endTables() {
	for _, t := range q.tables {
		for _, s := range []*tupleStore{t.old, t.new} {
			if s != nil {
				s.close()
				s.ended = true
			}
		}
	}
	q.tables, q.firingTable = nil, nil
}

// transitionCapture is TransitionCaptureState: where the rows go that a statement
// changes. nil takes none.
type transitionCapture struct {
	target                  *catalog.Table
	insert, update, delete_ *triggerTable
}

// captureTransitions is MakeTransitionCaptureState for a statement that changes target
// by events. As there, it does not matter whether a trigger is enabled.
func captureTransitions(ctx *Context, target *catalog.Table, events ...string) (*transitionCapture, error) {
	var c *transitionCapture
	for i := range target.Triggers {
		trig := &target.Triggers[i]
		if trig.OldTransitionTable == "" && trig.NewTransitionTable == "" {
			continue
		}
		for _, event := range events {
			if !triggerMatchesEvent(trig, "after", event) {
				continue
			}
			if ctx.afterTrigQuery == nil {
				return nil, &ExecError{Code: "XX000", Message: "MakeTransitionCaptureState() called outside of query"}
			}
			if c == nil {
				c = &transitionCapture{target: target}
			}
			t := ctx.afterTrigQuery.tableOf(target, event)
			for _, s := range []struct {
				name  string
				store **tupleStore
			}{{trig.OldTransitionTable, &t.old}, {trig.NewTransitionTable, &t.new}} {
				if s.name != "" && *s.store == nil {
					*s.store = &tupleStore{}
					(*s.store).reset(ctx, nil)
				}
			}
			switch event {
			case "insert":
				c.insert = t
			case "update":
				c.update = t
			case "delete":
				c.delete_ = t
			}
		}
	}
	return c, nil
}

func (c *transitionCapture) of(event string) *triggerTable {
	switch {
	case c == nil:
	case event == "insert":
		return c.insert
	case event == "update":
		return c.update
	case event == "delete":
		return c.delete_
	}
	return nil
}

// add keeps the rows of a change of member, which has cols and lies in rel. The event
// is that of the statement: a row that UPDATE moves to another partition was updated.
func (c *transitionCapture) add(ctx *Context, event string, member *catalog.Table, oldRow, newRow Row) error {
	t := c.of(event)
	if t == nil {
		return nil
	}
	for _, x := range []struct {
		store *tupleStore
		row   Row
	}{{t.old, oldRow}, {t.new, newRow}} {
		if x.store == nil || x.row == nil {
			continue
		}
		row := x.row
		var err error
		if needsDetoast(row) {
			if row, err = DetoastRow(ctx, ctx.Catalog.RelFileNode(member), member.Columns, row); err != nil {
				return err
			}
		}
		if member != c.target {
			if row, err = rowOfParent(ctx, c.target, member.Columns, row); err != nil {
				return err
			}
		}
		kept := make(Row, 0, len(row))
		for i, col := range c.target.Columns {
			if col.Dropped {
				continue
			}
			d := NullDatum
			if i < len(row) {
				d = row[i].MaterializeArena()
			}
			kept = append(kept, d)
		}
		if err := x.store.append(kept); err != nil {
			return err
		}
	}
	return nil
}

// transitionTables is the part of AfterTriggerExecute that gives trig its tables. The
// apply of logical replication collects no rows, and its triggers find no table.
func transitionTables(ctx *Context, trig *catalog.Trigger) ([]catalog.NamedStore, error) {
	if trig.OldTransitionTable == "" && trig.NewTransitionTable == "" || ctx.afterTrigQuery == nil {
		return nil, nil
	}
	t := ctx.afterTrigQuery.firingTable
	if t == nil {
		return nil, nil
	}
	var out []catalog.NamedStore
	for _, s := range []struct {
		name  string
		store *tupleStore
	}{{trig.NewTransitionTable, t.new}, {trig.OldTransitionTable, t.old}} {
		if s.name == "" {
			continue
		}
		if s.store == nil {
			return nil, &ExecError{Code: "XX000", Message: "no rows were collected for transition table \"" + s.name + "\""}
		}
		cols := make([]catalog.Column, 0, len(t.tbl.Columns))
		for _, c := range t.tbl.Columns {
			if !c.Dropped {
				c = catalog.Column{Name: c.Name, Type: c.Type, Ordinal: len(cols)}
				cols = append(cols, c)
			}
		}
		out = append(out, catalog.NamedStore{Name: strings.Clone(s.name), Columns: cols, Rows: int64(s.store.count), Store: s.store})
	}
	t.taken = true
	return out, nil
}
