package executor

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// The permission checks of DDL statements. They run before the statement
// looks at anything else, as PostgreSQL makes them while it looks up and
// locks the object. An object that does not exist is left to the statement
// itself. Foreign-data wrappers, servers, user mappings, extensions,
// subscriptions and roles are checked where the statement runs.

type ddlPermissions struct {
	o *ddlOp
	d *foreignDDL
}

func (o *ddlOp) checkDDLPermissions(stmt parser.Stmt) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	d.role = currentRoleOID(im, o.ctx)
	p := &ddlPermissions{o, d}
	o.foundRoutines = nil
	if !im.IsSuperuser(d.role) {
		if err := checkSchemaRefs(o.ctx, parser.SchemaRefs(stmt)); err != nil {
			return err
		}
		if err := p.check(stmt); err != nil {
			return err
		}
	}
	if err := p.keepSystemCatalogs(stmt); err != nil {
		return err
	}
	return o.refuseTempRefs(im, stmt)
}

// keepSystemCatalogs refuses changes of system catalogs, and new relations
// next to them, to everybody.
func (p *ddlPermissions) keepSystemCatalogs(stmt parser.Stmt) error {
	var created parser.ObjectName
	var changed []parser.ObjectName
	switch s := stmt.(type) {
	case *parser.CreateTableStmt:
		created = s.Name
		for _, c := range s.Constraints {
			if c.ForeignKey != nil {
				changed = append(changed, c.ForeignKey.RefTable)
			}
		}
	case *parser.CreateViewStmt:
		created = s.Name
	case *parser.CreateMatViewStmt:
		created = s.Name
	case *parser.CreateSequenceStmt:
		created = s.Name
	case *parser.CreateTypeStmt:
		if s.IsComposite {
			created = parser.ObjectName{Schema: s.Schema, Name: s.Name}
		}
	case *parser.CreateIndexStmt:
		changed = []parser.ObjectName{s.Table}
	case *parser.CreateStatisticsStmt:
		changed = []parser.ObjectName{s.FromTable}
	case *parser.CreateTriggerStmt:
		changed = []parser.ObjectName{s.Table}
	case *parser.AlterTriggerRenameStmt:
		changed = []parser.ObjectName{s.Table}
	case *parser.CreateRuleStmt:
		changed = []parser.ObjectName{s.Table}
	case *parser.CreatePolicyStmt:
		changed = []parser.ObjectName{s.Table}
	case *parser.AlterTableStmt:
		changed = []parser.ObjectName{s.Name}
		for _, a := range s.Actions {
			changed = append(changed, a.RefTable, a.Column.RefTable)
		}
	case *parser.DropTableStmt:
		changed = s.Names
	case *parser.DropIndexStmt:
		changed = s.Names
	}
	system := func(schema string) bool { return schema == "pg_catalog" || schema == "pg_toast" }
	allowed := func() bool {
		if p.o.ctx.GetSetting == nil {
			return false
		}
		v, _ := p.o.ctx.GetSetting("allow_system_table_mods")
		return v == "on" || v == "true"
	}
	if system(created.Schema) && !allowed() {
		return &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied to create \"%s.%s\"", created.Schema, created.Name),
			Detail: "System catalog modifications are currently disallowed."}
	}
	for _, n := range changed {
		if n.Name != "" && p.systemRelation(n) && !allowed() {
			return insufficientPrivilege("", "permission denied: \"%s\" is a system catalog", n.Name)
		}
	}
	return nil
}

const firstUnpinnedObjectID = 12000 // access/transam.h

// systemRelation is IsSystemClass. The OID tells a catalog from a user's table
// that was moved to pg_catalog.
func (p *ddlPermissions) systemRelation(name parser.ObjectName) bool {
	if obj := p.relation(name); obj != nil {
		return obj.schema == "pg_toast" || obj.schema == "pg_catalog" && catalog.IsSystemRelation(obj.table.OID)
	}
	// The indexes of the catalogs are no objects here.
	oid, ok := catalog.SystemRelOIDByName(cmp.Or(name.Schema, "pg_catalog"), name.Name)
	return ok && (oid < firstUnpinnedObjectID || name.Schema == "pg_toast")
}

// ownedObject is an object as an ownership error names it.
type ownedObject struct {
	kind    string
	name    string // unqualified
	written string // as the statement names it
	schema  string // empty for an object that is in none
	owner   uint32
	table   *catalog.Table
}

func notOwner(kind, name string) error {
	return insufficientPrivilege("", "must be owner of %s %s", kind, name)
}

func permissionDeniedFor(kind, name string) error {
	return insufficientPrivilege("", "permission denied for %s %s", kind, name)
}

func (p *ddlPermissions) owns(obj *ownedObject) error {
	if obj == nil || p.d.owns(obj.owner) {
		return nil
	}
	return notOwner(obj.kind, obj.name)
}

// ownsOrSchema is the check of DROP: the owner of the schema may drop, too.
func (p *ddlPermissions) ownsOrSchema(obj *ownedObject) error {
	if obj == nil || p.d.owns(obj.owner) || obj.schema != "" && p.ownsSchema(obj.schema) {
		return nil
	}
	return notOwner(obj.kind, obj.written)
}

func (p *ddlPermissions) ownsSchema(schema string) bool {
	return p.d.im.SchemaOID(schema, p.d.dbOid) != 0 && p.d.owns(p.d.im.SchemaOwnerOID(schema, p.d.dbOid))
}

