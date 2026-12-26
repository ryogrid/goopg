// Subscriber-side logical-replication receiver: connects to a
// publisher, opens a replication-mode session, issues
// `START_REPLICATION SLOT name LOGICAL ...`, and feeds the pgoutput
// byte stream into a local *executor.ApplyWorker.
//
// Mirrors the structure of WalReceiver (the physical-replication
// client) — both speak the same v3 wire protocol via
// internal/protocol's FrameReader/Writer with no third-party libpq
// dependency. The logical variant differs in three places:
//
//   - START_REPLICATION uses the LOGICAL keyword and the
//     `("proto_version" '1', "publication_names" 'p1,p2')` option
//     block.
//   - Each `'w'` (WAL data) CopyData payload carries one pgoutput
//     message, not a chunk of raw WAL. The receiver routes those
//     payloads through `wal.DecodeMessage` → `ApplyWorker.ApplyMessage`.
//   - The standby-status `'r'` reply reports the `confirmed_flush_lsn`
//     the apply worker has applied, advancing the slot on the
//     publisher.
//
// See docs/design/0008-0004-apply-worker-and-tablesync.md and
// docs/design/0103-0002-apply-worker-reconnect.md (Run's reconnect
// loop and bounded backoff).

package replication

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// Default reconnect parameters. Picked to match upstream's
// `wal_retrieve_retry_interval` (PG hard-codes a 10 s wait); the
// exponential variant gives a quicker first reconnect for transient
// blips while still capping at a humane upper bound.
const (
	defaultInitialBackoff = 1 * time.Second
	defaultMaxBackoff     = 30 * time.Second
)

// LogicalReceiverConfig parameterises a single subscriber session.
type LogicalReceiverConfig struct {
	// OpenStat registers this connection's apply worker in
	// pg_stat_subscription and returns its handle and a function that
	// removes it. Run calls it before each connection attempt: PG's worker
	// exits on any error and is restarted with a new pid. nil: none.
	// M0149-0081a.
	OpenStat func() (*xlog.Subscriber, func())
	// OnApplyError is called once for each failure in the streaming loop,
	// after the transaction is rolled back (start_apply's PG_CATCH). A
	// failure to connect or to start streaming is not one, nor are the
	// publisher's CopyDone and a worker restart. nil: none. M0149-0082a.
	OnApplyError func()

	// PrimaryAddr is `host:port` of the publisher's listener.
	PrimaryAddr string

	// Database is the publisher database (the conninfo's dbname), sent as
	// the startup packet's database parameter; empty lets the server
	// default it to the user name. M0149-0073b.
	Database string
	// Options is the conninfo's options keyword. libpqrcv_connect appends
	// its own settings to it (handshake). M0149-0080d.
	Options string

	// User identifies the role on the publisher. Replication
	// connections still authenticate; v0 ships trust by default.
	User string

	// ApplicationName, when non-empty, is sent as the
	// `application_name` startup parameter so the publisher's
	// pg_stat_replication row and any matching
	// synchronous_standby_names rule see this apply worker under
	// its subscription-configured name. Empty means "no
	// application_name parameter", matching pre-M0103-0005 behaviour.
	ApplicationName string

	// SlotName names the logical replication slot to acquire.
	// The slot must already exist on the publisher (M0008 /
	// 0008-0001 loop 1's `Slots.CreateLogical`).
	SlotName string

	// Publications is the list of publication names the
	// subscriber is interested in. Empty means "all visible
	// publications" — matches upstream's
	// `publication_names`-as-empty fallback.
	Publications []string
	// Binary asks pgoutput for binary tuple columns (the subscription's
	// binary option; libpqrcv_startstreaming's "binary 'true'").
	Binary bool
	// Origin is the subscription's origin ("none", or "" for "any"),
	// sent as libpqrcv_startstreaming's "origin" option. M0149-0062a.
	Origin string
	// Streaming is the subscription's streaming mode ("off", "on",
	// "parallel"): anything but off asks the publisher to stream large
	// in-progress transactions, at proto_version 2 (4 for parallel), as
	// libpqrcv_startstreaming / ApplyWorkerMain do. M0149-0063b.
	Streaming string
	// TwoPhase asks the publisher to decode prepared transactions at their
	// PREPARE (libpqrcv_startstreaming's "two_phase" 'on', proto_version 3+):
	// sent on the start that moves the subscription's two_phase from
	// pending to enabled; afterwards the slot keeps it. M0149-0068b.
	TwoPhase bool

	// StartLSN is the resume position. 0 maps to the slot's
	// current `confirmed_flush_lsn`.
	StartLSN uint64

	// ProtoVersion is the pgoutput protocol version. v0 only
	// implements v1; setting anything else is reserved for a
	// future loop.
	ProtoVersion int

	// Apply is the local apply worker that consumes decoded
	// pgoutput messages. Required.
	Apply *executor.ApplyWorker

	// FlushPollFunc is wal_writer_delay: how often to look whether the last
	// commits are flushed.
	FlushPollFunc func() time.Duration

	// StatusInterval throttles standby-status updates. Zero
	// falls back to 10s.
	StatusInterval time.Duration
	// StatusIntervalFunc is asked again and again and comes before
	// StatusInterval; 0 is only to answer the publisher's requests.
	StatusIntervalFunc func() time.Duration

	// DialTimeout caps the TCP dial + startup handshake. Zero
	// falls back to 10s.
	DialTimeout time.Duration

	// InitialBackoff is the wait after the first reconnect-eligible
	// failure; each subsequent transient failure doubles it up to
	// MaxBackoff. Zero falls back to 1s.
	InitialBackoff time.Duration

	// MaxBackoff caps the per-retry sleep regardless of how many
	// consecutive failures occur. Zero falls back to 30s.
	MaxBackoff time.Duration

	// Dialer is an injectable hook used by the reconnect loop on
	// every (re)connect. Defaults to a net.Dialer bound by
	// DialTimeout. Test code overrides this to avoid binding real
	// TCP ports.
	Dialer func(ctx context.Context) (net.Conn, error)
}

