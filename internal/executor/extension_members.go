package executor

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// The objects that belong to an extension: finding them by name or address,
// moving and dropping them.

const (
	pgTypeRelOID         = 1247
	pgLanguageRelOID     = 2612
	plpgsqlLanguageRowID = 13627
)

// memberObject is an object that can belong to an extension.
type memberObject struct {
	addr  catalog.ObjectAddress
	types []catalog.ObjectAddress // row, array and multirange types that go along
	name  string                  // as an ownership error shows it
	// schema is empty for an object that is in none.
	schema string
	desc   string // getObjectDescription
	owner  uint32
	kind   string // "function", "foreign-data wrapper"
	sql    string // the object in an ALTER or DROP statement
	// routine, fdw, server and table are set for the kinds that dropObject
	// knows.
	routine *catalog.Routine
	fdw     *catalog.ForeignDataWrapper
	server  *catalog.ForeignServer
	table   *catalog.Table
	cast    *catalog.Cast
}

func (d *foreignDDL) typeAddresses(oids ...uint32) (out []catalog.ObjectAddress) {
	for _, oid := range oids {
		if oid != 0 {
			out = append(out, catalog.ObjectAddress{Class: pgTypeRelOID, OID: oid})
		}
	}
	return out
}

// visibleName adds the schema to a name, which is quoted if it has to be, unless the
// search path has it.
func (d *foreignDDL) visibleName(schema, name string) string {
	if own, _ := d.im.TempVisibility(schema, name); own || RegObjectSchemaVisible(d.ctx, schema) {
		return name
	}
	return sqlkeywords.QuoteIdentifier(schema) + "." + name
}

// visibleRoutine is visibleName for a routine, which is never found in the
// temporary schema.
func (d *foreignDDL) visibleRoutine(r *catalog.Routine) string {
	desc := routineDescription(r, func(i int) string {
		if i < len(r.ArgTypeOIDs) {
			return d.argumentType(r.ArgTypeOIDs[i], r.ArgTypes[i].Name, r.ArgTypes[i].IsArray)
		}
		return dependencyTypeName(r.ArgTypes[i].Name, r.ArgTypes[i].IsArray)
	})
	if RegObjectSchemaVisible(d.ctx, r.Schema) {
		return desc
	}
	return sqlkeywords.QuoteIdentifier(r.Schema) + "." + desc
}

// argumentType is format_type_be of the type oid, or of the type name if oid is
// not known.
func (d *foreignDDL) argumentType(oid uint32, name string, isArray bool) string {
	base, suffixed := strings.CutSuffix(name, "[]")
	isArray = isArray || suffixed
	if oid == 0 {
		oid = RoutineTypeOID(d.ctx.Catalog, name)
		if isArray && !suffixed {
			oid = RoutineTypeOID(d.ctx.Catalog, name+"[]")
		}
	}
	switch oid {
	case 0, catalog.OIDBpChar, catalog.OIDArrayBpChar, catalog.OIDBit, catalog.OIDArrayBit: // "bpchar" is the type with a modifier of -1
	default:
		if t := formatTypeWithTypmod(d.ctx, oid, -1); t != "???" {
			return t
		}
	}
	return dependencyTypeName(base, isArray)
}

// aggregateSignature is the name of an aggregate, without its schema, and its
// arguments.
func (d *foreignDDL) aggregateSignature(a *catalog.UserAggregate) string {
	parts := make([]string, len(a.ArgTypes))
	for i, t := range a.ArgTypes {
		parts[i] = d.argumentType(0, t, false)
	}
	return sqlkeywords.QuoteIdentifier(a.Name) + "(" + strings.Join(parts, ",") + ")"
}

func quotedName(schema, name string) string {
	return sqlkeywords.QuoteIdentifier(schema) + "." + sqlkeywords.QuoteIdentifier(name)
}

func (d *foreignDDL) routineMember(r *catalog.Routine) *memberObject {
	kind := "function"
	if r.IsProcedure {
		kind = "procedure"
	}
	return &memberObject{addr: catalog.ObjectAddress{Class: pgProcRelOID, OID: r.OID}, name: r.Name, schema: r.Schema, owner: r.OwnerOrDefault(),
		kind: kind, desc: "function " + d.visibleRoutine(r), routine: r}
}

