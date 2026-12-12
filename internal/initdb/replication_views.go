// Replication observability virtual views: `pg_stat_replication`
// (one row per active walsender) and `pg_stat_wal_receiver` (zero
// or one row, the standby's walreceiver if any).
//
// Column order and naming mirror upstream PG 18.x. Fields v0 doesn't
// track yet (sync_state, write_lag, flush_lag, replay_lag,
// reply_time on the sender; latest_end_lsn vs received_tli on the
// receiver) are emitted as either NULL-equivalent empty strings or
// "0", documented inline. The seam exists so a future loop can fill
// them without changing the catalog wiring.
//
// See docs/design/0005-0003-replication-observability.md.

package initdb

import (
	"fmt"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// registerStatReplicationView installs `pg_catalog.pg_stat_replication`
// backed by the process-wide *wal.Senders registry. The optional
// writer pointer surfaces M0010-0002's in-memory ring counters
// (`send_buffer_hits` / `send_buffer_misses` /
// `send_buffer_bytes_resident`) — these are cluster-wide rather
// than per-sender, so every row reports the same value. The
// counters live alongside the per-sender LSN fields here so an
// operator's `\watch pg_stat_replication` shows ring health in
// the same query.
func registerStatReplicationView(cat *catalog.InMemory, senders *xlog.Senders, writer *xlog.Writer, syncRep *xlog.SyncRep) error {
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_stat_replication",
		Columns: []catalog.Column{
			// pid is int4 as in PG (pg_stat_get_wal_senders' first OUT
			// column): 024_add_drop_pub.pl polls `pid != <old pid>`, which
			// a text column rejects (M0149-0052a). The other columns keep
			// the v0 all-text shape (M0149-0052b).
			{Name: "pid", Type: catalog.Type{Name: "int4"}},
			{Name: "usesysid", Type: catalog.Type{Name: "text"}},
			{Name: "usename", Type: catalog.Type{Name: "text"}},
			{Name: "application_name", Type: catalog.Type{Name: "text"}},
			{Name: "client_addr", Type: catalog.Type{Name: "text"}},
			{Name: "client_hostname", Type: catalog.Type{Name: "text"}},
			{Name: "client_port", Type: catalog.Type{Name: "text"}},
			{Name: "backend_start", Type: catalog.Type{Name: "text"}},
			{Name: "backend_xmin", Type: catalog.Type{Name: "text"}},
			{Name: "state", Type: catalog.Type{Name: "text"}},
			{Name: "sent_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "write_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "flush_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "replay_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "write_lag", Type: catalog.Type{Name: "text"}},
			{Name: "flush_lag", Type: catalog.Type{Name: "text"}},
			{Name: "replay_lag", Type: catalog.Type{Name: "text"}},
			{Name: "sync_priority", Type: catalog.Type{Name: "text"}},
			{Name: "sync_state", Type: catalog.Type{Name: "text"}},
			{Name: "reply_time", Type: catalog.Type{Name: "text"}},
			{Name: "slot_name", Type: catalog.Type{Name: "text"}},
			// M0010-0002 / M0010-0003: cluster-wide ring counters.
			// Per-sender breakdown isn't useful — every sender
			// reads from the same ring — so the same values
			// appear on every row for consistency with the
			// upstream-aligned per-row shape.
			{Name: "send_buffer_hits", Type: catalog.Type{Name: "text"}},
			{Name: "send_buffer_misses", Type: catalog.Type{Name: "text"}},
			{Name: "send_buffer_bytes_resident", Type: catalog.Type{Name: "text"}},
		},
		Virtual: true,
	}
	tbl.VirtualRows = func() [][]string {
		if senders == nil {
			return nil
		}
		var hits, misses uint64
		var resident int64
		if writer != nil {
			if ring := writer.MemRing(); ring != nil {
				hits = ring.Hits()
				misses = ring.Misses()
				resident = ring.BytesResident()
			}
		}
		hitsStr := fmt.Sprintf("%d", hits)
		missesStr := fmt.Sprintf("%d", misses)
		residentStr := fmt.Sprintf("%d", resident)
		snap := senders.Snapshot()
		out := make([][]string, 0, len(snap))
		for _, s := range snap {
			out = append(out, []string{
				fmt.Sprintf("%d", s.PID),
				"",                // usesysid: roles aren't oid-stable in v0
				"",                // usename
				s.ApplicationName, // application_name
				s.ClientAddr,      // client_addr
				"",                // client_hostname
				"",                // client_port (carried inside ClientAddr in v0)
				formatTime(s.BackendStart),
				"",      // backend_xmin: hot-standby feedback not wired in v0
				s.State, // state
				formatLSN(s.SentLSN),
				formatLSN(s.WriteLSN),
				formatLSN(s.FlushLSN),
				formatLSN(s.ReplayLSN),
				"00:00:00",               // write_lag: lag intervals not wired in v0
				"00:00:00",               // flush_lag
				"00:00:00",               // replay_lag
				syncPriority(syncRep, s), // sync_priority
				syncState(syncRep, s),    // sync_state
				"",                       // reply_time: not tracked per-message in v0
				s.SlotName,               // slot_name
				hitsStr,
				missesStr,
				residentStr,
			})
		}
		return out
	}
	return cat.RegisterVirtualTable(tbl)
}

// syncState returns the pg_stat_replication.sync_state string for the
// walsender's SyncRep slot ("async" without synchronous replication).
func syncState(syncRep *xlog.SyncRep, s xlog.SenderState) string {
	if syncRep == nil {
		return "async"
	}
	if s.SyncSlot < 0 {
		return syncRep.SyncStateFor(s.ApplicationName)
	}
	_, st := syncRep.SlotSyncState(s.SyncSlot)
	return st
}

