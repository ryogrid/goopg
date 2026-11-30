package transam

import (
	"sort"
	"sync"
)

// Replication origin progress (origin.c replication_states): how far each
// origin has been applied. goopg keeps it in memory only. PG also saves it in
// pg_logical/replorigin_checkpoint and restores it from the commit records,
// so after a goopg restart an origin starts again at 0/0. M0149-0081b.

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

// DropReplOrigin is replorigin_state_clear. Its WAL record
// (XLOG_REPLORIGIN_DROP) is not written: goopg never restores the state.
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
