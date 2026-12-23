package catalog

import "math"

// The history of the publications for logical decoding.
//
// pgoutput reads the publications with the historic snapshot of the change it
// decodes. goopg's registry has only the present state, and a walsender may
// decode long after the change: rows inserted before an ALTER PUBLICATION ...
// DROP TABLE would be lost, others sent though they were not published. So while
// a logical slot exists, each change of a publication keeps the state it
// replaces, with the WAL position up to which that was valid (relhistory.go does
// the same for the definitions of the relations, and has the same limits: it is
// lost with a restart, and a change that another transaction makes between a DDL
// and its commit sees the DDL).

type pubVersion struct {
	until uint64 // valid for the changes that end at or before it
	pubs  map[string]*Publication
}

// SetPublicationHistorySource gives the registry the end of the WAL and the
// oldest position that a slot may still decode. keep is false when nothing will
// be decoded.
func (p *PubSub) SetPublicationHistorySource(fn func() (end, oldest uint64, keep bool)) {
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
	end, oldest, keep := p.histSource()
	if !keep {
		p.pubHistory = nil
		return
	}
	n := 0
	for n < len(p.pubHistory) && p.pubHistory[n].until < oldest {
		n++
	}
	p.pubHistory = append([]pubVersion(nil), p.pubHistory[n:]...)
	if l := len(p.pubHistory); l > 0 && p.pubHistory[l-1].until >= end {
		return // no change can be between the two
	}
	p.pubHistory = append(p.pubHistory, pubVersion{until: end, pubs: copyPublications(p.publications)})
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
		if lsn != 0 && lsn <= v.until {
			pubs, until = v.pubs, v.until
			break
		}
		after = v.until
	}
	view = NewPubSub()
	view.publications = copyPublications(pubs)
	return view, after, until
}