// LogicalReceiver is the subscriber-side replication client.
//
// One LogicalReceiver instance corresponds to one logical slot. Its
// Run method drives a reconnect loop: each iteration dials the
// publisher, performs the v3 handshake, issues
// `START_REPLICATION SLOT … LOGICAL <applyLSN>`, and streams
// pgoutput messages into the apply worker until the link breaks.
// On a transient disconnect the loop sleeps with bounded
// exponential backoff and reconnects, resuming from the apply
// worker's last successfully committed LSN so no row is replayed
// twice.
type LogicalReceiver struct {
	// inStream is true between a STREAM START and its STREAM STOP: change
	// messages then carry an xid (M0149-0063b). Touched only by the receive
	// loop.
	inStream bool
	// stat is the current worker's pg_stat_subscription handle (OpenStat),
	// nil without one. Touched only by the receive loop.
	stat *xlog.Subscriber

	cfg LogicalReceiverConfig

	// applyLSN is updated atomically by the apply pipeline on
	// every Commit and read by the reconnect loop to set the
	// next START_REPLICATION resume point and by the standby-
	// status frame to advance the publisher slot's
	// confirmed_flush_lsn.
	applyLSN atomic.Uint64
	// lastReceived is LogicalRepApplyLoop's last_received: the highest
	// position a 'w' frame (its start and the sender's walEnd) or a
	// 'k' keepalive (walEnd) reported. inXact is set between a
	// pgoutput Begin and its Commit — get_flush_position's
	// have_pending_txes. sendStatus reports from both (send_feedback).
	// lastSent* hold the positions of the last reply, so a keepalive
	// that moved nothing does not trigger one. M0149-0040a.
	lastReceived  atomic.Uint64
	inXact        atomic.Bool
	lastSentWrite atomic.Uint64
	lastSentFlush atomic.Uint64
	lastSentApply atomic.Uint64
	// unflushed is lsn_mapping: the applied transactions whose commit is not on
	// disk yet; flushedRemote is the last one that is. Only the receive loop
	// uses them.
	unflushed     []flushPos
	flushedRemote uint64
	statusDue     bool // a commit was applied since the last reply

	// mu guards the per-iteration connection state and the
	// terminal-close flag.
	mu     sync.Mutex
	conn   net.Conn
	r      *libpq.FrameReader
	w      *libpq.FrameWriter
	closed bool // permanent close via Close()
}

// errLogicalReceiverClosed is returned (and treated as permanent)
// when a runOnce attempt races with Close().
var errLogicalReceiverClosed = errors.New("logicalreceiver: closed")

// NewLogicalReceiver builds a receiver without performing any
// network I/O. The first dial happens inside Run. Use this entry
// when the caller wants the reconnect loop to own the entire
// connection lifecycle (the M0103 apply-worker launcher path).
func NewLogicalReceiver(cfg LogicalReceiverConfig) *LogicalReceiver {
	if cfg.ProtoVersion == 0 {
		cfg.ProtoVersion = 1
	}
	if cfg.StatusInterval == 0 {
		cfg.StatusInterval = 10 * time.Second
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	if cfg.InitialBackoff == 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff == 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	rec := &LogicalReceiver{cfg: cfg}
	if cfg.StartLSN > 0 {
		rec.applyLSN.Store(cfg.StartLSN)
	}
	return rec
}

// DialLogicalReceiver builds a receiver and performs the initial
// dial+handshake+START_REPLICATION synchronously. Retained for
// callers that want to surface the very first dial error to the
// operator before launching the long-lived Run loop. Run still
// owns subsequent reconnects.
func DialLogicalReceiver(ctx context.Context, cfg LogicalReceiverConfig) (*LogicalReceiver, error) {
	if cfg.PrimaryAddr == "" && cfg.Dialer == nil {
		return nil, errors.New("logicalreceiver: PrimaryAddr or Dialer is required")
	}
	if cfg.SlotName == "" {
		return nil, errors.New("logicalreceiver: SlotName is required")
	}
	if cfg.Apply == nil {
		return nil, errors.New("logicalreceiver: Apply is required")
	}
	rec := NewLogicalReceiver(cfg)
	if err := rec.dial(ctx); err != nil {
		return nil, err
	}
	return rec, nil
}

// dial opens a fresh connection and walks through the v3 startup
// and START_REPLICATION handshakes. The resulting r.conn / r.r /
// r.w are owned by the current iteration of Run.
// dial connects to the publisher and starts streaming.
func (r *LogicalReceiver) dial(ctx context.Context) error { return r.dialAndStream(ctx) }

// connect dials the publisher and completes the replication=database
// startup handshake, leaving the connection in command mode.
func (r *LogicalReceiver) connect(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errLogicalReceiverClosed
	}
	r.mu.Unlock()

	var (
		conn net.Conn
		err  error
	)
	if r.cfg.Dialer != nil {
		conn, err = r.cfg.Dialer(ctx)
	} else {
		dialer := net.Dialer{Timeout: r.cfg.DialTimeout}
		conn, err = dialer.DialContext(ctx, "tcp", r.cfg.PrimaryAddr)
	}
	if err != nil {
		return fmt.Errorf("logicalreceiver: dial %s: %w", r.cfg.PrimaryAddr, err)
	}

	fr := libpq.NewFrameReader(conn)
	fw := libpq.NewFrameWriter(conn)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = conn.Close()
		return errLogicalReceiverClosed
	}
	r.conn, r.r, r.w = conn, fr, fw
	r.mu.Unlock()

	if err := r.handshake(); err != nil {
		r.closeConn()
		return err
	}
	// libpqrcv_connect's ALWAYS_SECURE_SEARCH_PATH_SQL: the connection also
	// runs SQL queries, which must not resolve names through a schema
	// another publisher user can create objects in. M0149-0080d.
	if _, err := r.queryRows("SELECT pg_catalog.set_config('search_path', '', false);"); err != nil {
		r.closeConn()
		return fmt.Errorf("could not clear search path: %w", err)
	}
	return nil
}

// dialAndStream connects (connect) and starts streaming.
func (r *LogicalReceiver) dialAndStream(ctx context.Context) error {
	if err := r.connect(ctx); err != nil {
		return err
	}
	if err := r.startStreaming(); err != nil {
		r.closeConn()
		return err
	}
	return nil
}

