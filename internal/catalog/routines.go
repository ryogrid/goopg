package catalog

// User-defined routine registry (M0015 Stage A step 2). Pure
// in-memory v0 — persistence lands when the on-disk catalog work
// reaches `pg_proc` (currently TBD; mirrors pg_class persistence,
// which itself is M0007+ scope).
//
// The registry's job at this step is purely catalog-side bookkeeping:
// CreateFunctionStmt / DropFunctionStmt have a place to land their
// state, the analyzer / executor get a clean lookup surface for the
// next slice, and `pg_catalog.pg_proc` virtual-view introspection
// works.
//
// The registry is process-local; routines created in one session
// are visible to all sessions immediately (matches the in-memory
// pg_class semantics goopg already ships).
//
// See docs/design/0015-0002-pg-proc-catalog-and-routine-registry.md.

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// Routine is one user-defined routine (function in Stage A;
// procedures join in Stage B). Stored verbatim — the analyzer /
// PL/pgSQL interpreter consumes ArgTypes / ReturnType / Language /
// Body once those slices land.
type Routine struct {
	// InputCollation is the collation of a call (fncollation) in the copy that the
	// call runs, "" for the default one.
	InputCollation string
	OID             uint32
	Schema          string
	Name            string
	ArgNames        []string // parallel to ArgTypes; empty string for positional-only args
	ArgTypes        []Type
	// ArgTypeSchemas is parallel to ArgTypes: the namespace each argument type
	// was declared in at CREATE FUNCTION/PROCEDURE ("" when unknown — a BARE
	// type name, whose owner schema goopg's user-type store cannot resolve, or a
	// pre-73rd reloaded routine that predates this field). Consulted ONLY by the
	// regprocedure output path (format_type_be arg-type qualification, deferral
	// row 1342): Signature() compares ArgTypes[i].Name only, so overload
	// resolution / ALTER/DROP lookups are unaffected.
	ArgTypeSchemas   []string
	// ArgTypeOIDs is parallel to ArgTypes: the resolved pg_type OID for each
	// argument type, NON-ZERO for user-defined types, which can be renamed and
	// move to another schema, and else for the one ambiguous spelling `char` AND its
	// array forms (a bare `char` → OIDBpChar 1042, a quoted `"char"` → OIDChar
	// 18 — deferral row 1351; bare `char[]` → OIDArrayBpChar 1014, quoted
	// `"char"[]` → OIDArrayChar 1002 — deferral row 1364). Every other spelling
	// (including non-char arrays like int4[]) is 0: its name-based
	// ArgTypeDisplayAlias is already a faithful format_type_be port, and
	// buildPGProcRow's TypeNameToOID fallback resolves a baked `[]` name to the
	// ARRAY OID, so carrying a name-derived OID would add nothing. Consulted by
	// the regprocedure/pg_get_function_* output paths and the proargtypes/
	// prorettype emission; Signature() and overload resolution are unaffected.
	ArgTypeOIDs      []uint32 `json:",omitempty"`
	ArgModes        []string // parallel to ArgTypes; "i"=IN, "o"=OUT, "b"=INOUT, "v"=VARIADIC; nil=all IN
	ArgDefaults     []string // parallel to ArgTypes; raw SQL expression for DEFAULT, "" = no default
	ReturnType      Type
	// ReturnTypeOID is the resolved pg_type OID for the RETURN type, NON-ZERO
	// for a user-defined type and else for the one ambiguous spelling `char` AND its array forms (a bare
	// `char` → OIDBpChar 1042, a quoted `"char"` → OIDChar 18 — deferral row
	// 1361, sibling of ArgTypeOIDs/row 1351; bare `char[]` → OIDArrayBpChar
	// 1014, quoted `"char"[]` → OIDArrayChar 1002 — deferral row 1364). Every
	// other spelling (including non-char arrays like int4[]) is 0: TypeNameToOID's
	// name-based map (now array-correct) is already a faithful fallback, so a
	// name-derived OID would add nothing. Consulted ONLY by the
	// pg_get_function_result / pg_get_functiondef renderers and the pg_proc
	// prorettype column; signature/overload semantics are unaffected.
	ReturnTypeOID   uint32
	ReturnsSet      bool   // RETURNS SETOF ... M0097-0020
	ReturnsTable    bool   // RETURNS TABLE (...) — table cols stored as trailing OUT args
	Language        string // lower-cased
	Body            string // raw routine source between the dollar-quote delimiters
	// Probin is pg_proc.probin: the library of a LANGUAGE c function, whose
	// Body is then the link symbol (prosrc).
	Probin          string `json:",omitempty"`
	Strict          bool   // STRICT / CALLED ON NULL INPUT
	Volatile        string // "v"=volatile (default), "s"=stable, "i"=immutable
	Parallel        string // proparallel: "u"=unsafe (default), "s"=safe, "r"=restricted
	Cost            string // procost: COST n override; "" = language default (1 internal/C, else 100)
	Rows            string // prorows: ROWS n override for SRFs; "" = default (1000 for SRF, 0 otherwise)
	Support         uint32 `json:",omitempty"` // prosupport: the SUPPORT function's OID; 0 = none (M0110-0001v)
	SecurityDefiner bool   // SECURITY DEFINER
	Leakproof       bool   // LEAKPROOF
	IsProcedure     bool   // true when created via CREATE PROCEDURE
	IsWindow        bool   // true when created with WINDOW attribute
	BeginAtomic     bool   // PG14 BEGIN ATOMIC ... END body (no AS keyword)
	IsReturnForm    bool   // PG14 RETURN expr body (stored as "SELECT expr" internally)
	// InPGCatalog says that the statement which made the routine named
	// pg_catalog. Without it a routine there can be one that a session of an
	// older version made in pg_temp (TakeTempLeftovers).
	InPGCatalog bool `json:",omitempty"`
	KindChar        string // prokind: 'f'=function, 'p'=procedure, 'w'=window, 'a'=aggregate
	// Aggregate carries the full UserAggregate definition on the
	// synthesized prokind='a' pg_proc row (B2.2 slice 2). It rides the
	// proargdefaults JSON meta only (never the registry — aggregates live
	// in userAggregates): the physical pg_aggregate columns store proc
	// OIDs, which are 0 for builtin transition functions outside the
	// hand-curated BuiltinProc set, so the startup reload rebuilds the
	// registry from these names instead of a lossy OID reversal.
	Aggregate *UserAggregate `json:",omitempty"`
	// Owner is pg_proc.proowner (role OID), settable via ALTER FUNCTION/
	// PROCEDURE/ROUTINE ... OWNER TO. 0 means "unset, defaults to the
	// bootstrap superuser" — see OwnerOrDefault. M0097-0150.
	Owner uint32

	// Config is pg_proc.proconfig: a list of "name=value" per-function GUC
	// overrides set via CREATE FUNCTION's SET clause or ALTER FUNCTION/
	// PROCEDURE/ROUTINE ... SET/RESET, in insertion order (mirrors
	// InMemory's role/database-level roleSettings shape). nil renders as SQL
	// NULL (matches upstream: a routine that never had a SET clause has no
	// proconfig row at all). Applied around each call by the executor's
	// enterRoutineConfig (M0146-0155); see
	// docs/design/0100-0149/m0146-0155-function-set-clauses.md.
	Config []string

	// BodyPath is the search_path in effect at the CREATE of a BEGIN ATOMIC or
	// RETURN body. PostgreSQL binds the names in it then; goopg keeps the text.
	// nil when an older version of goopg made the routine.
	BodyPath []string `json:",omitempty"`

	// Dependency tracking populated at CREATE FUNCTION time for information_schema views.
	SequenceDeps    []RoutineSeqDep   // sequences referenced via nextval/currval
	RoutineCallOIDs []uint32          // OIDs of routines called in body/defaults
	TableDeps       []RoutineTableRef // tables referenced in FROM clauses
	ColumnDeps      []RoutineColRef   // columns referenced in SELECT/WHERE clauses

	// DBOid is the database this routine was CREATE FUNCTION/PROCEDURE'd
	// under (mirrors catalog.Domain.DBOid/EnumType.DBOid). The registry key
	// folds this in (routineKey/nameKey) so two distinct databases may each
	// register a same-named routine without colliding. Zero is normalized to
	// DefaultDBOid by Create/CreateDuringRecovery, matching every other
	// dbOid-scoped registry's convention. M0119-0004 DU-002 follow-up
	// (M0122-0007 4e-shaped fix, mirrors follow-up 36/37's ForeignServer/
	// UserMapping DBOid fields).
	DBOid uint32

	// PolymorphicResult is set in a copy whose ReturnType is that of one call.
	PolymorphicResult bool
}

