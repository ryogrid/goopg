package executor

import (
	"time"

	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/utils/activity"
)

// SessionInfo is what a module may want to know about the client session, in
// PostgreSQL MyProcPort and the My* globals.
type SessionInfo struct {
	LoginUser string // port->user_name
	Database  string // port->database_name
	PID       uint32
	Start     time.Time // MyStartTimestamp
	ProcNum   int32
	Activity  *activity.Registry // may be nil
	// SCRAMKeys are those of the login if it used SCRAM (has_scram_keys).
	SCRAMKeys *auth.SCRAMKeys
}

// SessionModuleState is what a loadable module keeps for a session, in C its
// static variables.
type SessionModuleState interface {
	// MessageStart is called for each message of the client. It is the place to
	// notice the catalog changes of other sessions, of which a backend hears by
	// invalidation messages.
	MessageStart()
	// Close is called at the end of the session, after its last transaction.
	Close()
}

// SessionModules holds the module states of one client session. It is reachable
// from the statement's Context, but not from a parallel worker's. A nil
// *SessionModules has no states. Like the session it is used by one goroutine at
// a time.
type SessionModules struct {
	SessionInfo
	names  []string
	states []SessionModuleState
}

func NewSessionModules(info SessionInfo) *SessionModules { return &SessionModules{SessionInfo: info} }

// State returns the state of the module, or nil if it has none yet.
func (m *SessionModules) State(module string) SessionModuleState {
	if m != nil {
		for i, n := range m.names {
			if n == module {
				return m.states[i]
			}
		}
	}
	return nil
}

// AddState stores the state of a module that has none.
func (m *SessionModules) AddState(module string, st SessionModuleState) {
	m.names, m.states = append(m.names, module), append(m.states, st)
}

// MessageStart tells the modules that a message has arrived.
func (m *SessionModules) MessageStart() {
	if m != nil {
		for _, st := range m.states {
			st.MessageStart()
		}
	}
}

// Close ends the states.
func (m *SessionModules) Close() {
	if m != nil {
		for _, st := range m.states {
			st.Close()
		}
		m.names, m.states = nil, nil
	}
}
