// Primary-side walsender: the replication-command dispatcher for connections
// opened with `replication=true` in the StartupMessage, plus the physical
// streaming loop that ships raw WAL to a standby.
//
// Mirrors postgres/src/backend/replication/walsender.c. The verbs handled
// here are upstream's exec_replication_command set:
//
//   - IDENTIFY_SYSTEM        — cluster identity (walsender.c IdentifySystem)
//   - CREATE_REPLICATION_SLOT / DROP_REPLICATION_SLOT / READ_REPLICATION_SLOT
//   - START_REPLICATION      — CopyBoth handoff + the streaming loop
//   - TIMELINE_HISTORY       — walsender.c SendTimeLineHistory
//   - BASE_BACKUP            — routed to internal/backup
//
// Replication commands ride on top of the regular MsgQuery framing, just like
// upstream PostgreSQL — postmaster's `runPostStartupLoop` hands the frame to
// HandleCommand, which peels off the command before the normal SQL dispatcher
// gets a look at it. When the input doesn't match a known replication verb we
// return (false, nil) so the regular handler can take it; this keeps utility
// commands like `SHOW server_version` working for diagnostics on a
// replication connection.
//
// Upstream keeps the physical and logical walsenders in the same file; goopg
// splits the logical side into logicalwalsender.go, but both hang off the
// Handler declared here. See
// docs/design/0005-0001-streaming-replication-architecture.md.
package replication

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"log/slog"

	"github.com/goopg/goopg/internal/backup"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// Config is the narrow slice of the postmaster's Config the replication
// command handlers need. postmaster builds one in New (server.go); cfg is
// immutable after construction, so the Handler is built once per process
// rather than per connection. Adding a field here means adding it to
// postmaster's New wiring too.
type Config struct {
	// WalLevel is the server's wal_level; "" is not checked. Below logical a
	// record's page image takes the place of the tuple data logical decoding
	// needs.
	WalLevel string
	// StandbyWalLevelInsufficient is CheckLogicalDecodingRequirements'
	// standby test: the server is in recovery and the primary's replayed
	// wal_level (GetActiveWalLevelOnStandby, pg_control) is below logical.
	// nil: never. M0149-0039.
	StandbyWalLevelInsufficient func() bool
	// IsStandby is RecoveryInProgress(): the server is a standby. It gates
	// the synced-slot protections (slot.c ReplicationSlotAlter /
	// ReplicationSlotDrop). nil: never. M0149-0072c.
	IsStandby func() bool

	// Logger receives walsender lifecycle events. nil means slog.Default().
	Logger *slog.Logger
	// Stopping, when closed, tells physical walsenders the server is
	// shutting down after its shutdown checkpoint: send the remaining WAL,
	// wait for the standby to confirm its flush, end the stream
	// (WalSndDone). nil never closes.
	Stopping <-chan struct{}
	// LogicalStopping, when closed, tells logical walsenders to send the
	// remaining WAL, wait until the subscriber has it, and end. The server
	// closes it before its shutdown checkpoint, which logical walsenders do
	// not send (ShutdownXLOG: WalSndInitStopping, WalSndWaitStopping). nil
	// never closes.
	LogicalStopping <-chan struct{}
	// Catalog and PubSub scope the logical walsender's relation lookups and
	// publication membership. nil PubSub disables logical replication.
	Catalog catalog.Catalog
	PubSub  *catalog.PubSub
	// Slots is the replication-slot registry backing
	// CREATE/DROP/READ_REPLICATION_SLOT and slot-scoped retention.
	Slots *xlog.Slots
	// SyncRep resolves standby acknowledgements into synchronous-commit
	// releases; WalSenders tracks the live senders pg_stat_replication
	// reports.
	SyncRep    *xlog.SyncRep
	WalSenders *xlog.Senders
	// WAL supplies the LSNs IDENTIFY_SYSTEM reports and the segment stream
	// START_REPLICATION ships. WALDirPath / WALSegmentSize locate and size
	// those segments; Timeline and SystemID are the cluster identity.
	WAL            *xlog.Writer
	WALDirPath     string
	WALSegmentSize int64
	SystemID       string
	Timeline       uint32
	// Setting reads a server GUC's current value (nil: defaults); the
	// logical walsender sizes streaming by logical_decoding_work_mem and
	// debug_logical_replication_streaming. M0149-0063a.
	Setting func(name string) (string, bool)
	// TopLevelXid maps a subtransaction xid to its top-level xid (the xid
	// itself otherwise): the logical decoder queues a subtransaction's
	// changes under its top-level transaction, as PG does from the WAL's
	// XLR_BLOCK_ID_TOPLEVEL_XID. nil: commit-time merge only. M0149-0064.
	TopLevelXid func(storage.TransactionID) storage.TransactionID
	// OldestSafeDecodingXid is GetOldestSafeDecodingTransactionId: a new
	// logical slot's catalog_xmin, the oldest xid whose catalog rows a
	// decoder of it may still need. nil: the slot gets none. M0149-0036.
	OldestSafeDecodingXid func() storage.TransactionID
	// LogStandbySnapshot appends an XLOG_RUNNING_XACTS record
	// (LogStandbySnapshot), after a new logical slot's restart point.
	// M0149-0036 / M0149-0129.
	LogStandbySnapshot func() error
	// CheckpointRedoLSN is the last checkpoint's redo pointer (goopg's
	// 1-based LSN, 0 = none), where CREATE_REPLICATION_SLOT ... PHYSICAL
	// RESERVE_WAL reserves (ReplicationSlotReserveWal → GetRedoRecPtr).
	// nil: the end of WAL. M0149-0079b.
	CheckpointRedoLSN func() uint64
}

// WriteQueryErrorFunc writes an ErrorResponse plus a trailing ReadyForQuery on
// w and returns the caller's "error already reported" sentinel — it must never
// return nil on success. postmaster wires (*Server).writeQueryError
// (internal/postmaster/query.go) here, which returns errQueryErrorSent; the
// dispatch loop recognises that sentinel with errors.Is and stops without
// sending a duplicate ReadyForQuery. Passing the writer as a callback rather
// than exporting it keeps both the sentinel and the "postmaster.handleQuery"
// Routine field byte-identical to what the pre-split code emitted.
type WriteQueryErrorFunc func(w *libpq.FrameWriter, code errcodes.Code, msg string, extra ...libpq.ErrorField) error

// Handler is the walsender-side replication-command dispatcher — upstream's
// walsender.c exec_replication_command. It replaces the *postmaster.Server
// receiver these methods used to hang off; the receiver is still named s and
// the config field is still named cfg, so the handler bodies read exactly as
// they did inside postmaster.
type Handler struct {
	cfg  Config
	werr WriteQueryErrorFunc
	// bb serves the BASE_BACKUP verb. nil makes that one command report
	// feature_not_supported while every other verb keeps working.
	bb *backup.Handler
	// streams counts physical walsenders currently streaming, so a shutdown
	// can wait for them to finish sending (WaitStreams). A counter, not a
	// sync.WaitGroup: a walsender may start streaming while a shutdown is
	// already waiting, and WaitGroup forbids an Add from zero concurrent
	// with Wait (the race detector reports it; AI-20261209-094030-001).
	streams atomic.Int64
	// logicalStreams counts the logical ones (WaitLogicalStreams).
	logicalStreams atomic.Int64
}

// ErrWalSndDone is returned once WalSndDone has sent the end of the stream
// during a shutdown. The walsender then exits (proc_exit(0) in walsender.c
// WalSndDone): the caller closes the connection and never reads from it
// again, because the stream's feedback reader may still be blocked reading
// the same connection.
var ErrWalSndDone = errors.New("walsender: streaming done at shutdown")

