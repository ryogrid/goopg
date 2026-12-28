package misc

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// sessionIDCounter mints a process-unique, monotonically increasing identity
// for each SessionRegistry. Used as a stable per-session token (e.g. to record
// which session owns a temporary relation — see UniqueID / TempOwner). The
// zero value is never handed out so callers can treat 0 as "no session".
var sessionIDCounter atomic.Uint64

// SessionRegistry layers SET (session-scoped) and SET LOCAL
// (transaction-scoped) overrides on top of a global Registry.
//
// Lookup precedence: transaction layer → session layer → global.
// Writes go to whichever layer the caller asks for.
//
// Not goroutine-safe — one SessionRegistry per connection-handler
// goroutine.
type SessionRegistry struct {
	global *Registry
	// tables are the server's values that the session uses until AcceptReload.
	tables  *gucTables
	id      uint64            // stable, process-unique per-session identity (see UniqueID)
	session map[string]string // session-scoped values, canonicalised
	local   map[string]string // transaction-scoped values, canonicalised
	// startup is the per-session RESET target (PG's reset_val): the value the
	// connection supplied at session start (startup packet / environment, PG's
	// PGC_S_CLIENT source). SetStartup is its only writer; Reset restores it
	// when present instead of falling through to the global default. Mirrors
	// guc.c's RESET restoring reset_val rather than boot_val
	// (postgres/src/backend/utils/misc/guc.c:3308-3309, :3727). Design
	// 0134-0075-guc-reset-session-start-value.
	startup map[string]string
	custom  map[string]*Variable
	// modules are the libraries the session has loaded, reserved the prefixes
	// they have reserved (reserved_class_prefix). See modules.go.
	modules  []string
	reserved []string
	inTx     bool

	// SchemaUsage returns what tells whether the session's current user may use
	// a schema, nil for a superuser. The server sets it when the session starts.
	SchemaUsage func() func(schema string) bool

	// Planner is what the server computes from the settings for each plan.
	Planner Memo[any]

	// xactOpen marks an autocommit transaction in progress — a simple-query
	// message or an extended-protocol Execute that runs outside an explicit
	// block (BeginImplicitTransaction). Like an explicit transaction it
	// journals plain SET in txPrior and drops the local layer when it ends,
	// which is AtEOXact_GUC for transactions the client never opened.
	xactOpen bool
	// implicitBlock marks the implicit transaction block PostgreSQL opens for
	// a simple-query message holding more than one statement
	// (exec_simple_query's use_implicit_block). SET LOCAL there is no
	// out-of-block use and draws no warning.
	implicitBlock bool
	// pipelining is xact.c XACT_FLAGS_PIPELINING: an extended-protocol
	// Execute has completed and no Sync has followed yet, so the next
	// statement runs in the pipeline's implicit transaction block.
	// M0095-0004i5a.
	pipelining bool

	// txPrior is the undo journal for plain SET while inTx: for each
	// session-layer key mutated since BeginTransaction, the value that key
	// held in s.session before the first mutation in this transaction. A
	// nil *string means the key was absent from s.session at that point (so
	// EndTransaction's restore must delete, not write ""). Mirrors PostgreSQL's
	// GucStack / AtEOXact_GUC(isCommit=false) at goopg's flat, non-nested
	// fidelity. Design 0134-0001-p6-guc-transaction-rollback.
	txPrior map[string]*string

	// subxacts are the open subtransactions, outermost first.
	subxacts []gucSubxact

	// saveLevels are the GUC nest levels open for routines with SET clauses
	// (PushSaveLevel / PopSaveLevel), innermost last.
	saveLevels []*gucSaveLevel

	// currentRole / mayGrant / roleStack back the PGC_SUSET privilege check
	// (session_set_privilege.go). M0146-0158.
	currentRole func() string
	mayGrant    func(role, name string) bool
	roleStack   []string

	// onReportableChange, if non-nil, is called whenever a Report-flagged
	// variable's effective value changes. The caller (the server) wires
	// this to a ParameterStatus emitter so libpq clients see auto-tracked
	// settings update mid-session.
	onReportableChange func(name, value string)
}

