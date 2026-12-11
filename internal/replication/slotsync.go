package replication

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
)

// The slot sync worker (src/backend/replication/logical/slotsync.c). On a
// standby with sync_replication_slots on, it connects to the primary named
// by primary_conninfo, reads the primary's failover logical slots and keeps
// a local copy of each (synced = true). A copy is created RS_TEMPORARY and
// becomes RS_PERSISTENT ("sync-ready") once the primary's slot has caught
// up with the position the standby reserved for it. M0149-0038.

// Naptime bounds of wait_for_slot_activity (slotsync.c) and the restart
// throttle of SlotSyncWorkerCanRestart.
const (
	slotSyncMinNaptime      = 200 * time.Millisecond
	slotSyncMaxNaptime      = 30 * time.Second
	slotSyncRestartInterval = 10 * time.Second
	// slotSyncConfigPoll is how often a sleeping worker re-reads its GUCs:
	// PG's worker is woken by SIGHUP (ConfigReloadPending).
	slotSyncConfigPoll = 200 * time.Millisecond
)

// SlotSyncConfig is what the worker needs from the standby.
type SlotSyncConfig struct {
	Registry *misc.Registry
	Slots    *xlog.Slots
	Logger   *slog.Logger
	// StandbyFlushLSN is GetStandbyFlushRecPtr: the later of the received
	// and replayed positions (PG byte LSN).
	StandbyFlushLSN func() uint64
	// RedoLSN is GetRedoRecPtr (PG byte LSN, 0 = none).
	RedoLSN func() uint64
	// DatabaseOID is get_database_oid on the standby.
	DatabaseOID func(name string) (uint32, bool)
	// Promoting reports that the worker stops because of a promotion.
	Promoting func() bool
}

// slotSyncParams are the GUCs the worker was started with.
type slotSyncParams struct {
	enabled     bool
	conninfo    string
	slotName    string
	hsFeedback  bool
	walLogical  bool
	clusterName string
}

func readSlotSyncParams(r *misc.Registry) slotSyncParams {
	get := func(name string) string {
		if r == nil {
			return ""
		}
		if v, ok := r.Get(name); ok {
			return v.Display()
		}
		return ""
	}
	return slotSyncParams{
		enabled:     get("sync_replication_slots") == "on",
		conninfo:    get("primary_conninfo"),
		slotName:    get("primary_slot_name"),
		hsFeedback:  get("hot_standby_feedback") == "on",
		walLogical:  get("wal_level") == "logical",
		clusterName: get("cluster_name"),
	}
}

// validate is ValidateSlotSyncParams: "" when the worker may run, else the
// message it reports.
func (p slotSyncParams) validate() string {
	switch {
	case !p.walLogical:
		return `replication slot synchronization requires "wal_level" >= "logical"`
	case p.slotName == "":
		return `replication slot synchronization requires "primary_slot_name" to be set`
	case !p.hsFeedback:
		return `replication slot synchronization requires "hot_standby_feedback" to be enabled`
	case p.conninfo == "":
		return `replication slot synchronization requires "primary_conninfo" to be set`
	}
	return ""
}

// RunSlotSyncLauncher is the postmaster's MaybeStartSlotSyncWorker loop for
// a hot standby: while sync_replication_slots is on and the parameters
// validate, it keeps one worker running, restarting a worker that exited
// no sooner than slotSyncRestartInterval after its previous start (a
// parameter change restarts it at once). It returns when ctx ends — at
// promotion (ShutDownSlotSync) or shutdown.
func RunSlotSyncLauncher(ctx context.Context, cfg SlotSyncConfig) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	var lastStart time.Time
	var lastInvalid string
	tick := time.NewTicker(slotSyncConfigPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		p := readSlotSyncParams(cfg.Registry)
		if !p.enabled {
			lastInvalid = ""
			continue
		}
		if !lastStart.IsZero() && time.Since(lastStart) < slotSyncRestartInterval {
			continue
		}
		if msg := p.validate(); msg != "" {
			if msg != lastInvalid {
				cfg.Logger.Info(msg)
				lastInvalid = msg
			}
			continue
		}
		lastInvalid = ""
		lastStart = time.Now()
		restartNow := runSlotSyncWorker(ctx, cfg, p)
		if restartNow {
			lastStart = time.Time{}
		}
	}
}

