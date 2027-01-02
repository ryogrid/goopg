// Package server implements the goopg listener and per-connection lifecycle.
//
// # Per-connection goroutine model (M0042-0004)
//
// goopg spawns one goroutine per client TCP connection (serveConn). That
// goroutine is the per-backend analogue of PostgreSQL's per-backend process
// and owns exactly what the upstream backend owns:
//
//   - The active transaction state (mvcc.Transaction / mvcc.Snapshot).
//   - The pinned-buffer set for the transaction's lifetime (storage.Pool.Pin/Unpin).
//   - All WAL insert calls (wal.Writer.Append — runs on the client goroutine).
//   - The synchronous-commit WAL flush (wal.Writer.FlushUpTo after commit).
//
// The goroutine does NOT own:
//   - Background page flushing — that is Pool.FlushAll / Pool.FlushAllPaced,
//     which are checkpointer-only (see internal/wal/checkpointer.go).
//   - The WAL writer drain cycle — that is the walwriterLoop goroutine
//     started by initdb.Open (M0042-0003).
//   - Replication sender cycles — those are independent walsender goroutines.
//   - Checkpointer / autovacuum / WAL retention — all independent goroutines.
//
// This boundary matches PostgreSQL's "only the backend process may pin
// buffers and insert WAL; background processes flush/sync" model.
// Assertions for the FlushAll boundary are wired via Pool.OnFlushAll.
// See docs/design/0042-0004-client-backend-goroutine-alignment.md.
//
// Design: docs/design/0002-wire-protocol.md.
package postmaster

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/backup"
	"github.com/goopg/goopg/internal/replication"
	"github.com/goopg/goopg/internal/postmaster/autovacuum"
	"github.com/goopg/goopg/internal/postmaster/walsummarizer"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/port/gls"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/mmgr"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/storage/file"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/postmaster/syslogger"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// Config controls a single Server instance.
type Config struct {
	// Address is the listen address in "host:port" form. Default
	// "127.0.0.1:5432" if empty.
	Address string

	// UnixSocketDirs, UnixSocketPermissions and UnixSocketGroup are
	// unix_socket_directories / _permissions / _group: one client socket
	// .s.PGSQL.<port> (and its .lock) per directory. NoTCP is
	// listen_addresses = '' — sockets only. Empty dirs mean no sockets
	// (embedded and unit-test servers). M0095-0004b2.
	UnixSocketDirs        []string
	UnixSocketPermissions os.FileMode
	UnixSocketGroup       string
	NoTCP                 bool

	// ServerVersion is the value reported in the `server_version`
	// ParameterStatus message. Tracked in
	// docs/design/0001-architecture-overview.md §5.
	ServerVersion string

	// Logger receives connection-lifecycle events. nil means
	// slog.Default().
	Logger *slog.Logger

	// ServerLog receives PostgreSQL-format server-log messages (elog.c
	// send_message_to_server_log), such as a failed statement's ERROR and
	// STATEMENT lines. goopg start sets it to the process's stderr, which
	// the logging collector redirects. nil, as in embedded and unit-test
	// servers, turns them off. M0095-0004h2.
	ServerLog io.Writer

	// LogRecords receives the same messages as structured records for the
	// csvlog and jsonlog destinations (the logging collector). nil means no
	// such destination. M0095-0004h3.
	LogRecords interface{ WriteRecord(syslogger.Record) }

	// LogStatement controls per-statement query logging, mirroring
	// PostgreSQL's log_statement GUC: "none" (default), "ddl", "mod",
	// or "all". Every received statement whose kind matches the level is
	// emitted to Logger before execution (successful statements too), with
	// the SQL text and, when inside an explicit transaction, the xid — so a
	// verification run can capture exactly which queries a client issued.
	// Driven by the GOOPG_LOG_STATEMENT environment variable (cmd/goopg).
	// An empty or unrecognised value is treated as "none". See
	// docs/design/root-0023-statement-query-logging.md.
	LogStatement string

	// AcceptDeadline bounds Accept() so the goroutine can notice context
	// cancellation. Defaults to 250ms; tests can shrink it.
	AcceptDeadline time.Duration

	// HandshakeTimeout caps how long a client may take to complete the
	// startup handshake. Defaults to 30s.
	HandshakeTimeout time.Duration

	// ShutdownDeadline caps how long Run() waits for in-flight connections
	// to drain after the accept loop exits. Defaults to 120s (graceful
	// shutdown). A zero value means "wait forever" (backward-compatible
	// with tests that embed a server in-process). The STOPIMMEDIATE
	// control-plane command bypasses this deadline entirely (0s wait),
	// mirroring upstream's immediate (SIGQUIT) shutdown.
	// See docs/design/root-0037-nightly-server-shutdown-ladder.md.
	ShutdownDeadline time.Duration
	// LockFileRecheck is how often postmaster.pid is checked to still name
	// this server; zero is the postmaster's minute.
	LockFileRecheck time.Duration

	// Policy decides whether to admit a connection based on the
	// (conn-type, remote, database, user) tuple from the StartupMessage.
	// nil means auth.DefaultPolicy() — loopback-only trust. See
	// docs/design/0003-authentication.md.
	Policy auth.Policy

	// UserStore answers password/md5/scram credential lookups during
	// the auth exchange. nil means "no users configured", which makes
	// every method other than trust/reject fail with
	// ErrMethodUnsupported. The default policy is trust-only, so a nil
	// UserStore is fine for the common loopback-development setup.
	UserStore auth.UserStore

	// Registry is the GUC registry. nil means
	// config.BuildDefaultRegistry() — the seeded set of variables we
	// already advertise. See docs/design/0004-configuration-and-guc.md.
	Registry *misc.Registry

	// ConfigPath is the postgresql.conf path Registry was originally
	// loaded from (cmd/goopg's -config / auto-discovered
	// <DataDir>/postgresql.conf). RELOAD (`goopg reload` or SIGHUP)
	// re-parses this file and re-applies it to Registry. Empty means
	// there is no file to re-read, so RELOAD is a no-op.
	ConfigPath string

	// Catalog / Pool / TxnMgr are the storage handles the executor
	// needs for table-form COPY (and, in future loops, every other
	// table-touching statement). All three must be non-nil to enable
	// the parser→planner→executor path; if any is nil, the wire
	// layer falls back to the v0 string-matching COPY shape so
	// existing deployments without storage configured keep working.
	Catalog catalog.Catalog
	Pool    *storage.Pool
	TxnMgr  *transam.Manager

	// MultiXact is the process-shared MultiXact member store (M0118-0003).
	// The dispatch path plumbs it into every executor.Context so the
	// row-locking path can combine concurrent lock holders into a MultiXactId
	// and resolve a tuple's MultiXactId xmax back to its members. nil disables
	// the multixact path — single-holder xmax behaviour is preserved.
	MultiXact *multixact.Store

	// FSM is the in-memory free-space map (M0046-0003). When non-nil,
	// INSERT consults it to reuse pages freed by VACUUM instead of
	// extending the relation. nil disables the optimisation.
	FSM *storage.FSM

	// VM is the in-memory visibility map (M0046-0004). When non-nil,
	// index-only scans check it to skip heap fetches for ALL_VISIBLE
	// pages. VACUUM sets the bits. nil disables the optimisation.
	VM *storage.VisibilityMap

	// LockMgr, when set, is plumbed into every executor.Context
	// the dispatch path constructs. Operators consult it for
	// relation-level lock acquisition; deadlock detection is
	// handled inside lockmgr (M0012-0002). nil disables locking
	// entirely so existing test setups that don't configure a
	// lock manager keep working unchanged. See
	// docs/design/0012-0003-lock-wait-integration-and-test-matrix.md.
	LockMgr *lmgr.LockManager

	// PubSub is the M0008 logical-replication publication /
	// subscription registry. CREATE PUBLICATION / CREATE
	// SUBSCRIPTION etc. mutate it through the executor; the
	// pg_publication / pg_subscription / pg_publication_rel /
	// pg_publication_tables / pg_subscription_rel virtual
	// catalog views render its current state. nil disables the
	// SQL surface (DDL falls through to feature_not_supported).
	// See docs/design/0008-0003-publication-subscription-ddl.md.
	PubSub *catalog.PubSub

	// Checkpointer, when set, is invoked by the SQL `CHECKPOINT`
	// verb. Production wiring points at *wal.Checkpointer; tests can
	// inject a fake. nil makes CHECKPOINT fail with
	// feature_not_supported, matching the v0 in-process default
	// where the server runs without a WAL writer.
	Checkpointer executor.Checkpointer

	// Promote, when set, is invoked by the control-plane PROMOTE
	// command. The handler drains pending WAL replay, removes
	// `<DataDir>/standby.signal`, and switches the runtime out of
	// standby mode. Wired by `cmd/goopg start` only when the data
	// directory had standby.signal at boot. nil makes PROMOTE
	// reply with "promote not configured" — protecting an
	// already-primary process from a stray `goopg promote`.
	Promote func() error

	// IsStandby, when non-nil, returns true if the server is currently
	// acting as a hot standby. pg_is_in_recovery() calls this on every
	// query. nil makes pg_is_in_recovery() return false (primary mode).
	// M0106-0010 batched-34.
	IsStandby func() bool

	// HotStandbyDisabled is hot_standby = off (PGC_POSTMASTER, read at
	// start). While IsStandby reports recovery, every connection — normal or
	// replication — is refused after its startup packet, as PG's
	// canAcceptConnections returns CAC_NOTHOTSTANDBY in PM_RECOVERY and
	// backend_startup.c FATALs it; a promotion ends recovery and lifts the
	// refusal (M0122-0013).
	HotStandbyDisabled bool

	// HotStandbyConsistent, when non-nil, reports whether the standby's
	// replay has reached a consistent recovery state (CheckRecoveryConsistency
	// → PMSIGNAL_BEGIN_HOT_STANDBY). Until it does, a standby in recovery
	// refuses every connection — normal or replication — with
	// CAC_NOTHOTSTANDBY's "not yet accepting connections" (M0122-0013).
	HotStandbyConsistent func() bool

	// RecoveryLSNs, when non-nil, reports the standby's received and
	// replayed WAL positions for pg_last_wal_receive_lsn /
	// pg_last_wal_replay_lsn (0 = none, returned as NULL).
	RecoveryLSNs func() (receive, replay uint64)

	// RecoveryPause is the standby's replay pause control (M0149-0013).
	RecoveryPause func(action string) (state string, promoteTriggered bool)

	// OnStopImmediate, when set, is invoked by the control-plane
	// STOPIMMEDIATE command (`goopg stop -mode immediate`) BEFORE the
	// run context is cancelled. It must mark the runtime so the final
	// teardown skips its shutdown checkpoint, leaving pg_control at
	// DB_IN_PRODUCTION (an unclean cluster that needs recovery) —
	// mirroring upstream's immediate (SIGQUIT) shutdown. Unlike the
	// graceful STOP path, no CheckpointNow runs here either. nil makes
	// STOPIMMEDIATE behave like a graceful STOP. (M0110-0004 / RW-002 b.)
	OnStopImmediate func() error

	// ApplyCheckpointGUCs, when set (production wiring in cmd/goopg), reapplies
	// checkpoint_timeout / max_wal_size / checkpoint_completion_target /
	// full_page_writes from the registry to the live runtime after a config
	// reload (parity bundle D-2).
	ApplyCheckpointGUCs func()
	// ShutdownCheckpoint, when set, writes the final shutdown checkpoint.
	// Run calls it on a non-immediate shutdown after the regular backends
	// have exited and before the walsenders finish, so standbys receive
	// the checkpoint record (M0149-0015).
	ShutdownCheckpoint func()
	// BeforeShutdownCheckpoint, when set, writes the WAL that a stop adds
	// before its checkpoint. Run calls it before the logical walsenders
	// finish, so that they send it and end where the checkpoint begins.
	BeforeShutdownCheckpoint func()
	// RecoveredPrepared are the prepared transactions the runtime restored
	// at startup; COMMIT/ROLLBACK PREPARED can finish them (M0149-0015a).
	RecoveredPrepared []initdb.RecoveredPrepared

	// AutovacuumLauncher, when set, is started as a background
	// goroutine during Run. It follows the setting autovacuum itself.
	AutovacuumLauncher *autovacuum.Launcher

	// WalSummarizer, when set, runs the WAL summarizer while summarize_wal
	// is on: started in Run, reconciled on every reload, stopped at
	// shutdown (WalSummarizerMain; M0122-0009 S3b).
	WalSummarizer *walsummarizer.Service

	// Activity is the backend-activity registry for
	// pg_catalog.pg_stat_activity. nil disables tracking.
	Activity *activity.Registry

	// Slots, when set, exposes the replication-slot registry to
	// the wire-layer replication-command handler (IDENTIFY_SYSTEM,
	// CREATE_REPLICATION_SLOT, DROP_REPLICATION_SLOT). nil disables
	// replication entirely — replication-mode connections still
	// authenticate but every replication command returns
	// feature_not_supported. See
	// docs/design/0005-0001-streaming-replication-architecture.md.
	Slots *xlog.Slots

	// WalLevel is the server's wal_level GUC. On a standby at "logical",
	// a replayed catalog snapshot conflict also invalidates the logical
	// slots it obsoletes (ResolveRecoveryConflictWithSnapshot). M0149-0039.
	WalLevel string

	// SyncRep is the synchronous-replication wait primitive
	// (M0102-0005). When non-nil the commit path may call
	// SyncRep.WaitForLSN(commitLSN, mode) after local flush, and the
	// walsender feedback handler calls SyncRep.UpdateStandbyProgress
	// for every Standby Status Update it receives. nil disables sync
	// replication entirely; goopg in async mode is upstream's default.
	SyncRep *xlog.SyncRep

	// WalSenders, when set, lets each walsender goroutine register
	// itself so the pg_stat_replication virtual view can render a
	// live row per active sender. nil makes registration a no-op.
	WalSenders *xlog.Senders
	// WalSubscribers, when set, is where the logical replication workers
	// register for pg_stat_subscription. M0149-0081a.
	WalSubscribers *xlog.Subscribers

	// WAL exposes the WAL writer's WrittenLSN() so IDENTIFY_SYSTEM
	// can report a current xlogpos. nil → IDENTIFY_SYSTEM reports
	// xlogpos=0/0 (acceptable for tests that don't care about the
	// value).
	WAL *xlog.Writer

	// WALDirPath is the on-disk directory the WAL writer is using
	// (typically `<DataDir>/pg_wal`). Required for the walsender
	// path so RecordIterator can open segments. Empty disables the
	// walsender — START_REPLICATION returns feature_not_supported.
	WALDirPath string

	// WALSegmentSize matches the SegmentSize the WAL writer was
	// constructed with. Zero falls back to wal.DefaultSegmentSize.
	WALSegmentSize int64

	// SystemID is the cluster's pg_control identifier reported by
	// IDENTIFY_SYSTEM. Empty makes IDENTIFY_SYSTEM emit a fixed
	// placeholder. Production wiring derives this from
	// `<DataDir>/global/pg_control` once that file exists.
	SystemID string

	// Timeline is the cluster's current TLI, read from pg_control at
	// startup (M0130-S8). Reported by IDENTIFY_SYSTEM and used to
	// validate START_REPLICATION TIMELINE n. Zero means "use TLI=1"
	// — the default for a freshly-initialised cluster.
	Timeline uint32

	// DataDir, when set, controls where the server writes its
	// `postmaster.pid` file and binds its operator-facing control
	// socket. Empty disables both — useful for in-process tests
	// that don't want a sticky pidfile in /tmp.
	DataDir string

	// MaxQueryPayloadBytes, when non-zero, overrides MaxRegularMessageLength
	// as the per-connection payload ceiling for regular (post-startup) frames.
	// Tests set this to a small value to exercise the oversized-frame path
	// without sending multi-MiB messages. Zero means use MaxRegularMessageLength.
	MaxQueryPayloadBytes int
}