// createIn is object_aclcheck(schema, role, ACL_CREATE). The empty name is the
// schema new objects go to.
func (p *ddlPermissions) createIn(role uint32, schema string) error {
	if schema == "" {
		schema = currentWritableSchema(p.o.ctx)
		if !schemaInPath(p.o.ctx, schema) {
			return &ExecError{Code: "3F000", Message: "no schema has been selected to create in"}
		}
	}
	if p.o.isOwnTempSchema(schema) {
		if databasePrivHeld(p.d.im, role, p.o.ctx.CurrentDatabase, []privWant{{letter: 'T'}}) {
			return nil
		}
		return insufficientPrivilege("", "permission denied to create temporary tables in database %q", p.o.ctx.CurrentDatabase)
	}
	oid := p.d.im.SchemaOID(schema, p.d.dbOid)
	if oid == 0 || aclAnyHeld(p.d.im, role, schemaACLObject(p.d.im, schema, oid, p.d.dbOid), []privWant{{letter: 'C'}}) {
		return nil
	}
	return permissionDeniedFor("schema", schema)
}

// orPublic is the schema of a new object whose name placeNewObject has left
// without one.
func orPublic(schema string) string { return cmp.Or(schema, "public") }

func (p *ddlPermissions) createInDatabase(role uint32) error {
	return p.o.checkDatabaseCreate(p.d.im, role)
}

func (p *ddlPermissions) canSetRole(role uint32) error {
	if p.d.im.MemberCanSetRole(p.d.role, role) {
		return nil
	}
	return insufficientPrivilege("", "must be able to SET ROLE %q", p.d.im.RoleNameForOID(role))
}

// rename is AlterObjectRename_internal.
func (p *ddlPermissions) rename(obj *ownedObject) error {
	if err := p.owns(obj); err != nil || obj == nil || obj.schema == "" {
		return err
	}
	return p.createIn(p.d.role, obj.schema)
}

// setSchema is AlterObjectNamespace_internal, whose caller has looked up the
// new schema.
func (p *ddlPermissions) setSchema(obj *ownedObject, schema string) error {
	if err := p.o.lookupCreationNamespace(p.d, schema); err != nil {
		return err
	}
	if err := p.owns(obj); err != nil {
		return err
	}
	if obj != nil {
		if err := refuseTempMove(obj.schema); err != nil {
			return err
		}
	}
	return refuseTempMove(schema)
}

// changeOwner is AlterObjectOwner_internal.
func (p *ddlPermissions) changeOwner(obj *ownedObject, newOwner string) error {
	role, err := p.o.resolveNewOwnerOID(newOwner, 0)
	if err != nil || obj == nil || aclOwnerOrBootstrap(obj.owner) == role {
		return err
	}
	if err := p.owns(obj); err != nil {
		return err
	}
	if err := p.canSetRole(role); err != nil || obj.schema == "" {
		return err
	}
	return p.createIn(role, obj.schema)
}

// alter dispatches the actions that all kinds of object share.
func (p *ddlPermissions) alter(obj *ownedObject, rename, owner, schema string) error {
	switch {
	case rename != "":
		return p.rename(obj)
	case owner != "":
		return p.changeOwner(obj, owner)
	case schema != "":
		return p.setSchema(obj, schema)
	}
	return p.owns(obj)
}

func (p *ddlPermissions) tableObject(t *catalog.Table, written string) *ownedObject {
	m := p.d.tableMember(t)
	return &ownedObject{kind: m.kind, name: m.name, written: written, schema: m.schema, owner: m.owner, table: t}
}

// relation finds a relation or an index.
func (p *ddlPermissions) relation(name parser.ObjectName) *ownedObject {
	if t, ok := p.o.lookupTableWithSearch(name); ok && t != nil {
		return p.tableObject(t, name.Name)
	}
	return p.index(name)
}

func (p *ddlPermissions) index(name parser.ObjectName) *ownedObject {
	idx, ok := p.o.ctx.Catalog.LookupIndex(name, p.d.dbOid)
	if !ok {
		idx, ok = p.o.lookupIndexWithSearch(name)
	}
	if !ok || idx == nil || idx.Table == nil {
		return nil
	}
	obj := p.tableObject(idx.Table, name.Name)
	obj.kind, obj.name = "index", idx.Name
	return obj
}

func (p *ddlPermissions) tablePriv(t *catalog.Table, privs ...byte) bool {
	want := make([]privWant, len(privs))
	for i, l := range privs {
		want[i] = privWant{letter: l}
	}
	return aclAnyHeld(p.d.im, p.d.role, relationACLObject(p.d.im, t, t.OID), want)
}

