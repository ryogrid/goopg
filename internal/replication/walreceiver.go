// Standby-side walreceiver: connects to a primary, opens a
// replication-mode session, issues START_REPLICATION, and persists
// each received WAL byte stream into the local WAL writer.
//
// The walreceiver is the standby's mirror of the primary's walsender.
// It speaks the same v3 wire protocol via internal/protocol's
// FrameReader/Writer — no third-party libpq dependency. WAL records
// arriving as `'w'` CopyData payloads are unwrapped and written into
// the local writer. PostgreSQL physical replication forwards raw WAL
// stream bytes, including page headers and record framing, so those
// chunks must be preserved verbatim. goopg's native walsender still
// forwards decoded record payloads, so the standby re-encodes those
// through the normal Append path.
//
// Status updates on the back-channel: every
// `wal_receiver_status_interval` (default 10s, mirroring upstream)
// the receiver emits an `'r'` standby-status CopyData with its
// current ApplyLSN. The primary uses these to advance the
// corresponding slot's `confirmed_flush_lsn`.
//
// This file also carries the standby-side launcher (StartWalReceiver — the
// reconnect-with-backoff loop upstream keeps in walreceiver.c's
// WalReceiverMain) and the `primary_conninfo` parsing that upstream splits
// into libpqwalreceiver.c's libpqrcv_connect.
//
// See docs/design/0005-0001-streaming-replication-architecture.md.
package replication

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// WalReceiverConfig parameterises a single walreceiver session.
type WalReceiverConfig struct {
	// PrimaryAddr is `host:port` of the upstream primary's listener.
	PrimaryAddr string

	// User identifies the role on the primary. Replication
	// connections still authenticate; v0 ships trust by default
	// so any non-empty user works.
	User string

	// SlotName, when non-empty, names the physical replication
	// slot to acquire on the primary. The slot must already
	// exist (a future loop adds CREATE_REPLICATION_SLOT-on-startup
	// for the convenience case).
	SlotName string

	// StartLSN is the starting position for the stream. 0 means
	// "from the beginning" (matches upstream's `0/0` shorthand).
	StartLSN uint64

	// WAL is the local WAL writer where received records land.
	WAL *xlog.Writer

	// StatusInterval throttles standby-status updates. Zero falls
	// back to 10s, matching upstream's default
	// `wal_receiver_status_interval`.
	StatusInterval time.Duration
	// StatusIntervalFunc is asked again and again and comes before
	// StatusInterval; 0 is only to answer the primary's requests.
	StatusIntervalFunc func() time.Duration

	// DialTimeout caps how long Connect blocks on the TCP dial +
	// startup handshake. Zero falls back to 10s.
	DialTimeout time.Duration

	// Receivers, when set, is the process-wide observability
	// registry the receiver registers itself into so
	// pg_stat_wal_receiver renders a row. nil makes registration a
	// no-op (suitable for unit tests that don't care about
	// observability).
	Receivers *xlog.Receivers

	// Activity, when set, is the pg_stat_activity registry: the receiver
	// holds the walreceiver's background slot while it streams, with the
	// pid pg_stat_wal_receiver shows. M0149-0078f.
	Activity *activity.Registry

	// Conninfo is the original conninfo string the start-up code
	// parsed before constructing PrimaryAddr. Stored verbatim in
	// pg_stat_wal_receiver.conninfo so operators can see what was
	// configured. Empty falls back to PrimaryAddr.
	Conninfo string

	// ApplicationName, when non-empty, is sent as the
	// `application_name` startup parameter so the primary can
	// identify this standby for `synchronous_standby_names`
	// matching (M0102-0005). Empty disables sync-replication
	// participation — the standby still streams, just async.
	ApplicationName string

	// ApplyLSNFunc, when non-nil, is consulted by sendStatus to
	// report the standby's apply LSN. Distinct from the
	// receive/append LSN: apply lags when a replay backlog exists.
	// nil reports the flushed position.
	ApplyLSNFunc func() uint64

	// ForceReply asks for a reply at once: the replay of a commit that its
	// committer waits for has moved ApplyLSNFunc (WalRcvForceReply). nil is
	// never ready.
	ForceReply <-chan struct{}

	// HSFeedbackFunc, when non-nil, reports hot_standby_feedback (read per
	// call, so a reload takes effect) and the standby's replication
	// horizons (GetReplicationHorizons). The receiver sends them upstream
	// in an 'h' message with each status update. M0149-0077i.
	HSFeedbackFunc func() (on bool, xmin, catalogXmin uint32)

	// SSLMode is the libpq sslmode requested in primary_conninfo.
	// Empty is treated as libpq's "prefer" default. goopg has no TLS
	// implementation, so "disable"/"allow"/"prefer" all connect in
	// plaintext (matching what "prefer" would negotiate down to
	// against any server that doesn't speak SSL); "require",
	// "verify-ca", and "verify-full" are rejected by DialWalReceiver
	// instead of silently downgrading to plaintext, since that would
	// defeat the operator's explicit encryption requirement.
	SSLMode string

	// SystemID is the standby's own pg_control system identifier.
	// IDENTIFY_SYSTEM's systemid must equal it, as WalReceiverMain
	// requires ("database system identifier differs between the primary
	// and standby"). Zero skips the comparison, for callers without a
	// pg_control (in-process tests).
	SystemID uint64

	// StartTLI is the timeline streaming starts on — WalReceiverMain's
	// startpointTLI, sent as START_REPLICATION's TIMELINE and checked
	// against the primary's timeline. Zero means the local WAL writer's
	// timeline.
	StartTLI uint32

	// WALDir is the standby's pg_wal, where the history files of the
	// timelines between StartTLI and the primary's are written when
	// missing (WalRcvFetchTimeLineHistoryFiles). Empty skips the fetch.
	WALDir string
}