func (d *foreignDDL) aggregateMember(a *catalog.UserAggregate) *memberObject {
	schema := d.im.SchemaNameForOID(a.NamespaceOIDOrDefault())
	return &memberObject{addr: catalog.ObjectAddress{Class: pgProcRelOID, OID: a.OID}, name: a.Name, schema: schema, owner: a.OwnerOrDefault(),
		kind: "aggregate", desc: "function " + d.visibleName(schema, d.aggregateSignature(a)),
		sql: "AGGREGATE " + quotedName(schema, a.Name) + "(" + strings.Join(a.ArgTypes, ", ") + ")"}
}

func (d *foreignDDL) tableMember(t *catalog.Table) *memberObject {
	kind := "table"
	switch {
	case t.IsSequence:
		kind = "sequence"
	case t.IsMatView:
		kind = "materialized view"
	case t.View != nil:
		kind = "view"
	case t.ForeignServerName != "":
		kind = "foreign table"
	}
	schema := cmpOrPublic(t.Schema)
	m := &memberObject{addr: catalog.ObjectAddress{Class: describeClassRelation, OID: t.OID}, name: t.Name, schema: schema, owner: t.OwnerOID(),
		kind: kind, desc: kind + " " + d.visibleName(schema, sqlkeywords.QuoteIdentifier(t.Name)), sql: strings.ToUpper(kind) + " " + quotedName(schema, t.Name), table: t}
	if t.RowTypeOID != 0 && !t.IsSequence {
		m.types = d.typeAddresses(t.RowTypeOID, t.RowTypeOID-1)
	}
	return m
}

func cmpOrPublic(schema string) string {
	if schema == "" {
		return "public"
	}
	return schema
}

func (d *foreignDDL) typeMember(kind, name string, namespace, owner uint32, oids ...uint32) *memberObject {
	schema := cmpOrPublic(d.im.SchemaNameForOID(namespace))
	addrs := d.typeAddresses(oids...)
	return &memberObject{addr: addrs[0], types: addrs[1:], name: name, schema: schema, owner: owner,
		kind: "type", desc: "type " + d.visibleName(schema, sqlkeywords.QuoteIdentifier(name)), sql: strings.ToUpper(kind) + " " + quotedName(schema, name)}
}

func (d *foreignDDL) namedType(name string) *memberObject {
	db := d.ctx.CurrentDatabaseOid
	if t, ok := d.im.LookupDomain(name, db); ok {
		return d.typeMember("domain", t.Name, t.NamespaceOID, t.OwnerOrDefault(), t.OID, t.ArrayOID)
	}
	if t, ok := d.im.LookupEnum(name, db); ok {
		return d.typeMember("type", t.Name, t.NamespaceOID, t.OwnerOrDefault(), t.OID, t.ArrayOID)
	}
	if t := d.im.LookupCompositeType(name, db); t != nil {
		return d.typeMember("type", t.Name, t.NamespaceOID, t.OwnerOrDefault(), t.OID, t.ArrayOID)
	}
	if t, ok := d.im.LookupRangeType(name, db); ok {
		return d.typeMember("type", t.Name, t.NamespaceOID, t.OwnerOrDefault(), t.OID, t.ArrayOID, t.MultirangeOID, t.MultirangeArrayOID)
	}
	return nil
}

func (d *foreignDDL) schemaMember(name string) *memberObject {
	oid := d.im.SchemaOID(name, d.dbOid)
	if oid == 0 {
		return nil
	}
	return &memberObject{addr: catalog.ObjectAddress{Class: describeClassNamespace, OID: oid}, name: name,
		owner: d.im.SchemaOwnerOID(name, d.dbOid), kind: "schema", desc: "schema " + name, sql: "SCHEMA " + sqlkeywords.QuoteIdentifier(name)}
}

