package catalog

import (
	"cmp"
	"math"
	"slices"
)

// The history of the publications for logical decoding.
//
// pgoutput reads the publications with the historic snapshot of the change it
// decodes. goopg's registry has only the present state, and a walsender may
// decode long after the change: rows inserted before an ALTER PUBLICATION ...
// DROP TABLE would be lost, others sent though they were not published. So each
// change of a publication keeps the state it replaces, with the WAL position up
// to which that was valid. xlog.DecodingHistory does the same for the
// definitions of the relations; it stores both in the WAL and reads them after a
// restart. A change that another transaction makes between a DDL and its commit
// sees the DDL.

// PublicationVersion is a former state of all publications.
type PublicationVersion struct {
	Until        uint64 // valid for the changes that end at or before it
	Publications map[string]*Publication
}

// SetPublicationHistorySource makes the registry call fn before each change of
// the publications. fn may store the state that the change replaces, and returns
// it with its position; keep is false if nothing will be decoded, so that the
// history is not needed. ok is false for a change that is no DDL of this server
// (a standby follows its primary). Entries below oldest are not needed any more.
func (p *PubSub) SetPublicationHistorySource(fn func(pubs map[string]*Publication) (v PublicationVersion, oldest uint64, keep, ok bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.histSource = fn
}

// changePublications locks the registry for a change of the publications, and
// returns the function that ends it.
func (p *PubSub) changePublications() (done func()) {
	p.mu.Lock()
	p.keepPublicationVersion()
	return func() {
		p.mu.Unlock()
		p.pubGen.Add(1)
	}
}

// keepPublicationVersion is called with the lock held, before the change. A
// Publication's lists and maps are replaced, never changed, so that a shallow
// copy is enough.
func (p *PubSub) keepPublicationVersion() {
	if p.histSource == nil {
		return
	}
	v, oldest, keep, ok := p.histSource(copyPublications(p.publications))
	switch {
	case !ok:
	case keep:
		p.addVersions(oldest, v)
	default:
		p.pubHistory = nil
	}
}

// AddPublicationVersions adds former states that were read from the WAL.
func (p *PubSub) AddPublicationVersions(oldest uint64, vs ...PublicationVersion) {
	p.mu.Lock()
	p.addVersions(oldest, vs...)
	p.mu.Unlock()
	p.pubGen.Add(1)
}

func (p *PubSub) addVersions(oldest uint64, vs ...PublicationVersion) {
	h := slices.DeleteFunc(slices.Concat(p.pubHistory, vs), func(v PublicationVersion) bool { return v.Until < oldest })
	slices.SortStableFunc(h, func(a, b PublicationVersion) int { return cmp.Compare(a.Until, b.Until) })
	// Of two states until the same position only the first can hold for a change.
	p.pubHistory = slices.CompactFunc(h, func(a, b PublicationVersion) bool { return a.Until == b.Until })
}

func copyPublications(in map[string]*Publication) map[string]*Publication {
	out := make(map[string]*Publication, len(in))
	for k, pub := range in {
		cp := *pub
		out[k] = &cp
	}
	return out
}

// PublicationsAt returns a registry with the publications as they were for a
// change that ends at lsn, and the positions (after, until] for which that is the
// state. 0 asks for the present.
func (p *PubSub) PublicationsAt(lsn uint64) (view *PubSub, after, until uint64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pubs, until := p.publications, uint64(math.MaxUint64)
	for _, v := range p.pubHistory {
		if lsn != 0 && lsn <= v.Until {
			pubs, until = v.Publications, v.Until
			break
		}
		after = v.Until
	}
	view = NewPubSub()
	view.publications = copyPublications(pubs)
	return view, after, until
}
