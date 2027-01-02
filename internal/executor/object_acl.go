package executor

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/utils/adt/aclitem"
)

// GRANT / REVOKE on relations, schemas, routines, foreign servers and
// foreign-data wrappers: ExecuteGrantStmt, ExecGrant_Relation and
// ExecGrant_common (aclchk.c). The new ACL goes to the catalog's store and to
// the object's catalog row in the statement's own transaction; the store
// change is undone if that transaction rolls back. M0146-0161a.

// aclTarget is one object a GRANT or REVOKE names.
type aclTarget struct {
	obj     ACLObject
	name    string // for messages
	owner   uint32
	allowed string         // the class's privilege letters (ACL_ALL_RIGHTS_*)
	// worldPrivs is what acldefault gives PUBLIC.
	worldPrivs string
	table   *catalog.Table
}

// aclPrivBits maps string_to_privilege's keywords to AclMode bits.
var aclPrivBits = map[string]uint64{
	"INSERT": 1 << 0, "SELECT": 1 << 1, "UPDATE": 1 << 2, "DELETE": 1 << 3, "TRUNCATE": 1 << 4,
	"REFERENCES": 1 << 5, "TRIGGER": 1 << 6, "EXECUTE": 1 << 7, "USAGE": 1 << 8, "CREATE": 1 << 9,
	"TEMPORARY": 1 << 10, "TEMP": 1 << 10, "CONNECT": 1 << 11, "SET": 1 << 12, "ALTER SYSTEM": 1 << 13,
	"MAINTAIN": 1 << 14, "RULE": 0,
}

const (
	aclRelationLetters = "arwdDxtm"
	aclSequenceLetters = "rwU"
	aclColumnBits      = uint64(1<<0 | 1<<1 | 1<<2 | 1<<5)
)

