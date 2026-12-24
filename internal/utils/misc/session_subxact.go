package misc

// gucSubxact holds what an open subtransaction changed, for undoing it: the
// part of guc.c's GucStack that AtEOXact_GUC(false, nestLevel) needs.
type gucSubxact struct {
	prior      map[string]gucPrior // by lower-cased key, before the first change
	overridden []gucOverride       // marks set on the nest levels of routines
}

// gucPrior is a setting's value in each layer; nil means it had none.
type gucPrior struct{ local, session *string }

type gucOverride struct {
	level *gucSaveLevel
	key   string
}

// BeginSubxact opens a subtransaction's nest level.
func (s *SessionRegistry) BeginSubxact() {
	s.subxacts = append(s.subxacts, gucSubxact{})
}

// EndSubxacts closes the levels of the subtransactions above depth. On abort
// every setting changed in them, by SET as well as SET LOCAL, goes back to its
// value from before; on commit the changes belong to the parent.
func (s *SessionRegistry) EndSubxacts(depth int, committed bool) {
	for len(s.subxacts) > depth {
		top := s.subxacts[len(s.subxacts)-1]
		s.subxacts = s.subxacts[:len(s.subxacts)-1]
		if !committed {
			s.undoSubxact(top)
			continue
		}
		if len(s.subxacts) == 0 {
			continue // endXact undoes what the transaction changed
		}
		parent := &s.subxacts[len(s.subxacts)-1]
		for key, p := range top.prior {
			parent.record(key, p)
		}
		parent.overridden = append(parent.overridden, top.overridden...)
	}
}

func (s *SessionRegistry) undoSubxact(x gucSubxact) {
	for _, o := range x.overridden {
		delete(o.level.overridden, o.key)
	}
	for key, p := range x.prior {
		_, before, _ := s.Get(key)
		restoreLayer(s.local, key, p.local)
		restoreLayer(s.session, key, p.session)
		v, ok := s.lookupVariable(key)
		if !ok {
			continue
		}
		_, after, _ := s.Get(key)
		if after != before {
			s.report(v, key)
		}
		s.global.invokeOnChange(v.Name, after)
	}
}

func restoreLayer(layer map[string]string, key string, prior *string) {
	if prior == nil {
		delete(layer, key)
	} else {
		layer[key] = *prior
	}
	noteChange()
}

func (x *gucSubxact) record(key string, p gucPrior) {
	if _, already := x.prior[key]; already {
		return
	}
	if x.prior == nil {
		x.prior = map[string]gucPrior{}
	}
	x.prior[key] = p
}

// journalSubxact is called before every change of a setting's session or local
// value.
func (s *SessionRegistry) journalSubxact(key string) {
	if len(s.subxacts) == 0 {
		return
	}
	var p gucPrior
	if v, ok := s.local[key]; ok {
		p.local = &v
	}
	if v, ok := s.session[key]; ok {
		p.session = &v
	}
	s.subxacts[len(s.subxacts)-1].record(key, p)
}
