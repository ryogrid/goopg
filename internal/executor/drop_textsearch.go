package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// firstUnpinnedOID is FirstUnpinnedObjectId (transam.h).
const firstUnpinnedOID = 12000

// dropTextSearchObjects is RemoveObjects for configurations and dictionaries.
func (o *ddlOp) dropTextSearchObjects(s *parser.DropCompatStmt, kind string) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	regType := "regconfig"
	if kind == "text search dictionary" {
		regType = "regdictionary"
	}
	var roots []*dropObject
	for _, n := range s.Names {
		oid, err := lookupTextSearch(o.ctx, regType, objectNameParts(n), 0, false)
		if err != nil {
			if s.IfExists && execErrIs(err, "42704", "3F000") {
				o.ctx.AddNotice(err.(*ExecError).Message + ", skipping")
				continue
			}
			return err
		}
		if oid < firstUnpinnedOID {
			return &ExecError{Code: "2BP01", Message: "cannot drop " + kind + " " + n.String() + " because it is required by the database system"}
		}
		found := d.matchingMembers(kind, func(_ string, o, _ uint32) bool { return o == oid })
		if len(found) == 0 {
			// The rows of the snowball configurations are not stored per database.
			return &ExecError{Code: "0A000", Message: "dropping the built-in " + kind + " " + n.String() + " is not supported"}
		}
		m := found[0]
		if !d.owns(m.owner) {
			return insufficientPrivilege("", "must be owner of %s %s", kind, n.String())
		}
		if !slices.ContainsFunc(roots, func(r *dropObject) bool { return r.oid == oid }) {
			roots = append(roots, d.dropTextSearchObject(kind, m))
		}
	}
	return o.performDeletions(roots, s.Behavior)
}

func (d *foreignDDL) dropTextSearchObject(kind string, m *memberObject) *dropObject {
	obj := &dropObject{class: m.addr.Class, oid: m.addr.OID, desc: m.desc}
	if kind == "text search configuration" {
		obj.drop = func() error {
			if !d.im.DropTSConfig(m.name, m.schema, d.dbOid) {
				return concurrentUpdate()
			}
			d.im.DropCompatObject(kind, m.name)
			deleteTSConfigCatalogRows(d.ctx, obj.oid)
			return d.forget(obj.class, obj.oid)
		}
		return obj
	}
	// A configuration depends on the dictionaries of its mappings.
	obj.deps = func() (out []*dropObject) {
		for _, c := range d.im.ListUserTSConfigs(d.dbOid) {
			if slices.ContainsFunc(c.Mappings, func(m catalog.TSConfigMapping) bool { return slices.Contains(m.DictOIDs, obj.oid) }) {
				const config = "text search configuration"
				out = append(out, d.dropTextSearchObject(config, d.textSearchMember(config, pgTSConfigRelOID, c.OID, c.Name, c.NamespaceOID, c.Owner)))
			}
		}
		return out
	}
	obj.drop = func() error {
		if !d.im.DropTSDict(m.name, m.schema, d.dbOid) {
			return concurrentUpdate()
		}
		d.im.DropCompatObject(kind, m.name)
		deleteTSDictCatalogRow(d.ctx, obj.oid)
		return d.forget(obj.class, obj.oid)
	}
	return obj
}