// WaitStreams waits up to timeout for every streaming physical walsender
// to end its stream; it reports whether they all did. It polls every 10 ms,
// as walsender.c WalSndWaitStopping does.
func (s *Handler) WaitStreams(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for s.streams.Load() > 0 {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// WaitLogicalStreams waits until no logical walsender streams, or until giveUp
// is closed. As in PG only wal_sender_timeout limits the wait: a subscriber that
// answers is waited for.
func (s *Handler) WaitLogicalStreams(giveUp <-chan struct{}) {
	for s.logicalStreams.Load() > 0 {
		select {
		case <-giveUp:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// NewHandler returns a Handler. werr must be non-nil in production; see
// writeQueryError for what a nil one degrades to.
func NewHandler(cfg Config, werr WriteQueryErrorFunc, bb *backup.Handler) *Handler {
	return &Handler{cfg: cfg, werr: werr, bb: bb}
}

// writeQueryError forwards to the postmaster-supplied writer. A nil writer
// MUST NOT yield a nil error: the dispatch loop reads nil as "handled cleanly,
// keep reading frames", so swallowing the failure here would leave the client
// waiting on a reply that never comes.
func (s *Handler) writeQueryError(w *libpq.FrameWriter, code errcodes.Code, msg string, extra ...libpq.ErrorField) error {
	if s.werr == nil {
		return fmt.Errorf("replication: no error writer configured: %s: %s", code, msg)
	}
	return s.werr(w, code, msg, extra...)
}

// pg_type.dat OIDs for the replication-command result sets. Local copies of
// internal/postmaster/query.go's block (and catalog.OIDInt4 etc.) so this
// package does not depend on either for four integers.
const (
	oidInt4  = 23
	oidText  = 25
	oidBytea = 17
	// oidInt8 mirrors upstream's TupleDescInitBuiltinEntry(..., INT8OID, ...)
	// in basebackup_copy.c; READ_REPLICATION_SLOT reports restart_tli with it.
	oidInt8 = 20
)

// extractCString returns the C string at the start of buf (everything up to
// the first NUL), which is how a Query payload carries its SQL text. Copy of
// internal/postmaster/query.go's helper — hoisting the parse to the postmaster
// call site instead would leak HandleCommand's (false, nil) fall-through
// contract into server.go's dispatch loop.
func extractCString(buf []byte) (string, error) {
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i]), nil
		}
	}
	return "", fmt.Errorf("replication: query payload is not NUL-terminated")
}

// HandleCommand inspects a Query payload and dispatches
// recognised replication verbs. Returns (handled=true, err) when the
// command was a replication verb (regardless of success/failure),
// (false, nil) when the dispatcher should let the regular SQL path
// take it. Errors are write errors on the wire (the connection is
// likely dead); SQLSTATE-level command failures are reported via
// ErrorResponse and still return (true, nil).
// dbBound reports a database-bound walsender (replication=database,
// am_db_walsender); IDENTIFY_SYSTEM then names dbName. procNum is the
// connection's ProcArray slot, which keys its session-level backup state.
// stmtCtx is the command's own context — cancelled by a CancelRequest
// (pg_cancel_backend) — and pid the backend pid; BASE_BACKUP runs under
// stmtCtx and reports progress under pid (M0149-0077l). Streaming commands
// keep the connection ctx.
func (s *Handler) HandleCommand(ctx, stmtCtx context.Context, r *libpq.FrameReader, w *libpq.FrameWriter, payload []byte, appName, dbName string, dbBound bool, procNum, pid int32) (bool, error) {
	q, err := extractCString(payload)
	if err != nil {
		return false, nil // let the regular handler emit the error
	}
	trimmed := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(q), ";"))
	upper := strings.ToUpper(trimmed)
	s.logReplicationCommand(q, upper)
	switch {
	case upper == "IDENTIFY_SYSTEM":
		return true, s.replyIdentifySystem(w, dbName, dbBound)
	case strings.HasPrefix(upper, "ALTER_REPLICATION_SLOT "):
		return true, s.replyAlterReplicationSlot(w, trimmed[len("ALTER_REPLICATION_SLOT "):])
	case strings.HasPrefix(upper, "CREATE_REPLICATION_SLOT "):
		return true, s.replyCreateReplicationSlot(stmtCtx, w, trimmed[len("CREATE_REPLICATION_SLOT "):], dbName, dbBound, txnSessionFrom(stmtCtx))
	case strings.HasPrefix(upper, "DROP_REPLICATION_SLOT "):
		return true, s.replyDropReplicationSlot(w, trimmed[len("DROP_REPLICATION_SLOT "):])
	case strings.HasPrefix(upper, "READ_REPLICATION_SLOT "):
		return true, s.replyReadReplicationSlot(w, trimmed[len("READ_REPLICATION_SLOT "):])
	case strings.HasPrefix(upper, "START_REPLICATION"):
		return true, s.replyStartReplication(ctx, r, w, trimmed, appName, dbName, dbBound, pid)
	case strings.HasPrefix(upper, "TIMELINE_HISTORY "):
		return true, s.replyTimelineHistory(w, trimmed[len("TIMELINE_HISTORY "):])
	case upper == "BASE_BACKUP" || strings.HasPrefix(upper, "BASE_BACKUP "):
		args := ""
		if len(trimmed) > len("BASE_BACKUP") {
			args = strings.TrimSpace(trimmed[len("BASE_BACKUP"):])
		}
		if s.bb == nil {
			return true, s.writeQueryError(w, errcodes.FeatureNotSupported,
				"BASE_BACKUP is not configured on this server")
		}
		// SendBaseBackup: a session that called pg_backup_start cannot also
		// run BASE_BACKUP. M0149-0077k.
		if executor.SessionBackupRunning(procNum) {
			return true, s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState,
				"a backup is already in progress in this session")
		}
		return true, s.bb.ReplyBaseBackup(stmtCtx, w, args, pid)
	}
	return false, nil
}