func (d *foreignDDL) wrapperMember(f *catalog.ForeignDataWrapper) *memberObject {
	return &memberObject{addr: catalog.ObjectAddress{Class: pgFdwRelOID, OID: f.OID}, name: f.Name, owner: f.Owner,
		kind: "foreign-data wrapper", desc: "foreign-data wrapper " + f.Name, fdw: f}
}

func (d *foreignDDL) serverMember(s *catalog.ForeignServer) *memberObject {
	return &memberObject{addr: catalog.ObjectAddress{Class: pgForeignServerRelOID, OID: s.OID}, name: s.Name, owner: s.Owner,
		kind: "foreign server", desc: "server " + s.Name, server: s}
}

func (d *foreignDDL) languageMember(name string) *memberObject {
	m := &memberObject{addr: catalog.ObjectAddress{Class: pgLanguageRelOID}, name: name, kind: "language",
		desc: "language " + name, sql: "LANGUAGE " + sqlkeywords.QuoteIdentifier(name)}
	if l, ok := d.im.LookupUserLanguage(d.dbOid, name); ok {
		m.addr.OID, m.owner = l.OID, l.Owner
	} else if name == "plpgsql" {
		m.addr.OID = plpgsqlLanguageRowID
	} else if oid := catalog.LanguageNameToOID(name); oid != 0 {
		m.addr.OID, m.owner = oid, catalog.BootstrapSuperuserOID
	} else {
		return nil
	}
	return m
}

func (d *foreignDDL) operatorMember(oid uint32) *memberObject {
	op := d.im.LookupUserOperatorByOID(oid)
	if op == nil {
		return nil
	}
	schema := userOperatorSchema(d.im, op)
	operand := func(t string) string { return cmp.Or(t, "NONE") }
	return &memberObject{addr: catalog.ObjectAddress{Class: pgOperatorRelOID, OID: oid}, name: op.Name, schema: schema, owner: op.OwnerOrDefault(),
		kind: "operator", desc: "operator " + regoperatorOut(oid, d.ctx),
		sql: "OPERATOR " + sqlkeywords.QuoteIdentifier(schema) + "." + op.Name + " (" + operand(op.LeftType) + ", " + operand(op.RightType) + ")"}
}

// opMember is an operator class or family.
func (d *foreignDDL) opMember(kind string, class, oid uint32, name string, namespace, owner, method uint32) *memberObject {
	schema := cmpOrPublic(d.im.SchemaNameForOID(namespace))
	am, _ := catalog.AccessMethodNameByOID(method)
	return &memberObject{addr: catalog.ObjectAddress{Class: class, OID: oid}, name: name, schema: schema, owner: cmp.Or(owner, catalog.BootstrapSuperuserOID),
		kind: kind, desc: kind + " " + d.visibleName(schema, sqlkeywords.QuoteIdentifier(name)) + " for access method " + am,
		sql: strings.ToUpper(kind) + " " + quotedName(schema, name) + " USING " + sqlkeywords.QuoteIdentifier(am)}
}

func (d *foreignDDL) textSearchMember(kind string, class, oid uint32, name string, namespace, owner uint32) *memberObject {
	schema := cmpOrPublic(d.im.SchemaNameForOID(namespace))
	return &memberObject{addr: catalog.ObjectAddress{Class: class, OID: oid}, name: name, schema: schema, owner: cmp.Or(owner, catalog.BootstrapSuperuserOID),
		kind: kind, desc: d.textSearchDescription(kind, schema, name, oid), sql: strings.ToUpper(kind) + " " + quotedName(schema, name)}
}

// textSearchDescription is getObjectDescription for a configuration or a dictionary.
func (d *foreignDDL) textSearchDescription(kind, schema, name string, oid uint32) string {
	if kind == "text search parser" || kind == "text search template" {
		// TSParserIsVisible / TSTemplateIsVisible: the first of the name on
		// the search path.
		visible := false
		if kind == "text search parser" {
			found, _, _, err := lookupTSParser(d.ctx, parser.ObjectName{Name: name})
			visible = err == nil && found == oid
		} else {
			found, err := lookupTSTemplate(d.ctx, parser.ObjectName{Name: name})
			visible = err == nil && found.OID == oid
		}
		if visible {
			return kind + " " + sqlkeywords.QuoteIdentifier(name)
		}
		return kind + " " + quotedName(schema, name)
	}
	regType := "regconfig"
	if kind == tsDictKind {
		regType = "regdictionary"
	}
	if visible, _ := textSearchVisible(d.ctx, regType, oid); visible {
		return kind + " " + sqlkeywords.QuoteIdentifier(name)
	}
	return kind + " " + quotedName(schema, name)
}

