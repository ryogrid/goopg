// Per-slot logical-decoding loop for the M0008 pipeline.
//
// `SlotDecoder` is the long-lived consumer one logical replication
// slot starts up. It owns a `*RecordIterator` anchored at the
// slot's `RestartLSN`, drives a `*Decoder` (and through it, an
// `OutputPlugin`) via the `Classify` dispatch, and advances the
// slot's `ConfirmedFlushLSN` on each successful commit so a
// restart resumes from the right position.
//
// One goroutine per active slot; the loop is sequential by design.
// The slot foundation lives in `slots.go`, the reorder buffer in
// `reorder.go`, the decoder + OutputPlugin contract in
// `decoder.go`, and the per-record classifier in `classifier.go`.
//
// See docs/design/0008-0001-logical-decoding-pipeline.md.
package xlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/goopg/goopg/internal/storage"
)

// SlotDecoder runs the WAL → reorder buffer → output plugin
// pipeline for one logical slot. Construct one per slot, call
// Run(ctx), Close on ctx cancellation.
//
// The HISTORIC snapshot bundle (Snapshot field) freezes the
// catalog and MVCC view at slot-decoder construction time so
// plugins can interpret tuple bytes against a stable schema
// shape. Plugins reach the snapshot through whatever surface
// the OutputPlugin implementer wires up — the SlotDecoder
// keeps it as state but doesn't propagate it through the
// `Begin` / `Change` / `Commit` interface today. pgoutput
// (0008-0002) adds that wiring.
type SlotDecoder struct {
	slotName string
	slots    *Slots
	iter     *RecordIterator
	decoder  *Decoder

	// Snapshot is the slot-creation-time HISTORIC view a
	// plugin uses to resolve relations and decide tuple
	// visibility. Set by NewSlotDecoderWithSnapshot;
	// NewSlotDecoder leaves it zero-valued so existing tests
	// stay green.
	Snapshot SlotSnapshot

	// beforeRecord / afterRecord run around each record's Classify.
	// The logical walsender uses them as logical decoding's
	// ctx->write_location (the LSN its pgoutput messages carry) and
	// reader EndRecPtr (its sentPtr). M0149-0040b.
	beforeRecord, afterRecord func(rec Record)

	// gate, when set, runs before each record is decoded and may block:
	// the logical walsender's wait for synchronized_standby_slots
	// (WalSndWaitForWal → NeedToWaitForStandbys). An error ends Run.
	// M0149-0072e.
	gate func(ctx context.Context, rec Record) error

	// feedbackOnly: the slot's confirmed position moves only on the
	// consumer's feedback, not on each decoded commit (SetFeedbackOnly).
	feedbackOnly bool
	// safeRestart is the latest restart point that loses no in-flight
	// transaction (Decoder.SafeRestartLSN after the last record), read by
	// the feedback goroutine. M0149-0057c.
	safeRestart atomic.Uint64
	startLSN    uint64
	sentMu      sync.Mutex
	sent        []sentTxn
}

// SafeRestartLSN is the latest point the slot's restart_lsn may move to:
// decoding restarted there sees every transaction not yet committed. Zero
// until the first record is decoded.
func (s *SlotDecoder) SafeRestartLSN() uint64 { return s.safeRestart.Load() }

// RestartCapFor is how far restart_lsn may move once the subscriber has
// flushed through flush: no later than the first record of any transaction
// it has not finished — one sent but committing after flush, or one still
// being decoded. PG keeps restart_lsn at such a transaction's start
// (candidate_restart_lsn from xl_running_xacts). M0149-0057c.
func (s *SlotDecoder) RestartCapFor(flush uint64) uint64 {
	cap := flush
	if safe := s.safeRestart.Load(); safe == 0 {
		return 0
	} else if safe < cap {
		cap = safe
	}
	s.sentMu.Lock()
	keep := s.sent[:0]
	for _, t := range s.sent {
		if t.commitEnd <= flush {
			continue
		}
		keep = append(keep, t)
		if t.restart < cap {
			cap = t.restart
		}
	}
	s.sent = keep
	s.sentMu.Unlock()
	return cap
}

// sentTxn is one transaction handed to the plugin and not yet known to be
// flushed by the subscriber.
type sentTxn struct{ commitEnd, restart uint64 }

func (s *SlotDecoder) noteSent(commitEnd, restart uint64) {
	s.sentMu.Lock()
	s.sent = append(s.sent, sentTxn{commitEnd, restart})
	s.sentMu.Unlock()
}

