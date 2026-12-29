package catalog

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
)

// Publication is one CREATE PUBLICATION's catalog row. Mirrors
// the upstream pg_publication shape closely enough that operators
// who already know `\dRp` can read the goopg view without
// surprises. See
// docs/design/0008-0003-publication-subscription-ddl.md.
type Publication struct {
	Name string
	OID  uint32
	// Owner is the owning role's OID (pg_publication.pubowner). Real
	// pg_dump's getPublications() (pg_dump.c) always selects this column
	// and calls getRoleName() on it, which pg_fatal()s with "role with
	// OID %u does not exist" if the OID doesn't resolve — so an unset
	// (zero) Owner isn't a cosmetic gap, it makes pg_dump abort outright
	// on any database containing a publication. CreatePublication defaults
	// this to the bootstrap superuser OID (10); CreatePublicationAsOwner
	// (called from the executor with the connection's currently-effective
	// role, DU-002 slice 424) lets a session running under `SET ROLE`/`SET
	// SESSION AUTHORIZATION` own the publication it creates, mirroring
	// PostgreSQL's `GetUserId()`-as-owner convention (`CreatePublication`,
	// publicationcmds.c). DU-002 slice 422.
	Owner         uint32
	AllTables     bool
	PublishInsert bool
	PublishUpdate bool
	PublishDelete bool
	// PublishTruncate is pg_publication.pubtruncate (publish = 'truncate'):
	// pgoutput_truncate sends a TRUNCATE only for a relation one of whose
	// publications carries it.
	PublishTruncate bool
	// PublishGeneratedColumns is pg_publication.pubgencols: 'n' (none, the
	// default; also 0) or 's' (stored — STORED generated columns are
	// published; virtual ones never are).
	PublishGeneratedColumns byte
	// PublishViaRoot is pg_publication.pubviaroot
	// (publish_via_partition_root): a partition's changes are published as
	// its partitioned ancestor's, and the table lists name the partitioned
	// table instead of its leaves. M0149-0057d.
	PublishViaRoot bool
	// Tables are qualified table names ("schema.name") the
	// publication is restricted to. Ignored when AllTables is
	// true. Insertion order is preserved so views render rows
	// in the order an operator added them.
	Tables []string
	// Columns maps a member table's qualified name to its publication
	// column list (pg_publication_rel.prattrs) in table-column order; a
	// table absent from the map publishes every column. The map is
	// replaced, never mutated, so shallow copies may share it.
	Columns map[string][]string
	// RowFilters maps a member table's qualified name to its row filter
	// (pg_publication_rel.prqual), held as the deparsed SQL expression
	// pg_get_expr returns; a table absent from the map has no filter. The
	// map is replaced, never mutated, so shallow copies may share it.
	// M0149-0059c.
	RowFilters map[string]string
	// Schemas are the publication's FOR TABLES IN SCHEMA members
	// (pg_publication_namespace.pnnspid), as schema names in the order
	// they were added. Every table currently in one of them is published
	// — a table created in the schema later joins, one moved out by ALTER
	// TABLE ... SET SCHEMA leaves (GetSchemaPublicationRelations). The
	// slice is replaced, never mutated, so shallow copies may share it.
	Schemas []string
	// TableRowOIDs and SchemaRowOIDs are the pg_publication_rel and
	// pg_publication_namespace row OIDs of the members, by table and schema
	// name; pg_dump tells the rows apart by them. The maps are replaced,
	// never mutated. M0149-0115.
	TableRowOIDs  map[string]uint32
	SchemaRowOIDs map[string]uint32
	// DBOid is the real physical database oid this publication was CREATE
	// PUBLICATION'd under (mirrors Subscription.DBOid + UserTSConfig.DBOid).
	// Two distinct databases may each create a same-named publication without
	// colliding (the DU-002 pg_dump round-trip restores a dump's publications
	// into a fresh database whose registry must not clash with the source
	// database's). Defaults to DefaultDBOid for every call site that does not
	// pass an explicit dbOid (resolveDBOid's convention), keeping the pre-DU-002
	// single-DB behaviour. M0119-0004 (DU-002 per-DB publication scoping).
	DBOid uint32
}

// Subscription is one CREATE SUBSCRIPTION's catalog row.
type Subscription struct {
	Name     string
	OID      uint32
	Conninfo string
	// Owner is the owning role's OID (pg_subscription.subowner). Real
	// pg_dump's getSubscriptions() (pg_dump.c) always selects this column
	// and calls getRoleName() on it — same pg_fatal()-on-unresolved-OID
	// hazard pg_publication.pubowner had (DU-002 slice 422). CreateSubscription
	// defaults this to the bootstrap superuser OID (10);
	// CreateSubscriptionAsOwner (called from the executor with the
	// connection's currently-effective role, DU-002 slice 424) mirrors
	// Publication.Owner's same real-ownership convention.
	Owner        uint32
	Publications []string
	Enabled      bool
	// RunAsOwner is pg_subscription.subrunasowner (WITH (run_as_owner =
	// true)): the apply worker acts as the subscription owner instead of
	// switching to each table's owner. M0149-0058a.
	RunAsOwner bool
	// PasswordNotRequired is NOT pg_subscription.subpasswordrequired (WITH
	// (password_required = false)), so the zero value is PG's default. Only a
	// superuser may create or change such a subscription. M0149-0116.
	PasswordNotRequired bool
	// DisableOnErr is pg_subscription.subdisableonerr (WITH
	// (disable_on_error = true)): an error in the subscription's apply or
	// table sync worker disables the subscription
	// (DisableSubscriptionAndExit) instead of retrying it. M0149-0071a.
	DisableOnErr bool
	// SkipLSN is pg_subscription.subskiplsn (ALTER SUBSCRIPTION ... SKIP
	// (lsn = ...)): the finish LSN of the remote transaction the apply
	// worker skips; 0 is InvalidXLogRecPtr (no skip). M0149-0071b.
	SkipLSN uint64
	// Binary is pg_subscription.subbinary (WITH (binary = true)): table
	// sync copies in binary format and the apply worker asks pgoutput for
	// binary tuple columns.
	Binary bool
	// Origin is pg_subscription.suborigin: "none" (WITH (origin = none)
	// — ask the publisher only for changes with no replication origin) or
	// "" for the default "any". M0149-0062a.
	Origin string
	// Streaming is pg_subscription.substream: "f" (off), "t" (on) or "p"
	// (parallel, CREATE SUBSCRIPTION's default); "" reads as "f" (a
	// subscription restored from a heap row written before the field
	// existed). M0149-0063b.
	Streaming string
	// SyncCommit is pg_subscription.subsynccommit: the WITH (synchronous_commit
	// = ...) value as given, "off" by default (subscriptioncmds.c
	// CreateSubscription); "" reads as "off" (a subscription restored from a
	// heap row written before the field existed).
	SyncCommit string
	// TwoPhaseState is pg_subscription.subtwophasestate: "d" (disabled),
	// "p" (pending: two_phase requested, enabled once every table is
	// synced) or "e" (enabled). Empty reads as "d". M0149-0068b.
	TwoPhaseState string
	// SlotName is pg_subscription.subslotname: "" is NULL, i.e.
	// slot_name = NONE (no publisher-side slot — DROP SUBSCRIPTION then
	// skips ReplicationSlotDropAtPubNode). The subscription-name default
	// for an unspecified slot_name is applied by the executor
	// (DefineSubscription), not stored here.
	SlotName string
	// DBOid is the database this subscription's apply worker resolves
	// local relations against — the connection's real dbOid at CREATE
	// SUBSCRIPTION time (catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)),
	// same convention as catalog.Table.DBOid/catalog.Index.DBOid
	// (M0122-0007 4d-ii-part-2b item 2). Zero (the pre-item-1 default)
	// resolves to DefaultDBOid via NamespaceDBOid, matching legacy
	// single-database behavior. The apply launcher reads it to seed a
	// catalog.SearchPathCatalog for ApplyWorker.cat so its un-dbOid-
	// threaded LookupTable/IndexesOnTable calls resolve the subscribing
	// database's own tables instead of always DefaultDBOid's.
	DBOid uint32
}

