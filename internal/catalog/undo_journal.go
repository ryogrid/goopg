package catalog

import (
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Transactional undo for the in-memory catalog (M0149-0001h1a25).
//
// PostgreSQL's catalog rows are MVCC, so an aborted transaction's DDL is
// simply never visible. The registries of InMemory and Routines hold one
// value per object, so a rolled-back (sub)transaction has to put back what it
// replaced. The journal does this in one place for every mutator:
//
//   - A statement whose session can roll DDL back runs on a view of the
//     catalog, InMemory.WithUndo. The view shares all state and differs only
//     in its lock.
//   - Every mutator changes the registries between Lock and Unlock. A view's
//     Lock copies the registries and its Unlock compares them and hands the
//     recorder a function that reverses the difference. Only this mutator
//     can run inside the critical section, so a concurrent session's change
//     is never taken for this one's.
//   - The undo functions run newest first and change an entry only when it is
//     still as the mutator left it.
//
// The registries with an entry per relation (tables, indexes, comments, type
// row TIDs) would make each statement cost the size of the schema; their
// mutators name the entries they are about to change with noteTable and its
// siblings instead.

// catalogLock is the lock of one handle of a registry store. With a nil
// record it is the store's RWMutex and nothing more.
type catalogLock struct {
	rw       *sync.RWMutex
	captures func() []undoCapture
	record   func(undo func())
	version  *atomic.Uint64 // see InMemory.Version; nil for other stores

	// See uncommitted.go: the handle that reads as its session, and the one that
	// hides its changes.
	reader stateReader
	writer changeWriter

	// pending belongs to the critical section the handle is in; rw guards it.
	pending []undoCapture
}

// stateReader is a sessionReader.
type stateReader interface {
	enter()
	enterLive()
	plain() bool
}

// changeWriter is a changeHider.
type changeWriter interface {
	hide(catalogChange) (undone func())
	undone(p any)
	track(p, was any) bool
	settle(p any, changed, imaged bool)
}

// undoCapture is called at Unlock. It compares the state it captured with the
// current one and returns the differences.
type undoCapture func() []catalogChange

// catalogChange is a changed entry of a registry or, with an object, its change
// in place.
type catalogChange struct {
	undo func() // reverses it; runs with the lock held

	key     entryKey
	restore func(*viewBuilder)
	object  any
	was     any
}

func (l *catalogLock) RLock() {
	l.rw.RLock()
	if l.reader != nil {
		l.reader.enter()
	}
}

func (l *catalogLock) RUnlock() { l.rw.RUnlock() }

func (l *catalogLock) TryRLock() bool {
	ok := l.rw.TryRLock()
	if ok && l.reader != nil {
		l.reader.enter()
	}
	return ok
}

func (l *catalogLock) Lock() {
	l.rw.Lock()
	if l.reader != nil {
		l.reader.enterLive()
	}
	if l.record != nil {
		l.pending = l.captures()
	}
}

func (l *catalogLock) Unlock() {
	l.changed()
	if l.record == nil {
		l.rw.Unlock()
		return
	}
	var undos, undone []func()
	for _, capture := range l.pending {
		for _, ch := range capture() {
			undos = append(undos, ch.undo)
			if l.writer != nil {
				if f := l.writer.hide(ch); f != nil {
					undone = append(undone, f)
				}
			}
		}
	}
	l.pending = nil
	l.rw.Unlock()
	if len(undos) == 0 {
		return
	}
	rw := l.rw
	l.record(func() {
		rw.Lock()
		defer rw.Unlock()
		defer l.changed()
		for _, u := range slices.Backward(undos) {
			u()
		}
		for _, f := range undone {
			f()
		}
	})
}

func (l *catalogLock) changed() {
	if l.version != nil {
		l.version.Add(1)
	}
}

// note adds a capture to the critical section the caller is in.
func (l *catalogLock) note(c undoCapture) {
	if l.record != nil {
		l.pending = append(l.pending, c)
	}
}

// WithUndo returns a handle on the same catalog whose changes are handed to
// record as undo functions.
func (c *InMemory) WithUndo(record func(undo func())) *InMemory {
	v := &InMemory{inMemoryState: c.live, catalogCommon: c.catalogCommon, touched: &objectTracker{seen: map[any]bool{}, imaged: map[any]bool{}}, tempOwner: c.tempOwner, viewer: c.viewer, database: c.database}
	v.mu = catalogLock{rw: &c.rw, captures: c.captureRegistries, record: record, version: &c.version}
	v.mu.reader = c.reads(&v.inMemoryState, c.viewer)
	return v
}

func (c *InMemory) captureRegistries() []undoCapture {
	s := c.live
	caps := []undoCapture{
		captureValues(&s.databases), captureValues(&s.databaseConnLimit), captureValues(&s.databaseEncoding),
		captureValues(&s.databaseOwner), captureValues(&s.databaseOid),
		captureValues(&s.dbRoleSettings), captureValues(&s.roleSettings), captureObjects(&s.roleMembers),
		captureChildren(&s.partitionChildren), captureChildren(&s.inheritanceChildren),
		captureValues(&s.toastRenames),
		captureObjects(&s.enumTypes), captureObjects(&s.domains), captureObjects(&s.rangeTypes),
		captureValues(&s.compositeTypeNames), captureObjects(&s.compositeTypes),
		captureValues(&s.opClassHashFuncs), captureValues(&s.opClassSchemas),
		captureObjects(&s.userAggregates),
		captureList(&s.userCollations), captureList(&s.userConversions), captureList(&s.userLanguages),
		captureList(&s.userTSDicts), captureList(&s.userTSConfigs), captureList(&s.userTSParsers), captureList(&s.userTSTemplates),
		captureList(&s.amOpMembers), captureList(&s.amProcMembers),
		captureValues(&s.schemas),
		captureValues(&s.operatorHeapTIDs), captureValues(&s.collationHeapTIDs), captureValues(&s.conversionHeapTIDs),
		captureValues(&s.eventTriggerHeapTIDs), captureValues(&s.publicationHeapTIDs),
		captureValues(&s.tsDictHeapTIDs), captureValues(&s.tsConfigHeapTIDs),
		captureValues(&s.roles), captureObjects(&s.roleAttrs),
		captureValues(&s.parameterACLs), captureValues(&s.defaultACLs),
		captureValues(&s.compatObjects), captureObjects(&s.fdws), captureObjects(&s.accessMethods),
		captureObjects(&s.eventTriggers), c.foreignRowUndo(captureObjects(&s.foreignServers)), c.foreignRowUndo(captureObjects(&s.userMappings)),
		captureObjects(&s.casts), captureObjects(&s.transforms),
		captureObjects(&s.userOperators), captureObjects(&s.userOperatorFamilies), captureObjects(&s.userOperatorClasses),
		captureObjects(&s.statisticsObjs),
		captureObjects(&s.extensions), captureValues(&s.extensionMembers), captureObjects(&s.tablespaces),
	}
	for _, ns := range s.namespaces {
		caps = append(caps, captureValues(&ns.schemas), captureValues(&ns.schemaOwners), captureValues(&ns.schemaHeapTIDs),
			captureValues(&ns.hiddenBootstrap))
	}
	return caps
}

// undoJournalExempt names the map and slice fields of inMemoryState that
// captureRegistries leaves out, with the reason.
var undoJournalExempt = map[string]string{
	"namespaces":         "tables and indexes are noted per entry; the schema maps are captured per database",
	"comments":           "noted per entry (SetComment)",
	"builtinProcOwners":  "noted per entry (SetBuiltinProcOwner)",
	"catalogFileNodes":   "SetCatalogRelFileNode returns its own undo",
	"typeHeapTIDs":       "noted per entry (SetTypeHeapTID)",
	"attaches":           "marks of transactions in progress",
	"predefinedRoles":    "constant",
	"supersededIndexes":  "written at start only",
	"tempNamespaces":     "owned by the session, not by a transaction",
	"objectACLs":         "noteEntry",
	"roleACLDisplay":     "role spelling, not catalog state",
}

// entryChange is one map entry's change from (old, had) to (now, has). It is not
// undone if the entry has changed again. The maps are passed by address: some
// are made at their first entry.
func entryChange[K comparable, V any](m *map[K]V, k K, old, now V, had, has bool, same func(a, b V) bool) catalogChange {
	undo := func() {
		cur, ok := (*m)[k]
		if ok != has || ok && !same(cur, now) {
			return
		}
		if had {
			if *m == nil {
				*m = make(map[K]V)
			}
			(*m)[k] = old
		} else {
			delete(*m, k)
		}
	}
	return catalogChange{undo: undo, key: entryKey{unsafe.Pointer(m), k}, restore: func(b *viewBuilder) {
		if vm := viewMap(b, m); had {
			vm[k] = old
		} else {
			delete(vm, k)
		}
	}}
}

func runAll(fns []func()) func() {
	if len(fns) == 0 {
		return nil
	}
	return func() {
		for _, f := range fns {
			f()
		}
	}
}

// captureChildren captures the lists of the children of tables. A list is undone
// child by child: the undo of CREATE TABLE has its own way and may have taken its
// table from the list before the undo of a DETACH or DROP puts another one back.
func captureChildren(m *map[uint32][]uint32) undoCapture {
	before := make(map[uint32][]uint32, len(*m))
	for k, v := range *m {
		before[k] = slices.Clone(v)
	}
	return func() (changes []catalogChange) {
		note := func(k uint32, old, now []uint32, had, has bool) {
			ch := entryChange(m, k, old, slices.Clone(now), had, has, slices.Equal[[]uint32])
			ch.undo = func() {
				cur := (*m)[k]
				if back := undoChildren(old, now, cur); len(back) > 0 || had {
					(*m)[k] = back
				} else {
					delete(*m, k)
				}
			}
			changes = append(changes, ch)
		}
		for k, v := range *m {
			if old, had := before[k]; !had || !slices.Equal(old, v) {
				note(k, old, slices.Clone(v), had, true)
			}
		}
		for k, old := range before {
			if _, has := (*m)[k]; !has {
				note(k, old, nil, true, false)
			}
		}
		return changes
	}
}

// undoChildren reverses the change from old to now in cur: what it removed is
// back in its place, what it added is gone, other changes stay.
func undoChildren(old, now, cur []uint32) []uint32 {
	set := func(l []uint32) map[uint32]bool {
		m := make(map[uint32]bool, len(l))
		for _, oid := range l {
			m[oid] = true
		}
		return m
	}
	inOld, inNow, inCur := set(old), set(now), set(cur)
	var out []uint32
	for _, oid := range old {
		if inCur[oid] || !inNow[oid] {
			out = append(out, oid)
		}
	}
	for _, oid := range cur {
		if !inOld[oid] && !inNow[oid] {
			out = append(out, oid)
		}
	}
	return out
}

// captureValues captures a map whose values are plain data.
func captureValues[K comparable, V any](m *map[K]V) undoCapture {
	before := make(map[K]V, len(*m))
	for k, v := range *m {
		before[k] = cloneValue(v)
	}
	same := func(a, b V) bool { return reflect.DeepEqual(a, b) }
	return func() (changes []catalogChange) {
		for k, v := range *m {
			if old, had := before[k]; !had || !same(old, v) {
				changes = append(changes, entryChange(m, k, old, cloneValue(v), had, true, same))
			}
		}
		for k, old := range before {
			if _, has := (*m)[k]; !has {
				var none V
				changes = append(changes, entryChange(m, k, old, none, true, false, same))
			}
		}
		return changes
	}
}

// objectCopy is an object together with its content at capture time.
type objectCopy[T any] struct {
	p    *T
	data T
}

func copyObject[T any](p *T) objectCopy[T] {
	o := objectCopy[T]{p: p}
	if p != nil {
		o.data = cloneValue(*p)
	}
	return o
}

// undo reverses the in-place changes made to the object since the capture.
// Only the changed fields are put back: another session may have changed the
// others meanwhile.
func (o objectCopy[T]) undo() func() {
	if o.p == nil {
		return nil
	}
	old, cur := reflect.ValueOf(&o.data).Elem(), reflect.ValueOf(o.p).Elem()
	if cur.Kind() != reflect.Struct {
		return nil
	}
	var undos []func()
	for i := range cur.NumField() {
		dst, was := accessible(cur.Field(i)), accessible(old.Field(i))
		if isRuntimeField(cur.Type().Field(i)) || reflect.DeepEqual(was.Interface(), dst.Interface()) {
			continue
		}
		undos = append(undos, func() { dst.Set(was) })
	}
	return runAll(undos)
}

// change is undo as an element of an undoCapture's result.
func (o objectCopy[T]) change() []catalogChange {
	undo := o.undo()
	if undo == nil {
		return nil
	}
	return []catalogChange{{undo: undo, object: o.p, was: &o.data}}
}

func (o objectCopy[T]) object() (p, was any) { return o.p, &o.data }

// isRuntimeField reports the fields an object carries that are not part of
// its catalog definition: functions, and a table's statistics, which ANALYZE
// and pg_class updates undo themselves.
func isRuntimeField(f reflect.StructField) bool {
	return f.Type.Kind() == reflect.Func || f.Type == reflect.TypeFor[*TableStats]()
}

// captureObjects captures a map of objects mutators also change in place.
func captureObjects[K comparable, T any](m *map[K]*T) undoCapture {
	before := make(map[K]objectCopy[T], len(*m))
	for k, p := range *m {
		before[k] = copyObject(p)
	}
	return func() (changes []catalogChange) {
		for k, o := range before {
			changes = append(changes, o.change()...)
			if now, has := (*m)[k]; now != o.p || !has {
				changes = append(changes, entryChange(m, k, o.p, now, true, has, samePointer[T]))
			}
		}
		for k, now := range *m {
			if _, had := before[k]; !had {
				changes = append(changes, entryChange(m, k, nil, now, false, true, samePointer[T]))
			}
		}
		return changes
	}
}

func samePointer[T any](a, b *T) bool { return a == b }

// captureList captures an ordered list of objects.
func captureList[T any](list *[]*T) undoCapture {
	before := make([]objectCopy[T], len(*list))
	for i, p := range *list {
		before[i] = copyObject(p)
	}
	return func() (changes []catalogChange) {
		had := make(map[*T]bool, len(before))
		for _, o := range before {
			had[o.p] = true
			changes = append(changes, o.change()...)
		}
		remove := func(l *[]*T, p *T) {
			*l = slices.DeleteFunc(slices.Clone(*l), func(q *T) bool { return q == p })
		}
		for _, p := range *list {
			if !had[p] {
				changes = append(changes, catalogChange{undo: func() { remove(list, p) },
					key: entryKey{unsafe.Pointer(list), p}, restore: func(b *viewBuilder) { remove(viewList(b, list), p) }})
			}
		}
		insert := func(l *[]*T, i int, p *T) {
			if !slices.Contains(*l, p) {
				*l = slices.Insert(slices.Clone(*l), min(i, len(*l)), p)
			}
		}
		for i, o := range before {
			if !slices.Contains(*list, o.p) {
				changes = append(changes, catalogChange{undo: func() { insert(list, i, o.p) },
					key: entryKey{unsafe.Pointer(list), o.p}, restore: func(b *viewBuilder) { insert(viewList(b, list), i, o.p) }})
			}
		}
		return changes
	}
}

// noteEntry captures one entry of a map of plain data.
func noteEntry[K comparable, V any](l *catalogLock, m *map[K]V, k K) {
	if l.record == nil {
		return
	}
	old, had := (*m)[k]
	old = cloneValue(old)
	same := func(a, b V) bool { return reflect.DeepEqual(a, b) }
	l.note(func() []catalogChange {
		now, has := (*m)[k]
		if had == has && same(old, now) {
			return nil
		}
		return []catalogChange{entryChange(m, k, old, cloneValue(now), had, has, same)}
	})
}

// noteTable captures the table registered under key k and its content, before
// the caller changes either.
func (c *InMemory) noteTable(ns *tableNamespace, k string) {
	noteObjectEntry(&c.mu, &ns.tables, k)
}

// noteIndex is noteTable for the index registered under key k, owned by the
// table tableOID.
func (c *InMemory) noteIndex(ns *tableNamespace, k string, tableOID uint32) {
	if c.mu.record == nil {
		return
	}
	noteObjectEntry(&c.mu, &ns.indexes, k)
	old, had := ns.byTable[tableOID][k]
	c.mu.note(func() []catalogChange {
		now, has := ns.byTable[tableOID][k]
		if had == has && old == now {
			return nil
		}
		undo := func() {
			if cur, ok := ns.byTable[tableOID][k]; ok != has || cur != now {
				return
			}
			if !had {
				delete(ns.byTable[tableOID], k)
				if len(ns.byTable[tableOID]) == 0 {
					delete(ns.byTable, tableOID)
				}
				return
			}
			if ns.byTable[tableOID] == nil {
				ns.byTable[tableOID] = map[string]*Index{}
			}
			ns.byTable[tableOID][k] = old
		}
		return []catalogChange{{undo: undo, key: entryKey{unsafe.Pointer(&ns.byTable), k}, restore: func(b *viewBuilder) {
			if inner := b.indexesOfTable(&ns.byTable, tableOID); had {
				inner[k] = old
			} else {
				delete(inner, k)
			}
		}}}
	})
}

func noteObjectEntry[T any](l *catalogLock, m *map[string]*T, k string) {
	if l.record == nil {
		return
	}
	old, had := (*m)[k]
	o := copyObject(old)
	l.note(func() []catalogChange {
		changes := o.change()
		if now, has := (*m)[k]; had != has || old != now {
			changes = append(changes, entryChange(m, k, old, now, had, has, samePointer[T]))
		}
		return changes
	})
}

// objectTracker captures objects the caller of a handle changes in place.
type objectTracker struct {
	lookups bool // capture what table and index lookups return
	seen    map[any]bool
	// conflict says that a transaction in progress has changed the same.
	conflict bool
	imaged   map[any]bool // those whose image other sessions see
	objects []objectUndoer
}

// TrackRelations makes a WithUndo handle capture every table and index its
// lookups return from now on. An ALTER TABLE, CREATE TRIGGER and their like
// change the *Table they looked up in place; TrackedUndo reverses that. The
// caller holds the lock that keeps another session from altering the
// relations it looks up.
func (c *InMemory) TrackRelations() {
	if c.touched != nil {
		c.touched.lookups = true
	}
}

// Assign runs assignments to the fields of objects of the registries. Made outside
// the lock, another session that changes the catalog at that moment would take them
// for its own (captureObjects). change must not use the catalog.
func (c *InMemory) Assign(change func()) {
	c.rw.Lock()
	defer c.rw.Unlock()
	change()
}

// Track captures objects the caller is about to change in place, for
// TrackedUndo. It does nothing on a handle that records no undo.
func Track[T any](c *InMemory, objects ...*T) {
	if c.touched == nil {
		return
	}
	if c.mu.writer != nil {
		c.rw.Lock()
		defer c.rw.Unlock()
	} else {
		c.rw.RLock()
		defer c.rw.RUnlock()
	}
	for _, p := range objects {
		if p != nil {
			trackObject(c, p)
		}
	}
}

// Tracks reports whether Track does something.
func (c *InMemory) Tracks() bool { return c.touched != nil }

// TrackedUndo returns the function reversing the in-place changes made to
// the tracked objects, nil when there are none.
func (c *InMemory) TrackedUndo() func() {
	if c.touched == nil {
		return nil
	}
	undo := undoObjects(&c.rw, c.touched.objects)
	if c.mu.writer != nil {
		c.showUntouched()
	}
	return c.touched.andUndone(&c.rw, c.mu.writer, undo)
}

// andUndone adds to undo that the objects first changed here are as before.
func (t *objectTracker) andUndone(rw *sync.RWMutex, writer changeWriter, undo func()) func() {
	if undo == nil || writer == nil {
		return undo
	}
	return func() {
		undo()
		rw.Lock()
		defer rw.Unlock()
		for p := range t.imaged {
			writer.undone(p)
		}
	}
}

// showUntouched forgets the images of tracked objects that have not changed.
func (c *InMemory) showUntouched() {
	c.rw.Lock()
	defer c.rw.Unlock()
	for _, o := range c.touched.objects {
		p, _ := o.object()
		c.mu.writer.settle(p, o.undo() != nil, c.touched.imaged[p])
	}
}

func (c *InMemory) touch(tables ...*Table) {
	if c.touched == nil || !c.touched.lookups {
		return
	}
	for _, t := range tables {
		if t != nil && (!t.Virtual || t.View != nil) {
			Track(c, t)
		}
	}
}

func (c *InMemory) touchIndex(indexes ...*Index) {
	if c.touched != nil && c.touched.lookups {
		Track(c, indexes...)
	}
}

func trackObject[T any](c *InMemory, p *T) {
	tr := c.touched
	if tr.seen[p] {
		return
	}
	tr.seen[p] = true
	o := copyObject(p)
	tr.objects = append(tr.objects, o)
	if c.mu.writer != nil && c.mu.writer.track(p, &o.data) {
		tr.imaged[p] = true
	}
}

// objectUndoer is an objectCopy of any type.
type objectUndoer interface {
	undo() func()
	object() (p, was any)
}

func undoObjects(rw *sync.RWMutex, objects []objectUndoer) func() {
	rw.RLock()
	var undos []func()
	for _, o := range objects {
		if u := o.undo(); u != nil {
			undos = append(undos, u)
		}
	}
	rw.RUnlock()
	all := runAll(undos)
	if all == nil {
		return nil
	}
	return func() {
		rw.Lock()
		defer rw.Unlock()
		all()
	}
}

// accessible lifts reflect's write protection of an unexported field of an
// addressable struct.
func accessible(v reflect.Value) reflect.Value {
	return reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
}

// cloneValue copies v with the slices, maps and structs it holds by value.
// Pointers, interfaces and functions stay shared: an object reached through
// one is either immutable (a parsed expression) or captured on its own.
func cloneValue[T any](v T) T {
	if holdsReferences(reflect.TypeFor[T]()) {
		cloneInto(reflect.ValueOf(&v).Elem())
	}
	return v
}

func cloneInto(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			if holdsReferences(v.Type().Field(i).Type) {
				cloneInto(accessible(v.Field(i)))
			}
		}
	case reflect.Array:
		for i := range v.Len() {
			cloneInto(v.Index(i))
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		n := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(n, v)
		if holdsReferences(v.Type().Elem()) {
			for i := range n.Len() {
				cloneInto(n.Index(i))
			}
		}
		v.Set(n)
	case reflect.Map:
		if v.IsNil() {
			return
		}
		n := reflect.MakeMapWithSize(v.Type(), v.Len())
		deep := holdsReferences(v.Type().Elem())
		for it := v.MapRange(); it.Next(); {
			e := it.Value()
			if deep {
				c := reflect.New(e.Type()).Elem()
				c.Set(e)
				cloneInto(c)
				e = c
			}
			n.SetMapIndex(it.Key(), e)
		}
		v.Set(n)
	}
}

