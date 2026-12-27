package transam

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/storage/file"
)

// Replication origin progress (origin.c replication_states): how far each
// origin has been applied. Each checkpoint saves it in
// pg_logical/replorigin_checkpoint (CheckPointReplicationOrigin); startup
// reads that file back (StartupReplicationOrigin), and redo of the commit,
// abort and prepare records that name an origin moves it on
// (RedoAdvanceReplOrigin), so a restarted subscriber resumes after the last
// transaction it applied. M0149-0081b, M0149-0056d.

// ReplOriginState is one origin's progress (ReplicationState).
type ReplOriginState struct {
	ID        uint16
	RemoteLSN uint64 // end of the last remote transaction applied
	LocalLSN  uint64 // end of its local commit record
}

type replOriginStore struct {
	mu     sync.Mutex
	states map[uint16]*ReplOriginState
}

// SetupReplOrigin is replorigin_session_setup's slot search: it makes the
// origin's entry, with no progress, unless there is one. It reports whether
// it made one.
func (m *Manager) SetupReplOrigin(id uint16) bool {
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.states[id]; ok || id == 0 {
		return false
	}
	if s.states == nil {
		s.states = map[uint16]*ReplOriginState{}
	}
	s.states[id] = &ReplOriginState{ID: id}
	return true
}

// AdvanceReplOrigin is replorigin_session_advance. Neither position moves
// backwards. An origin that was never set up, or was dropped, is ignored.
func (m *Manager) AdvanceReplOrigin(id uint16, remote, local uint64) {
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[id]; ok {
		st.RemoteLSN = max(st.RemoteLSN, remote)
		st.LocalLSN = max(st.LocalLSN, local)
	}
}

// RedoAdvanceReplOrigin is replorigin_advance(..., go_backward = false,
// wal_log = false) as redo calls it (xact_redo_commit, xact_redo_abort,
// PrepareRedoAdd): unlike the session advance it takes a free slot for an
// origin that has none yet. Neither position moves backwards.
func (m *Manager) RedoAdvanceReplOrigin(id uint16, remote, local uint64) {
	if id == 0 {
		return
	}
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = map[uint16]*ReplOriginState{}
	}
	st, ok := s.states[id]
	if !ok {
		st = &ReplOriginState{ID: id}
		s.states[id] = st
	}
	st.RemoteLSN = max(st.RemoteLSN, remote)
	st.LocalLSN = max(st.LocalLSN, local)
}

// SetReplOriginRemote is replorigin_advance(node, remote_commit,
// InvalidXLogRecPtr, go_backward, ...) as pg_replication_origin_advance calls
// it: the origin takes a free entry when it has none, and its remote_lsn is
// set — backwards too when goBackward — leaving local_lsn alone. It reports
// false when no entry is free (max entries in use).
func (m *Manager) SetReplOriginRemote(id uint16, remote uint64, goBackward bool, maxEntries int) bool {
	if id == 0 {
		return false
	}
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = map[uint16]*ReplOriginState{}
	}
	st, ok := s.states[id]
	if !ok {
		if maxEntries >= 0 && len(s.states) >= maxEntries {
			return false
		}
		st = &ReplOriginState{ID: id}
		s.states[id] = st
	}
	if goBackward || remote > st.RemoteLSN {
		st.RemoteLSN = remote
	}
	return true
}

// ReplOriginProgress is replorigin_get_progress(id, flush = false): the
// origin's remote_lsn, and whether it has an entry.
func (m *Manager) ReplOriginProgress(id uint16) (uint64, bool) {
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[id]
	if !ok {
		return 0, false
	}
	return st.RemoteLSN, true
}

// ReplOriginLocalLSN is the end of the local commit record of the last remote
// transaction applied, 0 without one.
func (m *Manager) ReplOriginLocalLSN(id uint16) uint64 {
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.states[id]; ok {
		return st.LocalLSN
	}
	return 0
}

// DropReplOrigin is replorigin_state_clear. Its WAL record
// (XLOG_REPLORIGIN_DROP) is not written: an origin dropped after the last
// checkpoint and before a crash comes back from the checkpoint file with its
// old progress, without a subscription that would use it.
func (m *Manager) DropReplOrigin(id uint16) {
	s := &m.replOrigins
	s.mu.Lock()
	delete(s.states, id)
	s.mu.Unlock()
}