// NewSessionRegistry constructs a fresh SessionRegistry over global.
func NewSessionRegistry(global *Registry) *SessionRegistry {
	s := &SessionRegistry{
		global:  global,
		id:      sessionIDCounter.Add(1),
		session: map[string]string{},
		local:   map[string]string{},
		startup: map[string]string{},
		custom:  map[string]*Variable{},
		txPrior: map[string]*string{},
	}
	if global != nil {
		s.tables = global.tables.Load()
		// The server has reported the warnings of these.
		for _, m := range global.sharedModules {
			s.LoadModule(m)
		}
	}
	return s
}

// AcceptReload gives the session the server's present values, which a reload of
// the configuration may have changed since. PostgreSQL's backends read the
// configuration files after a client's message has come (PostgresMain), and its
// other processes in their loops.
func (s *SessionRegistry) AcceptReload() {
	if s == nil || s.global == nil {
		return
	}
	if t := s.global.tables.Load(); t != s.tables {
		s.tables = t
		noteChange()
	}
}

// UniqueID returns this session's stable, process-unique identity. It is fixed
// for the SessionRegistry's lifetime (one per connection) and is used as the
// owning-session token for temporary relations so that inheritance expansion
// can exclude another backend's temp children (PostgreSQL's RELATION_IS_OTHER_TEMP
// rule). Always non-zero. Design 0118-0036.
func (s *SessionRegistry) UniqueID() uint64 {
	if s == nil {
		return 0
	}
	return s.id
}

// SetReportableHook installs the ParameterStatus callback. Pass nil to
// disable.
func (s *SessionRegistry) SetReportableHook(fn func(name, value string)) {
	s.onReportableChange = fn
}

// Get returns the (variable, effective-value, ok) triple. The variable
// pointer is the global registry entry — callers should not mutate it.
func (s *SessionRegistry) Get(name string) (*Variable, string, bool) {
	// perf-optimize-take3/06 candidate F: lowercase ONCE. This used to call
	// strings.ToLower twice for a global hit — once inside lookupVariable ->
	// Registry.Get and once again for `key` — and then do up to three map
	// lookups. It runs several times per statement, so the duplication showed
	// up as 2.9% of read-path CPU.
	key := lowerGUCName(name)
	v, ok := s.lookupVariableLower(key)
	if !ok {
		return nil, "", false
	}
	if val, ok := s.local[key]; ok {
		return v, val, true
	}
	if val, ok := s.session[key]; ok {
		return v, val, true
	}
	return v, v.Value, true
}

// HasSessionOverride reports whether this session has explicitly SET the named
// GUC (at session or transaction-local scope), as opposed to inheriting the
// startup/boot value.
//
// It exists for the cross-session plan cache. That cache keys only on
// (dbOid, normalized SQL), so a plan produced under one session's GUCs must not
// be served to another session — and the only reliable test is "did this
// session override it", not "does its value differ from BootVal". Comparing
// against BootVal would mean parsing unit strings ("4GB" against "4194304kB")
// and would call a session that SET a GUC to its default value uncacheable-safe
// when it is not.
func (s *SessionRegistry) HasSessionOverride(name string) bool {
	if s == nil {
		return false
	}
	key := lowerGUCName(name)
	if _, ok := s.local[key]; ok {
		return true
	}
	_, ok := s.session[key]
	return ok
}

// lowerGUCName is strings.ToLower with an early exit. GUC names are ASCII and
// almost always already lowercase; strings.ToLower scans the whole string
// before deciding, whereas this stops at the first uppercase byte.
func lowerGUCName(name string) string {
	for i := 0; i < len(name); i++ {
		if c := name[i]; c >= 'A' && c <= 'Z' {
			return strings.ToLower(name)
		}
	}
	return name
}