// matchingMembers returns the user objects of one of these kinds that match
// accepts.
func (d *foreignDDL) matchingMembers(kind string, match func(name string, oid, method uint32) bool) (found []*memberObject) {
	switch kind {
	case "operator class":
		for _, c := range d.im.ListUserOperatorClasses() {
			if c.DBOid == d.dbOid && match(c.Name, c.OID, c.Method) {
				found = append(found, d.opMember(kind, pgOpclassRelOID, c.OID, c.Name, c.NamespaceOIDOrDefault(), c.Owner, c.Method))
			}
		}
	case "operator family":
		for _, f := range d.im.ListUserOperatorFamilies() {
			if f.DBOid == d.dbOid && match(f.Name, f.OID, f.Method) {
				found = append(found, d.opMember(kind, pgOpfamilyRelOID, f.OID, f.Name, f.NamespaceOIDOrDefault(), f.Owner, f.Method))
			}
		}
	case "text search configuration":
		for _, c := range d.im.ListUserTSConfigs(d.dbOid) {
			if match(c.Name, c.OID, 0) {
				found = append(found, d.textSearchMember(kind, pgTSConfigRelOID, c.OID, c.Name, c.NamespaceOID, c.Owner))
			}
		}
	case "text search dictionary":
		for _, t := range d.im.ListUserTSDictsForDBOid(d.dbOid) {
			if match(t.Name, t.OID, 0) {
				found = append(found, d.textSearchMember(kind, pgTSDictRelOID, t.OID, t.Name, t.NamespaceOID, t.Owner))
			}
		}
	case "text search parser":
		for _, p := range d.im.ListUserTSParsers(d.dbOid) {
			if match(p.Name, p.OID, 0) {
				found = append(found, d.textSearchMember(kind, pgTSParserRelOID, p.OID, p.Name, p.NamespaceOID, 0))
			}
		}
	case "text search template":
		for _, t := range d.im.ListUserTSTemplates(d.dbOid) {
			if match(t.Name, t.OID, 0) {
				found = append(found, d.textSearchMember(kind, pgTSTemplateRelOID, t.OID, t.Name, t.NamespaceOID, 0))
			}
		}
	}
	return found
}

// findMember looks on the search path if schema is empty.
func (d *foreignDDL) findMember(kind, schema, name string, method uint32) *memberObject {
	found := d.matchingMembers(kind, func(n string, _, m uint32) bool { return n == name && m == method })
	schemas := []string{schema}
	if schema == "" {
		schemas = searchPathSchemas(d.ctx)
	}
	for _, sc := range schemas {
		for _, m := range found {
			if m.schema == sc {
				return m
			}
		}
	}
	return nil
}

var memberKindOfClass = map[uint32]string{
	pgOpclassRelOID:  "operator class",
	pgOpfamilyRelOID: "operator family",
	pgTSConfigRelOID: "text search configuration",
	pgTSDictRelOID:   "text search dictionary",
}