// hasStorage reports whether all three storage handles are configured.
func (c *Config) hasStorage() bool {
	return c.Catalog != nil && c.Pool != nil && c.TxnMgr != nil
}

func (c *Config) defaults() {
	if c.Address == "" {
		c.Address = "127.0.0.1:5432"
	}
	if c.ServerVersion == "" {
		c.ServerVersion = "18.3"
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.AcceptDeadline == 0 {
		c.AcceptDeadline = 250 * time.Millisecond
	}
	if c.HandshakeTimeout == 0 {
		c.HandshakeTimeout = 30 * time.Second
	}
	if c.LockFileRecheck == 0 {
		c.LockFileRecheck = time.Minute
	}
	if c.ShutdownDeadline == 0 {
		c.ShutdownDeadline = 120 * time.Second
	}
	if c.Policy == nil {
		c.Policy = auth.DefaultPolicy()
	}
	if c.Registry == nil {
		c.Registry = misc.BuildDefaultRegistry()
	}
}

// Server is the goopg TCP listener.
//
// Lifecycle:
//
//	srv, err := server.New(cfg)
//	go func() { _ = srv.Run(ctx) }()
//	...
//	cancel(); srv.Wait() // or rely on Run to return
//
// Once Run returns, the Server cannot be restarted.
type Server struct {
	// databaseDDLEnd is the end of the last commit of commitDatabaseDDL that
	// the standbys must have.
	databaseDDLEnd atomic.Uint64

	// unixSocketDirs lists the directories whose client socket was
	// created; the first is postmaster.pid's socket-directory line.
	unixSocketDirs []string
	cfg Config

	// onSession, when set by a test, sees each session's state at its start.
	onSession func(*connTxState)

	// tableSyncRetry holds each subscription's pending tablesync retry
	// timer (tablesync_retry.go); a newer refresh replaces it.
	tableSyncRetryMu sync.Mutex
	tableSyncRetry   map[uint32]*time.Timer
	// tableSyncs holds {subscription, relation} of the table copies that run
	// or wait for their lock.
	tableSyncs sync.Map

	listener net.Listener
	ready    chan struct{} // closed once listener is bound
	addr     atomic.Pointer[net.TCPAddr]

	connWG        sync.WaitGroup
	// walsndConnWG counts connections that became walsenders: they leave
	// connWG so a shutdown can wait for the regular backends, write the
	// shutdown checkpoint, and only then let the walsenders finish
	// (PM_SHUTDOWN → PM_SHUTDOWN_2). walsndStopping is closed after the
	// shutdown checkpoint; walsndHardCtx is cancelled once they are done
	// (or at once on an immediate stop) and closes their connections.
	walsndConnWG     sync.WaitGroup
	walsndStopping   chan struct{}
	// logicalStopping is closed before the shutdown checkpoint: logical
	// walsenders end first (ShutdownXLOG).
	logicalStopping  chan struct{}
	walsndStopOnce   sync.Once
	walsndHardCtx    context.Context
	walsndHardCancel context.CancelFunc
	nextPID          atomic.Uint32
	nextBackendID atomic.Uint32
	closeOnce     sync.Once

	// shutdownDeadline is set by the control-plane STOP / STOPIMMEDIATE
	// handler before runCancel() fires, then read by Run() to bound the
	// connWG.Wait() after the accept loop exits. See ShutdownDeadline.
	shutdownDeadline time.Duration

	// runCancel cancels Run's context; StopImmediate uses it. Set once Run
	// has created the context.
	runCancel atomic.Pointer[context.CancelFunc]
	// runCtx is Run's context; shuttingDown reads it. A session's own
	// context is also cancelled by a terminate or a disconnect, so it cannot
	// tell a server shutdown apart.
	runCtx atomic.Pointer[context.Context]
	// immediateStopping is set by StopImmediate before it cancels Run's
	// context: sessions then end the way quickdie does (PMQUIT_FOR_STOP),
	// not with the fast-shutdown FATAL.
	immediateStopping atomic.Bool

	cancelReg *backendCancelRegistry

	// controlListener is the operator-facing command socket; nil
	// when DataDir is unset (in-process tests).
	controlListener *control.Listener
	// lockFileDone is closed when nothing changes postmaster.pid's status
	// line any more; ownLockFile is set when Run created that file itself.
	lockFileDone chan struct{}
	ownLockFile  bool
	controlPath     string

	// pc is the cross-session normalized-query plan cache. M0098-0005.
	// nil when the server is in protocol-only mode (no catalog/storage).
	pc *planCache

	// applyLauncher is the logical-replication subscription
	// auto-launcher (M0103-0002). nil when PubSub is unconfigured.
	// Constructed in New, started in Run, drained on Run exit.
	applyLauncher *replication.ApplyLauncher

	// replHandler dispatches MsgQuery frames on a replication=true
	// connection (IDENTIFY_SYSTEM / CREATE_REPLICATION_SLOT /
	// START_REPLICATION / BASE_BACKUP / …). Built once in New because cfg
	// is immutable afterwards; if a future loop makes any of the fields it
	// snapshots runtime-mutable, rebuild it there too. Always non-nil.
	replHandler *replication.Handler

	// notify is the cross-session LISTEN/NOTIFY hub (M0118-0009,
	// async-notify). Always non-nil; channel registrations and queued
	// notifications are keyed by each connection's stable SessionRegistry.
	notify *notifyHub

	// preparedXacts is the process-wide registry of detached prepared
	// transactions, keyed by gid. A RC/RR PREPARE TRANSACTION parks its
	// transaction here (off its originating backend) so a later COMMIT/ROLLBACK
	// PREPARED can finalise it from ANY backend. Always non-nil. M0118-0009
	// (stats — cross-backend two-phase commit).
	preparedXacts *preparedXactStore

	// logStmtLevel is cfg.LogStatement parsed once at construction. It
	// gates the per-statement query log emitted from the simple and
	// extended dispatch paths (statement_log.go). logStmtNone (the
	// default) makes logStatement a cheap no-op.
	logStmtLevel logStatementLevel
}

// New constructs a Server but does not start listening. Use Run to start.
func New(cfg Config) *Server {
	cfg.defaults()
	lvl, ok := parseLogStatementLevel(cfg.LogStatement)
	s := &Server{
		cfg:           cfg,
		ready:         make(chan struct{}),
		cancelReg:     newCancelRegistry(),
		notify:        newNotifyHub(),
		preparedXacts: newPreparedXactStore(),
		walsndStopping: make(chan struct{}),
		logicalStopping: make(chan struct{}),
		logStmtLevel:  lvl,
	}
	if !ok {
		cfg.Logger.Warn("unrecognised GOOPG_LOG_STATEMENT value; statement logging disabled",
			"value", cfg.LogStatement, "expected", "none|ddl|mod|all")
	} else if lvl != logStmtNone {
		cfg.Logger.Info("statement logging enabled", "log_statement", strings.ToLower(strings.TrimSpace(cfg.LogStatement)))
	}
	s.nextPID.Store(0)
	// Initialize plan cache when storage handles are present (M0098-0005).
	if cfg.hasStorage() {
		s.pc = newPlanCache()
		if im, ok := cfg.Catalog.(*catalog.InMemory); ok {
			s.pc.personal = im.IndexesHeldBack
		}
		if im, ok := cfg.Catalog.(*catalog.InMemory); ok {
			s.pc.personal = im.IndexesHeldBack
		}
	}
	// M0100-0006b: wire spec-insert registry cleanup on transaction end.
	if cfg.TxnMgr != nil {
		cfg.TxnMgr.SetOnTxnEnd(executor.DeregisterSpecXID)
		// track_commit_timestamp (postmaster context). M0149-0061j.
		if cfg.Registry != nil {
			if v, ok := cfg.Registry.Get("track_commit_timestamp"); ok {
				cfg.TxnMgr.SetTrackCommitTimestamp(v.Display() == "on")
			}
		}
	}
	// M0100-0006b: propagate SET application_name to the activity registry
	// so pg_locks JOIN with pg_stat_activity reflects the updated name.
	if cfg.Registry != nil {
		cfg.Registry.OnChange("application_name", func(effVal string) {
			reg, procNum, ok := activity.LookupCurrentGoroutine()
			if !ok {
				return
			}
			reg.UpdateApplicationName(procNum, effVal)
		})
		// M0122-0003 runtime-SET follow-up: propagate SET track_io_timing
		// to the calling backend's per-session flag so the storage-layer
		// I/O wait-event hooks (wired unconditionally in initdb.Open) pick
		// up the change without a server restart.
		cfg.Registry.OnChange("track_io_timing", func(effVal string) {
			reg, procNum, ok := activity.LookupCurrentGoroutine()
			if !ok {
				return
			}
			reg.UpdateTrackIOTiming(procNum, effVal == "on")
		})
		// M0122-0003 writeback follow-up: propagate SET backend_flush_after
		// to the calling backend's per-session threshold (upstream's GUC is
		// PGC_USERSET) so storage.Pool.accountBackendWrite's
		// BackendFlushAfterOverride hook picks up the change without a
		// server restart.
		cfg.Registry.OnChange("backend_flush_after", func(effVal string) {
			reg, procNum, ok := activity.LookupCurrentGoroutine()
			if !ok {
				return
			}
			n, err := strconv.Atoi(effVal)
			if err != nil {
				return
			}
			reg.UpdateBackendFlushAfter(procNum, int32(n))
		})
	}

	// Build the apply-worker launcher when logical replication is
	// wired (PubSub + storage handles). Server.Run starts it so its
	// lifetime matches the listener's. M0103-0002.
	if cfg.PubSub != nil && cfg.hasStorage() {
		// pg_subscription_rel durability (M0149-0061m): every tablesync
		// state change is journaled to the subscription database's heap.
		cfg.PubSub.SetSubscriptionRelHook(s.journalSubscriptionRel)
		if cfg.WAL != nil {
			cfg.WAL.DecodingHistory().Start(cfg.IsStandby)
		}
		s.applyLauncher = replication.NewApplyLauncher(replication.ApplyLauncherConfig{
			PubSub:  cfg.PubSub,
			Catalog: cfg.Catalog,
			Pool:    cfg.Pool,
			TxnMgr:  cfg.TxnMgr,
			Slots:   cfg.Slots,
			Logger:  cfg.Logger,
			SettingFor:  s.workerSetting,
			Subscribers: cfg.WalSubscribers,
			NextPID:     func() uint32 { return s.nextPID.Add(1) },
			OpenProc:    s.openApplyProc,
			// Two-phase apply (M0149-0068b).
			PersistSubscription: s.persistSubscriptionRow,
			ApplyPrepared:       applyPreparedHooks{s: s},
		})
	}

	// Build the replication-command dispatcher and the BASE_BACKUP handler
	// it fans out to. s.writeQueryError is handed over as a callback so the
	// errQueryErrorSent sentinel — which runPostStartupLoop below matches
	// with errors.Is — never has to leave this package. See
	// replication.WriteQueryErrorFunc.
	s.replHandler = replication.NewHandler(
		replication.Config{
			WalLevel: cfg.WalLevel,
			// GetActiveWalLevelOnStandby: the primary's wal_level as the
			// replayed XLOG_PARAMETER_CHANGE left it in pg_control.
			// M0149-0039.
			StandbyWalLevelInsufficient: func() bool {
				if cfg.IsStandby == nil || !cfg.IsStandby() || cfg.DataDir == "" {
					return false
				}
				cd, err := control.ReadControlFile(cfg.DataDir)
				return err == nil && cd.WalLevel < 2 // WAL_LEVEL_LOGICAL
			},
			IsStandby:      func() bool { return cfg.IsStandby != nil && cfg.IsStandby() },
			Logger:         cfg.Logger,
			Catalog:        cfg.Catalog,
			PubSub:         cfg.PubSub,
			Slots:          cfg.Slots,
			SyncRep:        cfg.SyncRep,
			WalSenders:     cfg.WalSenders,
			WAL:            cfg.WAL,
			WALDirPath:     cfg.WALDirPath,
			WALSegmentSize: cfg.WALSegmentSize,
			SystemID:       cfg.SystemID,
			Timeline:       cfg.Timeline,
			Stopping:       s.walsndStopping,
			LogicalStopping: s.logicalStopping,
			TopLevelXid:    topLevelXidFunc(cfg.TxnMgr),
			LogStandbySnapshot: func() error {
				return executor.LogStandbySnapshot(cfg.WAL, cfg.TxnMgr)
			},
			OldestSafeDecodingXid: func() storage.TransactionID {
				if cfg.TxnMgr == nil {
					return 0
				}
				return cfg.TxnMgr.OldestRunningXid()
			},
			CheckpointRedoLSN: func() uint64 {
				if cfg.Checkpointer != nil {
					if r := cfg.Checkpointer.CheckpointRedoLSN(); r > 0 {
						return r
					}
				}
				// Before this run's first checkpoint, GetRedoRecPtr is the
				// redo pointer recovery started from (pg_control).
				return control.StartupRedoLSN1(cfg.DataDir)
			},
			Setting: func(name string) (string, bool) {
				if cfg.Registry == nil {
					return "", false
				}
				v, ok := cfg.Registry.Get(name)
				if !ok {
					return "", false
				}
				return v.Display(), true
			},
		},
		s.writeQueryError,
		backup.NewHandler(backup.Config{
			DataDir:        cfg.DataDir,
			WAL:            cfg.WAL,
			WALSegmentSize: cfg.WALSegmentSize,
			Checkpointer:   cfg.Checkpointer,
			IsStandby:      func() bool { return s.cfg.IsStandby != nil && s.cfg.IsStandby() },
			ReplayLSN: func() uint64 {
				if s.cfg.RecoveryLSNs == nil {
					return 0
				}
				_, replay := s.cfg.RecoveryLSNs()
				return replay
			},
		}, s.writeQueryError),
	)
	s.AddRecoveredPrepared(cfg.RecoveredPrepared)
	s.walsndHardCtx, s.walsndHardCancel = context.WithCancel(context.Background())
	return s
}

// ApplyLauncher exposes the logical-replication subscription
// auto-launcher attached to this Server. Returns nil when PubSub or
// storage is unconfigured. Test-only accessor; production code paths
// use the wake hook plumbed through executor.Context.
func (s *Server) ApplyLauncher() *replication.ApplyLauncher { return s.applyLauncher }

// Addr returns the listen address (resolved port if the config used :0).
// Returns nil before Run has bound the listener; callers in tests should
// wait on Ready() first.
func (s *Server) Addr() *net.TCPAddr { return s.addr.Load() }

// Ready returns a channel that closes once the listener is accepting
// connections. Useful in tests to avoid a race between server startup and
// client dial.
func (s *Server) Ready() <-chan struct{} { return s.ready }

// Run binds the listener and serves connections until ctx is cancelled or
// a non-recoverable Accept error occurs. It returns nil on a clean shutdown
// (ctx cancelled), or the underlying error otherwise.
func (s *Server) Run(ctx context.Context) error {
	ln, err := s.openListeners()
	if err != nil {
		return err
	}
	s.listener = ln
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.IP != nil {
		s.addr.Store(tcpAddr)
	}
	// M0127-P3.3: sweep spill files a previous crash left in
	// <datadir>/base/pgsql_tmp before any backend can create new ones. PG
	// does the same in RemovePgTempFiles (storage/file/fd.c), called from
	// startup before connections are accepted: a live backend unlinks its
	// own temp files at statement end, so anything present at startup is by
	// definition a stray. Sweeping BEFORE close(s.ready) keeps a test that
	// connects the instant the server is ready from racing the sweep.
	if s.cfg.DataDir != "" {
		if n, err := file.RemoveStrayFiles(s.cfg.DataDir); err != nil {
			// Non-fatal, exactly as PG logs and continues: a stray temp
			// file wastes space, it does not threaten correctness.
			s.cfg.Logger.Warn("removing stray temp files failed", "err", err)
		} else if n > 0 {
			s.cfg.Logger.Info("removed stray temporary files", "count", n,
				"dir", file.Dir(s.cfg.DataDir))
		}
	}

	if err := s.dropTempLeftovers(); err != nil {
		return fmt.Errorf("drop objects of ended temporary schemas: %w", err)
	}

	close(s.ready)
	s.cfg.Logger.Info("goopg listener bound", "address", ln.Addr().String())

	// Operator control plane: pidfile + Unix-domain command socket.
	// Optional — disabled when DataDir is empty (e.g. tests).
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	s.runCancel.Store(&runCancel)
	s.runCtx.Store(&runCtx)
	if s.cfg.DataDir != "" {
		if err := s.startControlPlane(runCtx, runCancel, ln); err != nil {
			return err
		}
		defer s.stopControlPlane()
	}

	// One goroutine watches ctx.Done() and closes the listener so Accept
	// unblocks. We also stamp accept deadlines in the loop as a backstop
	// for platforms where Close doesn't unblock pending Accept (e.g. some
	// kernels/golang versions historically had quirks here).
	go func() {
		<-runCtx.Done()
		s.closeOnce.Do(func() { _ = ln.Close() })
	}()

	// Start the apply-worker auto-launcher if logical replication
	// is wired. M0103-0002. Lifetime is bound to runCtx so a STOP
	// from the control plane drains every in-flight apply worker.
	var launcherDone chan struct{}
	if s.applyLauncher != nil && s.maxLogicalReplicationWorkers() > 0 {
		launcherDone = make(chan struct{})
		go func() {
			defer close(launcherDone)
			s.applyLauncher.Run(runCtx)
		}()
	}
	// The apply workers write WAL, so they end before the walsenders do
	// (PM_STOP_BACKENDS, PM_WAIT_BACKENDS).
	waitBackends := func() {
		s.connWG.Wait()
		if launcherDone != nil {
			<-launcherDone
		}
	}

	// Start the autovacuum launcher if configured.
	if s.cfg.WalSummarizer != nil {
		s.cfg.WalSummarizer.Reconcile(runCtx, s.summarizeWALEnabled())
		defer s.cfg.WalSummarizer.Stop()
	}
	if s.cfg.AutovacuumLauncher != nil {
		s.wireAutovacuum(s.cfg.AutovacuumLauncher)
		go func() {
			if err := s.cfg.AutovacuumLauncher.Run(runCtx); err != nil &&
				!errors.Is(err, context.Canceled) {
				s.cfg.Logger.Error("autovacuum launcher error", "err", err)
			}
		}()
	}

	acceptErr := s.acceptLoop(runCtx, ln)

	// Wait for in-flight connections to drain, bounded by the
	// deadline the control-plane STOP handler set. A zero deadline
	// (backward-compat for embedded/test servers, or STOPIMMEDIATE)
	// means "wait forever" — the prior behaviour.
	if s.shutdownDeadline > 0 {
		done := make(chan struct{})
		go func() {
			waitBackends()
			close(done)
		}()
		select {
		case <-done:
			// All backends drained within the deadline.
		case <-time.After(s.shutdownDeadline):
			s.cfg.Logger.Warn(
				"shutdown deadline exceeded; forcing exit",
				"deadline", s.shutdownDeadline,
			)
			// Dump all goroutine stacks for post-mortem analysis
			// so the next loop can identify the blocking site.
			buf := make([]byte, 1<<20) // 1 MiB
			n := runtime.Stack(buf, true)
			// Truncation note: if n == len(buf), the dump was
			// clipped; the kernel's /proc/<pid>/stack per-thread
			// remains available as a fallback if the goopg process
			// is still alive.
			if n == len(buf) {
				s.cfg.Logger.Warn("goroutine dump truncated (1 MiB buffer full)")
			}
			s.cfg.Logger.Warn("forced shutdown goroutine dump (see log for stacks)",
				"goroutines", runtime.NumGoroutine(),
				"dump_len", n)
			// Write the full dump to a file on disk so it
			// survives process exit even if the log is buffered.
			dumpPath := filepath.Join(s.cfg.DataDir, "shutdown_goroutines.txt")
			if err := os.WriteFile(dumpPath, buf[:n], 0644); err != nil {
				s.cfg.Logger.Warn("failed to write shutdown goroutine dump",
					"path", dumpPath, "err", err)
			}
		}
	} else {
		waitBackends()
	}

	s.finishWalsenders()

	s.cfg.Logger.Info("goopg listener stopped")
	if errors.Is(runCtx.Err(), context.Canceled) || errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return nil
	}
	return acceptErr
}

