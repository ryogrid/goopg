package xlog

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSlotsCreateGetList pins the basic CRUD shape: creating a slot
// returns the snapshot, Get retrieves it, and List orders by name.
func TestSlotsCreateGetList(t *testing.T) {
	s, err := OpenSlots(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("primary", SlotPhysical, 0x100); err != nil {
		t.Fatalf("Create primary: %v", err)
	}
	if _, err := s.Create("backup", SlotPhysical, 0x200); err != nil {
		t.Fatalf("Create backup: %v", err)
	}
	got, err := s.Get("primary")
	if err != nil {
		t.Fatalf("Get primary: %v", err)
	}
	if got.RestartLSN != 0x100 || got.ConfirmedFlushLSN != 0x100 {
		t.Errorf("primary LSNs = (%x, %x), want (0x100, 0x100)",
			got.RestartLSN, got.ConfirmedFlushLSN)
	}
	list := s.List()
	if len(list) != 2 || list[0].Name != "backup" || list[1].Name != "primary" {
		t.Errorf("List = %+v, want [backup, primary]", list)
	}
}

// TestSlotsDuplicateRejected: a second Create with the same name must
// fail with ErrSlotExists, not silently overwrite the original.
func TestSlotsDuplicateRejected(t *testing.T) {
	s, _ := OpenSlots(t.TempDir())
	if _, err := s.Create("primary", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	_, err := s.Create("primary", SlotPhysical, 0x200)
	if !errors.Is(err, ErrSlotExists) {
		t.Errorf("dup Create err = %v, want ErrSlotExists", err)
	}
}

// TestSlotsInvalidName: upstream slot-name rules restrict to
// [a-z0-9_]{1,63}. Reject anything else.
func TestSlotsInvalidName(t *testing.T) {
	s, _ := OpenSlots(t.TempDir())
	cases := []string{"", "Has-Dash", "UPPER", "with space", "ümlaut"}
	for _, name := range cases {
		if _, err := s.Create(name, SlotPhysical, 0); !errors.Is(err, ErrSlotInvalidName) {
			t.Errorf("Create(%q) err = %v, want ErrSlotInvalidName", name, err)
		}
	}
}

// TestSlotsDropAndActiveGuard: an active slot can't be dropped (would
// pull WAL out from under a connected walsender); inactive drops
// succeed.
func TestSlotsDropAndActiveGuard(t *testing.T) {
	s, _ := OpenSlots(t.TempDir())
	if _, err := s.Create("primary", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	if err := s.Acquire("primary", 42); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := s.Drop("primary"); !errors.Is(err, ErrSlotInUse) {
		t.Errorf("Drop active err = %v, want ErrSlotInUse", err)
	}
	s.Release("primary", 42)
	if err := s.Drop("primary"); err != nil {
		t.Errorf("Drop inactive err = %v, want nil", err)
	}
	if _, err := s.Get("primary"); !errors.Is(err, ErrSlotNotFound) {
		t.Errorf("post-drop Get err = %v, want ErrSlotNotFound", err)
	}
}

// TestSlotsAcquireRelease: the slot carries its holder's pid from Acquire to
// Release, a refusal names that pid, only the holder's Release frees the
// slot, and a restart frees every slot. M0149-0082b.
func TestSlotsAcquireRelease(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenSlots(dir)
	if _, err := s.Create("a", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	holder := func(s *Slots) int32 {
		t.Helper()
		sl, err := s.Get("a")
		if err != nil {
			t.Fatal(err)
		}
		if sl.Active() != (sl.ActivePID != 0) {
			t.Errorf("Active() = %v with pid %d", sl.Active(), sl.ActivePID)
		}
		return sl.ActivePID
	}
	if err := s.Acquire("missing", 42); !errors.Is(err, ErrSlotNotFound) {
		t.Errorf("Acquire missing err = %v, want ErrSlotNotFound", err)
	}
	if err := s.Acquire("a", 0); err == nil {
		t.Error("Acquire with pid 0 succeeded")
	}
	if got := holder(s); got != 0 {
		t.Errorf("new slot held by %d", got)
	}
	if err := s.Acquire("a", 42); err != nil {
		t.Fatal(err)
	}
	const inUse = `replication slot "a" is active for PID 42`
	_, advErr := s.AdvancePhysical("a", 0x200)
	for what, err := range map[string]error{
		"Acquire": s.Acquire("a", 43), "Drop": s.Drop("a"), "AdvancePhysical": advErr,
	} {
		if !errors.Is(err, ErrSlotInUse) || err.Error() != inUse {
			t.Errorf("%s err = %v, want %q", what, err, inUse)
		}
	}
	// Saving the slot while it is held must not save its holder.
	if err := s.AdvanceConfirmedFlushLSN("a", 0x300); err != nil {
		t.Fatal(err)
	}
	s.Release("a", 43)
	if got := holder(s); got != 42 {
		t.Errorf("after another backend's Release: held by %d, want 42", got)
	}
	reopened, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := holder(reopened); got != 0 {
		t.Errorf("after a restart: held by %d, want nobody", got)
	}
	s.Release("a", 42)
	if got := holder(s); got != 0 {
		t.Errorf("after Release: held by %d, want nobody", got)
	}
}

// TestSlotsAdvanceLSN: AdvanceConfirmedFlushLSN moves both
// ConfirmedFlushLSN and RestartLSN forward but never backward.
// MinRestartLSN reflects the minimum across the registry.
// TestSlotsAcquireInvalidated pins ReplicationSlotAcquire's error_if_invalid
// (slot.c), which START_REPLICATION, the SQL decoding functions and
// pg_replication_slot_advance all use: an invalidated slot is refused with
// "can no longer access replication slot" and the cause in the DETAIL, and it
// stays free. A slot another backend holds still reports that first.
// M0149-0078o.
func TestSlotsAcquireInvalidated(t *testing.T) {
	s, _ := OpenSlots(t.TempDir())
	if _, err := s.Create("a", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("b", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	if err := s.Acquire("b", 7); err != nil {
		t.Fatal(err)
	}
	if inv, err := s.InvalidateWALRemoved(0x1000); err != nil || len(inv) != 2 {
		t.Fatalf("InvalidateWALRemoved = %v, %v", inv, err)
	}
	if err := s.Acquire("b", 42); !errors.Is(err, ErrSlotInUse) {
		t.Errorf("Acquire held invalidated slot err = %v, want ErrSlotInUse first", err)
	}
	s.Release("b", 7)
	_, advErr := s.AdvancePhysical("a", 0x2000)
	for what, err := range map[string]error{"Acquire": s.Acquire("a", 42), "AdvancePhysical": advErr} {
		var inv *SlotInvalidatedError
		if !errors.As(err, &inv) || !errors.Is(err, ErrSlotInvalidated) {
			t.Fatalf("%s err = %v, want SlotInvalidatedError", what, err)
		}
		if got, want := err.Error(), `can no longer access replication slot "a"`; got != want {
			t.Errorf("%s message = %q, want %q", what, got, want)
		}
		if got, want := inv.Detail(), `This replication slot has been invalidated due to "wal_removed".`; got != want {
			t.Errorf("%s detail = %q, want %q", what, got, want)
		}
	}
	if sl, _ := s.Get("a"); sl.Active() {
		t.Errorf("refused slot is held by %d", sl.ActivePID)
	}
}

func TestSlotsAdvanceLSN(t *testing.T) {
	s, _ := OpenSlots(t.TempDir())
	_, _ = s.Create("a", SlotPhysical, 0x100)
	_, _ = s.Create("b", SlotPhysical, 0x200)
	if err := s.AdvanceConfirmedFlushLSN("a", 0x150); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceConfirmedFlushLSN("a", 0x140); err != nil {
		t.Fatal(err) // no-op, but non-error
	}
	got, _ := s.Get("a")
	if got.ConfirmedFlushLSN != 0x150 || got.RestartLSN != 0x150 {
		t.Errorf("after advance, a = (%x, %x), want (0x150, 0x150)",
			got.ConfirmedFlushLSN, got.RestartLSN)
	}
	if min := s.MinRestartLSN(); min != 0x150 {
		t.Errorf("MinRestartLSN = %x, want 0x150 (a's value)", min)
	}
}

// TestSlotsPersistence: after Create, OpenSlots on the same dir
// recovers the slot, validating the on-disk JSON layout.
func TestSlotsPersistence(t *testing.T) {
	dir := t.TempDir()
	s1, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Create("primary", SlotPhysical, 0xCAFEBABE); err != nil {
		t.Fatal(err)
	}
	if err := s1.AdvanceConfirmedFlushLSN("primary", 0xDEADBEEF); err != nil {
		t.Fatal(err)
	}
	// File layout: <dir>/pg_replslot/primary/state
	statePath := filepath.Join(dir, "pg_replslot", "primary", "state")
	if _, err := readSlotFile(filepath.Dir(statePath)); err != nil {
		t.Fatalf("on-disk slot: %v", err)
	}
	s2, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s2.Get("primary")
	if err != nil {
		t.Fatal(err)
	}
	if got.ConfirmedFlushLSN != 0xDEADBEEF || got.RestartLSN != 0xDEADBEEF {
		t.Errorf("rehydrated primary = %+v, want LSNs 0xDEADBEEF", got)
	}
	// Active is in-memory only; must not have persisted.
	if got.Active() {
		t.Errorf("rehydrated primary.Active = true, want false")
	}
}

// TestCreateLogicalSlot pins the M0008 / 0008-0001 contract: a
// logical slot is created with the right Kind / Plugin / DatabaseOID,
// participates in MinRestartLSN, and round-trips through the
// per-slot state file.
func TestCreateLogicalSlot(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLogical("logical1", "pgoutput", 5, 0x500); err != nil {
		t.Fatalf("CreateLogical: %v", err)
	}
	got, err := s.Get("logical1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Kind != SlotLogical {
		t.Errorf("Kind=%q want %q", got.Kind, SlotLogical)
	}
	if got.Plugin != "pgoutput" || got.DatabaseOID != 5 {
		t.Errorf("Plugin=%q DatabaseOID=%d want (pgoutput, 5)", got.Plugin, got.DatabaseOID)
	}
	if got.RestartLSN != 0x500 || got.ConfirmedFlushLSN != 0x500 {
		t.Errorf("LSNs=(%x,%x) want (0x500,0x500)", got.RestartLSN, got.ConfirmedFlushLSN)
	}

	// Mix a physical slot in; both contribute to MinRestartLSN.
	if _, err := s.Create("phys1", SlotPhysical, 0x800); err != nil {
		t.Fatal(err)
	}
	if min := s.MinRestartLSN(); min != 0x500 {
		t.Errorf("MinRestartLSN=%x want 0x500 (logical pinning lower)", min)
	}

	// Reopen the registry — durable state must round-trip.
	s2, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := s2.Get("logical1")
	if err != nil {
		t.Fatal(err)
	}
	if got2.Kind != SlotLogical || got2.Plugin != "pgoutput" || got2.DatabaseOID != 5 {
		t.Errorf("reopened logical slot lost fields: %+v", got2)
	}
}

// TestCreateLogicalRequiresPluginAndDatabase: empty plugin or
// database must fail at Create time so an operator sees the
// configuration error before any walsender attaches.
func TestCreateLogicalRequiresPluginAndDatabase(t *testing.T) {
	s, _ := OpenSlots(t.TempDir())
	if _, err := s.CreateLogical("nopluging", "", 5, 0); !errors.Is(err, ErrSlotKindMismatch) {
		t.Errorf("empty plugin err=%v want ErrSlotKindMismatch", err)
	}
	if _, err := s.CreateLogical("nodb", "pgoutput", 0, 0); !errors.Is(err, ErrSlotKindMismatch) {
		t.Errorf("empty database err=%v want ErrSlotKindMismatch", err)
	}
}

// TestPhysicalSlotJSONUnchangedAcrossM0008 pins the wire-format
// forward-compat: a physical slot's persisted state has no
// `plugin`/`database`/`catalog_xmin` keys (omitempty), so a
// pre-M0008 slot file round-trips through reopen without the new
// fields appearing.
// TestSlotBinaryMagicVersionCRC verifies that a freshly written slot state
// file carries the correct PG magic, version, and CRC32C checksum.
func TestSlotBinaryMagicVersionCRC(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenSlots(dir)
	if _, err := s.Create("phys1", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "pg_replslot", "phys1", "state"))
	if err != nil {
		t.Fatal(err)
	}
	if len(body) < slotOnDiskSize {
		t.Fatalf("state file too short: %d bytes", len(body))
	}

	magic := binary.LittleEndian.Uint32(body[slotOffMagic:])
	if magic != slotMagic {
		t.Errorf("magic = 0x%x, want 0x%x", magic, slotMagic)
	}

	ver := binary.LittleEndian.Uint32(body[slotOffVersion:])
	if ver != slotVersion {
		t.Errorf("version = %d, want %d", ver, slotVersion)
	}

	stored := binary.LittleEndian.Uint32(body[slotOffChecksum:])
	computed := crc32.Checksum(body[slotChecksumFrom:slotOnDiskSize], pgSlotCRCTable)
	if stored != computed {
		t.Errorf("CRC mismatch: stored=0x%08x computed=0x%08x", stored, computed)
	}
}



// TestLogicalSlotStateFile: a logical slot's state file is PG's 200-byte
// ReplicationSlotOnDisk with its database's OID, which is what makes it
// logical to PG (SlotIsLogical), and it stays 200 bytes when it is saved
// again. Create refuses to make a logical slot without one. M0149-0125.
func TestLogicalSlotStateFile(t *testing.T) {
	dir := t.TempDir()
	s, _ := OpenSlots(dir)
	if _, err := s.CreateLogical("lo", "pgoutput", 16400, 0x500); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("ph", SlotPhysical, 0x500); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("bad", SlotLogical, 0x500); !errors.Is(err, ErrSlotKindMismatch) {
		t.Errorf("Create(SlotLogical) err = %v, want ErrSlotKindMismatch", err)
	}
	check := func(when, name string, wantOID uint32) {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(dir, "pg_replslot", name, "state"))
		if err != nil {
			t.Fatal(err)
		}
		// sizeof(ReplicationSlotOnDisk) is 200; slotdata.database is at 80.
		if len(body) != 200 {
			t.Fatalf("%s: %s is %d bytes, want 200", when, name, len(body))
		}
		if got := binary.LittleEndian.Uint32(body[80:]); got != wantOID {
			t.Errorf("%s: %s has database OID %d, want %d", when, name, got, wantOID)
		}
	}
	check("created", "lo", 16400)
	check("created", "ph", 0)
	if err := s.AdvanceConfirmedFlushLSN("lo", 0x600); err != nil {
		t.Fatal(err)
	}
	check("saved again", "lo", 16400)
}

// TestLegacyLogicalSlotFile: a state file from an older goopg (database OID 0
// and the database's name after PG's 200 bytes) is read as a logical slot
// and rewritten in PG's format with the database's OID. A slot whose database
// is unknown stays logical and is reported. The file is built here byte by
// byte, as the older build wrote it. M0149-0125.
func TestLegacyLogicalSlotFile(t *testing.T) {
	dir := t.TempDir()
	legacy := func(name, db string) {
		t.Helper()
		b := make([]byte, 264)
		binary.LittleEndian.PutUint32(b[0:], 0x1051CA1)
		binary.LittleEndian.PutUint32(b[8:], 5)
		binary.LittleEndian.PutUint32(b[12:], 184)
		copy(b[16:], name)
		binary.LittleEndian.PutUint64(b[96:], 0x500)  // restart_lsn
		binary.LittleEndian.PutUint64(b[112:], 0x600) // confirmed_flush
		copy(b[129:], "pgoutput")
		copy(b[200:], db)
		binary.LittleEndian.PutUint32(b[4:], crc32.Checksum(b[8:200], crc32.MakeTable(crc32.Castagnoli)))
		d := filepath.Join(dir, "pg_replslot", name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "state"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	legacy("old", "appdb")
	legacy("orphan", "dropped")
	s, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	unresolved, err := s.ResolveLegacyDatabases(func(name string) (uint32, bool) { return 16400, name == "appdb" })
	if err != nil || len(unresolved) != 1 || unresolved[0] != "orphan" {
		t.Fatalf("ResolveLegacyDatabases = %v, %v; want [orphan]", unresolved, err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "pg_replslot", "old", "state"))
	if err != nil || len(body) != 200 || binary.LittleEndian.Uint32(body[80:]) != 16400 {
		t.Errorf("rewritten file: %d bytes, err %v; want 200 bytes with OID 16400", len(body), err)
	}
	s, err = OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, oid := range map[string]uint32{"old": 16400, "orphan": 0} {
		got, err := s.Get(name)
		if err != nil || got.Kind != SlotLogical || got.DatabaseOID != oid || got.Plugin != "pgoutput" ||
			got.RestartLSN != 0x500 || got.ConfirmedFlushLSN != 0x600 {
			t.Errorf("%s reopened = %+v, %v", name, got, err)
		}
	}
}

// TestSlotsMinCatalogXmin pins the retention-consumer contract: MinCatalogXmin
// aggregates the smallest non-zero catalog_xmin across non-invalidated slots
// and skips physical slots (catalog_xmin==0), freshly created logical slots
// (catalog_xmin==0), and invalidated slots. This is the value the vacuum/prune
// horizon is held back to via mvcc.Manager.SetCatalogXminSource.
func TestSlotsMinCatalogXmin(t *testing.T) {
	s, _ := OpenSlots(t.TempDir())

	// No slots: nothing pinned.
	if got := s.MinCatalogXmin(); got != 0 {
		t.Fatalf("MinCatalogXmin (empty) = %d, want 0", got)
	}

	// Physical slot never pins a catalog horizon.
	if _, err := s.Create("phys", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	// Fresh logical slot has catalog_xmin==0 until the decoder reserves one.
	if _, err := s.CreateLogical("lfresh", "pgoutput", 5, 0x200); err != nil {
		t.Fatal(err)
	}
	if got := s.MinCatalogXmin(); got != 0 {
		t.Fatalf("MinCatalogXmin (phys + fresh logical) = %d, want 0", got)
	}

	// Two logical slots with distinct catalog_xmin — the minimum wins.
	if _, err := s.CreateLogical("l1", "pgoutput", 5, 0x300); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLogical("l2", "pgoutput", 5, 0x400); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceCatalogXmin("l1", 750); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceCatalogXmin("l2", 600); err != nil {
		t.Fatal(err)
	}
	if got := s.MinCatalogXmin(); got != 600 {
		t.Fatalf("MinCatalogXmin = %d, want 600 (l2's value)", got)
	}

	// Advancing l2 forward past l1 shifts the minimum to l1.
	if err := s.AdvanceCatalogXmin("l2", 800); err != nil {
		t.Fatal(err)
	}
	if got := s.MinCatalogXmin(); got != 750 {
		t.Fatalf("MinCatalogXmin after advance = %d, want 750 (l1's value)", got)
	}
}

// TestSlotsAdvanceCatalogXminMonotonicAndDurable pins two properties of the
// producer setter: catalog_xmin only moves forward (a smaller/equal xid is a
// no-op), and the advanced value is persisted so it survives a restart —
// otherwise catalog tuples a not-yet-reconnected decoder still needs could be
// pruned in the reconnection gap.
func TestSlotsAdvanceCatalogXminMonotonicAndDurable(t *testing.T) {
	dir := t.TempDir()
	s1, _ := OpenSlots(dir)
	if _, err := s1.CreateLogical("ls", "pgoutput", 5, 0x500); err != nil {
		t.Fatal(err)
	}
	if err := s1.AdvanceCatalogXmin("ls", 1000); err != nil {
		t.Fatal(err)
	}
	// Backward / equal are no-ops.
	if err := s1.AdvanceCatalogXmin("ls", 900); err != nil {
		t.Fatal(err)
	}
	if err := s1.AdvanceCatalogXmin("ls", 1000); err != nil {
		t.Fatal(err)
	}
	if err := s1.AdvanceCatalogXmin("ls", 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := s1.Get("ls"); got.CatalogXmin != 1000 {
		t.Fatalf("CatalogXmin = %d, want 1000 (backward/zero ignored)", got.CatalogXmin)
	}
	// Unknown slot errors.
	if err := s1.AdvanceCatalogXmin("nope", 1); !errors.Is(err, ErrSlotNotFound) {
		t.Fatalf("AdvanceCatalogXmin(unknown) err = %v, want ErrSlotNotFound", err)
	}
	// Durability: reopen and confirm the value survived.
	s2, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s2.Get("ls"); got.CatalogXmin != 1000 {
		t.Fatalf("CatalogXmin after reopen = %d, want 1000", got.CatalogXmin)
	}
	if min := s2.MinCatalogXmin(); min != 1000 {
		t.Fatalf("MinCatalogXmin after reopen = %d, want 1000", min)
	}
}

// TestSlotsInactiveSince follows PG's ReplicationSlot.inactive_since
// (slot.c): set when a slot is created, released, refused because it is
// invalidated, advanced, or loaded at startup — each slot gets its own time
// at load — and cleared while a process holds it. M0149-0078d.
func TestSlotsInactiveSince(t *testing.T) {
	base := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	tick := 0
	saved := slotsNow
	slotsNow = func() time.Time { tick++; return base.Add(time.Duration(tick) * time.Second) }
	t.Cleanup(func() { slotsNow = saved })
	at := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	get := func(s *Slots, name string) time.Time {
		t.Helper()
		sl, err := s.Get(name)
		if err != nil {
			t.Fatalf("slot %q: %v", name, err)
		}
		return sl.InactiveSince
	}

	dir := t.TempDir()
	s, _ := OpenSlots(dir)
	if _, err := s.Create("a", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	if got := get(s, "a"); !got.Equal(at(1)) {
		t.Errorf("after create = %v, want %v", got, at(1))
	}
	if err := s.Acquire("a", 7); err != nil {
		t.Fatal(err)
	}
	if got := get(s, "a"); !got.IsZero() {
		t.Errorf("while acquired = %v, want zero", got)
	}
	s.Release("a", 7)
	if got := get(s, "a"); !got.Equal(at(2)) {
		t.Errorf("after release = %v, want %v", got, at(2))
	}
	if _, err := s.AdvancePhysical("a", 0x200); err != nil {
		t.Fatal(err)
	}
	if got := get(s, "a"); !got.Equal(at(3)) {
		t.Errorf("after advance = %v, want %v", got, at(3))
	}
	if _, err := s.Create("b", SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}

	s2, err := OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	ta, tb := get(s2, "a"), get(s2, "b")
	if ta.Equal(tb) || ta.Before(at(5)) || tb.Before(at(5)) {
		t.Errorf("after load a=%v b=%v, want distinct times after %v", ta, tb, at(4))
	}

	if _, err := s2.InvalidateWALRemoved(0x1000); err != nil {
		t.Fatal(err)
	}
	before := get(s2, "a")
	if err := s2.Acquire("a", 9); !errors.Is(err, ErrSlotInvalidated) {
		t.Fatalf("Acquire invalidated err = %v", err)
	}
	if got := get(s2, "a"); !got.After(before) {
		t.Errorf("refused acquire left inactive_since at %v, want it set after %v", got, before)
	}
}
