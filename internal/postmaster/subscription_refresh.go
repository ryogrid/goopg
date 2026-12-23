package postmaster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/replication"
)

// RefreshSubscriptionOnPublisher runs the DATA half of
// AlterSubscription_refresh (subscriptioncmds.c:820-880) for the
// subscription's already-committed publication list:
//
//  1. fetch_table_list (:2103) over the publisher — the merged list's
//     published tables;
//  2. resolve each against the local catalog: a published table missing
//     on the subscriber is the "table %s does not exist on the
//     subscriber" 42P01 arm (:2176-2181) — PG checks ALL names before
//     touching pg_subscription_rel, so this aborts with no row changes;
//  3. drop the pg_subscription_rel rows of tables that left the list
//     (RemoveSubscriptionRel; PG TRUNCATEs those tables too —
//     ledgered), and seed 'i' rows for tables that entered it
//     (create_subscription_rel);
//  4. copy_data = false advances the new rows to READY (PG inserts 'r'
//     straight away; goopg steps i→s→r because the registry transition
//     table requires the SyncDone waypoint);
//  5. copy_data = true drives RunTableSyncManager: one fresh publisher
//     connection + one COPY <rel> TO STDOUT → CopyFromExecutor exchange
//     per non-'r' row (the tablesync workers' job);
//  6. kills the subscription's apply worker (StopWorker) so the
//     executor's post-write launcher kick relaunches it on the new
//     list (PG's kill-in-refresh + relaunch-after-commit split);
//     the relaunched worker streams with the new publication list —
//     goopg restarts eagerly inside the command; PG lets the existing
//     worker finish its current stream and swaps the list at its next
//     START_REPLICATION (documented deviation).
//
// pubs is the post-merge list; copyData is WITH (copy_data). It returns
// a ready *ExecError on PG's error arms: 08006 connect, XX000
// fetch/query refusal, 42P01 missing subscriber table.
func (s *Server) RefreshSubscriptionOnPublisher(subName, conninfo string, dbOid uint32, pubs []string, copyData bool) error {
	if s.cfg.PubSub == nil {
		return &executor.ExecError{Code: "XX000",
			Message: fmt.Sprintf("subscription %q refresh: PubSub registry unconfigured", subName)}
	}
	// From here on the OID identifies the subscription: another session can
	// rename it during the copies. M0149-0080e.
	subOID := s.cfg.PubSub.SubscriptionOID(subName, dbOid)
	if subOID == 0 {
		return &executor.ExecError{Code: "42704", Message: fmt.Sprintf("subscription \"%s\" does not exist", subName)}
	}
	pubTables, err := s.applyLauncher.FetchPublicationTables(conninfo, pubs)
	if err != nil {
		var cle *replication.ColumnListConflictError
		if errors.As(err, &cle) {
			return &executor.ExecError{Code: "0A000", Message: cle.Error()}
		}
		var rce *replication.RemoteCommandError
		if errors.As(err, &rce) {
			return &executor.ExecError{Code: "XX000",
				Message: fmt.Sprintf("could not receive list of tables from the publisher: %s", rce.Error())}
		}
		return &executor.ExecError{Code: "08006",
			Message: fmt.Sprintf("subscription %q could not connect to the publisher: %v", subName, errors.Unwrap(err))}
	}

	// Resolve the fetched list locally (PG range-var-resolves every name
	// with MissingOk and reports misses together). The search-path
	// catalog wrapper matches the executor's FROM-table resolution
	// (schema-qualified names resolve exactly; "public." goes through
	// the search_path arm, which finds public).
	cat := catalog.WithSearchPath(s.cfg.Catalog, nil)
	cat.DBOid = catalog.NamespaceDBOid(dbOid)
	rels := map[uint32]*refreshRel{}
	seenName := map[string]bool{}
	fetched := make([]uint32, 0, len(pubTables)) // entering rows, fetch order
	for _, pt := range pubTables {
		schema := pt.Schema
		if schema == "public" {
			schema = "" // search-path arm resolves public, as the executor resolves FROM names
		}
		tbl, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: pt.Name}, dbOid)
		if !ok {
			qual := pt.Name
			if pt.Schema != "" {
				qual = pt.Schema + "." + pt.Name
			}
			return &executor.ExecError{Code: "42P01",
				Message: fmt.Sprintf("table %s does not exist on the subscriber", qual)}
		}
		if seenName[strings.ToLower(tbl.Schema+"."+tbl.Name)] {
			continue // the fetch's DISTINCT can still yield one local rel twice
		}
		seenName[strings.ToLower(tbl.Schema+"."+tbl.Name)] = true
		rels[tbl.OID] = &refreshRel{tbl: tbl, qual: publisherRelName(pt.Schema, pt.Name), dbOid: dbOid}
		if _, exists := s.cfg.PubSub.LookupSubscriptionRel(subOID, tbl.OID); !exists {
			fetched = append(fetched, tbl.OID)
		}
	}

	// The apply worker stays stopped until the copies are done, see
	// HoldWorker. M0149-0069a2.
	release := s.applyLauncher.HoldWorker(subOID)
	defer release()

	// RemoveSubscriptionRel for rows whose table left the list. PG
	// drops every row whose rel is not in the NEW table list,
	// TRUNCATEing the rel first (TRUNCATE half ledgered). PG removes the rows
	// first and a failed slot drop rolls that back; here the rows go at once,
	// so the slots come first: a failure keeps the old publication list, and
	// the apply worker skips the changes of a table without a row. M0149-0117.
	var removedRels []uint32
	var removedSyncSlots []string
	for _, sr := range s.cfg.PubSub.SubscriptionRels(subOID) {
		if _, in := rels[sr.RelOID]; !in {
			removedRels = append(removedRels, sr.RelOID)
			if sr.State != catalog.SubRelStateReady && sr.State != catalog.SubRelStateSyncDone {
				removedSyncSlots = append(removedSyncSlots, s.tableSyncSlotName(subOID, sr.RelOID))
			}
		}
	}
	if len(removedSyncSlots) > 0 {
		if _, err := s.applyLauncher.DropPublisherSyncSlots(conninfo, removedSyncSlots); err != nil {
			return &executor.ExecError{Code: "08006", Message: err.Error()}
		}
	}
	for _, relOID := range removedRels {
		_ = s.cfg.PubSub.DropSubscriptionRel(subOID, relOID)
	}

	// create_subscription_rel: seed the entering rows.
	for _, oid := range fetched {
		if _, err := s.cfg.PubSub.AddSubscriptionRel(subOID, oid); err != nil &&
			!errors.Is(err, catalog.ErrSubscriptionRelExists) {
			return &executor.ExecError{Code: "XX000",
				Message: fmt.Sprintf("subscription %q refresh: seed pg_subscription_rel: %v", subName, err)}
		}
		if !copyData {
			// WITH (copy_data = false): the table is marked READY with
			// no data copy (PG inserts 'r' directly; the registry's
			// transition table needs the 's' waypoint on the way).
			if _, err := s.cfg.PubSub.AdvanceSubscriptionRel(subOID, oid, catalog.SubRelStateSyncDone, 0); err != nil {
				return &executor.ExecError{Code: "XX000",
					Message: fmt.Sprintf("subscription %q refresh: mark pg_subscription_rel ready: %v", subName, err)}
			}
			if _, err := s.cfg.PubSub.AdvanceSubscriptionRel(subOID, oid, catalog.SubRelStateReady, 0); err != nil {
				return &executor.ExecError{Code: "XX000",
					Message: fmt.Sprintf("subscription %q refresh: mark pg_subscription_rel ready: %v", subName, err)}
			}
		}
	}

	// Initial synchronization: one tablesync exchange per non-'r' row
	// (upstream's tablesync workers; the command reports the workers'
	// outcomes, so per-rel failures surface below).
	syncErrs, failed := s.runSubscriptionTableSyncs(subOID, conninfo, pubs, rels)
	if failed {
		// PG's failed tablesync worker exits and the apply worker
		// relaunches it after wal_retrieve_retry_interval, logging the
		// ERROR each time; goopg retries from a timer. M0149-0048f.
		s.scheduleTableSyncRetry(subOID, conninfo, pubs, rels)
	}
	// The worker stopped above is also the one that dialed with the old
	// publication list. The executor's post-write launcher kick starts the
	// new one (PG: relaunch after the catalog update commits); when the
	// statement aborts, the launcher's poll does.
	if len(syncErrs) > 0 {
		return &executor.ExecError{Code: "XX000",
			Message: fmt.Sprintf("subscription %q refresh: table copy failed: %s", subName, strings.Join(syncErrs, "; "))}
	}
	return nil
}