// named finds the object of a kind that DropCompatStmt spells.
func (p *ddlPermissions) named(kind string, name parser.ObjectName, args []string, method string) *ownedObject {
	written := name.String()
	if p.o.addedSchema[written] {
		written = name.Name
	}
	member := func(m *memberObject) *ownedObject {
		if m == nil {
			return nil
		}
		return &ownedObject{kind: m.kind, name: m.name, written: written, schema: m.schema, owner: m.owner, table: m.table}
	}
	inSchema := func(oid uint32) (string, bool) {
		schema := cmpOrPublic(p.d.im.SchemaNameForOID(oid))
		return schema, cmpOrPublic(name.Schema) == schema // see qualifyNames
	}
	switch kind {
	case "type", "domain":
		m := p.d.namedType(name.Name)
		if m == nil {
			return nil
		}
		obj := member(m)
		obj.name = p.d.visibleName(m.schema, m.name)
		obj.written = obj.name
		return obj
	case "aggregate":
		if a, ok := p.o.aggregateNamed(name); ok {
			return member(p.d.aggregateMember(a))
		}
	case "operator class", "operator family", "text search configuration", "text search dictionary":
		var am uint32
		if method != "" {
			if am = catalog.AccessMethodOIDByName(method); am == 0 {
				am = p.d.im.UserAccessMethodOID(method, p.d.dbOid)
			}
		}
		m := p.d.findMember(kind, name.Schema, name.Name, am)
		if m == nil {
			for _, c := range p.d.matchingMembers(kind, func(n string, _, _ uint32) bool { return strings.EqualFold(n, name.Name) }) {
				m = c
			}
		}
		obj := member(m)
		if obj != nil && method != "" {
			obj.written = method + "." + obj.written
		}
		return obj
	case "collation":
		for _, c := range p.d.im.ListUserCollationsForDBOid(p.d.dbOid) {
			if schema, ok := inSchema(c.NamespaceOID); ok && strings.EqualFold(c.Name, name.Name) {
				return &ownedObject{kind: kind, name: c.Name, written: written, schema: schema, owner: c.Owner}
			}
		}
	case "conversion":
		for _, c := range p.d.im.ListUserConversionsForDBOid(p.d.dbOid) {
			if schema, ok := inSchema(c.NamespaceOID); ok && strings.EqualFold(c.Name, name.Name) {
				return &ownedObject{kind: kind, name: c.Name, written: written, schema: schema, owner: c.Owner}
			}
		}
	case "statistics":
		if st, ok := p.d.im.LookupStatistics(name.String()); ok {
			return &ownedObject{kind: "statistics object", name: st.Name, written: written, schema: cmpOrPublic(st.Schema), owner: st.Owner}
		}
	case "publication":
		if p.o.ctx.PubSub == nil {
			return nil
		}
		if pub, ok := p.o.ctx.PubSub.LookupPublication(name.Name, p.d.dbOid); ok && pub != nil {
			return &ownedObject{kind: kind, name: pub.Name, written: pub.Name, owner: pub.Owner}
		}
	case "event trigger":
		if t, ok := p.d.im.LookupEventTrigger(name.Name); ok && t != nil {
			return &ownedObject{kind: kind, name: t.Name, written: t.Name, owner: t.Owner}
		}
	case "schema", "language", "operator", "foreign-data wrapper", "server":
		members, _, err := p.o.namedMembers(p.d, &parser.DropCompatStmt{ObjType: kind, Names: []parser.ObjectName{name}, ArgTypes: args}, false)
		if err == nil && len(members) == 1 {
			return member(members[0])
		}
	}
	return nil
}

// routine finds a function for the statement, too, which must use the same kind. An
// ambiguous name is an error, not a missing function.
func (p *ddlPermissions) routine(kind string, name parser.ObjectName, args []parser.FunctionArg) (*ownedObject, error) {
	f, err := p.o.lookupFuncWithArgs(kind, name, args, true)
	if err != nil || f == nil {
		return nil, err
	}
	obj := &ownedObject{kind: kind, name: name.Name, written: name.String(), owner: catalog.BootstrapSuperuserOID, schema: "pg_catalog"}
	switch {
	case f.r != nil:
		m := p.d.routineMember(f.r)
		obj.name, obj.schema, obj.owner = m.name, m.schema, m.owner
	case f.agg != nil:
		m := p.d.aggregateMember(f.agg)
		obj.name, obj.schema, obj.owner = m.name, m.schema, m.owner
	default:
		if owner, ok := p.d.im.BuiltinProcOwners(p.d.dbOid)[f.oid]; ok {
			obj.owner = owner
		}
	}
	return obj, nil
}

// ownsType is the ownership check of a type by its spelling. A built-in type
// belongs to the bootstrap superuser.
func (p *ddlPermissions) ownsType(spelling string) (bool, string) {
	base := strings.TrimSuffix(spelling, "[]")
	schema, bare, qualified := strings.Cut(base, ".")
	if !qualified {
		schema, bare = "", base
	}
	if obj := p.named("type", parser.ObjectName{Schema: schema, Name: bare}, nil, ""); obj != nil {
		return p.d.owns(obj.owner), obj.name
	}
	if t, ok := p.o.lookupTableWithSearch(parser.ObjectName{Schema: schema, Name: bare}); ok && t != nil {
		return p.d.owns(p.tableObject(t, bare).owner), bare
	}
	oid := regTypeOIDOf(p.o.ctx, spelling)
	if oid == 0 {
		return true, spelling // reported as missing
	}
	return p.d.owns(catalog.BootstrapSuperuserOID),
		RegtypeName(p.d.im, oid, func(schema string) bool { return !RegObjectSchemaVisible(p.o.ctx, schema) })
}

func mustBeSuperuser(format string, args ...any) error {
	return insufficientPrivilege("", format, args...)
}

