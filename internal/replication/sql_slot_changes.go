package replication

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage"
)

// SQLSlotChanges is pg_logical_slot_get_binary_changes /
// pg_logical_slot_peek_binary_changes (logicalfuncs.c
// pg_logical_slot_get_changes_guts) for a pgoutput slot: it decodes the
// slot's WAL from its restart point to the end of WAL as of the call,
// through the pgoutput plugin with the given options (publication_names,
// messages; proto_version is accepted), and returns one row per message
// written — its LSN, its transaction's xid (0 for a non-transactional
// logical message) and its bytes. get (peek = false) then confirms the
// slot up to the end of what it read; peek leaves it. physDBOid is the
// connection's database (logical messages from another database are
// skipped), nsDBOid its catalog namespace. pid is the calling backend's
// pid: it holds the slot for the whole call, as PG's backend does.
//
// binary is false for pg_logical_slot_{get,peek}_changes, whose data
// column is text: the slot's plugin must then produce textual output
// (test_decoding), as pg_logical_slot_get_changes_guts checks.
//
// beforeSave, when given, runs where LogicalConfirmReceivedLocation saves a
// moved restart_lsn whose segment changed — PG's
// INJECTION_POINT("logical-replication-slot-advance-segment") — before the
// slot is updated; an error it returns (the point's "error" action, or a
// wait cut short by termination) aborts the call before the slot moves.
// M0149-0038.
func (s *Handler) SQLSlotChanges(pid int32, slotName string, peek, binary bool, options []string, physDBOid, nsDBOid uint32, beforeSave ...func() error) ([]executor.LogicalSlotChange, error) {
	if s.cfg.WAL == nil || s.cfg.Slots == nil || s.cfg.WALDirPath == "" {
		return nil, &executor.ExecError{Code: "0A000", Message: "logical decoding requires a configured WAL writer and slot registry"}
	}
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil, &executor.ExecError{Code: "0A000", Message: "logical decoding requires *catalog.InMemory backing"}
	}
	// pg_logical_slot_get_changes_guts: CheckLogicalDecodingRequirements
	// before the slot is acquired. M0149-0039.
	if msg := s.walLevelInsufficient(); msg != "" {
		return nil, &executor.ExecError{Code: "55000", Message: msg}
	}
	if err := s.cfg.Slots.Acquire(slotName, pid); err != nil {
		if errors.Is(err, xlog.ErrSlotNotFound) {
			return nil, &executor.ExecError{Code: "42704", Message: fmt.Sprintf("replication slot \"%s\" does not exist", slotName)}
		}
		var inv *xlog.SlotInvalidatedError
		if errors.As(err, &inv) {
			return nil, &executor.ExecError{Code: "55000", Message: err.Error(), Detail: inv.Detail()}
		}
		return nil, &executor.ExecError{Code: string(replicationSlotErrCode(err)), Message: err.Error()}
	}
	defer s.cfg.Slots.Release(slotName, pid)
	slot, err := s.cfg.Slots.Get(slotName)
	if err != nil {
		return nil, err
	}
	if slot.Kind != xlog.SlotLogical {
		return nil, &executor.ExecError{Code: "55000", Message: "cannot use physical replication slot for logical decoding"}
	}
	// CreateDecodingContext's database check, by the pg_database oid the
	// slot recorded. M0149-0035a.
	if slot.DatabaseOID != 0 && physDBOid != 0 && slot.DatabaseOID != physDBOid {
		return nil, &executor.ExecError{Code: "55000", Message: fmt.Sprintf("replication slot \"%s\" was not created in this database", slotName)}
	}
	// CreateDecodingContext: a slot synced from the primary is kept for
	// use after failover and cannot be decoded on the standby. M0149-0072c.
	if s.inRecovery() && slot.Synced {
		return nil, &executor.ExecError{Code: "55000",
			Message: fmt.Sprintf("cannot use replication slot \"%s\" for logical decoding", slotName),
			Detail:  syncedSlotDetail, Hint: "Specify another replication slot."}
	}
	if slot.Plugin != "" && slot.Plugin != "pgoutput" && slot.Plugin != "test_decoding" {
		return nil, &executor.ExecError{Code: "0A000", Message: fmt.Sprintf("logical decoding output plugin \"%s\" is not supported", slot.Plugin)}
	}
	if len(options)%2 != 0 {
		return nil, &executor.ExecError{Code: "0A000", Message: "array must have even number of elements"}
	}
	opts := map[string]string{}
	pairs := make([][2]string, 0, len(options)/2)
	for i := 0; i+1 < len(options); i += 2 {
		opts[strings.ToLower(options[i])] = options[i+1]
		pairs = append(pairs, [2]string{options[i], options[i+1]})
	}
	textual := slot.Plugin == "test_decoding"
	if !binary && !textual {
		// pgoutput's startup callback runs first and wants its two
		// options (pgoutput.c parse_output_parameters).
		for _, o := range []string{"proto_version", "publication_names"} {
			if _, ok := opts[o]; !ok {
				return nil, &executor.ExecError{Code: "22023", Message: fmt.Sprintf("option \"%s\" missing", o)}
			}
		}
		fn := "pg_logical_slot_get_changes"
		if peek {
			fn = "pg_logical_slot_peek_changes"
		}
		return nil, &executor.ExecError{Code: "0A000", Message: fmt.Sprintf(
			"logical decoding output plugin \"%s\" produces binary output, but function \"%s(name,pg_lsn,integer,text[])\" expects textual data",
			slot.Plugin, fn)}
	}

	dbOidVar := []uint32{nsDBOid}
	snap := xlog.BuildCatalogSnapshot(im, executor.RegOutRendererVisible(im,
		func(schema string) bool { return schema == "" || schema == "pg_catalog" || schema == "public" },
		dbOidVar...), dbOidVar...)
	history := s.cfg.WAL.DecodingHistory()
	if err := history.Load(context.Background(), s.cfg.WALDirPath, s.cfg.WALSegmentSize, slot.RestartLSN); err != nil {
		return nil, err
	}
	snap.UseHistory(history)
	col := &sqlChangeCollector{}
	var dec *xlog.Decoder
	if textual {
		td, terr := xlog.NewTestDecoding(snap, col, pairs)
		if terr != nil {
			return nil, &executor.ExecError{Code: "22023", Message: terr.Error()}
		}
		dec = xlog.NewDecoder(&textChangePlugin{td: td, col: col})
		// ctx->write_location: each row carries the LSN of the callback
		// that wrote it — the transaction's first record for BEGIN, the
		// change's, the commit record's for COMMIT.
		dec.SetWriteLocationHook(func(lsn uint64) { col.lsn = lsn })
	} else {
		var derr error
		if dec, derr = s.pgoutputSQLDecoder(im, snap, col, opts, dbOidVar); derr != nil {
			return nil, derr
		}
	}
	dec.SetDatabase(physDBOid)
	// UpdateDecodingStats: pg_stat_replication_slots.total_txns /
	// total_bytes. M0149-0035a.
	dec.SetStatsHook(func(txns, bytes int64) { executor.ReportReplSlotDecoding(slotName, txns, bytes) })
	var hook func() error
	if len(beforeSave) > 0 {
		hook = beforeSave[0]
	}
	return s.runSQLDecoding(dec, col, slotName, slot, peek, hook)
}

