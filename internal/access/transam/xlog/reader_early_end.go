package xlog

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
)

// ErrEarlyEndOfWAL reports that the replay walk stopped at a point that is NOT
// the end of the durable stream: past the stop point the WAL still holds at
// least one page that claims its own address AND a record whose own CRC checks
// out. Replaying only up to the stop point would therefore silently discard
// durable — possibly committed — work, and the first post-recovery append would
// overwrite it, making the loss permanent.
//
// M0131-S30.2. goopg used to treat every walk stop as a clean end-of-WAL: it
// logged a WARN (endOfWAL, reader.go) and reported a successful start. Both
// row-loss defects of the S30 series (S30.1, S30.1b) presented exactly that
// way — a WARN in the startup log, an apparently healthy cluster, and thousands
// of committed rows gone. Upstream cannot hit this case, because a record is
// durable only if every byte before it was flushed first, so "valid WAL after
// invalid WAL" is not a state PostgreSQL's insert/flush protocol can produce
// (ReserveXLogInsertLocation + XLogFlush,
// postgres/src/backend/access/transam/xlog.c). In goopg it means the WRITER
// left a hole, which is a defect that must be loud, not a WARN.
var ErrEarlyEndOfWAL = errors.New("wal: early end of WAL")

// allowEarlyEndOfWALEnv is the operator escape hatch. Refusing to start is the
// right default (a truncated replay is silent data loss), but it must not brick
// a cluster whose only remaining option is "start and accept the loss" — the
// role pg_resetwal plays upstream. Setting GOOPG_WAL_ALLOW_EARLY_END to a true
// boolean value downgrades the refusal back to a loud WARN.
const allowEarlyEndOfWALEnv = "GOOPG_WAL_ALLOW_EARLY_END"

func allowEarlyEndOfWAL() bool {
	v := os.Getenv(allowEarlyEndOfWALEnv)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

// earlyEndOfWAL is the error for a complete record at lsn behind the end of the
// WAL at stop, or nil if the operator has set GOOPG_WAL_ALLOW_EARLY_END.
func earlyEndOfWAL(stop, lsn uint64, reason string, cause error) error {
	err := fmt.Errorf("%w: replay stopped at lsn %d (%s: %v) but durable WAL continues at lsn %d — "+
		"replaying only to the stop point would discard committed records; "+
		"set %s=1 to start anyway and accept the loss",
		ErrEarlyEndOfWAL, stop+1, reason, cause, lsn, allowEarlyEndOfWALEnv)
	if allowEarlyEndOfWAL() {
		slog.Warn("wal: early end of WAL overridden by operator — committed records are being discarded",
			"detail", err, "env", allowEarlyEndOfWALEnv)
		return nil
	}
	return err
}

// errPreallocatedPage is the "cause" reported when the walk ends on an all-zero
// page header. That is the ordinary end of a preallocated segment, not a fault
// — it only becomes one when durable pages follow it (see durableWALAfter).
var errPreallocatedPage = errors.New("all-zero page header (preallocated tail)")
