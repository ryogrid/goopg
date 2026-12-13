package xlog

import (
	"testing"
	"time"
)

// TestUpdateSyncedSlotsInactiveSince pins update_synced_slots_inactive_since
// (slotsync.c) as run at promotion (M0149-0072f): every synced slot gets the
// promotion time as its inactive_since, and a slot the user created keeps its
// own.
func TestUpdateSyncedSlotsInactiveSince(t *testing.T) {
	slots, err := OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.CreateSynced("synced_slot", "pgoutput", 5, false, true, 100, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("phys", SlotPhysical, 100); err != nil {
		t.Fatal(err)
	}
	before, _ := slots.Get("phys")
	promoted := time.Now().Add(time.Hour)
	slots.UpdateSyncedSlotsInactiveSince(promoted)
	if got, _ := slots.Get("synced_slot"); !got.InactiveSince.Equal(promoted) {
		t.Errorf("synced slot inactive_since = %v, want the promotion time %v", got.InactiveSince, promoted)
	}
	if got, _ := slots.Get("phys"); !got.InactiveSince.Equal(before.InactiveSince) {
		t.Errorf("user slot inactive_since changed: %v -> %v", before.InactiveSince, got.InactiveSince)
	}
}