// pgoutputSQLDecoder is the binary functions' pgoutput setup.
func (s *Handler) pgoutputSQLDecoder(im *catalog.InMemory, snap *xlog.CatalogSnapshot, col *sqlChangeCollector, opts map[string]string, dbOidVar []uint32) (*xlog.Decoder, error) {
	pg := xlog.NewPgOutput(snap, col)
	pg.SetLogger(s.cfg.Logger)
	if pubNames := splitPublicationNames(opts["publication_names"]); len(pubNames) > 0 && s.cfg.PubSub != nil {
		pg.SetFilter(newLivePublicationFilter(s.cfg.PubSub, pubNames, dbOidVar...).withCatalog(im))
	}
	if v, ok := opts["messages"]; ok {
		on, perr := parsePgoutputBool(v)
		if perr != nil {
			return nil, &executor.ExecError{Code: "42601", Message: perr.Error()}
		}
		pg.SetMessages(on)
	}
	plugin := &sqlChangePlugin{pg: pg, col: col}
	return xlog.NewDecoder(plugin), nil
}

// runSQLDecoding reads the slot's WAL to the current end through dec and,
// unless peeking, advances the slot's confirmed_flush_lsn.
func (s *Handler) runSQLDecoding(dec *xlog.Decoder, col *sqlChangeCollector, slotName string, slot xlog.Slot, peek bool, beforeSave func() error) ([]executor.LogicalSlotChange, error) {

	segSize := s.cfg.WALSegmentSize
	if segSize <= 0 {
		segSize = xlog.WALSegmentSize()
	}
	// The slot's restart point is a 0-based end-of-record LSN; the
	// iterator takes the next record's 1-based start (NewSlotDecoder).
	start := slot.RestartLSN
	if start > 0 {
		start++
	}
	it, err := xlog.NewRecordIterator(s.cfg.WAL, s.cfg.WALDirPath, segSize, start)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	// start_decoding_at = confirmed_flush_lsn, as for a walsender:
	// restart_lsn can be older, and what has been confirmed since is not
	// returned again. M0149-0083a.
	dec.SetSkipThrough(slot.ConfirmedFlushLSN)
	s.logDecodingStart(slot)
	// Decode up to the end of WAL as of the call (GetFlushRecPtr in
	// pg_logical_slot_get_changes_guts).
	end := s.endOfWALForDecoding()
	// pg_logical_slot_get_changes_guts → WaitForStandbyConfirmation(end of
	// WAL): a failover slot waits for synchronized_standby_slots first.
	// M0149-0072e.
	if slot.Failover {
		_ = (&standbySlotsWaiter{s: s}).wait(context.Background(), end)
	}
	it.SetReadLimit(func() uint64 { return end })
	var lastEnd uint64
	prev := slot.RestartLSN
	for it.ConsumedThrough() < end {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		rec, nerr := it.Next(ctx)
		cancel()
		if nerr != nil {
			if errors.Is(nerr, context.DeadlineExceeded) && it.ConsumedThrough() >= end {
				break
			}
			if errors.Is(nerr, context.DeadlineExceeded) {
				continue
			}
			return nil, nerr
		}
		col.recordEnd = rec.EndLSN
		// The record's start, so the decoder knows where each open
		// transaction began (SafeRestartLSN).
		dec.SetRecordStart(prev)
		if err := xlog.Classify(dec, rec); err != nil {
			return nil, err
		}
		lastEnd = rec.EndLSN
		prev = rec.EndLSN
	}
	if !peek && lastEnd > 0 {
		if beforeSave != nil && lastEnd > slot.RestartLSN && segSize > 0 &&
			slot.RestartLSN/uint64(segSize) != lastEnd/uint64(segSize) {
			if err := beforeSave(); err != nil {
				return nil, err
			}
		}
		// LogicalConfirmReceivedLocation: confirmed_flush_lsn moves to the end
		// of what was read, restart_lsn only to the first record of the
		// oldest transaction still open there. Moving it past that record
		// lost the transaction for every later reader of the slot: decoding
		// restarts at restart_lsn and never saw its beginning. M0149-0127.
		if err := s.cfg.Slots.AdvanceLogicalFeedback(slotName, lastEnd, dec.SafeRestartLSN(lastEnd)); err != nil {
			return nil, err
		}
	}
	return col.rows, nil
}