// runSubscriptionTableSyncs runs one tablesync exchange per non-'r'
// pg_subscription_rel row of rels (upstream's tablesync workers), logs each
// failed rel as an ERROR, and promotes the completed ones to READY. It
// returns the manager-level errors and whether any rel failed.
//
// A copy whose table is locked counts as failed, without an error in the log, and
// is tried again later (waitForTableSyncLock). PG's worker waits, but nobody
// waits for that worker: here the statement does, whose own transaction can have
// the table locked, and so do the changes of the other tables, while the apply
// worker is held.
func (s *Server) runSubscriptionTableSyncs(subOID uint32, conninfo string, pubs []string, rels map[uint32]*refreshRel) ([]string, bool) {
	var proc *executor.ApplyProc // of the copy that runs; there is one at a time
	subName := "" // for log messages
	if sub, ok := s.cfg.PubSub.LookupSubscriptionByOID(subOID); ok {
		subName = sub.Name
	}
	results, mgrErr := replication.RunTableSyncManager(context.Background(), replication.TableSyncManagerConfig{
		PubSub:         s.cfg.PubSub,
		SubOID:         subOID,
		SubName:        subName,
		Publications:   pubs,
		SyncSlotName:   func(relOID uint32) string { return s.tableSyncSlotName(subOID, relOID) },
		Binary:         s.subscriptionBinary(subOID),
		ResolveRel: func(relOID uint32) (string, bool) {
			rr, ok := rels[relOID]
			if !ok {
				return "", false
			}
			return rr.qual, true
		},
		OpenConn: func(ctx context.Context, relOID uint32) (*replication.ConnPair, error) {
			pc, err := s.applyLauncher.OpenPublisherConn(conninfo, s.tableSyncSlotName(subOID, relOID))
			if err != nil {
				return nil, err
			}
			return &replication.ConnPair{Reader: pc.Reader, Writer: pc.Writer, Close: pc.Close}, nil
		},
		OpenWriter: s.refreshOpenWriter(subOID, rels, &proc),
		// The table sync worker's pg_stat_subscription row. M0149-0081a.
		OpenStat: func(_ context.Context, relOID uint32) (*replication.StatPair, error) {
			sub := catalog.Subscription{OID: subOID}
			if cur, ok := s.cfg.PubSub.LookupSubscriptionByOID(subOID); ok {
				sub = *cur
			}
			var stat *replication.StatPair
			proc, stat = s.applyLauncher.OpenTableSyncStat(sub, relOID)
			return stat, nil
		},
	})
	var syncErrs []string
	if mgrErr != nil {
		syncErrs = append(syncErrs, mgrErr.Error())
	}
	// A failed table copy does not fail the command: PG's tablesync
	// worker runs after the command commits and reports the failure as
	// an ERROR in the server log (e.g. logicalrep_rel_open's "… is
	// missing replicated columns"), leaving the rel's row at 'i' / 'd'
	// for a retry. goopg's sync is synchronous, so it logs the same
	// ERROR here and leaves the row for the next refresh. M0149-0044b.
	errored := false
	for _, r := range results {
		if r.Err != nil && !errors.Is(r.Err, errTableSyncBusy) {
			errored = true
			// start_table_sync's PG_CATCH. M0149-0082a.
			executor.ReportSubscriptionError(s.cfg.PubSub, subOID, false)
			s.cfg.Logger.Error(tableSyncErrorMessage(r.Err), "subscription", subName, "relation", r.Relname)
		}
	}
	// Sync-end promotion: a rel whose COPY completed sits at 's' with
	// the recorded sync LSN 0 (the v0 transport carries no real LSN),
	// and the apply worker's 's' gate would swallow the first streamed
	// commit and spend it on the promotion — losing that commit's
	// changes. PG promotes at the restart point, so do the same here:
	// the sweep completed, the worker restarts at the slot's resume
	// point, and every change after it streams onto a 'r' rel.
	// A copy that recorded its sync LSN stays SYNCDONE: the apply worker
	// applies the rel's changes from that LSN on and promotes it to READY
	// once the stream passes it (should_apply_changes_for_rel,
	// process_syncing_tables_for_apply), so a change the copy already holds
	// is not applied twice. M0149-0061b.
	for _, r := range results {
		if r.Err != nil || r.FinalState != catalog.SubRelStateSyncDone {
			continue
		}
		if sr, ok := s.cfg.PubSub.LookupSubscriptionRel(subOID, r.RelOID); ok && sr.LSN != 0 {
			continue
		}
		if _, perr := s.cfg.PubSub.AdvanceSubscriptionRel(subOID, r.RelOID, catalog.SubRelStateReady, 1); perr == nil {
			continue
		}
	}
	failed := false
	var orphans []string
	for _, r := range results {
		if r.Err != nil {
			failed = true
			orphans = append(orphans, s.tableSyncSlotName(subOID, r.RelOID))
		}
	}
	// A failed copy leaves its slot for the next attempt to drop. A DROP
	// SUBSCRIPTION that ran meanwhile may have come before the slot.
	if _, ok := s.cfg.PubSub.LookupSubscriptionByOID(subOID); !ok && len(orphans) > 0 {
		_, _ = s.applyLauncher.DropPublisherSyncSlots(conninfo, orphans)
	}
	if errored {
		// The tablesync worker's PG_CATCH (tablesync.c start_table_sync):
		// with disable_on_error the failure disables the subscription; the
		// retry timer then finds it disabled and stops. M0149-0071a.
		s.applyLauncher.DisableOnError(subOID)
	}
	return syncErrs, failed
}