// startControlPlane writes the pidfile and binds the Unix-domain
// command socket. STOP cancels runCancel so the accept loop drains.
// RELOAD (control-socket command or SIGHUP) re-parses cfg.ConfigPath
// and re-applies it to cfg.Registry via reloadConfig; a true
// restart-the-listener reload (for PGC_POSTMASTER-context changes)
// is still deferred — those are reported as warnings and require an
// actual process restart.
func (s *Server) startControlPlane(runCtx context.Context, runCancel context.CancelFunc, ln net.Listener) error {
	dir := s.cfg.DataDir
	// SocketPathFor keeps the socket inside the data directory unless that
	// path overflows sun_path; clients read whichever it chose back from the
	// pidfile's SocketPath line.
	socketPath := control.SocketPathFor(dir)
	clog := control.PIDFile{
		PID:        os.Getpid(),
		DataDir:    dir,
		StartedAt:  time.Now(),
		ListenAddr: ln.Addr().String(),
		SocketPath: socketPath,
	}
	if len(s.unixSocketDirs) > 0 {
		clog.SocketDir = s.unixSocketDirs[0]
	}
	// goopg start took the lock file before it touched the directory and
	// removes it as its last act (UnlinkLockFiles), after the shutdown
	// checkpoint: a server that is still writing must keep a successor out.
	// Only a server run without goopg start takes and removes the file here.
	if prev, err := control.ParsePIDFile(dir); err == nil && control.OwnsDataDirLockFile(dir) {
		clog.StartedAt = prev.StartedAt
		if err := control.UpdateDataDirLockFile(dir, clog); err != nil {
			return fmt.Errorf("write pidfile: %w", err)
		}
	} else {
		if err := control.CreateDataDirLockFile(dir, clog); err != nil {
			return fmt.Errorf("write pidfile: %w", err)
		}
		s.ownLockFile = true
	}
	cl, err := control.NewListener(socketPath)
	if err != nil {
		if s.ownLockFile {
			_ = control.RemoveDataDirLockFile(dir)
		}
		return fmt.Errorf("control listener: %w", err)
	}
	cl.OnStop = func() error {
		s.cfg.Logger.Info("control: stop requested")
		// Parity note (checkpoint-fpi bundle D-4): upstream performs exactly
		// ONE shutdown checkpoint inside ShutdownXLOG
		// (xlog.c:6640–6680, IS_SHUTDOWN|IMMEDIATE). The former extra
		// CheckpointNow here produced two records per graceful stop and is
		// gone; Close's CheckpointShutdown remains the single final
		// checkpoint and stamps pg_control State = DB_SHUTDOWNED
		// synchronously before process exit (M0110-0004 / RW-002), so
		// `goopg stop` durability is unchanged.
		// Set the graceful deadline before cancelling so Run()
		// bounds its connWG.Wait(). A zero ShutdownDeadline
		// (backward-compat for embedded/test servers) means
		// "wait forever" — the prior behaviour.
		s.shutdownDeadline = s.cfg.ShutdownDeadline
		runCancel()
		return nil
	}
	cl.OnStopImmediate = func() error {
		s.StopImmediate("control: immediate stop requested")
		return nil
	}
	// The postmaster's PM status as canAcceptConnections sees it: a
	// standby is "starting" until hot standby begins (PM_RECOVERY →
	// PM_HOT_STANDBY at consistency, "database system is ready to accept
	// read-only connections"), "standby" with hot_standby = off. M0149-0021a.
	cl.PMStatus = func() string {
		if s.cfg.IsStandby != nil && s.cfg.IsStandby() {
			if s.cfg.HotStandbyDisabled {
				return "standby"
			}
			if s.cfg.HotStandbyConsistent != nil && !s.cfg.HotStandbyConsistent() {
				return "starting"
			}
		}
		return "ready"
	}
	// Keep postmaster.pid's status line current, as PostgreSQL's
	// AddToDataDirLockFile(LOCK_FILE_LINE_PM_STATUS, …) does on every PM
	// state change: pg_ctl start -w waits for "ready" (or "standby") in the
	// file, not on the control socket. M0095-0004b1.
	s.lockFileDone = make(chan struct{})
	go func(pf control.PIDFile, status func() string) {
		defer close(s.lockFileDone)
		write := func(st string) error {
			pf.Status = st
			return control.UpdateDataDirLockFile(dir, pf)
		}
		last, checked := "", time.Now()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			if st := status(); st != last {
				if write(st) == nil {
					last = st
				}
			}
			// ServerLoop: once a minute, see that the lock file still names
			// this server. One whose directory another server took over must
			// stop, and write nothing more into it.
			if time.Since(checked) >= s.cfg.LockFileRecheck {
				checked = time.Now()
				ok, err := control.RecheckDataDirLockFile(dir)
				if err != nil {
					s.cfg.Logger.Error(err.Error())
				}
				if !ok {
					s.StopImmediate("performing immediate shutdown because data directory lock file is invalid")
					return
				}
			}
			select {
			case <-runCtx.Done():
				_ = write("stopping") // PM_STATUS_STOPPING
				return
			case <-tick.C:
			}
		}
	}(clog, cl.PMStatus)
	cl.OnReload = func() error {
		s.cfg.Logger.Info("control: reload requested")
		s.reloadConfig()
		return nil
	}
	cl.OnCheckpoint = func() error {
		if s.cfg.Checkpointer == nil {
			s.cfg.Logger.Info("control: checkpoint requested but no checkpointer configured")
			return errors.New("checkpoint not configured (server has no WAL writer)")
		}
		s.cfg.Logger.Info("control: checkpoint requested")
		return s.cfg.Checkpointer.CheckpointNow()
	}
	if s.cfg.Promote != nil {
		cl.OnPromote = func() error {
			s.cfg.Logger.Info("control: promote requested")
			return s.cfg.Promote()
		}
	}
	s.controlListener = cl
	s.controlPath = socketPath
	go func() {
		if err := cl.Serve(); err != nil {
			s.cfg.Logger.Debug("control listener serve returned", "err", err)
		}
	}()
	// A bare `kill -HUP <pid>` is upstream's other reload trigger
	// besides `pg_ctl reload` (which itself just sends SIGHUP to the
	// postmaster) — wire it to the same reloadConfig path as the
	// control-socket RELOAD command above so both routes agree.
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	go func() {
		defer signal.Stop(hupCh)
		for {
			select {
			case <-runCtx.Done():
				return
			case <-hupCh:
				s.cfg.Logger.Info("SIGHUP received, reloading configuration")
				s.reloadConfig()
			}
		}
	}()
	return nil
}

// StopImmediate is the postmaster's immediate shutdown (SIGQUIT,
// pg_ctl stop -m immediate; `goopg stop -mode immediate` over the control
// socket): it deliberately skips BOTH the OnStop CheckpointNow AND (via the
// runtime flag OnStopImmediate sets) the final Runtime.Close shutdown
// checkpoint, so pg_control's State stays as the running server left it.
// The cluster then looks unclean to pg_resetwal/pg_rewind/pg_controldata
// and is recovered via WAL replay on the next start. (M0110-0004 / RW-002
// b; SIGQUIT wiring M0122-0013.)
func (s *Server) StopImmediate(reason string) {
	s.cfg.Logger.Info(reason)
	if s.cfg.OnStopImmediate != nil {
		if err := s.cfg.OnStopImmediate(); err != nil {
			s.cfg.Logger.Warn("immediate-stop hook failed", "err", err)
		}
	}
	s.shutdownDeadline = 0
	s.immediateStopping.Store(true)
	s.walsndHardCancel()
	if cancel := s.runCancel.Load(); cancel != nil {
		(*cancel)()
	}
}

// writeQuickdie is quickdie's message for an immediate-mode stop
// (postgres.c, PMQUIT_FOR_STOP): a WARNING_CLIENT_ONLY notice — not an
// ErrorResponse — with SQLSTATE 57P01, after which the backend exits and the
// connection simply closes. The statement in progress gets no error of its
// own.
func (s *Server) writeQuickdie(w *libpq.FrameWriter) {
	_ = w.WriteNoticeResponse([]libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "WARNING"},
		{Code: libpq.FieldSeverityNonLocal, Value: "WARNING"},
		{Code: libpq.FieldSQLState, Value: string(errcodes.AdminShutdown)},
		{Code: libpq.FieldMessage, Value: "terminating connection due to immediate shutdown command"},
	})
	_ = w.Flush()
}

// shuttingDown reports whether Run's context is cancelled — a fast or
// immediate stop is under way.
func (s *Server) shuttingDown() bool {
	p := s.runCtx.Load()
	return p != nil && (*p).Err() != nil
}