// logger is the server's logger (Config.Logger).
func (s *Handler) logger() *slog.Logger {
	if s.cfg.Logger != nil {
		return s.cfg.Logger
	}
	return slog.Default()
}

// logDecodingStart is the last step of CreateDecodingContext (logical.c),
// once the output plugin has accepted its options: it logs where decoding
// starts. The caller holds the slot, so these are the positions it decodes
// from. M0149-0083a.
func (s *Handler) logDecodingStart(slot xlog.Slot) {
	s.logger().Info(fmt.Sprintf("starting logical decoding for slot \"%s\"\nDETAIL:  Streaming transactions committing after %s, reading WAL from %s.",
		slot.Name, formatLSN(slot.ConfirmedFlushLSN), formatLSN(slot.RestartLSN)))
}

// sqlChangePlugin forwards to pgoutput and tells the collector the LSN
// and xid of the message about to be written (OutputPluginPrepareWrite's
// write_location and txn->xid).
type sqlChangePlugin struct {
	pg  *xlog.PgOutput
	col *sqlChangeCollector
}

// Begin writes nothing: pgoutput sends the BEGIN with the first published
// change, so its row carries that change's LSN, as in PG.
func (p *sqlChangePlugin) Begin(xid storage.TransactionID, commitLSN uint64) error {
	p.col.xid = uint32(xid)
	return p.pg.Begin(xid, commitLSN)
}

