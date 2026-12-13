package replication_test

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestReplicationPhysicalSlotReservesOnlyOnRequest: CREATE_REPLICATION_SLOT
// ... PHYSICAL reserves WAL only with RESERVE_WAL, in either grammar, and its
// consistent_point is 0/0 either way. Checked against PG 18.3. M0149-0078a.
func TestReplicationPhysicalSlotReservesOnlyOnRequest(t *testing.T) {
	addr, slots, stop := startReplicationTestServer(t)
	defer stop()
	conn, r, w := dialReplication(t, addr)
	defer conn.Close()

	for _, tc := range []struct {
		name, opts string
		reserved   bool
	}{
		{"plain", "", false},
		{"legacy", " RESERVE_WAL", true},
		{"bare", " (RESERVE_WAL)", true},
		{"istrue", " (RESERVE_WAL true)", true},
		{"isfalse", " (RESERVE_WAL false)", false},
	} {
		sendQuery(t, w, "CREATE_REPLICATION_SLOT "+tc.name+" PHYSICAL"+tc.opts)
		frames := readUntilReadyForQuery(t, r)
		if len(frames) < 2 || frames[1].Type != libpq.MsgDataRow {
			t.Fatalf("%s: no data row: %v", tc.name, frames)
		}
		if cells := decodeDataRow(t, frames[1].Payload); string(cells[1]) != "0/0" {
			t.Errorf("%s: consistent_point = %q, want 0/0", tc.name, cells[1])
		}
		sl, err := slots.Get(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		if (sl.RestartLSN != 0) != tc.reserved {
			t.Errorf("%s: restart_lsn = %x, want reserved = %v", tc.name, sl.RestartLSN, tc.reserved)
		}

		// READ_REPLICATION_SLOT: NULL position and timeline when unreserved.
		sendQuery(t, w, "READ_REPLICATION_SLOT "+tc.name)
		cells := decodeDataRow(t, readUntilReadyForQuery(t, r)[1].Payload)
		if string(cells[0]) != "physical" || (cells[1] != nil) != tc.reserved || (cells[2] != nil) != tc.reserved {
			t.Errorf("%s: READ_REPLICATION_SLOT = %q, want reserved = %v", tc.name, cells, tc.reserved)
		}
	}

	sendQuery(t, w, "CREATE_REPLICATION_SLOT bad PHYSICAL (RESERVE_WAL maybe)")
	frames := readUntilReadyForQuery(t, r)
	if frames[0].Type != libpq.MsgErrorResponse || !strings.Contains(string(frames[0].Payload), "reserve_wal requires a Boolean value") {
		t.Errorf("bad value: got %c %q", frames[0].Type, frames[0].Payload)
	}
	if _, err := slots.Get("bad"); err == nil {
		t.Error("the slot with the bad option was created")
	}
}