// handshake performs the v3 startup with `replication=database`
// and drains frames until ReadyForQuery. The publisher's side
// is the existing goopg server.
// ErrPublisherConnect marks a failure to reach or log into the publisher
// (walrcv_connect returning NULL), as distinct from a replication command
// the publisher refused (*RemoteCommandError).
var ErrPublisherConnect = errors.New("could not connect to the publisher")

// RemoteCommandError is an ErrorResponse a publisher returned for a
// replication command (walrcv_exec's WALRCV_ERROR with res->sqlstate).
type RemoteCommandError struct {
	SQLState string
	Message  string
}

func (e *RemoteCommandError) Error() string { return "ERROR:  " + e.Message }

// runRemoteReplicationCommand connects to the publisher as a
// replication=database client, runs one replication command, and reads its
// reply up to ReadyForQuery.
func runRemoteReplicationCommand(ctx context.Context, cfg LogicalReceiverConfig, cmd string) error {
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	r := NewLogicalReceiver(cfg)
	if err := r.connect(ctx); err != nil {
		return fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	defer r.closeConn()
	if err := r.w.WriteQuery(cmd); err != nil {
		return fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	if err := r.w.Flush(); err != nil {
		return fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	var cmdErr *RemoteCommandError
	for {
		f, err := r.r.ReadFrame()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrPublisherConnect, err)
		}
		switch f.Type {
		case libpq.MsgErrorResponse:
			cmdErr = &RemoteCommandError{}
			for p := f.Payload; len(p) > 1; {
				code := p[0]
				end := bytes.IndexByte(p[1:], 0)
				if end < 0 {
					break
				}
				val := string(p[1 : 1+end])
				switch code {
				case 'C':
					cmdErr.SQLState = val
				case 'M':
					cmdErr.Message = val
				}
				p = p[2+end:]
			}
		case libpq.MsgReadyForQuery:
			if cmdErr != nil {
				return cmdErr
			}
			return nil
		}
	}
}

// CreateRemoteLogicalSlot creates the subscription's logical slot on the
// publisher, as CreateSubscription does through walrcv_create_slot with
// CRS_NOEXPORT_SNAPSHOT: `CREATE_REPLICATION_SLOT "name" LOGICAL pgoutput
// (SNAPSHOT 'nothing')`.
func CreateRemoteLogicalSlot(ctx context.Context, cfg LogicalReceiverConfig, failover ...bool) error {
	// libpqrcv_create_slot: "( [TWO_PHASE, ] [FAILOVER, ] SNAPSHOT 'nothing' )"
	// — CreateSubscription passes the subscription's failover option
	// (walrcv_create_slot). M0149-0072a.
	opts := ""
	if len(failover) > 0 && failover[0] {
		opts = "FAILOVER, "
	}
	return runRemoteReplicationCommand(ctx, cfg, fmt.Sprintf(`CREATE_REPLICATION_SLOT %s LOGICAL pgoutput (%sSNAPSHOT 'nothing')`, quoteSlotIdent(cfg.SlotName), opts))
}

// AlterRemoteSlot changes the subscription slot's two_phase / failover on
// the publisher, as walrcv_alter_slot does (libpqrcv_alter_slot):
// `ALTER_REPLICATION_SLOT "name" ( FAILOVER b, TWO_PHASE b )`. M0149-0068b.
func AlterRemoteSlot(ctx context.Context, cfg LogicalReceiverConfig, twoPhase, failover *bool) error {
	var opts []string
	if failover != nil {
		opts = append(opts, fmt.Sprintf("FAILOVER %t", *failover))
	}
	if twoPhase != nil {
		opts = append(opts, fmt.Sprintf("TWO_PHASE %t", *twoPhase))
	}
	if len(opts) == 0 {
		return nil
	}
	return runRemoteReplicationCommand(ctx, cfg, fmt.Sprintf(`ALTER_REPLICATION_SLOT %s ( %s )`, quoteSlotIdent(cfg.SlotName), strings.Join(opts, ", ")))
}

// DropRemoteSlot drops the subscription's slot on the publisher, as
// ReplicationSlotDropAtPubNode does: `DROP_REPLICATION_SLOT name WAIT`.
func DropRemoteSlot(ctx context.Context, cfg LogicalReceiverConfig) error {
	return runRemoteReplicationCommand(ctx, cfg, fmt.Sprintf(`DROP_REPLICATION_SLOT %s WAIT`, quoteSlotIdent(cfg.SlotName)))
}

// CheckRemotePublications dials the publisher and runs check_publications'
// query (subscriptioncmds.c:447-460) —
//
//	SELECT t.pubname FROM pg_catalog.pg_publication t WHERE t.pubname IN ('a', 'b')
//
// (names through quote_literal_cstr) — and returns the requested names the
// publisher does NOT report, in request order. A nil/empty pubs list is
// connect-only: AlterSubscription_refresh always dials (fetch_table_list
// follows it), so ALTER ... DROP PUBLICATION WITH (refresh = true) must
// reach a live publisher before its list change lands, and PG validates no
// names for DROP (validate_publications is NULL there).
//
// Error shapes for the caller's mapping: an unreachable publisher returns an
// ErrPublisherConnect-wrapped error; the publisher's own ErrorResponse
// returns a *RemoteCommandError (PG turns that into "could not receive list
// of publications from the publisher: %s").
func CheckRemotePublications(ctx context.Context, cfg LogicalReceiverConfig, pubs []string) ([]string, error) {
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	r := NewLogicalReceiver(cfg)
	if err := r.connect(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	defer r.closeConn()
	if len(pubs) == 0 {
		return nil, nil // connect-only dial succeeded
	}
	var cmd strings.Builder
	cmd.WriteString("SELECT t.pubname FROM\n pg_catalog.pg_publication t WHERE\n t.pubname IN (")
	for i, p := range pubs {
		if i > 0 {
			cmd.WriteString(", ")
		}
		cmd.WriteString(quotePublicationLiteral(p))
	}
	cmd.WriteString(")")
	rows, err := r.queryRows(cmd.String())
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for _, row := range rows {
		if len(row) > 0 && row[0] != nil {
			present[string(row[0])] = true
		}
	}
	var missing []string
	for _, p := range pubs {
		if !present[p] {
			missing = append(missing, p)
		}
	}
	return missing, nil
}

// queryRows runs one simple query on the already-connected receiver and
// collects its result set up to ReadyForQuery — the walrcv_exec twin for
// the tuple-returning subscriptioncmds.c queries (check_publications
// :447-460, fetch_table_list :2103-2160). The publisher's own
// ErrorResponse becomes a *RemoteCommandError; transport failures are
// ErrPublisherConnect-wrapped.
func (r *LogicalReceiver) queryRows(cmd string) ([][][]byte, error) {
	return queryRowsOn(r.r, r.w, cmd)
}

// queryRowsOn runs one simple query on an authenticated connection parked
// at ReadyForQuery and returns its DataRows, or the publisher's error.
func queryRowsOn(rd *libpq.FrameReader, wr *libpq.FrameWriter, cmd string) ([][][]byte, error) {
	if err := wr.WriteQuery(cmd); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	if err := wr.Flush(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	var rows [][][]byte
	var cmdErr *RemoteCommandError
	for {
		f, err := rd.ReadFrame()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, err)
		}
		switch f.Type {
		case libpq.MsgDataRow:
			row, derr := decodeDataRow(f.Payload)
			if derr != nil {
				return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, derr)
			}
			rows = append(rows, row)
		case libpq.MsgErrorResponse:
			cmdErr = &RemoteCommandError{}
			for p := f.Payload; len(p) > 1; {
				code := p[0]
				end := bytes.IndexByte(p[1:], 0)
				if end < 0 {
					break
				}
				val := string(p[1 : 1+end])
				switch code {
				case 'C':
					cmdErr.SQLState = val
				case 'M':
					cmdErr.Message = val
				}
				p = p[2+end:]
			}
		case libpq.MsgReadyForQuery:
			if cmdErr != nil {
				return nil, cmdErr
			}
			return rows, nil
		}
	}
}