func (p *sqlChangePlugin) Change(c xlog.Change) error {
	p.col.lsn = c.LSN
	return p.pg.Change(c)
}

func (p *sqlChangePlugin) Commit(xid storage.TransactionID, commitLSN uint64) error {
	p.col.lsn = commitLSN
	return p.pg.Commit(xid, commitLSN)
}

func (p *sqlChangePlugin) LogicalMessage(xid storage.TransactionID, lsn uint64, transactional bool, prefix string, content []byte) error {
	saved := p.col.xid
	p.col.lsn = lsn
	if !transactional {
		p.col.xid = 0
	}
	err := p.pg.LogicalMessage(xid, lsn, transactional, prefix, content)
	p.col.xid = saved
	return err
}

// textChangePlugin forwards to test_decoding; the decoder's write-location
// hook has already set the row's LSN, so only the xid is tracked here.
type textChangePlugin struct {
	td  *xlog.TestDecoding
	col *sqlChangeCollector
}

func (p *textChangePlugin) Begin(xid storage.TransactionID, commitLSN uint64) error {
	p.col.xid = uint32(xid)
	return p.td.Begin(xid, commitLSN)
}

func (p *textChangePlugin) Change(c xlog.Change) error { return p.td.Change(c) }

func (p *textChangePlugin) Commit(xid storage.TransactionID, commitLSN uint64) error {
	return p.td.Commit(xid, commitLSN)
}

func (p *textChangePlugin) LogicalMessage(xid storage.TransactionID, lsn uint64, transactional bool, prefix string, content []byte) error {
	saved := p.col.xid
	p.col.lsn = lsn
	if !transactional {
		p.col.xid = 0
	}
	err := p.td.LogicalMessage(xid, lsn, transactional, prefix, content)
	p.col.xid = saved
	return err
}

// sqlChangeCollector turns each pgoutput Write into a result row.
type sqlChangeCollector struct {
	rows      []executor.LogicalSlotChange
	lsn       uint64
	xid       uint32
	recordEnd uint64
}

func (c *sqlChangeCollector) Write(b []byte) (int, error) {
	row := executor.LogicalSlotChange{LSN: c.lsn, XID: c.xid, Data: append([]byte(nil), b...)}
	c.rows = append(c.rows, row)
	return len(b), nil
}

// discardPlugin is a fast-forward decoding context's output plugin: the
// pass only moves the slot, nothing is written.
type discardPlugin struct{}

func (discardPlugin) Begin(storage.TransactionID, uint64) error  { return nil }
func (discardPlugin) Change(xlog.Change) error                   { return nil }
func (discardPlugin) Commit(storage.TransactionID, uint64) error { return nil }