// tableSyncSlotName is ReplicationSlotNameForTablesync. The system identifier
// keeps subscriptions of different clusters apart on the publisher.
func (s *Server) tableSyncSlotName(subOID, relOID uint32) string {
	return fmt.Sprintf("pg_%d_sync_%d_%s", subOID, relOID, s.cfg.SystemID)
}

// subscriptionBinary reads the subscription's binary option now, so a
// retried table sync follows an ALTER SUBSCRIPTION ... SET (binary = ...).
func (s *Server) subscriptionBinary(subOID uint32) bool {
	sub, ok := s.cfg.PubSub.LookupSubscriptionByOID(subOID)
	return ok && sub.Binary
}

// refreshOpenWriter builds RunTableSyncManager's per-rel writer: a
// per-table transaction (the auto-assign ProcArray slot — refresh runs
// off-connection, so there is no connection slot to reuse, and PG's
// tablesync workers commit one transaction per table) plus a
// CopyFromExecutor bound to the local rel with every column in order
// (the publisher's COPY stream is the full table).
func (s *Server) refreshOpenWriter(subOID uint32, rels map[uint32]*refreshRel, proc **executor.ApplyProc) func(ctx context.Context, relOID uint32, remoteCols []string) (*replication.WriterPair, error) {
	return func(ctx context.Context, relOID uint32, remoteCols []string) (*replication.WriterPair, error) {
		rr, ok := rels[relOID]
		if !ok {
			return nil, fmt.Errorf("subscription refresh: relation %d is not a fetched published table", relOID)
		}
		claim := [2]uint32{subOID, relOID}
		if _, busy := s.tableSyncs.LoadOrStore(claim, true); busy {
			return nil, errTableSyncBusy
		}
		opened := false
		defer func() {
			if !opened {
				s.tableSyncs.Delete(claim)
			}
		}()
		p := *proc
		releaseLocks := func() {
			if p != nil {
				executor.ReleaseTableLocks(p.LockID)
			}
		}
		tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
		if err != nil {
			return nil, err
		}
		snap, err := s.cfg.TxnMgr.SnapshotFor(tx)
		if err != nil {
			_ = s.cfg.TxnMgr.Rollback(tx)
			return nil, err
		}
		ectx := executor.NewContext()
		ectx.Ctx = ctx
		ectx.Pool = s.cfg.Pool
		ectx.Catalog = s.cfg.Catalog
		ectx.TxnMgr = s.cfg.TxnMgr
		ectx.MultiXact = s.cfg.MultiXact
		ectx.FSM = s.cfg.FSM
		ectx.VM = s.cfg.VM
		ectx.WAL = s.cfg.WAL
		ectx.Tx = tx
		ectx.Snap = snap
		ectx.CurrentDatabaseOid = rr.dbOid
		// As InitializeLogRepWorker: no foreign key checks, and only the
		// triggers for replicas.
		ectx.GetSetting = executor.ApplySetting(func(name string) (string, bool) {
			if v, ok := s.cfg.Registry.Get(name); ok {
				return v.Display(), true
			}
			return "", false
		})
		p.Bind(ectx)
		fail := func(err error) (*replication.WriterPair, error) {
			_ = s.cfg.TxnMgr.Rollback(ectx.Tx)
			releaseLocks()
			return nil, err
		}
		// LogicalRepSyncTableStart: the lock comes first, and stays until the
		// copy has been committed. The table can have changed until then.
		tbl, busy, err := executor.LockTableSyncTarget(ectx, relOID, rr.dbOid, 0)
		if err != nil {
			return fail(err)
		}
		if sr, ok := s.cfg.PubSub.LookupSubscriptionRel(subOID, relOID); busy || !ok ||
			sr.State == catalog.SubRelStateReady || sr.State == catalog.SubRelStateSyncDone {
			return fail(errTableSyncBusy)
		}
		// copy_table: COPY local_table (remote columns) FROM the
		// publisher's stream, so the subscriber's extra columns take their
		// defaults; a replicated column missing locally is
		// logicalrep_report_missing_attrs' error. M0149-0044a.
		colIdx, err := copyColumnIndex(tbl, remoteCols)
		if err != nil {
			return fail(err)
		}
		if s.subscriptionBinary(subOID) {
			cols := make([]catalog.Column, len(colIdx))
			for i, j := range colIdx {
				cols[i] = tbl.Columns[j]
			}
			if err := executor.BinaryInputUnavailable(s.cfg.Catalog, cols, rr.dbOid); err != nil {
				return fail(err)
			}
		}
		// The copy commits under the table sync's replication origin
		// (replorigin_session_setup before copy_table), so its rows'
		// commit timestamps carry it. M0149-0071b.
		s.cfg.TxnMgr.SetTxnOrigin(ectx.Tx, executor.TableSyncOrigin())
		from, err := executor.NewCopyFromExecutor(ectx, &optimizer.Copy{
			Direction:   optimizer.CopyFrom,
			Table:       tbl,
			ColumnIndex: colIdx,
			Endpoint:    optimizer.CopyEndpointStdin,
		})
		if err != nil {
			return fail(err)
		}
		opened = true
		end := func(fn func() error) error {
			defer s.tableSyncs.Delete(claim)
			defer releaseLocks()
			return fn()
		}
		return &replication.WriterPair{
			Writer: from,
			Close: func() error {
				return end(func() error {
					if ferr := from.Finish(); ferr != nil {
						_ = s.cfg.TxnMgr.Rollback(ectx.Tx)
						return ferr
					}
					return ectx.CommitTransaction(ectx.Tx)
				})
			},
			Abort: func() { _ = end(func() error { return s.cfg.TxnMgr.Rollback(ectx.Tx) }) },
		}, nil
	}
}

