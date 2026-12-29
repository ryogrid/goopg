package catalog

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Changes of transactions in progress.
//
// In PostgreSQL a catalog row that a transaction in progress has written is
// invisible to every other one. The registries here hold one value per object,
// the newest. So for each change of a transaction the catalog keeps what was
// there before (an image), from the same comparison that gives the undo
// function (undo_journal.go), until the transaction ends. While there are
// images, the handle of another session reads a view: a copy of the state with
// the images in place of the changes. The handle looks for the right state each
// time it takes the lock for reading, so that a commit is seen by the next
// lookup, as after AcceptInvalidationMessages. Whoever takes the lock for
// writing gets the live state.
//
// A handle without a session (NewInMemory's) always reads the live state.

// sharedState is what the handles of a registry store (the catalog, the
// routines, the publications) have in common: its live state S, the lock, and
// the changes of the transactions in progress. The lock guards all but the
// atomics and the cache of views.
type sharedState[S any] struct {
	rw   sync.RWMutex // taken through the mu of a handle
	live *S
	// version counts the critical sections that could change the state.
	version atomic.Uint64

	images  atomic.Int64  // of all writers
	redefs  atomic.Uint64 // see InMemory.Redefinitions
	writers []*catalogWriter
	epoch   uint64 // moves with every change of an image

	// outdated is told that something looks different to some session than
	// before: a plan made with it must not run again.
	outdated  func()
	published func()
	// finish completes a view; serial is different for each.
	finish func(b *viewBuilder, view *S, objects map[any]any, serial uint64)

	viewMu     sync.Mutex
	viewSerial uint64
	views      map[string]*stateView[S] // by session, "" for one without changes
}

type stateView[S any] struct {
	state          *S
	version, epoch uint64
}

// sessionReader makes a handle read as its session should.
type sessionReader[S any] struct {
	shared *sharedState[S]
	handle **S // what the handle reads
	viewer string
	onView atomic.Bool // *handle is a view
	mu     sync.Mutex  // for a change of the two
}

// changeHider hides the changes made through a handle.
type changeHider[S any] struct {
	shared *sharedState[S]
	viewer string
	// atEnd registers a function to run when the transaction ends.
	atEnd func(func())
	// conflict is set when a transaction in progress has changed the same.
	conflict *bool
}

// catalogWriter is a transaction that has changed the catalog.
type catalogWriter struct {
	session string
	entries map[entryKey]func(b *viewBuilder)
	order   []entryKey // of entries, oldest first
	objects map[any]*objectImage
	// undone are to forget the images of changes that ROLLBACK TO has undone.
	undone []func()
}

type entryKey struct {
	registry unsafe.Pointer
	key      any
}

// objectImage is an object as it was before the transaction changed it in place.
type objectImage struct {
	was any // the pointer to show in place of the object
	// implied says that only the table of this index has changed.
	implied bool
}

// SetPlansOutdated sets what is called when plans made so far may have
// definitions that their session must not use any more.
func (c *InMemory) SetPlansOutdated(f func()) {
	c.rw.Lock()
	defer c.rw.Unlock()
	c.outdated = f
	rs := c.live.routines
	rs.rw.Lock()
	defer rs.rw.Unlock()
	rs.outdated = f
}

// Uncommitted makes the changes of a WithUndo handle, and those of its
// Routines, invisible to other sessions until the end of the transaction. atEnd
// registers a function that runs then, before the transaction releases its locks.
func (c *InMemory) Uncommitted(atEnd func(func())) {
	if c.mu.record != nil && c.viewer != "" {
		c.atEnd = atEnd
		c.mu.writer = &changeHider[inMemoryState]{&c.sharedState, c.viewer, atEnd, &c.touched.conflict}
	}
}

// Redefinitions moves before a transaction changes a definition in place that
// another session may have in its hands, and when a transaction with changes ends.
func (c *InMemory) Redefinitions() uint64 {
	return c.redefs.Load() + c.live.routines.redefs.Load()
}

// ConflictingChange reports that the handle has changed what another
// transaction in progress has changed as well. PostgreSQL waits for that one
// and fails if it commits (simple_heap_update).
func (c *InMemory) ConflictingChange() bool { return c.touched != nil && c.touched.conflict }

