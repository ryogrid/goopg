package tapnode

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// connstrDB is Cluster.pm's connstr(dbname).
func (n *Node) connstrDB(db string) string {
	host, port, user := n.connParams()
	return fmt.Sprintf("port=%s host=%s user=%s dbname=%s", port, host, user, db)
}

// lockedBuffer collects a child's combined output while it runs.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TryStart is Start for a server that is expected to refuse to come up
// (Cluster.pm callers use run_log(pg_ctl start) for that): it returns the
// start error instead of failing the test. On success the node is running.
func (n *Node) TryStart() error {
	n.t.Helper()
	var err error
	if n.g != nil {
		n.g.SetStartArgs("--cluster-name=" + n.name)
		err = n.g.Start()
	} else {
		n.p.SetStartArgs("--cluster-name=" + n.name)
		err = n.p.Start()
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			err = n.p.WaitReady(ctx, 90*time.Second)
			cancel()
			if err != nil {
				// The port was open for a moment before the startup failed.
				_ = n.p.Kill()
			}
		}
	}
	if err == nil {
		n.running = true
	}
	return err
}

// LogStandbySnapshot is Cluster.pm's log_standby_snapshot(standby, slot): wait
// until the standby's slot has a restart_lsn, then make this node (the
// primary) write the xl_running_xacts record the standby's slot creation
// waits for.
func (n *Node) LogStandbySnapshot(standby *Node, slot string) {
	n.t.Helper()
	if !standby.PollQueryUntil("postgres",
		"SELECT restart_lsn IS NOT NULL FROM pg_catalog.pg_replication_slots WHERE slot_name = '"+slot+"'", "t") {
		n.t.Fatalf("timed out waiting for logical slot to calculate its restart_lsn")
	}
	n.SafePSQL("postgres", "SELECT pg_log_standby_snapshot()")
}

// CreateLogicalSlotOnStandby is Cluster.pm's
// create_logical_slot_on_standby(primary, slot, dbname): pg_recvlogical
// --create-slot with test_decoding on this standby, unblocked by a standby
// snapshot logged on the primary; the test fails unless the slot then exists
// as a logical slot.
func (n *Node) CreateLogicalSlotOnStandby(primary *Node, slot, dbname string) {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(n.binDir, "pg_recvlogical"),
		"--dbname", n.connstrDB(dbname), "--plugin", "test_decoding", "--slot", slot, "--create-slot")
	cmd.Env = n.psqlEnv()
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		n.t.Fatalf("pg_recvlogical --create-slot %s: %v", slot, err)
	}
	primary.LogStandbySnapshot(n, slot)
	_ = cmd.Wait()
	if got, _ := n.PSQL("postgres", "SELECT slot_type FROM pg_catalog.pg_replication_slots WHERE slot_name = '"+slot+"'"); got != "logical" {
		n.t.Fatalf("%s on standby created: slot_type %q\npg_recvlogical: %s", slot, got, out.String())
	}
}