// WalReceiver is the standby-side replication client. Construct via
// `DialWalReceiver` (which performs the TCP dial + startup
// handshake), then call `Run(ctx)` to drain WAL until the context is
// cancelled or the connection breaks.
type WalReceiver struct {
	cfg    WalReceiverConfig
	conn   net.Conn
	r      *libpq.FrameReader
	w      *libpq.FrameWriter
	mu     sync.Mutex
	closed bool

	// applyLSN tracks the last record successfully Append'd to the
	// local writer. Re-read by the status-update goroutine via the
	// writer's own WrittenLSN(), but we cache for a tiny perf win
	// and to make the test surface predictable.
	applyLSN uint64

	// monHandle is the observability registry handle this receiver
	// publishes progress through. nil when cfg.Receivers was unset
	// (in which case all the SetReceivedLSN / MarkMessageReceived
	// calls become no-ops via the nil-check helpers below).
	monHandle *xlog.Receiver

	// activityPID is the pid of the walreceiver's pg_stat_activity row,
	// empty when it holds none.
	activityPID string

	// primaryHasStandbyXmin is walreceiver.c's primary_has_standby_xmin:
	// the last 'h' message carried a valid horizon, so turning
	// hot_standby_feedback off must still send one message clearing it.
	primaryHasStandbyXmin bool

	// sentWrite and sentFlush are the positions of the last reply.
	sentWrite, sentFlush uint64

	// primaryTLI is the primary's timeline IDENTIFY_SYSTEM reported.
	primaryTLI uint32
}

// checkSSLMode rejects sslmode values that promise encryption goopg
// cannot deliver. goopg has no TLS implementation, so a replication
// connection is always plaintext; "disable"/"allow"/"prefer" (and
// unset, which libpq defaults to "prefer") accept that transparently,
// matching what those modes would negotiate down to against any real
// server that doesn't speak SSL. "require"/"verify-ca"/"verify-full"
// are refused instead of silently connecting in plaintext, since that
// would defeat an operator's explicit encryption requirement.
func checkSSLMode(mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "disable", "allow", "prefer":
		return nil
	case "require", "verify-ca", "verify-full":
		return fmt.Errorf("walreceiver: sslmode=%s requires TLS, which goopg does not yet implement (use disable, allow, or prefer)", mode)
	default:
		return fmt.Errorf("walreceiver: invalid sslmode value %q", mode)
	}
}