// lookupVariableLower is lookupVariable for an already-lowercased name.
func (s *SessionRegistry) lookupVariableLower(lname string) (*Variable, bool) {
	if s == nil {
		return nil, false
	}
	if v, ok := s.tables.vars[lname]; ok {
		return v, true
	}
	return s.lookupCustom(lname)
}

// GetDisplay is like Get but returns the client-visible display form (e.g.
// "77MB" rather than "78848") for unit-flagged GUCs — the pair backs SHOW,
// current_setting(), and ALTER DATABASE/ROLE ... SET ... FROM CURRENT, all of
// which mirror upstream's GetConfigOptionByName(name, NULL, false) ->
// ShowGUCOption(record, use_units=true). Internal callers that need the raw
// canonical value for their own arithmetic (e.g. deadlock_timeout parsing a
// bare millisecond integer) must keep using Get, not this method.
func (s *SessionRegistry) GetDisplay(name string) (*Variable, string, bool) {
	v, eff, ok := s.Get(name)
	if !ok {
		return v, eff, ok
	}
	return v, v.FormatDisplayValue(eff), true
}

// AllDisplay is like All but formats each value via GetDisplay — the SHOW
// ALL / pg_settings-style counterpart to GetDisplay. FlagNoShowAll variables
// are left out, as ShowAllGUCConfig skips GUC_NO_SHOW_ALL.
func (s *SessionRegistry) AllDisplay() []ReportableValue {
	all := s.allVariables()
	out := make([]ReportableValue, 0, len(all))
	for _, v := range all {
		if v.Flags&FlagNoShowAll != 0 {
			continue
		}
		_, eff, _ := s.GetDisplay(v.Name)
		out = append(out, ReportableValue{Name: v.Name, Value: eff})
	}
	return out
}

// Set applies SET name = value (or SET LOCAL ...). Returns an error if
// the variable doesn't exist, the value fails validation, or the
// variable's Context forbids SQL-driven changes.
//
// NOTE: a user SET must NOT write the startup map (the session-start RESET
// target, PG's reset_val) — that is SetStartup's job. A session override must
// never become the value RESET restores; the reciprocal note lives at
// SetStartup so the pair cannot drift.
func (s *SessionRegistry) Set(name, value string, isLocal bool) error {
	// SET x TO DEFAULT / SET x = DEFAULT resets the same way RESET does —
	// restoring the session-start (startup) value when one exists, else the
	// boot value. Treat "DEFAULT" (case-insensitive) the same as RESET.
	if strings.EqualFold(value, "DEFAULT") {
		return s.Reset(name)
	}
	v, placeholder, canon, err := s.prepareSet(name, value)
	if err != nil {
		return err
	}
	if placeholder {
		s.custom[strings.ToLower(name)] = v
	}
	key := strings.ToLower(name)
	s.journalSubxact(key)
	if isLocal {
		// Outside any transaction block PostgreSQL still applies a local
		// value; it lasts until the surrounding (autocommit) transaction
		// ends, where EndImplicitTransaction drops the local layer. The
		// "SET LOCAL can only be used in transaction blocks" warning is the
		// SET LOCAL statement's (ExecSetVariableStmt), not set_config's, so
		// callers raise it — see InTransactionBlock.
		s.local[key] = canon
		noteChange()
	} else {
		s.snapshotPrior(key)
		s.session[key] = canon
		noteChange()
		s.markOverridden(key)
		// SET (not SET LOCAL) clears any local override too — matches
		// upstream which treats SET as "session value plus implicit
		// reset of any LOCAL".
		delete(s.local, key)
		noteChange()
	}
	s.report(v, name)
	// M0054-0006e-followup: process-global change callback. Fires
	// AFTER the session/local layer is updated so callbacks see the
	// post-Set effective value via .Get().
	_, eff, _ := s.Get(name)
	s.global.invokeOnChange(v.Name, eff)
	return nil
}