// OwnerOrDefault returns r.Owner, falling back to the bootstrap superuser OID
// (10) for routines created before ALTER FUNCTION ... OWNER TO ever ran.
// Mirrors UserAggregate.OwnerOrDefault. M0097-0150.
func (r *Routine) OwnerOrDefault() uint32 {
	if r.Owner == 0 {
		return 10
	}
	return r.Owner
}

// RoutineSeqDep records a sequence dependency of a routine.
type RoutineSeqDep struct {
	Schema string
	Name   string
}

// RoutineTableRef records a table/view dependency of a routine.
type RoutineTableRef struct {
	Schema string
	Name   string
}

// RoutineColRef records a column dependency of a routine.
type RoutineColRef struct {
	TableSchema string
	TableName   string
	ColumnName  string
}

// Symbol is the C function a LANGUAGE c routine is linked to.
func (r *Routine) Symbol() string { return r.Body }

// QualifiedName returns the upstream-style schema-qualified routine
// name for log lines and error messages.
func (r *Routine) QualifiedName() string {
	if r.Schema == "" {
		return r.Name
	}
	return r.Schema + "." + r.Name
}

// Signature is the upstream overload key: `(arg1_type,arg2_type,…)`.
// Stage A uses type-name comparison directly; the future overload
// resolver will normalise via the type system.
// NumInputArgs is pronargs: the number of input parameters (IN, INOUT,
// VARIADIC). OUT parameters and RETURNS TABLE columns are not arguments.
func (r *Routine) NumInputArgs() int {
	n := 0
	for i := range r.ArgTypes {
		if i < len(r.ArgModes) && r.ArgModes[i] == "o" {
			continue
		}
		n++
	}
	return n
}

func (r *Routine) Signature() string {
	var parts []string
	for i, t := range r.ArgTypes {
		mode := "i"
		if i < len(r.ArgModes) && r.ArgModes[i] != "" {
			mode = r.ArgModes[i]
		}
		// OUT params are excluded from the signature (matches PostgreSQL's proargtypes).
		if mode == "o" {
			continue
		}
		parts = append(parts, signatureTypeName(t.Name))
	}
	return "(" + strings.Join(parts, ",") + ")"
}

// signatureTypeName is an argument type's spelling in a signature key: a
// builtin type under any of its names keys the same way (integer, int and
// int4 are one type, as PG's proargtypes stores the OID), so CREATE OR
// REPLACE f(integer) finds a routine registered as f(int4) — a PG 18.3
// primary's pg_proc row replayed on a goopg standby names its types by OID
// (pgProcRowRoutine). Names that are not builtin types (user types) keep
// their spelling. `char` is left alone: unquoted it is bpchar,
// quoted it is the one-byte "char", and the name alone cannot tell them
// apart. AI-20261209-094030-005 / M0149-0123.
func signatureTypeName(name string) string {
	base, suffix := name, ""
	if strings.HasSuffix(base, "[]") {
		base, suffix = strings.TrimSuffix(base, "[]"), "[]"
	}
	if base == "char" {
		return name
	}
	oid := TypeNameToOID(base)
	if oid == OIDText && base != "text" {
		return name
	}
	canon := OIDToTypeName(oid)
	if canon == "text" && oid != OIDText {
		return name
	}
	return canon + suffix
}

// Routines is the process-wide routine registry. Guarded by a
// single RWMutex — routine cardinality is tiny relative to table
// rowcounts.
type Routines struct {
	*routineStore // the live state, or what viewer sees of it
	*sharedState[routineStore]
	mu     catalogLock // see InMemory.mu
	viewer string      // see InMemory.viewer

	// db is the database this handle resolves calls that pass no dbOid
	// against (0 = DefaultDBOid). pg_proc is per-database in PostgreSQL, so
	// a connection must find only its own database's routines: InDB hands
	// out a handle bound to the connection's database over the same store,
	// and the planner's SearchPathCatalog and the executor's
	// routineRegistry return such handles. M0146-0156.
	db uint32

	// temp is the temporary schema of the handle's session, which it finds as
	// pg_temp; "" without a session.
	temp string
}

// routineStore is the registry state every database's handle shares.
type routineStore struct {
	byKey   map[string]*Routine // schema.name(argtypes) → routine
	byName  map[string][]string // schema.name → list of overload keys
	byOID   map[uint32]*Routine
	names   map[string]int // number of routines by lower-case name
	nextOID uint32

	// allocOID / advanceOID, when set, route routine OIDs through the owning
	// catalog's single OID counter (InMemory.nextOID), as PG's ProcedureCreate
	// takes pg_proc OIDs from the same GetNewObjectId counter that pg_class
	// and pg_type use (catalog.c GetNewOidWithIndex). M0148-0001j4: a separate
	// counter put every routine above every relation/type, so dependency
	// lists sorted by OID (findDependentObjects' object_address_comparator)
	// printed a function before the domain or table created before it. They
	// are never called with mu held: the catalog takes its own lock first
	// and then this one (DropDatabase → DropAllInDB), so the reverse order
	// would deadlock. A registry without them (NewRoutines in isolation)
	// keeps its own counter from FirstRoutineOID.
	allocOID   func() uint32
	advanceOID func(uint32)

	// heapTIDs maps routine OID → the routine's LIVE pg_proc heap-row TID
	// (B1.2 TID-carrying cache, doc 02a §3.3): seeded by CREATE's heap
	// INSERT and by the startup reload, refreshed by every ALTER's heap
	// UPDATE, deleted with the routine.
	heapTIDs map[uint32]SchemaHeapTID
}

// InDB returns a handle over the same registry whose lookups default to
// dbOid's routines (normalised with NamespaceDBOid, so the connection's real
// postgres OID reads the default namespace). OID-keyed calls and List are
// unaffected: routine OIDs are cluster-unique.
func (rs *Routines) InDB(dbOid uint32) *Routines {
	if rs == nil {
		return nil
	}
	h := rs.handle()
	h.db = NamespaceDBOid(dbOid)
	return h
}

func (rs *Routines) handle() *Routines {
	h := &Routines{routineStore: rs.live, sharedState: rs.sharedState, db: rs.db, temp: rs.temp, viewer: rs.viewer}
	h.mu = catalogLock{rw: &rs.rw, captures: rs.mu.captures, record: rs.mu.record, version: &rs.version, writer: rs.mu.writer}
	h.mu.reader = rs.reads(&h.routineStore, rs.viewer)
	return h
}

// seenBy returns a handle that does not see the changes of transactions in
// progress other than viewer's (uncommitted.go).
func (rs *Routines) seenBy(viewer string) *Routines {
	if rs == nil || viewer == "" || rs.viewer != "" {
		return rs
	}
	h := rs.handle()
	h.viewer = viewer
	h.mu.reader = rs.reads(&h.routineStore, viewer)
	return h
}

// forSession returns a handle whose pg_temp is the temporary schema of owner.
func (rs *Routines) forSession(owner string) *Routines {
	if rs == nil || owner == "" || rs.temp != "" {
		return rs
	}
	h := rs.handle()
	h.temp = TempNamespaceName(owner)
	return h
}