// PubTable is one published table reported by fetch_table_list: the
// schema-qualified name. The third result column (attrs int2vector) is not
// consumed — goopg publications publish whole tables.
type PubTable struct {
	Schema string
	Name   string
}

// FetchPublicationTables dials the publisher and runs PG 16+'s
// fetch_table_list query (subscriptioncmds.c:2103-2160) over pubs,
// returning the published tables. The query is byte-verbatim PG's
// server_version >= 160000 branch:
//
//	SELECT DISTINCT n.nspname, c.relname, gpt.attrs
//	       FROM pg_class c
//	         JOIN pg_namespace n ON n.oid = c.relnamespace
//	         JOIN ( SELECT (pg_get_publication_tables(VARIADIC array_agg(pubname::text))).*
//	                FROM pg_publication
//	                WHERE pubname IN ( 'p', ... )) AS gpt
//	             ON gpt.relid = c.oid
func FetchPublicationTables(ctx context.Context, cfg LogicalReceiverConfig, pubs []string) ([]PubTable, error) {
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	r := NewLogicalReceiver(cfg)
	if err := r.connect(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	defer r.closeConn()
	var cmd strings.Builder
	cmd.WriteString("SELECT DISTINCT n.nspname, c.relname, gpt.attrs\n" +
		"       FROM pg_class c\n" +
		"         JOIN pg_namespace n ON n.oid = c.relnamespace\n" +
		"         JOIN ( SELECT (pg_get_publication_tables(VARIADIC array_agg(pubname::text))).*\n" +
		"                FROM pg_publication\n" +
		"                WHERE pubname IN ( ")
	for i, p := range pubs {
		if i > 0 {
			cmd.WriteString(", ")
		}
		cmd.WriteString(quotePublicationLiteral(p))
	}
	cmd.WriteString(" )) AS gpt\n             ON gpt.relid = c.oid")
	rows, err := r.queryRows(cmd.String())
	if err != nil {
		return nil, err
	}
	out := make([]PubTable, 0, len(rows))
	seen := map[[2]string]bool{}
	for _, row := range rows {
		if len(row) < 2 || row[0] == nil || row[1] == nil {
			continue
		}
		// The DISTINCT keeps (schema, name, attrs): a table seen twice is
		// published with two different column lists (fetch_table_list's
		// list_member check).
		key := [2]string{string(row[0]), string(row[1])}
		if seen[key] {
			return nil, &ColumnListConflictError{Schema: key[0], Name: key[1]}
		}
		seen[key] = true
		out = append(out, PubTable{Schema: key[0], Name: key[1]})
	}
	return out, nil
}

// CheckPublicationsOrigin is check_publications_origin's publisher query
// (subscriptioncmds.c): the publications among pubs that publish a table
// the publisher itself subscribes to (directly, or through a partition
// ancestor or descendant) — so copy_data with origin = none might copy
// data that came from another origin. exclude names (schema, table) pairs
// the subscriber already has (ALTER SUBSCRIPTION ... REFRESH's
// subrel_local_oids). The query text is PG's, verbatim. M0149-0062a.
func CheckPublicationsOrigin(ctx context.Context, cfg LogicalReceiverConfig, pubs []string, exclude [][2]string) ([]string, error) {
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	r := NewLogicalReceiver(cfg)
	if err := r.connect(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	defer r.closeConn()
	var cmd strings.Builder
	cmd.WriteString("SELECT DISTINCT P.pubname AS pubname\n" +
		"FROM pg_publication P,\n" +
		"     LATERAL pg_get_publication_tables(P.pubname) GPT\n" +
		"     JOIN pg_subscription_rel PS ON (GPT.relid = PS.srrelid OR" +
		"     GPT.relid IN (SELECT relid FROM pg_partition_ancestors(PS.srrelid) UNION" +
		"                   SELECT relid FROM pg_partition_tree(PS.srrelid))),\n" +
		"     pg_class C JOIN pg_namespace N ON (N.oid = C.relnamespace)\n" +
		"WHERE C.oid = GPT.relid AND P.pubname IN (")
	for i, p := range pubs {
		if i > 0 {
			cmd.WriteString(", ")
		}
		cmd.WriteString(quotePublicationLiteral(p))
	}
	cmd.WriteString(")\n")
	for _, e := range exclude {
		fmt.Fprintf(&cmd, "AND NOT (N.nspname = '%s' AND C.relname = '%s')\n", e[0], e[1])
	}
	rows, err := r.queryRows(cmd.String())
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	for _, row := range rows {
		if len(row) < 1 || row[0] == nil || seen[string(row[0])] {
			continue
		}
		seen[string(row[0])] = true
		out = append(out, string(row[0]))
	}
	return out, nil
}

// ColumnListConflictError is fetch_table_list's refusal of a table that the
// subscription's publications publish with different column lists.
// M0149-0060.
type ColumnListConflictError struct{ Schema, Name string }

func (e *ColumnListConflictError) Error() string {
	return fmt.Sprintf("cannot use different column lists for table \"%s.%s\" in different publications", e.Schema, e.Name)
}

// PublisherConn is an authenticated publisher connection parked at
// ReadyForQuery with framed I/O — exactly the shape RunTableSyncManager's
// OpenConn contract demands (upstream's fresh per-tablesync-worker
// connection; RunTableSync drives COPY <rel> TO STDOUT over it).
type PublisherConn struct {
	Reader *libpq.FrameReader
	Writer *libpq.FrameWriter
	Close  func() error
}

// OpenPublisherConn dials and authenticates one publisher connection
// (replication=database startup, like the slot / publication-check path —
// the walsender falls plain verbs through to the regular handler, so COPY
// rides it), without entering any replication stream.
func OpenPublisherConn(ctx context.Context, cfg LogicalReceiverConfig) (*PublisherConn, error) {
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 10 * time.Second
	}
	r := NewLogicalReceiver(cfg)
	if err := r.connect(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublisherConnect, err)
	}
	return &PublisherConn{Reader: r.r, Writer: r.w, Close: func() error { r.closeConn(); return nil }}, nil
}

