package postmaster

import (
	"strconv"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
)

// defaultWalRetrieveRetryInterval is wal_retrieve_retry_interval's boot
// value (5s).
const defaultWalRetrieveRetryInterval = 5 * time.Second

// walRetrieveRetryInterval is wal_retrieve_retry_interval: how long the
// apply worker waits before relaunching a failed tablesync worker
// (logicalrep_worker_launch from process_syncing_tables_for_apply).
func (s *Server) walRetrieveRetryInterval() time.Duration {
	if s.cfg.Registry != nil {
		if v, ok := s.cfg.Registry.Get("wal_retrieve_retry_interval"); ok {
			if ms, err := strconv.Atoi(v.Value); err == nil && ms > 0 {
				return time.Duration(ms) * time.Millisecond
			}
		}
	}
	return defaultWalRetrieveRetryInterval
}

// scheduleTableSyncRetry re-runs a subscription's failed table syncs after
// wal_retrieve_retry_interval, as PG's apply worker relaunches a tablesync
// worker that exited on an ERROR. Each attempt logs its ERROR again (a
// subscriber log watched for a sync failure therefore sees it repeat, as
// on PG). The retry stops once the subscription is gone or disabled, or
// once none of rels is left in a non-ready state; a newer refresh of the
// subscription replaces a pending retry. M0149-0048f.
func (s *Server) scheduleTableSyncRetry(subOID uint32, conninfo string, pubs []string, rels map[uint32]*refreshRel) {
	s.tableSyncRetryMu.Lock()
	defer s.tableSyncRetryMu.Unlock()
	if s.tableSyncRetry == nil {
		s.tableSyncRetry = map[uint32]*time.Timer{}
	}
	if t := s.tableSyncRetry[subOID]; t != nil {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(s.walRetrieveRetryInterval(), func() {
		s.tableSyncRetryMu.Lock()
		current := s.tableSyncRetry[subOID] == timer
		if current {
			delete(s.tableSyncRetry, subOID)
		}
		s.tableSyncRetryMu.Unlock()
		if !current {
			return // replaced by a newer refresh
		}
		pending := s.pendingTableSyncRels(subOID, rels)
		if len(pending) == 0 {
			return
		}
		// A table sync worker reads its subscription when it starts, so a
		// retry uses the conninfo of a later ALTER SUBSCRIPTION ...
		// CONNECTION. M0149-0080d.
		if sub, ok := s.cfg.PubSub.LookupSubscriptionByOID(subOID); ok {
			conninfo = sub.Conninfo
		}
		if !s.waitForTableSyncLock(subOID, pending) {
			return
		}
		release := s.applyLauncher.HoldWorker(subOID)
		defer func() {
			release()
			s.applyLauncher.Wake()
		}()
		if _, failed := s.runSubscriptionTableSyncs(subOID, conninfo, pubs, pending); failed {
			s.scheduleTableSyncRetry(subOID, conninfo, pubs, pending)
		}
	})
	s.tableSyncRetry[subOID] = timer
}

// waitForTableSyncLock waits until one of the tables can be locked for its copy.
// The apply worker goes on meanwhile; the copy itself stops it, so that waits for
// no lock (errTableSyncBusy). It returns false when there is nothing left to do,
// or a newer refresh has scheduled its own retry.
func (s *Server) waitForTableSyncLock(subOID uint32, rels map[uint32]*refreshRel) bool {
	for {
		s.tableSyncRetryMu.Lock()
		replaced := s.tableSyncRetry[subOID] != nil
		s.tableSyncRetryMu.Unlock()
		pending := s.pendingTableSyncRels(subOID, rels)
		if replaced || len(pending) == 0 {
			return false
		}
		for oid, rr := range pending {
			if !s.probeTableSyncLock(subOID, oid, rr.dbOid) {
				return true
			}
		}
	}
}

// probeTableSyncLock waits a while for the lock on the table, as its table
// synchronization worker, and reports whether it is still held by others.
func (s *Server) probeTableSyncLock(subOID, relOID, dbOid uint32) (busy bool) {
	sub, ok := s.cfg.PubSub.LookupSubscriptionByOID(subOID)
	if !ok {
		return false
	}
	proc, stat := s.applyLauncher.OpenTableSyncStat(*sub, relOID)
	defer func() { _ = stat.Close() }()
	if proc == nil {
		return false
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return false
	}
	ectx := executor.NewContext()
	ectx.Catalog, ectx.TxnMgr, ectx.Tx, ectx.CurrentDatabaseOid = s.cfg.Catalog, s.cfg.TxnMgr, tx, dbOid
	proc.Bind(ectx)
	_, busy, _ = executor.LockTableSyncTarget(ectx, relOID, dbOid, time.Second)
	_ = s.cfg.TxnMgr.Rollback(ectx.Tx)
	return busy
}

// pendingTableSyncRels is the subset of rels whose pg_subscription_rel row
// still waits for its initial copy, or nil when the subscription was
// dropped or disabled since.
func (s *Server) pendingTableSyncRels(subOID uint32, rels map[uint32]*refreshRel) map[uint32]*refreshRel {
	if s.cfg.PubSub == nil {
		return nil
	}
	sub, ok := s.cfg.PubSub.LookupSubscriptionByOID(subOID)
	if !ok || !sub.Enabled {
		return nil
	}
	pending := map[uint32]*refreshRel{}
	for oid, rr := range rels {
		sr, tracked := s.cfg.PubSub.LookupSubscriptionRel(subOID, oid)
		if tracked && sr.State != catalog.SubRelStateReady && sr.State != catalog.SubRelStateSyncDone {
			pending[oid] = rr
		}
	}
	return pending
}