// execObjectACLChange carries out a GRANT or REVOKE. columns are its column
// privileges, which only a relation can have.
func (o *ddlOp) execObjectACLChange(oc *parser.ObjectACLChange, columns []parser.ColumnPrivilege) error {
	ctx := o.ctx
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	if err := aclCheckGrantedBy(ctx, im, oc.GrantedBy); err != nil {
		return err
	}
	targets, err := o.aclTargets(im, oc)
	if err != nil {
		return err
	}
	granteeOIDs, err := aclRoleOIDs(ctx, im, oc.Grantees)
	if err != nil {
		return err
	}
	privs, allPrivs, err := aclStatementPrivs(oc)
	if err != nil {
		return err
	}
	if len(columns) > 0 && oc.ObjClass != "table" {
		return &ExecError{Code: "0LP01", Message: "column privileges are only valid for relations"}
	}
	spec := aclGrantSpec{revoke: oc.Revoke, grantOption: oc.WithGrantOption || oc.GrantOptionFor,
		cascade: oc.Cascade, grantees: granteeOIDs}
	for _, t := range targets {
		all := aclitem.MustMode(t.allowed)
		spec.privs, spec.allPrivs, spec.objName, spec.class = privs, allPrivs, t.name, t.className()
		if allPrivs {
			spec.privs = all
		}
		// ON TABLE also takes sequences, and the privilege list was checked
		// against both classes.
		if extra := spec.privs &^ all; extra != 0 && t.isSequence() {
			ctx.AddWarningWithHint("0LP01", fmt.Sprintf("sequence \"%s\" only supports USAGE, SELECT, and UPDATE privileges", t.name), "")
			spec.privs &= all
		} else if extra != 0 {
			return &ExecError{Code: "0LP01", Message: "invalid privilege type USAGE for table"}
		}
		if t.table != nil {
			if err := o.lockPgClassRowForACL(im, t.obj.OID); err != nil {
				return err
			}
		}
		before := t.items(ctx, im) // what a column's grantor may also rely on
		if spec.privs != 0 {
			if err := o.changeACL(im, t, spec); err != nil {
				return err
			}
		}
		if t.table != nil {
			if err := o.changeColumnACLs(im, t, before, columns, spec); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t aclTarget) key(ctx *Context) catalog.ACLKey {
	if t.obj.Kind == ACLDatabase || t.obj.Kind == ACLTablespace {
		return catalog.ACLKey{OID: t.obj.OID} // a shared catalog's row
	}
	if t.table != nil {
		return catalog.ObjectACLKey(t.table.DBOid, t.obj.OID)
	}
	return catalog.ObjectACLKey(ctx.CurrentDatabaseOid, t.obj.OID)
}

// items is the target's present ACL, or acldefault while it is NULL.
func (t aclTarget) items(ctx *Context, im *catalog.InMemory) []aclItem {
	if items, ok := im.ObjectACL(t.key(ctx)); ok {
		return items
	}
	// A system relation's ACL is initdb's until a GRANT or REVOKE stores one.
	if t.table != nil && t.obj.OID < catalog.FirstUserOID {
		if items, ok := catalog.InitdbRelationACL(t.obj.OID); ok {
			return items
		}
	}
	return aclDefault(t.owner, aclitem.MustMode(t.allowed), aclitem.MustMode(t.worldPrivs))
}

// aclDefault is acldefault.
func aclDefault(owner uint32, ownerPrivs, worldPrivs uint64) []aclItem {
	var out []aclItem
	if worldPrivs != 0 {
		out = append(out, aclItem{Grantor: owner, Mode: worldPrivs})
	}
	if ownerPrivs != 0 {
		out = append(out, aclItem{Grantee: owner, Grantor: owner, Mode: ownerPrivs})
	}
	return out
}

func (t aclTarget) isSequence() bool { return t.table != nil && t.table.IsSequence }

// className names the object's class in messages.
func (t aclTarget) className() string {
	switch t.obj.Kind {
	case ACLSchema:
		return "schema"
	case ACLFunction:
		return "function"
	case ACLForeignServer:
		return "foreign server"
	case ACLForeignDataWrapper:
		return "foreign-data wrapper"
	case ACLType:
		return "type"
	case ACLDatabase:
		return "database"
	case ACLLanguage:
		return "language"
	case ACLTablespace:
		return "tablespace"
	}
	if t.isSequence() {
		return "sequence"
	}
	return "table"
}

// aclStatementPrivs is ExecuteGrantStmt's conversion of the privilege list.
func aclStatementPrivs(oc *parser.ObjectACLChange) (privs uint64, all bool, err error) {
	letters, class := "X", oc.ObjClass
	switch oc.ObjClass {
	case "table":
		letters, class = aclRelationLetters+"U", "relation"
	case "sequence":
		letters = aclSequenceLetters
	case "schema":
		letters = "UC"
	case "database":
		letters = "CTc"
	case "tablespace":
		letters = "C"
	case "foreign server", "foreign-data wrapper", "type", "domain", "language":
		letters = "U"
	}
	allowed, _ := aclModeFromPrivLetters(letters)
	for _, p := range oc.Privileges {
		if p == "ALL" || p == "ALL PRIVILEGES" {
			return 0, true, nil
		}
		bit, known := aclPrivBits[p]
		if !known {
			return 0, false, &ExecError{Code: "42601", Message: fmt.Sprintf("unrecognized privilege type \"%s\"", strings.ToLower(p))}
		}
		if bit&^allowed != 0 {
			if p == "TEMP" {
				p = "TEMPORARY"
			}
			return 0, false, &ExecError{Code: "0LP01", Message: fmt.Sprintf("invalid privilege type %s for %s", p, class)}
		}
		privs |= bit
	}
	return privs, false, nil
}

// changeACL applies one GRANT or REVOKE to t and stores the result.
func (o *ddlOp) changeACL(im *catalog.InMemory, t aclTarget, spec aclGrantSpec) error {
	ctx := o.ctx
	if err := claimACLChange(ctx, im, t.key(ctx)); err != nil {
		return err
	}
	// Read the ACL once it is ours to change.
	items, err := aclApplyGrant(ctx, im, t.items(ctx, im), t.owner, aclitem.MustMode(t.allowed), spec)
	if err != nil {
		return err
	}
	im.SetObjectACL(t.key(ctx), items)
	return SyncObjectACL(ctx, t.obj)
}

// changeColumnACLs is the column part of ExecGrant_Relation: the privileges
// that columns names, and those that a REVOKE takes from the whole relation
// (expand_all_col_privileges). relation is the relation's ACL before the
// statement.
func (o *ddlOp) changeColumnACLs(im *catalog.InMemory, t aclTarget, relation []aclItem, columns []parser.ColumnPrivilege, spec aclGrantSpec) error {
	byColumn := map[int16]uint64{}
	if implied := spec.privs & aclColumnBits; spec.revoke && implied != 0 {
		if t.table.View == nil || t.table.IsMatView {
			for _, n := range systemAttNums {
				byColumn[n] = implied
			}
		}
		for _, c := range t.table.Columns {
			if !c.Dropped {
				byColumn[int16(c.Ordinal+1)] = implied
			}
		}
	}
	for _, cp := range columns {
		bits := aclColumnBits
		if cp.Privilege != "ALL" && cp.Privilege != "ALL PRIVILEGES" {
			var known bool
			if bits, known = aclPrivBits[cp.Privilege]; !known {
				return &ExecError{Code: "42601", Message: fmt.Sprintf("unrecognized privilege type \"%s\"", strings.ToLower(cp.Privilege))}
			}
		}
		if bits&^aclColumnBits != 0 {
			return &ExecError{Code: "0LP01", Message: fmt.Sprintf("invalid privilege type %s for column", cp.Privilege)}
		}
		if t.isSequence() && bits&^aclPrivBits["SELECT"] != 0 {
			o.ctx.AddWarningWithHint("0LP01", fmt.Sprintf("sequence \"%s\" only supports SELECT column privileges", t.name), "")
			bits &= aclPrivBits["SELECT"]
		}
		for _, name := range cp.Columns {
			n := columnAttNum(t.table, name)
			if isInitdbCatalog(t.table) {
				n = catalogColumnAttNum(o.ctx, t.table, name) // PG's attnum (M0110-0001p)
			}
			if n == 0 {
				if n = systemAttNums[name]; n != 0 && relKindHasSystemAttributes(t.table) {
					byColumn[n] |= bits
					continue
				}
				return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", name, t.name)}
			}
			byColumn[n] |= bits
		}
	}
	for _, n := range slices.Sorted(maps.Keys(byColumn)) {
		if byColumn[n] != 0 {
			spec.privs = byColumn[n]
			if err := o.changeColumnACL(im, t, relation, n, spec); err != nil {
				return err
			}
		}
	}
	return nil
}

// changeColumnACL is ExecGrant_Attribute.
func (o *ddlOp) changeColumnACL(im *catalog.InMemory, t aclTarget, relation []aclItem, attNum int16, spec aclGrantSpec) error {
	ctx := o.ctx
	key := catalog.ColumnACLKey(t.table.DBOid, t.obj.OID, attNum)
	if isInitdbCatalog(t.table) {
		// PG's attnum (see catalogColumnAttNum) in this database's catalog.
		key = catalog.ColumnACLKey(tableCatalogHeapDBOid(ctx), t.obj.OID, attNum)
	}
	col, stored := columnByAttNum(t.table, attNum)
	if isInitdbCatalog(t.table) && attNum > 0 {
		// The virtual table's column at that position is another one.
		if row, _, ok := catalogAttributeRow(ctx, t.table.OID, func(r catalog.PGAttributeRow) bool { return r.AttNum == int32(attNum) }); ok {
			col, stored = catalog.Column{Name: row[1].StringValue()}, true
		}
	}
	for name, n := range systemAttNums {
		if n == attNum {
			col.Name, stored = name, true
		}
	}
	_, had := im.ObjectACL(key)
	if stored && (had || !spec.revoke) {
		if err := claimACLChange(ctx, im, key); err != nil {
			return err
		}
	}
	items, had := im.ObjectACL(key)
	spec.allPrivs, spec.column = spec.privs == aclColumnBits, col.Name
	grantor, avail, err := aclRestrictGrant(ctx, im, slices.Concat(relation, items), t.owner, aclColumnBits, spec)
	if err != nil {
		return err
	}
	if items, err = aclMergeGrant(im, items, t.owner, grantor, avail, spec); err != nil {
		return err
	}
	switch {
	case len(items) > 0:
		im.SetObjectACL(key, items)
	case had:
		im.ResetObjectACL(key)
	default:
		return nil
	}
	if isInitdbCatalog(t.table) && attNum > 0 {
		return resyncCatalogAttrACL(ctx, im, t.table, attNum)
	}
	return o.resyncAttrACLHeapRow(im, t.table, col, attNum)
}

// changeACLOwner gives the entries of an object's old owner to the new one
// (aclnewowner). The caller writes the object's catalog row.
func changeACLOwner(ctx *Context, im *catalog.InMemory, key catalog.ACLKey, from, to uint32) error {
	_, has := im.ObjectACL(key)
	if from == to || !has && len(im.ColumnACLs(key)) == 0 {
		return nil
	}
	if err := claimACLChange(ctx, im, key); err != nil {
		return err
	}
	im.ChangeACLOwner(key, from, to)
	return nil
}

// aclTargets is objectNamesToOids and objectsInSchemaToOids.
func (o *ddlOp) aclTargets(im *catalog.InMemory, oc *parser.ObjectACLChange) ([]aclTarget, error) {
	ctx := o.ctx
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	var out []aclTarget
	if oc.AllInSchema {
		for _, n := range oc.Objects {
			if !im.SchemaExists(n.Name, dbOid) {
				return nil, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", n.Name)}
			}
			if err := checkSchemaUsage(ctx, n.Name, 0); err != nil {
				return nil, err
			}
			out = append(out, o.aclTargetsInSchema(im, oc.ObjClass, n.Name, dbOid)...)
		}
		return out, nil
	}
	if len(oc.Routines) > 0 {
		for _, item := range oc.Routines {
			f, err := o.lookupFuncWithArgs(oc.ObjClass, item.Name, item.Args, false)
			if err != nil {
				return nil, err
			}
			// A user aggregate keeps no ACL in goopg; a built-in function or
			// aggregate has its proacl row from initdb (M0150-0012).
			if f.r != nil {
				out = append(out, aclRoutineTarget(f.r))
			} else if f.builtin() {
				out = append(out, builtinACLTarget(f.oid))
			}
		}
		return out, nil
	}
	lookup := catalog.WithSearchPath(ctx.Catalog, func() []string { return lockTableSearchSchemas(ctx) })
	for _, n := range oc.Objects {
		switch oc.ObjClass {
		case "table", "sequence":
			tbl, ok := lookup.LookupTable(n, dbOid)
			if !ok || tbl == nil {
				if _, isIndex := im.LookupIndex(n, dbOid); isIndex {
					return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is an index", n.Name)}
				}
				if im.LookupCompositeType(n.Name) != nil {
					return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is a composite type", n.Name)}
				}
				if n.Schema != "" && !im.SchemaExists(n.Schema, dbOid) {
					return nil, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", n.Schema)}
				}
				return nil, &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" does not exist", n.String())}
			}
			if oc.ObjClass == "sequence" && !tbl.IsSequence {
				return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a sequence", tbl.Name)}
			}
			out = append(out, aclRelationTarget(im, tbl))
		case "schema":
			oid := im.SchemaOID(n.Name, dbOid)
			if oid == 0 {
				return nil, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", n.Name)}
			}
			out = append(out, schemaACLTarget(im, n.Name, dbOid))
		case "foreign server":
			oid := im.ForeignServerOID(n.Name, dbOid)
			srv := im.LookupForeignServerByOID(oid)
			if oid == 0 || srv == nil {
				return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("server \"%s\" does not exist", n.Name)}
			}
			out = append(out, serverACLTarget(srv))
		case "foreign-data wrapper":
			oid := im.ForeignDataWrapperOID(n.Name, dbOid)
			fdw := im.LookupForeignDataWrapperByOID(oid)
			if oid == 0 || fdw == nil {
				return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("foreign-data wrapper \"%s\" does not exist", n.Name)}
			}
			out = append(out, fdwACLTarget(fdw))
		case "database":
			t, ok := databaseACLTarget(im, n.Name)
			if !ok {
				return nil, &ExecError{Code: "3D000", Message: fmt.Sprintf("database \"%s\" does not exist", n.Name)}
			}
			out = append(out, t)
		case "tablespace":
			t, err := tablespaceACLTarget(ctx, n.Name)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		case "language":
			t, err := languageACLTarget(ctx, im, n.Name)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		case "type", "domain":
			t, err := aclNamedType(ctx, im, n, oc.ObjClass == "domain")
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
	}
	return out, nil
}