// prepareSet resolves and validates name = value for Set: the variable
// (a fresh placeholder when name is an unknown custom name — placeholder is
// then true and the caller registers it), and the canonical value.
func (s *SessionRegistry) prepareSet(name, value string) (v *Variable, placeholder bool, canon string, err error) {
	v, ok := s.lookupVariable(name)
	if !ok {
		if err := customNameError(name, s.reserved); err != nil {
			return nil, false, "", err
		}
		v = newPlaceholder(name)
		placeholder = true
	}
	if v.Context < ContextSuset {
		// Postmaster / SigHup / Internal / backend-start contexts cannot be SET.
		return nil, false, "", cantChangeError(v)
	}
	if perr := s.checkSetPrivilege(v); perr != nil {
		return nil, false, "", perr
	}
	_, current, _ := s.Get(name)
	canon, err = v.canonicalizeFrom(current, value)
	if err != nil {
		return nil, false, "", err
	}
	return v, placeholder, canon, nil
}

// CheckSet validates name = value exactly as Set does without storing it.
// It is the net effect of a single-statement SET LOCAL outside a
// transaction block: PostgreSQL applies the value, then discards it when the
// statement's own transaction commits (AtEOXact_GUC), so only a validation
// error can be observed — and no ParameterStatus, since the reported value
// never changes between ReadyForQuery messages.
func (s *SessionRegistry) CheckSet(name, value string) error {
	if strings.EqualFold(value, "DEFAULT") {
		return nil
	}
	_, _, _, err := s.prepareSet(name, value)
	return err
}

// SetStartup records the value the connection supplied at session start — the
// startup-packet / environment value (PG's PGC_S_CLIENT source) — as BOTH the
// session-layer value AND the per-session RESET target (PG's reset_val). It is
// the ONLY writer of the startup map; user SET must NOT touch it (the
// reciprocal note lives at Set, so the pair cannot drift). At session start
// there is no transaction and no local layer, so there is deliberately no local
// branch here and the global Variable.Value is never mutated — the session
// layer simply shadows it, and Reset later restores it rather than exposing the
// global default.
func (s *SessionRegistry) SetStartup(name, value string) error {
	v, ok := s.lookupVariable(name)
	if !ok {
		if err := customNameError(name, s.reserved); err != nil {
			return err
		}
		v = newPlaceholder(name)
		s.custom[strings.ToLower(name)] = v
	}
	if v.Context < ContextSuset {
		// Postmaster / SigHup / Internal contexts cannot be changed by the
		// startup packet either — ProcessStartupPacket's GUC loop rejects
		// them the same way a SQL SET does. (PG accepts the backend-start
		// contexts here; goopg still refuses them — deferral ledger.)
		return cantChangeError(v)
	}
	// process_startup_options passes PGC_BACKEND for a non-superuser, so a
	// PGC_SUSET parameter needs SET privilege here too. M0149-0080g.
	if err := s.checkSetPrivilege(v); err != nil {
		return err
	}
	_, current, _ := s.Get(name)
	canon, err := v.canonicalizeFrom(current, value)
	if err != nil {
		return err
	}
	key := strings.ToLower(name)
	s.session[key] = canon
	s.startup[key] = canon
	noteChange()
	s.report(v, name)
	_, eff, _ := s.Get(name)
	s.global.invokeOnChange(v.Name, eff)
	return nil
}

// SetInternal writes a ContextInternal variable's session-layer value
// (e.g. "is_superuser") — the class of GUC_REPORT variable upstream
// only ever assigns from backend C code, never from a client SET
// command (real PG's guc_tables.c marks these PGC_INTERNAL, and
// set_config_option() rejects any SET reaching them the same way
// Set() rejects Context < ContextSuset here). Callers must be trusted
// backend code (connection startup, SET ROLE / SET SESSION
// AUTHORIZATION role-tracking) — never plumb client input to this
// method directly.
func (s *SessionRegistry) SetInternal(name, value string) error {
	v, ok := s.lookupVariable(name)
	if !ok {
		return fmt.Errorf("unrecognized configuration parameter %q", name)
	}
	_, current, _ := s.Get(name)
	canon, err := v.canonicalizeFrom(current, value)
	if err != nil {
		return err
	}
	key := strings.ToLower(name)
	if old, ok := s.session[key]; ok && old == canon {
		if _, ok := s.local[key]; !ok {
			return nil // each transaction sets is_superuser again
		}
	}
	s.journalSubxact(key)
	s.session[key] = canon
	delete(s.local, key)
	noteChange()
	s.markOverridden(key)
	s.report(v, name)
	_, eff, _ := s.Get(name)
	s.global.invokeOnChange(v.Name, eff)
	return nil
}

