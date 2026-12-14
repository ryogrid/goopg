// Per-subscription tablesync manager. Walks
// pg_subscription_rel for one subscription, picks every row not
// yet at state 'r', and drives one initial-COPY exchange per rel
// through RunTableSync. The streaming apply path (LogicalReceiver
// → ApplyWorker) advances 's → r' on its own once a commit
// crosses the recorded sync-end LSN, so this manager doesn't
// touch state 'r' rows.
//
// See docs/design/0008-0004-apply-worker-and-tablesync.md.
//
// Design choices:
//
//   - Connection setup is injected as a callback (OpenConn) rather
//     than baked in. The manager doesn't dial; it only orchestrates
//     the per-rel exchange. This keeps the manager testable
//     (in-memory frame buffers) and lets a future LogicalReceiver
//     layer choose its own dial strategy (a fresh non-replication
//     query connection per rel, like upstream's tablesync worker).
//   - The LineWriter (typically wrapping *executor.CopyFromExecutor)
//     is also injected per rel. The manager doesn't know how to
//     turn a relOID into a heap-write target; the caller does.
//   - One rel that fails its sync does NOT abort the manager —
//     every rel gets its own TableSyncResult, with the per-rel
//     error captured so the caller can decide how aggressively to
//     retry. This mirrors upstream's behaviour where one stuck
//     table doesn't block the rest.

package replication

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// ConnPair bundles the framed I/O for one publisher connection
// plus a closer. RunTableSyncManager takes ownership of every
// returned ConnPair and closes it before moving on to the next
// rel.
type ConnPair struct {
	Reader *libpq.FrameReader
	Writer *libpq.FrameWriter
	Close  func() error
}

// WriterPair bundles a per-rel LineWriter plus a closer. The
// closer is called even if RunTableSync errors so the underlying
// transaction is rolled back / committed appropriately.
type WriterPair struct {
	Writer LineWriter
	Close  func() error
	// Abort discards the copy (the tablesync worker's error path aborts
	// its transaction). nil: a failed copy is closed like a good one.
	// M0149-0071a.
	Abort func()
}

// StatPair bundles a per-rel pg_stat_subscription handle plus a
// closer. The manager calls Close (typically `subs.Unregister`)
// after each rel's RunTableSync completes — even on error — so
// the registry never accrues stale tablesync rows.
type StatPair struct {
	Stat  *xlog.Subscriber
	Close func() error
}

// TableSyncManagerConfig parameterises one manager run.
type TableSyncManagerConfig struct {
	// PubSub is the catalog registry holding the subscription's
	// tablesync rows.
	PubSub *catalog.PubSub

	// SubOID picks which subscription's rels to walk. SubName is its
	// name, for log messages.
	SubOID  uint32
	SubName string
	// Publications are the subscription's publication names, which
	// fetch_remote_table_info's column-list query filters on.
	Publications []string
	// Binary is the subscription's binary option at the time of the sync.
	Binary bool
	// SyncSlotName names a rel's sync slot (TableSyncConfig.SyncSlot); nil
	// syncs without slots.
	SyncSlotName func(relOID uint32) string

	// ResolveRel turns a relOID into the qualified "schema.name"
	// the publisher will see on its `COPY <name> TO STDOUT`
	// query. Returning ok=false for a known rel causes the
	// manager to record a per-rel error and skip the rel; the
	// state machine is left wherever it was.
	ResolveRel func(relOID uint32) (qualifiedName string, ok bool)

	// OpenConn establishes one fresh publisher query connection
	// (already authenticated and at ReadyForQuery). Called once
	// per non-`r` rel. The manager guarantees Close is called
	// before moving on.
	OpenConn func(ctx context.Context, relOID uint32) (*ConnPair, error)

	// OpenWriter builds a per-rel apply target. Typically wraps
	// a *executor.CopyFromExecutor opened against the local
	// table identified by relOID. The manager guarantees Close
	// is called before moving on.
	OpenWriter func(ctx context.Context, relOID uint32, remoteCols []string) (*WriterPair, error)

	// Logger receives structured replication-event lines and is
	// forwarded into every per-rel RunTableSync invocation. nil
	// falls back to slog.Default(). See repllog.go for the event
	// vocabulary.
	Logger *slog.Logger

	// OpenStat is the optional pg_stat_subscription factory.
	// When set, the manager calls it once per visited rel to
	// register a tablesync worker into the *wal.Subscribers
	// registry; the returned handle flows into RunTableSync's
	// Stat field so the per-frame MarkMessage updates land. The
	// manager always calls Close on the returned StatPair (even
	// when sync errors) so the registry never accrues stale
	// rows. Nil disables observability — useful for tests.
	OpenStat func(ctx context.Context, relOID uint32) (*StatPair, error)
}

// TableSyncResult records what happened for one (subscription,
// rel) pair during a manager run. InitialState is the row's
// state before this attempt; FinalState is whatever the row is
// at after, by reading back from PubSub. Rows is the count
// returned by RunTableSync. Err is non-nil when this rel's sync
// did not succeed; the manager continues to the next rel
// regardless.
type TableSyncResult struct {
	RelOID       uint32
	Relname      string
	InitialState string
	FinalState   string
	Rows         int64
	Err          error
}

