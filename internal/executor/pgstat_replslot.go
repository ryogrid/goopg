package executor

import (
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/optimizer"
)

// ReplSlotStats is one logical slot's pg_stat_replication_slots entry
// (PgStat_StatReplSlotEntry, pgstat_replslot.c). goopg's decoder never
// spills or streams through these paths yet, so only the totals move.
// M0149-0035a.
type ReplSlotStats struct {
	SpillTxns, SpillCount, SpillBytes    int64
	StreamTxns, StreamCount, StreamBytes int64
	TotalTxns, TotalBytes                int64
	Reset                                time.Time
}

var replSlotStats = struct {
	mu      sync.Mutex
	entries map[string]*ReplSlotStats
}{entries: map[string]*ReplSlotStats{}}

// ReportReplSlotDecoding is UpdateDecodingStats: a decoding pass over slot
// handed txns transactions of bytes to the output plugin.
func ReportReplSlotDecoding(slot string, txns, bytes int64) {
	replSlotStats.mu.Lock()
	defer replSlotStats.mu.Unlock()
	e := replSlotStats.entries[slot]
	if e == nil {
		e = &ReplSlotStats{}
		replSlotStats.entries[slot] = e
	}
	e.TotalTxns += txns
	e.TotalBytes += bytes
}

// ReplSlotStatsFor is pgstat_fetch_replslot: a slot without an entry has
// zero statistics.
func ReplSlotStatsFor(slot string) ReplSlotStats {
	replSlotStats.mu.Lock()
	defer replSlotStats.mu.Unlock()
	if e := replSlotStats.entries[slot]; e != nil {
		return *e
	}
	return ReplSlotStats{}
}

// DropReplSlotStats is pgstat_drop_replslot / pgstat_create_replslot: a
// dropped or newly created slot starts from nothing.
func DropReplSlotStats(slot string) {
	replSlotStats.mu.Lock()
	defer replSlotStats.mu.Unlock()
	delete(replSlotStats.entries, slot)
}

func resetReplSlotStats(slot string, now time.Time) {
	replSlotStats.mu.Lock()
	defer replSlotStats.mu.Unlock()
	replSlotStats.entries[slot] = &ReplSlotStats{Reset: now}
}

// evalPgStatResetReplicationSlot is pg_stat_reset_replication_slot(text):
// NULL resets every logical slot's statistics (pgstat_reset_of_kind);
// a name must be an existing slot (22023 "replication slot … does not
// exist"), and only a logical one has statistics to reset.
func evalPgStatResetReplicationSlot(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 1 {
		return Datum{}, &ExecError{Code: "42883", Pos: x.Pos(),
			Message: "function pg_stat_reset_replication_slot does not exist"}
	}
	d, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	now := time.Now().Truncate(time.Microsecond)
	if ctx.ReplSlots == nil {
		return NewStringDatum(""), nil
	}
	if d.IsNull() {
		for _, sl := range ctx.ReplSlots.List() {
			if sl.Kind == xlog.SlotLogical {
				resetReplSlotStats(sl.Name, now)
			}
		}
		return NewStringDatum(""), nil
	}
	name := d.StringValue()
	sl, gerr := ctx.ReplSlots.Get(name)
	if gerr != nil {
		return Datum{}, &ExecError{Code: "22023", Message: fmt.Sprintf("replication slot \"%s\" does not exist", name)}
	}
	if sl.Kind == xlog.SlotLogical {
		resetReplSlotStats(name, now)
	}
	return NewStringDatum(""), nil
}

// encode is PgStat_StatReplSlotEntry's on-disk image: eight int64
// counters and stat_reset_timestamp (TimestampTz), little-endian.
func (st *ReplSlotStats) encode() []byte {
	b := make([]byte, pgstatReplSlotEntryLen)
	for i, v := range []int64{st.SpillTxns, st.SpillCount, st.SpillBytes, st.StreamTxns, st.StreamCount, st.StreamBytes, st.TotalTxns, st.TotalBytes, timestampTz(st.Reset)} {
		binary.LittleEndian.PutUint64(b[i*8:], uint64(v))
	}
	return b
}

func decodeReplSlotStats(b []byte) *ReplSlotStats {
	g := func(i int) int64 { return int64(binary.LittleEndian.Uint64(b[i*8:])) }
	return &ReplSlotStats{
		SpillTxns: g(0), SpillCount: g(1), SpillBytes: g(2),
		StreamTxns: g(3), StreamCount: g(4), StreamBytes: g(5),
		TotalTxns: g(6), TotalBytes: g(7), Reset: fromTimestampTz(g(8)),
	}
}

func indexZero(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return -1
}