// syncPriority returns the pg_stat_replication.sync_priority integer string
// for the walsender's SyncRep slot ("0" without synchronous replication).
func syncPriority(syncRep *xlog.SyncRep, s xlog.SenderState) string {
	if syncRep == nil {
		return "0"
	}
	if s.SyncSlot < 0 {
		return fmt.Sprintf("%d", syncRep.SyncPriorityFor(s.ApplicationName))
	}
	p, _ := syncRep.SlotSyncState(s.SyncSlot)
	return fmt.Sprintf("%d", p)
}

// registerStatWalReceiverView installs `pg_catalog.pg_stat_wal_receiver`
// backed by the process-wide *wal.Receivers registry. The view is
// empty when no walreceiver is registered (the standard "primary
// node" case).
func registerStatWalReceiverView(cat *catalog.InMemory, receivers *xlog.Receivers) error {
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_stat_wal_receiver",
		Columns: []catalog.Column{
			{Name: "pid", Type: catalog.Type{Name: "int4"}}, // PG int4; M0149-0078f
			{Name: "status", Type: catalog.Type{Name: "text"}},
			{Name: "receive_start_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "receive_start_tli", Type: catalog.Type{Name: "text"}},
			{Name: "written_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "flushed_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "received_tli", Type: catalog.Type{Name: "text"}},
			{Name: "last_msg_send_time", Type: catalog.Type{Name: "text"}},
			{Name: "last_msg_receipt_time", Type: catalog.Type{Name: "text"}},
			{Name: "latest_end_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "latest_end_time", Type: catalog.Type{Name: "text"}},
			{Name: "slot_name", Type: catalog.Type{Name: "text"}},
			{Name: "sender_host", Type: catalog.Type{Name: "text"}},
			{Name: "sender_port", Type: catalog.Type{Name: "text"}},
			{Name: "conninfo", Type: catalog.Type{Name: "text"}},
		},
		Virtual: true,
	}
	tbl.VirtualRows = func() [][]string {
		if receivers == nil {
			return nil
		}
		st, ok := receivers.Snapshot()
		if !ok {
			return nil
		}
		// receive_start_tli / received_tli: v0 is single-timeline,
		// always 1.
		// written_lsn / flushed_lsn: v0's writer treats Append +
		// FlushUpTo separately but the receiver only Appends; the
		// flush comes via the local writer's normal cadence. We
		// expose ReceivedLSN as the value of both for symmetry.
		// latest_end_* mirror the most-recent-message fields.
		return [][]string{{
			fmt.Sprintf("%d", st.PID),
			st.Status,
			formatLSN(st.ReceiveStartLSN),
			"1",
			formatLSN(st.ReceivedLSN),
			formatLSN(st.ReceivedLSN),
			"1",
			formatTime(st.LastMsgSendTime),
			formatTime(st.LastMsgReceiptTime),
			formatLSN(st.ReceivedLSN),
			formatTime(st.LastMsgReceiptTime),
			st.SlotName,
			st.SenderHost,
			"",
			st.Conninfo,
		}}
	}
	return cat.RegisterVirtualTable(tbl)
}

// registerStatSubscriptionView installs `pg_catalog.pg_stat_subscription`:
//
//	pg_subscription LEFT JOIN pg_stat_get_subscription(NULL)
//
// (system_views.sql, launcher.c). A subscription has one row per running
// worker, or a single row with NULL worker columns. The name comes from
// pg_subscription. A worker that has received nothing has a NULL LSN but a
// time of -infinity (TIMESTAMP_NOBEGIN). M0149-0081a.
//
// See docs/design/0008-0005-logical-replication-observability.md.
func registerStatSubscriptionView(cat *catalog.InMemory, ps *catalog.PubSub, subs *xlog.Subscribers) error {
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_stat_subscription",
		Columns: []catalog.Column{
			{Name: "subid", Type: catalog.Type{Name: "oid"}},
			{Name: "subname", Type: catalog.Type{Name: "name"}},
			{Name: "worker_type", Type: catalog.Type{Name: "text"}},
			{Name: "pid", Type: catalog.Type{Name: "int4"}},
			{Name: "leader_pid", Type: catalog.Type{Name: "int4"}},
			{Name: "relid", Type: catalog.Type{Name: "oid"}},
			{Name: "received_lsn", Type: catalog.Type{Name: "pg_lsn"}},
			{Name: "last_msg_send_time", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "last_msg_receipt_time", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "latest_end_lsn", Type: catalog.Type{Name: "pg_lsn"}},
			{Name: "latest_end_time", Type: catalog.Type{Name: "timestamptz"}},
		},
		Virtual: true,
	}
	number := func(n uint32) string {
		if n == 0 {
			return catalog.VirtualNull
		}
		return fmt.Sprintf("%d", n)
	}
	lsn := func(l uint64) string {
		if l == 0 {
			return catalog.VirtualNull
		}
		return formatLSN(l)
	}
	when := func(t time.Time) string {
		if t.IsZero() {
			return "-infinity"
		}
		return t.UTC().Format("2006-01-02 15:04:05.999999-07")
	}
	tbl.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		workers := map[uint32][]xlog.SubscriberState{}
		if subs != nil {
			for _, w := range subs.Snapshot() {
				workers[w.SubID] = append(workers[w.SubID], w)
			}
		}
		var out [][]string
		for _, s := range ps.Subscriptions() {
			row := []string{fmt.Sprintf("%d", s.OID), s.Name}
			if len(workers[s.OID]) == 0 {
				for len(row) < len(tbl.Columns) {
					row = append(row, catalog.VirtualNull)
				}
				out = append(out, row)
				continue
			}
			for _, w := range workers[s.OID] {
				out = append(out, []string{
					row[0], row[1],
					string(w.WorkerType),
					number(w.PID),
					number(w.LeaderPID),
					number(w.RelOID),
					lsn(w.ReceivedLSN),
					when(w.LastMsgSendTime),
					when(w.LastMsgReceiptTime),
					lsn(w.LatestEndLSN),
					when(w.LatestEndTime),
				})
			}
		}
		return out
	}
	return cat.RegisterVirtualTable(tbl)
}