// SubscriptionRel is one tablesync row: a (subscription, relation)
// pair plus its current sync state. Mirrors upstream
// pg_subscription_rel's `srsubid` / `srrelid` / `srsubstate` /
// `srsublsn` columns. State values follow upstream's letter codes:
//
//	'i' — initial (waiting for sync to start)
//	'd' — data is being copied
//	's' — synchronized (sync done, catching up to streaming)
//	'r' — ready (joined the streaming apply path)
//
// Mirrors upstream's `SUBREL_STATE_*` constants in
// postgres/src/include/catalog/pg_subscription_rel.h. See
// docs/design/0008-0004-apply-worker-and-tablesync.md.
type SubscriptionRel struct {
	SubID  uint32
	RelOID uint32
	State  string
	LSN    uint64
}

// Tablesync state letters matching upstream's
// `SUBREL_STATE_INIT` / `_DATASYNC` / `_SYNCDONE` / `_READY`.
const (
	SubRelStateInit     = "i"
	SubRelStateDataCopy = "d"
	SubRelStateSyncDone = "s"
	SubRelStateReady    = "r"
)

// Tablesync errors surfaced by the state-machine API.
var (
	ErrSubscriptionRelExists       = errors.New("subscription_rel already exists")
	ErrSubscriptionRelNotFound     = errors.New("subscription_rel does not exist")
	ErrInvalidSubRelState          = errors.New("invalid subscription_rel state")
	ErrInvalidSubRelStateTransition = errors.New("invalid subscription_rel state transition")
)

// Errors surfaced by PubSub mutators.
var (
	ErrPublicationExists    = errors.New("publication already exists")
	ErrPublicationNotFound  = errors.New("publication does not exist")
	ErrSubscriptionExists   = errors.New("subscription already exists")
	ErrSubscriptionNotFound = errors.New("subscription does not exist")
)

// PubSub is the in-memory registry for publications and
// subscriptions. Single-process; mutations and reads are
// serialised by an internal RWMutex. Construct one per goopg
// runtime via NewPubSub. A handle from WithUndo records how to reverse its
// changes, as InMemory.WithUndo.
type PubSub struct {
	*pubSubState // the live state, or what viewer sees of it
	*pubSubCommon
	mu     catalogLock
	viewer string // see InMemory.viewer
}

// pubSubCommon is what every handle shares.
type pubSubCommon struct {
	sharedState[pubSubState]

	// pubGen counts publication changes (create, drop, rename, table list,
	// options, owner). A logical walsender re-resolves its
	// publication_names when it moves, as pgoutput's
	// publication_invalidation_cb does. M0149-0043b.
	pubGen atomic.Uint64
	// pubHistory has the replaced states of the publications, oldest first
	// (pubhistory.go).
	pubHistory []PublicationVersion
	histSource func(pubs map[string]*Publication) (v PublicationVersion, oldest uint64, keep, ok bool)

	// subRelHook journals pg_subscription_rel changes (M0149-0061m): it
	// is called — outside the registry lock — after every row is added,
	// advanced or removed (sr.RelOID == 0 with deleted: every row of the
	// subscription). nil (tests, recovery) journals nothing.
	subRelHook func(sub Subscription, sr SubscriptionRel, deleted bool)
}

// pubSubState is the content of the registry.
type pubSubState struct {
	publications  map[string]*Publication
	subscriptions map[string]*Subscription

	// subRels is the tablesync state-machine store, keyed like
	// pg_subscription_rel: subscription OID (srsubid) → RelOID →
	// SubscriptionRel. The OID survives ALTER SUBSCRIPTION ... RENAME TO,
	// so a running worker or table sync keeps finding its rows: the apply
	// worker skips changes of a table it finds no row for, so losing them
	// would lose data. M0149-0080e.
	subRels map[uint32]map[uint32]*SubscriptionRel

	// nextOID is local to the registry. PubSub OIDs share the
	// same numeric space upstream uses (anything ≥ FirstUserOID),
	// but they don't collide with user-table OIDs because the
	// catalog and the registry allocate independently — no
	// goopg surface joins their OID columns yet, and the M0008
	// DoD cares about names, not exact OIDs.
	nextOID uint32
}

// NewPubSub constructs an empty registry.
func NewPubSub() *PubSub {
	st := &pubSubState{
		publications:  map[string]*Publication{},
		subscriptions: map[string]*Subscription{},
		subRels:       map[uint32]map[uint32]*SubscriptionRel{},
		nextOID:       FirstUserOID,
	}
	cm := &pubSubCommon{}
	cm.live = st
	return &PubSub{pubSubState: st, pubSubCommon: cm, mu: catalogLock{rw: &cm.rw, version: &cm.version}}
}

// ForSession returns a handle that does not see the changes of transactions in
// progress other than those of the session (uncommitted.go).
func (p *PubSub) ForSession(viewer string) *PubSub {
	if p == nil || viewer == "" {
		return p
	}
	v := &PubSub{pubSubState: p.live, pubSubCommon: p.pubSubCommon, viewer: viewer}
	v.mu = catalogLock{rw: &p.rw, version: &p.version, reader: p.reads(&v.pubSubState, viewer)}
	return v
}

// Uncommitted is InMemory.Uncommitted; the conflicts are reported by im.
func (p *PubSub) Uncommitted(im *InMemory) {
	if p.mu.record != nil && im.atEnd != nil {
		p.mu.writer = &changeHider[pubSubState]{&p.sharedState, im.viewer, im.atEnd, &im.touched.conflict}
	}
}

// ShowUndone is InMemory.ShowUndone.
func (p *PubSub) ShowUndone() { p.showUndone(p.viewer) }

// WithUndo returns a handle on the same registry whose changes are handed to
// record as undo functions.
func (p *PubSub) WithUndo(record func(undo func())) *PubSub {
	v := &PubSub{pubSubState: p.live, pubSubCommon: p.pubSubCommon, viewer: p.viewer}
	v.mu = catalogLock{
		rw: &p.rw, version: &p.version, reader: p.reads(&v.pubSubState, p.viewer),
		captures: func() []undoCapture {
			return []undoCapture{captureObjects(&p.live.publications), captureObjects(&p.live.subscriptions), captureValues(&p.live.subRels)}
		},
		record: func(undo func()) {
			record(func() {
				v.rw.Lock()
				v.keepPublicationVersion()
				v.rw.Unlock()
				undo()
				v.pubGen.Add(1)
			})
		},
	}
	return v
}