// schemaOf is the schema of name in the keys, "" when it has none.
func (rs *Routines) schemaOf(name parser.ObjectName) string {
	if name.Schema == "pg_temp" && rs.temp != "" {
		return rs.temp
	}
	return name.Schema
}

// anywhere reports whether a search without a schema may find r: never in a
// temporary schema (FuncnameGetCandidates).
func (r *Routine) anywhere() bool { return !IsTempSchemaName(r.Schema) }

// dbFor resolves the database a call addresses: an explicit dbOid wins, then
// the handle's own database, then DefaultDBOid.
func (rs *Routines) dbFor(dbOid []uint32) uint32 {
	if len(dbOid) > 0 && dbOid[0] != 0 {
		return dbOid[0]
	}
	if rs.db != 0 {
		return rs.db
	}
	return DefaultDBOid
}

// HeapTID returns the live pg_proc heap TID for the routine OID.
func (rs *Routines) HeapTID(oid uint32) (SchemaHeapTID, bool) {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	tid, ok := rs.heapTIDs[oid]
	return tid, ok
}

// SetHeapTID records/refreshes the live pg_proc heap TID for oid.
func (rs *Routines) SetHeapTID(oid uint32, tid SchemaHeapTID) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.heapTIDs == nil {
		rs.heapTIDs = make(map[uint32]SchemaHeapTID)
	}
	rs.heapTIDs[oid] = tid
}

// DeleteHeapTID drops the TID entry (DROP FUNCTION).
func (rs *Routines) DeleteHeapTID(oid uint32) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	delete(rs.heapTIDs, oid)
}

var (
	// ErrRoutineExists is returned by Create when a routine with
	// the same schema+name+signature already exists and the caller
	// did not request OR REPLACE.
	ErrRoutineExists = errors.New("function already exists with the same argument types")
	// ErrRoutineNotFound is returned by Drop / Lookup when the
	// requested signature does not resolve.
	ErrRoutineNotFound = errors.New("function does not exist")
	// ErrRoutineAmbiguous is returned by DropByName when more than
	// one overload exists for the bare name. Callers must supply
	// the argument list to disambiguate.
	ErrRoutineAmbiguous = errors.New("function name is not unique")
	// ErrRoutineKindChange is returned when CREATE OR REPLACE tries to change
	// a function to a procedure or vice versa.
	ErrRoutineKindChange = errors.New("cannot change routine kind")
)

// FirstRoutineOID is the first OID handed out for user routines —
// reserved low OIDs leave room for future built-in / catalog-seeded
// rows. Picked above FirstUserOID so it never collides with the
// table-OID space.
const FirstRoutineOID uint32 = 1 << 17

// NewRoutines returns an empty registry.
func NewRoutines() *Routines {
	st := &routineStore{
		byKey:   make(map[string]*Routine),
		byOID:   make(map[uint32]*Routine),
		names:   make(map[string]int),
		byName:  make(map[string][]string),
		nextOID: FirstRoutineOID,
	}
	sh := &sharedState[routineStore]{live: st}
	sh.finish = func(_ *viewBuilder, view *routineStore, _ map[any]any, _ uint64) {
		view.byOID, view.names = map[uint32]*Routine{}, map[string]int{}
		view.reindex()
	}
	return &Routines{routineStore: st, sharedState: sh, mu: catalogLock{rw: &sh.rw, version: &sh.version}}
}

// shareOIDCounter makes the registry draw routine OIDs from alloc and report
// recovered ones to advance — the owning catalog's single OID counter.
func (rs *Routines) shareOIDCounter(alloc func() uint32, advance func(uint32)) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.allocOID = alloc
	rs.advanceOID = advance
}

// routineDBPrefix folds dbOid into a registry key, mirroring domainKey's
// "<dbOid>\x00" prefix convention (M0119-0004 DU-002 follow-up).
func routineDBPrefix(dbOid uint32) string {
	return strconv.FormatUint(uint64(dbOid), 10) + "\x00"
}

func routineKey(dbOid uint32, schema, name, signature string) string {
	return routineDBPrefix(dbOid) + schema + "." + name + signature
}

func nameKey(dbOid uint32, schema, name string) string {
	return routineDBPrefix(dbOid) + schema + "." + name
}

// Create registers a routine. With orReplace=false, returns
// ErrRoutineExists when a routine with the same signature is
// already registered. With orReplace=true, replaces the body /
// language / return type in-place (preserving the OID so any
// existing references stay valid).
func (rs *Routines) Create(r *Routine, orReplace bool) (*Routine, error) {
	return rs.create(r, func(*Routine) bool { return orReplace })
}

// CreateReplacing is Create with orReplace for a caller that has looked at the
// routine to replace: another one than oid is an error, and 0 stands for none.
func (rs *Routines) CreateReplacing(r *Routine, oid uint32) (*Routine, error) {
	return rs.create(r, func(old *Routine) bool { return old.OID == oid })
}

func (rs *Routines) create(r *Routine, replace func(old *Routine) bool) (*Routine, error) {
	if r == nil {
		return nil, fmt.Errorf("Routines.Create: nil routine")
	}
	if r.Name == "" {
		return nil, fmt.Errorf("Routines.Create: empty routine name")
	}
	schema := rs.schemaOf(parser.ObjectName{Schema: r.Schema})
	if schema == "" {
		schema = "public"
	}
	clone := *r
	clone.Schema = schema
	clone.InPGCatalog = schema == "pg_catalog"
	clone.Language = strings.ToLower(clone.Language)
	if clone.DBOid == 0 {
		clone.DBOid = rs.dbFor(nil)
	}
	signature := clone.Signature()
	k := routineKey(clone.DBOid, schema, clone.Name, signature)
	// Take a fresh OID from the shared counter before locking the registry
	// (see allocOID), but only when the signature is not registered yet: a
	// CREATE OR REPLACE keeps its OID and a duplicate CREATE fails, and
	// neither consumes one in PG. A concurrent CREATE of the same signature
	// can still win the race; the OID drawn here is then simply unused, as
	// an aborted CREATE's would be.
	var freshOID uint32
	for {
		rs.mu.RLock()
		_, exists := rs.byKey[k]
		alloc := rs.allocOID
		rs.mu.RUnlock()
		if !exists && alloc != nil && freshOID == 0 {
			freshOID = alloc()
		}
		rs.mu.Lock()
		if _, exists = rs.byKey[k]; exists || alloc == nil || freshOID != 0 {
			break
		}
		// The signature disappeared between the peek and the lock (a
		// concurrent DROP): draw an OID outside the lock and retry.
		rs.mu.Unlock()
	}
	defer rs.mu.Unlock()
	if existing, ok := rs.byKey[k]; ok {
		if !replace(existing) {
			return nil, fmt.Errorf("%w: %s%s", ErrRoutineExists, clone.QualifiedName(), signature)
		}
		// Cannot change a function to a procedure or vice versa, or change
		// a regular function to a window function (or vice versa).
		if existing.IsProcedure != clone.IsProcedure {
			return nil, fmt.Errorf("%w: %s", ErrRoutineKindChange, clone.QualifiedName())
		}
		if existing.IsWindow != clone.IsWindow {
			return nil, fmt.Errorf("%w: %s", ErrRoutineKindChange, clone.QualifiedName())
		}
		// CREATE OR REPLACE preserves the OID and the owner — upstream's
		// contract (ProcedureCreate keeps proowner when replacing).
		clone.OID = existing.OID
		clone.Owner = existing.Owner
		rs.put(k, &clone)
		return &clone, nil
	}
	if freshOID != 0 {
		clone.OID = freshOID
	} else {
		clone.OID = rs.nextOID
		rs.nextOID++
	}
	rs.put(k, &clone)
	nk := nameKey(clone.DBOid, schema, clone.Name)
	rs.byName[nk] = append(rs.byName[nk], k)
	return &clone, nil
}