var holdsReferencesCache sync.Map // reflect.Type → bool

// holdsReferences reports whether a plain copy of t shares a slice or map
// with the original.
func holdsReferences(t reflect.Type) bool {
	if v, ok := holdsReferencesCache.Load(t); ok {
		return v.(bool)
	}
	holds := false
	switch t.Kind() {
	case reflect.Slice, reflect.Map:
		holds = true
	case reflect.Array:
		holds = holdsReferences(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			holds = holds || holdsReferences(t.Field(i).Type)
		}
	}
	holdsReferencesCache.Store(t, holds)
	return holds
}

// captureRoutines captures the routine registry for a Routines handle with
// undo.
func (s *routineStore) captureRoutines() []undoCapture {
	caps := []undoCapture{captureObjects(&s.byKey), captureValues(&s.byName), captureValues(&s.heapTIDs)}
	return []undoCapture{func() (changes []catalogChange) {
		for _, c := range caps {
			changes = append(changes, c()...)
		}
		if len(changes) > 0 {
			// The undo functions run newest first.
			changes = append([]catalogChange{{undo: s.reindex}}, changes...)
		}
		return changes
	}}
}

// reindex makes byOID and names from byKey.
func (s *routineStore) reindex() {
	clear(s.byOID)
	clear(s.names)
	for _, r := range s.byKey {
		s.byOID[r.OID] = r
		s.names[strings.ToLower(r.Name)]++
	}
}