// quotePublicationLiteral mirrors quote_literal_cstr: single-quoted,
// embedded single quotes doubled.
func quotePublicationLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// quoteSlotIdent double-quotes a slot name (quote_identifier; slot names
// are restricted to [a-z0-9_], so no escaping is needed).
func quoteSlotIdent(name string) string { return `"` + name + `"` }

func (r *LogicalReceiver) handshake() error {
	params := map[string]string{
		"user":        r.cfg.User,
		"replication": "database",
		// libpqrcv_connect: the subscription's options first, then the
		// settings that make the publisher's output unambiguous, which
		// therefore win.
		"options": r.cfg.Options + " -c datestyle=ISO -c intervalstyle=postgres -c extra_float_digits=3",
	}
	if r.cfg.ApplicationName != "" {
		params["application_name"] = r.cfg.ApplicationName
	}
	if r.cfg.Database != "" {
		params["database"] = r.cfg.Database
	}
	if err := r.w.WriteStartupMessage(params); err != nil {
		return fmt.Errorf("logicalreceiver: write startup: %w", err)
	}
	if err := r.w.Flush(); err != nil {
		return fmt.Errorf("logicalreceiver: flush startup: %w", err)
	}
	for {
		f, err := r.r.ReadFrame()
		if err != nil {
			return fmt.Errorf("logicalreceiver: handshake read: %w", err)
		}
		switch f.Type {
		case libpq.MsgErrorResponse:
			return fmt.Errorf("logicalreceiver: server rejected startup: %s",
				summariseErrorResponse(f.Payload))
		case libpq.MsgReadyForQuery:
			return nil
		}
	}
}

// startStreaming sends START_REPLICATION SLOT … LOGICAL with the
// proto-version + publication-names options block and waits for
// CopyBoth. The start LSN is the apply worker's last commit
// (atomic) — falling back to the configured StartLSN on the very
// first iteration before any commit has been applied.
func (r *LogicalReceiver) startStreaming() error {
	start := r.applyLSN.Load()
	if start == 0 {
		start = r.cfg.StartLSN
	}
	proto := r.cfg.ProtoVersion
	switch r.cfg.Streaming {
	case "on":
		if proto < 2 {
			proto = 2 // LOGICALREP_PROTO_STREAM_VERSION_NUM
		}
	case "parallel":
		if proto < 4 {
			proto = 4 // LOGICALREP_PROTO_STREAM_PARALLEL_VERSION_NUM
		}
	}
	if r.cfg.TwoPhase && proto < 3 {
		proto = 3 // LOGICALREP_PROTO_TWOPHASE_VERSION_NUM
	}
	// A reconnect receives every partly streamed transaction again from
	// its first segment.
	r.inStream = false
	if r.cfg.Apply != nil {
		r.cfg.Apply.ResetStreams()
	}
	cmd := buildStartLogicalReplicationCommand(r.cfg.SlotName, start, proto, r.cfg.Publications)
	if r.cfg.Streaming == "on" || r.cfg.Streaming == "parallel" {
		cmd = strings.TrimSuffix(cmd, ")") + ", \"streaming\" '" + r.cfg.Streaming + "')"
	}
	if r.cfg.TwoPhase {
		cmd = strings.TrimSuffix(cmd, ")") + ", \"two_phase\" 'on')"
	}
	if r.cfg.Binary {
		cmd = strings.TrimSuffix(cmd, ")") + ", \"binary\" 'true')"
	}
	// libpqrcv_startstreaming sends origin to a server >= 16 (both a
	// PG 18 publisher and goopg's walsender parse it). M0149-0062a.
	origin := "any"
	if r.cfg.Origin != "" {
		origin = r.cfg.Origin
	}
	cmd = strings.TrimSuffix(cmd, ")") + ", origin '" + origin + "')"
	if err := r.w.WriteQuery(cmd); err != nil {
		return fmt.Errorf("logicalreceiver: write START_REPLICATION: %w", err)
	}
	if err := r.w.Flush(); err != nil {
		return fmt.Errorf("logicalreceiver: flush START_REPLICATION: %w", err)
	}
	for {
		f, err := r.r.ReadFrame()
		if err != nil {
			return fmt.Errorf("logicalreceiver: start-stream read: %w", err)
		}
		switch f.Type {
		case libpq.MsgCopyBothResponse:
			return nil
		case libpq.MsgErrorResponse:
			return fmt.Errorf("logicalreceiver: START_REPLICATION rejected: %s",
				summariseErrorResponse(f.Payload))
		}
	}
}