// SyncReplicationSlotsOnce is pg_sync_replication_slots() on a standby
// (slotfuncs.c): ValidateSlotSyncParams, a connection to the primary as
// "<cluster_name>_slotsync" (or "slotsync"), validate_remote_info, then one
// synchronize_slots pass (SyncReplicationSlots). The caller has checked that
// the server is in recovery. M0149-0072b.
func SyncReplicationSlotsOnce(ctx context.Context, cfg SlotSyncConfig) error {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	p := readSlotSyncParams(cfg.Registry)
	if msg := p.validate(); msg != "" {
		return &SlotSyncError{Code: "22023", Msg: msg}
	}
	opts, err := executor.ParseConninfo(p.conninfo)
	if err != nil {
		return err
	}
	dbname := opts["dbname"]
	if dbname == "" {
		// CheckAndGetDbnameFromConninfo.
		return &SlotSyncError{Code: "22023",
			Msg: fmt.Sprintf(`replication slot synchronization requires "%s" to be specified in "%s"`, "dbname", "primary_conninfo")}
	}
	appName := "slotsync"
	if p.clusterName != "" {
		appName = p.clusterName + "_slotsync"
	}
	addr, _, user, _ := parsePrimaryConninfoFull(p.conninfo)
	conn, err := OpenPublisherConn(ctx, LogicalReceiverConfig{
		PrimaryAddr:     addr,
		Database:        dbname,
		User:            user,
		ApplicationName: appName,
	})
	if err != nil {
		return &SlotSyncError{Code: "08006",
			Msg: fmt.Sprintf(`synchronization worker "%s" could not connect to the primary server: %v`, appName, err)}
	}
	defer conn.Close()
	query := func(sql string) ([][][]byte, error) { return queryRowsOn(conn.Reader, conn.Writer, sql) }
	if err := validateSlotSyncRemote(query, p.slotName); err != nil {
		return err
	}
	_, err = synchronizeSlots(cfg, query)
	return err
}

// SlotSyncError is a slot synchronization ERROR with its SQLSTATE.
type SlotSyncError struct {
	Code, Msg string
}

func (e *SlotSyncError) Error() string { return e.Msg }

// SQLState is the error's SQLSTATE.
func (e *SlotSyncError) SQLState() string { return e.Code }

// errSlotSyncExit ends the worker without an ERROR report.
var errSlotSyncExit = errors.New("slot sync worker exit")

// runSlotSyncWorker is ReplSlotSyncWorkerMain. It reports whether the
// launcher may start the next worker at once (a parameter change resets
// last_start_time).
func runSlotSyncWorker(ctx context.Context, cfg SlotSyncConfig, p slotSyncParams) (restartNow bool) {
	log := cfg.Logger
	log.Info("slot sync worker started")
	err := func() error {
		opts, err := executor.ParseConninfo(p.conninfo)
		if err != nil {
			return err
		}
		dbname := opts["dbname"]
		if dbname == "" {
			return fmt.Errorf(`replication slot synchronization requires "%s" to be specified in "%s"`, "dbname", "primary_conninfo")
		}
		appName := "slotsync worker"
		if p.clusterName != "" {
			appName = p.clusterName + "_slotsync worker"
		}
		addr, _, user, _ := parsePrimaryConninfoFull(p.conninfo)
		conn, err := OpenPublisherConn(ctx, LogicalReceiverConfig{
			PrimaryAddr:     addr,
			Database:        dbname,
			User:            user,
			ApplicationName: appName,
		})
		if err != nil {
			return fmt.Errorf(`synchronization worker "%s" could not connect to the primary server: %v`, appName, err)
		}
		defer conn.Close()
		query := func(sql string) ([][][]byte, error) { return queryRowsOn(conn.Reader, conn.Writer, sql) }
		if err := validateSlotSyncRemote(query, p.slotName); err != nil {
			return err
		}
		sleep := slotSyncMinNaptime
		for {
			if ctx.Err() != nil {
				if cfg.Promoting != nil && cfg.Promoting() {
					log.Info("replication slot synchronization worker is shutting down because promotion is triggered")
				}
				return errSlotSyncExit
			}
			if err := slotSyncCheckParams(cfg, p, &restartNow); err != nil {
				return err
			}
			updated, err := synchronizeSlots(cfg, query)
			if err != nil {
				return err
			}
			// wait_for_slot_activity: back off while nothing changes.
			if updated {
				sleep = slotSyncMinNaptime
			} else {
				sleep = min(sleep*2, slotSyncMaxNaptime)
			}
			deadline := time.Now().Add(sleep)
			for time.Now().Before(deadline) {
				select {
				case <-ctx.Done():
				case <-time.After(min(slotSyncConfigPoll, time.Until(deadline))):
				}
				if ctx.Err() != nil {
					break
				}
				if err := slotSyncCheckParams(cfg, p, &restartNow); err != nil {
					return err
				}
			}
		}
	}()
	if err != nil && !errors.Is(err, errSlotSyncExit) {
		log.Error(err.Error())
	}
	return restartNow
}