// memberByAddress finds a member of an extension. A type that belongs to a
// relation or to another type is not found by itself.
func (d *foreignDDL) memberByAddress(a catalog.ObjectAddress) *memberObject {
	switch a.Class {
	case pgOperatorRelOID:
		return d.operatorMember(a.OID)
	case pgCastRelOID:
		for _, c := range d.im.ListCasts(d.dbOid) {
			if c.OID == a.OID {
				return &memberObject{addr: a, kind: "cast", desc: castDependencyDesc(d.ctx, c), cast: c, owner: catalog.BootstrapSuperuserOID}
			}
		}
	case pgOpclassRelOID, pgOpfamilyRelOID, pgTSConfigRelOID, pgTSDictRelOID:
		for _, m := range d.matchingMembers(memberKindOfClass[a.Class], func(_ string, oid, _ uint32) bool { return oid == a.OID }) {
			return m
		}
	case pgProcRelOID:
		if rs := routineRegistry(d.ctx); rs != nil {
			if r := rs.LookupByOID(a.OID); r != nil {
				return d.routineMember(r)
			}
		}
		if agg, ok := d.im.LookupUserAggregateByOID(a.OID); ok {
			return d.aggregateMember(agg)
		}
	case pgLanguageRelOID:
		if a.OID == plpgsqlLanguageRowID {
			return d.languageMember("plpgsql")
		}
	case pgFdwRelOID:
		for _, f := range d.im.ListForeignDataWrappers(d.dbOid) {
			if f.OID == a.OID {
				return d.wrapperMember(f)
			}
		}
	case pgForeignServerRelOID:
		for _, s := range d.im.ListForeignServers(d.dbOid) {
			if s.OID == a.OID {
				return d.serverMember(s)
			}
		}
	case describeClassRelation:
		if t, ok := d.im.LookupTableByOID(a.OID, d.dbOid); ok {
			return d.tableMember(t)
		}
	case describeClassNamespace:
		if name := d.im.SchemaNameForOID(a.OID); name != "" {
			return d.schemaMember(name)
		}
	case pgTypeRelOID:
		if t, ok := d.im.LookupDomainByOID(a.OID); ok {
			return d.namedType(spelledUserType(d.im, t.NamespaceOID, t.Name))
		}
		if t, ok := d.im.LookupEnumByOID(a.OID); ok {
			return d.namedType(spelledUserType(d.im, t.NamespaceOID, t.Name))
		}
		if t, ok := d.im.LookupCompositeTypeByOID(a.OID); ok {
			return d.namedType(spelledUserType(d.im, t.NamespaceOID, t.Name))
		}
		if t, ok := d.im.LookupRangeTypeByOID(a.OID); ok {
			return d.namedType(spelledUserType(d.im, t.NamespaceOID, t.Name))
		}
	}
	return nil
}

// dropKind is the kind of object a DROP statement names.
func dropKind(stmt parser.Stmt) string {
	switch s := stmt.(type) {
	case *parser.DropCompatStmt:
		return strings.ToLower(s.ObjType)
	case *parser.DropFunctionStmt:
		return "function"
	case *parser.DropProcedureStmt:
		if s.ObjKind != "" {
			return s.ObjKind
		}
		return "procedure"
	case *parser.DropTableStmt:
		return "table"
	case *parser.DropViewStmt:
		return "view"
	case *parser.DropTypeStmt:
		return "type"
	case *parser.DropDomainStmt:
		return "domain"
	}
	return ""
}

func castTypesOf(stmt parser.Stmt) []string {
	if s, ok := stmt.(*parser.DropCompatStmt); ok {
		return s.CastTypes
	}
	return nil
}