func (p *ddlPermissions) check(stmt parser.Stmt) error {
	d, role := p.d, p.d.role
	switch s := stmt.(type) {
	case *parser.CreateTableStmt:
		return p.createTable(s)
	case *parser.CreateViewStmt:
		schema := s.Name.Schema
		if s.Temporary {
			schema = "pg_temp"
		}
		if err := p.createIn(role, schema); err != nil || !s.OrReplace {
			return err
		}
		if schema == "" {
			schema = currentWritableSchema(p.o.ctx)
		}
		if t, ok := p.o.lookupTableWithSearch(parser.ObjectName{Schema: schema, Name: s.Name.Name}); ok && t != nil {
			return p.owns(p.tableObject(t, s.Name.Name))
		}
	case *parser.CreateMatViewStmt:
		return p.createIn(role, s.Name.Schema)
	case *parser.CreateSequenceStmt:
		if s.Temporary {
			return p.createIn(role, "pg_temp")
		}
		return p.createIn(role, s.Name.Schema)
	case *parser.CreateIndexStmt:
		if t, ok := p.o.lookupTableWithSearch(s.Table); ok && t != nil {
			obj := p.tableObject(t, s.Table.Name)
			if err := p.owns(obj); err != nil {
				return err
			}
			return p.createIn(role, obj.schema)
		}
	case *parser.AlterTableStmt:
		return p.alterTable(s)
	case *parser.AlterSequenceStmt:
		return p.owns(p.relation(s.Name))
	case *parser.DropTableStmt:
		return p.dropRelations(s.Names, "table", s.IfExists)
	case *parser.DropViewStmt:
		return p.dropRelations(s.Names, "view", s.IfExists)
	case *parser.DropIndexStmt:
		return p.dropRelations(s.Names, "index", s.IfExists)

	case *parser.CreateTriggerStmt:
		if t, ok := p.o.lookupTableWithSearch(s.Table); ok && t != nil && !p.tablePriv(t, 't') {
			return permissionDeniedFor(p.d.tableMember(t).kind, t.Name)
		}
	case *parser.DropTriggerStmt:
		return p.dropTableObject(s.Table, func(t *catalog.Table) bool { return hasTrigger(t, s.Name) })
	case *parser.CreateRuleStmt:
		return p.owns(p.relation(s.Table))
	case *parser.AlterTriggerRenameStmt:
		return p.owns(p.relation(s.Table))
	case *parser.AlterRuleRenameStmt:
		return p.owns(p.relation(s.Table))
	case *parser.DropRuleStmt:
		return p.dropTableObject(s.Table, func(t *catalog.Table) bool { return hasRule(t, s.Name) })
	case *parser.CreatePolicyStmt:
		return p.owns(p.relation(s.Table))
	case *parser.DropPolicyStmt:
		return p.dropTableObject(s.Table, func(t *catalog.Table) bool { return hasPolicy(t, s.Name) })

	case *parser.CreateStatisticsStmt:
		if err := p.owns(p.relation(s.FromTable)); err != nil {
			return err
		}
		return p.createIn(role, s.Name.Schema)
	case *parser.AlterStatisticsStmt:
		return p.alter(p.named("statistics", s.Name, nil, ""), s.NewName, s.NewOwner, s.NewSchema)

	case *parser.CreateFunctionStmt:
		if err := p.createRoutine(s.Name, s.Language); err != nil {
			return err
		}
		if s.Leakproof {
			return mustBeSuperuser("only superuser can define a leakproof function")
		}
	case *parser.CreateProcedureStmt:
		return p.createRoutine(s.Name, s.Language)
	case *parser.CreateAggregateStmt:
		if err := p.createIn(role, orPublic(s.Name.Schema)); err != nil {
			return err
		}
		// The registry has one aggregate of a name, whatever its schema: this
		// statement replaces that one.
		if a, ok := d.im.LookupUserAggregateByName(catalog.AggregateLookupName(s.Name)); ok && !d.owns(a.OwnerOrDefault()) {
			return notOwner("function", s.Name.Name)
		}
	case *parser.AlterFunctionStmt:
		obj, err := p.routine(alterFunctionKind(s), s.Name, s.Args)
		if err != nil {
			return err
		}
		if s.RenameTo == "" && s.NewOwner == "" && s.NewSchema == "" {
			if obj != nil {
				obj.name = obj.written
			}
			if err := p.owns(obj); err != nil {
				return err
			}
			if s.Leakproof != nil && *s.Leakproof {
				return mustBeSuperuser("only superuser can define a leakproof function")
			}
			return nil
		}
		if obj != nil {
			obj.kind = "function"
		}
		return p.alter(obj, s.RenameTo, s.NewOwner, s.NewSchema)
	case *parser.AlterAggregateRenameStmt:
		return p.rename(p.aggregateAsFunction(s.OldName))
	case *parser.AlterAggregateOwnerStmt:
		return p.changeOwner(p.aggregateAsFunction(s.Name), s.NewOwner)
	case *parser.DropFunctionStmt:
		for _, t := range append([]parser.DropFunctionItem{{Name: s.Name, Args: s.Args}}, s.Extras...) {
			if err := p.dropRoutine("function", t.Name, t.Args); err != nil {
				return err
			}
		}
	case *parser.DropProcedureStmt:
		for _, t := range append([]parser.DropFunctionItem{{Name: s.Name, Args: s.Args}}, s.Extras...) {
			if err := p.dropRoutine(cmp.Or(s.ObjKind, "procedure"), t.Name, t.Args); err != nil {
				return err
			}
		}
	case *parser.CreateTypeStmt:
		return p.createIn(role, orPublic(s.Schema))
	case *parser.CreateDomainStmt:
		return p.createIn(role, s.Schema)
	case *parser.AlterTypeStmt:
		return p.alterType(s)
	case *parser.AlterDomainStmt:
		obj := p.named("domain", parser.ObjectName{Schema: s.Schema, Name: s.Name}, nil, "")
		if s.Action == "owner" {
			return p.changeOwner(obj, s.NewOwner)
		}
		if s.Action == "schema" && obj != nil {
			return p.setTypeSchema(obj, s.NewName)
		}
		return p.owns(obj)
	case *parser.DropTypeStmt:
		return p.dropNamed("type", s.Names, nil, "")
	case *parser.DropDomainStmt:
		return p.dropNamed("domain", s.Names, nil, "")

	case *parser.CreateCollationStmt:
		return p.createIn(role, orPublic(s.Name.Schema))
	case *parser.AlterCollationStmt:
		return p.alter(p.named("collation", s.Name, nil, ""), s.NewName, s.NewOwner, s.NewSchema)
	case *parser.AlterOpClassStmt:
		return p.alter(p.named(s.Kind, s.Name, nil, s.Method), s.NewName, s.NewOwner, s.NewSchema)
	case *parser.AlterConversionStmt:
		return p.alter(p.named("conversion", s.Name, nil, ""), s.NewName, s.NewOwner, s.NewSchema)
	case *parser.AlterOperatorSetStmt:
		return p.owns(p.named("operator", s.Name, []string{s.LeftType, s.RightType}, ""))
	case *parser.CreateOpClassStmt:
		if err := p.createIn(role, s.Schema); err != nil {
			return err
		}
		return mustBeSuperuser("must be superuser to create an operator class")
	case *parser.AlterOpFamilyAddStmt, *parser.AlterOpFamilyDropStmt:
		return mustBeSuperuser("must be superuser to alter an operator family")
	case *parser.AlterTSConfigStmt:
		return p.alter(p.named("text search configuration", s.ConfigName, nil, ""), s.NewName, "", s.NewSchema)
	case *parser.AlterTSDictStmt:
		return p.alter(p.named("text search dictionary", s.DictName, nil, ""), s.NewName, "", s.NewSchema)

	case *parser.AlterSchemaStmt:
		return p.alterSchema(s)
	case *parser.CreateLanguageStmt:
		return mustBeSuperuser("must be superuser to create custom procedural language")
	case *parser.CreateAccessMethodStmt:
		return insufficientPrivilege("Must be superuser to create an access method.",
			"permission denied to create access method %q", s.Name)
	case *parser.CreateEventTriggerStmt:
		return insufficientPrivilege("Must be superuser to create an event trigger.",
			"permission denied to create event trigger %q", s.Name)
	case *parser.AlterEventTriggerStmt:
		obj := p.named("event trigger", parser.ObjectName{Name: s.Name}, nil, "")
		if s.Action != "owner" {
			return p.owns(obj)
		}
		owner, err := p.o.resolveNewOwnerOID(s.NewOwner, 0)
		if err != nil || obj == nil || aclOwnerOrBootstrap(obj.owner) == owner {
			return err
		}
		if err := p.owns(obj); err != nil {
			return err
		}
		if !d.im.IsSuperuser(owner) {
			return insufficientPrivilege("The owner of an event trigger must be a superuser.",
				"permission denied to change owner of event trigger \"%s\"", s.Name)
		}

	case *parser.CreatePublicationStmt:
		if err := p.createInDatabase(role); err != nil {
			return err
		}
		if s.AllTables {
			return mustBeSuperuser("must be superuser to create FOR ALL TABLES publication")
		}
		if len(s.Schemas) > 0 {
			return mustBeSuperuser("must be superuser to create FOR TABLES IN SCHEMA publication")
		}
		return p.ownsTables(s.Tables)
	case *parser.AlterPublicationRenameStmt:
		return p.rename(p.named("publication", parser.ObjectName{Name: s.Name}, nil, ""))
	case *parser.AlterPublicationOptionsStmt:
		return p.owns(p.named("publication", parser.ObjectName{Name: s.Name}, nil, ""))
	case *parser.AlterPublicationTablesStmt:
		if err := p.owns(p.named("publication", parser.ObjectName{Name: s.Name}, nil, "")); err != nil {
			return err
		}
		if strings.EqualFold(s.Action, "drop") {
			return nil
		}
		if len(s.Schemas) > 0 {
			return mustBeSuperuser("must be superuser to add or set schemas")
		}
		return p.ownsTables(s.Tables)
	case *parser.AlterPublicationOwnerStmt:
		return p.publicationOwner(s)
	case *parser.DropPublicationStmt:
		for _, n := range s.Names {
			if err := p.owns(p.named("publication", parser.ObjectName{Name: n}, nil, "")); err != nil {
				return err
			}
		}

	case *parser.CreateTablespaceStmt:
		return insufficientPrivilege("Must be superuser to create a tablespace.", "permission denied to create tablespace %q", s.Name)
	case *parser.DropTablespaceStmt:
		return p.ownsTablespace(s.Name)
	case *parser.AlterTablespaceStmt:
		if err := p.ownsTablespace(s.Name); err != nil || s.NewOwner == "" {
			return err
		}
		owner, err := p.o.resolveNewOwnerOID(s.NewOwner, 0)
		if err != nil {
			return err
		}
		return p.canSetRole(owner)

	case *parser.AlterDefaultPrivilegesStmt:
		for _, r := range s.Roles {
			if oid, err := p.o.resolveNewOwnerOID(r, 0); err == nil && !d.im.HasPrivsOfRole(role, oid) {
				return insufficientPrivilege("", "permission denied to change default privileges")
			}
		}
	case *parser.DropOwnedStmt:
		for _, r := range s.Roles {
			if oid, err := p.o.resolveNewOwnerOID(r, 0); err == nil && !d.im.HasPrivsOfRole(role, oid) {
				return &ExecError{Code: "42501", Message: "permission denied to drop objects",
					Detail: fmt.Sprintf("Only roles with privileges of role %q may drop objects owned by it.", d.im.RoleNameForOID(oid))}
			}
		}
	case *parser.CommentOnStmt:
		return p.comment(s)
	case *parser.DropCompatStmt:
		return p.dropCompat(s)
	case *parser.CompatNoopStmt:
		return p.compatNoop(s)
	}
	return nil
}

