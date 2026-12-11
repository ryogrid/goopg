package xlog

import (
	"errors"
	"strings"
	"testing"
)

// TestSlotsCheckStartupRequirements pins RestoreSlotFromDisk's startup
// refusal (slot.c), M0149-0039: a logical slot on a standby with hot_standby
// off stops the server with PG's message and hint; a primary, or a standby
// with hot_standby on, is fine.
func TestSlotsCheckStartupRequirements(t *testing.T) {
	s, err := OpenSlots(t.TempDir())
	if err != nil {
		t.Fatalf("OpenSlots: %v", err)
	}
	if _, err := s.Create("phys", SlotPhysical, 0); err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.m["logi"] = &Slot{Name: "logi", Kind: SlotLogical}

	for _, tc := range []struct {
		wal               string
		standby, hot      bool
		wantMsg, wantHint string
	}{
		{"logical", false, false, "", ""},
		{"logical", true, true, "", ""},
		{"logical", true, false, `logical replication slot "logi" exists on the standby, but "hot_standby" = "off"`, `Change "hot_standby" to be "on".`},
	} {
		err := s.CheckStartupRequirements(tc.wal, tc.standby, tc.hot)
		var se *SlotStartupError
		if tc.wantMsg == "" {
			if err != nil {
				t.Errorf("%+v: unexpected %v", tc, err)
			}
			continue
		}
		if !errors.As(err, &se) || se.Msg != tc.wantMsg || !strings.EqualFold(se.Hint, tc.wantHint) {
			t.Errorf("%+v: got %#v, want %q / %q", tc, err, tc.wantMsg, tc.wantHint)
		}
	}
}