// DialWalReceiver opens the TCP connection, performs the v3 startup
// handshake with `replication=true`, optionally consumes the auth /
// parameter status / ReadyForQuery handshake, then issues
// `START_REPLICATION` and confirms the `CopyBothResponse`. The
// returned receiver is ready for `Run`.
func DialWalReceiver(ctx context.Context, cfg WalReceiverConfig) (*WalReceiver, error) {
	if cfg.PrimaryAddr == "" {
		return nil, errors.New("walreceiver: PrimaryAddr is required")
	}
	if cfg.WAL == nil {
		return nil, errors.New("walreceiver: WAL is required")
	}
	if cfg.User == "" {
		cfg.User = "postgres"
	}
	if cfg.StatusInterval <= 0 {
		cfg.StatusInterval = 10 * time.Second
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	if err := checkSSLMode(cfg.SSLMode); err != nil {
		return nil, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, cfg.DialTimeout)
	defer cancel()
	d := net.Dialer{}
	conn, err := d.DialContext(dialCtx, "tcp", cfg.PrimaryAddr)
	if err != nil {
		return nil, fmt.Errorf("walreceiver: dial %s: %w", cfg.PrimaryAddr, err)
	}
	rec := &WalReceiver{
		cfg:  cfg,
		conn: conn,
		r:    libpq.NewFrameReader(conn),
		w:    libpq.NewFrameWriter(conn),
	}
	if err := rec.handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if rec.cfg.StartTLI == 0 {
		rec.cfg.StartTLI = cfg.WAL.TimelineID()
	}
	if err := rec.identifySystem(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rec.fetchTimelineHistoryFiles(rec.cfg.StartTLI, rec.primaryTLI); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rec.startStreaming(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	rec.applyLSN = cfg.StartLSN
	if cfg.Receivers != nil {
		conninfo := cfg.Conninfo
		if conninfo == "" {
			conninfo = cfg.PrimaryAddr
		}
		rec.monHandle = cfg.Receivers.Register(xlog.ReceiverState{
			Status:          "streaming",
			PID:             uint32(os.Getpid()),
			ReceiveStartLSN: cfg.StartLSN,
			ReceivedLSN:     cfg.StartLSN,
			SenderHost:      cfg.PrimaryAddr,
			SlotName:        cfg.SlotName,
			Conninfo:        conninfo,
		})
	}
	if cfg.Activity != nil {
		rec.registerActivity()
	}
	return rec, nil
}

// registerActivity gives the walreceiver its pg_stat_activity row, as PG's
// walreceiver process has one (B_WAL_RECEIVER, pgstat_bestart): backend_type
// walreceiver, the pid pg_stat_wal_receiver shows, no database, user or
// client, no state (STATE_UNDEFINED), an empty query and application_name,
// and the wait event Activity/WalReceiverMain it reports while it waits for
// data. The row goes away with the stream (Close), as the process exits in
// PG. recovery/t/019_replslot_limit.pl reads its pid. M0149-0078f.
func (r *WalReceiver) registerActivity() {
	pid := strconv.FormatUint(uint64(os.Getpid()), 10)
	procNum := r.cfg.Activity.RegisterBackground(activity.WalReceiverIdx, &activity.Backend{
		PID:          pid,
		BackendStart: time.Now().UTC().Format(time.RFC3339Nano),
		State:        activity.StateUndefined,
		BackendType:  "walreceiver",
	})
	r.cfg.Activity.WaitEventStart(procNum, activity.WaitTypeActivity, activity.WaitWalReceiverMain)
	r.activityPID = pid
}

// handshake performs the v3 startup with replication=true and drains
// frames until ReadyForQuery. The primary's side is the existing
// goopg server; trust auth means we just see AuthenticationOk +
// ParameterStatus block + BackendKeyData + ReadyForQuery.
func (r *WalReceiver) handshake() error {
	params := map[string]string{
		"user":        r.cfg.User,
		"replication": "true",
	}
	if r.cfg.ApplicationName != "" {
		params["application_name"] = r.cfg.ApplicationName
	}
	if err := r.w.WriteStartupMessage(params); err != nil {
		return fmt.Errorf("walreceiver: write startup: %w", err)
	}
	for {
		f, err := r.r.ReadFrame()
		if err != nil {
			return fmt.Errorf("walreceiver: handshake read: %w", err)
		}
		switch f.Type {
		case libpq.MsgErrorResponse:
			return fmt.Errorf("walreceiver: server rejected startup: %s",
				summariseErrorResponse(f.Payload))
		case libpq.MsgReadyForQuery:
			return nil
		}
	}
}

// queryResult is one replication command's result set, read by
// replicationQuery.
type queryResult struct {
	nfields int
	rows    [][][]byte
}

// replicationQuery runs a simple-query replication command and collects
// its result set up to ReadyForQuery — libpqsrv_exec plus PQresultStatus
// for the commands that return tuples. An ErrorResponse becomes the
// returned error's text (PQerrorMessage).
func (r *WalReceiver) replicationQuery(cmd string) (queryResult, error) {
	var res queryResult
	if err := r.w.WriteQuery(cmd); err != nil {
		return res, err
	}
	if err := r.w.Flush(); err != nil {
		return res, err
	}
	var errMsg string
	for {
		f, err := r.r.ReadFrame()
		if err != nil {
			return res, err
		}
		switch f.Type {
		case libpq.MsgRowDescription:
			if len(f.Payload) < 2 {
				return res, errors.New("malformed RowDescription")
			}
			res.nfields = int(binary.BigEndian.Uint16(f.Payload))
		case libpq.MsgDataRow:
			row, err := decodeDataRow(f.Payload)
			if err != nil {
				return res, err
			}
			res.rows = append(res.rows, row)
		case libpq.MsgErrorResponse:
			errMsg = summariseErrorResponse(f.Payload)
		case libpq.MsgReadyForQuery:
			if errMsg != "" {
				return res, errors.New(errMsg)
			}
			return res, nil
		}
	}
}

// decodeDataRow splits a DataRow payload into its column values (nil for
// NULL). The values are copied: the frame reader reuses its buffer.
func decodeDataRow(p []byte) ([][]byte, error) {
	if len(p) < 2 {
		return nil, errors.New("malformed DataRow")
	}
	n := int(binary.BigEndian.Uint16(p))
	p = p[2:]
	cols := make([][]byte, n)
	for i := range cols {
		if len(p) < 4 {
			return nil, errors.New("malformed DataRow")
		}
		l := int32(binary.BigEndian.Uint32(p))
		p = p[4:]
		if l < 0 {
			continue
		}
		if int(l) > len(p) {
			return nil, errors.New("malformed DataRow")
		}
		cols[i] = append([]byte{}, p[:l]...)
		p = p[l:]
	}
	return cols, nil
}

// identifySystem runs IDENTIFY_SYSTEM and makes WalReceiverMain's two
// checks before streaming starts: the primary's system identifier must
// equal the standby's own, and the primary's timeline must not be behind
// the one streaming starts on. The result shape is libpqrcv_identify_system's
// (one row, at least three fields).
func (r *WalReceiver) identifySystem() error {
	res, err := r.replicationQuery("IDENTIFY_SYSTEM")
	if err != nil {
		return fmt.Errorf("walreceiver: could not receive database system identifier and timeline ID from the primary server: %w", err)
	}
	if res.nfields < 3 || len(res.rows) != 1 {
		return fmt.Errorf("walreceiver: invalid response from primary server: Could not identify system: got %d rows and %d fields, expected %d rows and %d or more fields.",
			len(res.rows), res.nfields, 1, 3)
	}
	primarySysid := string(res.rows[0][0])
	tli, err := strconv.ParseInt(string(res.rows[0][1]), 10, 32)
	if err != nil || tli < 0 {
		return fmt.Errorf("walreceiver: invalid response from primary server: timeline %q", res.rows[0][1])
	}
	r.primaryTLI = uint32(tli)
	if r.cfg.SystemID != 0 {
		standbySysid := strconv.FormatUint(r.cfg.SystemID, 10)
		if primarySysid != standbySysid {
			return fmt.Errorf("walreceiver: database system identifier differs between the primary and standby: The primary's identifier is %s, the standby's identifier is %s.",
				primarySysid, standbySysid)
		}
	}
	if r.primaryTLI < r.cfg.StartTLI {
		return fmt.Errorf("walreceiver: highest timeline %d of the primary is behind recovery timeline %d",
			r.primaryTLI, r.cfg.StartTLI)
	}
	return nil
}

// fetchTimelineHistoryFiles writes the history file of every timeline in
// [first, last] that pg_wal lacks, read with TIMELINE_HISTORY —
// WalRcvFetchTimeLineHistoryFiles. Timeline 1 has none. The files are
// fetched even for timelines recovery does not follow, so that a later
// promotion (findNewestTimeLine) does not pick a timeline the primary
// already used.
func (r *WalReceiver) fetchTimelineHistoryFiles(first, last uint32) error {
	if r.cfg.WALDir == "" {
		return nil
	}
	for tli := first; tli <= last && tli != 0; tli++ {
		if tli == 1 {
			continue
		}
		name := xlog.TimelineHistoryFileName(tli)
		if _, err := os.Stat(filepath.Join(r.cfg.WALDir, name)); err == nil {
			continue
		}
		slog.Info(fmt.Sprintf("fetching timeline history file for timeline %d from primary server", tli))
		res, err := r.replicationQuery(fmt.Sprintf("TIMELINE_HISTORY %d", tli))
		if err != nil {
			return fmt.Errorf("walreceiver: could not receive timeline history file from the primary server: %w", err)
		}
		if res.nfields != 2 || len(res.rows) != 1 {
			return fmt.Errorf("walreceiver: invalid response from primary server: Expected 1 tuple with 2 fields, got %d tuples with %d fields.",
				len(res.rows), res.nfields)
		}
		if string(res.rows[0][0]) != name {
			return fmt.Errorf("walreceiver: primary reported unexpected file name for timeline history file of timeline %d", tli)
		}
		if err := xlog.WriteHistoryContent(r.cfg.WALDir, tli, res.rows[0][1]); err != nil {
			return fmt.Errorf("walreceiver: %w", err)
		}
	}
	return nil
}

// EndOfTimeline reports that the primary has no more WAL on the timeline
// streaming was started on: it ended the copy at that timeline's switch
// point (or entered no copy at all), as a walsender serving a historic
// timeline does. The standby decides from its timeline history files whether
// to move to a newer timeline (rescanLatestTimeLine) before reconnecting.
type EndOfTimeline struct {
	TLI      uint32 // the timeline that ended
	NextTLI  uint32 // next_tli from the server's result set; 0 when absent
	StartLSN uint64 // next_tli_startpos; 0 when absent
}

func (e *EndOfTimeline) Error() string {
	return fmt.Sprintf("walreceiver: primary server contains no more WAL on requested timeline %d", e.TLI)
}

// endStreaming leaves streaming COPY mode after the server's CopyDone —
// libpqrcv_endstreaming: send CopyDone, then read either the
// (next_tli, next_tli_startpos) result set and CommandComplete, or just
// CommandComplete when the server was shut down. Then, as WalReceiverMain
// does, fetch the history files of any timeline the server moved to. A
// result set yields *EndOfTimeline; a bare CommandComplete yields nil (the
// caller reconnects).
func (r *WalReceiver) endStreaming(ctx context.Context, frames <-chan libpq.Frame) error {
	if err := r.w.WriteCopyDone(); err != nil {
		return fmt.Errorf("walreceiver: could not send end-of-streaming message to primary: %w", err)
	}
	if err := r.w.Flush(); err != nil {
		return fmt.Errorf("walreceiver: could not send end-of-streaming message to primary: %w", err)
	}
	res, completed, errMsg, err := readStreamingResult(ctx, frames)
	if err != nil {
		return err
	}
	return r.finishEndOfStreaming(res, completed, errMsg)
}

// readStreamingResult collects the frames that close a START_REPLICATION
// command up to ReadyForQuery.
func readStreamingResult(ctx context.Context, frames <-chan libpq.Frame) (res queryResult, completed bool, errMsg string, err error) {
	for {
		var f libpq.Frame
		var ok bool
		select {
		case <-ctx.Done():
			return res, false, "", ctx.Err()
		case f, ok = <-frames:
		}
		if !ok {
			return res, false, "", errors.New("walreceiver: connection closed while ending streaming")
		}
		switch f.Type {
		case libpq.MsgRowDescription:
			if len(f.Payload) >= 2 {
				res.nfields = int(binary.BigEndian.Uint16(f.Payload))
			}
		case libpq.MsgDataRow:
			row, derr := decodeDataRow(f.Payload)
			if derr != nil {
				return res, false, "", derr
			}
			res.rows = append(res.rows, row)
		case libpq.MsgCommandComplete:
			completed = true
		case libpq.MsgErrorResponse:
			errMsg = summariseErrorResponse(f.Payload)
		case libpq.MsgReadyForQuery:
			return res, completed, errMsg, nil
		}
	}
}

// finishEndOfStreaming checks a START_REPLICATION command's closing reply
// the way libpqrcv_endstreaming does and fetches the next timeline's
// history.
func (r *WalReceiver) finishEndOfStreaming(res queryResult, completed bool, errMsg string) error {
	var nextTLI uint32
	var startLSN uint64
	if res.nfields > 0 || len(res.rows) > 0 {
		if res.nfields < 2 || len(res.rows) != 1 {
			return errors.New("walreceiver: unexpected result set after end-of-streaming")
		}
		tli, err := strconv.ParseInt(string(res.rows[0][0]), 10, 32)
		if err != nil || tli < 0 {
			return fmt.Errorf("walreceiver: unexpected result set after end-of-streaming: next_tli %q", res.rows[0][0])
		}
		nextTLI = uint32(tli)
		startLSN, _ = parseLSN(string(res.rows[0][1]))
	}
	if errMsg != "" || !completed {
		return fmt.Errorf("walreceiver: error reading result of streaming command: %s", errMsg)
	}
	if nextTLI == 0 {
		return nil // the server shut down
	}
	if err := r.fetchTimelineHistoryFiles(r.cfg.StartTLI, nextTLI); err != nil {
		return err
	}
	return &EndOfTimeline{TLI: r.cfg.StartTLI, NextTLI: nextTLI, StartLSN: startLSN}
}

// startStreaming sends START_REPLICATION and waits for the CopyBoth
// handoff. Any ErrorResponse mid-handshake is reported to the caller
// for human triage. A reply without CopyBoth — the start point is already
// the end of a historic timeline — is *EndOfTimeline
// (libpqrcv_startstreaming returning false).
func (r *WalReceiver) startStreaming() error {
	cmd := buildStartReplicationCommand(r.cfg.SlotName, r.cfg.StartLSN, r.cfg.StartTLI)
	if err := r.w.WriteQuery(cmd); err != nil {
		return fmt.Errorf("walreceiver: write START_REPLICATION: %w", err)
	}
	if err := r.w.Flush(); err != nil {
		return fmt.Errorf("walreceiver: flush START_REPLICATION: %w", err)
	}
	var noCopy queryResult
	noCopyCompleted := false
	for {
		f, err := r.r.ReadFrame()
		if err != nil {
			return fmt.Errorf("walreceiver: start-stream read: %w", err)
		}
		switch f.Type {
		case libpq.MsgCopyBothResponse:
			return nil
		case libpq.MsgErrorResponse:
			return newStartStreamingError(f.Payload)
		case libpq.MsgRowDescription:
			if len(f.Payload) >= 2 {
				noCopy.nfields = int(binary.BigEndian.Uint16(f.Payload))
			}
		case libpq.MsgDataRow:
			row, err := decodeDataRow(f.Payload)
			if err != nil {
				return err
			}
			noCopy.rows = append(noCopy.rows, row)
		case libpq.MsgCommandComplete:
			noCopyCompleted = true
		case libpq.MsgReadyForQuery:
			slog.Info(fmt.Sprintf("primary server contains no more WAL on requested timeline %d", r.cfg.StartTLI))
			err := r.finishEndOfStreaming(noCopy, noCopyCompleted, "")
			if err == nil {
				// No next timeline was reported; the timeline still ended.
				err = &EndOfTimeline{TLI: r.cfg.StartTLI}
			}
			return err
		}
		// Other frames pre-CopyBoth (NoticeResponse, etc.) are
		// ignored.
	}
}

// Run drains WAL records from the connection until ctx is cancelled
// or the link breaks. Each WAL-data frame is unwrapped and Append'd
// to the local writer; periodic standby-status updates flow back to
// the primary every `StatusInterval`. Returns the first error it
// can't recover from; nil when ctx is cancelled cleanly.
func (r *WalReceiver) Run(ctx context.Context) error {
	status := newStatusClock(r.cfg.StatusIntervalFunc, r.cfg.StatusInterval)
	defer status.ticker.Stop()
	// WalReceiverMain sends hot standby feedback right after streaming
	// starts (XLogWalRcvSendHSFeedback(true)), then with each reply.
	if err := r.sendHSFeedback(); err != nil {
		_ = r.Close()
		return err
	}

	frames := make(chan libpq.Frame, 16)
	errCh := make(chan error, 1)
	go func() {
		defer close(frames)
		copyDone := false
		for {
			f, err := r.r.ReadFrame()
			if err != nil {
				errCh <- err
				return
			}
			// FrameReader's payload buffer is reused; copy.
			payload := make([]byte, len(f.Payload))
			copy(payload, f.Payload)
			select {
			case frames <- libpq.Frame{Type: f.Type, Payload: payload}:
			case <-ctx.Done():
				return
			}
			// After the server's CopyDone the connection is back in
			// command mode once ReadyForQuery arrives; stop reading there
			// so endStreaming can issue TIMELINE_HISTORY on it.
			copyDone = copyDone || f.Type == libpq.MsgCopyDone
			if copyDone && f.Type == libpq.MsgReadyForQuery {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			_ = r.Close()
			return nil
		case err := <-errCh:
			_ = r.Close()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case f, ok := <-frames:
			if !ok {
				return nil
			}
			if f.Type == libpq.MsgCopyDone {
				_ = r.replyAndFlush() // the primary may be gone already
				err := r.endStreaming(ctx, frames)
				_ = r.Close()
				return err
			}
			if err := r.handleFrame(f); err != nil {
				_ = r.Close()
				return err
			}
			// Everything received so far is written: report it, make it
			// durable, and report that (WalReceiverMain's receive loop).
			if len(frames) == 0 {
				if err := r.replyAndFlush(); err != nil {
					_ = r.Close()
					return err
				}
			}
		case <-r.cfg.ForceReply:
			if err := r.sendStatus(); err != nil {
				_ = r.Close()
				return err
			}
		case <-status.ticker.C:
			if !status.due() {
				continue
			}
			if err := r.sendStatus(); err != nil {
				_ = r.Close()
				return err
			}
			if err := r.sendHSFeedback(); err != nil {
				_ = r.Close()
				return err
			}
		}
	}
}

// handleFrame dispatches one server frame. WAL-data is appended into
// the local writer; keepalives with replyRequested=true trigger an
// immediate status update; CopyDone closes the stream.
func (r *WalReceiver) handleFrame(f libpq.Frame) error {
	switch f.Type {
	case libpq.MsgCopyData:
		return r.handleCopyData(f.Payload)
	case libpq.MsgCopyDone:
		return io.EOF // caller treats EOF as clean stream end
	case libpq.MsgErrorResponse:
		return fmt.Errorf("walreceiver: server error mid-stream: %s",
			summariseErrorResponse(f.Payload))
	}
	return nil // unknown frame: ignore (forward-compatibility)
}

func (r *WalReceiver) handleCopyData(payload []byte) error {
	parsed, kind, err := libpq.DecodeReplicationMessage(payload)
	if err != nil {
		return fmt.Errorf("walreceiver: decode replication message: %w", err)
	}
	switch kind {
	case libpq.ReplMsgWALData:
		m := parsed.(*libpq.WALDataMessage)
		if len(m.WALBytes) == 0 {
			r.publishProgress(0)
			return nil
		}
		// Every XLogData message carries raw WAL stream bytes starting at
		// StartLSN and ending at StartLSN+len(WALBytes). The second header
		// field is the sender's current end of WAL ("The current end of WAL
		// on the server", protocol-replication; XLogSendPhysical's
		// SendRqstPtr), not the end of this message: a primary with more than
		// MAX_SEND_SIZE (128 kB) to send ships frames whose walEnd lies past
		// their data. This used to append only frames whose walEnd equalled
		// start+len verbatim and Append the others as a NEW goopg record
		// wrapping the primary's bytes — so during a PG primary's catch-up the
		// local WAL diverged from the primary's, those bytes never replayed,
		// and every later frame below the drifted position was trimmed as
		// already present (M-NIGHTLY AI-20261021-010544-001: the standby never
		// saw a committed row).
		var end uint64
		expectedStart := r.cfg.WAL.WrittenLSN()
		data := m.WALBytes
		if m.StartLSN != 0 && m.StartLSN != expectedStart {
			slog.Info("walreceiver WALData start mismatch",
				"start_lsn", m.StartLSN,
				"wal_end", m.EndLSN,
				"expected_start_lsn", expectedStart,
				"bytes", len(m.WALBytes))
			switch {
			case m.StartLSN < expectedStart:
				trim := expectedStart - m.StartLSN
				if trim >= uint64(len(data)) {
					end = expectedStart
					break
				}
				data = data[int(trim):]
			case m.StartLSN > expectedStart:
				return fmt.Errorf("walreceiver: raw WAL gap: start_lsn=%d expected_start_lsn=%d wal_end=%d", m.StartLSN, expectedStart, m.EndLSN)
			}
		}
		if end == 0 {
			_, end, err = r.cfg.WAL.AppendRaw(data)
		}
		if err != nil {
			return fmt.Errorf("walreceiver: append local WAL: %w", err)
		}
		// XLogWalRcvWrite's pg_stat_io accounting (IOOP_WRITE on wal). M0149-0077d.
		executor.CountWALReceiverWrite(len(data))
		r.mu.Lock()
		if end > r.applyLSN {
			r.applyLSN = end
		}
		r.mu.Unlock()
		r.publishProgress(end)
	case libpq.ReplMsgKeepalive:
		ka := parsed.(*libpq.KeepaliveMessage)
		r.publishProgress(0)
		if ka.ReplyRequested {
			return r.sendStatus()
		}
	}
	return nil
}

// publishProgress pushes the latest received LSN + a "message just
// arrived" timestamp into the observability registry. Both updates
// are no-ops when monHandle is nil. lsn==0 means "no LSN to report"
// (e.g. a keepalive with no advance) and only the timestamp moves.
func (r *WalReceiver) publishProgress(lsn uint64) {
	if r.monHandle == nil {
		return
	}
	if lsn != 0 {
		r.monHandle.SetReceivedLSN(lsn)
	}
	r.monHandle.MarkMessageReceived(time.Now())
}

// replyAndFlush is what WalReceiverMain does once it has read all there is:
// XLogWalRcvSendReply(false, false), then XLogWalRcvFlush, which replies again.
func (r *WalReceiver) replyAndFlush() error {
	if err := r.sendProgress(); err != nil {
		return err
	}
	// The WAL writer may flush it first; the primary hears of that too.
	if err := r.cfg.WAL.FlushUpTo(r.cfg.WAL.WrittenLSN()); err != nil && !errors.Is(err, xlog.ErrLSNNotWritten) {
		return fmt.Errorf("walreceiver: flush local WAL: %w", err)
	}
	return r.sendProgress()
}

// sendProgress is XLogWalRcvSendReply(false, false): a reply if the written or
// the flushed position has moved, none with wal_receiver_status_interval = 0.
func (r *WalReceiver) sendProgress() error {
	if r.cfg.StatusIntervalFunc != nil && r.cfg.StatusIntervalFunc() <= 0 {
		return nil
	}
	if r.cfg.WAL.WrittenLSN() == r.sentWrite && r.cfg.WAL.FlushedLSN() == r.sentFlush {
		return nil
	}
	return r.sendStatus()
}

// sendStatus emits an 'r' standby-status CopyData payload with the written,
// the flushed and the replayed position. The replay can run ahead of the
// flush, but a position that a crash could take back is not reported.
func (r *WalReceiver) sendStatus() error {
	flush := r.cfg.WAL.FlushedLSN()
	write := max(r.cfg.WAL.WrittenLSN(), flush)
	apply := flush
	if r.cfg.ApplyLSNFunc != nil {
		if v := r.cfg.ApplyLSNFunc(); v > 0 {
			apply = min(v, flush)
		}
	}
	r.sentWrite, r.sentFlush = write, flush
	frame := libpq.EncodeStandbyStatusUpdate(write, flush, apply, time.Now().UTC(), false)
	if err := r.w.WriteCopyData(frame); err != nil {
		return err
	}
	return r.w.Flush()
}

// sendHSFeedback is XLogWalRcvSendHSFeedback: with hot_standby_feedback on
// it reports the standby's xmin and catalog_xmin upstream; once it is turned
// off, one message with both invalid clears the upstream's copy, and after
// that nothing is sent. goopg xids carry no epoch (32-bit, no wraparound
// yet), so both epochs are 0.
func (r *WalReceiver) sendHSFeedback() error {
	if r.cfg.HSFeedbackFunc == nil {
		return nil
	}
	on, xmin, catalogXmin := r.cfg.HSFeedbackFunc()
	if !on {
		if !r.primaryHasStandbyXmin {
			return nil
		}
		xmin, catalogXmin = 0, 0
	}
	frame := libpq.EncodeHotStandbyFeedback(time.Now().UTC(), xmin, 0, catalogXmin, 0)
	if err := r.w.WriteCopyData(frame); err != nil {
		return err
	}
	if err := r.w.Flush(); err != nil {
		return err
	}
	r.primaryHasStandbyXmin = xmin != 0 || catalogXmin != 0
	return nil
}

// ApplyLSN returns the last LSN successfully appended to the local
// WAL. Useful for tests that need to observe the receiver's
// progress.
func (r *WalReceiver) ApplyLSN() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applyLSN
}

// Close terminates the underlying connection. Safe to call multiple
// times; subsequent Run invocations on the same receiver will
// short-circuit.
func (r *WalReceiver) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()
	if r.cfg.Receivers != nil && r.monHandle != nil {
		r.cfg.Receivers.Unregister(r.monHandle)
	}
	if r.activityPID != "" {
		r.cfg.Activity.ReleaseBackground(activity.WalReceiverIdx, r.activityPID)
	}
	return r.conn.Close()
}

// buildStartReplicationCommand renders the wire-level command
// string. Mirrors upstream's libpq walreceiver shape so a goopg
// primary or upstream PostgreSQL primary parse it identically.
// streamingStartLSN is the START_REPLICATION point for a local WAL whose next
// byte is written: the start of that byte's segment, as PG's
// RequestXLogStreaming rounds it ("We always start at the beginning of the
// segment"). The request used to be written+1, goopg's record-start
// convention; a PG walsender reads the LSN as a byte position and started
// one byte past the local end, so every frame was a gap (and before the
// XLogData walEnd fix the first frame hid it by being wrapped as a record).
// A segment boundary is the same byte to both walsenders — goopg's
// NewRecordIterator reads a boundary as itself — and the primary's re-sent
// prefix up to written is trimmed on receipt (handleCopyData).
func streamingStartLSN(written uint64, segSize int64) uint64 {
	if segSize <= 0 {
		segSize = xlog.WALSegmentSize()
	}
	return written - written%uint64(segSize)
}

// buildStartReplicationCommand is libpqrcv_startstreaming's physical
// command: the slot name double-quoted, no PHYSICAL keyword, and always
// the TIMELINE of the start point.
func buildStartReplicationCommand(slotName string, startLSN uint64, tli uint32) string {
	cmd := "START_REPLICATION"
	if slotName != "" {
		cmd += fmt.Sprintf(" SLOT \"%s\"", slotName)
	}
	return cmd + fmt.Sprintf(" %s TIMELINE %d", formatLSN(startLSN), tli)
}

// WalReceiverLauncherConfig is the narrow slice of the standby runtime the
// launcher needs. It exists so this package does not have to import
// internal/initdb just to reach two fields — the same "carry a narrow Config"
// rule the package doc states for the walsender Handler.
type WalReceiverLauncherConfig struct {
	// WAL is the local WAL writer received records land in, and whose
	// WrittenLSN seeds each (re)connect's StartLSN.
	WAL *xlog.Writer

	// Receivers is the process-wide observability registry backing
	// pg_stat_wal_receiver. nil disables registration.
	Receivers *xlog.Receivers

	// Activity is the pg_stat_activity registry, forwarded to each
	// WalReceiverConfig. nil disables the walreceiver row.
	Activity *activity.Registry

	// Registry supplies primary_conninfo, primary_slot_name and
	// wal_receiver_status_interval. Upstream's WalReceiverMain reads the
	// same GUCs directly. nil falls back to the built-in defaults, which
	// means an empty conninfo and therefore no connection attempt.
	Registry *misc.Registry

	// Logger receives the dial/connect/disconnect lifecycle events. nil
	// means slog.Default().
	Logger *slog.Logger

	// ApplyLSNFunc is forwarded to WalReceiverConfig.ApplyLSNFunc so
	// standby status updates report real replay progress.
	ApplyLSNFunc func() uint64

	// ForceReply is forwarded to WalReceiverConfig.ForceReply.
	ForceReply <-chan struct{}

	// HSFeedbackFunc is forwarded to WalReceiverConfig.HSFeedbackFunc.
	HSFeedbackFunc func() (on bool, xmin, catalogXmin uint32)

	// SystemID and WALDir are forwarded to WalReceiverConfig: the
	// standby's pg_control identifier IDENTIFY_SYSTEM must match, and the
	// pg_wal fetched history files land in.
	SystemID uint64
	WALDir   string

	// OnEndOfTimeline runs when the primary reports that the timeline
	// streaming started on has ended (*EndOfTimeline). It is the startup
	// process's turn (rescanLatestTimeLine): it may move WAL onto a newer
	// timeline before the walreceiver reconnects. When the WAL writer's
	// timeline is unchanged afterwards, the reconnect waits like after any
	// other failure (retryWait). nil only applies that wait.
	OnEndOfTimeline func(*EndOfTimeline)
}

// retryWait is the end of the XLOG_FROM_STREAM case in WaitForWALToBecomeAvailable:
// streaming is tried again at once if the failure before is longer ago than
// wal_retrieve_retry_interval, and else when that time is over.
type retryWait struct {
	registry *misc.Registry
	lastFail time.Time
}

func (r *retryWait) interval() time.Duration {
	if r.registry != nil {
		if v, ok := r.registry.Get("wal_retrieve_retry_interval"); ok {
			if ms, err := strconv.Atoi(v.Value); err == nil {
				return time.Duration(ms) * time.Millisecond
			}
		}
	}
	return 5 * time.Second
}

// left is how long to wait after a failure at now.
func (r *retryWait) left(now time.Time) time.Duration {
	return max(0, r.interval()-now.Sub(r.lastFail))
}

// wait returns false once ctx is cancelled.
func (r *retryWait) wait(ctx context.Context) bool {
	if d := r.left(time.Now()); d > 0 {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
		}
	}
	r.lastFail = time.Now()
	return ctx.Err() == nil
}

// StartWalReceiver dials the primary identified by `primary_conninfo`
// and runs a `WalReceiver` in a goroutine, reconnecting after
// failures as retryWait says. Returns once the
// goroutine is launched; the supplied `done` channel closes when
// the goroutine exits (after the parent context is cancelled).
// Upstream's equivalent is walreceiver.c's WalReceiverMain retry loop.
//
// `primary_conninfo` is parsed as a libpq-style key=value bag; v0
// honours `host` + `port` (anything else is ignored). Empty conninfo
// is logged and the function returns without spawning — useful for
// integration tests that exercise the standby-mode boot path
// without an actual primary.
func StartWalReceiver(ctx context.Context, done chan struct{}, cfg WalReceiverLauncherConfig) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	registry := cfg.Registry
	conninfo, slotName := readWalReceiverGUCs(registry)
	addr, appName, user, sslmode := parsePrimaryConninfoFull(conninfo)
	if addr == "" {
		logger.Info("standby mode: primary_conninfo empty or missing host:port; walreceiver not started")
		close(done)
		return
	}
	logger.Info("standby mode: starting walreceiver",
		"primary", addr, "slot", slotName)
	go func() {
		defer close(done)
		retry := &retryWait{registry: registry}
		for {
			if ctx.Err() != nil {
				return
			}
			// primary_conninfo and primary_slot_name are PGC_SIGHUP: every
			// connection uses their current values, and a reload that
			// changes either restarts the walreceiver (StartupRereadConfig
			// sets pendingWalRcvRestart). M0149-0077i.
			conninfo, slotName = readWalReceiverGUCs(registry)
			addr, appName, user, sslmode = parsePrimaryConninfoFull(conninfo)
			if appName == "" {
				appName = fallbackApplicationName(registry)
			}
			if user == "" {
				user = "postgres"
			}
			if addr == "" {
				// Emptied by a reload: wait for a usable conninfo.
				select {
				case <-ctx.Done():
					return
				case <-time.After(walReceiverGUCPoll):
				}
				continue
			}
			runCtx, runCancel := context.WithCancel(ctx)
			restarted := watchWalReceiverGUCs(runCtx, runCancel, registry, conninfo, slotName, logger)
			startLSN := streamingStartLSN(cfg.WAL.WrittenLSN(), cfg.WAL.SegmentSize())
			rec, err := DialWalReceiver(runCtx, WalReceiverConfig{
				PrimaryAddr:     addr,
				User:            user,
				SlotName:        slotName,
				StartLSN:        startLSN,
				WAL:             cfg.WAL,
				StatusIntervalFunc: statusIntervalOf(registrySetting(registry)),
				DialTimeout:     10 * time.Second,
				Receivers:       cfg.Receivers,
				Activity:        cfg.Activity,
				Conninfo:        conninfo,
				ApplicationName: appName,
				ApplyLSNFunc:    cfg.ApplyLSNFunc,
				ForceReply:      cfg.ForceReply,
				HSFeedbackFunc:  cfg.HSFeedbackFunc,
				SSLMode:         sslmode,
				SystemID:        cfg.SystemID,
				WALDir:          cfg.WALDir,
			})
			var eot *EndOfTimeline
			if errors.As(err, &eot) {
				runCancel()
				if !followEndOfTimeline(ctx, cfg, logger, eot, retry) {
					return
				}
				continue
			}
			if err != nil {
				runCancel()
				if restarted.Load() {
					continue
				}
				var sse *StartStreamingError
				if errors.As(err, &sse) {
					// PG's walreceiver exits with this FATAL and is started
					// again; goopg retries in place. M0149-0078e.
					logger.Log(ctx, xlog.LogLevelFatal, sse.LogMessage())
				} else {
					logger.Warn("walreceiver dial failed; will retry",
						"event", xlog.EventWalreceiverDialFailed,
						"primary", addr, "err", err, "wait", retry.left(time.Now()))
				}
				if !retry.wait(ctx) {
					return
				}
				continue
			}
			logger.Info("walreceiver connected",
				"event", xlog.EventWalreceiverConnected,
				"primary", addr, "slot", slotName,
				"start_lsn", startLSN, "written_lsn", cfg.WAL.WrittenLSN())
			runErr := rec.Run(runCtx)
			lastApplied := rec.ApplyLSN()
			_ = rec.Close()
			runCancel()
			if ctx.Err() != nil {
				return
			}
			if restarted.Load() {
				continue
			}
			if errors.As(runErr, &eot) {
				if !followEndOfTimeline(ctx, cfg, logger, eot, retry) {
					return
				}
				continue
			}
			if runErr != nil {
				logger.Warn("walreceiver disconnect; will reconnect",
					"event", xlog.EventWalreceiverDisconnect,
					"primary", addr, "apply_lsn", lastApplied, "err", runErr)
			} else {
				logger.Info("walreceiver disconnect (clean); will reconnect",
					"event", xlog.EventWalreceiverDisconnect,
					"primary", addr, "apply_lsn", lastApplied)
			}
			if !retry.wait(ctx) {
				return
			}
		}
	}()
}