// SQLSlotAdvance is pg_logical_replication_slot_advance
// (LogicalSlotAdvanceAndCheckSnapState): the slot is acquired and must be a
// logical slot of this database; WAL from its restart point is decoded,
// fast-forward (no output), up to moveto; then confirmed_flush moves to
// moveto and restart_lsn to the oldest point a decoding restart still needs
// (LogicalConfirmReceivedLocation). The slot is saved at once. It returns
// the slot's confirmed_flush afterwards — the function's end_lsn. moveto
// below confirmed_flush is refused ("minimum is"); equal is a no-op.
// M0149-0035a.
func (s *Handler) SQLSlotAdvance(pid int32, slotName string, moveto uint64, physDBOid uint32) (uint64, error) {
	if s.cfg.WAL == nil || s.cfg.Slots == nil || s.cfg.WALDirPath == "" {
		return 0, &executor.ExecError{Code: "0A000", Message: "logical decoding requires a configured WAL writer and slot registry"}
	}
	if err := s.cfg.Slots.Acquire(slotName, pid); err != nil {
		if errors.Is(err, xlog.ErrSlotNotFound) {
			return 0, &executor.ExecError{Code: "42704", Message: fmt.Sprintf("replication slot \"%s\" does not exist", slotName)}
		}
		var inv *xlog.SlotInvalidatedError
		if errors.As(err, &inv) {
			return 0, &executor.ExecError{Code: "55000", Message: err.Error(), Detail: inv.Detail()}
		}
		return 0, &executor.ExecError{Code: string(replicationSlotErrCode(err)), Message: err.Error()}
	}
	defer s.cfg.Slots.Release(slotName, pid)
	slot, err := s.cfg.Slots.Get(slotName)
	if err != nil {
		return 0, err
	}
	if slot.DatabaseOID != 0 && physDBOid != 0 && slot.DatabaseOID != physDBOid {
		return 0, &executor.ExecError{Code: "55000", Message: fmt.Sprintf("replication slot \"%s\" was not created in this database", slotName)}
	}
	if moveto < slot.ConfirmedFlushLSN {
		return 0, &executor.ExecError{Code: "55000", Message: (&xlog.SlotAdvanceBelowMinimumError{Target: moveto, Minimum: slot.ConfirmedFlushLSN}).Error()}
	}
	if moveto == slot.ConfirmedFlushLSN {
		return moveto, nil
	}
	// LogicalSlotAdvanceAndCheckSnapState → WaitForStandbyConfirmation(moveto).
	// M0149-0072e.
	if slot.Failover {
		_ = (&standbySlotsWaiter{s: s}).wait(context.Background(), moveto)
	}
	dec := xlog.NewDecoder(discardPlugin{})
	dec.SetSkipThrough(slot.ConfirmedFlushLSN)
	segSize := s.cfg.WALSegmentSize
	if segSize <= 0 {
		segSize = xlog.WALSegmentSize()
	}
	start := slot.RestartLSN
	if start > 0 {
		start++
	}
	it, err := xlog.NewRecordIterator(s.cfg.WAL, s.cfg.WALDirPath, segSize, start)
	if err != nil {
		return 0, err
	}
	defer it.Close()
	end := min(moveto, s.endOfWALForDecoding())
	it.SetReadLimit(func() uint64 { return end })
	prev := slot.RestartLSN
	for it.ConsumedThrough() < end {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		rec, nerr := it.Next(ctx)
		cancel()
		if nerr != nil {
			if errors.Is(nerr, context.DeadlineExceeded) {
				if it.ConsumedThrough() >= end {
					break
				}
				continue
			}
			return 0, nerr
		}
		dec.SetRecordStart(prev)
		if err := xlog.Classify(dec, rec); err != nil {
			return 0, err
		}
		prev = rec.EndLSN
	}
	if err := s.cfg.Slots.AdvanceLogicalFeedback(slotName, moveto, dec.SafeRestartLSN(prev)); err != nil {
		return 0, err
	}
	after, err := s.cfg.Slots.Get(slotName)
	if err != nil {
		return 0, err
	}
	return after.ConfirmedFlushLSN, nil
}

// endOfWALForDecoding is where the SQL decoding functions stop: the flush
// position (GetFlushRecPtr), so a change they return cannot be lost by a
// crash. In recovery the WAL written here came from the primary, which had
// flushed it.
func (s *Handler) endOfWALForDecoding() uint64 {
	if s.inRecovery() {
		return s.cfg.WAL.WrittenLSN()
	}
	return s.cfg.WAL.FlushedLSN()
}