func hasRule(t *catalog.Table, name string) bool {
	return slices.ContainsFunc(t.Rules, func(r catalog.RuleInfo) bool { return r.Name == name })
}

func hasPolicy(t *catalog.Table, name string) bool {
	return slices.ContainsFunc(t.Policies, func(x catalog.PolicyInfo) bool { return x.Name == name })
}

func hasTrigger(t *catalog.Table, name string) bool {
	return slices.ContainsFunc(t.Triggers, func(x catalog.Trigger) bool { return x.Name == name })
}

func (p *ddlPermissions) aggregateAsFunction(name parser.ObjectName) *ownedObject {
	obj := p.named("aggregate", name, nil, "")
	if obj != nil {
		obj.kind = "function"
	}
	return obj
}

func (p *ddlPermissions) createTable(s *parser.CreateTableStmt) error {
	schema := s.Name.Schema
	if s.Temporary {
		schema = "pg_temp"
	}
	if s.SelectSource != nil || s.ExecuteSource != nil {
		// CreateTableAsRelExists comes first.
		if schema == "" {
			schema = currentWritableSchema(p.o.ctx)
		}
		if _, ok := p.o.lookupTableWithSearch(parser.ObjectName{Schema: schema, Name: s.Name.Name}); ok {
			return nil
		}
	}
	if err := p.createIn(p.d.role, schema); err != nil {
		if e, ok := err.(*ExecError); ok && !isTempSchemaName(schema) {
			e.Pos = s.Name.Pos()
		}
		return err
	}
	parents := s.Inherits
	if s.PartitionOf != nil {
		parents = append(slices.Clone(parents), s.PartitionOf.Parent)
	}
	for _, name := range s.LikeTables {
		if t, ok := p.o.lookupTableWithSearch(name); ok && t != nil && !p.tablePriv(t, 'r') {
			return permissionDeniedFor(p.d.tableMember(t).kind, t.Name)
		}
	}
	return p.ownsTables(parents)
}