// Run drives the receive loop in a reconnect-aware outer loop.
// Each iteration dials the publisher, drives the frame loop until
// the link breaks, then either retries with bounded exponential
// backoff (on a transient error) or returns (on a permanent error
// or ctx cancellation).
//
// On every iteration boundary the apply worker is force-rolled-
// back to discard any partial transaction so the next iteration
// starts from a clean slate; the apply worker itself persists
// across iterations and its applyLSN drives the resume position.
func (r *LogicalReceiver) Run(ctx context.Context) error {
	backoff := r.cfg.InitialBackoff

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Reuse a pre-dialed connection (the DialLogicalReceiver
		// path) for the first iteration only. All subsequent
		// iterations dial via runOnce.
		r.mu.Lock()
		preDialed := r.conn != nil && !r.closed
		r.mu.Unlock()

		closeStat := func() {}
		if r.cfg.OpenStat != nil {
			r.stat, closeStat = r.cfg.OpenStat()
		}

		var iterErr error
		if preDialed {
			iterErr = r.streamFrames(ctx)
		} else {
			iterErr = r.runOnce(ctx)
		}

		// Per-iteration teardown: close socket + roll back any
		// half-applied transaction. The apply worker survives.
		r.closeConn()
		r.cfg.Apply.SafeRollback()
		r.stat = nil
		closeStat()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ae *applyLoopError
		if errors.As(iterErr, &ae) && r.cfg.OnApplyError != nil {
			r.cfg.OnApplyError()
		}
		if errors.Is(iterErr, errLogicalReceiverClosed) {
			return nil
		}
		if iterErr == nil || errors.Is(iterErr, io.EOF) {
			// Clean EOF: publisher sent CopyDone or socket
			// closed cleanly. Reset backoff and reconnect
			// immediately — the publisher likely just
			// rotated; the slot still has WAL queued.
			backoff = r.cfg.InitialBackoff
			continue
		}
		if isPermanent(iterErr) {
			return iterErr
		}

		// Transient — sleep with ±20% jitter, then retry.
		jitter := time.Duration(0)
		if j := int64(backoff / 5); j > 0 {
			jitter = time.Duration(rand.Int63n(j))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff + jitter):
		}
		backoff = nextBackoff(backoff, r.cfg.MaxBackoff)
	}
}

// runOnce performs one connect → handshake → stream cycle. Errors
// returned by runOnce are classified by isPermanent in Run.
func (r *LogicalReceiver) runOnce(ctx context.Context) error {
	if err := r.dial(ctx); err != nil {
		return err
	}
	return r.streamFrames(ctx)
}

// applyLoopError marks an error raised inside LogicalRepApplyLoop, which
// start_apply counts. M0149-0082a.
type applyLoopError struct{ err error }

func (e *applyLoopError) Error() string { return e.err.Error() }
func (e *applyLoopError) Unwrap() error { return e.err }

// streamFrames runs the streaming loop. It returns io.EOF itself only when the
// publisher ended the stream with CopyDone. A walsender shutdown and a
// connection that just closed are errors, as in PG. They still match io.EOF,
// so Run reconnects at once.
func (r *LogicalReceiver) streamFrames(ctx context.Context) error {
	err := r.streamLoop(ctx)
	if err == nil || err == io.EOF || ctx.Err() != nil ||
		errors.Is(err, errLogicalReceiverClosed) || executor.IsApplyWorkerRestart(err) {
		return err
	}
	return &applyLoopError{err}
}

// streamFrames is the inner receive loop: read frames from r.r
// until ctx is cancelled or the link breaks. Pulled out of Run so
// the pre-dialed (DialLogicalReceiver) and reconnect-loop paths
// share the same frame-handling logic.
func (r *LogicalReceiver) streamLoop(ctx context.Context) error {
	// Snapshot the per-iteration reader under the mutex so the
	// reader goroutine doesn't race with closeConn() / Close()
	// which both nil out r.r and r.w. The reader still observes
	// the right peer because closing the conn breaks ReadFrame
	// with an error, terminating the goroutine cleanly.
	r.mu.Lock()
	fr := r.r
	r.mu.Unlock()
	if fr == nil {
		return errLogicalReceiverClosed
	}

	status := newStatusClock(r.cfg.StatusIntervalFunc, r.cfg.StatusInterval)
	defer status.ticker.Stop()
	// A worker before this one may have left an unflushed commit.
	if len(r.unflushed) == 0 {
		r.noteCommitted(r.applyLSN.Load())
	}
	var flushPoll <-chan time.Time

	frames := make(chan libpq.Frame, 64)
	errCh := make(chan error, 1)
	readerCtx, cancelReader := context.WithCancel(ctx)
	defer cancelReader()

	go func() {
		defer close(frames)
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				select {
				case errCh <- err:
				case <-readerCtx.Done():
				}
				return
			}
			payload := make([]byte, len(f.Payload))
			copy(payload, f.Payload)
			select {
			case frames <- libpq.Frame{Type: f.Type, Payload: payload}:
			case <-readerCtx.Done():
				return
			}
		}
	}()

	for {
		// LogicalRepApplyLoop wakes after WalWriterDelay while a commit is not
		// flushed: a publisher may wait for it.
		if flushPoll == nil && len(r.unflushed) > 0 && r.cfg.FlushPollFunc != nil {
			flushPoll = time.After(r.cfg.FlushPollFunc())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-flushPoll:
			flushPoll = nil
			if r.reports() && r.statusMoved() {
				if err := r.sendStatus(); err != nil {
					return err
				}
			}
		case f, ok := <-frames:
			if !ok {
				// The reader closes frames after its error, so every frame
				// received before the error is handled first: one of them
				// may end the stream cleanly. M0149-0082a.
				select {
				case err := <-errCh:
					return fmt.Errorf("could not receive data from WAL stream: %w", err)
				default:
					return ctx.Err()
				}
			}
			if err := r.handleFrame(f); err != nil {
				return err
			}
			// As LogicalRepApplyLoop, only when nothing more has come: a reply
			// for each of many small transactions costs more than they do.
			if r.statusDue && len(frames) == 0 {
				r.statusDue = false
				if r.reports() && r.statusMoved() {
					_ = r.sendStatus()
				}
			}
		case <-status.ticker.C:
			if !status.due() {
				continue
			}
			if err := r.sendStatus(); err != nil {
				return err
			}
		}
	}
}