// SetFeedbackOnly stops Run from advancing the slot on every decoded commit.
// A logical walsender sets it: PG moves confirmed_flush_lsn only when the
// subscriber reports what it has flushed (LogicalConfirmReceivedLocation),
// so a subscriber that restarts before applying a transaction receives it
// again; advancing on decode lost it. Skip-through-start keeps an already
// applied transaction from being sent twice (Decoder.SetSkipThrough).
// M0149-0057c.
func (s *SlotDecoder) SetFeedbackOnly(on bool) {
	s.feedbackOnly = on
	if on {
		s.decoder.SetSentHook(s.noteSent)
	} else {
		s.decoder.SetSentHook(nil)
	}
}

// SetWriteLocationHook is Decoder.SetWriteLocationHook.
func (s *SlotDecoder) SetWriteLocationHook(fn func(lsn uint64)) { s.decoder.SetWriteLocationHook(fn) }

// SetStatsHook forwards to Decoder.SetStatsHook (pg_stat_replication_slots).
func (s *SlotDecoder) SetStatsHook(fn func(txns, bytes int64)) { s.decoder.SetStatsHook(fn) }

// SetStreaming is Decoder.SetStreaming.
func (s *SlotDecoder) SetStreaming(limitBytes int64, immediate bool) {
	s.decoder.SetStreaming(limitBytes, immediate)
}

// SetTwoPhase is Decoder.SetTwoPhase. M0149-0068a.
func (s *SlotDecoder) SetTwoPhase(on bool, twoPhaseAt uint64) { s.decoder.SetTwoPhase(on, twoPhaseAt) }

// SetTopLevelResolver is Decoder.SetTopLevelResolver. M0149-0064.
func (s *SlotDecoder) SetTopLevelResolver(fn func(storage.TransactionID) storage.TransactionID) {
	s.decoder.SetTopLevelResolver(fn)
}

// SetOriginFilter is Decoder.SetOriginFilter.
func (s *SlotDecoder) SetOriginFilter(fn func(origin uint16) bool) { s.decoder.SetOriginFilter(fn) }

// SetSkipThrough is Decoder.SetSkipThrough.
func (s *SlotDecoder) SetSkipThrough(lsn uint64) { s.decoder.SetSkipThrough(lsn) }

// SetRecordGate installs gate (see SlotDecoder.gate).
func (s *SlotDecoder) SetRecordGate(gate func(ctx context.Context, rec Record) error) { s.gate = gate }

// SetRecordHooks installs callbacks run before and after each record
// is classified (either may be nil). Must be called before Run.
func (s *SlotDecoder) SetRecordHooks(before, after func(rec Record)) {
	s.beforeRecord, s.afterRecord = before, after
}

// SetFlushedPageReads is RecordIterator.SetFlushedPageReads. Must be called
// before Run.
func (s *SlotDecoder) SetFlushedPageReads(onRead func(n int)) {
	s.iter.SetFlushedPageReads(onRead)
}

// SetDatabase limits decoded logical messages to the slot's database
// (Decoder.SetDatabase).
func (s *SlotDecoder) SetDatabase(dbOid uint32) { s.decoder.SetDatabase(dbOid) }

// NewSlotDecoder wires a logical-slot consumer. `slotName` must
// already exist in `slots` (created via `Slots.CreateLogical`).
// The iterator is anchored at the slot's current `RestartLSN`.
// `plugin` receives Begin / Change / Commit calls; pass a real
// pgoutput implementation in production, a recording stub in
// tests.
func NewSlotDecoder(slots *Slots, slotName string, w *Writer, walDir string, segSize int64, plugin OutputPlugin) (*SlotDecoder, error) {
	if slots == nil {
		return nil, errors.New("wal: NewSlotDecoder: nil slots")
	}
	if plugin == nil {
		return nil, errors.New("wal: NewSlotDecoder: nil plugin")
	}
	slot, err := slots.Get(slotName)
	if err != nil {
		return nil, fmt.Errorf("wal: NewSlotDecoder %q: %w", slotName, err)
	}
	if slot.Kind != SlotLogical {
		return nil, fmt.Errorf("%w: slot %q is %q, want %q",
			ErrSlotKindMismatch, slotName, slot.Kind, SlotLogical)
	}
	// A logical slot's RestartLSN is a 0-based PG LSN — the end of the last
	// record it covers, i.e. the next record's 0-based start — because a
	// subscriber confirms 0-based positions into it (M0149-0040f). The
	// iterator takes the record's 1-based start.
	start := slot.RestartLSN
	if start > 0 {
		start++
	}
	it, err := NewRecordIterator(w, walDir, segSize, start)
	if err != nil {
		return nil, fmt.Errorf("wal: NewSlotDecoder iterator: %w", err)
	}
	return &SlotDecoder{
		slotName: slotName,
		slots:    slots,
		iter:     it,
		decoder:  NewDecoder(plugin),
		startLSN: slot.RestartLSN,
	}, nil
}

