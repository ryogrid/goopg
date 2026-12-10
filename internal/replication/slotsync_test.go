package replication

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// slotSyncFixture is a standby slot registry plus a fake primary whose
// pg_replication_slots rows the test sets. M0149-0038.
type slotSyncFixture struct {
	cfg    SlotSyncConfig
	logBuf *bytes.Buffer
	rows   [][][]byte
}

func newSlotSyncFixture(t *testing.T, redo, flush uint64) *slotSyncFixture {
	t.Helper()
	slots, err := xlog.OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &slotSyncFixture{logBuf: &bytes.Buffer{}}
	f.cfg = SlotSyncConfig{
		Slots:           slots,
		Logger:          slog.New(slog.NewTextHandler(f.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		StandbyFlushLSN: func() uint64 { return flush },
		RedoLSN:         func() uint64 { return redo },
		DatabaseOID: func(name string) (uint32, bool) {
			if name == "postgres" {
				return 5, true
			}
			return 0, false
		},
	}
	return f
}

// remoteRow is one row of slotSyncQuery: name, plugin, confirmed_flush_lsn,
// restart_lsn, catalog_xmin, two_phase, two_phase_at, failover, database,
// invalidation_reason (nil = NULL).
func remoteRow(name, confirmed, restart, catalogXmin, invalidation string) [][]byte {
	nullable := func(s string) []byte {
		if s == "" {
			return nil
		}
		return []byte(s)
	}
	return [][]byte{[]byte(name), []byte("test_decoding"), nullable(confirmed), nullable(restart),
		nullable(catalogXmin), []byte("f"), nil, []byte("t"), []byte("postgres"), nullable(invalidation)}
}

func (f *slotSyncFixture) sync(t *testing.T) (bool, error) {
	t.Helper()
	return synchronizeSlots(f.cfg, func(sql string) ([][][]byte, error) {
		if sql != slotSyncQuery {
			t.Fatalf("unexpected query %q", sql)
		}
		return f.rows, nil
	})
}

// TestSynchronizeSlotsRemoteBehindRedo is 046's case: the remote slot's
// restart_lsn is older than the standby's redo pointer, so the copy is
// reserved at the redo pointer, stays temporary (not sync-ready) and is
// reported as "could not synchronize".
func TestSynchronizeSlotsRemoteBehindRedo(t *testing.T) {
	f := newSlotSyncFixture(t, 0x2B000028, 0x2C000000)
	f.rows = [][][]byte{remoteRow("failover_slot", "0/2A000060", "0/2A000028", "740", "")}
	if _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	sl, err := f.cfg.Slots.Get("failover_slot")
	if err != nil {
		t.Fatal(err)
	}
	if sl.RestartLSN != 0x2B000028 || !sl.Temporary || !sl.Synced || !sl.Failover || sl.ConfirmedFlushLSN != 0 {
		t.Fatalf("synced slot: %+v", sl)
	}
	if !strings.Contains(f.logBuf.String(), `could not synchronize replication slot \"failover_slot\"`) {
		t.Fatalf("log lacks the could-not-synchronize message:\n%s", f.logBuf.String())
	}
	// The next cycle leaves it as it is while the remote slot stays behind.
	if _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if sl2, _ := f.cfg.Slots.Get("failover_slot"); sl2.RestartLSN != 0x2B000028 || !sl2.Temporary {
		t.Fatalf("after a second cycle: %+v", sl2)
	}
}

// TestSynchronizeSlotsSyncReadyAndDrop: a remote slot at or past the
// reserved position is copied and persisted ("sync-ready"); later
// advances are copied; a synced slot whose remote slot is gone is dropped.
func TestSynchronizeSlotsSyncReadyAndDrop(t *testing.T) {
	f := newSlotSyncFixture(t, 0x1000, 0x9000)
	f.rows = [][][]byte{remoteRow("s1", "0/3000", "0/2000", "750", "")}
	updated, err := f.sync(t)
	if err != nil || !updated {
		t.Fatalf("sync: updated=%v err=%v", updated, err)
	}
	sl, _ := f.cfg.Slots.Get("s1")
	if sl.Temporary || sl.RestartLSN != 0x2000 || sl.ConfirmedFlushLSN != 0x3000 || sl.CatalogXmin != 750 || sl.DatabaseOID != 5 {
		t.Fatalf("sync-ready slot: %+v", sl)
	}
	if !strings.Contains(f.logBuf.String(), `newly created replication slot \"s1\" is sync-ready now`) {
		t.Fatalf("log lacks sync-ready:\n%s", f.logBuf.String())
	}
	f.rows = [][][]byte{remoteRow("s1", "0/5000", "0/4000", "760", "")}
	if _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if sl, _ = f.cfg.Slots.Get("s1"); sl.RestartLSN != 0x4000 || sl.ConfirmedFlushLSN != 0x5000 || sl.CatalogXmin != 760 {
		t.Fatalf("advanced slot: %+v", sl)
	}
	f.rows = nil
	if _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if _, err := f.cfg.Slots.Get("s1"); err != xlog.ErrSlotNotFound {
		t.Fatalf("obsolete synced slot not dropped: %v", err)
	}
	if !strings.Contains(f.logBuf.String(), `dropped replication slot \"s1\" of database with OID 5`) {
		t.Fatalf("log lacks the drop:\n%s", f.logBuf.String())
	}
}

// TestSynchronizeSlotsRefusals: a user slot of the same name stops the
// worker; a remote slot ahead of the standby's flush position, or one
// still ephemeral (NULL positions), is skipped; an invalidated remote slot
// is not created locally.
func TestSynchronizeSlotsRefusals(t *testing.T) {
	f := newSlotSyncFixture(t, 0x1000, 0x4000)
	if _, err := f.cfg.Slots.CreateLogical("mine", "pgoutput", 5, 0x1000); err != nil {
		t.Fatal(err)
	}
	f.rows = [][][]byte{remoteRow("mine", "0/3000", "0/2000", "750", "")}
	if _, err := f.sync(t); err == nil || !strings.Contains(err.Error(), `same name slot "mine" already exists on the standby`) {
		t.Fatalf("err = %v", err)
	}
	f.rows = [][][]byte{
		remoteRow("ahead", "0/5000", "0/2000", "750", ""),
		remoteRow("ephemeral", "", "", "", ""),
		remoteRow("lost", "", "", "", "wal_removed"),
	}
	if _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ahead", "ephemeral", "lost"} {
		if _, err := f.cfg.Slots.Get(name); err != xlog.ErrSlotNotFound {
			t.Fatalf("%s created locally (err %v)", name, err)
		}
	}
	if !strings.Contains(f.logBuf.String(), "skipping slot synchronization because the received slot sync LSN 0/5000") {
		t.Fatalf("log lacks the skip:\n%s", f.logBuf.String())
	}
}

func TestSlotSyncParamsValidate(t *testing.T) {
	ok := slotSyncParams{enabled: true, conninfo: "host=x", slotName: "p", hsFeedback: true, walLogical: true}
	if msg := ok.validate(); msg != "" {
		t.Fatalf("valid params: %q", msg)
	}
	for _, c := range []struct {
		mut  func(*slotSyncParams)
		want string
	}{
		{func(p *slotSyncParams) { p.walLogical = false }, `requires "wal_level" >= "logical"`},
		{func(p *slotSyncParams) { p.slotName = "" }, `requires "primary_slot_name" to be set`},
		{func(p *slotSyncParams) { p.hsFeedback = false }, `requires "hot_standby_feedback" to be enabled`},
		{func(p *slotSyncParams) { p.conninfo = "" }, `requires "primary_conninfo" to be set`},
	} {
		p := ok
		c.mut(&p)
		if msg := p.validate(); !strings.Contains(msg, c.want) {
			t.Errorf("validate = %q, want %q", msg, c.want)
		}
	}
}

func TestSlotSyncHelpers(t *testing.T) {
	if got := parseSyncLSN([]byte("1/2A000028")); got != 0x12A000028 {
		t.Errorf("parseSyncLSN = %X", got)
	}
	if parseSyncLSN(nil) != 0 || parseSyncLSN([]byte("junk")) != 0 {
		t.Error("parseSyncLSN of NULL / junk")
	}
	if !xidPrecedes(100, 200) || xidPrecedes(200, 100) {
		t.Error("xidPrecedes plain")
	}
	if !xidPrecedes(0xFFFFFFF0, 10) {
		t.Error("xidPrecedes across wraparound")
	}
	if !xidPrecedes(0, 750) || xidPrecedes(750, 0) {
		t.Error("xidPrecedes with InvalidTransactionId")
	}
}
