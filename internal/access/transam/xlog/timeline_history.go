// Timeline history files (`<TLI>.history`) record the chain of past
// timelines so a (re-)attaching standby can verify that the LSN
// range it has replayed is consistent with the new primary's view of
// history. Each file's name is the *new* TLI in upper-case 8-hex
// format, matching upstream's `TLHistoryFileName` (see
// `postgres/src/backend/access/transam/timeline.c:463`
// `writeTimeLineHistoryFile`).
//
// On-disk format mirrors upstream exactly: one line per ancestor
// timeline, fields tab-separated:
//
//	<parent_tli>\t<switch_lsn_hex>\t<reason text>\n
//
// Where `switch_lsn_hex` is upstream's `X/X` notation
// (high32_hex/low32_hex). Entries are sorted oldest first; the
// last line is always the most recent switch (i.e. the previous
// timeline's end LSN). PG accepts trailing comments after a `#`
// but writes nothing past the reason; this code only reads/writes
// the canonical three-field shape and therefore round-trips with
// PG-produced files for the common case.

package xlog

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
)

// TimelineHistoryEntry is one line of a `.history` file.
type TimelineHistoryEntry struct {
	// TLI is the parent timeline this line refers to.
	TLI uint32
	// SwitchLSN is the byte position at which TLI ended (the
	// new timeline's first record starts at SwitchLSN).
	SwitchLSN uint64
	// Reason is the free-text reason for the switch — usually
	// "no recovery target specified" for a plain promote.
	Reason string
}

// TimelineHistoryFileName returns the upstream-compatible filename
// (`<TLI>.history`, 8-hex-uppercase TLI) for the given timeline.
func TimelineHistoryFileName(tli uint32) string {
	return fmt.Sprintf("%08X.history", tli)
}

// ReadHistory loads `<walDir>/<tli>.history` and returns the parsed
// entries in file order (oldest first). A missing file returns
// (nil, nil) — upstream treats TLI=1 as "no history" rather than as
// an error, and this matches that contract for any TLI whose history
// hasn't been written yet.
func ReadHistory(walDir string, tli uint32) ([]TimelineHistoryEntry, error) {
	return ReadHistoryFile(filepath.Join(walDir, TimelineHistoryFileName(tli)))
}

// ReadHistoryFile is ReadHistory for a history file at path — archive
// recovery reads a restored history through RECOVERYHISTORY
// (readTimeLineHistory). A missing file returns (nil, nil).
func ReadHistoryFile(path string) ([]TimelineHistoryEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("wal: open timeline history %s: %w", path, err)
	}
	defer f.Close()

	var entries []TimelineHistoryEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		// Strip an optional `#` comment tail; PG never writes one
		// but the format docs say it's allowed.
		if hashIdx := strings.Index(line, "#"); hashIdx >= 0 {
			line = line[:hashIdx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("wal: timeline history %s: malformed line %q", path, sc.Text())
		}
		parsedTLI, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("wal: timeline history %s: parse TLI %q: %w", path, fields[0], err)
		}
		switchLSN, err := parseHistoryLSN(fields[1])
		if err != nil {
			return nil, fmt.Errorf("wal: timeline history %s: parse switch LSN %q: %w", path, fields[1], err)
		}
		reason := ""
		if len(fields) >= 3 {
			// Reason can contain spaces; rejoin the rest of the line
			// after the first two whitespace-delimited tokens.
			afterLSN := strings.TrimLeft(line[len(fields[0]):], " \t")
			afterLSN = strings.TrimLeft(afterLSN[len(fields[1]):], " \t")
			reason = afterLSN
		}
		entries = append(entries, TimelineHistoryEntry{
			TLI:       uint32(parsedTLI),
			SwitchLSN: switchLSN,
			Reason:    reason,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("wal: read timeline history %s: %w", path, err)
	}
	return entries, nil
}

// WriteHistory atomically writes `<walDir>/<tli>.history` containing
// the supplied entries (one per line) using a write-to-tmp + rename
// to survive a crash mid-write. Mode 0o600 mirrors upstream.
//
// Callers should pass the new timeline ID (the one being created),
// not the most recent ancestor — i.e., when promoting a standby from
// TLI 1 to TLI 2, call WriteHistory(walDir, 2, [{TLI:1, ...}]).
func WriteHistory(walDir string, tli uint32, entries []TimelineHistoryEntry) error {
	var buf strings.Builder
	for _, e := range entries {
		// Format each line as `<TLI>\t<X/X switch LSN>\t<reason>\n`.
		// Empty reason is allowed (upstream emits the field anyway
		// for non-promote switches; we mirror that shape).
		fmt.Fprintf(&buf, "%d\t%X/%X\t%s\n",
			e.TLI,
			uint32(e.SwitchLSN>>32), uint32(e.SwitchLSN),
			e.Reason)
	}
	return WriteHistoryContent(walDir, tli, []byte(buf.String()))
}