// Reset drops session and transaction overrides for the named variable.
// If the connection supplied a startup value for it (SetStartup), that
// value is restored (PG's reset_val semantics); otherwise the variable
// falls through to the global value exactly as before.
func (s *SessionRegistry) Reset(name string) error {
	return s.reset(name, true)
}

// reset is Reset; checkPrivilege false is ResetAll's path, which resets every
// variable without the per-parameter privilege check (ResetAllOptions does not
// go through set_config_option).
func (s *SessionRegistry) reset(name string, checkPrivilege bool) error {
	v, ok := s.lookupVariable(name)
	if !ok {
		// find_option creates the placeholder here too.
		if err := customNameError(name, s.reserved); err != nil {
			return err
		}
		v = newPlaceholder(name)
		s.custom[strings.ToLower(name)] = v
	}
	if checkPrivilege {
		if perr := s.checkSetPrivilege(v); perr != nil {
			return perr
		}
	}
	key := strings.ToLower(name)
	s.journalSubxact(key)
	s.snapshotPrior(key)
	delete(s.local, key)
	noteChange()
	s.markOverridden(key)
	if startup, ok := s.startup[key]; ok {
		// Restore the session-start value (PG's reset_val) rather than
		// exposing the global default — mirrors guc.c's RESET restoring
		// reset_val, not boot_val (postgres/src/backend/utils/misc/guc.c:3727,
		// doc at :3308-3309).
		s.session[key] = startup
		noteChange()
	} else {
		delete(s.session, key)
		noteChange()
	}
	s.report(v, name)
	// M0054-0006e-followup: invoke the process-global change callback for
	// the post-Reset effective value (the startup value when one exists,
	// else the global default).
	_, eff, _ := s.Get(name)
	s.global.invokeOnChange(v.Name, eff)
	return nil
}

// snapshotPrior records, once per key per transaction, the value key held in
// s.session immediately before the first mutation of the current explicit
// transaction — the undo entry EndTransaction(false) restores. No-op outside
// a transaction (s.inTx == false) and a no-op on the second and later
// mutation of the same key within one transaction (the journal always holds
// the pre-BEGIN value, not an intermediate one). A nil *string means key had
// no session-layer entry at all, so the eventual restore must delete rather
// than write "". Design 0134-0001-p6-guc-transaction-rollback §Design 2.
func (s *SessionRegistry) snapshotPrior(key string) {
	if !s.inTx && !s.xactOpen {
		return
	}
	if _, already := s.txPrior[key]; already {
		return
	}
	if val, ok := s.session[key]; ok {
		v := val
		s.txPrior[key] = &v
	} else {
		s.txPrior[key] = nil
	}
}

func (s *SessionRegistry) lookupVariable(name string) (*Variable, bool) {
	if s == nil {
		return nil, false
	}
	if v, ok := s.tables.get(name); ok {
		return v, true
	}
	return s.lookupCustom(strings.ToLower(name))
}

// IsCustomGUCName reports whether name has the syntactic shape PostgreSQL
// accepts for a custom/extension GUC (two or more dot-separated simple
// identifiers, e.g. "plpgsql.check_asserts") — guc.c's
// valid_custom_variable_name. Used both by SET on an unregistered
// name and by GRANT/REVOKE ... ON PARAMETER's name validation
// (check_GUC_name_for_parameter_acl).
func IsCustomGUCName(name string) bool {
	return isCustomGUCName(name)
}