func schemaACLTarget(im *catalog.InMemory, name string, dbOid uint32) aclTarget {
	return aclTarget{obj: ACLObject{Kind: ACLSchema, OID: im.SchemaOID(name, dbOid), Name: name},
		name: name, owner: aclOwnerOrBootstrap(im.SchemaOwnerOID(name, dbOid)), allowed: "UC"}
}

func typeACLTarget(name string, oid, owner uint32) aclTarget {
	return aclTarget{obj: ACLObject{Kind: ACLType, OID: oid}, name: name, owner: aclOwnerOrBootstrap(owner), allowed: "U", worldPrivs: "U"}
}

// aclNamedType is a type for GRANT and REVOKE (ExecGrant_Type_check).
func aclNamedType(ctx *Context, im *catalog.InMemory, n parser.ObjectName, domain bool) (aclTarget, error) {
	invalid := func(kind, instead string) error {
		return &ExecError{Code: "0LP01", Message: "cannot set privileges of " + kind + " types",
			Hint: "Set the privileges of the " + instead + " type instead."}
	}
	oid, name, owner, ok := typeUsageTarget(ctx, im, n.Name)
	base, isArray := depTypeRef(n.Name)
	switch {
	case ok && (isArray || base == "_"+name):
		return aclTarget{}, invalid("array", "element")
	case ok && base != name:
		return aclTarget{}, invalid("multirange", "range")
	case ok:
		if _, isDomain := im.LookupDomainByOID(oid); domain && !isDomain {
			return aclTarget{}, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a domain", name)}
		}
		return typeACLTarget(name, oid, owner), nil
	case castResolveTypeOID(im, n.Name) != 0:
		return aclTarget{}, unsupported("GRANT and REVOKE are not supported for the built-in type %s", n.Name)
	}
	return aclTarget{}, undefinedObject("type \"%s\" does not exist", n.String())
}