// NewSlotDecoderWithSnapshot is the M0008-aware constructor that
// freezes a HISTORIC catalog + MVCC view at decoder-construction
// time and stuffs it on the returned `SlotDecoder.Snapshot`. The
// snapshot is what a real OutputPlugin (pgoutput in 0008-0002)
// will consult to interpret tuple bytes against a stable schema
// shape; passing the bundle in at construction means the
// plugin's view of the catalog doesn't drift mid-stream.
//
// Mirrors NewSlotDecoder otherwise. See
// docs/design/0008-0001-logical-decoding-pipeline.md.
func NewSlotDecoderWithSnapshot(slots *Slots, slotName string, w *Writer, walDir string, segSize int64, plugin OutputPlugin, snap SlotSnapshot) (*SlotDecoder, error) {
	d, err := NewSlotDecoder(slots, slotName, w, walDir, segSize, plugin)
	if err != nil {
		return nil, err
	}
	d.Snapshot = snap
	return d, nil
}

// Close releases the iterator subscription. Safe to call multiple
// times. Intended to be deferred next to NewSlotDecoder.
func (s *SlotDecoder) Close() error {
	if s == nil || s.iter == nil {
		return nil
	}
	return s.iter.Close()
}

// Run drives the loop until ctx is cancelled or the writer closes.
//
// On every record:
//
//   - Classify dispatches into the reorder buffer / plugin.
//   - For commit records, after a successful plugin Commit, the
//     slot's ConfirmedFlushLSN is advanced to the record's EndLSN.
//     This is the on-disk "subscriber has applied through here"
//     anchor — restart from this LSN never replays a
//     committed-and-acked transaction.
//
// Plugin errors abort the run; the caller decides whether to
// re-create the SlotDecoder. Iterator errors propagate the same
// way. ctx.Cancelled / io.EOF are returned cleanly so a graceful
// shutdown distinguishes itself from a crash.
func (s *SlotDecoder) Run(ctx context.Context) error {
	prevEnd := s.startLSN
	for {
		rec, err := s.iter.Next(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if errors.Is(err, io.EOF) || errors.Is(err, ErrClosed) {
				return err
			}
			return fmt.Errorf("wal: slot %q decoder iterator: %w", s.slotName, err)
		}
		// A walsender that has decoded a switch as the last record is caught up
		// with the flush position, which is the end of the segment.
		rec.EndLSN = endOfRecord(rec, s.iter.segSize)
		if s.gate != nil {
			if err := s.gate(ctx, rec); err != nil {
				return err
			}
		}
		if s.beforeRecord != nil {
			s.beforeRecord(rec)
		}
		s.decoder.SetRecordStart(prevEnd)
		if err := Classify(s.decoder, rec); err != nil {
			return fmt.Errorf("wal: slot %q classify: %w", s.slotName, err)
		}
		prevEnd = rec.EndLSN
		s.safeRestart.Store(s.decoder.SafeRestartLSN(rec.EndLSN))
		if s.afterRecord != nil {
			s.afterRecord(rec)
		}
		// Advance the slot on commit boundaries. In PG's 0-based terms
		// rec.EndLSN is the commit record's EndRecPtr — where the next
		// record starts — which is what confirmed_flush_lsn holds
		// (a subscriber confirms the same value after applying the
		// commit). NewSlotDecoder turns it into the iterator's 1-based
		// start; storing EndLSN+1 here, as goopg once did, put the slot
		// one byte past the record end, so a resume from a position a
		// subscriber had confirmed read a misaligned header ("padding
		// bytes nonzero"). M0149-0040f.
		if !s.feedbackOnly && recordIsXactCommit(rec) {
			if err := s.slots.AdvanceConfirmedFlushLSN(s.slotName, rec.EndLSN); err != nil {
				return fmt.Errorf("wal: slot %q advance confirmed_flush_lsn: %w", s.slotName, err)
			}
		}
	}
}

// recordIsXactCommit reports whether rec is a commit record in EITHER of the
// two forms Classify dispatches, and it exists because the two must agree
// (review/260831-2 XL-4): the check used to test the native payload kind only,
// while every commit the server actually writes is PG-format
// (initdb/open.go's xact-marker hook calls EncodeXactCommitPG) and reaches
// ApplyCommit through classifyDecodedXLog. The slot's restart anchor therefore
// never moved and a restart re-delivered every commit since slot creation.
func recordIsXactCommit(rec Record) bool {
	if len(rec.Payload) > 0 {
		return rec.Payload[0] == RecordKindXactCommit
	}
	if rec.XLog == nil {
		return false
	}
	h := rec.XLog.Header
	op := h.Info & xlogXactOpMask
	return h.Rmid == RmgrXact && (op == xlogXactCommit || op == xlogXactCommitPrepared)
}