// CreateDuringRecovery is the idempotent version of Create used by the
// WAL-replay driver (internal/initdb/function_ddl_recovery.go). Unlike
// Create it takes the OID from the WAL record (so the recovered registry
// matches what the pre-crash server assigned) and advances nextOID past it
// so subsequent allocations do not collide. Re-applying a record for a
// signature that already exists (idempotent replay, or a CREATE OR REPLACE
// record following its own earlier CREATE) just overwrites it in place
// without duplicating the byName index entry. Mirrors
// RegisterUserAggregateDuringRecovery. Returns the stored routine pointer
// (not r itself — Create's own clone-on-write contract) so the caller can
// populate dependency-tracking fields on the object actually in the
// registry. DU-002 restart-persistence follow-up (M0119-0004, loop #71
// ledger resume point).
func (rs *Routines) CreateDuringRecovery(r *Routine) *Routine {
	stored := rs.createDuringRecoveryLocked(r)
	// Keep the shared catalog counter past the recovered OID too, outside
	// the registry lock (see allocOID).
	rs.mu.RLock()
	advance := rs.advanceOID
	rs.mu.RUnlock()
	if advance != nil {
		advance(stored.OID)
	}
	return stored
}

func (rs *Routines) createDuringRecoveryLocked(r *Routine) *Routine {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	schema := r.Schema
	if schema == "" {
		schema = "public"
	}
	clone := *r
	clone.Schema = schema
	clone.Language = strings.ToLower(clone.Language)
	// The caller stamps the database whose pg_proc heap the row came from
	// (reloadUserRoutinesFromHeapForDB); an unstamped routine replays into
	// DefaultDBOid. M0146-0156: this used to force DefaultDBOid, so every
	// database's routines collapsed into the default one on restart.
	if clone.DBOid == 0 {
		clone.DBOid = DefaultDBOid
	}
	k := routineKey(clone.DBOid, schema, clone.Name, clone.Signature())
	if _, exists := rs.byKey[k]; !exists {
		nk := nameKey(clone.DBOid, schema, clone.Name)
		rs.byName[nk] = append(rs.byName[nk], k)
	}
	rs.put(k, &clone)
	if clone.OID >= rs.nextOID {
		rs.nextOID = clone.OID + 1
	}
	return &clone
}

// DropAllInDB removes every routine registered in dbOid's database, for
// DROP DATABASE (the database's pg_proc heap goes with its directory).
func (rs *Routines) DropAllInDB(dbOid uint32) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for k, r := range rs.byKey {
		if r.DBOid != dbOid {
			continue
		}
		rs.remove(k)
		delete(rs.heapTIDs, r.OID)
	}
	prefix := routineDBPrefix(dbOid)
	for nk := range rs.byName {
		if strings.HasPrefix(nk, prefix) {
			delete(rs.byName, nk)
		}
	}
}

// DropByOIDDuringRecovery is the idempotent counterpart to
// CreateDuringRecovery used for replaying a DROP FUNCTION/PROCEDURE record.
// A missing OID (already-dropped, or a not-yet-applicable ordering) is a
// silent no-op — recovery must not abort on it. DU-002 restart-persistence
// follow-up (M0119-0004, loop #71 ledger resume point).
func (rs *Routines) DropByOIDDuringRecovery(oid uint32) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for k, r := range rs.byKey {
		if r.OID != oid {
			continue
		}
		rs.remove(k)
		nk := nameKey(r.DBOid, r.Schema, r.Name)
		keys := rs.byName[nk]
		for i, kk := range keys {
			if kk == k {
				rs.byName[nk] = append(keys[:i], keys[i+1:]...)
				break
			}
		}
		if len(rs.byName[nk]) == 0 {
			delete(rs.byName, nk)
		}
		return
	}
}

// RenameByOIDDuringRecovery is the discard-result recovery counterpart to
// RenameRoutine used for replaying an ALTER FUNCTION ... RENAME TO record.
// A rename record can only be replayed after its routine's CREATE record
// (WAL is scanned in order), so a not-found OID is not expected in
// practice, but replay must not abort on it. DU-002 restart-persistence
// follow-up (M0119-0004, loop #71 ledger resume point).
func (rs *Routines) RenameByOIDDuringRecovery(oid uint32, newName string) {
	rs.mu.RLock()
	var r *Routine
	for _, cand := range rs.byKey {
		if cand.OID == oid {
			r = cand
			break
		}
	}
	rs.mu.RUnlock()
	if r != nil {
		_ = rs.RenameRoutine(r, newName)
	}
}

// SetFlagsByOIDDuringRecovery is the recovery counterpart used for
// replaying an ALTER FUNCTION/PROCEDURE/ROUTINE attribute-change record —
// the four mutable fields are overwritten unconditionally with the
// post-mutation snapshot the WAL record carries. A missing OID is a silent
// no-op, mirroring RenameByOIDDuringRecovery. DU-002 restart-persistence
// follow-up (M0119-0004, loop #71 ledger resume point).
func (rs *Routines) SetFlagsByOIDDuringRecovery(oid uint32, volatile string, securityDefiner, leakproof, strict bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, r := range rs.byKey {
		if r.OID == oid {
			r.Volatile = volatile
			r.SecurityDefiner = securityDefiner
			r.Leakproof = leakproof
			r.Strict = strict
			return
		}
	}
}

// Lookup returns the routine matching schema+name+argtypes, or
// false. Stage A uses exact type-name match — the upstream coercion
// rules arrive when the type system grows up.
// When schema is empty, searches all schemas.
// dbOid is a trailing variadic parameter (mirrors catalog.InMemory's
// resolveDBOid convention) so pre-existing callers that don't pass one keep
// resolving against DefaultDBOid unchanged. M0119-0004 DU-002 follow-up.
func (rs *Routines) Lookup(name parser.ObjectName, argTypes []Type, dbOid ...uint32) (*Routine, bool) {
	return rs.LookupWithArgModes(name, argTypes, nil, dbOid...)
}

// LookupWithArgModes is Lookup's twin for callers holding the parsed
// parameter modes (ALTER/DROP FUNCTION, COMMENT ON FUNCTION). Those
// statements resolve by the same identity-argument list PG's
// pg_get_function_identity_arguments emits, which still carries OUT
// parameters (ruleutils.c print_function_arguments only omits TABLE-mode
// args from identity output, not OUT) — so the lookup stub needs argModes
// populated for Routine.Signature() to correctly exclude them from the
// match, exactly like pg_proc.proargtypes does. Passing nil argModes
// reproduces Lookup's plain behavior (every arg treated as IN).
func (rs *Routines) LookupWithArgModes(name parser.ObjectName, argTypes []Type, argModes []string, dbOid ...uint32) (*Routine, bool) {
	stub := &Routine{Name: name.Name, ArgTypes: argTypes, ArgModes: argModes}
	sig := stub.Signature()
	db := rs.dbFor(dbOid)
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if schema := rs.schemaOf(name); schema != "" {
		r, ok := rs.byKey[routineKey(db, schema, name.Name, sig)]
		return r, ok
	}
	// No schema: search all schemas. Try public first for compatibility,
	// then others.
	if r, ok := rs.byKey[routineKey(db, "public", name.Name, sig)]; ok {
		return r, ok
	}
	for _, r := range rs.byKey {
		if r.DBOid == db && r.Name == name.Name && r.anywhere() && r.Signature() == sig {
			return r, true
		}
	}
	return nil, false
}