// languageOID is a language of the current database by name: a built-in
// one or one of CREATE LANGUAGE.
func languageOID(ctx *Context, im *catalog.InMemory, name string) uint32 {
	if l, ok := im.LookupUserLanguage(ctx.CurrentDatabaseOid, name); ok {
		return l.OID
	}
	return catalog.LanguageNameToOID(name)
}

// languageACLTarget is a language for GRANT and REVOKE
// (ExecGrant_Language_check): only a trusted one has privileges.
// acldefault gives PUBLIC USAGE. M0150-0012a.
func languageACLTarget(ctx *Context, im *catalog.InMemory, name string) (aclTarget, error) {
	oid := languageOID(ctx, im, name)
	_, trusted, ok := im.LanguageByOID(ctx.CurrentDatabaseOid, oid)
	if oid == 0 || !ok {
		return aclTarget{}, undefinedObject("language \"%s\" does not exist", name)
	}
	if !trusted {
		return aclTarget{}, &ExecError{Code: "42809", Message: fmt.Sprintf("language \"%s\" is not trusted", name),
			Detail: "GRANT and REVOKE are not allowed on untrusted languages, because only superusers can use untrusted languages."}
	}
	owner := uint32(catalog.BootstrapSuperuserOID)
	if l, ok := im.LookupUserLanguage(ctx.CurrentDatabaseOid, name); ok {
		owner = aclOwnerOrBootstrap(l.Owner)
	}
	return aclTarget{obj: ACLObject{Kind: ACLLanguage, OID: oid}, name: name, owner: owner, allowed: "U", worldPrivs: "U"}, nil
}