// namedMembers finds the objects a DROP statement names, and whether it can
// find objects of that kind at all. A missing object is an error if must is
// set and left out otherwise.
func (o *ddlOp) namedMembers(d *foreignDDL, stmt parser.Stmt, must bool) (out []*memberObject, known bool, err error) {
	kind := dropKind(stmt)
	add := func(m *memberObject, missing error) error {
		if m != nil {
			out = append(out, m)
		} else if must {
			return missing
		}
		return nil
	}
	addRoutines := func(items []parser.DropFunctionItem) error {
		for _, t := range items {
			m, err := o.namedRoutine(d, kind, t.Name, t.Args, must)
			if err != nil {
				return err
			}
			_ = add(m, nil)
		}
		return nil
	}
	var names []parser.ObjectName
	switch s := stmt.(type) {
	case *parser.DropFunctionStmt:
		err := addRoutines(append([]parser.DropFunctionItem{{Name: s.Name, Args: s.Args}}, s.Extras...))
		return out, true, err
	case *parser.DropProcedureStmt:
		err := addRoutines(append([]parser.DropFunctionItem{{Name: s.Name, Args: s.Args}}, s.Extras...))
		return out, true, err
	case *parser.DropTableStmt:
		names = s.Names
	case *parser.DropViewStmt:
		names = s.Names
	case *parser.DropTypeStmt:
		names = s.Names
	case *parser.DropDomainStmt:
		names = s.Names
	case *parser.DropCompatStmt:
		names = s.Names
	default:
		return nil, false, nil
	}
	if types := castTypesOf(stmt); kind == "cast" && len(types) == 2 {
		var m *memberObject
		if c := castOf(o.ctx, d.im, types[0], types[1]); c != nil {
			m = d.memberByAddress(catalog.ObjectAddress{Class: pgCastRelOID, OID: c.OID})
		}
		err := add(m, undefinedObject("cast from type %s to type %s does not exist", types[0], types[1]))
		return out, true, err
	}
	for _, n := range names {
		var m *memberObject
		missing := undefinedObject("%s \"%s\" does not exist", kind, n.String())
		switch kind {
		case "table", "view", "materialized view", "sequence", "foreign table":
			missing = &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" does not exist", n.String())}
			if t, ok := o.lookupTableWithSearch(n); ok {
				m = d.tableMember(t)
				if m.kind != kind {
					if must {
						return nil, true, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a %s", n.Name, kind)}
					}
					m = nil
				}
			}
		case "type", "domain":
			missing = undefinedObject("type \"%s\" does not exist", n.String())
			if m = d.namedType(typeLookupName(n)); m != nil {
				if n.Schema != "" && m.schema != n.Schema {
					m = nil
				} else if must && kind == "domain" && !strings.HasPrefix(m.sql, "DOMAIN") {
					return nil, true, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a domain", n.String())}
				}
			}
		case "schema":
			missing = &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", n.Name)}
			m = d.schemaMember(n.Name)
		case "foreign-data wrapper":
			if f, ok := d.im.LookupForeignDataWrapper(n.Name, d.dbOid); ok {
				m = d.wrapperMember(f)
			}
		case "server":
			if s, ok := d.im.LookupForeignServer(n.Name, d.dbOid); ok {
				m = d.serverMember(s)
			}
		case "language":
			m = d.languageMember(n.Name)
		case "operator":
			var left, right uint32
			if args := stmt.(*parser.DropCompatStmt).ArgTypes; len(args) == 2 {
				left, right = operandTypeOID(o.ctx, args[0]), operandTypeOID(o.ctx, args[1])
			}
			missing = &ExecError{Code: "42883", Message: "operator does not exist: " + operatorSignature(o.ctx, n.String(), left, right)}
			for _, c := range regoperCandidates(o.ctx, n.Schema, n.Name) {
				if c.left == left && c.right == right {
					m = d.operatorMember(c.oid)
				}
			}
		case "operator class", "operator family":
			am := stmt.(*parser.DropCompatStmt).UsingMethod
			method := catalog.AccessMethodOIDByName(am)
			if method == 0 {
				method = d.im.UserAccessMethodOID(am, d.dbOid)
			}
			missing = undefinedObject("%s \"%s\" does not exist for access method \"%s\"", kind, n.String(), am)
			if method == 0 {
				missing = undefinedObject("access method \"%s\" does not exist", am)
			}
			m = d.findMember(kind, n.Schema, n.Name, method)
		case "text search configuration", "text search dictionary", "text search parser", "text search template":
			m = d.findMember(kind, n.Schema, n.Name, 0)
		default:
			return nil, false, nil
		}
		if err := add(m, missing); err != nil {
			return nil, true, err
		}
	}
	return out, true, nil
}

// operandTypeOID is the type of an operator's operand, 0 for NONE.
func operandTypeOID(ctx *Context, name string) uint32 {
	if name == "" || strings.EqualFold(name, "none") {
		return 0
	}
	return regTypeOIDOf(ctx, name)
}

// operatorSignature is op_signature_string.
func operatorSignature(ctx *Context, name string, left, right uint32) string {
	typ := func(oid uint32) string {
		return RegtypeName(ctx.Catalog, oid, func(schema string) bool { return !RegObjectSchemaVisible(ctx, schema) })
	}
	if left != 0 {
		name = typ(left) + " " + name
	}
	if right != 0 {
		name += " " + typ(right)
	}
	return name
}