// shutdownEndsStatement reports a statement a server stop cut short the way
// the backend's interrupt handling does, in place of the statement's own
// error:
//   - an immediate stop: quickdie's notice (writeQuickdie);
//   - a fast stop: the statement's cancellation becomes die()'s FATAL 57P01
//     "terminating connection due to administrator command" —
//     ProcessInterrupts checks ProcDiePending before QueryCancelPending, so
//     the client never sees "canceling statement due to user request";
//   - pg_terminate_backend: the same.
//
// It returns errShutdownSent when it wrote the message (the caller closes
// the connection without writing anything else), nil otherwise.
func (s *Server) shutdownEndsStatement(w *libpq.FrameWriter, code errcodes.Code) error {
	if s.immediateStopping.Load() {
		s.writeQuickdie(w)
		return errShutdownSent
	}
	if code == errcodes.QueryCanceled && s.shuttingDown() {
		s.writeFatal(w, errcodes.AdminShutdown, "terminating connection due to administrator command")
		return errShutdownSent
	}
	if code == errcodes.QueryCanceled && w.Terminated != nil && w.Terminated() {
		return errShutdownSent
	}
	return nil
}

// reloadConfig re-parses cfg.ConfigPath (if set) and re-applies its
// entries to cfg.Registry, logging a summary of what changed and any
// entries that could not be applied. Invoked by the control-socket
// RELOAD command (`goopg reload`) and by SIGHUP — the same two
// triggers upstream `pg_ctl reload` and `kill -HUP <postmaster-pid>`
// offer. A malformed or missing file never crashes the server; it
// only fails to update the running configuration, matching
// ProcessConfigFile's "log and keep the old values" behaviour.
func (s *Server) reloadConfig() {
	if s.cfg.ConfigPath == "" && s.cfg.DataDir == "" {
		s.cfg.Logger.Info("control: reload requested but no config file was loaded at startup, nothing to do")
		return
	}
	registry := s.cfg.Registry
	if registry == nil {
		s.cfg.Logger.Warn("control: reload requested but no GUC registry is configured")
		return
	}
	// postgresql.auto.conf after postgresql.conf, as at boot: ALTER SYSTEM's
	// values win, and one it RESET is absent here, so ApplyReloadEntries
	// reverts it to its default. The startup-phase reload in goopg start
	// reads the same entries.
	entries, err := misc.ReloadConfigEntries(s.cfg.ConfigPath, s.cfg.DataDir)
	if err != nil {
		s.cfg.Logger.Error("control: reload failed to parse config file", "path", s.cfg.ConfigPath, "err", err)
		return
	}
	result := registry.ApplyReloadEntries(entries)
	for _, w := range result.Warnings {
		s.cfg.Logger.Warn("control: reload", "issue", w)
	}
	s.cfg.Logger.Info("control: reload complete", "path", s.cfg.ConfigPath, "changed", result.Changed, "warnings", len(result.Warnings))
	if s.cfg.ApplyCheckpointGUCs != nil {
		s.cfg.ApplyCheckpointGUCs()
	}
	// summarize_wal is PGC_SIGHUP: the summarizer starts or stops with it.
	if s.cfg.WalSummarizer != nil {
		s.cfg.WalSummarizer.Reconcile(nil, s.summarizeWALEnabled())
	}
}

// walSummarizerStatus is pg_get_wal_summarizer_state's view of the running
// summarizer. goopg runs it as a goroutine of the server process, so the pid
// it reports is the server's.
func (s *Server) walSummarizerStatus() executor.WalSummarizerStatus {
	st := s.cfg.WalSummarizer.State()
	out := executor.WalSummarizerStatus{
		Initialized:   st.Initialized,
		Running:       st.Running,
		TLI:           st.SummarizedTLI,
		SummarizedLSN: st.SummarizedLSN,
		PendingLSN:    st.PendingLSN,
		PID:           os.Getpid(),
	}
	out.WALReads, out.WALReadBytes = s.cfg.WalSummarizer.WALReads()
	return out
}

// summarizeWALEnabled reads summarize_wal from the server registry.
func (s *Server) summarizeWALEnabled() bool {
	if s.cfg.Registry == nil {
		return false
	}
	v, ok := s.cfg.Registry.Get("summarize_wal")
	return ok && v.Display() == "on"
}

// maxLogicalReplicationWorkers: with none, PostgreSQL starts no launcher
// (ApplyLauncherRegister).
func (s *Server) maxLogicalReplicationWorkers() int {
	if s.cfg.Registry != nil {
		if v, ok := s.cfg.Registry.Get("max_logical_replication_workers"); ok {
			if n, err := strconv.Atoi(v.Value); err == nil {
				return n
			}
		}
	}
	return 4
}

func (s *Server) stopControlPlane() {
	if s.controlListener != nil {
		_ = s.controlListener.Close()
		s.controlListener = nil
	}
	if s.lockFileDone != nil {
		// The goroutine that writes the status line must be gone before the
		// file is removed.
		(*s.runCancel.Load())()
		<-s.lockFileDone
	}
	if s.ownLockFile {
		_ = control.RemoveDataDirLockFile(s.cfg.DataDir)
	}
}

// openListeners is the listener half of PostmasterMain: the TCP socket
// (unless listen_addresses is empty) and one Unix-domain socket per
// unix_socket_directories entry. A directory that fails is logged and
// skipped, as PG does ("could not create Unix-domain socket in directory");
// with no socket at all the start fails ("no socket created for
// listening"). With a single TCP listener the listener is returned as is.
func (s *Server) openListeners() (net.Listener, error) {
	var tcp net.Listener
	if !s.cfg.NoTCP {
		ln, err := net.Listen("tcp", s.cfg.Address)
		if err != nil {
			return nil, fmt.Errorf("listen %s: %w", s.cfg.Address, err)
		}
		tcp = ln
	}
	if len(s.cfg.UnixSocketDirs) == 0 {
		if tcp == nil {
			return nil, errors.New("no socket created for listening")
		}
		return tcp, nil
	}
	port := 5432
	if _, p, err := net.SplitHostPort(s.cfg.Address); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			port = n
		}
	}
	if tcp != nil {
		if a, ok := tcp.Addr().(*net.TCPAddr); ok {
			port = a.Port
		}
	}
	perm := s.cfg.UnixSocketPermissions
	if perm == 0 {
		perm = 0o777
	}
	lns := []net.Listener{}
	if tcp != nil {
		lns = append(lns, tcp)
	}
	started := time.Now()
	for _, dir := range s.cfg.UnixSocketDirs {
		u, err := openUnixSocket(dir, port, perm, s.cfg.UnixSocketGroup, s.cfg.DataDir, started)
		if err != nil {
			var lockErr *lockFileExistsError
			if errors.As(err, &lockErr) {
				for _, l := range lns {
					_ = l.Close()
				}
				return nil, err
			}
			s.cfg.Logger.Warn("could not create Unix-domain socket in directory \""+dir+"\"", "err", err)
			continue
		}
		if len(s.unixSocketDirs) == 0 {
			s.unixSocketDirs = append(s.unixSocketDirs, dir)
		}
		lns = append(lns, u)
		s.cfg.Logger.Info("listening on Unix socket \"" + unixSocketName(dir, port) + "\"")
	}
	if len(lns) == 0 {
		return nil, errors.New("no socket created for listening")
	}
	var addr net.Addr = &net.TCPAddr{Port: port}
	if tcp != nil {
		addr = tcp.Addr()
	}
	return newMultiListener(addr, lns...), nil
}

func (s *Server) acceptLoop(ctx context.Context, ln net.Listener) error {
	tcpLn, hasDeadline := ln.(*net.TCPListener)
	for {
		if ctx.Err() != nil {
			return nil
		}
		if hasDeadline {
			_ = tcpLn.SetDeadline(time.Now().Add(s.cfg.AcceptDeadline))
		}
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept: %w", err)
		}
		s.connWG.Add(1)
		tr := &connTrack{s: s}
		go func() {
			defer tr.done()
			s.serveConn(context.WithValue(ctx, connTrackKey{}, tr), conn)
		}()
	}
}

// connTrack moves a connection from connWG to walsndConnWG once its
// startup packet makes it a walsender. It rides on serveConn's context.
type connTrack struct {
	s         *Server
	once      sync.Once
	walsender atomic.Bool
}

type connTrackKey struct{}

// becomeWalsender is a no-op on a nil tracker (a test calling serveConn
// directly).
func (t *connTrack) becomeWalsender() {
	if t == nil {
		return
	}
	t.once.Do(func() {
		t.s.walsndConnWG.Add(1)
		t.walsender.Store(true)
		t.s.connWG.Done()
	})
}

func (t *connTrack) done() {
	if t.walsender.Load() {
		t.s.walsndConnWG.Done()
		return
	}
	t.once.Do(func() { t.s.connWG.Done() })
}

// finishWalsenders is the walsender half of a shutdown: after the regular
// backends have gone, let the logical walsenders finish, write the shutdown
// checkpoint (unless this is an immediate stop), let the physical walsenders
// send it and confirm (WalSndDone), then close their connections.
func (s *Server) finishWalsenders() {
	if !s.immediateStopping.Load() {
		if s.cfg.BeforeShutdownCheckpoint != nil {
			s.cfg.BeforeShutdownCheckpoint()
		}
		close(s.logicalStopping)
		if s.replHandler != nil {
			s.replHandler.WaitLogicalStreams(s.walsndHardCtx.Done())
		}
	}
	if !s.immediateStopping.Load() && s.cfg.ShutdownCheckpoint != nil {
		s.cfg.ShutdownCheckpoint()
	}
	s.walsndStopOnce.Do(func() { close(s.walsndStopping) })
	if s.replHandler != nil && !s.immediateStopping.Load() {
		s.replHandler.WaitStreams(30 * time.Second)
	}
	s.walsndHardCancel()
	done := make(chan struct{})
	go func() {
		s.walsndConnWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.cfg.Logger.Warn("walsender connections still open after shutdown")
	}
}