// tablespaceACLTarget is a tablespace for GRANT and REVOKE
// (ExecGrant_Tablespace). acldefault gives PUBLIC nothing and the owner
// CREATE. M0150-0012b.
func tablespaceACLTarget(ctx *Context, name string) (aclTarget, error) {
	oid, ok := ctx.Catalog.LookupTablespaceOID(name)
	if !ok {
		return aclTarget{}, undefinedObject("tablespace \"%s\" does not exist", name)
	}
	owner := uint32(catalog.BootstrapSuperuserOID)
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		owner = im.TablespaceOwner(name)
	}
	return aclTarget{obj: ACLObject{Kind: ACLTablespace, OID: oid}, name: name, owner: owner, allowed: "C"}, nil
}

// checkTablespaceCreate is DefineRelation's and DefineIndex's check of
// CREATE on a tablespace other than the database's own. M0150-0012b.
func checkTablespaceCreate(ctx *Context, oid uint32, name string) error {
	if ctx == nil || ctx.NonSuperuserRole == "" || oid == catalog.DefaultTablespaceOID {
		return nil
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	obj := storedACLObject(im, catalog.ACLKey{OID: oid}, aclObject{owner: im.TablespaceOwner(name), defaultOwner: "C"})
	if !aclAnyHeld(im, currentRoleOID(im, ctx), obj, []privWant{{'C', false}}) {
		return &ExecError{Code: "42501", Message: "permission denied for tablespace " + name}
	}
	return nil
}

// checkLanguageUsage is CreateFunction's and ExecuteDoStmt's check of USAGE
// on a trusted language for a role that is not a superuser. A language
// without a stored ACL gives PUBLIC USAGE. M0150-0012a.
func checkLanguageUsage(ctx *Context, name string) error {
	if ctx == nil || ctx.NonSuperuserRole == "" {
		return nil
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	t, err := languageACLTarget(ctx, im, strings.ToLower(name))
	if err != nil {
		return nil // an unknown or untrusted language is refused elsewhere
	}
	obj := storedACLObject(im, t.key(ctx), aclObject{owner: t.owner, defaultOwner: "U", defaultPublic: "U"})
	if !aclAnyHeld(im, currentRoleOID(im, ctx), obj, []privWant{{'U', false}}) {
		return &ExecError{Code: "42501", Message: "permission denied for language " + t.name}
	}
	return nil
}

func serverACLTarget(s *catalog.ForeignServer) aclTarget {
	return aclTarget{obj: ACLObject{Kind: ACLForeignServer, OID: s.OID},
		name: s.Name, owner: aclOwnerOrBootstrap(s.Owner), allowed: "U"}
}

func fdwACLTarget(f *catalog.ForeignDataWrapper) aclTarget {
	return aclTarget{obj: ACLObject{Kind: ACLForeignDataWrapper, OID: f.OID},
		name: f.Name, owner: aclOwnerOrBootstrap(f.Owner), allowed: "U"}
}

func aclOwnerOrBootstrap(owner uint32) uint32 {
	if owner == 0 {
		return catalog.BootstrapSuperuserOID
	}
	return owner
}

func aclRelationTarget(im *catalog.InMemory, tbl *catalog.Table) aclTarget {
	t := aclTarget{obj: ACLObject{Kind: ACLRelation, OID: tbl.OID},
		name: tbl.Name, owner: tbl.OwnerOID(), allowed: aclRelationLetters, table: tbl}
	if tbl.IsSequence {
		t.allowed = aclSequenceLetters
	}
	return t
}

func aclRoutineTarget(r *catalog.Routine) aclTarget {
	return aclTarget{obj: ACLObject{Kind: ACLFunction, OID: r.OID},
		name: r.Name, owner: r.OwnerOrDefault(), allowed: "X", worldPrivs: "X"}
}

// builtinACLTarget is a built-in function or aggregate. Its acldefault gives
// PUBLIC EXECUTE unless system_functions.sql revoked it at initdb, in which
// case the store already holds that ACL.
func builtinACLTarget(oid uint32) aclTarget {
	name, _ := catalog.RegprocName(oid)
	t := aclTarget{obj: ACLObject{Kind: ACLFunction, OID: oid},
		name: name, owner: catalog.BootstrapSuperuserOID, allowed: "X"}
	if !catalog.BuiltinProcHasInitACL(oid) {
		t.worldPrivs = "X"
	}
	return t
}

// aclTargetsInSchema lists a schema's relations or routines, by OID.
func (o *ddlOp) aclTargetsInSchema(im *catalog.InMemory, class, schema string, dbOid uint32) []aclTarget {
	var out []aclTarget
	inSchema := func(s string) bool {
		if s == "" {
			s = "public"
		}
		return s == schema
	}
	switch class {
	case "table", "sequence":
		for _, tbl := range im.UserRelations(dbOid) {
			if inSchema(tbl.Schema) && tbl.IsSequence == (class == "sequence") {
				out = append(out, aclRelationTarget(im, tbl))
			}
		}
	default:
		for _, r := range routineRegistry(o.ctx).List() {
			if r.DBOid == dbOid && inSchema(r.Schema) && (class == "routine" || r.IsProcedure == (class == "procedure")) {
				out = append(out, aclRoutineTarget(r))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].obj.OID < out[j].obj.OID })
	return out
}

// lockPgClassRowForACL is SearchSysCacheLocked1 on a relation's pg_class row:
// goopg has no such heap row to lock, so the writer XID is recorded for ALTER
// TABLE ADD PRIMARY KEY's in-place update to wait on (before this waits, so
// that one that blocks behind us sees it), then the row marks other
// transactions hold on the row are waited out, which can end in a deadlock
// error. The relation may be gone afterwards. Designs 0118-0109, 0118-0114,
// 0118-0117 (intra-grant-inplace).
func (o *ddlOp) lockPgClassRowForACL(im *catalog.InMemory, oid uint32) error {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	tbl, ok := im.LookupTableByOID(oid, dbOid)
	if !ok || o.ctx.TxnMgr == nil {
		return nil
	}
	if err := o.ctx.MaterializeWriterXID(); err == nil {
		im.SetTableACLChangeXID(oid, uint32(o.ctx.Tx.XID))
	}
	if ee := o.waitForPgClassRowMarks(tbl); ee != nil {
		return ee
	}
	if _, stillThere := im.LookupTableByOID(oid, dbOid); !stillThere {
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for relation %d", oid)}
	}
	return nil
}

// claimACLChange waits for a transaction that has changed the object's ACL and
// is still running, as heap_update waits for the catalog row's xmax. If that
// one commits, the row this statement would replace is gone and the statement
// fails (simple_heap_update).
func claimACLChange(ctx *Context, im *catalog.InMemory, key catalog.ACLKey) error {
	if ctx.TxnMgr == nil {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	self := ctx.TxnMgr.TopLevelXid(ctx.Tx.XID)
	running := func(xid uint32) bool {
		x := storage.TransactionID(xid)
		return ctx.TxnMgr.TopLevelXid(x) != self && ctx.TxnMgr.IsXIDActive(x)
	}
	for {
		prev := storage.TransactionID(im.ClaimACLChange(key, uint32(self), running))
		if prev == storage.InvalidTransactionID {
			return nil
		}
		if deadlock, timeout := waitPgClassInplaceXID(ctx, prev); timeout != nil {
			return timeout
		} else if deadlock {
			return &ExecError{Code: "40P01", Message: "deadlock detected"}
		}
		if ctx.Ctx != nil && ctx.Ctx.Err() != nil {
			return ctx.Ctx.Err()
		}
		if !ctx.TxnMgr.IsAborted(prev) {
			return &ExecError{Code: "XX000", Message: "tuple concurrently updated"}
		}
	}
}