// registerStatSubscriptionStatsView installs
// `pg_catalog.pg_stat_subscription_stats` backed by the *catalog.PubSub
// registry — one row PER SUBSCRIPTION (from pg_subscription), NOT per apply
// worker like the sibling pg_stat_subscription. Upstream's view is
//
//	SELECT ss.subid, s.subname, ss.apply_error_count, ss.sync_error_count,
//	       ss.confl_insert_exists, ss.confl_update_origin_differs,
//	       ss.confl_update_exists, ss.confl_update_missing,
//	       ss.confl_delete_origin_differs, ss.confl_delete_missing,
//	       ss.confl_multiple_unique_conflicts, ss.stats_reset
//	  FROM pg_subscription s, pg_stat_get_subscription_stats(s.oid) ss;
//
// (src/backend/catalog/system_views.sql). The counters and stats_reset come
// from the subscription's statistics entry (executor/pgstat_subscription.go);
// without one they are 0 and NULL. Column types are transcribed from
// pg_stat_get_subscription_stats' pg_proc.proallargtypes (subid oid, counters
// int8, stats_reset timestamptz); subname is name per pg_subscription.
//
// Rows track the subscription catalog itself, so a subscription with no live
// worker still appears (matching upstream: pg_subscription drives the join).
// See docs/design/0008-0005-logical-replication-observability.md.
func registerStatSubscriptionStatsView(cat *catalog.InMemory, ps *catalog.PubSub) error {
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_stat_subscription_stats",
		Columns: []catalog.Column{
			{Name: "subid", Type: catalog.Type{Name: "oid"}},
			{Name: "subname", Type: catalog.Type{Name: "name"}},
			{Name: "apply_error_count", Type: catalog.Type{Name: "int8"}},
			{Name: "sync_error_count", Type: catalog.Type{Name: "int8"}},
			{Name: "confl_insert_exists", Type: catalog.Type{Name: "int8"}},
			{Name: "confl_update_origin_differs", Type: catalog.Type{Name: "int8"}},
			{Name: "confl_update_exists", Type: catalog.Type{Name: "int8"}},
			{Name: "confl_update_missing", Type: catalog.Type{Name: "int8"}},
			{Name: "confl_delete_origin_differs", Type: catalog.Type{Name: "int8"}},
			{Name: "confl_delete_missing", Type: catalog.Type{Name: "int8"}},
			{Name: "confl_multiple_unique_conflicts", Type: catalog.Type{Name: "int8"}},
			{Name: "stats_reset", Type: catalog.Type{Name: "timestamptz"}},
		},
		Virtual: true,
	}
	tbl.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		subs := ps.Subscriptions()
		out := make([][]string, 0, len(subs))
		for _, s := range subs {
			st, _ := executor.SubscriptionStatsFor(s.OID)
			row := []string{
				fmt.Sprintf("%d", s.OID),
				s.Name,
				fmt.Sprintf("%d", st.ApplyErrors),
				fmt.Sprintf("%d", st.SyncErrors),
			}
			for _, n := range st.Conflicts {
				row = append(row, fmt.Sprintf("%d", n))
			}
			reset := catalog.VirtualNull
			if !st.Reset.IsZero() {
				reset = st.Reset.UTC().Format("2006-01-02 15:04:05.999999-07")
			}
			out = append(out, append(row, reset))
		}
		return out
	}
	return cat.RegisterVirtualTable(tbl)
}

// registerReplicationOriginStatusView installs
// `pg_catalog.pg_replication_origin_status`: SELECT * FROM
// pg_show_replication_origin_status() (system_views.sql, origin.c), one row
// per origin with progress state. external_id is NULL when the origin is
// gone, and a position without progress is 0/0, not NULL. M0149-0081b.
func registerReplicationOriginStatusView(cat *catalog.InMemory, ps *catalog.PubSub, mgr *transam.Manager) error {
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_replication_origin_status",
		Columns: []catalog.Column{
			{Name: "local_id", Type: catalog.Type{Name: "oid"}},
			{Name: "external_id", Type: catalog.Type{Name: "text"}},
			{Name: "remote_lsn", Type: catalog.Type{Name: "pg_lsn"}},
			{Name: "local_lsn", Type: catalog.Type{Name: "pg_lsn"}},
		},
		Virtual: true,
	}
	tbl.VirtualRows = func() [][]string {
		if ps == nil || mgr == nil {
			return nil
		}
		names := map[uint16]string{}
		for _, sub := range ps.Subscriptions() {
			names[executor.ReplOriginID(sub.OID)] = fmt.Sprintf("pg_%d", sub.OID)
		}
		var out [][]string
		for _, st := range mgr.ReplOriginStates() {
			name, ok := names[st.ID]
			if !ok {
				name = catalog.VirtualNull
			}
			out = append(out, []string{fmt.Sprintf("%d", st.ID), name, formatLSN(st.RemoteLSN), formatLSN(st.LocalLSN)})
		}
		return out
	}
	return cat.RegisterVirtualTable(tbl)
}