// LookupByName returns every overload of the given schema+name.
// When schema is empty, searches all schemas (search-path style).
// dbOid is a trailing variadic parameter, mirroring Lookup.
func (rs *Routines) LookupByName(name parser.ObjectName, dbOid ...uint32) []*Routine {
	db := rs.dbFor(dbOid)
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if IsStoredName(name.Schema) {
		oid, _ := StoredOID(name.Schema)
		if r := rs.byOID[oid]; r != nil && r.DBOid == db {
			return []*Routine{r}
		}
		return nil
	}
	if schema := rs.schemaOf(name); schema != "" {
		keys := rs.byName[nameKey(db, schema, name.Name)]
		out := make([]*Routine, 0, len(keys))
		for _, k := range keys {
			if r, ok := rs.byKey[k]; ok {
				out = append(out, r)
			}
		}
		return out
	}
	// No schema specified: collect matches from all schemas.
	var out []*Routine
	for _, r := range rs.byKey {
		if r.DBOid == db && r.Name == name.Name && r.anywhere() {
			out = append(out, r)
		}
	}
	return out
}

// Drop removes the routine with the given schema+name+argtypes.
// Returns ErrRoutineNotFound when the signature doesn't resolve;
// the caller maps that to the SQL-level IF EXISTS contract.
// When schema is empty, searches all schemas.
func (rs *Routines) Drop(name parser.ObjectName, argTypes []Type, dbOid ...uint32) error {
	stub := &Routine{Name: name.Name, ArgTypes: argTypes}
	signature := stub.Signature()
	schema := rs.schemaOf(name)
	db := rs.dbFor(dbOid)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// Resolve schema when not provided: try public first, then all schemas.
	if schema == "" {
		if _, ok := rs.byKey[routineKey(db, "public", name.Name, signature)]; ok {
			schema = "public"
		} else {
			for _, r := range rs.byKey {
				if r.DBOid == db && r.Name == name.Name && r.anywhere() && r.Signature() == signature {
					schema = r.Schema
					break
				}
			}
		}
		if schema == "" {
			return fmt.Errorf("%w: %s%s", ErrRoutineNotFound, name.Name, signature)
		}
	}
	k := routineKey(db, schema, name.Name, signature)
	if _, ok := rs.byKey[k]; !ok {
		return fmt.Errorf("%w: %s.%s%s", ErrRoutineNotFound, schema, name.Name, signature)
	}
	rs.remove(k)
	nk := nameKey(db, schema, name.Name)
	keys := rs.byName[nk]
	for i, kk := range keys {
		if kk == k {
			rs.byName[nk] = append(keys[:i], keys[i+1:]...)
			break
		}
	}
	if len(rs.byName[nk]) == 0 {
		delete(rs.byName, nk)
	}
	return nil
}

// DropByName removes a routine when only the bare name was
// supplied to DROP FUNCTION (no argument list). Returns
// ErrRoutineAmbiguous if more than one overload exists — the
// caller surfaces the upstream "function name is not unique"
// SQLSTATE 42725. When schema is empty, searches all schemas.
func (rs *Routines) DropByName(name parser.ObjectName, dbOid ...uint32) error {
	schema := rs.schemaOf(name)
	db := rs.dbFor(dbOid)
	prefix := routineDBPrefix(db)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// Resolve schema when not specified.
	if schema == "" {
		// Collect all matching keys across schemas within this database.
		var allKeys []string
		for nk, keys := range rs.byName {
			// nameKey = "<dbOid>\x00schema.name"; check dbOid prefix + name suffix
			if strings.HasPrefix(nk, prefix) && !strings.HasPrefix(nk, prefix+"pg_temp_") && strings.HasSuffix(nk, "."+name.Name) {
				allKeys = append(allKeys, keys...)
			}
		}
		switch len(allKeys) {
		case 0:
			return fmt.Errorf("%w: %s", ErrRoutineNotFound, name.Name)
		case 1:
			k := allKeys[0]
			r := rs.byKey[k]
			rs.remove(k)
			if r != nil {
				nk := nameKey(r.DBOid, r.Schema, name.Name)
				delete(rs.byName, nk)
			}
			return nil
		default:
			return fmt.Errorf("%w: %s", ErrRoutineAmbiguous, name.Name)
		}
	}
	keys := rs.byName[nameKey(db, schema, name.Name)]
	switch len(keys) {
	case 0:
		return fmt.Errorf("%w: %s.%s", ErrRoutineNotFound, schema, name.Name)
	case 1:
		k := keys[0]
		rs.remove(k)
		delete(rs.byName, nameKey(db, schema, name.Name))
		return nil
	default:
		return fmt.Errorf("%w: %s.%s has %d overloads", ErrRoutineAmbiguous, schema, name.Name, len(keys))
	}
}

// DropRoutine removes the specific routine r from the registry.
// It uses the routine's OID for exact matching to avoid any signature
// ambiguity (important for DROP PROCEDURE with OUT params).
func (rs *Routines) DropRoutine(r *Routine) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	schema := r.Schema
	if schema == "" {
		schema = "public"
	}
	sig := r.Signature()
	k := routineKey(r.DBOid, schema, r.Name, sig)
	if _, ok := rs.byKey[k]; !ok {
		return fmt.Errorf("%w: %s.%s%s", ErrRoutineNotFound, schema, r.Name, sig)
	}
	rs.remove(k)
	nk := nameKey(r.DBOid, schema, r.Name)
	keys := rs.byName[nk]
	for i, kk := range keys {
		if kk == k {
			rs.byName[nk] = append(keys[:i], keys[i+1:]...)
			break
		}
	}
	if len(rs.byName[nk]) == 0 {
		delete(rs.byName, nk)
	}
	return nil
}

// ResolveByName resolves the single routine matching a bare name (no argument
// list) WITHOUT removing it — the read-only twin of DropByName. Used by deferred
// DROP FUNCTION (M0118-0009 `stats`), which must identify the target routine at
// statement time but defer its registry removal to COMMIT. Returns the same
// error contract as DropByName: ErrRoutineNotFound / ErrRoutineAmbiguous. When
// schema is empty, searches all schemas.
func (rs *Routines) ResolveByName(name parser.ObjectName, dbOid ...uint32) (*Routine, error) {
	schema := rs.schemaOf(name)
	db := rs.dbFor(dbOid)
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if schema == "" {
		prefix := routineDBPrefix(db)
		var allKeys []string
		for nk, keys := range rs.byName {
			if strings.HasPrefix(nk, prefix) && !strings.HasPrefix(nk, prefix+"pg_temp_") && strings.HasSuffix(nk, "."+name.Name) {
				allKeys = append(allKeys, keys...)
			}
		}
		switch len(allKeys) {
		case 0:
			return nil, fmt.Errorf("%w: %s", ErrRoutineNotFound, name.Name)
		case 1:
			return rs.byKey[allKeys[0]], nil
		default:
			return nil, fmt.Errorf("%w: %s", ErrRoutineAmbiguous, name.Name)
		}
	}
	keys := rs.byName[nameKey(db, schema, name.Name)]
	switch len(keys) {
	case 0:
		return nil, fmt.Errorf("%w: %s.%s", ErrRoutineNotFound, schema, name.Name)
	case 1:
		return rs.byKey[keys[0]], nil
	default:
		return nil, fmt.Errorf("%w: %s.%s has %d overloads", ErrRoutineAmbiguous, schema, name.Name, len(keys))
	}
}

// ResolveBySig resolves the routine with the given schema+name+argtypes WITHOUT
// removing it — the read-only twin of Drop, used by deferred DROP FUNCTION
// (M0118-0009 `stats`). Returns ErrRoutineNotFound when the signature doesn't
// resolve. When schema is empty, searches public then all schemas.
func (rs *Routines) ResolveBySig(name parser.ObjectName, argTypes []Type, dbOid ...uint32) (*Routine, error) {
	return rs.ResolveBySigWithArgModes(name, argTypes, nil, dbOid...)
}

