package catalog

import (
	"slices"
	"sync"
	"sync/atomic"
)

// PostgreSQL tells backends about a changed pg_foreign_server or
// pg_user_mapping row with an invalidation message. All sessions of goopg share
// one catalog, so whoever depends on a row remembers its state and compares.

// foreignRowVersions counts the changes of each row. Rolling a change back does
// not take back its count: as with a message already processed, what was made
// before the change counts as outdated.
type foreignRowVersions struct {
	// epoch changes whenever the state of any row may have.
	epoch atomic.Uint64
	mu    sync.Mutex
	count map[uint32]uint64
}

// ForeignRowState is the state of a pg_foreign_server or pg_user_mapping row.
// The options are part of it because the rollback of another session's change
// alters them and not Version.
type ForeignRowState struct {
	Version uint64
	Found   bool
	Options []string
}

func (s ForeignRowState) Equal(o ForeignRowState) bool {
	return s.Version == o.Version && s.Found == o.Found && slices.Equal(s.Options, o.Options)
}

// ForeignRowChanged records a change of the row of the server or user mapping
// with this OID. It is called when the row is written, so that it covers changes
// that are not in the registry entry, such as a GRANT.
func (c *InMemory) ForeignRowChanged(oid uint32) {
	v := &c.foreignRows
	v.mu.Lock()
	if v.count == nil {
		v.count = make(map[uint32]uint64)
	}
	v.count[oid]++
	v.mu.Unlock()
	v.epoch.Add(1)
}

// ForeignRowEpoch changes with every change of a foreign server or user mapping
// and every rollback of one: while it is the same, so are all ForeignRowStates.
func (c *InMemory) ForeignRowEpoch() uint64 { return c.foreignRows.epoch.Load() }

func (c *InMemory) foreignRowVersion(oid uint32) uint64 {
	v := &c.foreignRows
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.count[oid]
}

// ForeignServerState returns the current state of a server's row.
func (c *InMemory) ForeignServerState(oid uint32) ForeignRowState {
	st := ForeignRowState{Version: c.foreignRowVersion(oid)}
	if s := c.LookupForeignServerByOID(oid); s != nil {
		st.Found, st.Options = true, s.Options
	}
	return st
}

// UserMappingState is ForeignServerState for a user mapping.
func (c *InMemory) UserMappingState(oid uint32) ForeignRowState {
	st := ForeignRowState{Version: c.foreignRowVersion(oid)}
	if m := c.LookupUserMappingByOID(oid); m != nil {
		st.Found, st.Options = true, m.Options
	}
	return st
}

// LookupUserMappingByOID is the lookup of USERMAPPINGOID; nil when missing.
func (c *InMemory) LookupUserMappingByOID(oid uint32) *UserMapping {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, m := range c.userMappings {
		if m.OID == oid {
			return m
		}
	}
	return nil
}

// foreignRowUndo has the undo function of a capture change the epoch.
func (cm *catalogCommon) foreignRowUndo(capture undoCapture) undoCapture {
	return func() []catalogChange {
		changes := capture()
		for i := range changes {
			undo := changes[i].undo
			changes[i].undo = func() {
				undo()
				cm.foreignRows.epoch.Add(1)
			}
		}
		return changes
	}
}