// registerReplicationSlotsView installs `pg_catalog.pg_replication_slots`
// backed by the process-wide *wal.Slots registry. Renders both
// physical and logical slots with the upstream PG 18.x column shape;
// columns goopg doesn't track yet (`temporary`) are placeholders, and
// `conflicting`, `invalidation_reason`, `failover` and `synced` are missing. See
// docs/design/0008-0001-logical-decoding-pipeline.md.
func registerReplicationSlotsView(cat *catalog.InMemory, slots *xlog.Slots, wal *xlog.Writer) error {
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_replication_slots",
		Columns: []catalog.Column{
			{Name: "slot_name", Type: catalog.Type{Name: "text"}},
			{Name: "plugin", Type: catalog.Type{Name: "text"}},
			{Name: "slot_type", Type: catalog.Type{Name: "text"}},
			{Name: "datoid", Type: catalog.Type{Name: "oid"}},
			{Name: "database", Type: catalog.Type{Name: "text"}},
			{Name: "temporary", Type: catalog.Type{Name: "bool"}}, // M0149-0038: PG types it bool
			{Name: "active", Type: catalog.Type{Name: "bool"}}, // PG types it bool (M0149-0072f)
			{Name: "active_pid", Type: catalog.Type{Name: "int4"}},
			{Name: "xmin", Type: catalog.Type{Name: "text"}},
			{Name: "catalog_xmin", Type: catalog.Type{Name: "text"}},
			{Name: "restart_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "confirmed_flush_lsn", Type: catalog.Type{Name: "text"}},
			{Name: "wal_status", Type: catalog.Type{Name: "text"}},
			{Name: "safe_wal_size", Type: catalog.Type{Name: "int8"}},
			{Name: "two_phase", Type: catalog.Type{Name: "bool"}}, // PG types it bool: 040 polls `two_phase AND ...` (M0149-0072f)
			{Name: "two_phase_at", Type: catalog.Type{Name: "text"}},
			// inactive_since (PG 17+): when the slot was last released;
			// NULL while it is in use. M0149-0078d.
			{Name: "inactive_since", Type: catalog.Type{Name: "timestamptz"}},
			// conflicting / invalidation_reason / failover / synced (PG 17+,
			// pg_get_replication_slots). M0149-0037.
			{Name: "conflicting", Type: catalog.Type{Name: "bool"}},
			{Name: "invalidation_reason", Type: catalog.Type{Name: "text"}},
			{Name: "failover", Type: catalog.Type{Name: "bool"}},
			{Name: "synced", Type: catalog.Type{Name: "bool"}},
		},
		Virtual: true,
	}
	tbl.VirtualRows = func() [][]string {
		if slots == nil {
			return nil
		}
		all := slots.List()
		// PG reads the write position and the settings once per call.
		var st *xlog.WALState
		if wal != nil && wal.SegmentSize() > 0 {
			st = &xlog.WALState{
				CurrPos:          max(wal.DrainedLSN(), wal.FlushedLSN()),
				MinSlotLSN:       slots.MinRestartLSN(),
				LastRemovedSegNo: wal.LastRemovedSegNo(),
				SegSize:          wal.SegmentSize(),
				Settings:         slots.KeepSettings(),
			}
		}
		out := make([][]string, 0, len(all))
		for _, sl := range all {
			walStatus, safeWALSize := slotWALColumns(sl, st)
			// pg_replication_slots is pg_get_replication_slots() LEFT
			// JOIN pg_database ON datoid = oid. M0149-0125.
			datoid, database := catalog.VirtualNull, sl.LegacyDatabase
			if sl.DatabaseOID != 0 {
				datoid = fmt.Sprintf("%d", sl.DatabaseOID)
				database, _ = cat.DatabaseNameByDisplayOID(sl.DatabaseOID)
			}
			out = append(out, []string{
				sl.Name,
				sl.Plugin,
				string(sl.Kind),
				datoid,
				database,
				boolText(sl.Temporary), // RS_TEMPORARY (synced slots not yet sync-ready; M0149-0038)
				boolText(sl.Active()),
				slotActivePID(sl),
				// xmin: a physical slot's hot_standby_feedback xmin
				// (M0149-0077i); NULL when invalid (M0149-0077g).
				formatXmin(sl.Xmin),
				formatXmin(sl.CatalogXmin),
				lsnOrNull(sl.RestartLSN),
				slotConfirmedFlush(sl),
				walStatus,
				safeWALSize,
				boolText(sl.TwoPhase), // two_phase (M0149-0068a)
				twoPhaseAtText(sl),
				slotInactiveSince(sl),
				slotConflicting(sl),
				slotInvalidationReason(sl),
				boolText(sl.Failover), // M0149-0038
				boolText(sl.Synced),   // set by the slot sync worker (M0149-0038)
			})
		}
		return out
	}
	return cat.RegisterVirtualTable(tbl)
}

// slotConflicting is pg_replication_slots.conflicting: NULL for a physical
// slot; for a logical one, whether it was invalidated by a recovery
// conflict (rows_removed or wal_level_insufficient).
func slotConflicting(sl xlog.Slot) string {
	if sl.Kind != xlog.SlotLogical {
		return catalog.VirtualNull
	}
	switch sl.InvalidationCause {
	case "rows_removed", "wal_level_insufficient":
		return "t"
	}
	return "f"
}

// slotInvalidationReason is pg_replication_slots.invalidation_reason:
// NULL for a valid slot, else GetSlotInvalidationCauseName.
func slotInvalidationReason(sl xlog.Slot) string {
	if !sl.Invalidated {
		return catalog.VirtualNull
	}
	if sl.InvalidationCause == "" {
		return "wal_removed"
	}
	return sl.InvalidationCause
}

// slotInactiveSince renders pg_replication_slots.inactive_since: NULL while a
// backend holds the slot (or if it was never stamped), else the time in UTC.
func slotInactiveSince(sl xlog.Slot) string {
	if sl.Active() || sl.InactiveSince.IsZero() {
		return catalog.VirtualNull
	}
	return sl.InactiveSince.UTC().Format("2006-01-02 15:04:05.999999-07")
}