func dropArgList(stmt parser.Stmt) string {
	s, ok := stmt.(*parser.DropCompatStmt)
	if !ok {
		return ""
	}
	args := slices.Clone(s.ArgTypes)
	for i, a := range args {
		args[i] = dependencyTypeName(strings.TrimSuffix(a, "[]"), strings.HasSuffix(a, "[]"))
	}
	return strings.Join(args, ", ")
}

// namedRoutine is LookupFuncWithArgs. It returns nil for a built-in function, and
// for a missing one or another kind of object unless must is set.
func (o *ddlOp) namedRoutine(d *foreignDDL, kind string, name parser.ObjectName, args []parser.FunctionArg, must bool) (*memberObject, error) {
	f, err := o.lookupFuncWithArgs(kind, name, args, !must)
	switch {
	case err != nil && must:
		return nil, err
	case err != nil || f == nil:
		return nil, nil
	case f.r != nil:
		return d.routineMember(f.r), nil
	case f.agg != nil:
		return d.aggregateMember(f.agg), nil
	}
	return nil, nil
}

// checkDropsNoMember refuses a DROP statement that names a member of an
// extension, as findDependentObjects does for the object it starts from. An
// extension's own script may drop its members.
func (o *ddlOp) checkDropsNoMember(stmt parser.Stmt) error {
	if dropKind(stmt) == "" {
		return nil
	}
	if s, ok := stmt.(*parser.DropCompatStmt); ok && strings.EqualFold(s.ObjType, "extension") {
		return nil
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	members, _, err := o.namedMembers(d, stmt, false)
	if err != nil {
		return err
	}
	for _, m := range members {
		ext := im.ExtensionOf(d.dbOid, m.addr)
		// Without the right to drop it, the statement itself reports that.
		if ext == 0 || ext == o.ctx.CurrentExtension || !d.owns(m.owner) {
			continue
		}
		return requiredByExtension(m.desc, extensionName(o.ctx, im, ext))
	}
	return nil
}

func requiredByExtension(desc, extension string) error {
	return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot drop %s because extension %s requires it", desc, extension),
		Hint: fmt.Sprintf("You can drop extension %s instead.", extension)}
}

// moveMember is AlterObjectNamespace_oid.
func (o *ddlOp) moveMember(d *foreignDDL, m *memberObject, schema string) error {
	switch {
	case m.addr.Class == pgTypeRelOID:
		im, _ := underlyingInMemory(o.ctx.Catalog)
		return o.renameType(im, typeRenamer{refs: o.typesNamed(im, m.name)}, func() error {
			return o.setTypeSchema(im, parser.ObjectName{Schema: m.schema, Name: m.name}, schema)
		})
	case m.addr.Class == pgOperatorRelOID:
		return o.alterOperator(d, m, schema, 0)
	case m.addr.Class == pgProcRelOID && m.routine == nil:
		// goopg accepts ALTER ... SET SCHEMA for these without effect.
		return unsupported("SET SCHEMA is not supported for %s", m.desc)
	}
	if m.routine == nil {
		return o.runSQL("ALTER " + m.sql + " SET SCHEMA " + sqlkeywords.QuoteIdentifier(schema))
	}
	rs := routineRegistry(o.ctx)
	defer o.recordRoutineChanges(rs, []*catalog.Routine{m.routine})()
	if err := rs.SetSchema(m.routine, schema); err != nil {
		if errors.Is(err, catalog.ErrRoutineNameConflict) {
			return &ExecError{Code: "42723", Message: fmt.Sprintf("function %s already exists in schema \"%s\"", routineDependencyDesc(m.routine), schema)}
		}
		return err
	}
	if o.ctx.Pool == nil {
		return nil
	}
	return updateRoutineCatalogHeapRow(o.ctx, m.routine)
}