// replyTimelineHistory serves the upstream TIMELINE_HISTORY <tli> command.
// Argument is a single decimal TLI; the server replies with a 1-row,
// 2-column result-set (filename text, content bytea) holding the raw
// `<tli>.history` bytes from `pg_wal/`. A missing file (e.g. TLI=1
// on a freshly initialised primary) returns an empty content row —
// upstream's walreceiver treats that as "no history yet" rather than
// an error. Mirrors `postgres/src/backend/replication/walsender.c`'s
// SendTimeLineHistory branch.
func (s *Handler) replyTimelineHistory(w *libpq.FrameWriter, args string) error {
	tok := strings.Fields(strings.TrimSpace(args))
	if len(tok) == 0 {
		return s.writeQueryError(w, errcodes.SyntaxError,
			"TIMELINE_HISTORY requires a timeline ID")
	}
	tli64, err := strconv.ParseUint(tok[0], 10, 32)
	if err != nil {
		return s.writeQueryError(w, errcodes.SyntaxError,
			fmt.Sprintf("TIMELINE_HISTORY: invalid TLI %q", tok[0]))
	}
	tli := uint32(tli64)
	walDir := s.cfg.WALDirPath
	if walDir == "" {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"TIMELINE_HISTORY requires Config.WALDirPath to be set")
	}

	name := xlog.TimelineHistoryFileName(tli)
	path := filepath.Join(walDir, name)
	content, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return s.writeQueryError(w, errcodes.InternalError, err.Error())
		}
		// Upstream parity: TLI without a history file (typically TLI=1)
		// returns an empty content blob rather than an error.
		content = nil
	}

	if err := w.WriteRowDescription([]libpq.FieldDescription{
		{Name: "filename", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "content", TypeOID: oidBytea, TypeSize: -1, TypeModifier: -1, Format: 0},
	}); err != nil {
		return err
	}
	row := [][]byte{[]byte(name), content}
	if err := w.WriteDataRow(row); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("TIMELINE_HISTORY"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// replyIdentifySystem emits the four-column / one-row reply upstream's
// `walsender.c IdentifySystem()` produces. Column names and types
// follow upstream so a libpq client (and the future goopg-side
// walreceiver) parse it transparently:
//
//	systemid  : text   — pg_control identifier
//	timeline  : int4   — current timeline from pg_control (M0130-S8)
//	xlogpos   : text   — current flush LSN as `X/X` hex pair
//	dbname    : text   — empty for physical replication
//
// dbname is the connection's database for a database-bound walsender
// (IdentifySystem: MyDatabaseId is valid only under replication=database)
// and NULL for a physical one — pg_recvlogical refuses a logical connection
// without it, and pg_receivewal / pg_basebackup refuse a physical one with it.
func (s *Handler) replyIdentifySystem(w *libpq.FrameWriter, dbName string, dbBound bool) error {
	systemID := s.cfg.SystemID
	if systemID == "" {
		// Mirror upstream's 64-bit decimal format. The real value
		// lives in pg_control's `system_identifier` field; until the
		// pg_control file lands in initdb, a fixed placeholder keeps
		// the wire shape predictable.
		systemID = "0"
	}
	var lsn uint64
	if s.cfg.WAL != nil {
		lsn = s.cfg.WAL.FlushedLSN() // IdentifySystem: GetFlushRecPtr
	}
	if err := w.WriteRowDescription([]libpq.FieldDescription{
		{Name: "systemid", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "timeline", TypeOID: oidInt4, TypeSize: 4, TypeModifier: -1, Format: 0},
		{Name: "xlogpos", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "dbname", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
	}); err != nil {
		return err
	}
	row := [][]byte{
		[]byte(systemID),
		[]byte(formatTimeline(s.currentTimeline())),
		[]byte(formatLSN(lsn)),
		nil, // dbname: NULL unless database-bound
	}
	if dbBound && dbName != "" {
		row[3] = []byte(dbName)
	}
	if err := w.WriteDataRow(row); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("IDENTIFY_SYSTEM"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// replyCreateReplicationSlot parses the upstream CREATE_REPLICATION_SLOT
// grammar and creates a slot. The v0 subset acknowledges:
//
//	CREATE_REPLICATION_SLOT slot_name [TEMPORARY]
//	  { PHYSICAL | LOGICAL output_plugin }
//	  [ ( option [value] [, ...] ) ]
//
// Legacy positional trailing keywords (EXPORT_SNAPSHOT, NOEXPORT_SNAPSHOT,
// USE_SNAPSHOT, TWO_PHASE, RESERVE_WAL) are still accepted for
// backwards-compatibility. The parenthesised options list is the
// PG14+ shape libpqwalreceiver uses: SNAPSHOT 'export'|'use'|'nothing',
// TWO_PHASE [bool], RESERVE_WAL [bool], FAILOVER [bool]. SNAPSHOT 'use'
// gives the connection's transaction a snapshot matching the consistent
// point (M0149-0069a1); goopg has no snapshot exporter yet, so 'export' only
// checks its precondition and snapshot_name is always returned NULL. A
// physical slot reserves WAL only with RESERVE_WAL (M0149-0078a).
func (s *Handler) replyCreateReplicationSlot(ctx context.Context, w *libpq.FrameWriter, args, dbName string, dbBound bool, txn TxnSession) error {
	if s.cfg.Slots == nil {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"replication slots are not configured on this server")
	}
	// Split off any trailing parenthesised options list before
	// whitespace-tokenising the rest. The options block is parsed
	// separately because its values can be single-quoted strings
	// containing whitespace.
	prefix, optsBlock, hasOpts, err := splitReplicationSlotOptionsBlock(args)
	if err != nil {
		return s.writeQueryError(w, errcodes.SyntaxError, err.Error())
	}
	tokens := strings.Fields(prefix)
	if len(tokens) < 2 {
		return s.writeQueryError(w, errcodes.SyntaxError,
			"CREATE_REPLICATION_SLOT requires a slot name and a kind")
	}
	name := unquoteIdent(tokens[0])

	idx := 1
	if strings.EqualFold(tokens[idx], "TEMPORARY") {
		idx++
		if idx >= len(tokens) {
			return s.writeQueryError(w, errcodes.SyntaxError,
				"CREATE_REPLICATION_SLOT TEMPORARY requires PHYSICAL or LOGICAL")
		}
	}
	kind := strings.ToUpper(tokens[idx])
	idx++

	var slotKind xlog.SlotKind
	var plugin string
	var reserveWAL bool
	var legacySnapshot string
	switch kind {
	case "PHYSICAL":
		slotKind = xlog.SlotPhysical
		for idx < len(tokens) {
			if !strings.EqualFold(tokens[idx], "RESERVE_WAL") {
				return s.writeQueryError(w, errcodes.SyntaxError,
					fmt.Sprintf("unexpected token %q after PHYSICAL", tokens[idx]))
			}
			reserveWAL = true
			idx++
		}
	case "LOGICAL":
		slotKind = xlog.SlotLogical
		if idx >= len(tokens) {
			return s.writeQueryError(w, errcodes.SyntaxError,
				"CREATE_REPLICATION_SLOT LOGICAL requires an output plugin name")
		}
		plugin = unquoteIdent(tokens[idx])
		idx++
		if !strings.EqualFold(plugin, "pgoutput") && plugin != "test_decoding" {
			return s.writeQueryError(w, errcodes.FeatureNotSupported,
				fmt.Sprintf("logical output plugin %q is not supported (pgoutput or test_decoding)", plugin))
		}
		// Legacy positional trailing keywords (pre-PG14 grammar):
		// EXPORT_SNAPSHOT | NOEXPORT_SNAPSHOT | USE_SNAPSHOT | TWO_PHASE.
		for idx < len(tokens) {
			opt := strings.ToUpper(tokens[idx])
			switch opt {
			case "EXPORT_SNAPSHOT", "NOEXPORT_SNAPSHOT", "USE_SNAPSHOT", "TWO_PHASE":
				switch opt {
				case "EXPORT_SNAPSHOT":
					legacySnapshot = "export"
				case "NOEXPORT_SNAPSHOT":
					legacySnapshot = "nothing"
				case "USE_SNAPSHOT":
					legacySnapshot = "use"
				}
				idx++
			default:
				return s.writeQueryError(w, errcodes.SyntaxError,
					fmt.Sprintf("unexpected token %q after LOGICAL pgoutput", tokens[idx]))
			}
		}
	default:
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			fmt.Sprintf("CREATE_REPLICATION_SLOT %s is not supported (PHYSICAL or LOGICAL pgoutput)", kind))
	}

	var slotOpts slotOptionValues
	if hasOpts {
		var err error
		if slotOpts, err = parseReplicationSlotOptionValues(optsBlock, slotKind); err != nil {
			return s.writeQueryError(w, errcodes.SyntaxError, err.Error())
		}
		reserveWAL = reserveWAL || slotOpts.reserveWAL
	}
	if slotOpts.snapshot == "" {
		slotOpts.snapshot = legacySnapshot
	}
	if slotOpts.snapshot == "" {
		slotOpts.snapshot = "export"
	}

	// Slot RestartLSN is the LSN at which the consumer will resume
	// reading WAL — the *first byte of the next record*, not the
	// last byte of the current one. WrittenLSN() returns the last
	// appended byte's LSN, so the next record begins at +1. Without
	// the +1, NewRecordIterator's `pos = startLSN-1` would land on
	// the last byte of the previous record and the very first
	// readOneAt() would decode garbage (e.g., rmid=240 from random
	// payload bytes). Same off-by-one M0094-0005 fixed for
	// startStandbyReplayer / StartWalReceiver.
	var startLSN uint64
	if s.cfg.WAL != nil {
		startLSN = s.cfg.WAL.WrittenLSN() + 1
		// A logical slot keeps PG's 0-based positions (restart_lsn /
		// confirmed_flush_lsn = the end of the last record, which is
		// where the next one starts) because they leave the server as
		// such: consistent_point below, pg_replication_slots, and the
		// subscriber's replies, which confirm 0-based positions back
		// into the slot. NewSlotDecoder converts to the iterator's
		// 1-based start. M0149-0040f.
		if slotKind == xlog.SlotLogical {
			startLSN = s.cfg.WAL.WrittenLSN()
		} else {
			// A physical slot reserves at the last checkpoint's redo
			// pointer (ReplicationSlotReserveWal → GetRedoRecPtr), a PG
			// byte LSN like every later value it takes (advance, standby
			// feedback). No iterator starts from it. M0149-0079b.
			var redo1 uint64
			if s.cfg.CheckpointRedoLSN != nil {
				redo1 = s.cfg.CheckpointRedoLSN()
			}
			startLSN = xlog.PhysicalSlotReserveLSN(redo1, s.cfg.WAL.WrittenLSN())
		}
	}
	var slot *xlog.Slot
	if slotKind == xlog.SlotLogical {
		// A logical slot records its plugin and its database's OID, which
		// is what makes it logical in the state file. M0149-0068a,
		// M0149-0125.
		if !dbBound || dbName == "" {
			// CheckLogicalDecodingRequirements (logical.c).
			return s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState,
				"logical decoding requires a database connection")
		}
		if msg := s.walLevelInsufficient(); msg != "" {
			return s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState, msg)
		}
		dbOID, ok := uint32(0), false
		if im, isIM := s.cfg.Catalog.(*catalog.InMemory); isIM {
			dbOID, ok = im.DatabaseDisplayOIDByName(dbName)
		}
		if !ok {
			return s.writeQueryError(w, errcodes.UndefinedDatabase,
				fmt.Sprintf("database \"%s\" does not exist", dbName))
		}
		// The SNAPSHOT action's checks run once the slot name is known to be
		// free (PG creates the slot ephemeral first, so a duplicate name is
		// reported before them). M0149-0069a1.
		if _, gerr := s.cfg.Slots.Get(name); gerr != nil {
			if msg := snapshotActionError(txn, slotOpts.snapshot); msg != "" {
				return s.writeQueryError(w, errcodes.InternalError, msg)
			}
			if slotOpts.snapshot == "use" && s.cfg.WAL != nil {
				// RestoreTransactionSnapshot(SnapBuildInitialSnapshot): the
				// transaction sees exactly the commits before the consistent
				// point.
				lsn, perr := txn.PinSnapshotAt(ctx, s.cfg.WAL.WrittenLSN)
				if ctx.Err() != nil {
					return s.writeQueryError(w, errcodes.QueryCanceled, "canceling statement due to user request")
				}
				if perr != nil {
					return s.writeQueryError(w, errcodes.InternalError, perr.Error())
				}
				startLSN = lsn
			}
		}
		slot, err = s.cfg.Slots.CreateLogical(name, plugin, dbOID, startLSN)
		// Not in recovery: the record would stand where the primary's next one
		// belongs.
		if err == nil && s.cfg.LogStandbySnapshot != nil && !s.inRecovery() {
			err = s.cfg.LogStandbySnapshot()
		}
		if err == nil && s.cfg.WAL != nil {
			// DecodingContextFindStartpoint has read the WAL up to the slot's
			// start, so it is flushed. M0149-0111.
			err = s.cfg.WAL.FlushUpTo(s.cfg.WAL.WrittenLSN())
		}
		if err == nil && s.cfg.OldestSafeDecodingXid != nil {
			// CreateInitDecodingContext: the slot's catalog_xmin.
			if aerr := s.cfg.Slots.AdvanceCatalogXmin(name, uint64(s.cfg.OldestSafeDecodingXid())); aerr == nil {
				if sl, gerr := s.cfg.Slots.Get(name); gerr == nil {
					slot = &sl
				}
			}
		}
		executor.DropReplSlotStats(name)
	} else {
		// Without RESERVE_WAL the slot has no restart_lsn until the first
		// standby reply sets it (CreateReplicationSlot, walsender.c).
		if !reserveWAL {
			startLSN = 0
		}
		slot, err = s.cfg.Slots.Create(name, slotKind, startLSN)
	}
	if err != nil {
		return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
	}
	// CREATE_REPLICATION_SLOT ... (TWO_PHASE): prepared transactions are
	// decoded at their PREPARE from the slot's consistent point on
	// (two_phase_at). M0149-0068a.
	if slotKind == xlog.SlotLogical && slotOpts.twoPhase {
		_ = s.cfg.Slots.SetTwoPhase(name, true, slot.RestartLSN)
	}
	// CREATE_REPLICATION_SLOT ... (FAILOVER): the slot is synchronized to
	// standbys by their slot sync workers. M0149-0038.
	if slotKind == xlog.SlotLogical && slotOpts.failover {
		if err := s.cfg.Slots.SetFailover(name, true); err != nil {
			return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
		}
	}
	// Upstream replies with (slot_name, consistent_point, snapshot_name,
	// output_plugin). For PHYSICAL, snapshot_name and output_plugin
	// are NULL. For LOGICAL, snapshot_name is NULL in v0 and
	// output_plugin echoes the requested plugin. consistent_point is the
	// slot's confirmed_flush, which a physical slot never has: PG sends 0/0
	// with and without RESERVE_WAL. M0149-0078a.
	if err := w.WriteRowDescription([]libpq.FieldDescription{
		{Name: "slot_name", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "consistent_point", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "snapshot_name", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "output_plugin", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
	}); err != nil {
		return err
	}
	var pluginCol []byte
	var consistentPoint uint64
	if slotKind == xlog.SlotLogical {
		pluginCol = []byte(plugin)
		consistentPoint = slot.RestartLSN
	}
	row := [][]byte{
		[]byte(slot.Name),
		[]byte(formatLSN(consistentPoint)),
		nil,
		pluginCol,
	}
	if err := w.WriteDataRow(row); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("CREATE_REPLICATION_SLOT"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// replyAlterReplicationSlot is ALTER_REPLICATION_SLOT slot_name ( option
// [, ...] ) (PG 17+, walsender.c AlterReplicationSlot → ReplicationSlotAlter):
// TWO_PHASE and FAILOVER on a logical slot. A slot in use cannot be
// altered. M0149-0068a.
func (s *Handler) replyAlterReplicationSlot(w *libpq.FrameWriter, args string) error {
	if s.cfg.Slots == nil {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"replication slots are not configured on this server")
	}
	args = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(args), ";"))
	open := strings.Index(args, "(")
	if open < 0 || !strings.HasSuffix(args, ")") {
		return s.writeQueryError(w, errcodes.SyntaxError, "syntax error in ALTER_REPLICATION_SLOT")
	}
	name := unquoteIdent(strings.TrimSpace(args[:open]))
	opts, err := parseReplicationSlotOptionValues(args[open+1:len(args)-1], xlog.SlotLogical)
	if err != nil {
		return s.writeQueryError(w, errcodes.SyntaxError, err.Error())
	}
	slot, err := s.cfg.Slots.Get(name)
	if err != nil {
		return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
	}
	if slot.Kind != xlog.SlotLogical {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			fmt.Sprintf("cannot use %s with a physical replication slot", "ALTER_REPLICATION_SLOT"))
	}
	if slot.Active() {
		err := &xlog.SlotInUseError{Name: name, PID: slot.ActivePID}
		return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
	}
	// ReplicationSlotAlter acquires the slot with error_if_invalid: an
	// invalidated slot cannot be altered. M0149-0039.
	if slot.Invalidated {
		cause := slot.InvalidationCause
		if cause == "" {
			cause = "wal_removed"
		}
		inv := &xlog.SlotInvalidatedError{Name: name, Cause: cause}
		return s.writeQueryError(w, replicationSlotErrCode(inv), inv.Error(),
			libpq.ErrorField{Code: 'D', Value: inv.Detail()})
	}
	// ReplicationSlotAlter in recovery: a synced slot cannot be altered,
	// and failover cannot be enabled on a standby (no sync to a cascading
	// standby). M0149-0072c.
	if s.inRecovery() {
		if slot.Synced {
			return s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState,
				fmt.Sprintf("cannot alter replication slot \"%s\"", name),
				libpq.ErrorField{Code: 'D', Value: syncedSlotDetail})
		}
		if opts.failoverSet && opts.failover {
			return s.writeQueryError(w, errcodes.FeatureNotSupported,
				"cannot enable failover for a replication slot on the standby")
		}
	}
	if opts.twoPhaseSet {
		at := slot.ConfirmedFlushLSN
		if err := s.cfg.Slots.SetTwoPhase(name, opts.twoPhase, at); err != nil {
			return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
		}
	}
	// ReplicationSlotAlter: FAILOVER. M0149-0038.
	if opts.failoverSet {
		if err := s.cfg.Slots.SetFailover(name, opts.failover); err != nil {
			return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
		}
	}
	if err := w.WriteCommandComplete("ALTER_REPLICATION_SLOT"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// replyDropReplicationSlot removes a slot. Argument shape:
// `name [WAIT]`. The optional `WAIT` keyword (block until the slot is
// inactive) is accepted but the v0 implementation refuses to drop an
// active slot rather than blocking — that's adequate for a synchronous
// test harness and avoids tying up a server goroutine indefinitely.
func (s *Handler) replyDropReplicationSlot(w *libpq.FrameWriter, args string) error {
	if s.cfg.Slots == nil {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"replication slots are not configured on this server")
	}
	tokens := strings.Fields(args)
	if len(tokens) == 0 {
		return s.writeQueryError(w, errcodes.SyntaxError,
			"DROP_REPLICATION_SLOT requires a slot name")
	}
	name := unquoteIdent(tokens[0])
	// DROP_REPLICATION_SLOT name WAIT (ReplicationSlotDrop with nowait =
	// false) waits for the slot's current owner to release it instead of
	// failing on an active slot. A dropping subscriber stops its apply
	// worker first, but the publisher's walsender releases the slot only
	// once that connection has wound down. goopg bounds the wait (PG's is
	// interruptible but unbounded): this handler has no client context to
	// notice a vanished client.
	// ReplicationSlotDrop: a synced slot cannot be dropped in recovery.
	// M0149-0072c.
	if s.inRecovery() {
		if slot, err := s.cfg.Slots.Get(name); err == nil && slot.Synced {
			return s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState,
				fmt.Sprintf("cannot drop replication slot \"%s\"", name),
				libpq.ErrorField{Code: 'D', Value: syncedSlotDetail})
		}
	}
	wait := len(tokens) > 1 && strings.EqualFold(tokens[1], "WAIT")
	deadline := time.Now().Add(5 * time.Minute)
	for {
		err := s.cfg.Slots.Drop(name)
		if err == nil {
			break
		}
		if !wait || !errors.Is(err, xlog.ErrSlotInUse) || time.Now().After(deadline) {
			return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := w.WriteCommandComplete("DROP_REPLICATION_SLOT"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// replyReadReplicationSlot serves the upstream READ_REPLICATION_SLOT
// command (PG 15+, walsender.c:ReadReplicationSlot). pg_receivewal issues
// it before START_REPLICATION to learn a physical slot's restart position
// and timeline so it can resume streaming from the right LSN. Argument
// shape is just the slot name.
//
// The result is a single row of three text/int8 columns
// (slot_type, restart_lsn, restart_tli):
//   - slot absent or invalidated  -> all three NULL (upstream returns
//     all-NULL when the slot is not in use);
//   - physical slot               -> ('physical', 'X/X', tli), with
//     restart_lsn/restart_tli NULL when the slot has no reserved LSN;
//   - logical slot                -> feature_not_supported, mirroring
//     upstream's "cannot use READ_REPLICATION_SLOT with a logical
//     replication slot".
func (s *Handler) replyReadReplicationSlot(w *libpq.FrameWriter, args string) error {
	if s.cfg.Slots == nil {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"replication slots are not configured on this server")
	}
	tokens := strings.Fields(args)
	if len(tokens) == 0 {
		return s.writeQueryError(w, errcodes.SyntaxError,
			"READ_REPLICATION_SLOT requires a slot name")
	}
	name := unquoteIdent(tokens[0])

	if err := w.WriteRowDescription([]libpq.FieldDescription{
		{Name: "slot_type", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		{Name: "restart_lsn", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
		// TimeLineID is unsigned, so int8 is used (upstream INT8OID).
		{Name: "restart_tli", TypeOID: oidInt8, TypeSize: 8, TypeModifier: -1, Format: 0},
	}); err != nil {
		return err
	}

	row := [][]byte{nil, nil, nil} // default: slot absent -> all NULL
	slot, err := s.cfg.Slots.Get(name)
	if err == nil && !slot.Invalidated {
		if slot.Kind == xlog.SlotLogical {
			return s.writeQueryError(w, errcodes.FeatureNotSupported,
				"cannot use READ_REPLICATION_SLOT with a logical replication slot")
		}
		row[0] = []byte("physical")
		if slot.RestartLSN != 0 {
			row[1] = []byte(formatLSN(slot.RestartLSN))
			// Reserved slot positions are on the current timeline (M0130-S8).
			row[2] = []byte(formatTimeline(s.currentTimeline()))
		}
	}
	if err := w.WriteDataRow(row); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("READ_REPLICATION_SLOT"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// replyStartReplication validates the START_REPLICATION command,
// flips the connection into CopyBoth streaming mode, and runs the
// walsender loop until the WAL writer is gone, the context is
// cancelled, or the client closes its side. Argument shape:
//
//	START_REPLICATION [SLOT name] PHYSICAL <X/X> [TIMELINE n]
//
// M0130-S8: multi-timeline support. TIMELINE n is accepted for any
// n ≤ current timeline; a future TLI (n > current) is rejected.
//
// `SLOT name`: when present, the named slot is acquired (made active)
// and ConfirmedFlushLSN is advanced as standby status updates
// arrive. When absent the walsender streams without slot-backed WAL
// retention — fine for one-shot test traffic, dangerous in
// production. Upstream behaves identically.
// checkSlotDatabase is CreateDecodingContext's "replication slot %s was
// not created in this database" check: a logical slot's DatabaseOID must
// be the connection's database. A slot with no recorded database (an
// older state file) passes. M0149-0035a.
func (s *Handler) checkSlotDatabase(slotName, dbName string) error {
	if s.cfg.Slots == nil {
		return nil
	}
	sl, err := s.cfg.Slots.Get(slotName)
	if err != nil || sl.Kind != xlog.SlotLogical || sl.DatabaseOID == 0 {
		return nil
	}
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	if oid, ok := im.DatabaseDisplayOIDByName(dbName); ok && oid != sl.DatabaseOID {
		return fmt.Errorf("replication slot \"%s\" was not created in this database", slotName)
	}
	return nil
}

func (s *Handler) replyStartReplication(ctx context.Context, r *libpq.FrameReader, w *libpq.FrameWriter, raw string, appName, dbName string, dbBound bool, pid int32) error {
	if s.cfg.WAL == nil {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"START_REPLICATION requires a configured WAL writer")
	}
	args, err := parseStartReplicationArgs(raw)
	if err != nil {
		return s.writeQueryError(w, errcodes.SyntaxError, err.Error())
	}
	// M0130-S8: validate and resolve timeline. Zero means "current timeline"
	// (the default when the client omits TIMELINE). An explicit TLI must not
	// exceed the current timeline (PG rejects a TLI in the future).
	curTLI := s.currentTimeline()
	if args.Timeline != 0 {
		if args.Timeline > int(curTLI) {
			return s.writeQueryError(w, errcodes.InternalError,
				fmt.Sprintf("requested starting point %d is ahead of the current timeline %d",
					args.Timeline, curTLI))
		}
	}
	// StartReplication: a TIMELINE older than the current one is historic.
	// WAL is streamed only up to the point where this server's history
	// switched off it (tliSwitchPoint over the current timeline's history),
	// and the stream then ends with the next timeline and its start.
	var hist historicTimeline
	if args.Mode != "LOGICAL" && args.Timeline != 0 && uint32(args.Timeline) != curTLI {
		var code errcodes.Code
		var err error
		hist, code, err = s.historicTimeline(uint32(args.Timeline), curTLI, args.StartLSN)
		if err != nil {
			return s.writeQueryError(w, code, err.Error())
		}
	}
	// StartLogicalReplication: CheckLogicalDecodingRequirements comes
	// before the slot is acquired. M0149-0035a.
	if args.Mode == "LOGICAL" && (!dbBound || dbName == "") {
		return s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState,
			"logical decoding requires a database connection")
	}
	if msg := s.walLevelInsufficient(); msg != "" && args.Mode == "LOGICAL" {
		return s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState, msg)
	}
	if args.SlotName != "" {
		if s.cfg.Slots == nil {
			return s.writeQueryError(w, errcodes.FeatureNotSupported,
				"replication slots are not configured on this server")
		}
		if err := s.cfg.Slots.Acquire(args.SlotName, pid); err != nil {
			var inv *xlog.SlotInvalidatedError
			if errors.As(err, &inv) {
				return s.writeQueryError(w, replicationSlotErrCode(err), err.Error(),
					libpq.ErrorField{Code: 'D', Value: inv.Detail()})
			}
			return s.writeQueryError(w, replicationSlotErrCode(err), err.Error())
		}
		defer s.cfg.Slots.Release(args.SlotName, pid)
		// CreateDecodingContext: a logical slot decodes only in the
		// database it was created in.
		if args.Mode == "LOGICAL" {
			if err := s.checkSlotDatabase(args.SlotName, dbName); err != nil {
				return s.writeQueryError(w, errcodes.ObjectNotInPrerequisiteState, err.Error())
			}
		}
	}

	// "If there is nothing to stream, don't even enter COPY mode": the
	// start point is already the end of the historic timeline.
	if hist.set && args.StartLSN >= hist.validUpto {
		return s.endHistoricStreaming(w, hist)
	}

	// Hand the connection over to CopyBoth streaming mode.
	if err := w.WriteCopyBothResponse(0, nil); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}

	// LOGICAL mode runs a separate path that drives the M0008
	// pipeline (`wal.SlotDecoder` + `wal.PgOutput`) and ships
	// pgoutput messages through `'w'` CopyData frames. See
	// docs/design/0008-0004-apply-worker-and-tablesync.md.
	if args.Mode == "LOGICAL" {
		return s.runLogicalWalsender(ctx, r, w, args, appName, dbName, pid)
	}

	walDir := s.cfg.WALDirPath
	if walDir == "" {
		return s.writeQueryError(w, errcodes.FeatureNotSupported,
			"START_REPLICATION requires Config.WALDirPath to be set")
	}
	segSize := s.cfg.WALSegmentSize
	if segSize <= 0 {
		segSize = xlog.WALSegmentSize()
	}

	// The iterator counts from 1.
	it, err := xlog.NewRecordIterator(s.cfg.WAL, walDir, segSize, args.StartLSN+1)
	if err != nil {
		// The CopyBoth stream is already open; report the failure
		// and end the conversation rather than rolling back.
		return s.writeStreamingError(w, errcodes.InternalError, err.Error())
	}
	defer it.Close()
	it.SetFlushedReads(executor.CountWALSenderRead)

	// StartReplication: a standby that holds more WAL than this server has
	// flushed cannot follow it.
	if flushed := s.cfg.WAL.FlushedLSN(); !hist.set && args.StartLSN > flushed {
		return s.writeStreamingError(w, errcodes.InternalError,
			fmt.Sprintf("requested starting point %s is ahead of the WAL flush position of this server %s",
				formatLSN(args.StartLSN), formatLSN(flushed)))
	}

	// Register this walsender into the process-wide observability
	// registry so the pg_stat_replication virtual view can render
	// a live row. Unregister on exit (whether clean or error). The
	// disconnect log fires on every exit path (clean stream end,
	// keepalive write failure, ctx cancel) so an operator scraping
	// for replication churn has a single event name to gate alerts
	// on (`event=walsender_disconnect`).
	var senderHandle *xlog.Sender
	if s.cfg.WalSenders != nil {
		senderHandle = s.cfg.WalSenders.Register(xlog.SenderState{
			PID:             uint32(pid),
			SlotName:        args.SlotName,
			ClientAddr:      walsenderClientAddr(r),
			SentLSN:         args.StartLSN,
			ApplicationName: appName,
		})
		defer s.cfg.WalSenders.Unregister(senderHandle)
	}
	// M0102-0005: forget the standby's last reported progress when the
	// connection drops so a disconnected standby no longer counts toward
	// the FIRST/ANY quorum. Empty appName is harmless (ForgetStandby
	// removes the "" key, which never matches any rule entry).
	s.streams.Add(1)
	defer s.streams.Add(-1)
	// The walsender takes a SyncRep slot (WalSndCtl->walsnds) and frees it
	// on exit, so a disconnected standby no longer counts toward
	// synchronous_standby_names and the next one reuses the lowest slot.
	if s.cfg.SyncRep != nil {
		syncStandby := s.cfg.SyncRep.RegisterStandby(appName)
		defer syncStandby.Release()
		if senderHandle != nil {
			senderHandle.SetSyncStandby(syncStandby)
		}
	}
	defer func() {
		if s.cfg.Logger == nil {
			return
		}
		s.cfg.Logger.Info("walsender disconnect",
			"event", xlog.EventWalsenderDisconnect,
			"slot", args.SlotName,
			"start_lsn", args.StartLSN,
			"primary_written_lsn", s.cfg.WAL.WrittenLSN(),
		)
	}()

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	// handleStandbyCopyData also dispatches into SyncRep when configured;
	// pass appName so the dispatcher can update the per-standby progress
	// row keyed by application_name.
	syncRep := s.cfg.SyncRep

	// Receive-side goroutine: consume CopyData / CopyDone frames from
	// the standby and apply standby-status updates to the slot. The
	// goroutine ends naturally when the connection closes (ReadFrame
	// returns an error) or the streaming context is cancelled.
	// clientSentCopyDone tracks whether the client gracefully ended
	// the stream (e.g. pg_basebackup sending CopyDone); the send loop
	// responds with its own CopyDone+CommandComplete+ReadyForQuery.
	// For continuous streaming (PG standby), the client never sends
	// CopyDone, so no response is sent and the stream stays open.
	clientSentCopyDone := false
	receiveDone := make(chan struct{})
	go func() {
		defer close(receiveDone)
		for {
			f, err := r.ReadFrame()
			if err != nil {
				return
			}
			switch f.Type {
			case libpq.MsgCopyData:
				_ = s.handleStandbyCopyData(args.SlotName, f.Payload, senderHandle, syncRep, appName)
			case libpq.MsgCopyDone:
				clientSentCopyDone = true
				streamCancel()
				return
			case libpq.MsgTerminate:
				streamCancel()
				return
			default:
				// Unknown frame mid-stream — drop it; libpq's
				// walreceiver doesn't send anything else.
			}
		}
	}()

	// Send-side loop: forward contiguous raw WAL chunks as 'w'
	// WAL-data frames, emit periodic keepalives so the standby can advance its
	// progress reporting even when the primary is idle.
	const keepaliveInterval = 10 * time.Second
	keepaliveTimer := time.NewTimer(keepaliveInterval)
	defer keepaliveTimer.Stop()

	chunkCh := make(chan xlog.RawChunk, 1)
	recErrCh := make(chan error, 1)
	go func() {
		for {
			chunk, err := it.NextRaw(streamCtx, maxSendSize)
			if err != nil {
				recErrCh <- err
				return
			}
			select {
			case chunkCh <- chunk:
			case <-streamCtx.Done():
				recErrCh <- streamCtx.Err()
				return
			}
		}
	}()

	// Shutdown (WalSndInitStopping → WalSndDone): once the server has
	// written its shutdown checkpoint it closes Stopping; the walsender then
	// sends whatever WAL is left, waits for the standby to confirm it has
	// flushed it, and ends the stream with CopyDone.
	stopping := s.cfg.Stopping
	draining := false
	var drainExpired <-chan time.Time
	sentPtr := args.StartLSN
	for {
		if draining && sentPtr >= s.cfg.WAL.FlushedLSN() {
			return s.walSndDone(w, senderHandle, sentPtr, receiveDone, streamCancel)
		}
		select {
		case <-stopping:
			stopping = nil
			draining = true
			drainExpired = time.After(10 * time.Second)
			continue
		case <-drainExpired:
			return s.walSndDone(w, senderHandle, sentPtr, receiveDone, streamCancel)
		case <-streamCtx.Done():
			<-receiveDone
			if clientSentCopyDone {
				_ = w.WriteCopyDone()
				_ = w.WriteCommandComplete("START_STREAMING")
				_ = w.ReadyForQuery()
			}
			return nil
		case <-receiveDone:
			if clientSentCopyDone {
				_ = w.WriteCopyDone()
				_ = w.WriteCommandComplete("START_STREAMING")
				_ = w.ReadyForQuery()
			}
			return nil
		case chunk := <-chunkCh:
			// The header's second field is this server's end of WAL
			// (XLogSendPhysical sends SendRqstPtr, the flush position), not
			// the chunk's end; the data's end is StartLSN+len.
			walEnd := max(chunk.EndLSN, s.cfg.WAL.FlushedLSN())
			if hist.set {
				// A historic timeline's WAL ends at its switch point,
				// and SendRqstPtr is that point.
				walEnd = hist.validUpto
				if chunk.StartLSN >= hist.validUpto {
					return s.finishHistoricCopy(w, hist, receiveDone, &clientSentCopyDone, streamCancel)
				}
				if chunk.EndLSN > hist.validUpto {
					chunk.Payload = chunk.Payload[:hist.validUpto-chunk.StartLSN]
					chunk.EndLSN = hist.validUpto
				}
			}
			frame := libpq.EncodeWALData(chunk.StartLSN, walEnd, time.Now().UTC(), chunk.Payload)
			if err := w.WriteCopyData(frame); err != nil {
				streamCancel()
				return err
			}
			if err := w.Flush(); err != nil {
				streamCancel()
				return err
			}
			if senderHandle != nil {
				senderHandle.SetSentLSN(chunk.EndLSN)
			}
			sentPtr = max(sentPtr, chunk.EndLSN)
			if hist.set && chunk.EndLSN >= hist.validUpto {
				return s.finishHistoricCopy(w, hist, receiveDone, &clientSentCopyDone, streamCancel)
			}
			// Reset the keepalive timer — fresh WAL implies the
			// standby has just heard from us.
			if !keepaliveTimer.Stop() {
				select {
				case <-keepaliveTimer.C:
				default:
				}
			}
			keepaliveTimer.Reset(keepaliveInterval)
		case <-keepaliveTimer.C:
			// WalSndKeepalive: the position sent so far.
			frame := libpq.EncodeKeepalive(sentPtr, time.Now().UTC(), false)
			if err := w.WriteCopyData(frame); err != nil {
				streamCancel()
				return err
			}
			if err := w.Flush(); err != nil {
				streamCancel()
				return err
			}
			keepaliveTimer.Reset(keepaliveInterval)
		case err := <-recErrCh:
			if errors.Is(err, context.Canceled) || errors.Is(err, xlog.ErrClosed) {
				<-receiveDone
				if clientSentCopyDone {
					_ = w.WriteCopyDone()
					_ = w.WriteCommandComplete("START_STREAMING")
					_ = w.ReadyForQuery()
				}
				return nil
			}
			streamCancel()
			// Do NOT block on <-receiveDone here. The receiver goroutine is
			// blocked inside r.ReadFrame() — a blocking network read that
			// cannot be interrupted by context cancellation. Waiting for it
			// while the WAL iterator has already failed creates a livelock:
			// the receiver waits for the client to send CopyDone, the client
			// waits for the server to send keepalives or data, and the server
			// (this goroutine) never sends them because it exited the select.
			// Instead, return immediately and let the deferred connection close
			// (when handleConn exits) unblock the receiver via an EOF read.
			return s.writeStreamingError(w, errcodes.InternalError, err.Error())
		}
	}
}

// maxSendSize is MAX_SEND_SIZE.
const maxSendSize = 16 * xlog.XLOGBlockSize

// historicTimeline is StartReplication's sendTimeLineIsHistoric state: the
// requested timeline's WAL ends at validUpto, where nextTLI begins.
type historicTimeline struct {
	set       bool
	validUpto uint64
	nextTLI   uint32
}

// historicTimeline resolves a START_REPLICATION TIMELINE older than the
// current one: tliSwitchPoint over the current timeline's history file
// gives the end of the requested timeline and the timeline that follows it.
// The errors are StartReplication's (55000) and tliSwitchPoint's (an
// elog-style ERROR, XX000).
func (s *Handler) historicTimeline(tli, curTLI uint32, startLSN uint64) (historicTimeline, errcodes.Code, error) {
	entries, err := xlog.ReadHistory(s.cfg.WALDirPath, curTLI)
	if err != nil {
		return historicTimeline{}, errcodes.InternalError, err
	}
	for i, e := range entries {
		if e.TLI != tli {
			continue
		}
		next := curTLI
		if i+1 < len(entries) {
			next = entries[i+1].TLI
		}
		if e.SwitchLSN < startLSN {
			return historicTimeline{}, errcodes.ObjectNotInPrerequisiteState, fmt.Errorf("requested starting point %s on timeline %d is not in this server's history: This server's history forked from timeline %d at %s.",
				formatLSN(startLSN), tli, tli, formatLSN(e.SwitchLSN))
		}
		return historicTimeline{set: true, validUpto: e.SwitchLSN, nextTLI: next}, "", nil
	}
	return historicTimeline{}, errcodes.InternalError, fmt.Errorf("requested timeline %d is not in this server's history", tli)
}

// finishHistoricCopy ends a historic timeline's stream once its switch
// point has been sent, as XLogSendPhysical and WalSndLoop do: CopyDone,
// then wait for the client's CopyDone (libpqrcv_endstreaming), then the
// next-timeline result set.
func (s *Handler) finishHistoricCopy(w *libpq.FrameWriter, hist historicTimeline, receiveDone <-chan struct{}, clientSentCopyDone *bool, streamCancel context.CancelFunc) error {
	if err := w.WriteCopyDone(); err != nil {
		streamCancel()
		return err
	}
	if err := w.Flush(); err != nil {
		streamCancel()
		return err
	}
	<-receiveDone
	streamCancel()
	if !*clientSentCopyDone {
		return nil // the client went away
	}
	return s.endHistoricStreaming(w, hist)
}

// endHistoricStreaming sends StartReplication's closing result set for a
// historic timeline — one row of next_tli (int8) and next_tli_startpos
// (text) — then CommandComplete START_STREAMING.
func (s *Handler) endHistoricStreaming(w *libpq.FrameWriter, hist historicTimeline) error {
	if err := w.WriteRowDescription([]libpq.FieldDescription{
		{Name: "next_tli", TypeOID: oidInt8, TypeSize: 8, TypeModifier: -1, Format: 0},
		{Name: "next_tli_startpos", TypeOID: oidText, TypeSize: -1, TypeModifier: -1, Format: 0},
	}); err != nil {
		return err
	}
	if err := w.WriteDataRow([][]byte{
		[]byte(strconv.FormatUint(uint64(hist.nextTLI), 10)),
		[]byte(formatLSN(hist.validUpto)),
	}); err != nil {
		return err
	}
	if err := w.WriteCommandComplete("START_STREAMING"); err != nil {
		return err
	}
	return w.ReadyForQuery()
}

// handleStandbyCopyData decodes a client-side CopyData payload and
// applies the relevant slot advance. Errors are swallowed (logged at
// debug elsewhere) — a malformed status frame should not kill the
// stream. When a senderHandle is supplied the standby-reported LSNs
// are also pushed into the observability registry so
// pg_stat_replication renders write_lsn / flush_lsn / replay_lsn.
func (s *Handler) handleStandbyCopyData(slotName string, payload []byte, senderHandle *xlog.Sender, syncRep *xlog.SyncRep, appName string) error {
	return s.handleStandbyCopyDataCapped(slotName, payload, senderHandle, syncRep, appName, nil)
}

// handleStandbyCopyDataCapped is handleStandbyCopyData for a logical slot
// when restartCap is non-nil: the flush feedback moves confirmed_flush_lsn,
// and restart_lsn only as far as restartCap(flush) (Slots.AdvanceLogicalFeedback).
func (s *Handler) handleStandbyCopyDataCapped(slotName string, payload []byte, senderHandle *xlog.Sender, syncRep *xlog.SyncRep, appName string, restartCap func(flush uint64) uint64) error {
	parsed, kind, err := libpq.DecodeReplicationMessage(payload)
	if err != nil {
		return err
	}
	if kind == libpq.ReplMsgStandbyStatus {
		st := parsed.(*libpq.StandbyStatusUpdate)
		if slotName != "" && s.cfg.Slots != nil {
			if restartCap != nil {
				_ = s.cfg.Slots.AdvanceLogicalFeedback(slotName, st.FlushLSN, restartCap(st.FlushLSN))
			} else {
				_ = s.cfg.Slots.AdvanceConfirmedFlushLSN(slotName, st.FlushLSN)
			}
		}
		if senderHandle != nil {
			senderHandle.ApplyStandbyStatus(st.WriteLSN, st.FlushLSN, st.ApplyLSN)
		}
		// M0102-0005: feed the SyncRep wait primitive so any commit
		// blocking on this standby gets released as soon as the
		// acknowledged LSN reaches the commit target.
		if h := senderHandle.SyncStandby(); h != nil {
			h.Update(st.WriteLSN, st.FlushLSN, st.ApplyLSN)
		} else if syncRep != nil && appName != "" {
			syncRep.UpdateStandbyProgress(appName, st.WriteLSN, st.FlushLSN, st.ApplyLSN)
		}
	}
	if kind == libpq.ReplMsgHotStandbyFeedback {
		hs := parsed.(*libpq.HotStandbyFeedback)
		s.processHSFeedback(slotName, hs)
	}
	return nil
}

// processHSFeedback is ProcessStandbyHSFeedbackMessage for a physical slot:
// the standby's reported xmin and catalog_xmin become the slot's
// (PhysicalReplicationSlotNewXmin), so pg_replication_slots shows them and
// the vacuum horizon (Slots.MinXmin via the transaction manager) keeps the
// row versions the standby's queries still need. A value that is not a
// normal xid (< FirstNormalTransactionId) is stored as invalid; both invalid
// — the standby turned hot_standby_feedback off — clears the slot's
// horizon. M0149-0077i.
func (s *Handler) processHSFeedback(slotName string, hs *libpq.HotStandbyFeedback) {
	if slotName == "" || s.cfg.Slots == nil {
		return
	}
	normal := func(x uint32) uint64 {
		if x < 3 { // FirstNormalTransactionId
			return 0
		}
		return uint64(x)
	}
	_ = s.cfg.Slots.SetPhysicalXmins(slotName, normal(hs.Xmin), normal(hs.CatalogXmin))
}

// walSndDone is WalSndDone: with all WAL sent, wait (bounded, like
// wal_sender_timeout) until the standby reports it has flushed up to
// sentPtr, then end the COPY stream so the standby sees a clean end of
// streaming rather than a dropped connection.
func (s *Handler) walSndDone(w *libpq.FrameWriter, senderHandle *xlog.Sender, sentPtr uint64, receiveDone <-chan struct{}, streamCancel context.CancelFunc) error {
	// WalSndDone asks for a reply (WalSndKeepalive(true, …)) so the standby
	// reports its flush now instead of at its next status interval.
	// It asks again, as WalSndDone does after a reply: the first one may be
	// from before the standby's flush.
	deadline := time.Now().Add(10 * time.Second)
	for i := 0; senderHandle != nil && senderHandle.FlushLSN() < sentPtr && time.Now().Before(deadline); i++ {
		if i%10 == 0 {
			if err := w.WriteCopyData(libpq.EncodeKeepalive(sentPtr, time.Now().UTC(), true)); err == nil {
				_ = w.Flush()
			}
		}
		select {
		case <-receiveDone:
			streamCancel()
			return nil
		case <-time.After(10 * time.Millisecond):
		}
	}
	err := w.WriteCopyDone()
	if err == nil {
		err = w.Flush()
	}
	streamCancel()
	if err != nil {
		return err
	}
	return ErrWalSndDone
}

// walsenderClientAddr returns a best-effort `host:port` string for
// the standby connection backing this walsender. The frame reader
// doesn't expose its underlying net.Conn, so v0 reports "" and the
// pg_stat_replication.client_addr column ends up blank. A future
// loop can plumb the connection's RemoteAddr through Server.handleConn
// to fill this in.
func walsenderClientAddr(_ *libpq.FrameReader) string {
	return ""
}

// writeStreamingError emits an ErrorResponse on a CopyBoth-mode
// connection. Upstream's walsender does the same: error mid-stream
// goes via a regular error frame, and the standby treats it as a
// terminal disconnect.
func (s *Handler) writeStreamingError(w *libpq.FrameWriter, code errcodes.Code, msg string) error {
	return s.writeQueryError(w, code, msg)
}

// startReplicationArgs is the parsed form of the SQL command body.
type startReplicationArgs struct {
	SlotName string
	StartLSN uint64
	Timeline int
	// Mode is "PHYSICAL" or "LOGICAL". Empty defaults to
	// "PHYSICAL" — older clients omit the keyword and assume
	// physical mode.
	Mode string
	// Options carries the parsed `(key 'value' [, ...])` block
	// after the LSN in LOGICAL mode. Keys are lower-cased.
	// pgoutput consumes `proto_version` and `publication_names`.
	Options map[string]string
}

// parseStartReplicationArgs handles upstream's grammar:
//
//	START_REPLICATION [SLOT name] PHYSICAL X/X [TIMELINE n]
//	START_REPLICATION SLOT name LOGICAL X/X [( "key" 'value' [, ...] )]
//
// Tokens are case-insensitive for keywords. LSNs are upstream's
// `X/X` hex pair. The LOGICAL option block follows libpq's
// quoted-pair shape verbatim.
func parseStartReplicationArgs(raw string) (startReplicationArgs, error) {
	// Strip a trailing semicolon if present (libpq sends none,
	// but psql copy/paste adds one).
	raw = strings.TrimSpace(raw)
	raw = strings.TrimRight(raw, ";")

	// Split off the optional `(...)` option block first so the
	// keyword/LSN fields-scan stays simple.
	var optionsRaw string
	if i := strings.Index(raw, "("); i >= 0 {
		j := strings.LastIndex(raw, ")")
		if j <= i {
			return startReplicationArgs{}, errors.New("START_REPLICATION: unmatched '(' in options")
		}
		optionsRaw = raw[i+1 : j]
		raw = strings.TrimSpace(raw[:i])
	}

	tokens := strings.Fields(raw)
	if len(tokens) == 0 || !strings.EqualFold(tokens[0], "START_REPLICATION") {
		return startReplicationArgs{}, errors.New("START_REPLICATION: unexpected verb")
	}
	tokens = tokens[1:]
	var out startReplicationArgs
	if len(tokens) >= 2 && strings.EqualFold(tokens[0], "SLOT") {
		out.SlotName = unquoteIdent(tokens[1])
		tokens = tokens[2:]
	}
	if len(tokens) == 0 {
		return startReplicationArgs{}, errors.New("START_REPLICATION: missing PHYSICAL/LOGICAL keyword")
	}
	modeKeywordPresent := true
	switch {
	case strings.EqualFold(tokens[0], "PHYSICAL"):
		out.Mode = "PHYSICAL"
	case strings.EqualFold(tokens[0], "LOGICAL"):
		out.Mode = "LOGICAL"
		if out.SlotName == "" {
			return startReplicationArgs{}, errors.New("START_REPLICATION LOGICAL requires SLOT name")
		}
	case isLSNToken(tokens[0]):
		out.Mode = "PHYSICAL"
		modeKeywordPresent = false
	default:
		return startReplicationArgs{}, fmt.Errorf("START_REPLICATION: unknown mode %q", tokens[0])
	}
	if modeKeywordPresent {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return startReplicationArgs{}, errors.New("START_REPLICATION: missing start LSN")
	}
	lsn, err := parseLSN(tokens[0])
	if err != nil {
		return startReplicationArgs{}, err
	}
	out.StartLSN = lsn
	tokens = tokens[1:]
	if len(tokens) >= 2 && strings.EqualFold(tokens[0], "TIMELINE") {
		tl, err := strconv.Atoi(tokens[1])
		if err != nil {
			return startReplicationArgs{}, fmt.Errorf("START_REPLICATION: invalid TIMELINE %q", tokens[1])
		}
		out.Timeline = tl
	}
	if optionsRaw != "" {
		opts, err := parseStartReplicationOptions(optionsRaw)
		if err != nil {
			return startReplicationArgs{}, err
		}
		out.Options = opts
	}
	return out, nil
}

func isLSNToken(token string) bool {
	_, err := parseLSN(token)
	return err == nil
}

// parseStartReplicationOptions parses libpq's pgoutput-style
// option block: `"key" 'value' [, "key" 'value' ...]`. Keys
// are lower-cased; values are unquoted single-quoted strings.
func parseStartReplicationOptions(raw string) (map[string]string, error) {
	out := map[string]string{}
	parts := splitStartReplicationOptionList(raw)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// "key" 'value' — find the value as the part after the
		// last whitespace, since key may be quoted with embedded
		// underscores.
		spaceIdx := strings.LastIndexAny(p, " \t")
		if spaceIdx <= 0 {
			return nil, fmt.Errorf("START_REPLICATION: malformed option %q", p)
		}
		key := strings.TrimSpace(p[:spaceIdx])
		val := strings.TrimSpace(p[spaceIdx+1:])
		key = strings.Trim(key, "\"")
		val = strings.Trim(val, "'")
		out[strings.ToLower(key)] = val
	}
	return out, nil
}

// splitStartReplicationOptionList splits on commas that are not
// inside single-quoted strings.
func splitStartReplicationOptionList(raw string) []string {
	var out []string
	inQuote := false
	start := 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\'':
			inQuote = !inQuote
		case ',':
			if !inQuote {
				out = append(out, raw[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, raw[start:])
	return out
}

// splitReplicationSlotOptionsBlock locates an optional trailing
// parenthesised options list in a CREATE_REPLICATION_SLOT args string.
// Returns the prefix (everything before the `(`), the content between
// the parens (excluding the parens themselves), and whether an options
// list was present. The opening paren must appear outside any
// single-quoted string and only after the slot-kind keywords (the
// prefix tokens never contain `(` or `'` so the scan can be linear).
// An unbalanced or mid-string paren returns an error.
func splitReplicationSlotOptionsBlock(args string) (prefix, opts string, has bool, err error) {
	depth := 0
	inQuote := false
	openIdx := -1
	for i := 0; i < len(args); i++ {
		c := args[i]
		switch c {
		case '\'':
			if !inQuote {
				inQuote = true
			} else if i+1 < len(args) && args[i+1] == '\'' {
				// SQL doubled single-quote escape inside a string.
				i++
			} else {
				inQuote = false
			}
		case '(':
			if inQuote {
				continue
			}
			if depth == 0 {
				openIdx = i
			}
			depth++
		case ')':
			if inQuote {
				continue
			}
			if depth == 0 {
				return "", "", false, fmt.Errorf("CREATE_REPLICATION_SLOT: unmatched ')' in options")
			}
			depth--
			if depth == 0 {
				tail := strings.TrimSpace(args[i+1:])
				if tail != "" {
					return "", "", false, fmt.Errorf("CREATE_REPLICATION_SLOT: unexpected trailing tokens %q after options", tail)
				}
				return strings.TrimSpace(args[:openIdx]), args[openIdx+1 : i], true, nil
			}
		}
	}
	if depth != 0 {
		return "", "", false, fmt.Errorf("CREATE_REPLICATION_SLOT: options list missing closing ')'")
	}
	if inQuote {
		return "", "", false, fmt.Errorf("CREATE_REPLICATION_SLOT: unterminated single-quoted string")
	}
	return args, "", false, nil
}

// parseReplicationSlotOptions parses the comma-separated option list
// from the parenthesised form of CREATE_REPLICATION_SLOT (PG14+ shape):
//
//	(option [value] [, ...])
//
// Each option is a single keyword followed optionally by a value. The
// value can be a single-quoted string, an unquoted identifier
// (typically `true`/`false`), or an integer. Recognised options:
//
//	SNAPSHOT { 'export' | 'use' | 'nothing' } — snapshot disposition.
//	  goopg has no snapshot exporter yet, so all three values are
//	  no-ops and snapshot_name is returned NULL regardless.
//	TWO_PHASE [ boolean ]   — two-phase commit decoding (no-op).
//	RESERVE_WAL [ boolean ] — PHYSICAL only: reserve WAL at creation.
//	FAILOVER [ boolean ]    — PG17+ failover slots (M0149-0038).
//
// Unknown options return a syntax error so future probe rungs surface
// loudly. RESERVE_WAL is rejected on LOGICAL slots and FAILOVER on
// PHYSICAL — both match upstream's parse_create_replication_slot.
func parseReplicationSlotOptions(raw string, kind xlog.SlotKind) error {
	_, err := parseReplicationSlotOptionValues(raw, kind)
	return err
}

// slotOptionValues are the CREATE / ALTER_REPLICATION_SLOT options goopg
// acts on. M0149-0068a.
type slotOptionValues struct {
	// snapshot is the SNAPSHOT action: "export" (the default), "use" or
	// "nothing" (parse_create_replication_slot_options).
	snapshot              string
	twoPhase, twoPhaseSet bool
	failover, failoverSet bool
	reserveWAL            bool
}

// parseSlotBool reads the value of the named boolean option; no value means
// true (defGetBoolean).
func parseSlotBool(name, val string) (bool, error) {
	switch strings.ToLower(strings.Trim(val, "'")) {
	case "", "true", "on", "1":
		return true, nil
	case "false", "off", "0":
		return false, nil
	}
	return false, fmt.Errorf("%s requires a Boolean value", strings.ToLower(name))
}

// parseReplicationSlotOptionValues is parseReplicationSlotOptions keeping
// the TWO_PHASE / FAILOVER / RESERVE_WAL values.
func parseReplicationSlotOptionValues(raw string, kind xlog.SlotKind) (slotOptionValues, error) {
	var out slotOptionValues
	parts := splitStartReplicationOptionList(raw)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// Split into name + optional value. The name is a single
		// keyword (no whitespace, no quotes); the value, if present,
		// follows after whitespace.
		name := p
		val := ""
		if i := strings.IndexAny(p, " \t"); i >= 0 {
			name = strings.TrimSpace(p[:i])
			val = strings.TrimSpace(p[i+1:])
		}
		key := strings.ToUpper(name)
		switch key {
		case "SNAPSHOT":
			if val == "" {
				return out, fmt.Errorf("CREATE_REPLICATION_SLOT: SNAPSHOT requires a value")
			}
			v := strings.ToLower(strings.Trim(val, "'"))
			switch v {
			case "export", "use", "nothing":
				out.snapshot = v
			default:
				return out, fmt.Errorf("CREATE_REPLICATION_SLOT: SNAPSHOT %q not recognised (export|use|nothing)", v)
			}
		case "TWO_PHASE":
			b, err := parseSlotBool(name, val)
			if err != nil {
				return out, err
			}
			out.twoPhase, out.twoPhaseSet = b, true
		case "RESERVE_WAL":
			if kind == xlog.SlotLogical {
				return out, fmt.Errorf("CREATE_REPLICATION_SLOT: RESERVE_WAL is not valid for LOGICAL slots")
			}
			b, err := parseSlotBool(name, val)
			if err != nil {
				return out, err
			}
			out.reserveWAL = b
		case "FAILOVER":
			if kind == xlog.SlotPhysical {
				return out, fmt.Errorf("CREATE_REPLICATION_SLOT: FAILOVER is not valid for PHYSICAL slots")
			}
			b, err := parseSlotBool(name, val)
			if err != nil {
				return out, err
			}
			out.failover, out.failoverSet = b, true
		default:
			return out, fmt.Errorf("CREATE_REPLICATION_SLOT: unrecognised option %q", name)
		}
	}
	return out, nil
}

// currentTimeline is the timeline the server is writing WAL on — the WAL
// writer's, which a promotion moves (walsender.c reports
// GetWALInsertionTimeLine), else the configured one read at startup;
// zero reads as timeline 1. Config.Timeline alone stayed on the old
// timeline after an in-process promotion.
func (s *Handler) currentTimeline() uint32 {
	tli := s.cfg.Timeline
	if s.cfg.WAL != nil {
		if w := s.cfg.WAL.TimelineID(); w != 0 {
			tli = w
		}
	}
	if tli == 0 {
		tli = 1
	}
	return tli
}

// formatTimeline returns the TLI as a decimal string for the IDENTIFY_SYSTEM
// timeline column (int4, text format). Zero means "not configured" — we report
// TLI=1 as the default.
func formatTimeline(tli uint32) string {
	if tli == 0 {
		return "1"
	}
	return strconv.FormatUint(uint64(tli), 10)
}

// unquoteIdent strips wrapping double quotes if present; otherwise
// returns the input verbatim. Matches the way replication-protocol
// clients send slot names ("primary" vs primary).
func unquoteIdent(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// replicationSlotErrCode maps wal.ErrSlot* sentinels to upstream-
// aligned SQLSTATEs the wire ErrorResponse should advertise.
func replicationSlotErrCode(err error) errcodes.Code {
	switch {
	case errors.Is(err, xlog.ErrSlotExists):
		return errcodes.DuplicateObject
	case errors.Is(err, xlog.ErrSlotNotFound):
		return errcodes.UndefinedObject
	case errors.Is(err, xlog.ErrSlotInUse):
		return errcodes.ObjectInUse
	case errors.Is(err, xlog.ErrSlotInvalidName):
		return errcodes.InvalidParameterValue
	case errors.Is(err, xlog.ErrSlotInvalidated):
		return errcodes.ObjectNotInPrerequisiteState
	}
	return errcodes.InternalError
}

// standbyWalLevelMsg is CheckLogicalDecodingRequirements' error on a standby
// whose primary runs below wal_level logical (logical.c).
const standbyWalLevelMsg = `logical decoding on standby requires "wal_level" >= "logical" on the primary`

// syncedSlotDetail is the errdetail slot.c and logical.c give for a synced
// slot a user may not decode, alter or drop.
const syncedSlotDetail = "This replication slot is being synchronized from the primary server."

// inRecovery is RecoveryInProgress().
func (s *Handler) inRecovery() bool {
	return s.cfg.IsStandby != nil && s.cfg.IsStandby()
}

// walLevelInsufficient is CheckLogicalDecodingRequirements' wal_level tests:
// the error message, or "" when logical decoding can run.
func (s *Handler) walLevelInsufficient() string {
	if s.cfg.WalLevel != "" && !strings.EqualFold(s.cfg.WalLevel, "logical") {
		return `logical decoding requires "wal_level" >= "logical"`
	}
	if s.cfg.StandbyWalLevelInsufficient != nil && s.cfg.StandbyWalLevelInsufficient() {
		return standbyWalLevelMsg
	}
	return ""
}

// replicationCommandWords are the first keywords replication_scanner_is_
// replication_command (repl_scanner.l) takes for a replication command; any
// other statement on a walsender connection is SQL.
var replicationCommandWords = []string{"IDENTIFY_SYSTEM", "BASE_BACKUP", "START_REPLICATION",
	"CREATE_REPLICATION_SLOT", "DROP_REPLICATION_SLOT", "ALTER_REPLICATION_SLOT",
	"READ_REPLICATION_SLOT", "TIMELINE_HISTORY", "UPLOAD_MANIFEST", "SHOW"}

// logReplicationCommand is exec_replication_command's "received replication
// command: %s" (walsender.c), at LOG when log_replication_commands is on; PG
// logs it at DEBUG1 otherwise, which goopg does not print. SQL sent over a
// database walsender is not a replication command and is not logged.
// M0150-0098.
func (s *Handler) logReplicationCommand(cmd, upper string) {
	if s.cfg.Setting == nil {
		return
	}
	if v, ok := s.cfg.Setting("log_replication_commands"); !ok || v != "on" {
		return
	}
	word := upper
	if i := strings.IndexAny(word, " \t\r\n("); i >= 0 {
		word = word[:i]
	}
	for _, w := range replicationCommandWords {
		if word == w {
			s.logger().Info("received replication command: " + cmd)
			return
		}
	}
}