// registerPublicationViews installs `pg_catalog.pg_publication`,
// `pg_catalog.pg_publication_rel`, and `pg_catalog.pg_publication_tables`
// backed by the *catalog.PubSub registry. Column shapes mirror
// upstream PG 18.x. Columns goopg doesn't yet track
// (`pubowner`, `pubviaroot`, `prqual`, `prattrs`) emit empty
// strings / `f`. See
// docs/design/0008-0003-publication-subscription-ddl.md.
func registerPublicationViews(cat *catalog.InMemory, ps *catalog.PubSub) error {
	pgPub := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_publication",
		Columns: []catalog.Column{
			{Name: "oid", Type: catalog.Type{Name: "text"}},
			{Name: "pubname", Type: catalog.Type{Name: "text"}},
			{Name: "pubowner", Type: catalog.Type{Name: "text"}},
			// Boolean flags: declared bool so the analyzer types bare
			// column refs as boolean. psql's `\d` publication probe issues
			// `WHERE p.puballtables AND pg_relation_is_publishable(...)`,
			// which fails with "operator AND requires boolean operands"
			// if these are typed text. VirtualRows emits "t"/"f" (boolText),
			// which TypedVirtualCell decodes to BooleanConst. M0097-0023.
			{Name: "puballtables", Type: catalog.Type{Name: "bool"}},
			{Name: "pubinsert", Type: catalog.Type{Name: "bool"}},
			{Name: "pubupdate", Type: catalog.Type{Name: "bool"}},
			{Name: "pubdelete", Type: catalog.Type{Name: "bool"}},
			{Name: "pubtruncate", Type: catalog.Type{Name: "bool"}},
			{Name: "pubviaroot", Type: catalog.Type{Name: "bool"}},
			// pubgencols (PG18): generated-column publish mode. 'n'(none) if
			// generated column data is not published, 's'(stored) if it is.
			// pg_dump's getPublications selects this column. goopg does not
			// publish generated columns, so 'n' is correct. See pg_publication.h.
			{Name: "pubgencols", Type: catalog.Type{Name: "char"}},
		},
		Virtual: true,
	}
	pgPub.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		out := make([][]string, 0)
		for _, pub := range ps.Publications() {
			out = append(out, []string{
				fmt.Sprintf("%d", pub.OID),
				pub.Name,
				fmt.Sprintf("%d", pub.Owner), // pubowner
				boolText(pub.AllTables),
				boolText(pub.PublishInsert),
				boolText(pub.PublishUpdate),
				boolText(pub.PublishDelete),
				boolText(pub.PublishTruncate),
				boolText(pub.PublishViaRoot),
				string(pub.GenColsType()),
			})
		}
		return out
	}
	if err := cat.RegisterVirtualTable(pgPub); err != nil {
		return err
	}

	pgPubRel := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_publication_rel",
		Columns: []catalog.Column{
			{Name: "oid", Type: catalog.Type{Name: "oid"}},
			{Name: "prpubid", Type: catalog.Type{Name: "oid"}},
			{Name: "prrelid", Type: catalog.Type{Name: "oid"}},
			{Name: "prqual", Type: catalog.Type{Name: "text"}},
			{Name: "prattrs", Type: catalog.Type{Name: "int2vector"}},
		},
		Virtual: true,
	}
	pgPubRel.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		out := make([][]string, 0)
		for _, pub := range ps.Publications() {
			if pub.AllTables {
				continue
			}
			for _, qname := range pub.Tables {
				relOID := lookupRelOID(cat, qname)
				// prattrs is NULL without a column list; with one, the
				// listed columns' attnums in table order (int2vector
				// text). prqual is the row filter's text, NULL without
				// one (M0149-0059c). They were
				// "", which psql's \dRp+ (describe.c) reads as present
				// and prints as `"public.t" () WHERE`.
				prattrs := catalog.VirtualNull
				if cols, ok := pub.Columns[qname]; ok {
					prattrs = publicationAttnumsText(cat, qname, cols)
				}
				prqual := catalog.VirtualNull
				if q, ok := pub.RowFilters[qname]; ok && q != "" {
					prqual = q
				}
				out = append(out, []string{
					"", // oid of the pg_publication_rel row itself
					fmt.Sprintf("%d", pub.OID),
					relOID,
					prqual,
					prattrs,
				})
			}
		}
		return out
	}
	if err := cat.RegisterVirtualTable(pgPubRel); err != nil {
		return err
	}

	pgPubTables := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_publication_tables",
		Columns: []catalog.Column{
			{Name: "pubname", Type: catalog.Type{Name: "text"}},
			{Name: "schemaname", Type: catalog.Type{Name: "text"}},
			{Name: "tablename", Type: catalog.Type{Name: "text"}},
			{Name: "attnames", Type: catalog.Type{Name: "text"}},
			{Name: "rowfilter", Type: catalog.Type{Name: "text"}},
		},
		Virtual: true,
	}
	pgPubTables.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		out := make([][]string, 0)
		for _, pub := range ps.Publications() {
			if pub.AllTables {
				// Only publishable tables (is_publishable_class), of the
				// publication's own database. M0149-0041b.
				for _, t := range catalog.AllTablesPublicationRelations(cat, pub.DBOid, pub.PublishViaRoot) {
					out = append(out, pubTableRow(pub.Name, t.Schema, t.Name))
				}
				continue
			}
			listed := map[string]bool{}
			for _, qname := range pub.Tables {
				schema, name := splitQualifiedName(qname)
				// A partitioned member lists as its leaf partitions
				// (pg_get_publication_tables, viaroot = false).
				if t, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: name}, pub.DBOid); ok && len(t.PartitionKey) > 0 && !pub.PublishViaRoot {
					for _, leaf := range catalog.PublicationLeafTables(cat, t, pub.DBOid) {
						if !listed[leaf.Schema+"."+leaf.Name] {
							listed[leaf.Schema+"."+leaf.Name] = true
							out = append(out, pubTableRowFiltered(pub, leaf.Schema, leaf.Name))
						}
					}
					continue
				}
				listed[schema+"."+name] = true
				out = append(out, pubTableRowFiltered(pub, schema, name))
			}
			// FOR TABLES IN SCHEMA members (pg_get_publication_tables).
			for _, t := range catalog.PublicationSchemaTablesMode(cat, pub.Schemas, pub.DBOid, pub.PublishViaRoot) {
				if !listed[t.Schema+"."+t.Name] {
					out = append(out, pubTableRow(pub.Name, t.Schema, t.Name))
				}
			}
		}
		return out
	}
	return cat.RegisterVirtualTable(pgPubTables)
}