func (s *Server) serveConn(ctx context.Context, raw net.Conn) {
	pid := s.nextPID.Add(1)
	logger := s.cfg.Logger.With(
		"remote", raw.RemoteAddr().String(),
		"pid", pid,
	)
	// M0058-0005: enable TCP keepalive with a 30-second probe so a
	// half-closed peer (client crash, network partition) is detected
	// within ~3 minutes instead of the OS default (~2 hours). Once
	// the OS marks the conn dead, the next Read or Write surfaces an
	// error to the goroutine, which then propagates to the executor
	// loop's ctx.Err() checks and unwinds the query.
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(30 * time.Second)
	}
	// Catch any unrecovered panic so every backend exit is logged at ERROR
	// rather than crashing the process without a log entry. This is a
	// defensive observability wrapper — no panics are expected in normal
	// operation. The connection is always closed and the entry unregistered.
	var exitErr any
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 65536)
			n := runtime.Stack(buf, false)
			logger.Error("backend goroutine panic", "panic", r, "stack", string(buf[:n]))
			exitErr = r
		}
		_ = raw.Close()
		if exitErr != nil {
			logger.Info("connection closed", "reason", "panic")
		} else {
			logger.Info("connection closed")
		}
	}()

	// connCtx does not inherit the server's cancellation directly: the
	// watcher below forwards it, except for a walsender, which stays up
	// until finishWalsenders releases it.
	connCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	// Cancel the connection context when the parent ctx is cancelled. Closing
	// the conn nudges the goroutine out of any blocking read.
	stopWatcher := make(chan struct{})
	defer close(stopWatcher)
	tr, _ := ctx.Value(connTrackKey{}).(*connTrack)
	go func() {
		select {
		case <-ctx.Done():
			// A walsender outlives the server's shutdown request: it ends
			// once it has sent the shutdown checkpoint (finishWalsenders).
			if tr != nil && tr.walsender.Load() {
				select {
				case <-s.walsndHardCtx.Done():
				case <-stopWatcher:
					return
				}
			}
			cancel()
			_ = raw.SetDeadline(time.Now().Add(50 * time.Millisecond))
		case <-connCtx.Done():
			_ = raw.SetDeadline(time.Now().Add(50 * time.Millisecond))
		case <-stopWatcher:
		}
	}()

	// Bound the handshake.
	_ = raw.SetDeadline(time.Now().Add(s.cfg.HandshakeTimeout))

	var r *libpq.FrameReader
	if s.cfg.MaxQueryPayloadBytes > 0 {
		r = libpq.NewFrameReaderWithLimit(raw, s.cfg.MaxQueryPayloadBytes)
	} else {
		r = libpq.NewFrameReader(raw)
	}
	w := libpq.NewFrameWriter(raw)

	params, err := s.handleStartup(r, w)
	if err != nil {
		logger.Info("startup failed", "err", err)
		return
	}
	// canAcceptConnections (postmaster.c) → CAC_NOTHOTSTANDBY: a standby
	// with hot_standby = off accepts no connection while in recovery; the
	// refusal comes after the startup packet and before authentication
	// (backend_startup.c), so a cancel request still works.
	if s.cfg.HotStandbyDisabled && s.cfg.IsStandby != nil && s.cfg.IsStandby() {
		s.writeFatalDetail(w, errcodes.CannotConnectNow,
			"the database system is not accepting connections", "Hot standby mode is disabled.")
		logger.Info("connection refused: hot standby mode is disabled")
		return
	}
	// Hot standby is on but the startup process has not yet reached a
	// consistent state: the postmaster is still in PM_RECOVERY, not
	// PM_HOT_STANDBY, so canAcceptConnections again returns
	// CAC_NOTHOTSTANDBY, reported with the consistency detail.
	if s.cfg.HotStandbyConsistent != nil && s.cfg.IsStandby != nil && s.cfg.IsStandby() && !s.cfg.HotStandbyConsistent() {
		s.writeFatalDetail(w, errcodes.CannotConnectNow,
			"the database system is not yet accepting connections", "Consistent recovery state has not been yet reached.")
		logger.Info("connection refused: consistent recovery state not yet reached")
		return
	}
	// Clear the handshake deadline; idle-timeout policy is a separate concern.
	_ = raw.SetDeadline(time.Time{})

	user := params["user"]
	app := params["application_name"]
	// PostgreSQL streaming replication: the standby's libpq client
	// passes `replication=true` (or `database`, `1`) in the
	// StartupMessage parameter bag to request a replication-mode
	// connection. We tag the per-conn ctx so runPostStartupLoop can
	// route IDENTIFY_SYSTEM / START_REPLICATION etc. through the
	// walsender path instead of the regular SQL dispatcher. See
	// docs/design/0005-0001-streaming-replication-architecture.md.
	isReplication, replValid := isReplicationStartupParam(params["replication"])
	if !replValid {
		// PG parses this parameter with parse_bool and FATALs on anything it
		// does not understand (backend_startup.c:765). goopg used to treat
		// EVERY value outside {"", 0, false, FALSE, False} as "replication
		// requested", so `replication=off` / `no` silently took the walsender
		// route and `replication=bogus` connected instead of being rejected.
		// (review/260831-2 CP-5)
		s.writeFatalHint(w, errcodes.InvalidParameterValue,
			fmt.Sprintf("invalid value for parameter %q: %q", "replication", params["replication"]),
			`Valid values are: "false", 0, "true", 1, "database".`)
		logger.Info("startup failed", "err", "invalid replication parameter")
		return
	}
	if isReplication {
		logger = logger.With("replication", true)
		tr.becomeWalsender()
	}
	logger = logger.With("user", user, "application_name", app)

	scramKeys, ok := s.checkAuth(raw, r, w, params, logger)
	if !ok {
		return
	}

	// M0110-0003 (AC-002 gap #7b): reject a connection whose role does not exist,
	// mirroring PG's InitializeSessionUserId FATAL 28000 `role "%s" does not
	// exist` (utils/init/miscinit.c). The catalog's roles together with any UserStore
	// (pg_auth) account form the runtime authority for which roles exist. The
	// trust auth method never consults either store, so without this an unknown
	// role would connect and the backend would exit 0 — pg_amcheck's
	// `--username no_such_user` probe expects the connection to fail. The
	// password/SCRAM paths already reject unknown users inside checkAuth; this
	// closes the trust-auth hole and matches PG, which checks the role after
	// authentication regardless of method. Gated on a real catalog registry
	// (exactly like the database check below) so bare wire-protocol unit tests,
	// which connect as arbitrary trust-auth users against a catalog-less Server,
	// keep their prior behaviour.
	if user != "" && !isReplication {
		if _, isRegistry := s.cfg.Catalog.(databaseRegistry); isRegistry {
			known := false
			if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok {
				known = im.HasRole(user)
			}
			if !known && s.cfg.UserStore != nil {
				if _, ok := s.cfg.UserStore.Lookup(user); ok {
					known = true
				}
			}
			if !known {
				s.writeFatal(w, errcodes.InvalidAuthorizationSpecification,
					fmt.Sprintf("role %q does not exist", user))
				logger.Info("connection rejected: unknown role", "role", user)
				return
			}
		}
	}

	// M0110-0003 (AC-002 gap #3): reject a connection to a database that does
	// not exist, mirroring PG's InitPostgres post-authentication 3D000
	// `database "%s" does not exist`. goopg's in-memory database registry is the
	// runtime source of truth (the on-disk pg_database is initdb-only). Skip for
	// replication connections — a physical walsender binds no database, matching
	// PG. Guarded for nil / non-registry catalogs exactly like
	// tryHandleDatabaseDDL so embedded/test catalogs keep their prior behaviour.
	if db := params["database"]; db != "" && !isReplication {
		if reg, ok := s.cfg.Catalog.(databaseRegistry); ok && !reg.HasDatabase(db) {
			s.writeFatal(w, errcodes.InvalidCatalogName,
				fmt.Sprintf("database %q does not exist", db))
			logger.Info("connection rejected: unknown database", "database", db)
			return
		}

		// M0119-0006 (bs residual): reject a connection to a database whose
		// pg_database.datallowconn is false, mirroring PG's InitPostgres FATAL
		// 55000 "database %q is not currently accepting connections"
		// (postinit.c:361-365).
		//
		// goopg's catalog already REPORTED datallowconn = false for template0 —
		// pg_amcheck's `--all` filter reads it and correctly skips the database
		// — but nothing enforced it at connect time, so `psql -d template0`
		// succeeded. That is what let a CREATE EXTENSION land in template0,
		// where it would be copied into every future CREATE DATABASE that uses
		// it as a template: the pristine-template invariant the flag exists to
		// protect.
		//
		// Ordered AFTER the existence check and BEFORE the datconnlimit one,
		// matching InitPostgres, so a name that is both absent and unconnectable
		// still reports "does not exist".
		if reg, ok := s.cfg.Catalog.(databaseAllowConnRegistry); ok && !reg.DatabaseAllowsConnections(db) {
			s.writeFatal(w, errcodes.ObjectNotInPrerequisiteState,
				fmt.Sprintf("database %q is not currently accepting connections", db))
			logger.Info("connection rejected: database does not accept connections", "database", db)
			return
		}

		// M0119-0006 (AC-002 residual #1): reject a connection to a database
		// marked `datconnlimit = -2` (left partway through DROP DATABASE),
		// mirroring PG's InitPostgres FATAL 55000 "cannot connect to invalid
		// database" (postinit.c). Only the -2 sentinel is enforced here —
		// positive datconnlimit throttling needs a live per-database
		// connection counter and is a separate, untested-here feature (see
		// the matching deferral ledger row).
		if reg, ok := s.cfg.Catalog.(databaseConnLimitRegistry); ok && reg.DatabaseConnLimit(db) == catalog.DatconnlimitInvalidDB {
			s.writeFatal(w, errcodes.ObjectNotInPrerequisiteState,
				fmt.Sprintf("cannot connect to invalid database %q", db))
			logger.Info("connection rejected: invalid database", "database", db)
			return
		}
	}

	logger.Info("connection established")

	// M0107-0001: session-level memory context. Acquired here and released
	// on connection teardown; stmt-level children are managed in dispatch.go.
	sessCtx := mmgr.Acquire(nil, mmgr.KindSession)
	defer sessCtx.Release()

	// Register backend in the pg_stat_activity registry.
	// M0107-0005: compute procNum here so the client-I/O hot-path closures
	// can call WaitEventStart(procNum, ...) atomically instead of acquiring
	// the old Registry.mu on every wire frame.
	pidStr := activity.PID(pid)
	// Connection-lifetime proc slot (replaces the historical pid-modulo
	// assignment that WRAPPED past ConnSlotCount cumulative connections
	// and clobbered live sessions' slots — see mvcc.AcquireConnSlot).
	var procNum int32
	if s.cfg.TxnMgr != nil {
		var slotErr error
		procNum, slotErr = s.cfg.TxnMgr.AcquireConnSlot()
		if slotErr != nil {
			s.cfg.Logger.Warn("connection rejected: proc slots exhausted", "err", slotErr)
			s.writeFatal(w, errcodes.TooManyConnections, "sorry, too many clients already")
			return
		}
		defer s.cfg.TxnMgr.ReleaseConnSlot(procNum)
	} else {
		// Manager-less unit harnesses: the historical modulo assignment is
		// safe there (single short-lived connections, no churn).
		procNum = int32((pid - 1) % uint32(transam.ConnSlotCount))
	}
	reg := s.cfg.Activity
	if reg != nil {
		clientAddr, clientPort := "", "-1" // of a Unix socket
		if taddr, ok := raw.RemoteAddr().(*net.TCPAddr); ok {
			clientAddr = taddr.IP.String()
			clientPort = fmt.Sprintf("%d", taddr.Port)
		}
		serverAddr, serverPort := "", ""
		if taddr, ok := raw.LocalAddr().(*net.TCPAddr); ok {
			serverAddr, serverPort = taddr.IP.String(), strconv.Itoa(taddr.Port)
		}
		// RegisterAt (not Register): procNum here is the SAME TxnMgr conn-slot
		// value used below for WaitEventStart/UpdateState/PIDForProcNum on this
		// connection's hot path. Register's own PID-hash slot is an independent
		// index space — using it here would make every later per-statement
		// UpdateState call land on the wrong slot, freezing pg_stat_activity's
		// state/query columns at their initial Register-time values for the
		// backend's entire lifetime (found via the partition-drop-index-locking
		// isolation spec: s.query always blank, s.state always "active").
		// A replication connection is a walsender from its startup packet on
		// (am_walsender, B_WAL_SENDER), and a physical one (replication=true)
		// is connected to no database, so its datname is NULL; a logical one
		// (replication=database) has its database. M0149-0078c.
		backendType, datName := "client_backend", params["database"]
		if isReplication {
			backendType = "walsender"
			if params["replication"] != "database" {
				datName = ""
			}
		}
		reg.RegisterAt(procNum, &activity.Backend{
			PID:             pidStr,
			DatName:         datName,
			UserName:        user,
			ApplicationName: app,
			ClientAddr:      clientAddr,
			ClientPort:      clientPort,
			ServerAddr:      serverAddr,
			ServerPort:      serverPort,
			BackendStart:    time.Now().UTC().Format(time.RFC3339Nano),
			State:           "active",
			BackendType:     backendType,
		})
		// Register this goroutine so pool / AIO / spill wait-event hooks
		// can find the correct procNum via activity.LookupCurrentGoroutine.
		// Hot-path client-I/O closures (below) capture procNum directly
		// and do not touch the goroutine map.
		activity.SetCurrentGoroutine(reg, procNum)
		// Stamp the same procNum as a goroutine-local id so the WAL insert
		// path (wal.state.stripeNum) can pick this backend's stripe with a
		// cheap label read instead of runtime.Stack (analysis/perf-optimize2,
		// fix-01). Inherited by any helper goroutines this backend spawns.
		gls.SetBackendID(procNum)
	}
	defer func() {
		if reg != nil {
			activity.ClearCurrentGoroutine()
			reg.Unregister(pidStr)
		}
	}()

	// M0119-0006 (AC-002 residual #2): reject a non-superuser connection once
	// the database's live connection count exceeds a positive `datconnlimit`,
	// mirroring PG's InitPostgres/CheckMyDatabase FATAL 53300 "too many
	// connections for database" (postinit.c). Placed after reg.Register above
	// so CountByDatName's scan already includes this connection's own slot,
	// matching CountDBConnections' self-inclusive count (postinit.c's own
	// comment: "we create our PGPROC before checking for other PGPROCs").
	// Superuser connections are still counted (matching CountDBConnections
	// having no role filter) but skip the reject check itself, exactly like
	// upstream's `!am_superuser` gate.
	if db := params["database"]; db != "" && !isReplication && reg != nil {
		if limReg, ok := s.cfg.Catalog.(databaseConnLimitRegistry); ok {
			if limit := limReg.DatabaseConnLimit(db); limit >= 0 && !s.roleIsSuperuser(user) {
				if count := reg.CountByDatName(db); count > limit {
					s.writeFatal(w, errcodes.TooManyConnections,
						fmt.Sprintf("too many connections for database %q", db))
					logger.Info("connection rejected: too many connections",
						"database", db, "limit", limit, "count", count)
					return
				}
			}
		}
	}

	// Wire client-I/O wait-event hooks on the frame reader/writer.
	// M0107-0005: capture reg + procNum (int32); WaitEventStart/End are
	// now O(1) atomic stores with no global mutex (vs Registry.mu.Lock
	// which accounted for ~53% of all mutex delay at c=100 SO).
	r.OnBeforeRead = func() {
		if reg != nil {
			reg.WaitEventStart(procNum, activity.WaitTypeClient, activity.WaitClientRead)
		}
	}
	r.OnAfterRead = func() {
		if reg != nil {
			reg.WaitEventEnd(procNum)
		}
	}
	w.OnBeforeWrite = func() {
		if reg != nil {
			reg.WaitEventStart(procNum, activity.WaitTypeClient, activity.WaitClientWrite)
		}
	}
	w.OnAfterWrite = func() {
		if reg != nil {
			reg.WaitEventEnd(procNum)
		}
	}

	sess := misc.NewSessionRegistry(s.cfg.Registry)
	// Seed this backend's effective track_io_timing flag from the
	// boot-time GUC default (postgresql.conf / registry bootval); the
	// OnChange hook registered in New() keeps it live thereafter on
	// `SET track_io_timing`. M0122-0003 runtime-SET follow-up.
	if reg != nil {
		if _, eff, ok := sess.Get("track_io_timing"); ok {
			reg.UpdateTrackIOTiming(procNum, eff == "on")
		}
		// Seed this backend's effective backend_flush_after threshold from
		// the boot-time GUC default; the OnChange hook registered in New()
		// keeps it live thereafter on `SET backend_flush_after` (M0122-0003
		// writeback follow-up).
		if _, eff, ok := sess.Get("backend_flush_after"); ok {
			if n, err := strconv.Atoi(eff); err == nil {
				reg.UpdateBackendFlushAfter(procNum, int32(n))
			}
		}
	}
	// Echo StartupMessage values for variables clients commonly send.
	// Failures are not fatal — clients send a wide variety of values
	// and we want to keep the connection going.
	// application_name goes through setStartup below with the other startup
	// keys: the connection's value (PGC_S_CLIENT) is what RESET restores, and
	// it outranks ALTER ROLE / DATABASE ... SET. M0150-0092.
	if user != "" {
		// session_authorization is FlagReport; use a layer-write so the
		// effective value matches.
		_ = sess.Set("session_authorization", user, false)
	}
	// is_superuser is FlagReport (GUC_REPORT upstream): libpq captures it
	// from the startup ParameterStatus block and pg_dump's is_superuser()
	// (pg_dump.c) reads that captured value verbatim rather than issuing a
	// live SHOW — it never re-queries after connecting, so this one-time
	// startup value is what getSubscriptions()'s superuser gate actually
	// sees. Before this fix the GUC's BootVal ("off") was never overridden
	// per-connection, so pg_dump treated every connection — including the
	// bootstrap "postgres" superuser — as unprivileged and silently skipped
	// dumping ALL subscriptions (DU-002 slice 423).
	if s.roleIsSuperuser(user) {
		_ = sess.SetInternal("is_superuser", "on")
	}
	// in_hot_standby (GUC_REPORT): on while the server is a hot standby,
	// which is what libpq's target_session_attrs reads from the startup
	// ParameterStatus block to tell a standby from a primary. M0149-0077b.
	if s.cfg.IsStandby != nil && s.cfg.IsStandby() {
		_ = sess.SetInternal("in_hot_standby", "on")
	}

	// Apply generic startup-packet GUC settings. These values are the
	// session-start values (PG's PGC_S_CLIENT source) and become the per-session
	// RESET target — use SetStartup, not Set, so a later RESET restores the
	// startup-packet value rather than the compiled default (design
	// 0134-0075-guc-reset-session-start-value). PostgreSQL's
	// ProcessStartupPacket (backend_startup.c ~line 770-790) treats every
	// startup-packet key other than user/database/options/replication/_pq_.*
	// as a GUC name=value pair (port->guc_options), and separately parses the
	// "options" key's PGOPTIONS-style `-c name=value` tokens the same way.
	// This is the actual wire-level mechanism behind PGDATESTYLE/PGTZ/
	// PGOPTIONS (libpq's fe-connect.c EnvironmentOptions table folds
	// PGDATESTYLE/PGTZ into plain "datestyle"/"timezone" startup keys) and
	// libpq connstrings like `options=-c search_path=foo`. goopg previously
	// only echoed application_name/session_authorization/is_superuser from
	// the startup packet and silently dropped every other key, so none of
	// the above ever reached the backend's runtime GUC state.
	//
	// The login role needs SET privilege on a superuser-only parameter, and
	// without it PG refuses the connection. The hook must be installed
	// first, because an uninstalled one allows everything;
	// runPostStartupLoop replaces it with one that follows SET ROLE. Other
	// errors are still ignored, where PG's are FATAL too (ledgered).
	// M0149-0080g.
	// ALTER DATABASE / ROLE ... SET values (pg_db_role_setting) are the
	// session's starting values below the startup packet's. M0122-0008a.
	s.applyDbRoleSettings(sess, params["database"], user)
	sess.SetPrivilegeHook(
		func() string { return s.nonSuperuserName(user) },
		func(role, name string) bool { return executor.ParameterSetAllowed(s.cfg.Catalog, role, name) })
	setStartup := func(name, val string) bool {
		var verr *misc.ValidationError
		if err := sess.SetStartup(name, val); errors.As(err, &verr) && verr.SQLState() == string(errcodes.InsufficientPrivilege) {
			logger.Error("FATAL: " + verr.Msg)
			s.writeFatal(w, errcodes.InsufficientPrivilege, verr.Msg)
			return false
		}
		return true
	}
	for name, val := range parsePGOptions(params["options"]) {
		if !setStartup(name, val) {
			return
		}
	}
	for name, val := range params {
		switch name {
		case "user", "database", "replication", "options":
			continue
		}
		if strings.HasPrefix(name, "_pq_.") {
			continue
		}
		if !setStartup(name, val) {
			return
		}
	}
	if !s.preloadSessionModules(w, sess, logger) {
		return
	}

	// Now wire the per-session ParameterStatus emitter so subsequent
	// SET application_name = 'X' (etc.) auto-emits.
	sess.SetReportableHook(func(name, value string) {
		if err := w.WriteParameterStatus(name, value); err != nil {
			logger.Debug("ParameterStatus write failed", "name", name, "err", err)
			return
		}
		_ = w.Flush()
	})

	// Store the backend PID in the session so dispatch paths can
	// update pg_stat_activity state.
	_ = sess.Set("goopg.backend_pid", pidStr, false)

	// Generate and register cancel credentials for this connection.
	secret, err := newSecretKey()
	if err != nil {
		logger.Info("secret key generation failed", "err", err)
		return
	}
	cancelEntry := s.cancelReg.register(pid, secret)
	defer func() {
		_ = raw.Close() // before a waiting pg_terminate_backend sees it gone
		s.cancelReg.unregister(pid)
	}()
	// Wire the connection-termination function so a peer's pg_terminate_backend(pid)
	// can tear this connection down (cancelling connCtx fires the FATAL path at the
	// top of the serve loop). M0118-0009.
	cancelEntry.setTerminate(cancel)
	cancelEntry.setBackend(procNum, params["database"])

	if err := s.sendStartupReply(w, sess, pid, secret); err != nil {
		logger.Info("startup reply failed", "err", err)
		return
	}

	// replication=database (exact, as backend_startup.c compares it) makes a
	// database-bound walsender (am_db_walsender).
	replDatabase := isReplication && params["replication"] == "database"
	s.runPostStartupLoop(connCtx, cancelEntry, raw, r, w, sess, logger, isReplication, replDatabase, app, params["database"], sessCtx, pid, procNum, user, scramKeys)
}