// pubMapKey returns the compound map key for a (dbOid, name) pair.
// The public-facing API uses variadic dbOid with resolveDBOid for backward
// compatibility, but internally the map key must be compound to support
// same-named publications under different databases. M0119-0004.
func pubMapKey(dbOid uint32, name string) string {
	return fmt.Sprintf("%d.%s", dbOid, strings.ToLower(name))
}

// subMapKey returns the compound map key for a (dbOid, subName) pair.
// Mirrors pubMapKey — same-named subscriptions in different databases must
// not collide. M0119-0004 (DU-002 per-DB subscription scoping).
func subMapKey(dbOid uint32, name string) string {
	return fmt.Sprintf("%d.%s", dbOid, strings.ToLower(name))
}

// PublicationOptions controls the optional fields of a
// CreatePublication call. Zero values match the upstream
// `CREATE PUBLICATION` defaults: insert/update/delete/truncate
// publishing are all on; row-filter / column-list / via-root
// are off.
type PublicationOptions struct {
	AllTables       bool
	PublishInsert   bool
	PublishUpdate   bool
	PublishDelete   bool
	PublishTruncate bool
	// PublishGeneratedColumns is publish_generated_columns: 'n' or 's'.
	PublishGeneratedColumns byte
	// PublishViaRoot is publish_via_partition_root (pubviaroot).
	PublishViaRoot bool
}

// DefaultPublicationOptions returns the upstream-default option
// set: publish = 'insert, update, delete, truncate'
// (publicationcmds.c parse_publication_options).
func DefaultPublicationOptions() PublicationOptions {
	return PublicationOptions{
		AllTables:       false,
		PublishInsert:   true,
		PublishUpdate:   true,
		PublishDelete:   true,
		PublishTruncate: true,

		PublishGeneratedColumns: 'n',
	}
}

// CreatePublication registers a new publication owned by the bootstrap
// superuser. tables is the qualified-table-name list (`"schema.name"`); pass
// nil for FOR ALL TABLES (with opts.AllTables = true) or for an empty FOR
// TABLE list. Returns ErrPublicationExists when name is taken. Callers that
// know the connection's currently-effective role should use
// CreatePublicationAsOwner instead.
// dbOid is variadic (mirrors CreateTable/CreateTSConfig's convention) and sets
// Publication.DBOid; omitted defaults to DefaultDBOid via resolveDBOid,
// matching pre-DU-002 single-DB behavior.
func (p *PubSub) CreatePublication(name string, tables []string, opts PublicationOptions, dbOid ...uint32) (*Publication, error) {
	return p.CreatePublicationAsOwner(name, tables, opts, 10, dbOid...)
}

// CreatePublicationAsOwner is CreatePublication with an explicit owner OID —
// the role that issued CREATE PUBLICATION, mirroring PostgreSQL's
// GetUserId()-as-owner convention (CreatePublication, publicationcmds.c).
// DU-002 slice 424.
// dbOid is variadic (mirrors CreateTable/CreateTSConfig's convention) and sets
// Publication.DBOid; omitted defaults to DefaultDBOid via resolveDBOid,
// matching pre-DU-002 single-DB behavior. M0119-0004 (DU-002 per-DB
// publication scoping).
func (p *PubSub) CreatePublicationAsOwner(name string, tables []string, opts PublicationOptions, owner uint32, dbOid ...uint32) (*Publication, error) {
	defer p.changePublications()()
	oid := resolveDBOid(dbOid)
	key := pubMapKey(oid, name)
	if _, ok := p.publications[key]; ok {
		return nil, ErrPublicationExists
	}
	pub := &Publication{
		Name:          name,
		OID:           p.nextOID,
		Owner:         owner,
		AllTables:     opts.AllTables,
		PublishInsert: opts.PublishInsert,
		PublishUpdate: opts.PublishUpdate,
		PublishDelete: opts.PublishDelete,
		DBOid:         oid,

		PublishTruncate: opts.PublishTruncate,

		PublishGeneratedColumns: opts.PublishGeneratedColumns,
		PublishViaRoot:          opts.PublishViaRoot,
	}
	if !opts.AllTables && len(tables) > 0 {
		pub.Tables = append(pub.Tables, tables...)
	}
	p.nextOID++
	p.publications[key] = pub
	out := *pub
	out.Tables = append([]string(nil), pub.Tables...)
	return &out, nil
}

// SetPublicationOwner updates a publication's owner OID. Returns
// ErrPublicationNotFound when name is unknown. Backs ALTER PUBLICATION name
// OWNER TO newowner. DU-002 slice 425 (M0119-0004, loop #65 ledger
// follow-up).
// dbOid is variadic (mirrors LookupPublication); omitted defaults to
// DefaultDBOid. M0119-0004.
func (p *PubSub) SetPublicationOwner(name string, owner uint32, dbOid ...uint32) error {
	defer p.changePublications()()
	oid := resolveDBOid(dbOid)
	pub, ok := p.publications[pubMapKey(oid, name)]
	if !ok {
		return ErrPublicationNotFound
	}
	pub.Owner = owner
	return nil
}

// DropPublication removes a publication. Returns
// ErrPublicationNotFound when name is unknown.
// dbOid is variadic (mirrors LookupPublication); omitted defaults to
// DefaultDBOid. M0119-0004 (DU-002 per-DB publication scoping).
func (p *PubSub) DropPublication(name string, dbOid ...uint32) error {
	defer p.changePublications()()
	oid := resolveDBOid(dbOid)
	key := pubMapKey(oid, name)
	if _, ok := p.publications[key]; !ok {
		return ErrPublicationNotFound
	}
	delete(p.publications, key)
	return nil
}

// PublicationGeneration reports the publication change counter.
func (p *PubSub) PublicationGeneration() uint64 { return p.pubGen.Load() }

// RenamePublication is ALTER PUBLICATION name RENAME TO newname
// (RenamePublication via AlterObjectRename_internal): the publication keeps
// its OID, tables and options under the new name. ErrPublicationNotFound
// when name is missing, ErrPublicationExists when newname is taken in the
// same database. M0149-0043b.
func (p *PubSub) RenamePublication(name, newName string, dbOid ...uint32) (*Publication, error) {
	defer p.changePublications()()
	oid := resolveDBOid(dbOid)
	key := pubMapKey(oid, name)
	pub, ok := p.publications[key]
	if !ok {
		return nil, ErrPublicationNotFound
	}
	newKey := pubMapKey(oid, newName)
	if _, taken := p.publications[newKey]; taken && newKey != key {
		return nil, ErrPublicationExists
	}
	delete(p.publications, key)
	pub.Name = newName
	p.publications[newKey] = pub
	cp := *pub
	cp.Tables = append([]string(nil), pub.Tables...)
	return &cp, nil
}