// HasUncommitted reports whether the session's transaction has changed the
// catalog. Its plans are not for others, and those of others not for it.
func (c *InMemory) HasUncommitted() bool {
	return c.has(c.viewer) || c.live.routines.has(c.viewer)
}

// KeepUncommitted leaves the changes of the session invisible to all, also to
// the session itself, until the transaction ends: PREPARE TRANSACTION.
func (c *InMemory) KeepUncommitted() {
	c.keep(c.viewer)
	c.live.routines.keep(c.viewer)
}

func (u *sharedState[S]) has(session string) bool {
	if session == "" || u.images.Load() == 0 {
		return false
	}
	u.rw.RLock()
	defer u.rw.RUnlock()
	return u.writer(session) != nil
}

func (u *sharedState[S]) keep(session string) {
	u.rw.Lock()
	defer u.rw.Unlock()
	if w := u.writer(session); w != nil && session != "" {
		w.session = "\x00prepared"
		u.epoch++
	}
}

func (u *sharedState[S]) writer(session string) *catalogWriter {
	for _, w := range u.writers {
		if w.session == session {
			return w
		}
	}
	return nil
}

// writerLocked is the writer of the session. Caller holds the lock.
func (h *changeHider[S]) writerLocked() *catalogWriter {
	w := h.shared.writer(h.viewer)
	if w == nil {
		w = &catalogWriter{session: h.viewer, entries: map[entryKey]func(*viewBuilder){}, objects: map[any]*objectImage{}}
		h.shared.writers = append(h.shared.writers, w)
		h.atEnd(func() { h.shared.publish(w) })
	}
	return w
}

// hide keeps the image of a change that was made under the lock. If it is the first
// one of the object or entry, undone is to be called when the change is undone.
func (h *changeHider[S]) hide(ch catalogChange) (undone func()) {
	if ch.object == nil && ch.restore == nil {
		return nil
	}
	w := h.writerLocked()
	if ch.object == nil {
		added, conflict := h.shared.addEntry(w, ch.key, ch.restore)
		if conflict {
			*h.conflict = true
		}
		if !added {
			return nil
		}
		return func() { w.undone = append(w.undone, func() { h.shared.forgetEntry(w, ch.key) }) }
	}
	added := h.shared.addObject(w, ch.object, ch.was)
	if h.shared.conflicts(w, ch.object) {
		*h.conflict = true
	}
	if !added {
		return nil
	}
	return func() { h.undone(ch.object) }
}

// undone notes that the first change of object p has been undone. Caller holds
// the lock.
func (h *changeHider[S]) undone(p any) {
	if w := h.shared.writer(h.viewer); w != nil {
		w.undone = append(w.undone, func() { h.shared.forgetObject(w, p) })
	}
}

// ShowUndone forgets the images of what ROLLBACK TO has undone, so that other
// transactions can change it.
func (c *InMemory) ShowUndone() {
	c.showUndone(c.viewer)
	c.live.routines.showUndone(c.viewer)
}

func (u *sharedState[S]) showUndone(session string) {
	if session == "" || u.images.Load() == 0 {
		return
	}
	u.rw.Lock()
	defer u.rw.Unlock()
	if w := u.writer(session); w != nil {
		undone := w.undone
		w.undone = nil
		for _, forget := range undone {
			forget()
		}
	}
}

func (u *sharedState[S]) forgetEntry(w *catalogWriter, key entryKey) {
	if _, has := w.entries[key]; has {
		delete(w.entries, key)
		w.order = slices.DeleteFunc(w.order, func(k entryKey) bool { return k == key })
		u.changed(-1)
	}
}

// track hides a change in place that is about to be made. It reports whether
// the object had no image yet.
func (h *changeHider[S]) track(p, was any) bool {
	return h.shared.addObject(h.writerLocked(), p, was)
}

// settle ends track for an object: an unchanged one, imaged by track, is shown
// again.
func (h *changeHider[S]) settle(p any, changed, imaged bool) {
	w := h.shared.writer(h.viewer)
	if changed {
		if h.shared.conflicts(w, p) {
			*h.conflict = true
		}
	} else if imaged && w != nil {
		h.shared.forgetObject(w, p)
	}
}