// ReplOriginStates returns a copy of every entry, ordered by id.
func (m *Manager) ReplOriginStates() []ReplOriginState {
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ReplOriginState, 0, len(s.states))
	for _, st := range s.states {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// clearTxnOrigin forgets the origin of the transaction that held handle h.
func (m *Manager) clearTxnOrigin(h TxnHandle) {
	s := &m.commitTs
	s.mu.Lock()
	delete(s.origins, h)
	s.mu.Unlock()
}

// ReplOriginCheckpointFile is PG_REPLORIGIN_CHECKPOINT_FILENAME, relative to
// the data directory.
const ReplOriginCheckpointFile = "pg_logical/replorigin_checkpoint"

// replicationStateMagic is REPLICATION_STATE_MAGIC.
const replicationStateMagic uint32 = 0x1257DADE

// replicationStateOnDiskSize is sizeof(ReplicationStateOnDisk): RepOriginId
// roident (uint16), padding, XLogRecPtr remote_lsn.
const replicationStateOnDiskSize = 16

// CheckPointReplicationOrigin writes every origin's progress to
// dataDir/pg_logical/replorigin_checkpoint: the magic, one
// ReplicationStateOnDisk per origin, then the CRC-32C of everything before
// it, through a temporary file renamed into place. flush, when not nil, is
// XLogFlush(local_lsn): the file never names a commit that is not durable.
func (m *Manager) CheckPointReplicationOrigin(dataDir string, flush func(lsn uint64) error) error {
	path := filepath.Join(dataDir, ReplOriginCheckpointFile)
	tmp := path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(path), fileperm.Dir()); err != nil {
		return err
	}
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("could not remove file %q: %w", tmp, err)
	}
	buf := binary.LittleEndian.AppendUint32(nil, replicationStateMagic)
	for _, st := range m.ReplOriginStates() {
		if flush != nil && st.LocalLSN != 0 {
			if err := flush(st.LocalLSN); err != nil {
				return err
			}
		}
		var disk [replicationStateOnDiskSize]byte
		binary.LittleEndian.PutUint16(disk[0:2], st.ID)
		binary.LittleEndian.PutUint64(disk[8:16], st.RemoteLSN)
		buf = append(buf, disk[:]...)
	}
	buf = binary.LittleEndian.AppendUint32(buf, crc32.Checksum(buf, crc32.MakeTable(crc32.Castagnoli)))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileperm.File())
	if err != nil {
		return fmt.Errorf("could not create file %q: %w", tmp, err)
	}
	if _, err := f.Write(buf); err != nil {
		f.Close()
		return fmt.Errorf("could not write to file %q: %w", tmp, err)
	}
	if err := file.Sync(f); err != nil {
		f.Close()
		return fmt.Errorf("could not fsync file %q: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("could not close file %q: %w", tmp, err)
	}
	// durable_rename: rename, then fsync the directory.
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("could not rename file %q to %q: %w", tmp, path, err)
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = file.Sync(d)
		_ = d.Close()
	}
	return nil
}

// StartupReplicationOrigin reads dataDir/pg_logical/replorigin_checkpoint
// back: each saved origin gets its remote_lsn, and no local_lsn. A missing
// file is not an error (no checkpoint has written one yet). It runs before
// redo, which moves the restored positions on.
func (m *Manager) StartupReplicationOrigin(dataDir string) error {
	path := filepath.Join(dataDir, ReplOriginCheckpointFile)
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not open file %q: %w", path, err)
	}
	if len(b) < 4 {
		return fmt.Errorf("could not read file %q: read %d of 4", path, len(b))
	}
	if magic := binary.LittleEndian.Uint32(b[:4]); magic != replicationStateMagic {
		return fmt.Errorf("replication checkpoint has wrong magic %d instead of %d", magic, replicationStateMagic)
	}
	body := b[4:]
	if len(body) < 4 || (len(body)-4)%replicationStateOnDiskSize != 0 {
		return fmt.Errorf("could not read file %q: read %d of %d", path, (len(body)-4)%replicationStateOnDiskSize, replicationStateOnDiskSize)
	}
	n := (len(body) - 4) / replicationStateOnDiskSize
	fileCRC := binary.LittleEndian.Uint32(body[len(body)-4:])
	if crc := crc32.Checksum(b[:len(b)-4], crc32.MakeTable(crc32.Castagnoli)); crc != fileCRC {
		return fmt.Errorf("replication slot checkpoint has wrong checksum %d, expected %d", crc, fileCRC)
	}
	s := &m.replOrigins
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = map[uint16]*ReplOriginState{}
	}
	for i := 0; i < n; i++ {
		disk := body[i*replicationStateOnDiskSize:]
		id := binary.LittleEndian.Uint16(disk[0:2])
		remote := binary.LittleEndian.Uint64(disk[8:16])
		s.states[id] = &ReplOriginState{ID: id, RemoteLSN: remote}
		slog.Info(fmt.Sprintf("recovered replication state of node %d to %X/%X", id, uint32(remote>>32), uint32(remote)))
	}
	return nil
}