func registrySetting(registry *misc.Registry) func(name string) (string, bool) {
	if registry == nil {
		return nil
	}
	return func(name string) (string, bool) {
		v, ok := registry.Get(name)
		if !ok {
			return "", false
		}
		return v.Display(), true
	}
}

// readWalReceiverGUCs reads primary_conninfo and primary_slot_name.
func readWalReceiverGUCs(registry *misc.Registry) (conninfo, slotName string) {
	if registry == nil {
		return "", ""
	}
	if v, ok := registry.Get("primary_conninfo"); ok {
		conninfo = v.Display()
	}
	if v, ok := registry.Get("primary_slot_name"); ok {
		slotName = v.Display()
	}
	return conninfo, slotName
}

// walReceiverGUCPoll is how often a connected walreceiver checks whether a
// reload changed primary_conninfo or primary_slot_name.
const walReceiverGUCPoll = 200 * time.Millisecond

// watchWalReceiverGUCs cancels the current connection (cancel) once a reload
// changes primary_conninfo or primary_slot_name from the values it was
// opened with, and reports that through the returned flag. It stops when
// ctx ends.
func watchWalReceiverGUCs(ctx context.Context, cancel context.CancelFunc, registry *misc.Registry, conninfo, slotName string, logger *slog.Logger) *atomic.Bool {
	restarted := &atomic.Bool{}
	if registry == nil {
		return restarted
	}
	go func() {
		t := time.NewTicker(walReceiverGUCPoll)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			c, sl := readWalReceiverGUCs(registry)
			if c != conninfo || sl != slotName {
				logger.Info("walreceiver restarting: primary_conninfo or primary_slot_name changed",
					"slot", sl)
				restarted.Store(true)
				cancel()
				return
			}
		}
	}()
	return restarted
}