// ResolveBySigWithArgModes is ResolveBySig's twin for callers holding the
// parsed parameter modes — see LookupWithArgModes for why DROP FUNCTION's
// deferred/autocommit removal paths need this (DROP FUNCTION on a routine
// with OUT parameters, given the identity-argument list including OUT,
// per PG's LookupFuncWithArgs).
func (rs *Routines) ResolveBySigWithArgModes(name parser.ObjectName, argTypes []Type, argModes []string, dbOid ...uint32) (*Routine, error) {
	stub := &Routine{Name: name.Name, ArgTypes: argTypes, ArgModes: argModes}
	signature := stub.Signature()
	schema := rs.schemaOf(name)
	db := rs.dbFor(dbOid)
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	if schema == "" {
		if _, ok := rs.byKey[routineKey(db, "public", name.Name, signature)]; ok {
			schema = "public"
		} else {
			for _, r := range rs.byKey {
				if r.DBOid == db && r.Name == name.Name && r.anywhere() && r.Signature() == signature {
					schema = r.Schema
					break
				}
			}
		}
		if schema == "" {
			return nil, fmt.Errorf("%w: %s%s", ErrRoutineNotFound, name.Name, signature)
		}
	}
	r, ok := rs.byKey[routineKey(db, schema, name.Name, signature)]
	if !ok {
		return nil, fmt.Errorf("%w: %s.%s%s", ErrRoutineNotFound, schema, name.Name, signature)
	}
	return r, nil
}

// RoutinesReferencingTypes returns the routines of the database with an
// argument or a return type of one of these names. goopg has no pg_depend
// entry for them, so the name is all there is; the caller decides which of
// the routines mean the type it drops.
func (rs *Routines) RoutinesReferencingTypes(typeNames []string, dbOid ...uint32) []*Routine {
	want := make(map[string]bool, len(typeNames))
	for _, n := range typeNames {
		if n != "" {
			want[n] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	db := rs.dbFor(dbOid)
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	var out []*Routine
	for _, r := range rs.byKey {
		if r == nil || r.DBOid != db {
			continue
		}
		used := want[r.ReturnType.Name]
		for _, at := range r.ArgTypes {
			used = used || want[at.Name]
		}
		if used {
			out = append(out, r)
		}
	}
	return out
}

// List returns every registered routine in deterministic OID order.
// Used by `pg_catalog.pg_proc`'s virtual-row provider.
// LookupByOID returns the routine with the given OID, or nil if not found.
func (rs *Routines) LookupByOID(oid uint32) *Routine {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return rs.byOID[oid]
}

func (rs *routineStore) put(key string, r *Routine) {
	rs.remove(key)
	rs.byKey[key] = r
	rs.byOID[r.OID] = r
	rs.names[r.Name]++
}

func (rs *routineStore) remove(key string) {
	r := rs.byKey[key]
	if r == nil {
		return
	}
	if rs.byOID[r.OID] == r {
		delete(rs.byOID, r.OID)
	}
	name := r.Name
	if rs.names[name]--; rs.names[name] == 0 {
		delete(rs.names, name)
	}
	delete(rs.byKey, key)
}

// HasName reports whether some routine of any database has this name. It is the
// cheap answer for most calls, which are of built-in functions.
func (rs *Routines) HasName(name string) bool {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return len(rs.names) > 0 && rs.names[name] > 0
}

// ErrRoutineNameConflict is returned by RenameRoutine/SetSchema when a
// routine with the target name and the SAME argument signature already
// exists in the destination schema — mirrors PG's
// IsThereFunctionInNamespace() check (functioncmds.c), which
// ALTER FUNCTION/PROCEDURE/ROUTINE RENAME TO and SET SCHEMA both call
// before re-keying pg_proc. Callers translate this into SQLSTATE 42723
// ("function %s already exists in schema %q").
var ErrRoutineNameConflict = errors.New("routine name conflict")

// RenameRoutine changes the Name of a routine in the registry.
// Updates both byKey and byName indices. M0097-0022.
func (rs *Routines) RenameRoutine(r *Routine, newName string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	oldKey := routineKey(r.DBOid, r.Schema, r.Name, r.Signature())
	if _, ok := rs.byKey[oldKey]; !ok {
		return fmt.Errorf("routine %s.%s not found in registry", r.Schema, r.Name)
	}
	// Duplicate-name guard: PG rejects a rename that collides with an
	// existing routine of the same signature in the same schema
	// (IsThereFunctionInNamespace) instead of silently displacing it.
	if _, ok := rs.byKey[routineKey(r.DBOid, r.Schema, newName, r.Signature())]; ok {
		return ErrRoutineNameConflict
	}
	oldNK := nameKey(r.DBOid, r.Schema, r.Name)
	// Remove old key from byKey and byName.
	rs.remove(oldKey)
	oldList := rs.byName[oldNK]
	for i, k := range oldList {
		if k == oldKey {
			rs.byName[oldNK] = append(oldList[:i], oldList[i+1:]...)
			break
		}
	}
	if len(rs.byName[oldNK]) == 0 {
		delete(rs.byName, oldNK)
	}
	// Update the routine name.
	r.Name = newName
	newKey := routineKey(r.DBOid, r.Schema, r.Name, r.Signature())
	newNK := nameKey(r.DBOid, r.Schema, newName)
	// Insert under new key and name.
	rs.put(newKey, r)
	rs.byName[newNK] = append(rs.byName[newNK], newKey)
	return nil
}

// Retype changes the types in a routine's signature, after ALTER TYPE RENAME,
// the schemas of the parameters' types and the parameters' defaults.
func (rs *Routines) Retype(r *Routine, args []Type, schemas, defaults []string, result Type) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	oldKey := routineKey(r.DBOid, r.Schema, r.Name, r.Signature())
	r.ArgTypes, r.ArgTypeSchemas, r.ArgDefaults, r.ReturnType = args, schemas, defaults, result
	newKey := routineKey(r.DBOid, r.Schema, r.Name, r.Signature())
	if newKey == oldKey || rs.byKey[oldKey] != r {
		return
	}
	delete(rs.byKey, oldKey)
	rs.byKey[newKey] = r
	keys := rs.byName[nameKey(r.DBOid, r.Schema, r.Name)]
	if i := slices.Index(keys, oldKey); i >= 0 {
		keys[i] = newKey
	}
}

// SetTexts changes the defaults of the parameters and the body of a routine.
func (rs *Routines) SetTexts(r *Routine, defaults []string, body string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	r.ArgDefaults, r.Body = defaults, body
}

// SetSchema changes the Schema of a routine (ALTER FUNCTION/PROCEDURE/
// ROUTINE ... SET SCHEMA). Schema is part of both indices' keys, so this
// re-keys byKey/byName exactly like RenameRoutine, just on Schema instead of
// Name. M0097-0150.
func (rs *Routines) SetSchema(r *Routine, newSchema string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	oldKey := routineKey(r.DBOid, r.Schema, r.Name, r.Signature())
	if _, ok := rs.byKey[oldKey]; !ok {
		return fmt.Errorf("routine %s.%s not found in registry", r.Schema, r.Name)
	}
	// Same duplicate-name guard as RenameRoutine, checked against the
	// destination schema instead of the destination name.
	if conflictKey := routineKey(r.DBOid, newSchema, r.Name, r.Signature()); conflictKey != oldKey {
		if existing, ok := rs.byKey[conflictKey]; ok && existing != r {
			return ErrRoutineNameConflict
		}
	}
	oldNK := nameKey(r.DBOid, r.Schema, r.Name)
	rs.remove(oldKey)
	oldList := rs.byName[oldNK]
	for i, k := range oldList {
		if k == oldKey {
			rs.byName[oldNK] = append(oldList[:i], oldList[i+1:]...)
			break
		}
	}
	if len(rs.byName[oldNK]) == 0 {
		delete(rs.byName, oldNK)
	}
	r.Schema = newSchema
	newKey := routineKey(r.DBOid, r.Schema, r.Name, r.Signature())
	newNK := nameKey(r.DBOid, r.Schema, r.Name)
	rs.put(newKey, r)
	rs.byName[newNK] = append(rs.byName[newNK], newKey)
	return nil
}

// SetSchemaByOIDDuringRecovery is the recovery counterpart to SetSchema used
// for replaying an ALTER FUNCTION ... SET SCHEMA record. Mirrors
// RenameByOIDDuringRecovery: a missing OID is a silent no-op. M0097-0150.
func (rs *Routines) SetSchemaByOIDDuringRecovery(oid uint32, newSchema string) {
	rs.mu.RLock()
	var r *Routine
	for _, cand := range rs.byKey {
		if cand.OID == oid {
			r = cand
			break
		}
	}
	rs.mu.RUnlock()
	if r != nil {
		_ = rs.SetSchema(r, newSchema)
	}
}

// SetOwnerByOIDDuringRecovery is the recovery counterpart used for replaying
// an ALTER FUNCTION/PROCEDURE/ROUTINE ... OWNER TO record. Owner is not part
// of either index key, so this is a direct field write. Mirrors
// SetFlagsByOIDDuringRecovery. M0097-0150.
func (rs *Routines) SetOwnerByOIDDuringRecovery(oid, ownerOID uint32) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, r := range rs.byKey {
		if r.OID == oid {
			r.Owner = ownerOID
			return
		}
	}
}