// registerSubscriptionViews installs `pg_catalog.pg_subscription`
// and `pg_catalog.pg_subscription_rel` backed by *catalog.PubSub.
// `pg_subscription_rel` emits zero rows in this loop — tablesync
// state lives in the apply worker (0008-0004).
func registerSubscriptionViews(cat *catalog.InMemory, ps *catalog.PubSub) error {
	pgSub := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_subscription",
		Columns: []catalog.Column{
			{Name: "oid", Type: catalog.Type{Name: "text"}},
			{Name: "subdbid", Type: catalog.Type{Name: "text"}},
			// subskiplsn (ALTER SUBSCRIPTION ... SKIP), in PG's column
			// position; rendered %X/%X. M0149-0071b.
			{Name: "subskiplsn", Type: catalog.Type{Name: "text"}},
			{Name: "subname", Type: catalog.Type{Name: "text"}},
			{Name: "subowner", Type: catalog.Type{Name: "text"}},
			// The flag columns are bool, as in PG, so a poll such as
			// 029's `subenabled = false` type-checks (text = bool was
			// rejected). M0149-0071a.
			{Name: "subenabled", Type: catalog.Type{Name: "bool"}},
			{Name: "subbinary", Type: catalog.Type{Name: "bool"}},
			{Name: "substream", Type: catalog.Type{Name: "text"}},
			{Name: "subtwophasestate", Type: catalog.Type{Name: "text"}},
			{Name: "subdisableonerr", Type: catalog.Type{Name: "bool"}},
			// subpasswordrequired/subrunasowner/suborigin/subfailover
			// (PG16+/17+ additions) are selected by name in real pg_dump's
			// getSubscriptions() query — an unresolvable column reference
			// aborts the query outright (same "pg_dump exits nonzero"
			// hazard subowner had before DU-002 slice 422). goopg tracks
			// none of these per-subscription yet, so they render the
			// upstream CREATE SUBSCRIPTION default: password required,
			// not run-as-owner, origin 'any', failover off.
			{Name: "subpasswordrequired", Type: catalog.Type{Name: "bool"}},
			{Name: "subrunasowner", Type: catalog.Type{Name: "bool"}},
			{Name: "suborigin", Type: catalog.Type{Name: "text"}},
			{Name: "subfailover", Type: catalog.Type{Name: "bool"}},
			{Name: "subconninfo", Type: catalog.Type{Name: "text"}},
			{Name: "subslotname", Type: catalog.Type{Name: "text"}},
			{Name: "subsynccommit", Type: catalog.Type{Name: "text"}},
			{Name: "subpublications", Type: catalog.Type{Name: "text"}},
		},
		Virtual: true,
	}
	pgSub.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		out := make([][]string, 0)
		for _, sub := range ps.Subscriptions() {
			ro := boolText(sub.RunAsOwner)
			out = append(out, []string{
				fmt.Sprintf("%d", sub.OID),
				// subdbid must match pg_database.oid for the live database so
				// pg_dump's `s.subdbid = (SELECT oid FROM pg_database WHERE
				// datname = current_database())` filter actually matches a row.
				// The live database is "postgres", whose pg_database.oid is
				// catalog.PostgresDBOid (5) as in PG (M0149-0001a1 S2).
				fmt.Sprintf("%d", catalog.PostgresDBOid), // subdbid
				catalog.FormatLSN(sub.SkipLSN),           // subskiplsn (M0149-0071b)
				sub.Name,
				fmt.Sprintf("%d", sub.Owner), // subowner
				boolText(sub.Enabled),
				boolText(sub.Binary), // subbinary
				subStreamText(sub.Streaming), // substream (M0149-0063b)
				sub.TwoPhase(), // subtwophasestate (M0149-0068b)
				boolText(sub.DisableOnErr), // subdisableonerr (M0149-0071a)
				boolText(!sub.PasswordNotRequired), // subpasswordrequired (M0149-0116)
				ro,    // subrunasowner
				subOriginText(sub.Origin),    // suborigin (M0149-0062a)
				"f",   // subfailover (upstream default)
				sub.Conninfo,
				sub.SlotName,
				sub.SubSyncCommit(), // subsynccommit
				formatStringList(sub.Publications),
			})
		}
		return out
	}
	if err := cat.RegisterVirtualTable(pgSub); err != nil {
		return err
	}

	// pg_replication_origin (roident, roname): CreateSubscription makes the
	// origin pg_<subid> (replorigin_create) and DropSubscription drops it,
	// so goopg derives one row per subscription — roident as the apply
	// worker assigns it (replOrigin: subid % 65534 + 1). 021_twophase's
	// cleanup counts it. M0149-0068b.
	pgOrigin := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_replication_origin",
		Columns: []catalog.Column{
			{Name: "roident", Type: catalog.Type{Name: "text"}},
			{Name: "roname", Type: catalog.Type{Name: "text"}},
		},
		Virtual: true,
	}
	pgOrigin.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		var out [][]string
		for _, sub := range ps.Subscriptions() {
			out = append(out, []string{
				fmt.Sprintf("%d", executor.ReplOriginID(sub.OID)),
				fmt.Sprintf("pg_%d", sub.OID),
			})
		}
		return out
	}
	if err := cat.RegisterVirtualTable(pgOrigin); err != nil {
		return err
	}

	pgSubRel := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_subscription_rel",
		Columns: []catalog.Column{
			{Name: "srsubid", Type: catalog.Type{Name: "text"}},
			{Name: "srrelid", Type: catalog.Type{Name: "text"}},
			{Name: "srsubstate", Type: catalog.Type{Name: "text"}},
			{Name: "srsublsn", Type: catalog.Type{Name: "text"}},
		},
		Virtual: true,
	}
	pgSubRel.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		all := ps.AllSubscriptionRels()
		out := make([][]string, 0, len(all))
		for _, sr := range all {
			lsn := ""
			if sr.LSN != 0 {
				lsn = formatLSN(sr.LSN)
			}
			out = append(out, []string{
				fmt.Sprintf("%d", sr.SubID),
				fmt.Sprintf("%d", sr.RelOID),
				sr.State,
				lsn,
			})
		}
		return out
	}
	if err := cat.RegisterVirtualTable(pgSubRel); err != nil {
		return err
	}

	// pg_publication_namespace — one row per FOR TABLES IN SCHEMA member
	// (pnpubid, pnnspid). The row's own oid is not tracked (empty, like
	// pg_publication_rel's). M0149-0053a.
	pgPubNS := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_publication_namespace",
		Columns: []catalog.Column{
			{Name: "oid", Type: catalog.Type{Name: "oid"}},
			{Name: "pnpubid", Type: catalog.Type{Name: "oid"}},
			{Name: "pnnspid", Type: catalog.Type{Name: "oid"}},
		},
		Virtual: true,
	}
	pgPubNS.VirtualRows = func() [][]string {
		if ps == nil {
			return nil
		}
		var out [][]string
		for _, pub := range ps.Publications() {
			for _, sch := range pub.Schemas {
				nsp := cat.SchemaOID(sch, pub.DBOid)
				if nsp == 0 {
					continue
				}
				out = append(out, []string{"", fmt.Sprintf("%d", pub.OID), fmt.Sprintf("%d", nsp)})
			}
		}
		return out
	}
	return cat.RegisterVirtualTable(pgPubNS)
}