// followEndOfTimeline hands an ended timeline to cfg.OnEndOfTimeline and,
// when the WAL writer stayed on the same timeline (no newer one to follow
// yet, or recovery_target_timeline keeps it), waits
// before the next connection — WalReceiverMain
// waiting in WalRcvWaitForStartPosition for the startup process. It returns
// false once ctx is cancelled.
func followEndOfTimeline(ctx context.Context, cfg WalReceiverLauncherConfig, logger *slog.Logger, eot *EndOfTimeline, retry *retryWait) bool {
	before := cfg.WAL.TimelineID()
	logger.Info(eot.Error(), "next_tli", eot.NextTLI, "next_tli_startpos", formatLSN(eot.StartLSN))
	if cfg.OnEndOfTimeline != nil {
		cfg.OnEndOfTimeline(eot)
	}
	if cfg.WAL.TimelineID() != before {
		return ctx.Err() == nil
	}
	return retry.wait(ctx)
}

// parsePrimaryConninfo extracts the host:port from a libpq-style
// `key=value [key=value ...]` conninfo string. Defaults port to 5432
// when host is given without one. Returns "" when no host is
// provided. v0 honours host + port + sslmode; password follows in a
// later loop once the replication connection speaks an auth
// challenge (today it's trust-only, so a password has nowhere to go).
func parsePrimaryConninfo(conninfo string) string {
	addr, _, _, _ := parsePrimaryConninfoFull(conninfo)
	return addr
}