// isReplicationStartupParam interprets the StartupMessage `replication`
// parameter the way upstream PostgreSQL does (backend_startup.c:751): the
// literal `database` enables logical replication (deferred in v0; treated as
// physical for now), anything else must parse as a boolean via parse_bool —
// so `true`/`on`/`yes`/`1` and their prefixes request replication mode and
// `false`/`off`/`no`/`0` and their prefixes do not. An unparsable value is
// NOT "no replication": ok=false, and the caller answers with PG's FATAL
// 22023 `invalid value for parameter "replication"`.
// (review/260831-2 CP-5)
// isSuperuserRoleName reports whether roleName is the bootstrap
// superuser; roleIsSuperuser also covers the SUPERUSER attribute.
func isSuperuserRoleName(roleName string) bool {
	return strings.EqualFold(strings.TrimSpace(roleName), "postgres")
}

// parsePGOptions parses a PGOPTIONS-style command-line options string (the
// startup packet's "options" key) into GUC name=value pairs. The string is
// split as postinit.c pg_split_opts does (whitespace separates options, a
// backslash makes the next character literal, so `-c x=a\ b` sets "a b"),
// then the GUC switches are read as process_postgres_switches does: `-c
// name=value` (attached or as two words) and `--name=value`, with ParseLongOption
// turning '-' into '_' in the name. M0095-0004i10.
func parsePGOptions(opts string) map[string]string {
	result := map[string]string{}
	fields := splitPGOpts(opts)
	set := func(arg string) {
		eq := strings.IndexByte(arg, '=')
		if eq <= 0 {
			return
		}
		result[strings.ReplaceAll(arg[:eq], "-", "_")] = arg[eq+1:]
	}
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch {
		case strings.HasPrefix(f, "--"):
			set(f[len("--"):])
		case strings.HasPrefix(f, "-c"):
			rest := f[len("-c"):]
			if rest == "" {
				if i+1 >= len(fields) {
					continue
				}
				i++
				rest = fields[i]
			}
			set(rest)
		}
	}
	return result
}

// splitPGOpts is postinit.c pg_split_opts: options are separated by unescaped
// whitespace, and a backslash adds the following character literally.
func splitPGOpts(opts string) []string {
	var out []string
	var b strings.Builder
	i := 0
	for i < len(opts) {
		for i < len(opts) && isPGOptSpace(opts[i]) {
			i++
		}
		if i >= len(opts) {
			break
		}
		b.Reset()
		escaped := false
		for i < len(opts) {
			c := opts[i]
			if isPGOptSpace(c) && !escaped {
				break
			}
			if !escaped && c == '\\' {
				escaped = true
			} else {
				escaped = false
				b.WriteByte(c)
			}
			i++
		}
		out = append(out, b.String())
	}
	return out
}

// isPGOptSpace is C isspace for the bytes pg_split_opts sees.
func isPGOptSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func isReplicationStartupParam(v string) (isRepl bool, ok bool) {
	if v == "" {
		return false, true
	}
	if v == "database" {
		return true, true
	}
	return parseStartupBool(v)
}

// parseStartupBool mirrors upstream parse_bool_with_len
// (postgres/src/backend/utils/adt/bool.c:37): the comparison is
// pg_strncasecmp(value, "true", len) with len the INPUT's length, so every
// non-empty prefix of true/false/yes/no/on/off is accepted case-insensitively,
// plus the digits 1 and 0. Anything else fails, and the caller turns that into
// PG's FATAL. (review/260831-2 CP-5)
func parseStartupBool(v string) (value bool, ok bool) {
	lower := strings.ToLower(v)
	for _, cand := range []struct {
		word string
		val  bool
	}{
		{"true", true}, {"false", false},
		{"yes", true}, {"no", false},
		{"on", true}, {"off", false},
		{"1", true}, {"0", false},
	} {
		if len(lower) <= len(cand.word) && lower == cand.word[:len(lower)] {
			return cand.val, true
		}
	}
	return false, false
}

// checkAuth runs the configured Policy and the corresponding wire
// exchange (Trust → AuthenticationOk; Password / MD5 → AuthRequest +
// PasswordMessage round-trip; Reject / unsupported method → FATAL
// ErrorResponse). It returns true iff the connection should proceed to
// the parameter-status block. The keys are those of a SCRAM login.
func (s *Server) checkAuth(raw net.Conn, r *libpq.FrameReader, w *libpq.FrameWriter, params map[string]string, logger *slog.Logger) (*auth.SCRAMKeys, bool) {
	req := auth.Request{
		ConnType: connTypeFor(raw),
		Remote:   remoteIP(raw),
		Database: params["database"],
		User:     params["user"],
	}
	if req.Database == "" {
		// PostgreSQL convention: when no database is provided in the
		// StartupMessage, the user name is used as the database name.
		req.Database = req.User
	}
	decision := s.cfg.Policy.Match(req)
	keys, err := auth.Exchange(decision, r, w, s.cfg.UserStore, req.User)
	switch {
	case err == nil:
		return keys, true
	case isAuthRejected(err) || isInvalidPassword(err) || isUserUnknown(err):
		logger.Info("connection rejected",
			"err", err,
			"method", decision.Method.String(),
		)
		s.writeFatal(w, errcodes.InvalidAuthorizationSpecification, err.Error())
		return nil, false
	case isAuthExchangeFailure(err) || errors.Is(err, auth.ErrUnexpectedFrame):
		// Wire-level failure or client misbehaved during the exchange.
		// The connection is already in a bad state — log and close
		// without trying to emit FATAL, matching how upstream's
		// auth.c quits on EOF during a password packet read.
		logger.Info("auth exchange failed", "err", err)
		return nil, false
	default:
		// ErrMethodUnsupported and any future errors land here.
		logger.Info("auth method not supported",
			"err", err,
			"method", decision.Method.String(),
		)
		s.writeFatal(w, errcodes.FeatureNotSupported, err.Error())
		return nil, false
	}
}

func isAuthRejected(err error) bool {
	var rej auth.ErrRejected
	return errors.As(err, &rej)
}

func isInvalidPassword(err error) bool {
	var bad auth.ErrInvalidPassword
	return errors.As(err, &bad)
}

func isUserUnknown(err error) bool {
	var unk auth.ErrUserUnknown
	return errors.As(err, &unk)
}

func isAuthExchangeFailure(err error) bool {
	var x auth.ErrAuthExchange
	return errors.As(err, &x)
}

// connTypeFor reports the auth.ConnType implied by the listener that
// accepted raw. v0 only listens on TCP; ConnLocal arrives once we add a
// Unix-socket listener (deferred). TLS tagging (ConnHostSSL) lands when
// TLS does.
func connTypeFor(raw net.Conn) auth.ConnType {
	if _, ok := raw.LocalAddr().(*net.UnixAddr); ok {
		return auth.ConnLocal
	}
	return auth.ConnHost
}

// remoteIP returns the client's IP, or nil for connections without one.
func remoteIP(raw net.Conn) net.IP {
	if tcp, ok := raw.RemoteAddr().(*net.TCPAddr); ok {
		return tcp.IP
	}
	return nil
}

// handleStartup reads startup packets, transparently rejecting SSL/GSS
// requests with 'N' and looping back to read the actual startup packet. It
// returns the parsed parameter map for a regular protocol-3.0 session, or
// an error for everything else (cancel requests, unsupported protocol
// versions, malformed packets).
func (s *Server) handleStartup(r *libpq.FrameReader, w *libpq.FrameWriter) (map[string]string, error) {
	for range 3 {
		version, payload, err := r.ReadStartupPacket()
		if err != nil {
			return nil, err
		}
		switch version {
		case libpq.NegotiateSSLCode, libpq.NegotiateGSSCode:
			if err := w.WriteRaw([]byte{'N'}); err != nil {
				return nil, fmt.Errorf("reject SSL/GSS: %w", err)
			}
			if err := w.Flush(); err != nil {
				return nil, fmt.Errorf("flush SSL/GSS rejection: %w", err)
			}
			continue
		case libpq.CancelRequestCode:
			// Dispatch cancel to the target backend and close silently.
			// The protocol spec says: after sending CancelRequest the
			// client closes the connection immediately; the server closes
			// its end silently without any reply.
			if len(payload) == 8 {
				targetPID := binary.BigEndian.Uint32(payload[0:4])
				targetSecret := binary.BigEndian.Uint32(payload[4:8])
				s.cancelReg.cancelQuery(targetPID, targetSecret)
			}
			return nil, errors.New("cancel request handled")
		}
		if version != libpq.ProtocolVersion3_0 {
			major, minor := version>>16, version&0xFFFF
			s.writeFatal(w, errcodes.FeatureNotSupported,
				fmt.Sprintf("unsupported frontend protocol %d.%d: server supports 3.0", major, minor))
			return nil, fmt.Errorf("unsupported protocol %d.%d", major, minor)
		}
		params, err := libpq.ParseStartupParameters(payload)
		if err != nil {
			s.writeFatal(w, errcodes.ProtocolViolation, "invalid startup packet")
			return nil, err
		}
		return params, nil
	}
	return nil, errors.New("too many SSL/GSS negotiation attempts")
}

// sendStartupReply emits the post-auth portion of the startup sequence:
// the ParameterStatus block (driven by the GUC registry), BackendKeyData,
// and ReadyForQuery. AuthenticationOk has already been written by
// checkAuth at this point. secret must be the same value registered in
// the cancel registry so that CancelRequest can look up the backend.
func (s *Server) sendStartupReply(w *libpq.FrameWriter, sess *misc.SessionRegistry, pid, secret uint32) error {
	for _, kv := range sess.ReportableVariables() {
		if err := w.WriteParameterStatus(kv.Name, kv.Value); err != nil {
			return err
		}
	}
	if err := w.WriteBackendKeyData(pid, secret); err != nil {
		return err
	}
	if err := w.ReadyForQuery(); err != nil {
		return err
	}
	return w.Flush()
}

// runPostStartupLoop handles every frame after ReadyForQuery. v0 routes
// simple Query messages into handleQuery; Terminate closes the connection
// cleanly; anything else is an "unsupported" ErrorResponse followed by
// another ReadyForQuery so the client can keep going.
// rollbackOpenTxnOnTeardown aborts an explicit transaction that is still open
// when the connection's dispatch loop exits. It mirrors the dispatch
// `planner.TxRollback` path (roll back the TxnMgr transaction, undo
// in-transaction enum DDL, clear per-connection state). The critical effect is `TxnMgr.Rollback`, which
// clears the XID from
// the ProcArray and broadcasts `commitCond` — releasing every backend blocked
// in WaitForXID on this transaction's XID. A no-op when no explicit
// transaction is active (auto-commit statements finish their own per-statement
// transaction inline).
func (s *Server) rollbackOpenTxnOnTeardown(connTx *connTxState, logger *slog.Logger) {
	if connTx == nil || s.cfg.TxnMgr == nil {
		return
	}
	connTx.runAbortXact() // a COPY FROM STDIN the client abandoned
	if !connTx.InExplicit() {
		return
	}
	// As on ROLLBACK, what the transaction changed outside its heap rows
	// (TRUNCATE, created and dropped relations, ACLs) is put back first.
	if sess := connTx.Session(); sess != nil {
		connTx.XactCallbacks.AbortSubs(sess.NestLevel(), 2)
	}
	if sess := connTx.Session(); sess != nil && s.cfg.Catalog != nil {
		ectx := s.newExecContext()
		defer ectx.CloseSubPlans()
		ectx.Ctx = context.Background() // the connection's is cancelled
		ectx.Tx = connTx.Tx()
		if s.pc != nil {
			ectx.OnCommitDDL = s.pc.Invalidate
		}
		ectx.CurrentDatabaseOid = resolveConnDBOid(s.cfg.Catalog, connTx.DBName)
		ectx.Session = sess
		executor.ProcessRollbackUndos(ectx, sess)
	}
	_ = s.cfg.TxnMgr.Rollback(connTx.Tx())
	connTx.XactCallbacks.Abort()
	connTx.End()
	if logger != nil {
		logger.Info("rolled back open transaction on connection teardown")
	}
}

