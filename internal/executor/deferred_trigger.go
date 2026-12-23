package executor

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// Deferred constraint triggers (P0-E14).
//
// A CONSTRAINT TRIGGER declared DEFERRABLE INITIALLY DEFERRED (or made deferred
// by SET CONSTRAINTS … DEFERRED) does not fire at the statement: PG's
// AfterTriggerSaveEvent queues the event in the transaction's after-trigger
// list and AfterTriggerFireDeferred fires it at COMMIT (trigger.c); SET
// CONSTRAINTS … IMMEDIATE fires the queued events it makes immediate, and an
// abort discards them. goopg queues such an event on the session, beside the
// deferred FK / UNIQUE / EXCLUDE checks, and fires it from both COMMIT paths.

// DeferredTriggerEvent is one row event of a deferred constraint trigger. The
// rows are owned copies, taken when the event was queued.
type DeferredTriggerEvent struct {
	TableOID uint32
	TrigName string
	Event    string // insert / update / delete
	OldRow   Row
	NewRow   Row
}

// triggerDeferredToCommit reports whether an AFTER ROW constraint trigger's
// event is queued for COMMIT instead of firing now: the trigger is DEFERRABLE,
// deferred by its INITIALLY DEFERRED default or a SET CONSTRAINTS override,
// and the statement runs in a transaction block (outside one the statement's
// end is its COMMIT, so firing now is firing at COMMIT).
func triggerDeferredToCommit(ctx *Context, trig *catalog.Trigger) bool {
	if !trig.IsConstraint || !trig.Deferrable || ctx == nil {
		return false
	}
	sess, ok := ctx.Session.(*BasicSession)
	if !ok || !sess.InExplicitTransaction() {
		return false
	}
	return sess.constraintDeferredByName(trig.Name, trig.InitDeferred)
}

// queueDeferredTriggerEvent records a deferred constraint trigger's event.
func queueDeferredTriggerEvent(ctx *Context, tbl *catalog.Table, trig *catalog.Trigger, event string, oldRow, newRow Row) {
	sess, ok := ctx.Session.(*BasicSession)
	if !ok {
		return
	}
	ev := DeferredTriggerEvent{TableOID: tbl.OID, TrigName: trig.Name, Event: event}
	if oldRow != nil {
		ev.OldRow = cloneRowOwned(oldRow)
	}
	if newRow != nil {
		ev.NewRow = cloneRowOwned(newRow)
	}
	sess.deferredTrigEvents = append(sess.deferredTrigEvents, ev)
}

// TakeDeferredTriggerEvents returns and clears every queued event.
func (s *BasicSession) TakeDeferredTriggerEvents() []DeferredTriggerEvent {
	out := s.deferredTrigEvents
	s.deferredTrigEvents = nil
	return out
}

// TakeDeferredTriggerEventsMatching removes and returns the events that a
// SET CONSTRAINTS … IMMEDIATE for names (or ALL) makes immediate.
func (s *BasicSession) TakeDeferredTriggerEventsMatching(all bool, names []string) []DeferredTriggerEvent {
	if all {
		return s.TakeDeferredTriggerEvents()
	}
	var taken, kept []DeferredTriggerEvent
	for _, e := range s.deferredTrigEvents {
		match := false
		for _, n := range names {
			if strings.EqualFold(n, e.TrigName) {
				match = true
				break
			}
		}
		if match {
			taken = append(taken, e)
		} else {
			kept = append(kept, e)
		}
	}
	s.deferredTrigEvents = kept
	return taken
}

// RunDeferredTriggerEvents fires every queued deferred constraint trigger
// event, in queue order (AfterTriggerFireDeferred). Called before the deferred
// FK / UNIQUE / EXCLUDE checks on both COMMIT paths; an error aborts the
// COMMIT.
func RunDeferredTriggerEvents(ctx *Context, sess *BasicSession) error {
	if sess == nil || ctx == nil {
		return nil
	}
	// A deferred trigger's body may queue more deferred events; fire them too.
	for {
		events := sess.TakeDeferredTriggerEvents()
		if len(events) == 0 {
			return nil
		}
		if err := fireDeferredTriggerEvents(ctx, events); err != nil {
			return err
		}
	}
}

// fireDeferredTriggerEvents runs queued events now. A trigger or table dropped
// since the event was queued is skipped, as PG skips an event whose trigger is
// gone.
func fireDeferredTriggerEvents(ctx *Context, events []DeferredTriggerEvent) error {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	for _, e := range events {
		tbl, found := im.LookupTableByOID(e.TableOID, ctxSeqDBOid(ctx))
		if !found || tbl == nil {
			continue
		}
		var trig *catalog.Trigger
		for i := range tbl.Triggers {
			if tbl.Triggers[i].Name == e.TrigName {
				trig = &tbl.Triggers[i]
				break
			}
		}
		if trig == nil {
			continue
		}
		r := lookupTriggerRoutine(ctx, trig)
		if r == nil {
			return missingTriggerFunction(trig)
		}
		trigCtx := &plpgsqlTrigCtx{
			OldRow:  e.OldRow,
			NewRow:  e.NewRow,
			Cols:    tbl.Columns,
			TGName:  trig.Name,
			TGWhen:  "AFTER",
			TGOp:    strings.ToUpper(e.Event),
			TGLevel: "ROW",
			TGRel:   tbl,
			TGArgs:  trig.Args,
		}
		if _, _, err := executePLpgSQLTriggerBody(r, trigCtx, ctx); err != nil {
			return err
		}
	}
	return nil
}
