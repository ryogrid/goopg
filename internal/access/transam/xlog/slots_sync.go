package xlog

import (
	"fmt"
	"time"
)

// Slot primitives for failover slots and the standby's slot sync worker
// (slotsync.c). M0149-0038.

// SetFailover sets a slot's failover flag and saves it
// (pg_create_logical_replication_slot's failover argument,
// ReplicationSlotAlter).
func (s *Slots) SetFailover(name string, failover bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	if slot.Failover == failover {
		return nil
	}
	slot.Failover = failover
	return s.writeSlotLocked(slot)
}

// CreateSynced creates a logical slot for the slot sync worker:
// ReplicationSlotCreate(name, true, RS_TEMPORARY, two_phase, failover,
// synced = true), with the plugin and database copied from the primary's
// slot, followed by reserve_wal_for_local_slot. The restart_lsn is the
// remote one or, when that is older, the oldest LSN this server still
// keeps: the smaller of the redo pointer and the slots' minimum restart_lsn
// (minSafe), so a checkpoint whose old-segment horizon was computed before
// the slot existed cannot invalidate it. catalog_xmin is the oldest safe
// decoding xid (GetOldestSafeDecodingTransactionId). The slot starts with
// confirmed_flush 0, as a freshly created slot does; the caller then runs
// update_and_persist_local_synced_slot.
func (s *Slots) CreateSynced(name, plugin string, dbOID uint32, twoPhase, failover bool, remoteRestart, redo uint64) (*Slot, error) {
	if !validSlotName(name) {
		return nil, ErrSlotInvalidName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.m[name]; exists {
		return nil, slotExistsError(name)
	}
	minSafe := redo
	if m := s.minRestartLSNLocked(); m != 0 && minSafe > m {
		minSafe = m
	}
	restart := max(remoteRestart, minSafe)
	var catalogXmin uint64
	if fn := s.oldestSafeXid.Load(); fn != nil {
		catalogXmin = (*fn)()
	}
	slot := &Slot{
		Name:          name,
		Kind:          SlotLogical,
		RestartLSN:    restart,
		Plugin:        plugin,
		DatabaseOID:   dbOID,
		CatalogXmin:   catalogXmin,
		TwoPhase:      twoPhase,
		Failover:      failover,
		Synced:        true,
		Temporary:     true,
		InactiveSince: slotsNow(),
	}
	if err := s.writeSlotLocked(slot); err != nil {
		return nil, err
	}
	s.m[name] = slot
	out := *slot
	return &out, nil
}

// UpdateSlot runs fn on the named slot under the registry lock and saves
// the slot when fn reports a change (ReplicationSlotMarkDirty +
// ReplicationSlotSave). fn must not block.
func (s *Slots) UpdateSlot(name string, fn func(slot *Slot) (changed bool)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.m[name]
	if !ok {
		return ErrSlotNotFound
	}
	before := *slot
	if !fn(slot) {
		return nil
	}
	if err := s.writeSlotLocked(slot); err != nil {
		*slot = before
		return fmt.Errorf("slots: save %q: %w", name, err)
	}
	return nil
}

// minRestartLSNLocked is XLogGetReplicationSlotMinimumLSN over the slots
// still holding WAL. s.mu must be held.
func (s *Slots) minRestartLSNLocked() uint64 {
	var m uint64
	for _, slot := range s.m {
		if slot.Invalidated || slot.RestartLSN == 0 {
			continue
		}
		if m == 0 || slot.RestartLSN < m {
			m = slot.RestartLSN
		}
	}
	return m
}

// UpdateSyncedSlotsInactiveSince is update_synced_slots_inactive_since
// (slotsync.c), run at promotion from ShutDownSlotSync: every synced slot
// gets the same inactive_since, now, so a promoted standby does not show its
// synced slots as idle since their last synchronization. Whoever acquires a
// slot later resets it. inactive_since is not persisted (ReplicationSlot, not
// its data). M0149-0072f.
func (s *Slots) UpdateSyncedSlotsInactiveSince(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, slot := range s.m {
		if slot.Synced && slot.ActivePID == 0 {
			slot.InactiveSince = now
		}
	}
}