// errTableSyncBusy ends a table copy that did not get its table's lock at once,
// or that another copy makes unnecessary. It is tried again without a message.
var errTableSyncBusy = errors.New("the table is locked, or another copy of it runs")

// refreshRel is one resolved published relation: the local table,
// the publisher-side qualified COPY name, and the database it lives in.
type refreshRel struct {
	tbl   *catalog.Table
	qual  string // quote_qualified_identifier, the publisher's COPY target
	dbOid uint32
}

// quoteIdent mirrors quote_identifier for the publisher-side COPY name.
// publisherRelName names a table in the SQL a table sync sends to the
// publisher (copy_table's quote_qualified_identifier over the remote nspname
// and relname). It is always schema-qualified: the connection's search_path
// is empty, and otherwise the publisher's search_path could pick another
// table. M0149-0080d.
func publisherRelName(schema, name string) string {
	return sqlkeywords.QuoteIdentifier(schema) + "." + sqlkeywords.QuoteIdentifier(name)
}

// copyColumnIndex maps the publisher's column names onto tbl's columns in
// the publisher's order (copy_table's attnamelist). Every column when
// remoteCols is empty. A replicated column the local table lacks is
// logicalrep_report_missing_or_gen_attrs' 55000 error
// (ERRCODE_OBJECT_NOT_IN_PREREQUISITE_STATE). M0149-0044a.
func copyColumnIndex(tbl *catalog.Table, remoteCols []string) ([]int, error) {
	if len(remoteCols) == 0 {
		idx := make([]int, len(tbl.Columns))
		for i := range idx {
			idx[i] = i
		}
		return idx, nil
	}
	byName := make(map[string]int, len(tbl.Columns))
	for i, c := range tbl.Columns {
		byName[c.Name] = i
	}
	idx := make([]int, 0, len(remoteCols))
	var missing, generated []string
	for _, rc := range remoteCols {
		i, ok := byName[rc]
		if !ok {
			missing = append(missing, `"`+rc+`"`)
			continue
		}
		if tbl.Columns[i].GeneratedExpr != "" {
			generated = append(generated, rc)
		}
		idx = append(idx, i)
	}
	if len(missing) > 0 {
		schema := tbl.Schema
		if schema == "" {
			schema = "public"
		}
		noun := "column"
		if len(missing) > 1 {
			noun = "columns"
		}
		return nil, &executor.ExecError{Code: "55000", Message: fmt.Sprintf(
			"logical replication target relation \"%s.%s\" is missing replicated %s: %s",
			schema, tbl.Name, noun, strings.Join(missing, ", "))}
	}
	// Missing columns are reported first, as PG prioritises them.
	if err := executor.IncompatibleGeneratedColumnsError(tbl.Schema, tbl.Name, generated); err != nil {
		return nil, err
	}
	return idx, nil
}