// routineConfigName extracts the GUC name from a "name=value" pg_proc.
// proconfig-shaped entry, mirroring catalog.go's dbRoleSettingConfigName for
// the analogous pg_db_role_setting.setconfig entries.
func routineConfigName(entry string) string {
	if eq := strings.IndexByte(entry, '='); eq >= 0 {
		return entry[:eq]
	}
	return ""
}

// ApplyFunctionConfigOps applies a sequence of CREATE/ALTER FUNCTION SET/
// RESET clauses (in statement order, as parsed by parser.
// parseFunctionConfigSetClause/parseFunctionConfigResetClause) to cfg,
// returning the updated array. A SET upserts (replaces an existing
// same-name entry case-insensitively, else appends); RESET removes the
// named entry if present; RESET ALL clears everything. Used both to build a
// fresh routine's initial Config (execCreateFunction — cfg starts nil) and
// to mutate an already-registered routine's Config in place
// (execAlterFunction passes r.Config directly; Routine field mutation here
// is unsynchronized, matching every other ALTER FUNCTION attribute write in
// that function, e.g. `r.Volatile = *s.Volatile`). DU-002 proconfig
// follow-up to M0097-0150.
func ApplyFunctionConfigOps(cfg []string, ops []parser.FunctionConfigOp) []string {
	for _, op := range ops {
		switch {
		case op.ResetAll:
			cfg = nil
		case op.Reset:
			for i, e := range cfg {
				if strings.EqualFold(routineConfigName(e), op.Name) {
					cfg = append(cfg[:i], cfg[i+1:]...)
					break
				}
			}
		default:
			entry := op.Name + "=" + op.Value
			found := false
			for i, e := range cfg {
				if strings.EqualFold(routineConfigName(e), op.Name) {
					cfg[i] = entry
					found = true
					break
				}
			}
			if !found {
				cfg = append(cfg, entry)
			}
		}
	}
	return cfg
}

// ReplaceConfigByOIDDuringRecovery overwrites oid's entire Config array with
// cfg (a full post-mutation snapshot, not a diff — mirrors
// SetFlagsByOIDDuringRecovery's whole-state-replay shape) during WAL replay
// of a RecordKindAlterFunctionConfig record. A missing OID is a silent no-op,
// matching every other *ByOIDDuringRecovery method in this file.
func (rs *Routines) ReplaceConfigByOIDDuringRecovery(oid uint32, cfg []string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, r := range rs.byKey {
		if r.OID == oid {
			r.Config = append([]string(nil), cfg...)
			return
		}
	}
}