// LookupPublication returns a copy of the named publication, or
// nil/false when it doesn't exist.
// dbOid is variadic (mirrors CreateTable/CreateTSConfig's convention);
// omitted defaults to DefaultDBOid via resolveDBOid, matching pre-DU-002
// single-DB behavior. M0119-0004 (DU-002 per-DB publication scoping).
func (p *PubSub) LookupPublication(name string, dbOid ...uint32) (*Publication, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	oid := resolveDBOid(dbOid)
	pub, ok := p.publications[pubMapKey(oid, name)]
	if !ok {
		return nil, false
	}
	out := *pub
	out.Tables = append([]string(nil), pub.Tables...)
	return &out, true
}

// SetPublicationTables replaces a publication's member tables
// (ALTER PUBLICATION ... ADD / SET / DROP TABLE; the caller computes the new
// list). It returns the updated publication.
func (p *PubSub) SetPublicationTables(name string, tables []string, dbOid ...uint32) (*Publication, error) {
	defer p.changePublications()()
	pub, ok := p.publications[pubMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return nil, fmt.Errorf("publication %q does not exist", name)
	}
	pub.Tables = append([]string(nil), tables...)
	if len(pub.Columns) > 0 {
		kept := map[string][]string{}
		for _, t := range pub.Tables {
			if cols, ok := pub.Columns[t]; ok {
				kept[t] = cols
			}
		}
		pub.Columns = kept
	}
	if len(pub.RowFilters) > 0 {
		kept := map[string]string{}
		for _, t := range pub.Tables {
			if q, ok := pub.RowFilters[t]; ok {
				kept[t] = q
			}
		}
		pub.RowFilters = kept
	}
	out := *pub
	out.Tables = append([]string(nil), pub.Tables...)
	return &out, nil
}

// RenamePublicationMembers gives member tables and schemas of a publication
// their new names, by the old ones; those that become "" are members no longer.
func (p *PubSub) RenamePublicationMembers(name string, tables, schemas map[string]string, dbOid ...uint32) error {
	defer p.changePublications()()
	pub, ok := p.publications[pubMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return fmt.Errorf("publication %q does not exist", name)
	}
	pub.Tables, pub.Schemas = renamedMembers(pub.Tables, tables), renamedMembers(pub.Schemas, schemas)
	pub.Columns, pub.RowFilters = renamedMemberKeys(pub.Columns, tables), renamedMemberKeys(pub.RowFilters, tables)
	pub.TableRowOIDs, pub.SchemaRowOIDs = renamedMemberKeys(pub.TableRowOIDs, tables), renamedMemberKeys(pub.SchemaRowOIDs, schemas)
	return nil
}

func renamedMembers(members []string, names map[string]string) []string {
	var out []string
	for _, m := range members {
		if to, ok := names[m]; ok {
			m = to
		}
		if m != "" {
			out = append(out, m)
		}
	}
	return out
}

func renamedMemberKeys[V any](of map[string]V, names map[string]string) map[string]V {
	out := make(map[string]V, len(of))
	for m, v := range of {
		if to, ok := names[m]; ok {
			m = to
		}
		if m != "" {
			out[m] = v
		}
	}
	return out
}

// SetPublicationSchemas replaces a publication's FOR TABLES IN SCHEMA
// members (CREATE PUBLICATION ... TABLES IN SCHEMA, ALTER PUBLICATION ...
// ADD / SET / DROP TABLES IN SCHEMA; the caller computes the new list).
func (p *PubSub) SetPublicationSchemas(name string, schemas []string, dbOid ...uint32) (*Publication, error) {
	defer p.changePublications()()
	pub, ok := p.publications[pubMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return nil, fmt.Errorf("publication %q does not exist", name)
	}
	pub.Schemas = append([]string(nil), schemas...)
	out := *pub
	out.Tables = append([]string(nil), pub.Tables...)
	return &out, nil
}

// SetPublicationColumnLists sets the column lists of a publication's member
// tables (FOR TABLE t (cols)); a table not in cols keeps its list, and one
// mapped to nil loses it (publishes every column).
func (p *PubSub) SetPublicationColumnLists(name string, cols map[string][]string, dbOid ...uint32) error {
	defer p.changePublications()()
	pub, ok := p.publications[pubMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return fmt.Errorf("publication %q does not exist", name)
	}
	next := make(map[string][]string, len(pub.Columns)+len(cols))
	for t, c := range pub.Columns {
		next[t] = c
	}
	for t, c := range cols {
		if c == nil {
			delete(next, t) // the table loses its list (ALTER ... SET TABLE t)
			continue
		}
		next[t] = append([]string(nil), c...)
	}
	pub.Columns = next
	return nil
}

// PublicationRowFilter is the row filter publication pub applies to the
// published relation schema.name (pg_get_publication_tables' qual,
// pgoutput_row_filter_init): its pg_publication_rel prqual, except that a
// FOR ALL TABLES publication, or one that also publishes the relation's
// schema (FOR TABLES IN SCHEMA), applies none. ok is false when there is no
// filter. M0149-0059c.
func PublicationRowFilter(pub *Publication, schema, name string) (string, bool) {
	if pub == nil || pub.AllTables || len(pub.RowFilters) == 0 {
		return "", false
	}
	nsp := schema
	if nsp == "" {
		nsp = "public"
	}
	for _, sch := range pub.Schemas {
		if sch == nsp {
			return "", false
		}
	}
	// Member keys are Table.QualifiedName(): bare for an unqualified table.
	q, ok := pub.RowFilters[nsp+"."+name]
	if !ok && nsp == "public" {
		q, ok = pub.RowFilters[name]
	}
	return q, ok && q != ""
}

// SetPublicationRowFilters sets the row filters of a publication's member
// tables: a table mapped to "" loses its filter, a table absent from
// filters keeps the one it has. M0149-0059c.
func (p *PubSub) SetPublicationRowFilters(name string, filters map[string]string, dbOid ...uint32) error {
	defer p.changePublications()()
	pub, ok := p.publications[pubMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return fmt.Errorf("publication %q does not exist", name)
	}
	next := make(map[string]string, len(pub.RowFilters)+len(filters))
	for t, q := range pub.RowFilters {
		next[t] = q
	}
	for t, q := range filters {
		if q == "" {
			delete(next, t)
			continue
		}
		next[t] = q
	}
	pub.RowFilters = next
	return nil
}

// AddPublicationMemberRowOIDs records the catalog row OIDs of members that
// were just added: the tables' pg_publication_rel rows and the schemas'
// pg_publication_namespace rows. M0149-0115.
func (p *PubSub) AddPublicationMemberRowOIDs(name string, tables, schemas map[string]uint32, dbOid ...uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pub, ok := p.publications[pubMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return
	}
	merge := func(old, added map[string]uint32) map[string]uint32 {
		if len(added) == 0 {
			return old
		}
		next := maps.Clone(old)
		if next == nil {
			next = map[string]uint32{}
		}
		maps.Copy(next, added)
		return next
	}
	pub.TableRowOIDs = merge(pub.TableRowOIDs, tables)
	pub.SchemaRowOIDs = merge(pub.SchemaRowOIDs, schemas)
}