func (p *ddlPermissions) ownsTables(names []parser.ObjectName) error {
	for _, n := range names {
		obj := p.relation(n)
		if obj == nil {
			return nil
		}
		if err := p.owns(obj); err != nil {
			return err
		}
	}
	return nil
}

func (p *ddlPermissions) dropRelations(names []parser.ObjectName, kind string, ifExists bool) error {
	for _, n := range names {
		var obj *ownedObject
		if kind == "index" {
			obj = p.index(n)
		} else {
			obj = p.relation(n)
		}
		if obj == nil && ifExists {
			continue
		}
		if obj == nil || obj.kind != kind {
			return nil
		}
		if err := p.ownsOrSchema(obj); err != nil {
			return err
		}
	}
	return nil
}

// dropTableObject is the check of DROP TRIGGER, RULE and POLICY. A missing one
// is reported first.
func (p *ddlPermissions) dropTableObject(table parser.ObjectName, exists func(*catalog.Table) bool) error {
	obj := p.relation(table)
	if obj == nil || obj.table == nil || !exists(obj.table) {
		return nil
	}
	obj.kind = "relation"
	return p.owns(obj)
}

func (p *ddlPermissions) dropRoutine(kind string, name parser.ObjectName, args []parser.FunctionArg) error {
	obj, err := p.routine(kind, name, args)
	if err != nil {
		return err
	}
	return p.ownsOrSchema(obj)
}

func (p *ddlPermissions) dropNamed(kind string, names []parser.ObjectName, args []string, method string) error {
	for _, n := range names {
		if err := p.ownsOrSchema(p.named(kind, n, args, method)); err != nil {
			return err
		}
	}
	return nil
}

// createRoutine leaves the owner of a replaced function to ddlOp.createRoutine.
func (p *ddlPermissions) createRoutine(name parser.ObjectName, language string) error {
	if err := p.createIn(p.d.role, name.Schema); err != nil {
		return err
	}
	switch lang := strings.ToLower(language); lang {
	case "", "sql", "plpgsql":
	case "c", "internal":
		return permissionDeniedFor("language", lang)
	default:
		if l, ok := p.d.im.LookupUserLanguage(p.d.dbOid, lang); ok && !l.Trusted {
			return permissionDeniedFor("language", lang)
		}
	}
	return nil
}

// repeatedForChildren tells whether PostgreSQL applies the action to the
// children of a table, which must belong to the user, too.
func repeatedForChildren(k parser.AlterTableActionKind) bool {
	switch k {
	case parser.AlterTableAddColumn, parser.AlterTableDropColumn, parser.AlterTableAlterColumnType, parser.AlterTableSetDefault,
		parser.AlterTableDropDefault, parser.AlterTableSetNotNull, parser.AlterTableDropNotNull, parser.AlterTableAddNotNull,
		parser.AlterTableSetStatistics, parser.AlterTableSetStorage, parser.AlterTableSetCompression, parser.AlterTableRenameColumn,
		parser.AlterTableDropConstraint, parser.AlterTableRenameConstraint, parser.AlterTableValidateConstraint:
		return true
	}
	return false
}