// tableSyncErrorMessage is the text a failed table sync logs: the
// innermost ExecError's message (PG's errmsg) when the failure carries
// one, else the error text.
func tableSyncErrorMessage(err error) string {
	var ee *executor.ExecError
	if errors.As(err, &ee) {
		return ee.Message
	}
	return err.Error()
}

// journalSubscriptionRel is the PubSub subscription-rel hook: it writes the
// change to pg_subscription_rel in a transaction of its own, in the
// subscription's database (executor.JournalSubscriptionRel). PG updates the
// row inside the transaction that changes the state (the tablesync worker's,
// the apply worker's); goopg's registry is not transactional, so the row is
// journaled as soon as the state changes. M0149-0061m.
func (s *Server) journalSubscriptionRel(sub catalog.Subscription, sr catalog.SubscriptionRel, deleted bool) {
	if s.cfg.TxnMgr == nil || s.cfg.Pool == nil {
		return
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return
	}
	snap, err := s.cfg.TxnMgr.SnapshotFor(tx)
	if err != nil {
		_ = s.cfg.TxnMgr.Rollback(tx)
		return
	}
	ectx := executor.NewContext()
	ectx.Pool = s.cfg.Pool
	ectx.Catalog = s.cfg.Catalog
	ectx.TxnMgr = s.cfg.TxnMgr
	ectx.MultiXact = s.cfg.MultiXact
	ectx.FSM = s.cfg.FSM
	ectx.VM = s.cfg.VM
	ectx.WAL = s.cfg.WAL
	ectx.Tx = tx
	ectx.Snap = snap
	ectx.CurrentDatabaseOid = sub.DBOid
	if err := executor.JournalSubscriptionRel(ectx, sr, deleted); err != nil {
		_ = s.cfg.TxnMgr.Rollback(ectx.Tx)
		s.cfg.Logger.Warn("pg_subscription_rel journal failed", "subscription", sub.Name, "rel_oid", sr.RelOID, "err", err)
		return
	}
	if err := ectx.CommitTransaction(ectx.Tx); err != nil {
		s.cfg.Logger.Warn("pg_subscription_rel journal commit failed", "subscription", sub.Name, "err", err)
	}
}
