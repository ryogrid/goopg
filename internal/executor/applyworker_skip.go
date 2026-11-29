package executor

// applyworker_skip.go — skipping a remote transaction (ALTER SUBSCRIPTION
// ... SKIP (lsn = ...); worker.c maybe_start_skipping_changes /
// stop_skipping_changes / clear_subscription_skip_lsn) and the apply error
// CONTEXT that names the transaction to skip (apply_error_callback).
// M0149-0071b.
//
// The user reads the failed transaction's finish LSN from the error's
// CONTEXT ("... in transaction X, finished at A/B") and sets subskiplsn to
// it. When the apply worker begins a remote transaction whose finish LSN
// (BEGIN's final_lsn, BEGIN PREPARE's prepare_lsn, a streamed
// transaction's commit / prepare LSN at replay) equals subskiplsn, it
// applies none of its changes; at the commit / prepare it logs "logical
// replication completed skipping transaction at LSN ..." and clears
// subskiplsn. The (empty) transaction still commits or prepares, as PG's
// does, so a skipped PREPARE's COMMIT PREPARED finds its gid.

import (
	"fmt"
	"sync/atomic"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
)

// SetPersistSubscription installs the hook that writes the subscription's
// pg_subscription row (clear_subscription_skip_lsn's catalog update).
func (w *ApplyWorker) SetPersistSubscription(fn func(catalog.Subscription)) {
	w.persistSub = fn
}

// SetSyncReadyHook installs the launcher's wake-up for the two_phase
// restart (process_syncing_tables_for_apply). M0149-0071b.
func (w *ApplyWorker) SetSyncReadyHook(fn func()) { w.onSyncReady = fn }

func (w *ApplyWorker) currentSubscription() (*catalog.Subscription, bool) {
	if w.pubsub == nil || w.subName == "" {
		return nil, false
	}
	return w.pubsub.LookupSubscription(w.subName, w.dbOid())
}

// skipLSNSet reports a non-zero subskiplsn (pa_can_start declines a
// parallel worker then, so the leader can skip the transaction).
func (w *ApplyWorker) skipLSNSet() bool {
	sub, ok := w.currentSubscription()
	return ok && sub.SkipLSN != 0
}

// maybeStartSkipping is maybe_start_skipping_changes.
func (w *ApplyWorker) maybeStartSkipping(finishLSN uint64) {
	if w.paChild || w.skipFinishLSN != 0 || finishLSN == 0 {
		return
	}
	sub, ok := w.currentSubscription()
	if !ok || sub.SkipLSN == 0 || sub.SkipLSN != finishLSN {
		return
	}
	w.skipFinishLSN = finishLSN
	w.log().Info(fmt.Sprintf("logical replication starts skipping transaction at LSN %s", catalog.FormatLSN(finishLSN)))
}

// skippingChange reports a change of a transaction being skipped
// (is_skipping_changes): INSERT / UPDATE / DELETE / TRUNCATE are dropped.
func (w *ApplyWorker) skippingChange(kind byte) bool {
	if w.skipFinishLSN == 0 {
		return false
	}
	switch kind {
	case 'I', 'U', 'D', 'T':
		return true
	}
	return false
}

// stopSkipping is stop_skipping_changes.
func (w *ApplyWorker) stopSkipping() {
	if w.skipFinishLSN == 0 {
		return
	}
	w.log().Info(fmt.Sprintf("logical replication completed skipping transaction at LSN %s", catalog.FormatLSN(w.skipFinishLSN)))
	w.skipFinishLSN = 0
}

// clearSkipLSN is clear_subscription_skip_lsn: once a remote transaction
// has finished, a set subskiplsn is cleared — with a WARNING when it did
// not name this transaction (the user set a wrong LSN). PG updates the row
// in the applied transaction; goopg writes it right after (ledgered).
func (w *ApplyWorker) clearSkipLSN(finishLSN uint64) {
	if w.paChild {
		return
	}
	sub, ok := w.currentSubscription()
	if !ok || sub.SkipLSN == 0 {
		return
	}
	skip := sub.SkipLSN
	if err := w.pubsub.SetSubscriptionSkipLSN(w.subName, 0, w.dbOid()); err != nil {
		return
	}
	if cur, ok := w.currentSubscription(); ok && w.persistSub != nil {
		w.persistSub(*cur)
	}
	if skip != finishLSN {
		w.log().Warn(pgServerLogText(&ExecError{
			Message: fmt.Sprintf("skip-LSN of subscription \"%s\" cleared", w.subName),
			Detail: fmt.Sprintf("Remote transaction's finish WAL location (LSN) %s did not match skip-LSN %s.",
				catalog.FormatLSN(finishLSN), catalog.FormatLSN(skip)),
		}))
	}
}

// applyErrorContext is apply_error_callback's errcontext for a change
// message: the subscription's origin, the message type, the target
// relation, the remote transaction and — when known — its finish LSN.
func (w *ApplyWorker) applyErrorContext(m *xlog.DecodedMessage) string {
	var typ string
	switch m.Kind {
	case 'I':
		typ = "INSERT"
	case 'U':
		typ = "UPDATE"
	case 'D':
		typ = "DELETE"
	case 'T':
		typ = "TRUNCATE"
	default:
		return ""
	}
	origin := ""
	if sub, ok := w.currentSubscription(); ok {
		origin = fmt.Sprintf("pg_%d", sub.OID)
	}
	out := fmt.Sprintf("processing remote data for replication origin \"%s\" during message type \"%s\"", origin, typ)
	if r := w.relations[m.RelOID]; r != nil && r.remote != nil && m.Kind != 'T' {
		schema := r.remote.Schema
		if schema == "" {
			schema = "public"
		}
		out += fmt.Sprintf(" for replication target relation \"%s.%s\"", schema, r.remote.Name)
	}
	out += fmt.Sprintf(" in transaction %d", w.remoteXID)
	if w.remoteFinalLSN != 0 {
		out += ", finished at " + catalog.FormatLSN(w.remoteFinalLSN)
	}
	return out
}

// tableSyncOriginNext hands out table-sync replication origin ids from the
// top of the RepOriginId range, below which replOrigin's per-subscription
// ids live.
var tableSyncOriginNext atomic.Uint32

// TableSyncOrigin is the replication origin a table sync's copy commits
// under (tablesync.c LogicalRepSyncTableStart: replorigin_session_setup of
// pg_<subid>_<relid> before copy_table). PG drops that origin once the
// table is READY, so a conflict with a copied row later reports "modified
// by a non-existent origin"; goopg never names it in replOriginNames, which
// gives the same report. M0149-0071b.
func TableSyncOrigin() uint16 {
	n := tableSyncOriginNext.Add(1)
	return uint16(65535 - (n-1)%16384)
}