// slotSyncCheckParams is slotsync_reread_config: the worker exits when
// sync_replication_slots is turned off, and restarts when primary_conninfo,
// primary_slot_name or hot_standby_feedback change.
func slotSyncCheckParams(cfg SlotSyncConfig, started slotSyncParams, restartNow *bool) error {
	now := readSlotSyncParams(cfg.Registry)
	if !now.enabled {
		cfg.Logger.Info(`replication slot synchronization worker will shut down because "sync_replication_slots" is disabled`)
		return errSlotSyncExit
	}
	if now.conninfo != started.conninfo || now.slotName != started.slotName || now.hsFeedback != started.hsFeedback {
		cfg.Logger.Info("replication slot synchronization worker will restart because of a parameter change")
		*restartNow = true
		return errSlotSyncExit
	}
	return nil
}

// validateSlotSyncRemote is validate_remote_info: the remote server must be
// a primary, and primary_slot_name must name a physical slot on it.
func validateSlotSyncRemote(query func(string) ([][][]byte, error), slotName string) error {
	rows, err := query("SELECT pg_is_in_recovery(), count(*) = 1" +
		" FROM pg_catalog.pg_replication_slots" +
		" WHERE slot_type='physical' AND slot_name=" + quotePublicationLiteral(slotName))
	if err != nil {
		return fmt.Errorf(`could not fetch primary slot name "%s" info from the primary server: %v`, slotName, err)
	}
	if len(rows) != 1 || len(rows[0]) != 2 {
		return fmt.Errorf(`failed to fetch tuple for the primary server slot specified by "primary_slot_name"`)
	}
	if string(rows[0][0]) == "t" {
		return errors.New("cannot synchronize replication slots from a standby server")
	}
	if string(rows[0][1]) != "t" {
		return fmt.Errorf(`replication slot "%s" specified by "%s" does not exist on primary server`, slotName, "primary_slot_name")
	}
	return nil
}

// remoteSlot is slotsync.c's RemoteSlot.
type remoteSlot struct {
	name        string
	plugin      string
	confirmed   uint64
	restart     uint64
	catalogXmin uint64
	twoPhase    bool
	twoPhaseAt  uint64
	failover    bool
	database    string
	invalidated string // invalidation_reason, "" for none
}

const slotSyncQuery = "SELECT slot_name, plugin, confirmed_flush_lsn," +
	" restart_lsn, catalog_xmin, two_phase, two_phase_at, failover," +
	" database, invalidation_reason" +
	" FROM pg_catalog.pg_replication_slots" +
	" WHERE failover and NOT temporary"

