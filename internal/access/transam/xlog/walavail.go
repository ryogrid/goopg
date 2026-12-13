package xlog

// WAL availability of a replication slot: pg_replication_slots.wal_status and
// safe_wal_size. A port of GetWALAvailability and KeepLogSeg (xlog.c) and of
// the safe_wal_size arithmetic in pg_get_replication_slots (slotfuncs.c).
// M0149-0078b; see docs/design/0100-0149/0149-0078-replslot-limit.md.
//
// LSNs here are PG byte positions (0-based) and segment numbers are PG's
// XLogSegNo, the number in a segment file's name.

// WALAvailability is PG's WALAvailability enum.
type WALAvailability int

const (
	WALAvailInvalidLSN WALAvailability = iota // the slot reserves no WAL
	WALAvailReserved                          // within max_wal_size
	WALAvailExtended                          // kept beyond max_wal_size by slots or wal_keep_size
	WALAvailUnreserved                        // still on disk, but the next checkpoint removes it
	WALAvailRemoved                           // gone
)

// KeepSettings are the settings that decide how much WAL is kept, in MB as
// the GUCs store them. MaxSlotWALKeepSizeMB < 0 means no limit.
type KeepSettings struct {
	MaxWALSizeMB         int64 // max_wal_size
	WALKeepSizeMB        int64 // wal_keep_size
	MaxSlotWALKeepSizeMB int64 // max_slot_wal_keep_size
	// IdleSlotTimeoutSec is idle_replication_slot_timeout in seconds
	// (0 = off). M0149-0037.
	IdleSlotTimeoutSec int64
}

// DefaultKeepSettings are PG 18's defaults.
var DefaultKeepSettings = KeepSettings{MaxWALSizeMB: 1024, WALKeepSizeMB: 0, MaxSlotWALKeepSizeMB: -1}

// mbToSegs is XLogMBVarToSegs. PG's segments are at least 1MB; goopg's unit
// tests use smaller ones, which count by bytes instead of dividing by zero.
func mbToSegs(mb, segSize int64) uint64 {
	if mb <= 0 || segSize <= 0 {
		return 0
	}
	if per := segSize / (1024 * 1024); per > 0 {
		return uint64(mb / per)
	}
	return uint64(mb * 1024 * 1024 / segSize)
}

// KeepLogSeg is xlog.c's KeepLogSeg: the oldest segment to keep for the
// slots (minSlotLSN, 0 = none, capped by max_slot_wal_keep_size) and
// wal_keep_size, starting from recptr's segment. It returns the smaller of
// that and logSegNo. extraKeepLSN (0 = none) is the oldest unsummarized LSN.
func KeepLogSeg(recptr, minSlotLSN, extraKeepLSN uint64, set KeepSettings, segSize int64, logSegNo uint64) uint64 {
	slotKeepSegs := int64(-1)
	if set.MaxSlotWALKeepSizeMB >= 0 {
		slotKeepSegs = int64(mbToSegs(set.MaxSlotWALKeepSizeMB, segSize))
	}
	return keepLogSegSegs(recptr, minSlotLSN, extraKeepLSN, slotKeepSegs, mbToSegs(set.WALKeepSizeMB, segSize), segSize, logSegNo)
}

// keepLogSegSegs is KeepLogSeg with both limits already in segments:
// slotKeepSegs < 0 means no max_slot_wal_keep_size, walKeepSegs 0 no
// wal_keep_size.
func keepLogSegSegs(recptr, minSlotLSN, extraKeepLSN uint64, slotKeepSegs int64, walKeepSegs uint64, segSize int64, logSegNo uint64) uint64 {
	seg := uint64(segSize)
	currSegNo := recptr / seg
	segno := currSegNo
	if minSlotLSN != 0 && minSlotLSN < recptr {
		segno = minSlotLSN / seg
		if slotKeepSegs >= 0 && currSegNo-segno > uint64(slotKeepSegs) {
			segno = currSegNo - uint64(slotKeepSegs)
		}
	}
	if extraKeepLSN != 0 {
		if s := extraKeepLSN / seg; s < segno {
			segno = s
		}
	}
	if keepSegs := walKeepSegs; keepSegs > 0 {
		if currSegNo-segno < keepSegs {
			if currSegNo <= keepSegs {
				segno = 1
			} else {
				segno = currSegNo - keepSegs
			}
		}
	}
	if segno < logSegNo {
		return segno
	}
	return logSegNo
}

// WALState is what GetWALAvailability reads besides the slot's restart_lsn:
// the write position, the last removed segment (0 = none since startup), the
// slots' minimum restart_lsn and the oldest unsummarized LSN (0 = none).
type WALState struct {
	CurrPos, MinSlotLSN, ExtraKeepLSN uint64
	LastRemovedSegNo                  uint64
	SegSize                           int64
	Settings                          KeepSettings
}

// GetWALAvailability is xlog.c's GetWALAvailability for targetLSN, typically a
// slot's restart_lsn.
func GetWALAvailability(targetLSN uint64, st WALState) WALAvailability {
	if targetLSN == 0 || st.SegSize <= 0 {
		return WALAvailInvalidLSN
	}
	seg := uint64(st.SegSize)
	oldestSlotSeg := KeepLogSeg(st.CurrPos, st.MinSlotLSN, st.ExtraKeepLSN, st.Settings, st.SegSize, st.CurrPos/seg)
	oldestSeg := st.LastRemovedSegNo + 1
	currSeg := st.CurrPos / seg
	keepSegs := mbToSegs(st.Settings.MaxWALSizeMB, st.SegSize) + 1
	oldestSegMaxWalSize := uint64(1)
	if currSeg > keepSegs {
		oldestSegMaxWalSize = currSeg - keepSegs
	}
	targetSeg := targetLSN / seg
	if targetSeg >= oldestSlotSeg {
		if targetSeg >= oldestSegMaxWalSize {
			return WALAvailReserved
		}
		return WALAvailExtended
	}
	if targetSeg >= oldestSeg {
		return WALAvailUnreserved
	}
	return WALAvailRemoved
}

// SafeWALSize is pg_get_replication_slots' safe_wal_size for a slot that is
// not lost, under a limit (MaxSlotWALKeepSizeMB >= 0): the bytes that can
// still be written before the slot's segment is lost. It can be negative.
func SafeWALSize(restartLSN, currPos uint64, set KeepSettings, segSize int64) int64 {
	seg := uint64(segSize)
	targetSeg := restartLSN / seg
	keep := max(mbToSegs(set.MaxSlotWALKeepSizeMB, segSize), mbToSegs(set.WALKeepSizeMB, segSize))
	failLSN := (targetSeg + keep + 1) * seg
	return int64(failLSN - currPos)
}