// SetPublicationOptions replaces a publication's publish actions (ALTER
// PUBLICATION ... SET ( ... )). AllTables is not changed. It returns the
// updated publication.
func (p *PubSub) SetPublicationOptions(name string, opts PublicationOptions, dbOid ...uint32) (*Publication, error) {
	defer p.changePublications()()
	pub, ok := p.publications[pubMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return nil, fmt.Errorf("publication %q does not exist", name)
	}
	pub.PublishInsert, pub.PublishUpdate, pub.PublishDelete = opts.PublishInsert, opts.PublishUpdate, opts.PublishDelete
	pub.PublishTruncate = opts.PublishTruncate
	pub.PublishGeneratedColumns = opts.PublishGeneratedColumns
	pub.PublishViaRoot = opts.PublishViaRoot
	out := *pub
	out.Tables = append([]string(nil), pub.Tables...)
	return &out, nil
}

// PublicationsForDBOid returns every publication belonging to dbOid in name
// order. Each entry is a deep copy. M0119-0004 (DU-002 per-DB publication
// scoping).
func (p *PubSub) PublicationsForDBOid(dbOid uint32) []*Publication {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []*Publication
	for _, pub := range p.publications {
		if pub.DBOid != dbOid {
			continue
		}
		cp := *pub
		cp.Tables = append([]string(nil), pub.Tables...)
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// CreatePublicationDuringRecovery is the idempotent version of
// CreatePublicationAsOwner used by the WAL-replay driver
// (internal/initdb/pubsub_ddl_recovery.go). Unlike CreatePublicationAsOwner
// it takes the OID from the WAL record (so the recovered publication
// matches the pre-crash OID exactly) and overwrites rather than erroring
// when a publication with the same name is already present (replay may see
// the same record more than once across a partial-then-full replay).
// Mirrors catalog.InMemory.CreateCollationDuringRecovery. DU-002
// restart-persistence follow-up (M0119-0004, loop #67 ledger resume point).
func (p *PubSub) CreatePublicationDuringRecovery(pub *Publication) {
	defer p.changePublications()()
	out := *pub
	out.Tables = append([]string(nil), pub.Tables...)
	p.publications[pubMapKey(pub.DBOid, pub.Name)] = &out
	if pub.OID >= p.nextOID {
		p.nextOID = pub.OID + 1
	}
}

// DropPublicationDuringRecovery is the idempotent counterpart used for
// replaying RecordKindDropPublication. Identical to DropPublication but
// discards the found/not-found result — replay does not care whether the
// publication was still present. DU-002 restart-persistence follow-up
// (M0119-0004, loop #67 ledger resume point).
func (p *PubSub) DropPublicationDuringRecovery(name string, dbOid ...uint32) {
	_ = p.DropPublication(name, dbOid...)
}

// SetPublicationOwnerDuringRecovery is the discard-result recovery
// counterpart to SetPublicationOwner, mirroring
// DropPublicationDuringRecovery. DU-002 restart-persistence follow-up
// (M0119-0004, loop #67 ledger resume point).
func (p *PubSub) SetPublicationOwnerDuringRecovery(name string, owner uint32, dbOid ...uint32) {
	_ = p.SetPublicationOwner(name, owner, dbOid...)
}

// Publications returns every publication in name order. Each
// entry is a deep copy.
func (p *PubSub) Publications() []*Publication {
	p.mu.RLock()
	defer p.mu.RUnlock()
	names := make([]string, 0, len(p.publications))
	for n := range p.publications {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*Publication, 0, len(names))
	for _, n := range names {
		pub := *p.publications[n]
		pub.Tables = append([]string(nil), p.publications[n].Tables...)
		out = append(out, &pub)
	}
	return out
}

// CreateSubscription registers a new subscription owned by the bootstrap
// superuser. slotName is stored as given — "" is slot_name = NONE; see
// CreateSubscriptionAsOwner. Callers that know the connection's
// currently-effective role should use CreateSubscriptionAsOwner instead.
// DatabaseOID is pg_subscription.subdbid: the pg_database.oid of the database
// the subscription was created in (CreateSubscription's MyDatabaseId). The
// postgres database's namespace oid (DefaultDBOid) is its pg_database oid,
// and a subscription with no recorded database belongs to postgres.
func (s *Subscription) DatabaseOID() uint32 {
	if s.DBOid == 0 {
		return PostgresDBOid
	}
	return s.DBOid
}

func (p *PubSub) CreateSubscription(name, conninfo string, publications []string, slotName string, enabled bool) (*Subscription, error) {
	return p.CreateSubscriptionAsOwner(name, conninfo, publications, slotName, enabled, 10)
}

// CreateSubscriptionAsOwner is CreateSubscription with an explicit owner
// OID — the role that issued CREATE SUBSCRIPTION, mirroring
// Publication.Owner's same real-ownership convention. DU-002 slice 424.
// dbOid is variadic (mirrors CreateTable/CreateIndex's convention) and
// sets Subscription.DBOid; omitted defaults to DefaultDBOid via
// resolveDBOid, matching pre-4d-ii-part-2b-item-1 behavior.
// M0119-0004 (DU-002 per-DB subscription scoping): uses subMapKey for
// compound-key isolation — same-named subscriptions in different databases
// no longer collide.
func (p *PubSub) CreateSubscriptionAsOwner(name, conninfo string, publications []string, slotName string, enabled bool, owner uint32, dbOid ...uint32) (*Subscription, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	oid := resolveDBOid(dbOid)
	key := subMapKey(oid, name)
	if _, ok := p.subscriptions[key]; ok {
		return nil, ErrSubscriptionExists
	}
	// slotName is stored as given: "" means slot_name = NONE (PG's NULL
	// subslotname). The subscription-name default for an unspecified
	// slot_name is CreateSubscription's (DefineSubscription's), which the
	// executor applies before calling here; defaulting again at this layer
	// made NONE indistinguishable from the default and made DROP
	// SUBSCRIPTION chase a slot the subscription never had.
	sub := &Subscription{
		Name:         name,
		OID:          p.nextOID,
		Conninfo:     conninfo,
		Owner:        owner,
		Publications: append([]string(nil), publications...),
		Enabled:      enabled,
		SlotName:     slotName,
		DBOid:        oid,
	}
	p.nextOID++
	p.subscriptions[key] = sub
	out := *sub
	out.Publications = append([]string(nil), sub.Publications...)
	return &out, nil
}

// SetSubscriptionOwner updates a subscription's owner OID. Returns
// ErrSubscriptionNotFound when name is unknown. Backs ALTER SUBSCRIPTION name
// OWNER TO newowner. DU-002 slice 425 (M0119-0004, loop #65 ledger
// follow-up).
// dbOid is variadic (mirrors LookupSubscription); omitted defaults to
// DefaultDBOid. M0119-0004.
func (p *PubSub) SetSubscriptionOwner(name string, owner uint32, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	oid := resolveDBOid(dbOid)
	sub, ok := p.subscriptions[subMapKey(oid, name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.Owner = owner
	return nil
}

// SetSubscriptionEnabled flips a subscription's enabled flag. Returns
// ErrSubscriptionNotFound when name is unknown. Backs ALTER SUBSCRIPTION
// name ENABLE / DISABLE (AlterSubscription's ALTER_SUBSCRIPTION_ENABLED
// kind). The apply launcher's reconcile stops the worker of a disabled
// subscription and launches one for an enabled subscription on its next
// pass (Wake makes that immediate).
// dbOid is variadic (mirrors LookupSubscription); omitted defaults to
// DefaultDBOid. M0119-0004.
func (p *PubSub) SetSubscriptionEnabled(name string, enabled bool, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	oid := resolveDBOid(dbOid)
	sub, ok := p.subscriptions[subMapKey(oid, name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.Enabled = enabled
	return nil
}

// SetSubscriptionRunAsOwner sets pg_subscription.subrunasowner.
func (p *PubSub) SetSubscriptionRunAsOwner(name string, on bool, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.RunAsOwner = on
	return nil
}

// SetSubscriptionPasswordRequired sets pg_subscription.subpasswordrequired.
// M0149-0116.
func (p *PubSub) SetSubscriptionPasswordRequired(name string, on bool, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.PasswordNotRequired = !on
	return nil
}

// SetSubscriptionDisableOnErr sets pg_subscription.subdisableonerr.
// M0149-0071a.
func (p *PubSub) SetSubscriptionDisableOnErr(name string, on bool, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.DisableOnErr = on
	return nil
}

// SetSubscriptionSkipLSN sets pg_subscription.subskiplsn (0 clears it).
// M0149-0071b.
func (p *PubSub) SetSubscriptionSkipLSN(name string, lsn uint64, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.SkipLSN = lsn
	return nil
}

// FormatLSN renders an LSN as pg_lsn's output, %X/%X.
func FormatLSN(lsn uint64) string {
	return fmt.Sprintf("%X/%X", uint32(lsn>>32), uint32(lsn))
}

// SetSubscriptionStreaming sets pg_subscription.substream ("f", "t" or
// "p"). Returns ErrSubscriptionNotFound when the subscription does not
// exist. M0149-0063b.
func (p *PubSub) SetSubscriptionStreaming(name, mode string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.Streaming = mode
	return nil
}

// SetSubscriptionSyncCommit sets pg_subscription.subsynccommit. Returns
// ErrSubscriptionNotFound when the subscription does not exist.
func (p *PubSub) SetSubscriptionSyncCommit(name, value string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.SyncCommit = value
	return nil
}

// SubSyncCommit is pg_subscription.subsynccommit for sub: its stored value,
// or "off", CreateSubscription's default, when none is stored.
func (s *Subscription) SubSyncCommit() string {
	if s.SyncCommit == "" {
		return "off"
	}
	return s.SyncCommit
}

// SetSubscriptionTwoPhaseState sets pg_subscription.subtwophasestate ("d",
// "p" or "e"). Returns ErrSubscriptionNotFound when the subscription does
// not exist. M0149-0068b.
func (p *PubSub) SetSubscriptionTwoPhaseState(name, state string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.TwoPhaseState = state
	return nil
}

// TwoPhase reports subtwophasestate with "" read as "d".
func (s *Subscription) TwoPhase() string {
	if s.TwoPhaseState == "" {
		return "d"
	}
	return s.TwoPhaseState
}

// StreamingMode is substream as the walreceiver option names it: "off",
// "on" or "parallel".
func (s *Subscription) StreamingMode() string {
	switch s.Streaming {
	case "t":
		return "on"
	case "p":
		return "parallel"
	}
	return "off"
}

// SetSubscriptionOrigin sets pg_subscription.suborigin ("none" or "any";
// "any" is stored as ""). Returns ErrSubscriptionNotFound when the
// subscription does not exist. M0149-0062a.
func (p *PubSub) SetSubscriptionOrigin(name, origin string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	if strings.EqualFold(origin, "any") {
		origin = ""
	}
	sub.Origin = strings.ToLower(origin)
	return nil
}

// SetSubscriptionConninfo sets pg_subscription.subconninfo. Returns
// ErrSubscriptionNotFound when the subscription does not exist. M0149-0080d.
func (p *PubSub) SetSubscriptionConninfo(name, conninfo string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.Conninfo = conninfo
	return nil
}

// SetSubscriptionBinary sets pg_subscription.subbinary. Returns
// ErrSubscriptionNotFound when the subscription does not exist.
func (p *PubSub) SetSubscriptionBinary(name string, binary bool, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.Binary = binary
	return nil
}

// SetSubscriptionSlotName rewrites a subscription's slot name; "" is
// slot_name = NONE (PG's NULL subslotname — the disassociation that lets a
// subscription survive its publisher being unreachable forever, cf.
// DropSubscriptionSlot's 08006 hint). Returns ErrSubscriptionNotFound when
// name is unknown. Backs ALTER SUBSCRIPTION name SET (slot_name = ...).
// dbOid is variadic (mirrors LookupSubscription).
func (p *PubSub) SetSubscriptionSlotName(name string, slotName string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	oid := resolveDBOid(dbOid)
	sub, ok := p.subscriptions[subMapKey(oid, name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.SlotName = slotName
	return nil
}

// SetSubscriptionPublications replaces a subscription's publication list
// (the subpublications column). Backs ALTER SUBSCRIPTION name
// { SET | ADD | DROP } PUBLICATION: the executor runs PG's
// merge_publications list algebra (subscriptioncmds.c:2402) and hands
// the resolved list here. Returns ErrSubscriptionNotFound when name is
// unknown. dbOid is variadic (mirrors SetSubscriptionSlotName).
func (p *PubSub) SetSubscriptionPublications(name string, publications []string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	oid := resolveDBOid(dbOid)
	sub, ok := p.subscriptions[subMapKey(oid, name)]
	if !ok {
		return ErrSubscriptionNotFound
	}
	sub.Publications = append([]string(nil), publications...)
	return nil
}

// DropSubscription removes a subscription. Returns
// ErrSubscriptionNotFound when name is unknown. Tablesync rows
// for the subscription are dropped at the same time so a
// re-CREATE under the same name doesn't inherit stale state.
// dbOid is variadic (mirrors LookupPublication); omitted defaults to
// DefaultDBOid. M0119-0004 (DU-002 per-DB subscription scoping).
// The caller removes the pg_subscription and pg_subscription_rel rows in its
// own transaction, so a DROP that fails or is rolled back keeps them; the
// subscription-rel hook, which writes in a transaction of its own, is not
// called. M0149-0117.
func (p *PubSub) DropSubscription(name string, dbOid ...uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := subMapKey(resolveDBOid(dbOid), name)
	sub, ok := p.subscriptions[key]
	if !ok {
		return ErrSubscriptionNotFound
	}
	if sub != nil {
		delete(p.subRels, sub.OID)
	}
	delete(p.subscriptions, key)
	return nil
}

// LookupSubscription returns a copy of the named subscription, or
// nil/false when it doesn't exist.
// dbOid is variadic (mirrors LookupPublication); omitted defaults to
// DefaultDBOid. M0119-0004 (DU-002 per-DB subscription scoping).
func (p *PubSub) LookupSubscription(name string, dbOid ...uint32) (*Subscription, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	oid := resolveDBOid(dbOid)
	sub, ok := p.subscriptions[subMapKey(oid, name)]
	if !ok {
		return nil, false
	}
	out := *sub
	out.Publications = append([]string(nil), sub.Publications...)
	return &out, true
}

// CreateSubscriptionDuringRecovery is the idempotent version of
// CreateSubscriptionAsOwner used by the WAL-replay driver
// (internal/initdb/pubsub_ddl_recovery.go). Mirrors
// CreatePublicationDuringRecovery. DU-002 restart-persistence follow-up
// (M0119-0004, loop #67 ledger resume point).
// M0119-0004: uses subMapKey with sub.DBOid so recovery replay doesn't
// collide across databases.
func (p *PubSub) CreateSubscriptionDuringRecovery(sub *Subscription) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := *sub
	out.Publications = append([]string(nil), sub.Publications...)
	p.subscriptions[subMapKey(sub.DBOid, sub.Name)] = &out
	if sub.OID >= p.nextOID {
		p.nextOID = sub.OID + 1
	}
}

// DropSubscriptionDuringRecovery is the idempotent counterpart to
// CreateSubscriptionDuringRecovery. Mirrors DropPublicationDuringRecovery —
// also clears any tablesync rows for the name, matching DropSubscription.
// (B4.4 reloads live subscriptions from the pg_subscription heap, so a DROP is
// implicit — its row is xmax-stamped and skipped by the reload — but this stays
// for symmetry.)
// M0119-0004: accepts variadic dbOid (mirrors DropSubscription).
func (p *PubSub) DropSubscriptionDuringRecovery(name string, dbOid ...uint32) {
	_ = p.DropSubscription(name, dbOid...)
}

// SetSubscriptionOwnerDuringRecovery is the discard-result recovery
// counterpart to SetSubscriptionOwner, mirroring
// SetPublicationOwnerDuringRecovery. DU-002 restart-persistence follow-up
// (M0119-0004, loop #67 ledger resume point).
// M0119-0004: accepts variadic dbOid (mirrors SetSubscriptionOwner).
func (p *PubSub) SetSubscriptionOwnerDuringRecovery(name string, owner uint32, dbOid ...uint32) {
	_ = p.SetSubscriptionOwner(name, owner, dbOid...)
}

// findSubByOID scans the registry for the subscription with that OID. O(n),
// acceptable because there are typically only a few. The caller holds mu.
func (p *PubSub) findSubByOID(oid uint32) (*Subscription, bool) {
	for _, sub := range p.subscriptions {
		if sub.OID == oid {
			return sub, true
		}
	}
	return nil, false
}

// LookupSubscriptionByOID is GetSubscription(subid): a copy of the
// subscription, whatever it is called now. Workers use it because a rename
// can happen while they run. M0149-0080e.
func (p *PubSub) LookupSubscriptionByOID(oid uint32) (*Subscription, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	sub, ok := p.findSubByOID(oid)
	if !ok {
		return nil, false
	}
	out := *sub
	out.Publications = append([]string(nil), sub.Publications...)
	return &out, true
}

// SubscriptionOID is get_subscription_oid with missing_ok: 0 when there is
// no such subscription.
func (p *PubSub) SubscriptionOID(name string, dbOid ...uint32) uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if sub, ok := p.subscriptions[subMapKey(resolveDBOid(dbOid), name)]; ok {
		return sub.OID
	}
	return 0
}

// RenameSubscription is ALTER SUBSCRIPTION name RENAME TO newName
// (AlterObjectRename_internal). Only the name changes: the OID, and with it
// the pg_subscription_rel rows and the replication origin, and the slot name
// stay. ErrSubscriptionExists when newName is taken in the database, by the
// subscription itself included. M0149-0080e.
func (p *PubSub) RenameSubscription(name, newName string, dbOid ...uint32) (*Subscription, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	oid := resolveDBOid(dbOid)
	key, newKey := subMapKey(oid, name), subMapKey(oid, newName)
	sub, ok := p.subscriptions[key]
	if !ok {
		return nil, ErrSubscriptionNotFound
	}
	if taken, ok := p.subscriptions[newKey]; ok && (taken != sub || sub.Name == newName) {
		return nil, ErrSubscriptionExists
	}
	delete(p.subscriptions, key)
	sub.Name = newName
	p.subscriptions[newKey] = sub
	out := *sub
	out.Publications = append([]string(nil), sub.Publications...)
	return &out, nil
}

// ClearSubscriptionSkipLSN resets subskiplsn of the subscription with that
// OID (clear_subscription_skip_lsn) and returns the updated subscription.
func (p *PubSub) ClearSubscriptionSkipLSN(oid uint32) (*Subscription, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.findSubByOID(oid)
	if !ok {
		return nil, false
	}
	sub.SkipLSN = 0
	out := *sub
	out.Publications = append([]string(nil), sub.Publications...)
	return &out, true
}

// Subscriptions returns every subscription in name order. Each
// entry is a deep copy.
func (p *PubSub) Subscriptions() []*Subscription {
	p.mu.RLock()
	defer p.mu.RUnlock()
	names := make([]string, 0, len(p.subscriptions))
	for n := range p.subscriptions {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*Subscription, 0, len(names))
	for _, n := range names {
		sub := *p.subscriptions[n]
		sub.Publications = append([]string(nil), p.subscriptions[n].Publications...)
		out = append(out, &sub)
	}
	return out
}

// SubscriptionsForDBOid returns every subscription belonging to dbOid in name
// order. Each entry is a deep copy. M0119-0004 (DU-002 per-DB subscription
// scoping).
func (p *PubSub) SubscriptionsForDBOid(dbOid uint32) []*Subscription {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []*Subscription
	for _, sub := range p.subscriptions {
		if sub.DBOid != dbOid {
			continue
		}
		cp := *sub
		cp.Publications = append([]string(nil), sub.Publications...)
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// validSubRelStates is the set of legal state letters for
// SubscriptionRel.State. Anything outside this set surfaces as
// ErrInvalidSubRelState.
var validSubRelStates = map[string]struct{}{
	SubRelStateInit:     {},
	SubRelStateDataCopy: {},
	SubRelStateSyncDone: {},
	SubRelStateReady:    {},
}

// validSubRelTransitions encodes the upstream-shape state
// machine: i → d → s → r. Each step is monotonic; "going
// backwards" is rejected at the API boundary so the apply
// worker can't accidentally rewind a synced table.
//
//	i → d   (initial → data-copy starting)
//	d → s   (data copy finished, catching up to streaming)
//	s → r   (caught up; ready to join streaming apply)
//	any state → same state is allowed as a no-op LSN bump.
//
// Tablesync sometimes also lets `i → s` happen when the table
// was already empty at slot start — upstream optimises away
// the data-copy phase. v0 honours that shortcut too.
var validSubRelTransitions = map[string]map[string]struct{}{
	SubRelStateInit: {
		SubRelStateInit:     {},
		SubRelStateDataCopy: {},
		SubRelStateSyncDone: {},
	},
	SubRelStateDataCopy: {
		SubRelStateDataCopy: {},
		SubRelStateSyncDone: {},
	},
	SubRelStateSyncDone: {
		SubRelStateSyncDone: {},
		SubRelStateReady:    {},
	},
	SubRelStateReady: {
		SubRelStateReady: {},
	},
}

// AddSubscriptionRel registers a new tablesync row for
// (subOID, relOID) in the SubRelStateInit state. Returns
// ErrSubscriptionNotFound when the subscription doesn't exist
// and ErrSubscriptionRelExists when the rel is already tracked.
// See docs/design/0008-0004-apply-worker-and-tablesync.md.
func (p *PubSub) AddSubscriptionRel(subOID, relOID uint32) (*SubscriptionRel, error) {
	var fire func()
	defer func() {
		if fire != nil {
			fire()
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	sub, ok := p.findSubByOID(subOID)
	if !ok {
		return nil, ErrSubscriptionNotFound
	}
	if rels, ok := p.subRels[subOID]; ok {
		if _, dup := rels[relOID]; dup {
			return nil, ErrSubscriptionRelExists
		}
	} else {
		p.subRels[subOID] = map[uint32]*SubscriptionRel{}
	}
	rel := &SubscriptionRel{
		SubID:  sub.OID,
		RelOID: relOID,
		State:  SubRelStateInit,
	}
	p.subRels[subOID][relOID] = rel
	out := *rel
	fire = p.subRelFire(*sub, out, false)
	return &out, nil
}

// DropSubscriptionRel removes one tablesync row. Mirrors upstream's
// RemoveSubscriptionRel — AlterSubscription_refresh drops the rows
// of tables that left the publication list (PG also TRUNCATEs those
// tables and drops their per-table slots/origins; goopg's refresh
// records the row removal only, the TRUNCATE half is ledgered).
// Returns ErrSubscriptionRelNotFound when the row is absent.
func (p *PubSub) DropSubscriptionRel(subOID, relOID uint32) error {
	var fire func()
	defer func() {
		if fire != nil {
			fire()
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	rels, ok := p.subRels[subOID]
	if !ok {
		return ErrSubscriptionRelNotFound
	}
	old, ok := rels[relOID]
	if !ok {
		return ErrSubscriptionRelNotFound
	}
	if sub, sok := p.findSubByOID(subOID); sok {
		fire = p.subRelFire(*sub, *old, true)
	}
	delete(rels, relOID)
	if len(rels) == 0 {
		delete(p.subRels, subOID)
	}
	return nil
}

// AdvanceSubscriptionRel transitions one tablesync row to a new
// state, optionally bumping its LSN. The state must be one of
// `i`/`d`/`s`/`r`, and the transition must be legal under
// validSubRelTransitions. Mirrors upstream's
// `UpdateSubscriptionRelState`. Returns the freshly-updated row
// (deep-copied) so the caller can observe both new fields without
// re-Lookup.
func (p *PubSub) AdvanceSubscriptionRel(subOID, relOID uint32, newState string, newLSN uint64) (*SubscriptionRel, error) {
	if _, ok := validSubRelStates[newState]; !ok {
		return nil, ErrInvalidSubRelState
	}
	var fire func()
	defer func() {
		if fire != nil {
			fire()
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	rels, ok := p.subRels[subOID]
	if !ok {
		return nil, ErrSubscriptionRelNotFound
	}
	rel, ok := rels[relOID]
	if !ok {
		return nil, ErrSubscriptionRelNotFound
	}
	allowed, ok := validSubRelTransitions[rel.State]
	if !ok {
		return nil, ErrInvalidSubRelStateTransition
	}
	if _, ok := allowed[newState]; !ok {
		return nil, fmt.Errorf("%w: %s → %s", ErrInvalidSubRelStateTransition, rel.State, newState)
	}
	rel.State = newState
	if newLSN > rel.LSN {
		rel.LSN = newLSN
	}
	out := *rel
	if sub, sok := p.findSubByOID(subOID); sok {
		fire = p.subRelFire(*sub, out, false)
	}
	return &out, nil
}

// SetSubscriptionRelHook installs the pg_subscription_rel journal hook.
func (p *PubSub) SetSubscriptionRelHook(fn func(sub Subscription, sr SubscriptionRel, deleted bool)) {
	p.mu.Lock()
	p.subRelHook = fn
	p.mu.Unlock()
}

// subRelFire binds the hook call for after the lock is released.
func (p *PubSub) subRelFire(sub Subscription, sr SubscriptionRel, deleted bool) func() {
	hook := p.subRelHook
	if hook == nil {
		return nil
	}
	return func() { hook(sub, sr, deleted) }
}

// RestoreSubscriptionRel re-registers a journaled pg_subscription_rel row
// at startup (no hook call). M0149-0061m.
func (p *PubSub) RestoreSubscriptionRel(sr SubscriptionRel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	subOID := sr.SubID
	if p.subRels[subOID] == nil {
		p.subRels[subOID] = map[uint32]*SubscriptionRel{}
	}
	cp := sr
	p.subRels[subOID][sr.RelOID] = &cp
}

// LookupSubscriptionRel returns a deep copy of one tablesync
// row, or nil/false when the (subOID, relOID) pair isn't
// tracked.
func (p *PubSub) LookupSubscriptionRel(subOID, relOID uint32) (*SubscriptionRel, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	rels, ok := p.subRels[subOID]
	if !ok {
		return nil, false
	}
	rel, ok := rels[relOID]
	if !ok {
		return nil, false
	}
	out := *rel
	return &out, true
}

// SubscriptionRels returns every tablesync row for `subOID` in
// RelOID order. Each entry is a deep copy. Empty slice when the
// subscription has no tablesync rows yet (or when it doesn't
// exist).
func (p *PubSub) SubscriptionRels(subOID uint32) []*SubscriptionRel {
	p.mu.RLock()
	defer p.mu.RUnlock()
	rels, ok := p.subRels[subOID]
	if !ok {
		return nil
	}
	oids := make([]uint32, 0, len(rels))
	for o := range rels {
		oids = append(oids, o)
	}
	sort.Slice(oids, func(i, j int) bool { return oids[i] < oids[j] })
	out := make([]*SubscriptionRel, 0, len(oids))
	for _, o := range oids {
		cp := *rels[o]
		out = append(out, &cp)
	}
	return out
}

// AllSubscriptionRels returns every (subscription, rel) pair across
// every subscription, ordered by (SubID, RelOID). Used by the
// pg_subscription_rel virtual view.
func (p *PubSub) AllSubscriptionRels() []*SubscriptionRel {
	p.mu.RLock()
	defer p.mu.RUnlock()
	subOIDs := make([]uint32, 0, len(p.subRels))
	for n := range p.subRels {
		subOIDs = append(subOIDs, n)
	}
	slices.Sort(subOIDs)
	var out []*SubscriptionRel
	for _, n := range subOIDs {
		rels := p.subRels[n]
		oids := make([]uint32, 0, len(rels))
		for o := range rels {
			oids = append(oids, o)
		}
		sort.Slice(oids, func(i, j int) bool { return oids[i] < oids[j] })
		for _, o := range oids {
			cp := *rels[o]
			out = append(out, &cp)
		}
	}
	return out
}

// GenColsType is pubgencols as a char: 's' for stored, 'n' otherwise.
func (p *Publication) GenColsType() byte {
	if p.PublishGeneratedColumns == 's' {
		return 's'
	}
	return 'n'
}