// lookupRelOID resolves a qualified table name ("schema.name" or
// just "name") to its OID via the catalog's LookupTable. Empty
// when the table isn't registered — keeps `pg_publication_rel`
// well-formed even for stale publication entries.
// publicationAttnumsText renders a column list as prattrs' int2vector text:
// the listed columns' attnums (Ordinal + 1) in table order.
func publicationAttnumsText(cat *catalog.InMemory, qname string, cols []string) string {
	schema, name := splitQualifiedName(qname)
	t, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: name})
	if !ok {
		return catalog.VirtualNull
	}
	want := map[string]bool{}
	for _, c := range cols {
		want[c] = true
	}
	var parts []string
	for _, c := range t.Columns {
		if want[c.Name] && !c.Dropped {
			parts = append(parts, fmt.Sprintf("%d", c.Ordinal+1))
		}
	}
	return strings.Join(parts, " ")
}

func lookupRelOID(cat *catalog.InMemory, qname string) string {
	schema, name := splitQualifiedName(qname)
	t, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: name})
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d", t.OID)
}

// splitQualifiedName splits "schema.name" into ("schema", "name");
// a single bare name returns ("", name).
func splitQualifiedName(qname string) (string, string) {
	for i := 0; i < len(qname); i++ {
		if qname[i] == '.' {
			return qname[:i], qname[i+1:]
		}
	}
	return "", qname
}

func pubTableRow(pubname, schema, table string) []string {
	if schema == "" {
		schema = "public"
	}
	return []string{pubname, schema, table, "", ""}
}

// pubTableRowFiltered is pubTableRow with the view's rowfilter column
// (pg_get_expr(gpt.qual, gpt.relid)): the publication's row filter for the
// table, empty without one. M0149-0059c.
func pubTableRowFiltered(pub *catalog.Publication, schema, table string) []string {
	row := pubTableRow(pub.Name, schema, table)
	if q, ok := catalog.PublicationRowFilter(pub, row[1], table); ok {
		row[4] = q
	}
	return row
}

func formatStringList(xs []string) string {
	if len(xs) == 0 {
		return "{}"
	}
	out := "{"
	for i, x := range xs {
		if i > 0 {
			out += ","
		}
		out += x
	}
	return out + "}"
}

// lsnOrNull renders an LSN column that is NULL for InvalidXLogRecPtr
// (pg_get_replication_slots, slotfuncs.c). M0149-0078a.
func lsnOrNull(lsn uint64) string {
	if lsn == 0 {
		return catalog.VirtualNull
	}
	return formatLSN(lsn)
}

// slotConfirmedFlush renders confirmed_flush_lsn. A PG physical slot never
// sets confirmed_flush, so it is NULL there. goopg's registry moves both
// positions of a physical slot; only the view hides it (deferral ledger).
func slotConfirmedFlush(s xlog.Slot) string {
	if s.Kind == xlog.SlotPhysical {
		return catalog.VirtualNull
	}
	return lsnOrNull(s.ConfirmedFlushLSN)
}

