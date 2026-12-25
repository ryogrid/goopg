package replication

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// synchronized_standby_slots (slot.c, PG 17+): a logical failover slot may
// not get ahead of the physical slots listed in the GUC. The logical
// walsender (WalSndWaitForWal → NeedToWaitForStandbys) and the SQL decoding
// functions (WaitForStandbyConfirmation) wait until every listed slot's
// restart_lsn has reached the WAL position they are about to decode, logging
// why at WARNING while they wait. M0149-0072e.

// standbySlotsWaitInterval is WaitForStandbyConfirmation's
// ConditionVariableTimedSleep timeout: the wait re-reads the GUC and the
// slots at least this often.
const standbySlotsWaitInterval = time.Second

// synchronizedStandbySlots is the GUC's current slot-name list
// (check_synchronized_standby_slots: SplitIdentifierString on ','),
// unquoted and, for an unquoted name, downcased. Empty: no waiting.
func (s *Handler) synchronizedStandbySlots() []string {
	if s.cfg.Setting == nil {
		return nil
	}
	raw, ok := s.cfg.Setting("synchronized_standby_slots")
	if !ok {
		return nil
	}
	var names []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"' {
			name = strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
		} else {
			name = strings.ToLower(name)
		}
		names = append(names, name)
	}
	return names
}

// standbySlotsWaiter carries one waiting process's ss_oldest_flush_lsn: the
// oldest restart_lsn of the listed slots the last time they had all caught
// up, below which no check is needed.
type standbySlotsWaiter struct {
	s           *Handler
	oldestFlush uint64
	// problem is why the last caughtUp said no, other than a standby that is
	// only behind.
	problem *standbySlotError
}

// standbySlotError ends a walsender that is to stop: the slot's standby cannot
// confirm anything (NeedToWaitForStandbys, elevel = ERROR).
type standbySlotError struct {
	code errcodes.Code
	msg  string
}

func (e *standbySlotError) Error() string { return e.msg }

// caughtUp is StandbySlotsHaveCaughtup(waitFor, WARNING): whether every slot
// in synchronized_standby_slots has a restart_lsn at or past waitFor. On the
// first slot that has not, it logs PG's message for the reason (missing,
// logical, invalidated, or behind with no active walsender) and stops.
func (w *standbySlotsWaiter) caughtUp(waitFor uint64) bool {
	s := w.s
	w.problem = nil
	names := s.synchronizedStandbySlots()
	if len(names) == 0 || s.inRecovery() || s.cfg.Slots == nil {
		return true
	}
	if w.oldestFlush != 0 && w.oldestFlush >= waitFor {
		return true
	}
	const guc = "synchronized_standby_slots"
	var minRestart uint64
	for _, name := range names {
		slot, err := s.cfg.Slots.Get(name)
		switch {
		case err != nil:
			w.warn(errcodes.InvalidParameterValue, fmt.Sprintf("replication slot \"%s\" specified in parameter \"%s\" does not exist", name, guc),
				fmt.Sprintf("Logical replication is waiting on the standby associated with replication slot \"%s\".", name),
				fmt.Sprintf("Create the replication slot \"%s\" or amend parameter \"%s\".", name, guc))
			return false
		case slot.Kind == xlog.SlotLogical:
			w.warn(errcodes.InvalidParameterValue, fmt.Sprintf("cannot specify logical replication slot \"%s\" in parameter \"%s\"", name, guc),
				fmt.Sprintf("Logical replication is waiting for correction on replication slot \"%s\".", name),
				fmt.Sprintf("Remove the logical replication slot \"%s\" from parameter \"%s\".", name, guc))
			return false
		case slot.Invalidated:
			w.warn(errcodes.ObjectNotInPrerequisiteState, fmt.Sprintf("physical replication slot \"%s\" specified in parameter \"%s\" has been invalidated", name, guc),
				fmt.Sprintf("Logical replication is waiting on the standby associated with replication slot \"%s\".", name),
				fmt.Sprintf("Drop and recreate the replication slot \"%s\", or amend parameter \"%s\".", name, guc))
			return false
		case slot.RestartLSN == 0 || slot.RestartLSN < waitFor:
			if !slot.Active() {
				w.warn(errcodes.ObjectNotInPrerequisiteState, fmt.Sprintf("replication slot \"%s\" specified in parameter \"%s\" does not have active_pid", name, guc),
					fmt.Sprintf("Logical replication is waiting on the standby associated with replication slot \"%s\".", name),
					fmt.Sprintf("Start the standby associated with the replication slot \"%s\", or amend parameter \"%s\".", name, guc))
			}
			return false
		}
		if minRestart == 0 || slot.RestartLSN < minRestart {
			minRestart = slot.RestartLSN
		}
	}
	w.oldestFlush = minRestart
	return true
}

func (w *standbySlotsWaiter) warn(code errcodes.Code, msg, detail, hint string) {
	w.problem = &standbySlotError{code, msg}
	l := w.s.cfg.Logger
	if l == nil {
		l = slog.Default()
	}
	l.Warn(msg, "detail", detail, "hint", hint)
}

// wait blocks until the listed standby slots have caught up to waitFor, or
// ctx ends (WaitForStandbyConfirmation's loop; the walsender's
// WAIT_EVENT_WAIT_FOR_STANDBY_CONFIRMATION wait). The GUC and the slots are
// re-read on every pass, so a reload that empties the list ends the wait.
func (w *standbySlotsWaiter) wait(ctx context.Context, waitFor uint64) error {
	for !w.caughtUp(waitFor) {
		select {
		case <-w.s.cfg.LogicalStopping:
			if w.problem != nil {
				return w.problem
			}
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(standbySlotsWaitInterval):
		}
	}
	return nil
}

// failoverSlot reports whether the named slot is a failover slot; only
// those wait (NeedToWaitForStandbys, WaitForStandbyConfirmation).
func (s *Handler) failoverSlot(name string) bool {
	if s.cfg.Slots == nil {
		return false
	}
	slot, err := s.cfg.Slots.Get(name)
	return err == nil && slot.Failover
}