func (r *LogicalReceiver) handleFrame(f libpq.Frame) error {
	switch f.Type {
	case libpq.MsgCopyData:
		return r.handleCopyData(f.Payload)
	case libpq.MsgCopyDone:
		return io.EOF
	case libpq.MsgCommandComplete:
		// A walsender that is shutting down sends only CommandComplete
		// (WalSndDone), which ends the copy. PG logs "data stream from
		// publisher has ended", then walrcv_endstreaming fails, still inside
		// the apply loop, so start_apply counts an error. Seen with a PG 18.3
		// publisher and subscriber. M0149-0082a.
		return fmt.Errorf("could not send end-of-streaming message to primary: no COPY in progress: %w", io.EOF)
	case libpq.MsgErrorResponse:
		return fmt.Errorf("logicalreceiver: server error mid-stream: %s",
			summariseErrorResponse(f.Payload))
	}
	return nil
}

func (r *LogicalReceiver) handleCopyData(payload []byte) error {
	parsed, kind, err := libpq.DecodeReplicationMessage(payload)
	if err != nil {
		return fmt.Errorf("logicalreceiver: decode replication message: %w", err)
	}
	switch kind {
	case libpq.ReplMsgWALData:
		m := parsed.(*libpq.WALDataMessage)
		r.noteReceived(m.StartLSN)
		r.noteReceived(m.EndLSN)
		if r.stat != nil {
			r.stat.UpdateStats(r.lastReceived.Load(), m.SendTime, false)
		}
		if len(m.WALBytes) == 0 {
			return nil
		}
		// Each 'w' payload carries one pgoutput message in
		// logical mode. Hand the bytes to the decoder, then
		// dispatch through the apply worker.
		// Stream segments (protocol >= 2): inside one, change messages carry
		// their xid after the kind byte; stream aborts carry abort_lsn /
		// abort_time under streaming = parallel. M0149-0063b.
		decoded, err := xlog.DecodeMessageInStream(m.WALBytes, r.inStream, r.cfg.Streaming == "parallel")
		if err != nil {
			return fmt.Errorf("logicalreceiver: pgoutput decode: %w", err)
		}
		switch decoded.Kind {
		case 'S':
			r.inStream = true
		case 'E':
			r.inStream = false
		}
		switch decoded.Kind {
		case 'B':
			r.inXact.Store(true)
		case 'C':
			defer r.inXact.Store(false)
		}
		commitLSN, err := r.cfg.Apply.ApplyMessage(decoded)
		if err != nil {
			r.cfg.Apply.SafeRollback()
			return fmt.Errorf("logicalreceiver: apply pgoutput kind=%q: %w",
				decoded.Kind, err)
		}
		// Advance applyLSN monotonically on every commit so the
		// next standby-status frame moves the slot's
		// confirmed_flush_lsn forward and a reconnect resumes
		// at exactly the right byte.
		advanced := false
		if commitLSN > 0 {
			r.noteCommitted(commitLSN)
			for {
				cur := r.applyLSN.Load()
				if commitLSN <= cur {
					break
				}
				if r.applyLSN.CompareAndSwap(cur, commitLSN) {
					advanced = true
					break
				}
			}
		}
		// Eagerly push (streamLoop) a standby-status frame on commit so the
		// publisher's pg_stat_replication.{flush_lsn,replay_lsn}
		// reflects the freshly applied LSN within one RTT. Without
		// this the apply confirmation only reaches the publisher on
		// the next StatusInterval tick (default 10 s), which makes
		// any sync-rep-shaped invariant (M0103-0007 rung 26) slow
		// to converge. Send-error is swallowed: the next ticker tick
		// retries, and the receiver's reconnect loop will surface
		// hard link failures via the read side.
		if advanced {
			r.statusDue = true
		}
	case libpq.ReplMsgKeepalive:
		ka := parsed.(*libpq.KeepaliveMessage)
		r.noteReceived(ka.WALEnd)
		if r.stat != nil {
			r.stat.UpdateStats(r.lastReceived.Load(), ka.SendTime, true)
		}
		// LogicalRepApplyLoop re-reads the subscription between
		// transactions (maybe_reread_subscription): a lost owner
		// superuser restarts the worker even while idle. M0149-0057a.
		if !r.inXact.Load() {
			if err := r.cfg.Apply.CheckSubscription(); err != nil {
				return fmt.Errorf("logicalreceiver: %w", err)
			}
			// process_syncing_tables(last_received) on an idle stream:
			// a synced rel becomes READY once the stream passes its sync
			// LSN even when no further commit arrives. M0149-0061b.
			r.cfg.Apply.PromoteSyncedRels(ka.WALEnd)
		}
		// send_feedback(last_received, reply_requested, false): a
		// requested reply is forced; otherwise one goes out only when
		// the reported positions moved.
		if ka.ReplyRequested || r.reports() && r.statusMoved() {
			return r.sendStatus()
		}
	}
	return nil
}