// slotWALColumns renders wal_status and safe_wal_size as
// pg_get_replication_slots does (slotfuncs.c): wal_status from
// GetWALAvailability (NULL for a slot that reserves no WAL, lost for an
// invalidated one unless a walsender still holds it, which shows
// unreserved), and safe_wal_size NULL for a lost slot and while
// max_slot_wal_keep_size is negative. st is nil when no WAL writer is
// attached; then a valid slot shows reserved and safe_wal_size is NULL.
// M0149-0078a/b.
func slotWALColumns(s xlog.Slot, st *xlog.WALState) (walStatus, safeWALSize string) {
	state := xlog.WALAvailReserved
	switch {
	case s.Invalidated:
		state = xlog.WALAvailRemoved
	case s.RestartLSN == 0:
		state = xlog.WALAvailInvalidLSN
	case st != nil:
		state = xlog.GetWALAvailability(s.RestartLSN, *st)
	}
	switch state {
	case xlog.WALAvailInvalidLSN:
		walStatus = catalog.VirtualNull
	case xlog.WALAvailReserved:
		walStatus = "reserved"
	case xlog.WALAvailExtended:
		walStatus = "extended"
	case xlog.WALAvailUnreserved:
		walStatus = "unreserved"
	default:
		walStatus = "lost"
		if s.RestartLSN != 0 && s.Active() {
			walStatus, state = "unreserved", xlog.WALAvailUnreserved
		}
	}
	if state == xlog.WALAvailRemoved || st == nil || st.Settings.MaxSlotWALKeepSizeMB < 0 {
		return walStatus, catalog.VirtualNull
	}
	return walStatus, fmt.Sprintf("%d", xlog.SafeWALSize(s.RestartLSN, st.CurrPos, st.Settings, st.SegSize))
}

// slotActivePID renders active_pid: the holder's pid, or NULL when nobody
// holds the slot (pg_get_replication_slots, slotfuncs.c). M0149-0082b.
func slotActivePID(s xlog.Slot) string {
	if !s.Active() {
		return catalog.VirtualNull
	}
	return fmt.Sprintf("%d", s.ActivePID)
}

// formatXmin renders a slot xid column: NULL for InvalidTransactionId
// (pg_get_replication_slots: `nulls[i] = true` when !TransactionIdIsValid).
func formatXmin(xid uint64) string {
	if xid == 0 {
		return catalog.VirtualNull
	}
	return fmt.Sprintf("%d", xid)
}

func boolText(b bool) string {
	if b {
		return "t"
	}
	return "f"
}

// formatLSN renders a uint64 byte position in PostgreSQL's
// `XXXXXXXX/XXXXXXXX` hex form. Mirrors upstream's
// `pg_lsn_out` / LSN-formatting macros so an operator's existing
// `\watch pg_stat_replication` muscle memory transfers verbatim.
// LSN 0 renders as "0/0" (the upstream "no LSN known" sentinel).
func formatLSN(lsn uint64) string {
	hi := uint32(lsn >> 32)
	lo := uint32(lsn)
	return fmt.Sprintf("%X/%X", hi, lo)
}

// formatTime renders an absolute instant in upstream's
// `YYYY-MM-DD HH:MM:SS.mmm-TZ` form. Zero time renders as "" so the
// view doesn't surface placeholder timestamps for unset fields.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05.000-07")
}

// subStreamText is pg_subscription.substream for a registry subscription:
// "f" when unset. M0149-0063b.
func subStreamText(mode string) string {
	if mode == "" {
		return "f"
	}
	return mode
}

// subOriginText is pg_subscription.suborigin: "any" (LOGICALREP_ORIGIN_ANY)
// when unset. M0149-0062a.
func subOriginText(origin string) string {
	if origin == "" {
		return "any"
	}
	return origin
}

// twoPhaseAtText is pg_replication_slots.two_phase_at: NULL unless the
// slot decodes prepared transactions. M0149-0068a.
func twoPhaseAtText(sl xlog.Slot) string {
	if !sl.TwoPhase || sl.TwoPhaseAt == 0 {
		return ""
	}
	return formatLSN(sl.TwoPhaseAt)
}

// registerStatReplicationSlotsView installs
// `pg_catalog.pg_stat_replication_slots`: one row per logical slot
// (system_views.sql joins pg_replication_slots to
// pg_stat_get_replication_slot WHERE datoid IS NOT NULL) with the
// decoding statistics executor.ReplSlotStatsFor holds; stats_reset is
// NULL until the slot's statistics are reset. M0149-0035a.
func registerStatReplicationSlotsView(cat *catalog.InMemory, slots *xlog.Slots) error {
	tbl := &catalog.Table{
		Schema: "pg_catalog",
		Name:   "pg_stat_replication_slots",
		Columns: []catalog.Column{
			{Name: "slot_name", Type: catalog.Type{Name: "text"}},
			{Name: "spill_txns", Type: catalog.Type{Name: "int8"}},
			{Name: "spill_count", Type: catalog.Type{Name: "int8"}},
			{Name: "spill_bytes", Type: catalog.Type{Name: "int8"}},
			{Name: "stream_txns", Type: catalog.Type{Name: "int8"}},
			{Name: "stream_count", Type: catalog.Type{Name: "int8"}},
			{Name: "stream_bytes", Type: catalog.Type{Name: "int8"}},
			{Name: "total_txns", Type: catalog.Type{Name: "int8"}},
			{Name: "total_bytes", Type: catalog.Type{Name: "int8"}},
			{Name: "stats_reset", Type: catalog.Type{Name: "timestamptz"}},
		},
		Virtual: true,
	}
	tbl.VirtualRows = func() [][]string {
		if slots == nil {
			return nil
		}
		var out [][]string
		for _, sl := range slots.List() {
			if sl.Kind != xlog.SlotLogical {
				continue
			}
			st := executor.ReplSlotStatsFor(sl.Name)
			reset := catalog.VirtualNull
			if !st.Reset.IsZero() {
				reset = st.Reset.UTC().Format("2006-01-02 15:04:05.999999-07")
			}
			row := []string{sl.Name}
			for _, n := range []int64{st.SpillTxns, st.SpillCount, st.SpillBytes, st.StreamTxns, st.StreamCount, st.StreamBytes, st.TotalTxns, st.TotalBytes} {
				row = append(row, fmt.Sprintf("%d", n))
			}
			out = append(out, append(row, reset))
		}
		return out
	}
	return cat.RegisterVirtualTable(tbl)
}
