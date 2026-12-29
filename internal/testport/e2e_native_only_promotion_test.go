package testport

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/replcluster"
)

// TestE2E_NativeOnlyReplicationAndPromotion is perf-optimize3-dash S3b
// (doc 04 §4a): goopg→goopg physical replication, standby catch-up, and
// PROMOTION over the native WAL record family. Physical replication is
// family-agnostic (the walreceiver copies raw bytes via AppendRaw).
func TestE2E_NativeOnlyReplicationAndPromotion(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}

	baseDir := t.TempDir()
	rc, err := replcluster.New("e2e_native_promote", replcluster.Options{
		RepoRoot:     repoRoot(t),
		BaseDir:      baseDir,
		SlotName:     "e2e_native_promote_slot",
		StartupWait:  30 * time.Second,
		ShutdownWait: 10 * time.Second,
		// Schema pre-clone, DML post-clone — same contract as
		// TestE2E_PhysicalReplication (live row changes stream; DDL is
		// created before the standby's basebackup clone).
		PreCloneHook: func(primary *cluster.Cluster) error {
			_, err := primary.Query(context.Background(), "CREATE TABLE promo_t (id int)")
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Setup(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Stop() }()

	if err := runSQLSimple(t, rc.Primary, "INSERT INTO promo_t VALUES (7)"); err != nil {
		t.Fatal(err)
	}

	// Standby must replay the native-only stream.
	deadline := time.Now().Add(15 * time.Second)
	for {
		rows, qerr := rc.Standby.Query(context.Background(), "SELECT id FROM promo_t WHERE id = 7")
		if qerr == nil && len(rows) > 0 && rows[0][0] == "7" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("standby never replayed the native-only stream: lastErr=%v", qerr)
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Before promotion the standby is read-only (M0149-0009a): a write that
	// succeeded here would prove nothing about the promotion below.
	if rows, qerr := rc.Standby.Query(context.Background(), "SELECT pg_is_in_recovery()::text, current_setting('in_hot_standby')"); qerr != nil || len(rows) != 1 || rows[0][0] != "true" {
		t.Fatalf("standby pg_is_in_recovery: rows=%v err=%v", rows, qerr)
	}
	for _, tc := range []struct{ sql, want string }{
		{"INSERT INTO promo_t VALUES (99)", "cannot execute INSERT in a read-only transaction"},
		{"CREATE TABLE promo_z (x int)", "cannot execute CREATE TABLE in a read-only transaction"},
		{"SELECT txid_current()", "cannot execute pg_current_xact_id() during recovery"},
	} {
		if err := runSQLSimple(t, rc.Standby, tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("standby %q: err = %v, want %q", tc.sql, err, tc.want)
		}
	}

	// The standby knows the OIDs that the primary gave to relations which are not
	// in the catalogs (XLOG_NEXTOID).
	rows, err := rc.Primary.Query(context.Background(), "BEGIN; CREATE TABLE gone (x int); SELECT 'gone'::regclass::oid::int8")
	if err != nil || len(rows) != 1 {
		t.Fatalf("OID of a relation that is rolled back: %v, %v", rows, err)
	}
	gone, _ := strconv.Atoi(rows[0][0])
	if err := runSQLSimple(t, rc.Primary, "INSERT INTO promo_t VALUES (77)"); err != nil {
		t.Fatal(err)
	}
	waitGoopgRow(t, rc.Standby, "SELECT count(*) FROM promo_t WHERE id = 77", "1")

	// Promote the standby; it must accept writes afterwards.
	if err := rc.Promote(); err != nil {
		t.Fatalf("promote: %v", err)
	}
	deadline = time.Now().Add(15 * time.Second)
	for {
		err := runSQLSimple(t, rc.Standby, "INSERT INTO promo_t VALUES (8)")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("promoted standby never accepted a write: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	rows, err = rc.Standby.Query(context.Background(), "CREATE TABLE after_promotion (x int); SELECT 'after_promotion'::regclass::oid::int8")
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if n, _ := strconv.Atoi(rows[0][0]); n <= gone {
		t.Errorf("OID %d after the promotion, the primary had given out %d", n, gone)
	}

	rows, err = rc.Standby.Query(context.Background(), "SELECT count(*) FROM promo_t")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] != "3" {
		t.Fatalf("promoted standby count: want 3, got %v", rows)
	}
}