// RunTableSyncManager drives one full sweep of unsynced rels.
// Returns one TableSyncResult per non-`r` row that was visited
// (whether or not it succeeded). The function-level error is
// non-nil only for systemic failures (missing config, missing
// subscription); per-rel errors land in result.Err.
func RunTableSyncManager(ctx context.Context, cfg TableSyncManagerConfig) ([]TableSyncResult, error) {
	if cfg.PubSub == nil {
		return nil, errors.New("tablesync_manager: PubSub is nil")
	}
	if cfg.SubOID == 0 {
		return nil, errors.New("tablesync_manager: SubOID is not set")
	}
	if cfg.ResolveRel == nil || cfg.OpenConn == nil || cfg.OpenWriter == nil {
		return nil, errors.New("tablesync_manager: ResolveRel/OpenConn/OpenWriter are required")
	}

	rels := cfg.PubSub.SubscriptionRels(cfg.SubOID)
	var results []TableSyncResult
	for _, sr := range rels {
		if sr.State == catalog.SubRelStateReady {
			continue
		}
		if err := ctx.Err(); err != nil {
			// Cancellation between rels: stop walking and
			// surface the context error on the next visited
			// rel. Already-collected results are returned.
			return results, err
		}
		results = append(results, syncOneRel(ctx, cfg, sr.RelOID, sr.State))
	}
	return results, nil
}

// syncOneRel orchestrates the per-rel sequence: resolve the
// publisher relname, open a connection + writer, drive
// RunTableSync, close everything in order, and read the final
// state back from PubSub. Errors at any stage are captured on
// the returned TableSyncResult.
func syncOneRel(ctx context.Context, cfg TableSyncManagerConfig, relOID uint32, initial string) TableSyncResult {
	res := TableSyncResult{RelOID: relOID, InitialState: initial, FinalState: initial}

	relname, ok := cfg.ResolveRel(relOID)
	if !ok {
		res.Err = fmt.Errorf("tablesync_manager: cannot resolve relname for OID %d", relOID)
		return res
	}
	res.Relname = relname

	// The worker is running, and visible, before it connects.
	var statHandle *xlog.Subscriber
	if cfg.OpenStat != nil {
		stat, err := cfg.OpenStat(ctx, relOID)
		if err != nil {
			res.Err = fmt.Errorf("tablesync_manager: open stat for rel %d (%s): %w", relOID, relname, err)
			return res
		}
		if stat != nil {
			statHandle = stat.Stat
			defer func() {
				if stat.Close != nil {
					_ = stat.Close()
				}
			}()
		}
	}

	conn, err := cfg.OpenConn(ctx, relOID)
	if err != nil {
		res.Err = fmt.Errorf("tablesync_manager: open conn for rel %d (%s): %w", relOID, relname, err)
		return res
	}
	defer func() {
		if conn.Close != nil {
			_ = conn.Close()
		}
	}()

	// fetch_remote_table_info: the publisher's column list, which both
	// the COPY and the local column mapping follow. M0149-0044a.
	info, err := FetchRemoteTableInfo(conn.Reader, conn.Writer, relname, cfg.Publications)
	if err != nil {
		res.Err = fmt.Errorf("tablesync_manager: fetch columns of rel %d (%s): %w", relOID, relname, err)
		return res
	}
	remoteCols := info.Columns
	gencolPublished := info.GencolPublished || info.RelKind != "r"
	// The publications' row filters (M0149-0059a).
	quals, err := FetchRemoteRowFilters(conn.Reader, conn.Writer, relname, cfg.Publications)
	if err != nil {
		res.Err = fmt.Errorf("could not fetch table WHERE clause info for table %s from publisher: %w", relname, err)
		return res
	}
	writer, err := cfg.OpenWriter(ctx, relOID, remoteCols)
	if err != nil {
		res.Err = fmt.Errorf("tablesync_manager: open writer for rel %d (%s): %w", relOID, relname, err)
		return res
	}
	// The writer's Close commits the copied rows; its error is the rel's
	// error (it used to be dropped, so a COPY that failed to insert left
	// the rel marked synchronized and empty). M0149-0044a.
	closed := false
	closeWriter := func() error {
		if closed || writer.Close == nil {
			return nil
		}
		closed = true
		return writer.Close()
	}
	defer func() { _ = closeWriter() }()

	syncSlot := ""
	if cfg.SyncSlotName != nil {
		syncSlot = cfg.SyncSlotName(relOID)
	}
	rows, err := RunTableSync(TableSyncConfig{
		PubSub:  cfg.PubSub,
		SubOID:  cfg.SubOID,
		SubName: cfg.SubName,
		RelOID:  relOID,
		Relname: relname,
		Columns: remoteCols,
		From:    writer.Writer,
		Reader:  conn.Reader,
		Writer:  conn.Writer,
		Stat:    statHandle,
		Logger:  cfg.Logger,

		CopySelect: gencolPublished,
		Quals:      quals,
		Ordinary:   info.RelKind == "r",
		Binary:     cfg.Binary,
		Commit:     closeWriter,

		SyncSlot: syncSlot,
	})
	res.Rows = rows
	if err != nil {
		res.Err = err
		// A failed copy must not commit: the rows already written — and
		// the one whose insert failed — die with the aborted transaction,
		// as the tablesync worker's ERROR aborts it. Closing it used to
		// commit, so a copy that hit a unique violation left the
		// duplicate behind. M0149-0071a.
		if !closed && writer.Abort != nil {
			closed = true
			writer.Abort()
		}
	}
	if cerr := closeWriter(); cerr != nil && res.Err == nil {
		res.Err = fmt.Errorf("tablesync_manager: finish copy of rel %d (%s): %w", relOID, relname, cerr)
	}

	if got, ok := cfg.PubSub.LookupSubscriptionRel(cfg.SubOID, relOID); ok {
		res.FinalState = got.State
	}
	return res
}