// publish makes the state visible as w leaves it.
func (u *sharedState[S]) publish(w *catalogWriter) {
	u.rw.Lock()
	defer u.rw.Unlock()
	u.writers = slices.DeleteFunc(slices.Clone(u.writers), func(x *catalogWriter) bool { return x == w })
	u.changed(-len(w.entries) - len(w.objects))
	if len(u.writers) == 0 {
		u.viewMu.Lock()
		u.views = nil
		u.viewMu.Unlock()
	}
	u.version.Add(1)
	if u.published != nil {
		u.published()
	}
	u.plansOutdated()
}

func (u *sharedState[S]) changed(images int) {
	u.images.Add(int64(images))
	u.epoch++
}

func (u *sharedState[S]) plansOutdated() {
	u.redefs.Add(1)
	if u.outdated != nil {
		u.outdated()
	}
}

// conflicts reports whether another writer has changed the object p, or that p is
// the image of it that this session has been shown.
func (u *sharedState[S]) conflicts(w *catalogWriter, p any) bool {
	for _, x := range u.writers {
		if x == w {
			continue
		}
		if img := x.objects[p]; img != nil && !img.implied {
			return true
		}
		for _, img := range x.objects {
			if img.was == p {
				return true
			}
		}
	}
	return false
}

// addEntry keeps how to give a view the entry key of a registry as it was. It
// reports whether that is new, and a conflict with another writer.
func (u *sharedState[S]) addEntry(w *catalogWriter, key entryKey, restore func(*viewBuilder)) (added, conflict bool) {
	for _, x := range u.writers {
		_, has := x.entries[key]
		conflict = conflict || has && x != w
	}
	if _, has := w.entries[key]; !has {
		w.entries[key] = restore
		w.order = append(w.order, key)
		u.changed(1)
		added = true
	}
	return added, conflict
}

// addObject keeps was, the content of object p before a change in place. It
// reports whether there was no image yet.
func (u *sharedState[S]) addObject(w *catalogWriter, p, was any) (added bool) {
	if img, has := w.objects[p]; has && !img.implied {
		return false
	} else if !has {
		u.changed(1)
	}
	w.objects[p] = &objectImage{was: was}
	switch old := was.(type) {
	case *Table:
		for _, idx := range u.indexesOf(p.(*Table)) {
			img, has := w.objects[idx]
			if !has {
				img = &objectImage{was: idx, implied: true}
				u.changed(1)
			}
			w.objects[idx] = &objectImage{was: indexOf(img.was.(*Index), old), implied: img.implied}
		}
	case *Index:
		if img, has := w.objects[old.Table]; has {
			w.objects[p] = &objectImage{was: indexOf(old, img.was.(*Table))}
		}
	}
	u.epoch++
	switch p.(type) {
	case *Table, *Index:
		u.plansOutdated()
	default:
		u.redefs.Add(1)
	}
	return true
}

func indexOf(idx *Index, t *Table) *Index {
	cp := *idx
	cp.Table = t
	return &cp
}

func (u *sharedState[S]) indexesOf(t *Table) []*Index {
	st, ok := any(u.live).(*inMemoryState)
	if !ok {
		return nil
	}
	ns := st.namespaces[NamespaceDBOid(t.DBOid)]
	if ns == nil {
		return nil
	}
	return slices.Collect(maps.Values(ns.byTable[t.OID]))
}

// forgetObject removes the image of an object that was looked up for a change
// but did not change.
func (u *sharedState[S]) forgetObject(w *catalogWriter, p any) {
	img := w.objects[p]
	if img == nil {
		return
	}
	if idx, ok := p.(*Index); ok {
		if tbl := w.objects[idx.Table]; tbl != nil {
			w.objects[p] = &objectImage{was: indexOf(idx, tbl.was.(*Table)), implied: true}
			u.epoch++
			return
		}
	}
	if t, ok := p.(*Table); ok {
		for _, idx := range u.indexesOf(t) {
			if img := w.objects[idx]; img != nil && img.implied {
				delete(w.objects, idx)
				u.changed(-1)
			} else if img != nil {
				w.objects[idx] = &objectImage{was: indexOf(img.was.(*Index), t)}
			}
		}
	}
	delete(w.objects, p)
	u.changed(-1)
	u.plansOutdated()
}

// reads makes the handle whose state is at handle read as session viewer, nil
// for the live state.
func (u *sharedState[S]) reads(handle **S, viewer string) stateReader {
	if viewer == "" {
		return nil
	}
	return &sessionReader[S]{shared: u, handle: handle, viewer: viewer}
}