// cleanupSessionTempObjects is RemoveTempRelationsCallback at backend exit: it
// drops the session's temporary relations in a transaction of its own, then
// the namespace, which DISCARD TEMP keeps. A session without temporary
// objects does nothing here.
func (s *Server) cleanupSessionTempObjects(sess *misc.SessionRegistry, connTx *connTxState, logger *slog.Logger) {
	if sess == nil || s.cfg.Catalog == nil {
		return
	}
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return
	}
	id := sess.UniqueID()
	if id == 0 {
		return
	}
	owner := "s" + strconv.FormatUint(id, 10)
	dbOid := resolveConnDBOid(s.cfg.Catalog, connTx.DBName)
	if im.TempNamespaceOID(owner) != 0 {
		if err := s.dropTempRelations(sess, connTx, dbOid); err != nil && logger != nil {
			logger.Warn("could not drop the temporary objects of a session", "err", err)
		}
	}
	im.DropSessionTempObjects(owner, catalog.NamespaceDBOid(dbOid))
	im.DropTempNamespace(owner)
}

func (s *Server) dropTempRelations(sess *misc.SessionRegistry, connTx *connTxState, dbOid uint32) error {
	if s.cfg.TxnMgr == nil {
		return nil
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return err
	}
	ectx := s.newExecContext()
	defer ectx.CloseSubPlans()
	ectx.Ctx = context.Background() // the connection's is cancelled
	ectx.Catalog, ectx.Tx = s.sessionCatalog(sess), tx
	ectx.CurrentDatabaseOid = dbOid
	ectx.AdvisorySessionIdentity = sess
	if ectx.Snap, err = s.cfg.TxnMgr.SnapshotFor(tx); err != nil {
		_ = s.cfg.TxnMgr.Rollback(tx)
		return err
	}
	// Commit even after an error: what was dropped is out of the catalog.
	err = executor.DropSessionTempRelations(ectx)
	if cerr := s.cfg.TxnMgr.Commit(ectx.Tx); cerr != nil {
		return errors.Join(err, cerr)
	}
	if s.pc != nil {
		s.pc.Invalidate()
	}
	return err
}