// FindNewestTimeline is findNewestTimeLine over pg_wal: the newest timeline
// at or after start whose history file exists, probing start+1, start+2,
// ... until one is missing. A promotion takes the result plus one.
func FindNewestTimeline(walDir string, start uint32) uint32 {
	newest := start
	for probe := start + 1; probe != 0; probe++ {
		if _, err := os.Stat(filepath.Join(walDir, TimelineHistoryFileName(probe))); err != nil {
			break
		}
		newest = probe
	}
	return newest
}

// WriteHistoryContent atomically writes content verbatim as
// `<walDir>/<tli>.history` — writeTimeLineHistoryFile, which the
// walreceiver uses for a history file streamed from the primary.
func WriteHistoryContent(walDir string, tli uint32, content []byte) error {
	if err := os.MkdirAll(walDir, fileperm.Dir()); err != nil {
		return fmt.Errorf("wal: mkdir %s: %w", walDir, err)
	}
	path := filepath.Join(walDir, TimelineHistoryFileName(tli))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, content, fileperm.File()); err != nil {
		return fmt.Errorf("wal: write timeline history %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("wal: rename timeline history %s -> %s: %w", tmp, path, err)
	}
	// fsync the directory so the rename is durable. Best-effort: if
	// the platform doesn't allow opening a directory we skip.
	if dir, err := os.Open(walDir); err == nil {
		_ = file.Sync(dir)
		_ = dir.Close()
	}
	return nil
}

// parseHistoryLSN parses upstream's `X/X` hex notation. Empty / "0/0"
// → 0. Used for the switch_lsn field of a history line.
func parseHistoryLSN(s string) (uint64, error) {
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid LSN %q (want X/X)", s)
	}
	hi, err := strconv.ParseUint(parts[0], 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid LSN %q: %w", s, err)
	}
	lo, err := strconv.ParseUint(parts[1], 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid LSN %q: %w", s, err)
	}
	return (hi << 32) | lo, nil
}

// ReplayTimelineAt is the timeline whose WAL recovery reads at lsn when it
// started on base and pg_wal holds newer timelines' history files
// (expectedTLEs with recovery_target_timeline = latest): the newest timeline
// that has a segment covering lsn and whose history descends from base. A
// standby that streamed onto a newer timeline, was restarted, and replayed
// that timeline's segments from its own pg_wal is on that timeline even
// though its timeline_id file still names base; base when no newer timeline
// qualifies. M0149-0016.
func ReplayTimelineAt(walDir string, lsn uint64, segSize int64, base uint32) uint32 {
	if segSize <= 0 {
		return base
	}
	segno := lsn / uint64(segSize)
	for t := FindNewestTimeline(walDir, base); t > base; t-- {
		if _, err := os.Stat(filepath.Join(walDir, XLogFileName(t, segno, segSize))); err != nil {
			continue
		}
		hist, err := ReadHistory(walDir, t)
		if err != nil {
			continue
		}
		for _, e := range hist {
			if e.TLI == base {
				return t
			}
		}
	}
	return base
}

// LatestLocalTimeline is recoveryTargetTLI = latest for a standby's own
// pg_wal at startup: the newest timeline that has at least one segment there
// and whose history descends from base. A standby that streamed onto its
// primary's newer timeline before stopping resumes replay — and writes — on
// that timeline, although its timeline_id file still names base. M0149-0016.
func LatestLocalTimeline(walDir string, base uint32) uint32 {
	entries, err := os.ReadDir(walDir)
	if err != nil {
		return base
	}
	has := map[uint32]bool{}
	for _, e := range entries {
		if tli, _, ok := ParseXLogFileName(e.Name(), 0); ok {
			has[tli] = true
		}
	}
	for t := FindNewestTimeline(walDir, base); t > base; t-- {
		if !has[t] {
			continue
		}
		hist, err := ReadHistory(walDir, t)
		if err != nil {
			continue
		}
		for _, e := range hist {
			if e.TLI == base {
				return t
			}
		}
	}
	return base
}

// FindNewestTimelineArchive is findNewestTimeLine under archive recovery
// (timeline.c): starting after start, a timeline exists when its history
// file can be restored from the archive into RECOVERYHISTORY
// (existsTimeLineHistory → RestoreArchivedFile), or — restore_command unset
// or the archive without it — when pg_wal has it. The newest one found is
// returned; a promotion takes the next. Without the archive probe a
// standby fed only from the archive could not see that a sibling had
// already promoted onto start+1 and reused it (M0149-0018c).
func FindNewestTimelineArchive(ctx context.Context, walDir, restoreCommand, lastRestartPointFname string, start uint32) uint32 {
	newest := start
	for probe := start + 1; probe != 0; probe++ {
		name := TimelineHistoryFileName(probe)
		exists := false
		if restoreCommand != "" {
			if err := RestoreArchivedFileTemp(ctx, restoreCommand, walDir, name, RecoveryHistoryName, lastRestartPointFname); err == nil {
				exists = true
			}
		}
		if !exists {
			if _, err := os.Stat(filepath.Join(walDir, name)); err == nil {
				exists = true
			}
		}
		if !exists {
			break
		}
		newest = probe
	}
	return newest
}