// memberDropObject is a member as DROP EXTENSION drops it.
func (d *foreignDDL) memberDropObject(o *ddlOp, m *memberObject, behavior parser.DropBehavior) *dropObject {
	var obj *dropObject
	switch {
	case m.routine != nil:
		obj = d.dropFunctionObject(o, m.routine)
	case m.fdw != nil:
		obj = d.dropWrapperObject(o, m.fdw)
	case m.server != nil:
		obj = d.dropServerObject(o, m.server)
	case m.cast != nil:
		obj = &dropObject{class: m.addr.Class, oid: m.addr.OID, desc: m.desc, drop: func() error { return dropCast(o.ctx, d.im, m.cast) }}
	case m.addr.Class == pgTypeRelOID:
		types := d.userTypes()
		i := slices.IndexFunc(types, func(t userType) bool { return t.oid == m.addr.OID })
		if i < 0 {
			return nil
		}
		obj = d.dropTypeObject(o, types[i])
	case m.table != nil && !m.table.IsSequence:
		obj = d.dropTableObject(o, m.table)
	default:
		sql := "DROP " + m.sql
		if behavior == parser.DropCascade {
			sql += " CASCADE"
		}
		obj = &dropObject{class: m.addr.Class, oid: m.addr.OID, desc: m.desc, drop: func() error { return o.runSQL(sql) }}
	}
	obj.auto = true
	return obj
}

// dropExtensionObject is an extension with its members and the extensions that
// require it.
func (d *foreignDDL) dropExtensionObject(o *ddlOp, e catalog.Extension, behavior parser.DropBehavior) *dropObject {
	return &dropObject{class: pgExtensionRelOID, oid: e.OID, desc: "extension " + e.Name,
		deps: func() (out []*dropObject) {
			for _, a := range d.im.ExtensionMembers(d.dbOid, e.OID) {
				if m := d.memberByAddress(a); m != nil {
					if obj := d.memberDropObject(o, m, behavior); obj != nil {
						out = append(out, obj)
					}
				}
			}
			for _, dep := range d.dependentExtensions(e) {
				out = append(out, d.dropExtensionObject(o, dep, behavior))
			}
			return out
		},
		drop: func() error {
			// The types of members that were tables.
			for _, a := range d.im.ExtensionMembers(d.dbOid, e.OID) {
				if err := removeExtensionMember(d.ctx, d.im, a); err != nil {
					return err
				}
			}
			if !d.im.DropExtension(e.OID, d.ctx.CurrentDatabase) {
				return concurrentUpdate()
			}
			if err := d.forget(pgExtensionRelOID, e.OID); err != nil {
				return err
			}
			return deleteExtensionRows(d.ctx, e.OID)
		}}
}

// execDropExtension is DROP EXTENSION: RemoveObjects and
// RemoveExtensionById.
func (o *ddlOp) execDropExtension(s *parser.DropCompatStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	var roots []*dropObject
	for _, n := range s.Names {
		name := n.String()
		e, err := d.extension(name)
		if err != nil {
			if !s.IfExists {
				return err
			}
			o.ctx.AddNotice(err.(*ExecError).Message + ", skipping")
			continue
		}
		if !d.owns(e.Owner) {
			return insufficientPrivilege("", "must be owner of extension %s", name)
		}
		if e.OID == o.ctx.CurrentExtension {
			return notInPrerequisiteState("cannot drop extension \"%s\" because it is being modified", name)
		}
		if !slices.ContainsFunc(roots, func(r *dropObject) bool { return r.oid == e.OID }) {
			roots = append(roots, d.dropExtensionObject(o, e, s.Behavior))
		}
	}
	return o.performDeletions(roots, s.Behavior)
}

// owningExtension is the extension obj belongs to, unless its own script is
// running (findDependentObjects, DEPENDENCY_EXTENSION).
func (d *foreignDDL) owningExtension(o *ddlOp, obj *dropObject, behavior parser.DropBehavior) *dropObject {
	ext := d.im.ExtensionOf(d.dbOid, catalog.ObjectAddress{Class: obj.class, OID: obj.oid})
	if ext == 0 || ext == d.ctx.CurrentExtension {
		return nil
	}
	e, ok := d.im.ExtensionByOID(ext, d.ctx.CurrentDatabase)
	if !ok {
		return nil
	}
	return d.dropExtensionObject(o, e, behavior)
}