// synchronizeSlots is synchronize_slots: it fetches the primary's failover
// slots, drops local synced slots no longer needed, and syncs each remote
// slot. It reports whether any local slot changed.
func synchronizeSlots(cfg SlotSyncConfig, query func(string) ([][][]byte, error)) (bool, error) {
	rows, err := query(slotSyncQuery)
	if err != nil {
		return false, fmt.Errorf("could not fetch failover logical slots info from the primary server: %v", err)
	}
	var remotes []remoteSlot
	for _, row := range rows {
		if len(row) != 10 {
			return false, fmt.Errorf("could not fetch failover logical slots info from the primary server: %d columns", len(row))
		}
		rs := remoteSlot{
			name:        string(row[0]),
			plugin:      string(row[1]),
			confirmed:   parseSyncLSN(row[2]),
			restart:     parseSyncLSN(row[3]),
			twoPhase:    string(row[5]) == "t",
			twoPhaseAt:  parseSyncLSN(row[6]),
			failover:    string(row[7]) == "t",
			database:    string(row[8]),
			invalidated: string(row[9]),
		}
		if row[4] != nil {
			x, _ := strconv.ParseUint(string(row[4]), 10, 32)
			rs.catalogXmin = x
		}
		// A remote slot still RS_EPHEMERAL has no positions yet; it is
		// synced in a later cycle.
		if (rs.restart == 0 || rs.confirmed == 0 || rs.catalogXmin == 0) && rs.invalidated == "" {
			continue
		}
		remotes = append(remotes, rs)
	}
	updated := dropLocalObsoleteSlots(cfg, remotes)
	for _, rs := range remotes {
		dbOID, ok := cfg.DatabaseOID(rs.database)
		if !ok {
			return updated, fmt.Errorf(`database "%s" does not exist`, rs.database)
		}
		u, err := synchronizeOneSlot(cfg, rs, dbOID)
		if err != nil {
			return updated, err
		}
		updated = updated || u
	}
	return updated, nil
}

// parseSyncLSN parses a pg_lsn text value; NULL and bad input give 0.
func parseSyncLSN(b []byte) uint64 {
	if b == nil {
		return 0
	}
	hi, lo, ok := strings.Cut(string(b), "/")
	if !ok {
		return 0
	}
	h, err1 := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	if err1 != nil || err2 != nil {
		return 0
	}
	return h<<32 | l
}

// dropLocalObsoleteSlots is drop_local_obsolete_slots: a local synced slot
// whose remote slot is gone, or that was invalidated locally while the
// remote one is still valid, is dropped.
func dropLocalObsoleteSlots(cfg SlotSyncConfig, remotes []remoteSlot) bool {
	dropped := false
	for _, local := range cfg.Slots.List() {
		if !local.Synced {
			continue
		}
		required := false
		for _, rs := range remotes {
			if rs.name == local.Name {
				required = !(local.Invalidated && rs.invalidated == "")
				break
			}
		}
		if required || local.Active() {
			continue
		}
		if err := cfg.Slots.Drop(local.Name); err != nil {
			continue
		}
		dropped = true
		cfg.Logger.Info(fmt.Sprintf("dropped replication slot \"%s\" of database with OID %d", local.Name, local.DatabaseOID))
	}
	return dropped
}

// synchronizeOneSlot is synchronize_one_slot.
func synchronizeOneSlot(cfg SlotSyncConfig, rs remoteSlot, dbOID uint32) (bool, error) {
	if flush := cfg.StandbyFlushLSN(); rs.confirmed > flush {
		cfg.Logger.Info(fmt.Sprintf("skipping slot synchronization because the received slot sync LSN %s for slot \"%s\" is ahead of the standby position %s",
			fmtSyncLSN(rs.confirmed), rs.name, fmtSyncLSN(flush)))
		return false, nil
	}
	local, err := cfg.Slots.Get(rs.name)
	if err == nil {
		if !local.Synced {
			return false, fmt.Errorf(`exiting from slot synchronization because same name slot "%s" already exists on the standby`, rs.name)
		}
		updated := false
		// Copy the remote invalidation unless the slot was invalidated
		// locally.
		if !local.Invalidated && rs.invalidated != "" {
			if err := cfg.Slots.UpdateSlot(rs.name, func(sl *xlog.Slot) bool {
				sl.Invalidated, sl.InvalidationCause = true, rs.invalidated
				return true
			}); err != nil {
				return false, err
			}
			local.Invalidated = true
			updated = true
		}
		if local.Invalidated {
			return updated, nil
		}
		if local.Temporary {
			return updateAndPersistSyncedSlot(cfg, rs, dbOID)
		}
		if rs.confirmed < local.ConfirmedFlushLSN {
			return false, fmt.Errorf("cannot synchronize local slot \"%s\"", rs.name)
		}
		u, _, err := updateLocalSyncedSlot(cfg, rs, dbOID)
		return u, err
	}
	if !errors.Is(err, xlog.ErrSlotNotFound) {
		return false, err
	}
	if rs.invalidated != "" {
		return false, nil
	}
	// A temporary slot, so that an unready copy survives between cycles;
	// reserve_wal_for_local_slot picks its restart_lsn.
	var redo uint64
	if cfg.RedoLSN != nil {
		redo = cfg.RedoLSN()
	}
	if _, err := cfg.Slots.CreateSynced(rs.name, rs.plugin, dbOID, rs.twoPhase, rs.failover, rs.restart, redo); err != nil {
		return false, err
	}
	if _, err := updateAndPersistSyncedSlot(cfg, rs, dbOID); err != nil {
		return true, err
	}
	return true, nil
}

