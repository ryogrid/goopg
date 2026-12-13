package replication_test

import (
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestReplicationSlotFailoverOption: CREATE_REPLICATION_SLOT ... LOGICAL
// ... (FAILOVER) marks the slot failover, and ALTER_REPLICATION_SLOT
// (FAILOVER false|true) changes it (ReplicationSlotAlter). M0149-0038.
func TestReplicationSlotFailoverOption(t *testing.T) {
	addr, slots, stop := startReplicationTestServer(t)
	defer stop()
	conn, r, w := dialLogicalReplication(t, addr)
	defer conn.Close()

	sendQuery(t, w, `CREATE_REPLICATION_SLOT "fo" LOGICAL pgoutput (SNAPSHOT 'nothing', FAILOVER)`)
	if frames := readUntilReadyForQuery(t, r); frames[0].Type != libpq.MsgRowDescription {
		t.Fatalf("CREATE_REPLICATION_SLOT: first frame %c %q", frames[0].Type, frames[0].Payload)
	}
	sl, err := slots.Get("fo")
	if err != nil {
		t.Fatal(err)
	}
	if !sl.Failover {
		t.Fatal("CREATE_REPLICATION_SLOT (FAILOVER) left failover off")
	}
	for _, want := range []bool{false, true} {
		v := "false"
		if want {
			v = "true"
		}
		sendQuery(t, w, `ALTER_REPLICATION_SLOT "fo" ( FAILOVER `+v+` )`)
		if frames := readUntilReadyForQuery(t, r); frames[0].Type != libpq.MsgCommandComplete {
			t.Fatalf("ALTER_REPLICATION_SLOT FAILOVER %s: %c %q", v, frames[0].Type, frames[0].Payload)
		}
		if sl, _ = slots.Get("fo"); sl.Failover != want {
			t.Fatalf("after FAILOVER %s: failover = %v", v, sl.Failover)
		}
	}
}