func (s *Server) runPostStartupLoop(ctx context.Context, entry *cancelEntry, raw net.Conn, r *libpq.FrameReader, w *libpq.FrameWriter, sess *misc.SessionRegistry, logger *slog.Logger, isReplication, replDatabase bool, appName, dbName string, sessCtx *mmgr.Context, pid uint32, procNum int32, loginUser string, scramKeys *auth.SCRAMKeys) {
	extended := newExtendedState()
	defer extended.dropPortals()
	// do_pg_abort_backup at backend exit: a session that called
	// pg_backup_start and disconnects without pg_backup_stop ends its backup
	// (the ProcArray slot is reused by the next connection). M0149-0077k.
	defer func() {
		if executor.AbortSessionBackup(procNum) {
			logger.Warn("aborting backup due to backend exiting before pg_backup_stop was called")
		}
	}()
	// procNum is the connection-lifetime ProcArray slot acquired by
	// serveConn via mvcc.AcquireConnSlot (M0107-0004; the slot is reused
	// across all transactions on this connection; Begin clears and
	// re-initialises it per transaction, and serveConn releases it at
	// disconnect).
	extended.ProcNum = procNum                                                                   // thread through to executeExtendedQueryViaExecutor
	extended.DBName = dbName                                                                     // scopes pg_extension per database (M0110-0003 gap #7c)
	connTx := &connTxState{SessCtx: sessCtx, ProcNum: procNum, DBName: dbName, AdvisoryID: sess} // per-connection explicit transaction state (M0096-0005); DBName scopes pg_extension (M0110-0003 gap #7c); AdvisoryID = stable advisory-lock owner identity (M0118-0003)
	extended.connTx = connTx
	// LoginUser/SessionUser seed the session_user()/current_user() identity
	// from the same StartupMessage "user" value already written into the
	// session_authorization GUC (server.go, checkAuth caller) so the two
	// cannot drift. LoginUser changes only with the name of the role; SessionUser moves with SET/RESET
	// SESSION AUTHORIZATION. M0134-0009.
	connTx.LoginUser = loginUser
	connTx.SessionUser = loginUser
	if im := s.roleCatalog(); im != nil {
		connTx.noteRole(im, loginUser)
	}
	s.refreshSessionRole(connTx)
	sess.SchemaUsage = func() func(string) bool {
		role := connTx.NonSuperuserRole
		if role == "" {
			return nil
		}
		dbOid := resolveConnDBOid(s.cfg.Catalog, dbName)
		return func(schema string) bool { return executor.SchemaUsable(s.sessionCatalog(sess), role, dbOid, schema) }
	}
	// PostgresMain reports STATE_IDLE before it reads the first command
	// (pgstat_report_activity(STATE_IDLE, NULL)), so a session or walsender that
	// has not run a command yet shows state idle. M0149-0078c.
	if reg := s.cfg.Activity; reg != nil {
		reg.UpdateState(procNum, "idle", "")
	}
	// set_config_option's PGC_SUSET check: a non-superuser role may SET /
	// RESET a superuser-only parameter only with SET on it
	// (pg_parameter_acl). A SECURITY DEFINER call overrides the role
	// through SessionRegistry.PushRole. M0146-0158, M0149-0080g.
	sess.SetPrivilegeHook(
		func() string { return s.nonSuperuserRole(connTx) },
		func(role, name string) bool { return executor.ParameterSetAllowed(s.cfg.Catalog, role, name) })
	// Stable per-connection lock-manager identity for transaction-scoped LOCK
	// TABLE heavyweight locks (M0118-0003 lock-nowait). Minted once from the
	// same monotonic counter as per-statement BackendIDs so it never collides
	// with one; locks taken under it (on the executor's dedicated tableLockMgr)
	// survive dispatch.go's per-statement ReleaseAll and are dropped in
	// connTxState.End() at COMMIT/ROLLBACK (and on teardown via
	// rollbackOpenTxnOnTeardown).
	connTx.LockBackendID = lmgr.BackendID(s.nextBackendID.Add(1))
	connTx.StmtFastLocks, connTx.TxnFastLocks = executor.NewFastPathLocks(), executor.NewFastPathLocks()
	// Runs after the deferred rollback of an open transaction.
	defer connTx.StmtFastLocks.Close()
	defer connTx.TxnFastLocks.Close()
	// Every ReadyForQuery on this connection now reports the live transaction
	// status ('I'/'T'/'E') instead of a hard-coded 'I'. libpq surfaces the byte
	// as PQtransactionStatus; pgbench reads it after a failed command to decide
	// whether the failed block still needs a ROLLBACK, and a permanent 'I' made
	// it skip that ROLLBACK and abort on the next BEGIN with 25P02
	// (AI-20260810-011258-006). See connTxState.wireStatus.
	info := executor.SessionInfo{LoginUser: loginUser, Database: dbName, PID: pid, ProcNum: procNum, Activity: s.cfg.Activity, SCRAMKeys: scramKeys}
	if reg := s.cfg.Activity; reg != nil {
		if lc, ok := reg.LogContext(procNum); ok {
			info.Start = time.Unix(0, lc.BackendStart)
		}
	}
	connTx.Modules = executor.NewSessionModules(info)
	s.installXactHooks(w, sess, connTx)
	// Runs after the deferred rollback of an open transaction below, which the
	// modules take part in.
	defer connTx.Modules.Close()
	// Honor client_min_messages for every NOTICE/WARNING this connection
	// emits. The GUC is read through the session registry on each message
	// rather than snapshotted, so a mid-session `SET client_min_messages`
	// (and its transactional SET LOCAL / RESET) takes effect immediately —
	// upstream reads the same live GUC in should_output_to_client
	// (postgres/src/backend/utils/error/elog.c). Installing the hook here,
	// after the startup handshake, is what makes pre-auth messages
	// unfiltered, matching upstream's ClientAuthInProgress carve-out.
	// M0134-0165.
	w.ClientMinMessagesFn = func() string {
		if sess == nil {
			return ""
		}
		_, eff, ok := sess.Get("client_min_messages")
		if !ok {
			return ""
		}
		return eff
	}
	// LISTEN/NOTIFY identity: the backend PID is the source of NOTIFY deliveries
	// and the SessionRegistry is the hub key. On teardown drop every channel
	// registration and undelivered notification for this session, mirroring
	// PostgreSQL freeing the listen state at backend exit. M0118-0009.
	connTx.BackendPID = pid
	connTx.NotifySession = sess
	defer s.notify.RemoveSession(sess)
	// pgstat_shutdown_hook: the backend's pending statistics are flushed at
	// exit. Registered early so it runs after the teardown defers below (the
	// open-transaction rollback folds its staged counts first). M0149-0032e.
	var dbOid uint32
	if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok && im != nil {
		dbOid = im.DatabaseOid(connTx.DBName)
	}
	stats := executor.NewStatsReporter(sess.UniqueID(), dbOid)
	defer stats.Close()
	// Map this connection's transaction-scoped lock identity to its backend PID
	// so transaction-scoped relation locks (LOCK TABLE / DDL / scan-read ACCESS
	// SHARE) held on the executor's tableLockMgr surface in pg_locks with a PID
	// that joins pg_stat_activity (design 0118-0070). Dropped at teardown.
	executor.RegisterLockBackendPID(connTx.LockBackendID, pid)
	// A closure: PREPARE TRANSACTION gives the connection a new identity.
	defer func() { executor.UnregisterLockBackendPID(connTx.LockBackendID) }()
	// On connection teardown, release EVERY advisory lock this backend still
	// holds — session-scoped as well as transaction-scoped. PostgreSQL frees all
	// advisory locks at backend exit; without this a session-scoped
	// pg_advisory_lock() the client never unlocked (or abandoned the connection
	// while holding) would persist for the server-process lifetime and block
	// every future acquirer of the same key. Runs before the open-txn rollback
	// (defers run LIFO) so the xact-scoped release there is a harmless no-op.
	// M0118-0003.
	defer executor.ReleaseAllAdvisoryLocks(sess)
	// pg_locks reports advisory holders and waiters with this backend's pid
	// (pg_lock_status). M0095-0004i9.
	executor.RegisterAdvisorySessionPID(sess, pid)
	defer executor.UnregisterAdvisorySessionPID(sess)
	// On connection teardown, drop this session's temporary objects (temp tables,
	// their implicit composite rowtypes, the non-temp routines that depend on
	// those rowtypes, and finally the temp namespace itself). PostgreSQL performs
	// this at backend exit via RemoveTempRelations, and crucially BEFORE releasing
	// session-level advisory locks — the temp-schema-cleanup spec relies on that
	// ordering: a peer waiting on the same advisory lock only unblocks once the
	// catalog is clean. Registered AFTER the advisory-release defer so LIFO runs
	// it FIRST. M0118-0009 (temp-schema-cleanup process-exit permutation).
	defer s.cleanupSessionTempObjects(sess, connTx, logger)
	// On connection teardown (client disconnect, EOF, read error, admin
	// shutdown — every `return` from the loop below), roll back any still-open
	// explicit transaction so its XID is released from the ProcArray and any
	// goroutine blocked in WaitForXID on that XID is woken. Without this, a
	// client that abandons a connection mid-transaction — e.g. pgbench dropping
	// a connection after a client-level abort — leaves its XID in-progress
	// forever, deadlocking every concurrent backend waiting on it via
	// waitForRowHolder → WaitForXID (the pgbench TPC-B UPDATE-contention hang).
	defer s.rollbackOpenTxnOnTeardown(connTx, logger)
	// A backend's portals go before its transaction is rolled back
	// (AtAbort_Portals at proc exit): their plans close and their temp files
	// are unlinked, instead of being drained by the rollback. Deferred after
	// the rollback, so it runs first. M0149-0031d.
	defer connTx.cursorsDrop("", true)
	prepStmts := newPreparedStatements(extended.statements) // per-connection prepared statements (M0096-0006)
	extended.prepared = prepStmts
	var copyIn *copyInState
	// reportTermination tells the client why a read was cut short, when a
	// shutdown or pg_terminate_backend did it.
	reportTermination := func() {
		if ctx.Err() == nil {
			return
		}
		_ = raw.SetWriteDeadline(time.Now().Add(time.Second))
		if s.immediateStopping.Load() {
			s.writeQuickdie(w)
		} else {
			s.writeTerminationFatal(w, logger, entry, dbName)
		}
	}
	w.Ending = func() bool { return ctx.Err() != nil }
	w.QueryContext = func() context.Context {
		queryCtx, cancel := context.WithCancel(ctx)
		entry.setQueryCancel(cancel)
		return queryCtx
	}
	w.Terminated = func() bool {
		if ctx.Err() == nil {
			return false
		}
		s.writeTerminationFatal(w, logger, entry, dbName)
		return true
	}
	ready := true
	for {
		if ctx.Err() != nil {
			if s.immediateStopping.Load() {
				s.writeQuickdie(w)
			} else {
				s.writeTerminationFatal(w, logger, entry, dbName)
			}
			return
		}
		idle := ready && copyIn == nil && !connTx.InExplicit()
		if idle {
			stats.Idle()
		}
		f, err := r.ReadFrame()
		if idle {
			stats.Busy()
		}
		ready = f.Type == libpq.MsgQuery || f.Type == libpq.MsgSync
		if err != nil {
			if errors.Is(err, libpq.ErrFrameTooLarge) {
				// The oversized payload was already drained by ReadFrame so the
				// stream is re-synchronised. Send a proper error response and
				// keep the session alive so HammerDB / libpq can retry.
				logger.Info("oversized client message rejected", "err", err)
				if werr := s.writeQueryError(w, errcodes.ProtocolViolation, err.Error()); werr != nil && !errors.Is(werr, errQueryErrorSent) {
					logger.Info("write error after oversized message", "err", werr)
					return
				}
				if werr := w.Flush(); werr != nil {
					logger.Info("flush error after oversized message", "err", werr)
					return
				}
				continue
			}
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				logger.Info("connection read error", "err", err)
			}
			// The read was cut short by a shutdown (the connCtx watcher's
			// deadline wakes an idle session): the backend still reports
			// why it is going away before the socket closes — quickdie's
			// notice for an immediate stop, die()'s FATAL 57P01 for a fast
			// one — as PG's idle backend does on SIGQUIT / SIGTERM.
			reportTermination()
			return
		}
		if copyIn != nil {
			if f.Type == libpq.MsgTerminate {
				return
			}
			done, err := s.handleCopyInFrame(w, copyIn, f)
			if err != nil {
				return
			}
			if done && copyIn.extended && copyIn.failed {
				// An extended COPY that failed skips to the client's Sync.
				failExplicitBlock(connTx)
				extended.syncRequired = true
			}
			if done {
				copyIn.endQuery()
				if copyIn.onDone != nil {
					copyIn.onDone()
				}
				copyIn = nil
			}
			if err := w.Flush(); err != nil {
				return
			}
			continue
		}
		if extended.syncRequired && f.Type != libpq.MsgSync && f.Type != libpq.MsgTerminate {
			continue
		}
		sess.AcceptReload()
		s.refreshSessionRole(connTx)
		connTx.Modules.MessageStart()
		switch f.Type {
		case libpq.MsgTerminate:
			return
		case libpq.MsgQuery:
			// Create a per-query cancellable context and register its
			// cancel function so an incoming CancelRequest can fire it.
			queryCtx, cancelCause := context.WithCancelCause(ctx)
			queryCancel := func() { cancelCause(nil) }
			entry.setQueryCancel(queryCancel)

			// Replication-mode connections route MsgQuery through the
			// replication-command dispatcher instead of the regular
			// SQL path. The dispatcher recognises IDENTIFY_SYSTEM /
			// CREATE_REPLICATION_SLOT / DROP_REPLICATION_SLOT and the
			// (deferred) START_REPLICATION verbs; everything else
			// falls back to the normal handler so utility commands
			// like SHOW still work for diagnostics.
			if isReplication {
				// M0119-0006 (deferral row 1354 claim 2): thread the
				// connection's dbName down so the logical walsender can scope
				// every catalog lookup to the slot's database instead of the
				// DefaultDBOid fallback (DB 1).
				// exec_replication_command: pgstat_report_activity(STATE_RUNNING,
				// cmd_string), so pg_stat_activity shows the walsender's
				// command while it runs (M0149-0077l).
				if reg := s.cfg.Activity; reg != nil {
					if q, qerr := extractCString(f.Payload); qerr == nil {
						if len(q) > 1024 {
							q = q[:1024]
						}
						reg.UpdateState(procNum, "active", q)
					}
				}
				// A database-bound walsender's SQL transaction, which
				// CREATE_REPLICATION_SLOT ... (SNAPSHOT 'use') imports its
				// snapshot into. M0149-0069a1.
				replCtx := replication.WithTxnSession(queryCtx, replTxnSession{connTx: connTx, mgr: s.cfg.TxnMgr})
				// has_privs_of_role(GetUserId(), …) for BASE_BACKUP TARGET
				// 'server' (bbsink_server_new: pg_write_server_files).
				// M0095-0005h.
				replCtx = backup.WithHasPrivsOfRole(replCtx, func(roleOID uint32) bool {
					im, ok := s.cfg.Catalog.(*catalog.InMemory)
					if !ok {
						return false
					}
					uid, ok := im.RoleOID(connTx.SessionUser)
					return ok && im.HasPrivsOfRole(uid, roleOID)
				})
				handled, err := s.replHandler.HandleCommand(ctx, replCtx, r, w, f.Payload, appName, dbName, replDatabase, procNum, int32(pid))
				if reg := s.cfg.Activity; reg != nil && (handled || err != nil) {
					reg.UpdateState(procNum, "idle", "")
				}
				if err != nil {
					entry.clearQueryCancel()
					queryCancel()
					if errors.Is(err, errQueryErrorSent) {
						// Error + ReadyForQuery already sent cleanly, which
						// aborted an open transaction block (M0149-0069a1).
						break
					}
					if errors.Is(err, replication.ErrWalSndDone) {
						// WalSndDone ended the stream at shutdown; the
						// walsender exits (proc_exit(0)). Reading on would
						// race the stream's feedback reader for the socket.
						return
					}
					logger.Info("replication command write error", "err", err)
					return
				}
				if handled {
					entry.clearQueryCancel()
					queryCancel()
					break
				}
				// Fall through to the regular SQL path with the live
				// queryCtx still intact — PG's libpqrcv issues plain
				// SELECTs (pg_publication probes during CREATE
				// SUBSCRIPTION) on the same replication=database
				// connection and the cancellation must not fire until
				// handleQueryOrCopy completes.
			}
			// Arm the client-EOF watcher so a client that dies mid-query
			// (no CancelRequest ever arrives) cancels queryCtx instead of
			// leaving the backend computing for hours (csq-S6 deferral).
			// Replication connections manage their own socket lifecycle
			// and never arm it; the watcher is stopped the moment the
			// handler returns, before the loop reads the next frame.
			var eofWatch *clientEOFWatch
			if !isReplication {
				eofWatch = startClientEOFWatch(raw, func() { cancelCause(libpq.ErrClientGone) }, logger)
			}
			usage := startStatementUsage(sess)
			var nextCopyIn *copyInState
			var err error
			if em := portalError(extended.dropPortal(""), ""); em != nil {
				failExplicitBlock(connTx)
				sess.SetPipelining(false)
				if err = s.writeExtendedMessageError(w, em); err == nil {
					err = cmp.Or(w.ReadyForQueryAfterError(), errQueryErrorSent)
				}
			} else if s.queryEndsPipeline(queryCtx, w, sess, connTx) {
				err = errQueryErrorSent
			} else {
				nextCopyIn, err = s.handleQueryOrCopy(queryCtx, r, w, sess, f.Payload, connTx, prepStmts)
			}
			extended.endPortals()
			eofWatch.Stop()
			endQuery := func() {
				entry.clearQueryCancel()
				queryCancel()
			}
			if nextCopyIn != nil {
				nextCopyIn.endQuery = endQuery
			} else {
				endQuery()
			}
			if err != nil {
				if errors.Is(err, executor.ErrSelfTerminate) {
					// pg_terminate_backend(pg_backend_pid()): the query targeted
					// this backend. Emit the FATAL and close the connection,
					// matching PostgreSQL's SIGTERM-at-CHECK_FOR_INTERRUPTS path
					// (the client sees only the FATAL, no result row). The deferred
					// teardown (temp-object cleanup, advisory-lock release, open-txn
					// rollback) then runs before the socket closes. M0118-0009
					// (temp-schema-cleanup process-exit permutation).
					s.writeFatal(w, errcodes.AdminShutdown, "terminating connection due to administrator command")
					return
				}
				if errors.Is(err, errQueryErrorSent) {
					// Error + ReadyForQuery already sent cleanly; keep connection.
					// The client received the error and will send the next Query.
					break
				}
				if errors.Is(err, errCopyInRead) {
					// The connection went away while a COPY FROM STDIN waited
					// for data, like a read error above.
					reportTermination()
					return
				}
				logger.Info("query write error", "err", err)
				// A statement an immediate stop cut short without reaching
				// writeQueryError still gets quickdie's notice before the
				// connection closes.
				if s.immediateStopping.Load() && !errors.Is(err, errShutdownSent) {
					s.writeQuickdie(w)
				}
				return
			}
			copyIn = nextCopyIn
			if copyIn != nil {
				// The query ends when its COPY data does.
				copyIn.onSuccess = func() { s.showUsage(usage, "QUERY STATISTICS", sess, connTx) }
			} else {
				s.showUsage(usage, "QUERY STATISTICS", sess, connTx)
			}
		case msgFunctionCall:
			// Fast-path function call (PostgresMain's PqMsg_FunctionCall arm;
			// libpq PQfn, used by the lo_* client API). See fastpath.go.
			queryCtx, queryCancel := context.WithCancel(ctx)
			entry.setQueryCancel(queryCancel)
			if s.queryEndsPipeline(queryCtx, w, sess, connTx) {
				entry.clearQueryCancel()
				queryCancel()
				break
			}
			ferr := s.handleFunctionCall(queryCtx, r, w, sess, f.Payload, connTx, prepStmts)
			entry.clearQueryCancel()
			queryCancel()
			if ferr != nil {
				logger.Info("function call write error", "err", ferr)
				return
			}
		case libpq.MsgParse:
			usage := startStatementUsage(sess)
			endMessage := extended.beginMessage(ctx, entry, sess)
			if err := writeIdentTruncationNotices(w, parseMessageQuery(f.Payload)); err != nil {
				return
			}
			em := s.handleParseFrame(extended, f.Payload, sess)
			endMessage()
			if em != nil {
				// M0132-S5: PostgreSQL aborts an open block from its top-level
				// error handler, so a Parse/Bind/Describe error inside a block
				// aborts it just as an Execute error does.
				failExplicitBlock(connTx)
				if err := s.writeExtendedMessageError(w, em); err != nil {
					return
				}
				extended.syncRequired = true
				break
			}
			if err := w.WriteParseComplete(); err != nil {
				return
			}
			s.showUsage(usage, "PARSE MESSAGE STATISTICS", sess, connTx)
		case libpq.MsgBind:
			usage := startStatementUsage(sess)
			em := s.handleBindFrame(extended, f.Payload, sess)
			if em != nil {
				failExplicitBlock(connTx) // M0132-S5, see MsgParse above
				if err := s.writeExtendedMessageError(w, em); err != nil {
					return
				}
				extended.syncRequired = true
				break
			}
			if err := w.WriteBindComplete(); err != nil {
				return
			}
			s.showUsage(usage, "BIND MESSAGE STATISTICS", sess, connTx)
		case libpq.MsgDescribe:
			endMessage := extended.beginMessage(ctx, entry, sess)
			em, err := s.handleDescribeFrame(extended, f.Payload, w, sess, connTx)
			endMessage()
			if err != nil {
				return
			}
			if em != nil {
				failExplicitBlock(connTx) // M0132-S5, see MsgParse above
				if err := s.writeExtendedMessageError(w, em); err != nil {
					return
				}
				extended.syncRequired = true
			}
		case libpq.MsgExecute:
			queryCtx, cancelCause := context.WithCancelCause(ctx)
			queryCancel := func() { cancelCause(nil) }
			entry.setQueryCancel(queryCancel)
			// Same client-EOF watcher as the MsgQuery path: an extended-
			// protocol Execute is where the long-running work happens.
			// MSG_PEEK never consumes, so frames the client pipelined
			// behind Execute (Sync etc.) are untouched.
			var eofWatch *clientEOFWatch
			if !isReplication {
				eofWatch = startClientEOFWatch(raw, func() { cancelCause(libpq.ErrClientGone) }, logger)
			}
			em, err := s.handleExecuteFrame(queryCtx, extended, f.Payload, w, sess, connTx)
			eofWatch.Stop()
			endQuery := func() {
				entry.clearQueryCancel()
				queryCancel()
			}
			if extended.pendingCopyIn != nil {
				// An Execute of COPY FROM STDIN: CopyData follows. M0095-0004c4.
				copyIn = extended.pendingCopyIn
				copyIn.endQuery = endQuery
				extended.pendingCopyIn = nil
			} else {
				endQuery()
			}
			if err != nil {
				return
			}
			if em != nil {
				if err := s.writeExtendedMessageError(w, em); err != nil {
					return
				}
				extended.syncRequired = true
			}
		case libpq.MsgClose:
			em := s.handleCloseFrame(extended, f.Payload)
			if em != nil {
				failExplicitBlock(connTx)
				if err := s.writeExtendedMessageError(w, em); err != nil {
					return
				}
				extended.syncRequired = true
				break
			}
			if err := w.WriteCloseComplete(); err != nil {
				return
			}
		case libpq.MsgSync:
			extended.syncRequired = false
			// finish_xact_command at Sync ends the pipeline's implicit block.
			// M0095-0004i5a.
			syncCtx, syncCancel := context.WithCancel(ctx)
			entry.setQueryCancel(syncCancel)
			em := s.endPipeline(syncCtx, w, sess, connTx)
			entry.clearQueryCancel()
			syncCancel()
			sess.SetPipelining(false)
			extended.endPortals()
			if em != nil {
				if err := s.writeExtendedMessageError(w, em); err != nil {
					return
				}
			}
			// Deliver queued LISTEN/NOTIFY notifications at this command
			// boundary, before ReadyForQuery — mirroring the simple path's
			// deliverNotifications before its ReadyForQuery (dispatch.go:1113).
			// Without this a session that LISTENs over the extended protocol
			// would never receive an 'A' NotificationResponse. M0132-S12.
			if err := s.deliverNotifications(w, connTx); err != nil {
				return
			}
			if err := w.ReadyForQuery(); err != nil {
				return
			}
		case libpq.MsgFlush:
			// Flush itself carries no payload and no response frame.
		case libpq.MsgCopyData, libpq.MsgCopyDone, libpq.MsgCopyFail:
			// Accept but ignore, per protocol spec — upstream
			// postgres.c:5004-5013 ("we probably got here because a COPY
			// failed, and the frontend is still sending data"). A COPY FROM
			// that errors mid-stream reports ErrorResponse + RFQ right away
			// and clears copyIn, but the client only learns of the failure
			// after it has finished pushing; its trailing CopyData/CopyDone
			// frames then land here. Answering them (an ErrorResponse and a
			// second RFQ, as the default arm did) desynchronises the session
			// for every later statement, so they are dropped silently — no
			// ErrorResponse, and deliberately no ReadyForQuery.
		default:
			err = w.WriteErrorResponse([]libpq.ErrorField{
				{Code: libpq.FieldSeverity, Value: "ERROR"},
				{Code: libpq.FieldSeverityNonLocal, Value: "ERROR"},
				{Code: libpq.FieldSQLState, Value: string(errcodes.FeatureNotSupported)},
				{Code: libpq.FieldMessage, Value: fmt.Sprintf("message type %q not yet supported", f.Type)},
				{Code: libpq.FieldRoutine, Value: "postmaster.runPostStartupLoop"},
			})
			if err != nil {
				return
			}
			if err := w.ReadyForQueryAfterError(); err != nil {
				return
			}
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

// writeFatal sends a single FATAL ErrorResponse and flushes. Errors are
// silently swallowed: by the time we're emitting FATAL, the connection is
// already going away.
func (s *Server) writeFatal(w *libpq.FrameWriter, code errcodes.Code, msg string) {
	_ = w.WriteErrorResponse([]libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "FATAL"},
		{Code: libpq.FieldSeverityNonLocal, Value: "FATAL"},
		{Code: libpq.FieldSQLState, Value: string(code)},
		{Code: libpq.FieldMessage, Value: msg},
	})
	_ = w.Flush()
}

// writeFatalDetail is writeFatal plus a DETAIL field.
func (s *Server) writeFatalDetail(w *libpq.FrameWriter, code errcodes.Code, msg, detail string) {
	_ = w.WriteErrorResponse([]libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "FATAL"},
		{Code: libpq.FieldSeverityNonLocal, Value: "FATAL"},
		{Code: libpq.FieldSQLState, Value: string(code)},
		{Code: libpq.FieldMessage, Value: msg},
		{Code: libpq.FieldDetail, Value: detail},
	})
	_ = w.Flush()
}

// writeFatalHint is writeFatal plus a HINT field, for the startup-time errors
// whose upstream counterpart carries one. (review/260831-2 CP-5)
func (s *Server) writeFatalHint(w *libpq.FrameWriter, code errcodes.Code, msg, hint string) {
	_ = w.WriteErrorResponse([]libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "FATAL"},
		{Code: libpq.FieldSeverityNonLocal, Value: "FATAL"},
		{Code: libpq.FieldSQLState, Value: string(code)},
		{Code: libpq.FieldMessage, Value: msg},
		{Code: libpq.FieldHint, Value: hint},
	})
	_ = w.Flush()
}

func newSecretKey() (uint32, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, fmt.Errorf("generate cancel-key: %w", err)
	}
	return binary.BigEndian.Uint32(b[:]), nil
}

// topLevelXidFunc resolves subtransaction xids for the logical walsender's
// decoder (nil without a transaction manager). M0149-0064.
func topLevelXidFunc(m *transam.Manager) func(storage.TransactionID) storage.TransactionID {
	if m == nil {
		return nil
	}
	return m.TopLevelXid
}