func (p *ddlPermissions) alterTable(s *parser.AlterTableStmt) error {
	obj := p.relation(s.Name)
	if obj == nil {
		return nil
	}
	if err := p.owns(obj); err != nil {
		return err
	}
	switch {
	case s.SetSchema != "":
		return p.o.lookupCreationNamespace(p.d, s.SetSchema)
	case s.OwnerTo != "":
		if obj.kind == "index" {
			return nil
		}
		return p.changeOwner(obj, s.OwnerTo)
	case s.EnableDisableTrigger && s.TriggerTargetKind == "all" && obj.table != nil:
		for _, t := range obj.table.InternalTriggers {
			return insufficientPrivilege("", "permission denied: %q is a system trigger", t.Name)
		}
	}
	var children []*catalog.Table
	if obj.table != nil && obj.kind != "index" && !s.Only {
		children = p.d.im.AllInheritors(obj.table.OID, p.d.dbOid, "")
	}
	for _, a := range s.Actions {
		if repeatedForChildren(a.Kind) {
			for _, c := range children {
				if err := p.owns(p.tableObject(c, c.Name)); err != nil {
					return err
				}
			}
		}
		var other []parser.ObjectName
		switch a.Kind {
		case parser.AlterTableRenameTable:
			if err := p.createIn(p.d.role, obj.schema); err != nil {
				return err
			}
		case parser.AlterTableAttachPartition:
			other = append(other, a.AttachPartitionOf.Parent)
		case parser.AlterTableInherit:
			other = append(other, a.InheritParent)
		}
		if err := p.ownsTables(other); err != nil {
			return err
		}
	}
	return nil
}

func (p *ddlPermissions) setTypeSchema(obj *ownedObject, schema string) error {
	if err := p.owns(obj); err != nil {
		return err
	}
	return p.o.lookupCreationNamespace(p.d, schema)
}

func (p *ddlPermissions) alterType(s *parser.AlterTypeStmt) error {
	obj := p.named("type", parser.ObjectName{Schema: s.Schema, Name: s.Name}, nil, "")
	if obj == nil {
		return nil
	}
	if s.NewOwner != "" {
		return p.changeOwner(obj, s.NewOwner)
	}
	if s.NewSchema != "" {
		return p.setTypeSchema(obj, s.NewSchema)
	}
	if s.AddAttrName != "" || s.RenameAttrOld != "" || s.DropAttrName != "" || s.AlterAttrName != "" || len(s.AttrCmds) > 0 {
		// The attributes are columns of a relation.
		obj.kind, obj.name = "table", s.Name
	}
	return p.owns(obj)
}

func (p *ddlPermissions) alterSchema(s *parser.AlterSchemaStmt) error {
	obj := p.named("schema", parser.ObjectName{Name: s.Name}, nil, "")
	if obj == nil {
		return nil
	}
	if s.Action == "owner" {
		owner, err := p.o.resolveNewOwnerOID(s.NewOwner, 0)
		if err != nil || aclOwnerOrBootstrap(obj.owner) == owner {
			return err
		}
		if err := p.owns(obj); err != nil {
			return err
		}
		if err := p.canSetRole(owner); err != nil {
			return err
		}
	} else if err := p.owns(obj); err != nil {
		return err
	}
	return p.createInDatabase(p.d.role)
}

func (p *ddlPermissions) publicationOwner(s *parser.AlterPublicationOwnerStmt) error {
	owner, err := p.o.resolveNewOwnerOID(s.NewOwner, 0)
	obj := p.named("publication", parser.ObjectName{Name: s.Name}, nil, "")
	if err != nil || obj == nil || aclOwnerOrBootstrap(obj.owner) == owner {
		return err
	}
	if err := p.owns(obj); err != nil {
		return err
	}
	if err := p.canSetRole(owner); err != nil {
		return err
	}
	if err := p.createInDatabase(owner); err != nil {
		return err
	}
	pub, _ := p.o.ctx.PubSub.LookupPublication(s.Name, p.d.dbOid)
	if p.d.im.IsSuperuser(owner) || !pub.AllTables && len(pub.Schemas) == 0 {
		return nil
	}
	hint := "The owner of a FOR ALL TABLES publication must be a superuser."
	if !pub.AllTables {
		hint = "The owner of a FOR TABLES IN SCHEMA publication must be a superuser."
	}
	return insufficientPrivilege(hint, "permission denied to change owner of publication %q", pub.Name)
}

func (p *ddlPermissions) ownsTablespace(name string) error {
	if _, ok := p.d.im.LookupTablespaceOID(name); !ok {
		return nil
	}
	if p.d.owns(p.d.im.TablespaceOwner(name)) {
		return nil
	}
	return notOwner("tablespace", name)
}