func isCustomGUCName(name string) bool {
	parts := strings.Split(name, ".")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			ch := part[i]
			switch {
			case ch >= 'a' && ch <= 'z':
			case ch >= 'A' && ch <= 'Z':
			case ch == '_', ch >= 0x80:
			case i > 0 && (ch >= '0' && ch <= '9' || ch == '$'):
			default:
				return false
			}
		}
	}
	return true
}

// ResetAll resets every session-scoped and transaction-scoped override.
// SET TO DEFAULT and RESET ALL both route here.
func (s *SessionRegistry) ResetAll() {
	for name := range s.session {
		_ = s.reset(name, false)
	}
	for name := range s.local {
		_ = s.reset(name, false)
	}
}

// BeginTransaction marks the start of a transaction and resets the plain-SET
// undo journal (txPrior). SET LOCAL inside a transaction is dropped on
// Commit/Rollback; plain SET inside a transaction is journalled and reverted
// on Rollback (see EndTransaction).
func (s *SessionRegistry) BeginTransaction() {
	if !s.xactOpen || s.inTx {
		// A BEGIN inside an autocommit message promotes that transaction
		// into the block (BeginTransactionBlock from TBLOCK_STARTED /
		// TBLOCK_IMPLICIT_INPROGRESS), so its journal and local values carry
		// over; only a fresh transaction starts a fresh journal.
		s.txPrior = map[string]*string{}
	}
	s.inTx = true
}

// BeginImplicitTransaction starts the GUC side of an autocommit transaction:
// a simple-query message (implicitBlock when it holds more than one
// statement) or an extended-protocol Execute outside an explicit block. It is
// a no-op inside an explicit block or an already open autocommit transaction.
func (s *SessionRegistry) BeginImplicitTransaction(implicitBlock bool) {
	if s == nil || s.inTx || s.xactOpen {
		return
	}
	s.xactOpen = true
	s.implicitBlock = implicitBlock
	s.txPrior = map[string]*string{}
}

// EndImplicitTransaction ends what BeginImplicitTransaction started:
// AtEOXact_GUC — local values are dropped and, when the transaction aborted,
// plain SETs made during it are undone. If a BEGIN promoted the transaction
// into an explicit block that is still open, the block owns that state and
// only the autocommit marks are cleared. Idempotent.
func (s *SessionRegistry) EndImplicitTransaction(committed bool) {
	if s == nil || !s.xactOpen {
		return
	}
	s.xactOpen = false
	s.implicitBlock = false
	if s.inTx {
		return
	}
	s.endXact(committed)
}

// InTransactionBlock reports whether a statement runs inside a transaction
// block — an explicit BEGIN or a multi-statement message's implicit block —
// i.e. whether IsTransactionBlock() would hold. SET LOCAL outside one draws
// WarnNoTransactionBlock's 25P01 warning.
func (s *SessionRegistry) InTransactionBlock() bool {
	return s != nil && (s.inTx || s.implicitBlock || s.pipelining)
}

// SetPipelining sets or clears the pipeline flag (see pipelining): set when an
// extended-protocol Execute of a non-transaction-control statement completes,
// cleared at Sync. M0095-0004i5a.
func (s *SessionRegistry) SetPipelining(on bool) {
	if s != nil {
		s.pipelining = on
	}
}

// EndTransaction discards the local layer and, on an aborted transaction
// (committed == false), restores every session-layer key this transaction's
// journal (txPrior) recorded — mirroring PostgreSQL's
// AtEOXact_GUC(isCommit, nestLevel) (guc.c), which unwinds the GucStack on
// abort and keeps it on commit. A journalled nil prior means the key had no
// session-layer entry before the transaction, so the restore deletes it
// rather than writing an empty string. Fires onReportableChange for any
// FlagReport variable whose effective value actually moves, exactly as the
// local-layer drop below does, so a rolled-back SET DateStyle doesn't leave
// the client's ParameterStatus view stale. Call from both COMMIT and
// ROLLBACK; clears the journal and the in-transaction flag on both outcomes.
// committed's flag mirrors AtEOXact_GUC(bool isCommit, …).
// Design 0134-0001-p6-guc-transaction-rollback.
func (s *SessionRegistry) EndTransaction(committed bool) {
	s.endXact(committed)
	s.inTx = false
}

