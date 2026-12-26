package executor

import (
	"regexp"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// typeReferences follows types whose name or schema changes. The catalog holds
// a type by a name; before the change it is noted what each spelling of the
// types means, and afterwards every spelling that has lost its meaning gets the
// new name of the same type.
type typeReferences struct {
	im  *catalog.InMemory
	db  uint32
	was map[string]uint32 // spelling → OID of a type that changes
	now map[string]string // spelling → new spelling
}

// typesOfSchema notes the types in a schema, typesNamed those with a name.
func (o *ddlOp) typesOfSchema(im *catalog.InMemory, schema string) *typeReferences {
	return o.typeReferences(im, func(ns, _ string) bool { return ns == schema })
}

func (o *ddlOp) typesNamed(im *catalog.InMemory, name string) *typeReferences {
	return o.typeReferences(im, func(_, n string) bool { return n == name })
}

func (o *ddlOp) typeReferences(im *catalog.InMemory, changes func(schema, name string) bool) *typeReferences {
	t := &typeReferences{im: im, db: catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid), was: map[string]uint32{}, now: map[string]string{}}
	note := func(dbOid, ns uint32, name string) {
		schema := im.SchemaNameForOID(typeNamespace(ns))
		if catalog.NamespaceDBOid(dbOid) != t.db || !changes(schema, name) {
			return
		}
		for _, sp := range []string{name, schema + "." + name} {
			if oid := t.resolve(sp); oid != 0 {
				t.was[sp] = oid
			}
		}
	}
	for _, d := range im.AllDomains() {
		note(d.DBOid, d.NamespaceOID, d.Name)
	}
	for _, e := range im.AllEnums() {
		if e.TempOwner == "" {
			note(e.DBOid, e.NamespaceOID, e.Name)
		}
	}
	for _, c := range im.AllCompositeTypes() {
		note(c.DBOid, c.NamespaceOID, c.Name)
	}
	for _, r := range im.ListRangeTypes() {
		note(r.DBOid, r.NamespaceOID, r.Name)
		note(r.DBOid, r.MultirangeNamespaceOID, r.MultirangeName)
	}
	for _, tbl := range im.UserRelations(t.db) {
		// The bare name of a row type is the relation's alone if it is unique,
		// and does not change with the schema.
		if sp := tbl.Schema + "." + tbl.Name; tbl.RowTypeOID != 0 && tbl.Schema != "" && changes(tbl.Schema, tbl.Name) {
			t.was[sp] = tbl.RowTypeOID
		}
	}
	return t
}

// resolve is the OID of the type that name, with a schema or without, means.
func (t *typeReferences) resolve(name string) uint32 {
	if sqlkeywords.IsBuiltinTypeName(name) {
		return 0
	}
	if d, ok := t.im.LookupDomain(name, t.db); ok {
		return d.OID
	}
	schema, bare, qualified := strings.Cut(name, ".")
	if !qualified {
		bare = name
	}
	in := func(ns uint32) bool {
		return !qualified || t.im.SchemaNameForOID(typeNamespace(ns)) == schema
	}
	if e, ok := t.im.LookupEnum(bare, t.db); ok && in(e.NamespaceOID) {
		return e.OID
	}
	if c := t.im.LookupCompositeType(bare, t.db); c != nil && in(c.NamespaceOID) {
		return c.OID
	}
	if r, ok := t.im.LookupRangeType(bare, t.db); ok && in(r.NamespaceOID) {
		return r.OID
	}
	if r, ok := t.im.LookupRangeTypeByMultirangeName(bare, t.db); ok && in(r.MultirangeNamespaceOID) {
		return r.MultirangeOID
	}
	return 0
}

// find is the noted type that a spelling with modifiers, brackets or the
// underscore of an array type means, and the key of its name.
func (t *typeReferences) find(spelled string) (key string, oid uint32) {
	key = spelled
	if i := strings.IndexAny(key, "[("); i >= 0 {
		key = key[:i]
	}
	key = strings.NewReplacer(`"`, "", " ", "").Replace(key) // CREATE TYPE keeps "s . d"
	if oid = t.was[key]; oid == 0 {
		if at := strings.LastIndexByte(key, '.') + 1; strings.HasPrefix(key[at:], "_") {
			key = key[:at] + key[at+1:]
			oid = t.was[key]
		}
	}
	return key, oid
}

// name is the present spelling of a type that was spelled so.
func (t *typeReferences) name(spelled string) string {
	key, oid := t.find(spelled)
	if oid == 0 {
		return spelled
	}
	now, ok := t.now[key]
	if !ok {
		now = t.present(key, oid)
		t.now[key] = now
	}
	if now == key {
		return spelled
	}
	end := strings.IndexAny(spelled, "[(")
	if end < 0 {
		end = len(spelled)
	}
	if strings.HasPrefix(depTypeBaseName(strings.ReplaceAll(spelled[:end], `"`, "")), "_") && !strings.HasPrefix(depTypeBaseName(key), "_") {
		at := strings.LastIndexByte(now, '.') + 1
		now = now[:at] + "_" + now[at:]
	}
	return now + spelled[end:]
}

func (t *typeReferences) present(key string, oid uint32) string {
	if d, ok := t.im.LookupDomainByOID(oid); ok {
		if t.resolve(key) == oid {
			return key
		}
		return t.im.DomainReference(d)
	}
	schema, name, ok := t.nameOf(oid)
	switch {
	case !ok:
		return key
	case strings.Contains(key, "."):
		return schema + "." + name
	}
	return typeLookupName(parser.ObjectName{Schema: schema, Name: name})
}

// viewText is for a view that has no tree: x::name. CAST(x AS name) stays as
// it is.
func (t *typeReferences) viewText(text string) string {
	for sp := range t.was {
		schema, name, qualified := strings.Cut(sp, ".")
		pattern := `(?i)(::\s*)"?` + regexp.QuoteMeta(sp) + `\b"?`
		if qualified {
			pattern = `(?i)(::\s*)"?` + regexp.QuoteMeta(schema) + `"?\s*\.\s*"?` + regexp.QuoteMeta(name) + `\b"?`
		}
		if now := t.name(sp); now != sp {
			text = regexp.MustCompile(pattern).ReplaceAllString(text, "${1}"+strings.ReplaceAll(now, "$", "$$"))
		}
	}
	return text
}

func (t *typeReferences) nameOf(oid uint32) (schema, name string, ok bool) {
	at := func(ns uint32, name string) (string, string, bool) {
		return t.im.SchemaNameForOID(typeNamespace(ns)), name, true
	}
	if e, ok := t.im.LookupEnumByOID(oid); ok {
		return at(e.NamespaceOID, e.Name)
	}
	if c, ok := t.im.LookupCompositeTypeByOID(oid); ok {
		return at(c.NamespaceOID, c.Name)
	}
	if r, ok := t.im.LookupRangeTypeByOID(oid); ok {
		return at(r.NamespaceOID, r.Name)
	}
	if r, ok := t.im.LookupRangeTypeByMultirangeOID(oid); ok {
		return at(r.MultirangeNamespaceOID, r.MultirangeName)
	}
	for _, tbl := range t.im.UserRelations(t.db) {
		if tbl.RowTypeOID == oid {
			return tbl.Schema, tbl.Name, true
		}
	}
	return "", "", false
}