// comment is check_object_ownership for COMMENT ON.
func (p *ddlPermissions) comment(s *parser.CommentOnStmt) error {
	kind := s.ObjKind
	switch kind {
	case "table", "view", "sequence", "materialized view", "foreign table", "index":
		if obj := p.relation(s.ObjName); obj != nil && obj.kind == kind {
			return p.owns(obj)
		}
	case "column":
		return p.dropTableObject(s.ObjName, func(t *catalog.Table) bool {
			return slices.ContainsFunc(t.Columns, func(c catalog.Column) bool { return c.Name == s.SubName })
		})
	case "constraint", "trigger", "policy", "rule":
		return p.dropTableObject(s.ObjName, func(t *catalog.Table) bool {
			switch kind {
			case "trigger":
				return hasTrigger(t, s.SubName)
			case "policy":
				return hasPolicy(t, s.SubName)
			case "rule":
				return hasRule(t, s.SubName)
			}
			return false // execCommentOn looks for the constraint, then for the owner
		})
	case "domain constraint":
		return p.owns(p.named("domain", s.ObjName, nil, ""))
	case "function", "procedure", "routine", "aggregate":
		obj, err := p.routine(kind, s.ObjName, s.Args)
		if err != nil {
			return err
		}
		if obj != nil {
			obj.name = obj.written
		}
		return p.owns(obj)
	case "large object": // checked by execCommentOn
	case "cast":
		return p.ownsCast(s.CastSource, s.CastTarget)
	case "access method":
		return mustBeSuperuser("must be superuser")
	case "foreign data wrapper":
		kind = "foreign-data wrapper"
		fallthrough
	default:
		obj := p.named(kind, s.ObjName, nil, "")
		if obj != nil {
			obj.name = obj.written
		}
		return p.owns(obj)
	}
	return nil
}

func (p *ddlPermissions) ownsCast(source, target string) error {
	okS, nameS := p.ownsType(source)
	okT, nameT := p.ownsType(target)
	if okS || okT {
		return nil
	}
	return insufficientPrivilege("", "must be owner of type %s or type %s", nameS, nameT)
}

func (p *ddlPermissions) dropCompat(s *parser.DropCompatStmt) error {
	switch kind := strings.ToLower(s.ObjType); kind {
	case "sequence", "materialized view", "view", "table", "index", "foreign table":
		return p.dropRelations(s.Names, kind, s.IfExists)
	case "aggregate":
		return p.dropNamed(kind, s.Names, s.ArgTypes, "")
	case "cast":
		if len(s.CastTypes) == 2 {
			return p.ownsCast(s.CastTypes[0], s.CastTypes[1])
		}
	case "transform":
		if ok, name := p.ownsType(s.TransformType); !ok {
			return notOwner("type", name)
		}
	case "access method", "text search parser", "text search template":
		return mustBeSuperuser("must be superuser")
	default:
		return p.dropNamed(kind, s.Names, s.ArgTypes, s.UsingMethod)
	}
	return nil
}

func (p *ddlPermissions) compatNoop(s *parser.CompatNoopStmt) error {
	role := p.d.role
	switch s.ObjType {
	case "schema":
		return p.o.checkCreateSchema(s.SchemaAuthRole)
	case "operator":
		return p.createIn(role, s.ObjName.Schema)
	case "conversion", "text search dictionary", "text search configuration":
		if strings.HasPrefix(s.Tag, "ALTER ") {
			return p.owns(p.named(s.ObjType, s.ObjName, nil, ""))
		}
		return p.createIn(role, orPublic(s.ObjName.Schema))
	case "text search parser":
		return mustBeSuperuser("must be superuser to create text search parsers")
	case "text search template":
		return mustBeSuperuser("must be superuser to create text search templates")
	case "operator family":
		if err := p.createIn(role, s.ObjName.Schema); err != nil {
			return err
		}
		return mustBeSuperuser("must be superuser to create an operator family")
	case "cast":
		if len(s.ArgTypes) != 2 {
			return nil
		}
		if err := p.ownsCast(s.ArgTypes[0], s.ArgTypes[1]); err != nil {
			return err
		}
		for _, t := range s.ArgTypes {
			if err := checkTypeUsage(p.o.ctx, t); err != nil {
				return err
			}
		}
		if s.CastMethod == "b" {
			return mustBeSuperuser("must be superuser to create a cast WITHOUT FUNCTION")
		}
	case "transform":
		if ok, name := p.ownsType(s.TransformType); !ok {
			return notOwner("type", name)
		}
		for _, f := range []struct {
			name parser.ObjectName
			args []string
		}{{s.TransformFromFunc, s.TransformFromArgs}, {s.TransformToFunc, s.TransformToArgs}} {
			if f.name.Name == "" {
				continue
			}
			obj, err := p.routine("function", f.name, parsefunc.FunctionArgs(f.args))
			if err != nil {
				return err
			}
			if obj == nil || !p.d.owns(obj.owner) {
				return notOwner("function", f.name.String())
			}
		}
	}
	return nil
}

// checkCreateSchema is CreateSchemaCommand's permission check.
func (o *ddlOp) checkCreateSchema(owner string) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	ownerOID := uint32(0)
	if owner != "" {
		oid, err := o.resolveNewOwnerOID(owner, 0)
		if err != nil {
			return err
		}
		ownerOID = oid
	}
	return CheckCreateSchema(im, currentRoleOID(im, o.ctx), ownerOID, o.ctx.CurrentDatabase)
}

// CheckCreateSchema checks that role may create a schema for owner (0 for
// itself).
func CheckCreateSchema(im *catalog.InMemory, role, owner uint32, database string) error {
	if im.IsSuperuser(role) {
		return nil
	}
	if !databasePrivHeld(im, role, database, []privWant{{letter: 'C'}}) {
		return permissionDeniedFor("database", database)
	}
	if owner != 0 && !im.MemberCanSetRole(role, owner) {
		return insufficientPrivilege("", "must be able to SET ROLE %q", im.RoleNameForOID(owner))
	}
	return nil
}