// fallbackApplicationName is libpqwalreceiver's fallback_application_name:
// cluster_name when set, else "walreceiver". It applies when
// primary_conninfo names no application_name, so the primary sees the
// standby under that name (pg_stat_replication, synchronous_standby_names).
func fallbackApplicationName(registry *misc.Registry) string {
	if registry != nil {
		if v, ok := registry.Get("cluster_name"); ok && v.Display() != "" {
			return v.Display()
		}
	}
	return "walreceiver"
}

// parsePrimaryConninfoFull extracts host:port, application_name, user
// override, and sslmode (if any) from a libpq-style `key=value
// [key=value ...]` conninfo string. host:port defaults port to 5432;
// missing host yields empty addr. application_name is forwarded to
// the primary in the startup parameters so SyncRep can match the
// standby against synchronous_standby_names. M0102-0005. sslmode
// defaults to libpq's "prefer" when unset; DialWalReceiver rejects
// require/verify-ca/verify-full since goopg has no TLS implementation
// (falling back to plaintext there would silently defeat the
// operator's explicit encryption requirement).
func parsePrimaryConninfoFull(conninfo string) (addr, appName, user, sslmode string) {
	conninfo = strings.TrimSpace(conninfo)
	if conninfo == "" {
		return "", "", "", ""
	}
	host := ""
	port := "5432"
	for _, tok := range strings.Fields(conninfo) {
		eq := strings.IndexByte(tok, '=')
		if eq < 0 {
			continue
		}
		k := strings.ToLower(tok[:eq])
		v := tok[eq+1:]
		switch k {
		case "host":
			host = v
		case "port":
			port = v
		case "application_name":
			appName = v
		case "user":
			user = v
		case "sslmode":
			sslmode = v
		}
	}
	if host == "" {
		return "", appName, user, sslmode
	}
	return host + ":" + port, appName, user, sslmode
}