// noteReceived raises lastReceived to lsn.
func (r *LogicalReceiver) noteReceived(lsn uint64) {
	for {
		cur := r.lastReceived.Load()
		if lsn <= cur || r.lastReceived.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// flushPos is FlushPosition: a remote transaction and its local commit record.
type flushPos struct{ remote, local uint64 }

// noteCommitted is store_flush_position, for a commit that is not flushed yet
// (synchronous_commit = off, the default of a subscription).
func (r *LogicalReceiver) noteCommitted(remote uint64) {
	local := r.cfg.Apply.LocalCommitLSN()
	if remote > 0 && local > r.cfg.Apply.LocalFlushLSN() {
		r.unflushed = append(r.unflushed, flushPos{remote, local})
	} else if len(r.unflushed) == 0 {
		r.flushedRemote = max(r.flushedRemote, remote)
	}
}

// feedbackPositions is send_feedback's position choice (worker.c):
// write is the last received position. While a transaction is in progress or
// a commit waits for its local flush (have_pending_txes), apply is the last
// applied commit, and flush the last one that is on this server's disk: the
// publisher drops the WAL before it, so a crash here must not lose it.
// Otherwise both are the last received position — everything received has then
// been applied, so an idle subscriber confirms up to the publisher's keepalive
// walEnd. No position goes backwards.
//
// inXact covers only Begin..Commit. Prepared and streamed transactions need
// no such mark: until the message that ends them, the publisher sends nothing
// at or past their end, and that message is applied before the next reply
// (TestSubscriptionFeedbackHeldApply).
func (r *LogicalReceiver) feedbackPositions() (write, flush, apply uint64) {
	if len(r.unflushed) > 0 { // get_flush_position
		done, n := r.cfg.Apply.LocalFlushLSN(), 0
		for n < len(r.unflushed) && r.unflushed[n].local <= done {
			r.flushedRemote = max(r.flushedRemote, r.unflushed[n].remote)
			n++
		}
		r.unflushed = append(r.unflushed[:0], r.unflushed[n:]...)
	}
	apply = r.applyLSN.Load()
	write = max(r.lastReceived.Load(), apply)
	switch {
	case len(r.unflushed) > 0:
		flush = r.flushedRemote
	case r.inXact.Load():
		flush = apply
	default:
		flush, apply = write, write
	}
	return max(write, r.lastSentWrite.Load()), max(flush, r.lastSentFlush.Load()), max(apply, r.lastSentApply.Load())
}

// statusMoved reports whether a reply now would carry new positions.
func (r *LogicalReceiver) statusMoved() bool {
	write, flush, apply := r.feedbackPositions()
	return write != r.lastSentWrite.Load() || flush != r.lastSentFlush.Load() || apply != r.lastSentApply.Load()
}

// reports is false with wal_receiver_status_interval = 0 (send_feedback).
func (r *LogicalReceiver) reports() bool {
	return r.cfg.StatusIntervalFunc == nil || r.cfg.StatusIntervalFunc() > 0
}

func (r *LogicalReceiver) sendStatus() error {
	// flush_lsn drives the publisher's SyncRep wait queue (M0102-0005 /
	// M0103-0005) and the slot's confirmed_flush_lsn, apply_lsn those that
	// wait with remote_apply. M0149-0040a.
	write, flush, apply := r.feedbackPositions()
	r.lastSentWrite.Store(write)
	r.lastSentFlush.Store(flush)
	r.lastSentApply.Store(apply)
	frame := libpq.EncodeStandbyStatusUpdate(write, flush, apply, time.Now().UTC(), false)
	r.mu.Lock()
	w := r.w
	r.mu.Unlock()
	if w == nil {
		return errLogicalReceiverClosed
	}
	if err := w.WriteCopyData(frame); err != nil {
		return err
	}
	return w.Flush()
}

// ApplyLSN returns the last commit LSN the apply worker has
// committed locally. Useful for tests + observability.
func (r *LogicalReceiver) ApplyLSN() uint64 {
	return r.applyLSN.Load()
}

// closeConn closes the active connection (if any) and clears the
// per-iteration r/w handles. Safe to call from any goroutine and
// idempotent within a single iteration. The terminal `closed`
// flag is left untouched so the reconnect loop can decide whether
// to redial.
func (r *LogicalReceiver) closeConn() {
	r.mu.Lock()
	conn := r.conn
	r.conn = nil
	r.r = nil
	r.w = nil
	r.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// Close terminates the receiver permanently. After Close returns,
// any in-flight Run loop will observe ctx cancellation or
// errLogicalReceiverClosed on its next dial attempt and exit.
// Idempotent.
func (r *LogicalReceiver) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	conn := r.conn
	r.conn = nil
	r.r = nil
	r.w = nil
	r.mu.Unlock()
	r.cfg.Apply.SafeRollback()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// nextBackoff doubles the current delay up to the cap.
func nextBackoff(cur, max time.Duration) time.Duration {
	n := cur * 2
	if n > max || n <= 0 {
		return max
	}
	return n
}

// isPermanent classifies a runOnce error: permanent errors abort
// the reconnect loop, transient errors trigger a backoff retry.
//
// Permanent conditions: server-side rejection of START_REPLICATION
// (e.g. slot doesn't exist), apply-pipeline errors that wouldn't
// be helped by a fresh connection (decode failures, schema
// divergence), and the terminal-close sentinel.
//
// Everything else — TCP resets, dial timeouts, mid-stream io.EOF
// before CopyDone — is treated as transient.
func isPermanent(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errLogicalReceiverClosed) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// Caller observes ctx.Err() directly; treat as
		// "stop the loop" here so we never spin.
		return true
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "START_REPLICATION rejected: 55006:"):
		// object_in_use ("replication slot ... is active for PID ..."),
		// matched by its SQLSTATE because the text can be translated: the
		// publisher's walsender from a just-dead connection
		// can still hold the slot for a moment — exactly the state an
		// eager worker restart (ALTER SUBSCRIPTION ... refresh) meets.
		// Transient: the loop retries with backoff and acquires the
		// slot, as PG's launcher relaunches the slot-active worker.
		return false
	case strings.Contains(msg, "START_REPLICATION rejected"):
		return true
	case strings.Contains(msg, "server rejected startup"):
		return true
	case strings.Contains(msg, "pgoutput decode"):
		return true
	case strings.Contains(msg, "apply pgoutput"):
		return true
	case strings.Contains(msg, "decode replication message"):
		return true
	}
	return false
}

// buildStartLogicalReplicationCommand renders the wire-level
// START_REPLICATION command for logical mode. Mirrors upstream
// libpq's pgoutput-bound walreceiver shape so an upstream
// PostgreSQL primary parses it identically.
func buildStartLogicalReplicationCommand(slotName string, startLSN uint64, protoVersion int, pubs []string) string {
	opts := []string{
		fmt.Sprintf("\"proto_version\" '%d'", protoVersion),
	}
	if len(pubs) > 0 {
		opts = append(opts,
			fmt.Sprintf("\"publication_names\" '%s'", strings.Join(pubs, ",")))
	}
	return fmt.Sprintf("START_REPLICATION SLOT %s LOGICAL %s (%s)",
		slotName, formatLSN(startLSN), strings.Join(opts, ", "))
}