// endXact is AtEOXact_GUC: drop the local layer and, on abort, restore the
// journalled session values.
func (s *SessionRegistry) endXact(committed bool) {
	s.subxacts = nil
	for name := range s.local {
		v, _ := s.tables.get(name)
		delete(s.local, name)
		noteChange()
		if v != nil && v.Flags&FlagReport != 0 && s.onReportableChange != nil {
			_, eff, _ := s.Get(name)
			s.onReportableChange(v.Name, eff)
		}
	}
	if !committed {
		for key, prior := range s.txPrior {
			v, _ := s.lookupVariable(key)
			_, before, _ := s.Get(key)
			if prior == nil {
				delete(s.session, key)
				noteChange()
			} else {
				s.session[key] = *prior
				noteChange()
			}
			if v != nil {
				_, after, _ := s.Get(key)
				if v.Flags&FlagReport != 0 && s.onReportableChange != nil && after != before {
					s.onReportableChange(v.Name, after)
				}
				// Mirror Set's tail: fire the process-global change callback
				// for the restored effective value, same as a plain SET does.
				s.global.invokeOnChange(v.Name, after)
			}
		}
	}
	s.txPrior = map[string]*string{}
}

// ReportableVariables returns every variable in the global registry
// that has FlagReport set, in sorted order, with each variable's
// *effective* (session-layered) value. Used to seed the startup
// ParameterStatus block.
func (s *SessionRegistry) ReportableVariables() []ReportableValue {
	all := s.tables.all()
	var out []ReportableValue
	for _, v := range all {
		if v.Flags&FlagReport == 0 {
			continue
		}
		_, eff, _ := s.Get(v.Name)
		out = append(out, ReportableValue{Name: v.Name, Value: eff})
	}
	return out
}

// ReportableValue is one (name, value) tuple destined for a
// ParameterStatus message.
type ReportableValue struct {
	Name  string
	Value string
}

// ExplainVariables returns every FlagExplain variable whose *effective*
// (session-layered) value differs from its built-in BootVal — the
// EXPLAIN (SETTINGS) list. Mirrors upstream's get_explain_guc_options
// (guc.c): only GUCs flagged GUC_EXPLAIN, and only when modified from
// the compiled-in default (not merely from PGC_S_DEFAULT source).
// Sorted by name (global.All()'s order) for deterministic output;
// upstream's guc_nondef_list order reflects modification history
// instead, which this codebase does not track.
//
// BootVal is stored as the raw author-facing literal (e.g. "512MB"),
// while Value/eff are always canonicalized (e.g. "524288") — comparing
// eff directly against BootVal would flag nearly every unit-bearing GUC
// as "modified" even at boot, so BootVal is canonicalized the same way
// NewVariable canonicalizes the initial Value before the comparison.
func (s *SessionRegistry) ExplainVariables() []ReportableValue {
	all := s.tables.all()
	var out []ReportableValue
	for _, v := range all {
		if v.Flags&FlagExplain == 0 {
			continue
		}
		bootCanon, err := v.canonicalize(v.BootVal)
		if err != nil {
			continue
		}
		_, eff, _ := s.Get(v.Name)
		if eff == bootCanon {
			continue
		}
		out = append(out, ReportableValue{Name: v.Name, Value: eff})
	}
	return out
}

// All returns every variable plus its effective value, for SHOW ALL.
func (s *SessionRegistry) All() []ReportableValue {
	all := s.allVariables()
	out := make([]ReportableValue, 0, len(all))
	for _, v := range all {
		_, eff, _ := s.Get(v.Name)
		out = append(out, ReportableValue{Name: v.Name, Value: eff})
	}
	return out
}