// updateAndPersistSyncedSlot is update_and_persist_local_synced_slot: the
// slot becomes RS_PERSISTENT once the remote slot has caught up with the
// locally reserved position.
func updateAndPersistSyncedSlot(cfg SlotSyncConfig, rs remoteSlot, dbOID uint32) (bool, error) {
	_, precedes, err := updateLocalSyncedSlot(cfg, rs, dbOID)
	if err != nil || precedes {
		return false, err
	}
	if err := cfg.Slots.UpdateSlot(rs.name, func(sl *xlog.Slot) bool {
		if !sl.Temporary {
			return false
		}
		sl.Temporary = false
		return true
	}); err != nil {
		return false, err
	}
	cfg.Logger.Info(fmt.Sprintf("newly created replication slot \"%s\" is sync-ready now", rs.name))
	return true, nil
}

// updateLocalSyncedSlot is update_local_synced_slot. It reports whether the
// slot changed and whether the remote slot precedes the local one (its
// restart_lsn or catalog_xmin is older), in which case nothing is copied.
//
// PG copies the remote positions only where decoding can reach a consistent
// snapshot (SnapBuildSnapshotExists, or LogicalSlotAdvanceAndCheckSnapState
// to the remote confirmed_flush). goopg's decoder keeps no snapbuild state,
// so the positions are copied directly, as in PG's serialized-snapshot
// branch (deferral ledger, M0149-0038).
func updateLocalSyncedSlot(cfg SlotSyncConfig, rs remoteSlot, dbOID uint32) (updated, precedes bool, err error) {
	err = cfg.Slots.UpdateSlot(rs.name, func(sl *xlog.Slot) bool {
		if rs.restart < sl.RestartLSN || xidPrecedes(rs.catalogXmin, sl.CatalogXmin) {
			msg := fmt.Sprintf("could not synchronize replication slot \"%s\"", rs.name)
			detail := fmt.Sprintf("Synchronization could lead to data loss, because the remote slot needs WAL at LSN %s and catalog xmin %d, but the standby has LSN %s and catalog xmin %d.",
				fmtSyncLSN(rs.restart), rs.catalogXmin, fmtSyncLSN(sl.RestartLSN), sl.CatalogXmin)
			if sl.Temporary {
				cfg.Logger.Info(msg, "detail", detail)
			} else {
				cfg.Logger.Debug(msg, "detail", detail)
			}
			precedes = true
			return false
		}
		changed := false
		if rs.confirmed > sl.ConfirmedFlushLSN || rs.restart > sl.RestartLSN || xidPrecedes(sl.CatalogXmin, rs.catalogXmin) {
			sl.RestartLSN = rs.restart
			sl.ConfirmedFlushLSN = rs.confirmed
			sl.CatalogXmin = rs.catalogXmin
			changed = true
		}
		if dbOID != sl.DatabaseOID || rs.twoPhase != sl.TwoPhase || rs.failover != sl.Failover ||
			rs.plugin != sl.Plugin || rs.twoPhaseAt != sl.TwoPhaseAt {
			sl.Plugin = rs.plugin
			sl.DatabaseOID = dbOID
			sl.TwoPhase = rs.twoPhase
			sl.TwoPhaseAt = rs.twoPhaseAt
			sl.Failover = rs.failover
			changed = true
		}
		updated = changed
		return changed
	})
	return updated, precedes, err
}

// xidPrecedes is TransactionIdPrecedes: modulo-2^32 comparison for normal
// xids, plain comparison when either is a permanent xid (< 3).
func xidPrecedes(a, b uint64) bool {
	if a < 3 || b < 3 {
		return a < b
	}
	return int32(uint32(a)-uint32(b)) < 0
}

func fmtSyncLSN(lsn uint64) string {
	return fmt.Sprintf("%X/%X", uint32(lsn>>32), uint32(lsn))
}
