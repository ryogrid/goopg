package executor

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/tsearch"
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
			return &ExecError{Code: "2BP01", Message: "cannot drop " + d.textSearchDescription(kind, "pg_catalog", n.Name, oid) + " because it is required by the database system"}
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
		deleteTSDictCatalogRow(d.ctx, obj.oid)
		return d.forget(obj.class, obj.oid)
	}
	return obj
}

// dropTSParsersOrTemplates is RemoveObjects for parsers and templates. A
// configuration depends on its parser and a dictionary on its template
// (makeConfigurationDependencies, makeDictionaryDependencies). M0110-0001o.
func (o *ddlOp) dropTSParsersOrTemplates(s *parser.DropCompatStmt, kind string) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	var roots []*dropObject
	for _, n := range s.Names {
		var oid uint32
		if kind == "text search parser" {
			oid, _, _, err = lookupTSParser(o.ctx, n)
		} else {
			var t tsearch.TemplateRow
			t, err = lookupTSTemplate(o.ctx, n)
			oid = t.OID
		}
		if err != nil {
			if s.IfExists && execErrIs(err, "42704", "3F000") {
				o.ctx.AddNotice(err.(*ExecError).Message + ", skipping")
				continue
			}
			return err
		}
		if oid < firstUnpinnedOID {
			return &ExecError{Code: "2BP01", Message: "cannot drop " + kind + " " + sqlkeywords.QuoteIdentifier(n.Name) + " because it is required by the database system"}
		}
		found := d.matchingMembers(kind, func(_ string, o, _ uint32) bool { return o == oid })
		if len(found) == 0 {
			return concurrentUpdate()
		}
		if o.ctx.NonSuperuserRole != "" {
			return insufficientPrivilege("", "must be superuser to drop %s %s", kind, n.String())
		}
		if !slices.ContainsFunc(roots, func(r *dropObject) bool { return r.oid == oid }) {
			roots = append(roots, d.dropTSParserOrTemplate(kind, found[0]))
		}
	}
	return o.performDeletions(roots, s.Behavior)
}

func (d *foreignDDL) dropTSParserOrTemplate(kind string, m *memberObject) *dropObject {
	obj := &dropObject{class: m.addr.Class, oid: m.addr.OID, desc: m.desc}
	obj.deps = func() (out []*dropObject) {
		if kind == "text search parser" {
			for _, c := range d.im.ListUserTSConfigs(d.dbOid) {
				if c.Parser == obj.oid {
					const config = "text search configuration"
					out = append(out, d.dropTextSearchObject(config, d.textSearchMember(config, pgTSConfigRelOID, c.OID, c.Name, c.NamespaceOID, c.Owner)))
				}
			}
			return out
		}
		for _, t := range d.im.ListUserTSDictsForDBOid(d.dbOid) {
			if t.Template == obj.oid {
				out = append(out, d.dropTextSearchObject(tsDictKind, d.textSearchMember(tsDictKind, pgTSDictRelOID, t.OID, t.Name, t.NamespaceOID, t.Owner)))
			}
		}
		return out
	}
	obj.drop = func() error {
		if kind == "text search parser" {
			d.im.DropTSParserByOID(obj.oid, d.dbOid)
			deleteTSObjectRow(d.ctx, pgTSParserRelOID, obj.oid)
		} else {
			d.im.DropTSTemplateByOID(obj.oid, d.dbOid)
			deleteTSObjectRow(d.ctx, pgTSTemplateRelOID, obj.oid)
		}
		return d.forget(obj.class, obj.oid)
	}
	return obj
}
