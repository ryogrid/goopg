package initdb

import (
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam"
	"time"
	"strings"
	"fmt"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// TestStatReplicationRendersRegisteredSenders confirms the view's
// VirtualRows callback observes the live Senders registry: a row
// appears when a sender registers, the LSN columns reflect the
// post-Advance state, and the row vanishes after Unregister.
func TestStatReplicationRendersRegisteredSenders(t *testing.T) {
	cat := catalog.NewInMemory()
	senders := xlog.NewSenders()
	if err := registerStatReplicationView(cat, senders, nil, nil); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_stat_replication"})
	if !ok {
		t.Fatal("view not registered")
	}
	if got := tbl.VirtualRows(); len(got) != 0 {
		t.Fatalf("empty registry must yield 0 rows, got %d", len(got))
	}

	se := senders.Register(xlog.SenderState{
		PID:             4242,
		ApplicationName: "standby01",
		SlotName:        "phys_replica",
		ClientAddr:      "10.0.0.5:5432",
	})
	se.SetSentLSN(0x100)
	se.ApplyStandbyStatus(0xF0, 0xE0, 0xD0)

	rows := tbl.VirtualRows()
	if len(rows) != 1 {
		t.Fatalf("rows=%d, want 1", len(rows))
	}
	row := rows[0]
	// Column ordering: pid, usesysid, usename, application_name,
	// client_addr, client_hostname, client_port, backend_start,
	// backend_xmin, state, sent_lsn, write_lsn, flush_lsn,
	// replay_lsn, ...
	checks := []struct {
		idx  int
		col  string
		want string
	}{
		{0, "pid", "4242"},
		{3, "application_name", "standby01"},
		{4, "client_addr", "10.0.0.5"},
		{6, "client_port", "5432"},
		{9, "state", "streaming"},
		{10, "sent_lsn", "0/100"},
		{11, "write_lsn", "0/F0"},
		{12, "flush_lsn", "0/E0"},
		{13, "replay_lsn", "0/D0"},
		{18, "sync_state", "async"},
		{20, "slot_name", "phys_replica"},
	}
	for _, c := range checks {
		if row[c.idx] != c.want {
			t.Errorf("%s = %q, want %q", c.col, row[c.idx], c.want)
		}
	}

	senders.Unregister(se)
	if rows := tbl.VirtualRows(); len(rows) != 0 {
		t.Errorf("after unregister: rows=%d, want 0", len(rows))
	}
}

// TestStatWalReceiverRendersWhenRegistered confirms the
// pg_stat_wal_receiver view returns one row when a receiver is
// registered and zero rows otherwise. The receiver's progress
// updates flow into the snapshot.
func TestStatWalReceiverRendersWhenRegistered(t *testing.T) {
	cat := catalog.NewInMemory()
	receivers := xlog.NewReceivers()
	if err := registerStatWalReceiverView(cat, receivers); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_stat_wal_receiver"})
	if !ok {
		t.Fatal("view not registered")
	}
	if rows := tbl.VirtualRows(); len(rows) != 0 {
		t.Fatalf("no receiver: rows=%d, want 0", len(rows))
	}

	rec := receivers.Register(xlog.ReceiverState{
		PID:             1234,
		Status:          "streaming",
		ReceiveStartLSN: 0x100,
		SenderHost:      "primary-a:5432",
		SlotName:        "phys_replica",
		Conninfo:        "host=primary-a port=5432",
	})
	rec.SetReceivedLSN(0x200)

	rows := tbl.VirtualRows()
	if len(rows) != 1 {
		t.Fatalf("rows=%d, want 1", len(rows))
	}
	row := rows[0]
	// pid, status, receive_start_lsn, receive_start_tli,
	// written_lsn, flushed_lsn, received_tli, ...
	checks := []struct {
		idx  int
		col  string
		want string
	}{
		{0, "pid", "1234"},
		{1, "status", "streaming"},
		{2, "receive_start_lsn", "0/100"},
		{3, "receive_start_tli", "1"},
		{4, "written_lsn", "0/200"},
		{5, "flushed_lsn", "0/200"},
		{11, "slot_name", "phys_replica"},
		{12, "sender_host", "primary-a:5432"},
		{14, "conninfo", "host=primary-a port=5432"},
	}
	for _, c := range checks {
		if row[c.idx] != c.want {
			t.Errorf("%s = %q, want %q", c.col, row[c.idx], c.want)
		}
	}

	receivers.Unregister(rec)
	if rows := tbl.VirtualRows(); len(rows) != 0 {
		t.Errorf("after unregister: rows=%d, want 0", len(rows))
	}
}

// TestFormatLSN pins the upstream-aligned hex format. Operators
// using `psql -c "SELECT pg_lsn_diff('1/0', sent_lsn) FROM ..."`
// expect the X/X form, not decimal.
func TestFormatLSN(t *testing.T) {
	cases := []struct {
		in   uint64
		want string
	}{
		{0, "0/0"},
		{0x100, "0/100"},
		{0x100000000, "1/0"},
		{0x1_0000_00FF, "1/FF"},
	}
	for _, c := range cases {
		if got := formatLSN(c.in); got != c.want {
			t.Errorf("formatLSN(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestPgReplicationSlotsViewRendersBothKinds pins the M0008 /
// 0008-0001 contract: the view emits one row per persistent slot
// with the upstream-shaped column set. Logical-only fields
// (plugin, database, catalog_xmin) are populated for logical
// slots and empty for physical ones.
func TestPgReplicationSlotsViewRendersBothKinds(t *testing.T) {
	dir := t.TempDir()
	slots, err := xlog.OpenSlots(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slots.Create("phys1", xlog.SlotPhysical, 0x100); err != nil {
		t.Fatal(err)
	}
	cat := catalog.NewInMemory()
	dbOID, ok := cat.DatabaseDisplayOIDByName("postgres")
	if !ok || dbOID != catalog.PostgresDBOid {
		t.Fatalf("pg_database.oid of postgres = %d, %v; want %d", dbOID, ok, catalog.PostgresDBOid)
	}
	// template1's namespace OID is not its pg_database.oid.
	if oid, ok := cat.DatabaseDisplayOIDByName("template1"); ok && oid != 1 {
		t.Errorf("pg_database.oid of template1 = %d, want 1", oid)
	}
	if oid, ok := cat.DatabaseDisplayOIDByName("no such database"); ok {
		t.Errorf("an unknown database has OID %d", oid)
	}
	if _, err := slots.CreateLogical("logical1", "pgoutput", dbOID, 0x500); err != nil {
		t.Fatal(err)
	}
	if err := registerReplicationSlotsView(cat, slots, nil); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_replication_slots"})
	if !ok {
		t.Fatal("view not registered")
	}
	rows := tbl.VirtualRows()
	if len(rows) != 2 {
		t.Fatalf("rows=%d, want 2", len(rows))
	}

	// Column order pinned by the view definition: slot_name, plugin,
	// slot_type, datoid, database, temporary, active, active_pid,
	// xmin, catalog_xmin, restart_lsn, confirmed_flush_lsn,
	// wal_status, safe_wal_size, two_phase.
	byName := map[string][]string{}
	for _, r := range rows {
		byName[r[0]] = r
	}
	logical := byName["logical1"]
	if logical == nil {
		t.Fatal("logical1 row missing")
	}
	if logical[1] != "pgoutput" {
		t.Errorf("logical plugin=%q want pgoutput", logical[1])
	}
	if logical[2] != "logical" {
		t.Errorf("logical slot_type=%q want logical", logical[2])
	}
	if logical[3] != fmt.Sprint(dbOID) || logical[4] != "postgres" {
		t.Errorf("logical datoid=%q database=%q want %d and postgres", logical[3], logical[4], dbOID)
	}
	if logical[10] != "0/500" {
		t.Errorf("logical restart_lsn=%q want 0/500", logical[10])
	}
	if logical[12] != "reserved" {
		t.Errorf("logical wal_status=%q want reserved", logical[12])
	}

	// active_pid is an int4: NULL for a free slot, else its holder's pid.
	if got := tbl.Columns[7]; got.Name != "active_pid" || got.Type.Name != "int4" {
		t.Errorf("column 8 = %s %s, want active_pid int4", got.Name, got.Type.Name)
	}
	if logical[6] != "f" || logical[7] != catalog.VirtualNull {
		t.Errorf("free slot active=%q active_pid=%q want f and NULL", logical[6], logical[7])
	}
	if err := slots.Acquire("logical1", 4242); err != nil {
		t.Fatal(err)
	}
	for _, r := range tbl.VirtualRows() {
		if r[0] == "logical1" && (r[6] != "t" || r[7] != "4242") {
			t.Errorf("held slot active=%q active_pid=%q want t and 4242", r[6], r[7])
		}
	}

	phys := byName["phys1"]
	if phys == nil {
		t.Fatal("phys1 row missing")
	}
	if phys[1] != "" {
		t.Errorf("physical plugin=%q want empty", phys[1])
	}
	if phys[2] != "physical" {
		t.Errorf("physical slot_type=%q want physical", phys[2])
	}
	if phys[3] != catalog.VirtualNull {
		t.Errorf("physical datoid=%q want NULL", phys[3])
	}
	if phys[4] != "" {
		t.Errorf("physical database=%q want empty", phys[4])
	}
	// InvalidTransactionId renders as NULL (pg_get_replication_slots),
	// not as an empty string (M0149-0077g).
	if phys[8] != catalog.VirtualNull {
		t.Errorf("physical xmin=%q want NULL", phys[8])
	}
	if phys[9] != catalog.VirtualNull {
		t.Errorf("physical catalog_xmin=%q want NULL", phys[9])
	}
}

// TestPgPublicationViewRendersRows pins the M0008 / 0008-0003
// contract: a publication registered through the *catalog.PubSub
// shows up in pg_catalog.pg_publication with the upstream-shaped
// columns.
func TestPgPublicationViewRendersRows(t *testing.T) {
	cat := catalog.NewInMemory()
	ps := catalog.NewPubSub()
	if err := registerPublicationViews(cat, ps); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.CreatePublication("p1", []string{"public.items"}, catalog.DefaultPublicationOptions()); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_publication"})
	if !ok {
		t.Fatal("pg_publication view not registered")
	}
	rows := tbl.VirtualRows()
	if len(rows) != 1 {
		t.Fatalf("rows=%d want 1", len(rows))
	}
	row := rows[0]
	// Column order pinned by the view definition: oid, pubname,
	// pubowner, puballtables, pubinsert, pubupdate, pubdelete,
	// pubtruncate, pubviaroot.
	if row[1] != "p1" {
		t.Errorf("pubname=%q want p1", row[1])
	}
	if row[3] != "f" {
		t.Errorf("puballtables=%q want f", row[3])
	}
	if row[4] != "t" || row[5] != "t" || row[6] != "t" {
		t.Errorf("publish flags=%v want t/t/t", row[4:7])
	}
	if row[7] != "t" {
		t.Errorf("pubtruncate=%q want t (the default publish list includes truncate)", row[7])
	}
}

// TestPgSubscriptionViewRendersRows pins the same shape contract
// for pg_subscription. Conninfo and SlotName must round-trip.
func TestPgSubscriptionViewRendersRows(t *testing.T) {
	cat := catalog.NewInMemory()
	ps := catalog.NewPubSub()
	if err := registerSubscriptionViews(cat, ps); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.CreateSubscription("s1", "host=remote dbname=app", []string{"p1"}, "s1", true); err != nil {
		t.Fatal(err)
	}
	// A slot_name = NONE subscription (registry SlotName "") renders
	// subslotname NULL, as PG's subslotname IS NULL row does.
	if _, err := ps.CreateSubscription("s2", "host=remote dbname=app", []string{"p2"}, "", false); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_subscription"})
	if !ok {
		t.Fatal("pg_subscription view not registered")
	}
	rows := tbl.VirtualRows()
	if len(rows) != 2 {
		t.Fatalf("rows=%d want 2", len(rows))
	}
	byName := map[string][]string{}
	for _, r := range rows {
		byName[r[3]] = r
	}
	row := byName["s1"]
	if row == nil {
		t.Fatalf("no row for s1: %v", rows)
	}
	// oid, subdbid, subskiplsn (M0149-0071b), subname, subowner, subenabled, subbinary,
	// substream, subtwophasestate, subdisableonerr, subpasswordrequired,
	// subrunasowner, suborigin, subfailover, subconninfo, subslotname,
	// subsynccommit, subpublications.
	if row[3] != "s1" {
		t.Errorf("subname=%q want s1", row[3])
	}
	if row[5] != "t" {
		t.Errorf("subenabled=%q want t", row[5])
	}
	if row[14] != "host=remote dbname=app" {
		t.Errorf("subconninfo=%q", row[14])
	}
	if row[15] != "s1" {
		t.Errorf("subslotname=%q want s1", row[15])
	}
	if row[17] != "{p1}" {
		t.Errorf("subpublications=%q want {p1}", row[17])
	}
	// subsynccommit defaults to "off" (subscriptioncmds.c CreateSubscription);
	// it was a hard-coded "local" here while the heap row said "off".
	if row[16] != "off" {
		t.Errorf("subsynccommit=%q want off", row[16])
	}
	none := byName["s2"]
	if none == nil {
		t.Fatalf("no row for s2: %v", rows)
	}
	if none[15] != "" {
		t.Errorf("s2 subslotname=%q want \"\" (NULL: slot_name = NONE)", none[15])
	}
	if none[5] != "f" {
		t.Errorf("s2 subenabled=%q want f", none[5])
	}
}

// TestStatSubscriptionJoinsWorkers pins pg_stat_subscription as
// pg_subscription LEFT JOIN pg_stat_get_subscription(NULL): a subscription
// without a worker keeps a row with NULL worker columns, one with workers has
// a row for each, and a worker of an unknown subscription has none. A worker
// that has received nothing has a NULL LSN and times of -infinity
// (TIMESTAMP_NOBEGIN). M0149-0081a.
func TestStatSubscriptionJoinsWorkers(t *testing.T) {
	cat := catalog.NewInMemory()
	ps := catalog.NewPubSub()
	subs := xlog.NewSubscribers()
	if err := registerStatSubscriptionView(cat, ps, subs); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_stat_subscription"})
	if !ok {
		t.Fatal("pg_stat_subscription not registered")
	}
	check := func(when string, want ...[]string) {
		t.Helper()
		got := tbl.VirtualRows()
		if len(got) != len(want) {
			t.Fatalf("%s: %d rows, want %d: %q", when, len(got), len(want), got)
		}
		for i := range want {
			if strings.Join(got[i], "|") != strings.Join(want[i], "|") {
				t.Errorf("%s: row %d = %q\nwant %q", when, i, got[i], want[i])
			}
		}
	}
	const null = catalog.VirtualNull
	check("no subscriptions")

	a, err := ps.CreateSubscription("sub_a", "host=remote", []string{"p1"}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ps.CreateSubscription("sub_b", "host=remote", []string{"p1"}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	oidA, oidB := fmt.Sprint(a.OID), fmt.Sprint(b.OID)
	idleB := []string{oidB, "sub_b", null, null, null, null, null, null, null, null, null}
	check("no workers", []string{oidA, "sub_a", null, null, null, null, null, null, null, null, null}, idleB)

	apply := subs.Register(xlog.SubscriberState{SubID: a.OID, PID: 1001})
	parallel := subs.Register(xlog.SubscriberState{SubID: a.OID, WorkerType: xlog.SubscriberWorkerParallelApply, PID: 1002, LeaderPID: 1001})
	sync := subs.Register(xlog.SubscriberState{SubID: a.OID, WorkerType: xlog.SubscriberWorkerTablesync, PID: 1003, RelOID: 16400})
	subs.Register(xlog.SubscriberState{SubID: 999999, PID: 1004})
	const never = "-infinity"
	parallelRow := []string{oidA, "sub_a", "parallel apply", "1002", "1001", null, null, never, never, null, never}
	syncRow := []string{oidA, "sub_a", "table synchronization", "1003", null, "16400", null, never, never, null, never}
	check("workers started", []string{oidA, "sub_a", "apply", "1001", null, null, null, never, never, null, never}, parallelRow, syncRow, idleB)

	// UpdateWorkerStats: only a keepalive moves latest_end_*.
	sent := time.Date(2026, 1, 2, 3, 4, 5, 678901000, time.UTC)
	apply.UpdateStats(0x100, sent, false)
	row := tbl.VirtualRows()[0]
	if row[6] != "0/100" || row[7] != "2026-01-02 03:04:05.678901+00" || row[8] == never || row[9] != null || row[10] != never {
		t.Errorf("after a message: %q", row)
	}
	apply.UpdateStats(0x200, sent.Add(time.Second), true)
	row = tbl.VirtualRows()[0]
	if row[6] != "0/200" || row[9] != "0/200" || row[10] != "2026-01-02 03:04:06.678901+00" {
		t.Errorf("after a keepalive: %q", row)
	}

	for _, w := range []*xlog.Subscriber{apply, parallel, sync} {
		subs.Unregister(w)
	}
	check("workers gone", []string{oidA, "sub_a", null, null, null, null, null, null, null, null, null}, idleB)
}

// TestReplicationOriginStatusView pins pg_show_replication_origin_status: a
// row for each origin with progress state, 0/0 (not NULL) before any
// progress, a NULL name once the origin is gone, and no row for a
// subscription whose worker never started. M0149-0081b.
func TestReplicationOriginStatusView(t *testing.T) {
	cat := catalog.NewInMemory()
	ps := catalog.NewPubSub()
	mgr := transam.NewManager()
	if err := registerReplicationOriginStatusView(cat, ps, mgr); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_replication_origin_status"})
	if !ok {
		t.Fatal("pg_replication_origin_status not registered")
	}
	sub, err := ps.CreateSubscription("s", "host=remote", []string{"p1"}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if got := tbl.VirtualRows(); len(got) != 0 {
		t.Fatalf("no worker has started: %q", got)
	}
	id := executor.ReplOriginID(sub.OID)
	check := func(when, want string) {
		t.Helper()
		rows := tbl.VirtualRows()
		if len(rows) != 1 || strings.Join(rows[0], "|") != want {
			t.Errorf("%s: %q, want %q", when, rows, want)
		}
	}
	mgr.SetupReplOrigin(id)
	check("set up", fmt.Sprintf("%d|pg_%d|0/0|0/0", id, sub.OID))
	mgr.AdvanceReplOrigin(id, 0x1A0, 0x2B0)
	check("advanced", fmt.Sprintf("%d|pg_%d|0/1A0|0/2B0", id, sub.OID))
	if err := ps.DropSubscription("s"); err != nil {
		t.Fatal(err)
	}
	check("origin gone", fmt.Sprintf("%d|%s|0/1A0|0/2B0", id, catalog.VirtualNull))
	mgr.DropReplOrigin(id)
	if got := tbl.VirtualRows(); len(got) != 0 {
		t.Errorf("after the drop: %q", got)
	}
}

// TestStatSubscriptionStatsRendersPerSubscription confirms
// pg_stat_subscription_stats emits one row per subscription in the
// catalog.PubSub registry (NOT per apply worker), reporting the
// subscription's oid + name and all-zero error/conflict counters with a
// NULL stats_reset — matching a real PG 18.3 subscription that has never
// hit an apply/sync error, conflict, or reset.
func TestStatSubscriptionStatsRendersPerSubscription(t *testing.T) {
	cat := catalog.NewInMemory()
	ps := catalog.NewPubSub()
	if err := registerStatSubscriptionStatsView(cat, ps); err != nil {
		t.Fatal(err)
	}
	tbl, ok := cat.LookupTable(parser.ObjectName{Schema: "pg_catalog", Name: "pg_stat_subscription_stats"})
	if !ok {
		t.Fatal("pg_stat_subscription_stats not registered")
	}
	// Empty registry → zero rows (upstream: pg_subscription drives the join).
	if got := tbl.VirtualRows(); len(got) != 0 {
		t.Fatalf("empty registry must yield 0 rows, got %d", len(got))
	}

	sub, err := ps.CreateSubscription("sub_stats", "host=remote dbname=app", []string{"p1"}, "", true)
	if err != nil {
		t.Fatal(err)
	}

	rows := tbl.VirtualRows()
	if len(rows) != 1 {
		t.Fatalf("rows=%d want 1", len(rows))
	}
	row := rows[0]
	// Columns: subid, subname, apply_error_count, sync_error_count,
	// confl_insert_exists, confl_update_origin_differs, confl_update_exists,
	// confl_update_missing, confl_delete_origin_differs, confl_delete_missing,
	// confl_multiple_unique_conflicts, stats_reset.
	if len(row) != 12 {
		t.Fatalf("cols=%d want 12", len(row))
	}
	if want := fmt.Sprintf("%d", sub.OID); row[0] != want {
		t.Errorf("subid=%q want %q", row[0], want)
	}
	if row[1] != "sub_stats" {
		t.Errorf("subname=%q want sub_stats", row[1])
	}
	// Every counter (apply/sync errors + seven conflict types) is a faithful 0.
	for i := 2; i <= 10; i++ {
		if row[i] != "0" {
			t.Errorf("counter col %d = %q want 0", i, row[i])
		}
	}
	// stats_reset is NULL until the first reset (an empty string is not NULL).
	if row[11] != catalog.VirtualNull {
		t.Errorf("stats_reset=%q want NULL", row[11])
	}
}