// withUndo returns the same registry handle with its changes handed to
// record, as InMemory.WithUndo.
func (rs *Routines) withUndo(record func(undo func())) *Routines {
	v := rs.handle()
	v.mu.captures, v.mu.record = rs.live.captureRoutines, record
	return v
}

// RoutineSnapshot is the content of routines at one moment.
type RoutineSnapshot struct {
	rs       *Routines
	routines []objectUndoer
	imaged   []bool
}

// SnapshotRoutines captures routines for a statement that changes them in
// place rather than through a mutator.
func (rs *Routines) SnapshotRoutines(routines []*Routine) *RoutineSnapshot {
	rs.rw.Lock()
	defer rs.rw.Unlock()
	s := &RoutineSnapshot{rs: rs}
	for _, r := range routines {
		o := copyObject(r)
		s.routines = append(s.routines, o)
		s.imaged = append(s.imaged, rs.mu.writer != nil && rs.mu.writer.track(r, &o.data))
	}
	return s
}

// Undo returns the function reversing the in-place changes made since the
// snapshot, nil when there are none.
func (s *RoutineSnapshot) Undo() func() {
	undo := undoObjects(&s.rs.rw, s.routines)
	if w := s.rs.mu.writer; w != nil {
		s.rs.rw.Lock()
		defer s.rs.rw.Unlock()
		for i, o := range s.routines {
			p, _ := o.object()
			w.settle(p, o.undo() != nil, s.imaged[i])
		}
		t := &objectTracker{imaged: map[any]bool{}}
		for i, o := range s.routines {
			if p, _ := o.object(); s.imaged[i] {
				t.imaged[p] = true
			}
		}
		undo = t.andUndone(&s.rs.rw, w, undo)
	}
	return undo
}
