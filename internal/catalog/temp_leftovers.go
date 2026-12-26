package catalog

import (
	"cmp"
	"slices"
)

// goopg wrote objects that were made in pg_temp to the catalogs before it kept
// them to their session: functions with the OID of pg_catalog, so that they were
// system functions after a restart, other objects with a schema that is not in
// pg_namespace, which the reload took for public. The server drops the functions,
// operators and types when it starts. A collation or text search object stays:
// it runs no code, and columns may use it.

// TempLeftover is such an object.
type TempLeftover struct {
	Class, OID uint32
	Types      []uint32 // OIDs of the array and multirange types that go along
	Kind, Name string
	Owner      uint32
	DBOid      uint32
}

// NoteTempLeftover records an object that the reload of the catalogs did not
// load.
func (c *InMemory) NoteTempLeftover(l TempLeftover) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.tempLeftovers {
		if x.Class == l.Class && x.OID == l.OID {
			return
		}
	}
	c.tempLeftovers = append(c.tempLeftovers, l)
}

// TakeTempLeftovers returns what NoteTempLeftover recorded, and the loaded
// objects that suspect finds in pg_catalog or whose schema does not exist.
// suspect is asked about an object in pg_catalog, which can be there on
// purpose.
func (c *InMemory) TakeTempLeftovers(suspect func(TempLeftover) bool) []TempLeftover {
	c.mu.Lock()
	out := c.tempLeftovers
	c.tempLeftovers = nil
	c.mu.Unlock()
	add := func(ns uint32, l TempLeftover) {
		l.DBOid = NamespaceDBOid(l.DBOid)
		if l.OID < FirstUserOID || ns == 0 {
			return
		}
		if ns == PGCatalogNamespaceOID && suspect(l) || ns >= FirstUserOID && c.SchemaNameForOID(ns) == "" {
			out = append(out, l)
		}
	}
	for _, r := range c.Routines().List() {
		if r.Schema == "pg_catalog" && !r.InPGCatalog {
			add(PGCatalogNamespaceOID, TempLeftover{Class: depClassPgProc, OID: r.OID, Kind: "function",
				Name: r.Name + r.Signature(), Owner: r.OwnerOrDefault(), DBOid: r.DBOid})
		}
	}
	for _, op := range c.ListUserOperators() {
		add(op.NamespaceOID, TempLeftover{Class: 2617, OID: op.OID, Kind: "operator",
			Name: op.Name + "(" + cmp.Or(op.LeftType, "NONE") + "," + cmp.Or(op.RightType, "NONE") + ")", Owner: op.OwnerOrDefault(), DBOid: op.DBOid})
	}
	for _, d := range c.AllDomains() {
		add(d.NamespaceOID, TempLeftover{Class: 1247, OID: d.OID, Types: []uint32{d.ArrayOID}, Kind: "domain", Name: d.Name, Owner: d.OwnerOrDefault(), DBOid: d.DBOid})
	}
	for _, t := range c.AllCompositeTypes() {
		add(t.NamespaceOID, TempLeftover{Class: 1247, OID: t.OID, Types: []uint32{t.ArrayOID}, Kind: "type", Name: t.Name, Owner: t.OwnerOrDefault(), DBOid: t.DBOid})
	}
	for _, t := range c.ListRangeTypes() {
		add(t.NamespaceOID, TempLeftover{Class: 1247, OID: t.OID, Types: []uint32{t.ArrayOID, t.MultirangeOID, t.MultirangeArrayOID}, Kind: "type",
			Name: t.Name, Owner: t.OwnerOrDefault(), DBOid: t.DBOid})
	}
	slices.SortFunc(out, func(a, b TempLeftover) int { return cmp.Compare(a.OID, b.OID) })
	return out
}

// ForgetTempLeftover removes l from the registries. The names in them may be
// those of other objects, so it goes by the OID.
func (c *InMemory) ForgetTempLeftover(l TempLeftover) {
	if l.Class == depClassPgProc {
		c.Routines().DropByOIDDuringRecovery(l.OID)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, x := range c.userOperators {
		if x.OID == l.OID {
			delete(c.userOperators, k)
		}
	}
	for k, x := range c.domains {
		if x.OID == l.OID {
			delete(c.domains, k)
		}
	}
	for k, x := range c.compositeTypes {
		if x.OID == l.OID {
			delete(c.compositeTypes, k)
			delete(c.compositeTypeNames, k)
			delete(c.compositeTypeFields, k)
		}
	}
	for k, x := range c.rangeTypes {
		if x.OID == l.OID {
			delete(c.rangeTypes, k)
		}
	}
}