// enter is called with the lock held for reading.
func (r *sessionReader[S]) enter() {
	if r.plain() {
		return
	}
	st := r.shared.live
	if r.shared.images.Load() != 0 {
		st = r.shared.viewFor(r.viewer)
	}
	r.set(st)
}

// plain reports that the handle has the live state, and that it is the right one.
func (r *sessionReader[S]) plain() bool { return r.shared.images.Load() == 0 && !r.onView.Load() }

// enterLive is called with the lock held for writing.
func (r *sessionReader[S]) enterLive() { r.set(r.shared.live) }

func (r *sessionReader[S]) set(st *S) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if *r.handle != st {
		*r.handle = st
		r.onView.Store(st != r.shared.live)
	}
}

// state is what the handle reads now.
func (c *InMemory) state() *inMemoryState {
	if c.mu.reader == nil || c.mu.reader.plain() {
		return c.live
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.inMemoryState
}

// viewFor is the state as session sees it. Caller holds the lock for reading.
func (u *sharedState[S]) viewFor(session string) *S {
	if u.writer(session) == nil {
		session = ""
	} else if len(u.writers) == 1 {
		return u.live
	}
	version := u.version.Load()
	u.viewMu.Lock()
	defer u.viewMu.Unlock()
	if v := u.views[session]; v != nil && v.version == version && v.epoch == u.epoch {
		return v.state
	}
	if u.views == nil {
		u.views = map[string]*stateView[S]{}
	}
	v := &stateView[S]{state: u.buildView(session), version: version, epoch: u.epoch}
	u.views[session] = v
	return v.state
}

func (u *sharedState[S]) buildView(session string) *S {
	view := *u.live
	b := &viewBuilder{live: unsafe.Pointer(u.live), view: unsafe.Pointer(&view), size: unsafe.Sizeof(view), copied: map[unsafe.Pointer]bool{}}
	b.catalog, _ = any(u.live).(*inMemoryState)
	b.catalogView, _ = any(&view).(*inMemoryState)
	objects := map[any]any{}
	for _, w := range slices.Backward(u.writers) {
		if w.session == session && session != "" {
			continue
		}
		for _, k := range slices.Backward(w.order) {
			w.entries[k](b)
		}
		for p, img := range w.objects {
			objects[p] = img.was
		}
	}
	if len(objects) > 0 {
		b.replaceObjects(reflect.ValueOf(&view).Elem(), objects)
	}
	u.viewSerial++
	if u.finish != nil {
		u.finish(b, &view, objects, 1<<63|u.viewSerial)
	}
	return &view
}

// finishView is sharedState.finish of the catalog.
func finishView(b *viewBuilder, view *inMemoryState, objects map[any]any, serial uint64) {
	view.viewVersion = serial
	view.partitionDescs, view.rights = &sync.Map{}, &rightsCache{}
}

// viewBuilder makes a view. The registries without a change are those of the
// live state: they change only with the version, which ends the view.
type viewBuilder struct {
	live, view unsafe.Pointer // of the state
	size       uintptr
	copied     map[unsafe.Pointer]bool

	// Of the catalog only; namespaces are those of the view, by database.
	catalog, catalogView *inMemoryState
	namespaces           map[uint32]*tableNamespace
}

// rebase is the field of the view for a field of the live state, nil when the
// database of the field is gone.
func (b *viewBuilder) rebase(field unsafe.Pointer) unsafe.Pointer {
	in := func(base unsafe.Pointer, size uintptr) bool {
		return uintptr(field) >= uintptr(base) && uintptr(field) < uintptr(base)+size
	}
	if in(b.live, b.size) {
		return unsafe.Add(b.view, uintptr(field)-uintptr(b.live))
	}
	if b.catalog == nil {
		return nil
	}
	for db, ns := range b.catalog.namespaces {
		if in(unsafe.Pointer(ns), unsafe.Sizeof(*ns)) {
			return unsafe.Add(unsafe.Pointer(b.namespace(db)), uintptr(field)-uintptr(unsafe.Pointer(ns)))
		}
	}
	return nil
}

func (b *viewBuilder) namespace(db uint32) *tableNamespace {
	ns := b.namespaces[db]
	if ns == nil {
		if b.namespaces == nil {
			b.namespaces = map[uint32]*tableNamespace{}
			b.catalogView.namespaces = maps.Clone(b.catalogView.namespaces)
		}
		cp := *b.catalog.namespaces[db]
		ns = &cp
		b.namespaces[db], b.catalogView.namespaces[db] = ns, ns
	}
	return ns
}

// viewMap is the view's own copy of the registry at m in the live state.
func viewMap[K comparable, V any](b *viewBuilder, m *map[K]V) map[K]V {
	p := b.rebase(unsafe.Pointer(m))
	if p == nil {
		return map[K]V{}
	}
	vm := (*map[K]V)(p)
	if !b.copied[p] {
		b.copied[p] = true
		if *vm = maps.Clone(*vm); *vm == nil {
			*vm = map[K]V{}
		}
	}
	return *vm
}

// indexesOfTable is viewMap for an entry of tableNamespace.byTable.
func (b *viewBuilder) indexesOfTable(byTable *map[uint32]map[string]*Index, tableOID uint32) map[string]*Index {
	outer := viewMap(b, byTable)
	inner := maps.Clone(outer[tableOID])
	if inner == nil {
		inner = map[string]*Index{}
	}
	outer[tableOID] = inner
	return inner
}

// replaceObjects puts the images of objects into every registry that has them.
func (b *viewBuilder) replaceObjects(state reflect.Value, objects map[any]any) {
	kinds := map[reflect.Type]bool{}
	for p := range objects {
		kinds[reflect.TypeOf(p)] = true
	}
	b.replaceIn(state, kinds, objects)
	if !kinds[reflect.TypeFor[*Table]()] && !kinds[reflect.TypeFor[*Index]()] {
		return
	}
	for db, ns := range b.catalog.namespaces {
		b.replaceIn(reflect.ValueOf(b.namespace(db)).Elem(), kinds, objects)
		for p, was := range objects {
			idx, ok := p.(*Index)
			if !ok || idx.Table == nil {
				continue
			}
			for k, have := range viewMap(b, &ns.byTable)[idx.Table.OID] {
				if have == idx {
					b.indexesOfTable(&ns.byTable, idx.Table.OID)[k] = was.(*Index)
				}
			}
		}
	}
}

// replaceIn replaces the objects in the map and slice fields of a struct of the view.
func (b *viewBuilder) replaceIn(st reflect.Value, kinds map[reflect.Type]bool, objects map[any]any) {
	for i := range st.NumField() {
		f := st.Field(i)
		if k := f.Kind(); k != reflect.Map && k != reflect.Slice || !kinds[f.Type().Elem()] {
			continue
		}
		f = accessible(f)
		p := unsafe.Pointer(f.UnsafeAddr())
		var cp reflect.Value // made at the first replacement
		if f.Kind() == reflect.Slice {
			for n := range f.Len() {
				if was, has := objects[f.Index(n).Interface()]; has {
					if !cp.IsValid() {
						cp = reflect.MakeSlice(f.Type(), f.Len(), f.Len())
						reflect.Copy(cp, f)
					}
					cp.Index(n).Set(reflect.ValueOf(was))
				}
			}
			if cp.IsValid() {
				f.Set(cp)
			}
			continue
		}
		for it := f.MapRange(); it.Next(); {
			if was, has := objects[it.Value().Interface()]; has {
				if !cp.IsValid() {
					cp = reflect.MakeMapWithSize(f.Type(), f.Len())
				}
				cp.SetMapIndex(it.Key(), reflect.ValueOf(was))
			}
		}
		if !cp.IsValid() {
			continue
		}
		if !b.copied[p] {
			b.copied[p] = true
			for it := f.MapRange(); it.Next(); {
				if !cp.MapIndex(it.Key()).IsValid() {
					cp.SetMapIndex(it.Key(), it.Value())
				}
			}
			f.Set(cp)
			continue
		}
		for it := cp.MapRange(); it.Next(); {
			f.SetMapIndex(it.Key(), it.Value())
		}
	}
}

// viewList is the slice of the view for the one at list in the live state.
func viewList[T any](b *viewBuilder, list *[]*T) *[]*T {
	return cmp.Or((*[]*T)(b.rebase(unsafe.Pointer(list))), new([]*T))
}