func (rs *Routines) List() []*Routine {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	out := make([]*Routine, 0, len(rs.byKey))
	for _, r := range rs.byKey {
		out = append(out, r)
	}
	// Sort by OID — assignment is monotonic so this matches
	// creation order, which the virtual view's tests rely on.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].OID > out[j].OID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// ListInDB is List for the routines of one database. What looks for routines by
// the names they use must not find those of another one.
func (rs *Routines) ListInDB(dbOid uint32) []*Routine {
	db := NamespaceDBOid(dbOid)
	return slices.DeleteFunc(rs.List(), func(r *Routine) bool { return NamespaceDBOid(r.DBOid) != db })
}

// normalizeDropType normalizes type aliases to canonical names for DROP matching.
func normalizeDropType(t string) string {
	switch t {
	case "int", "integer":
		return "int4"
	case "bigint":
		return "int8"
	case "smallint":
		return "int2"
	case "bool":
		return "boolean"
	case "float", "float8", "double precision":
		return "float8"
	case "float4", "real":
		return "float4"
	}
	return t
}

// LookupDropCandidates returns routines matching a DROP arg list using
// full-arg-list matching (including OUT params). If args[i].ModeExplicit is
// false, any param mode at position i matches. If ModeExplicit is true,
// only matching modes are accepted.
func (rs *Routines) LookupDropCandidates(name parser.ObjectName, args []parser.FunctionArg, dbOid ...uint32) []*Routine {
	db := rs.dbFor(dbOid)
	dropTypes := make([]string, len(args))
	for i, a := range args {
		dropTypes[i] = normalizeDropType(a.Type.Name)
	}

	modeChar := func(a parser.FunctionArg) string {
		switch a.Mode {
		case parser.FuncArgOut:
			return "o"
		case parser.FuncArgInout:
			return "b"
		case parser.FuncArgVariadic:
			return "v"
		default:
			return "i"
		}
	}

	rs.mu.RLock()
	defer rs.mu.RUnlock()

	schema := rs.schemaOf(name)
	var cands []*Routine
	for _, r := range rs.byKey {
		if r.DBOid != db {
			continue
		}
		// Name must match
		if r.Name != name.Name {
			continue
		}
		if schema != "" && r.Schema != schema || schema == "" && !r.anywhere() {
			continue
		}
		// Full arg count must match (including OUT params)
		if len(r.ArgTypes) != len(args) {
			continue
		}
		matched := true
		for i, dropArg := range args {
			// Type must match
			rType := normalizeDropType(r.ArgTypes[i].Name)
			if rType != dropTypes[i] {
				matched = false
				break
			}
			// Mode match: only filter if explicitly specified
			if dropArg.ModeExplicit {
				rMode := "i"
				if i < len(r.ArgModes) && r.ArgModes[i] != "" {
					rMode = r.ArgModes[i]
				}
				if rMode != modeChar(dropArg) {
					matched = false
					break
				}
			}
		}
		if matched {
			cands = append(cands, r)
		}
	}
	return cands
}

// CompositeColumns lists the fields of a composite type: CREATE TYPE ... AS (...),
// or the row type of a table or view. A domain has those of its base type.
func CompositeColumns(cat Catalog, typ Type) ([]Column, bool) {
	if cols, ok := OwnCompositeColumns(cat, typ); ok || cat == nil || typ.IsArray || typ.Name == "" {
		return cols, ok
	}
	im := BaseInMemory(cat)
	if im == nil {
		return nil, false
	}
	if _, ok := BuiltinTypeOIDByFormatName(typ.Name); ok {
		return nil, false
	}
	if d, ok := im.LookupDomain(typ.Name); ok && !d.Base.IsArray && d.Base.Name != typ.Name {
		return CompositeColumns(cat, d.Base)
	}
	return nil, false
}

// OwnCompositeColumns is CompositeColumns for a composite type itself, not for a domain.
func OwnCompositeColumns(cat Catalog, typ Type) ([]Column, bool) {
	if cat == nil || typ.IsArray || typ.Name == "" {
		return nil, false
	}
	if typ.RowTypeOID != 0 {
		if im := BaseInMemory(cat); im != nil {
			if tbl, _, ok := im.LookupTableByRowTypeOID(typ.RowTypeOID); ok {
				return tbl.Columns, true
			}
		}
	}
	name := typ.Name
	if fs := cat.LookupCompositeTypeFields(name); len(fs) > 0 {
		cols := make([]Column, len(fs))
		for i, f := range fs {
			cols[i] = Column{Name: f.Name, Type: compositeColumnType(cat, f.ColType), Ordinal: i}
		}
		return cols, true
	}
	rel := parser.ObjectName{Name: name}
	if schema, bare, ok := strings.Cut(typ.Name, "."); ok {
		rel = parser.ObjectName{Schema: schema, Name: bare}
	}
	if tbl, ok := cat.LookupTable(rel); ok && tbl != nil {
		return tbl.Columns, true
	}
	if rel.Schema != "" { // the registry of CREATE TYPE has names without a schema
		if fs := cat.LookupCompositeTypeFields(rel.Name); len(fs) > 0 {
			return OwnCompositeColumns(cat, Type{Name: rel.Name})
		}
	}
	return nil, false
}

// compositeColumnType is CompositeFieldType with the schema of a domain and the row
// type of a table, since two schemas can have one of the same name.
func compositeColumnType(cat Catalog, colType string) Type {
	t := CompositeFieldType(colType)
	name, _, _ := strings.Cut(colType, "[")
	name, _, _ = strings.Cut(name, "(")
	if !strings.Contains(name, ".") {
		return t
	}
	name = strings.ReplaceAll(strings.TrimSpace(name), " . ", ".")
	if im := BaseInMemory(cat); im != nil {
		if d, ok := im.LookupDomain(name, DatabaseOf(cat)); ok {
			t.Name = im.DomainReference(d)
			return t
		}
		schema, rel, _ := strings.Cut(name, ".")
		if im.UserTypeOID(t.Name, DatabaseOf(cat)) != 0 {
			return t
		}
		if tbl, ok := cat.LookupTable(parser.ObjectName{Schema: schema, Name: rel}, DatabaseOf(cat)); ok {
			t.RowTypeOID = tbl.RowTypeOID
		}
	}
	return t
}

// DatabaseOf is the database of the session of cat.
func DatabaseOf(cat Catalog) uint32 {
	for cat != nil {
		if sp, ok := cat.(*SearchPathCatalog); ok {
			return NamespaceDBOid(sp.DBOid)
		}
		u, ok := cat.(interface{ Unwrap() Catalog })
		if !ok {
			break
		}
		cat = u.Unwrap()
	}
	return DefaultDBOid
}

// DomainBase is the type under t if t is a domain, else t.
func DomainBase(cat Catalog, t Type) Type {
	if im := BaseInMemory(cat); im != nil && !t.IsArray {
		if base, ok := im.DomainBaseType(t.Name, DatabaseOf(cat)); ok {
			return base
		}
	}
	return t
}

// CompositeFieldType converts a CompositeField.ColType string (parser tokens
// joined by spaces: "integer", "numeric ( 10 , 2 )", "text [ ]") into a
// catalog type: the base name, single-spaced, plus the modifiers and the array flag.
func CompositeFieldType(colType string) Type {
	s := strings.TrimSpace(colType)
	isArray := false
	if i := strings.IndexByte(s, '['); i >= 0 {
		isArray = true
		s = s[:i]
	}
	var args []int64
	if i := strings.IndexByte(s, '('); i >= 0 {
		mods, _, _ := strings.Cut(s[i+1:], ")")
		for _, m := range strings.Split(mods, ",") {
			if n, err := strconv.ParseInt(strings.TrimSpace(m), 10, 64); err == nil {
				args = append(args, n)
			}
		}
		s = s[:i]
	}
	// A schema-qualified field type ("public . tst_comp_basic_t", as the
	// parser joins the tokens) names the type by its bare name for the
	// lookups below — the sibling of the executor's
	// compositeFieldBaseTypeName. Without it `((a).a).a` on a nested
	// composite field was 42809 "… which is not a composite type"
	// (subscription/t/002_types.pl, M0149-0046j).
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		_, s = sqlkeywords.QualifyTypeName(strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+1:]))
	}
	return Type{Name: strings.Join(strings.Fields(s), " "), Args: args, IsArray: isArray}
}

// routineRow is the columns of the composite type that r returns, nil if it returns
// none. out are its output parameters.
func routineRow(cat Catalog, r *Routine, out []Column) []Column {
	t := r.ReturnType
	if len(out) > 1 {
		return nil
	} else if len(out) == 1 {
		t = out[0].Type
	}
	return RowTypeColumns(cat, t)
}

// RowTypeColumns is CompositeColumns for a type that may be a built-in one, of which
// a table can have the name.
func RowTypeColumns(cat Catalog, t Type) []Column {
	// TypeNameToOID gives text for a name it does not know.
	if name := t.Name; name == "" || name == "text" || name == "record" || TypeNameToOID(name) != OIDText {
		return nil
	}
	comp, _ := CompositeColumns(cat, t)
	return comp
}

// RoutineReturnsRow reports that a value of r is a row, whose fields are the columns
// of RoutineResultColumns, also if there is only one.
func RoutineReturnsRow(cat Catalog, r *Routine) bool {
	var out []Column
	for i, mode := range r.ArgModes {
		if (mode == "o" || mode == "b") && i < len(r.ArgTypes) {
			out = append(out, Column{Type: r.ArgTypes[i]})
		}
	}
	return len(out) > 1 || len(routineRow(cat, r, out)) > 0
}

// RoutineResultColumns lists the columns a FROM-clause call of r produces —
// get_expr_result_type / get_func_result_type (funcapi.c) as
// transformRangeFunction (parse_clause.c) uses them: one column per output
// parameter (OUT, INOUT, RETURNS TABLE column; an unnamed one is columnN),
// else the composite return type's columns, else one column of the return
// type named alias. colAliases rename positionally. The planner's
// FROM-function binding and the parse analyzer's scope both use it, so the
// two agree on the names a query may reference (M0146-0165).
//
// An output parameter that is alone and has a composite type is the result itself,
// so its columns are the function's.
func RoutineResultColumns(cat Catalog, r *Routine, alias string, colAliases []string) []Column {
	// If the routine has OUT parameters, expand them as separate columns
	// (matches PostgreSQL's treatment of SETOF record functions with named
	// OUT params).
	var outCols []Column
	for i, mode := range r.ArgModes {
		if mode == "o" || mode == "b" {
			name := ""
			if i < len(r.ArgNames) {
				name = r.ArgNames[i]
			}
			if name == "" {
				name = fmt.Sprintf("column%d", len(outCols)+1)
			}
			typ := Type{Name: "text"}
			if i < len(r.ArgTypes) {
				typ = r.ArgTypes[i]
			}
			outCols = append(outCols, Column{Name: name, Type: typ, Ordinal: len(outCols)})
		}
	}
	if comp := routineRow(cat, r, outCols); comp != nil {
		outCols = slices.Clone(comp)
		for i := range outCols {
			outCols[i].Ordinal = i
		}
	}
	if len(outCols) > 0 {
		for i := range outCols {
			if i < len(colAliases) {
				outCols[i].Name = colAliases[i]
			}
		}
		return outCols
	}
	retTypeName := r.ReturnType.Name
	if retTypeName == "" {
		retTypeName = "text"
	}
	colName := alias
	if len(colAliases) > 0 {
		colName = colAliases[0]
	}
	return []Column{{Name: colName, Type: Type{Name: retTypeName}, Ordinal: 0}}
}

// WithInputCollation is r for a call with an input collation.
func (r *Routine) WithInputCollation(name string) *Routine {
	if r == nil || r.InputCollation == name {
		return r
	}
	cp := *r
	cp.InputCollation = name
	return &cp
}
