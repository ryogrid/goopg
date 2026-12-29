package executor

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// objectaddress.c: the names of an object of any catalog, and the object that they mean.

func init() {
	builtinSRFFuncs["pg_identify_object"] = identifyObject
	builtinSRFFuncs["pg_identify_object_as_address"] = identifyObjectAsAddress
	builtinSRFFuncs["pg_get_object_address"] = getObjectAddress
}

// objectClass says how getObjectIdentityParts and getObjectDescription read one catalog.
// The members are SQL expressions over the row c of the object.
type objectClass struct {
	oid   uint32
	table string
	join  string
	kind  string // SQL if it begins with "("
	other string // the kind of an object that is missing, if not kind

	schema   string // the OID of its schema
	name     string // set if it identifies the object together with the schema
	identity string
	names    string // the elements of object_names, or all of it if it begins with "ARRAY"
	args     string // an array expression or empty
	desc     string
}

const describeSQL = "pg_catalog.pg_describe_object"

// typeMark is a type in a result of the query, which formatTypeQualified replaces.
func typeMark(oid string) string { return "(chr(1) || " + oid + " || chr(1))" }

var typeMarks = regexp.MustCompile("\x01([0-9]+)\x01")

// schemaSQL is get_namespace_name_or_temp.
func schemaSQL(oid string) string {
	return "(SELECT CASE WHEN x.oid = pg_catalog.pg_my_temp_schema() THEN 'pg_temp' ELSE x.nspname::text END FROM pg_catalog.pg_namespace x WHERE x.oid = " + oid + ")"
}

func roleSQL(oid string) string {
	return "(SELECT x.rolname::text FROM pg_catalog.pg_authid x WHERE x.oid = " + oid + ")"
}

func nameOf(table, column, oid string) string {
	return "(SELECT x." + column + "::text FROM pg_catalog." + table + " x WHERE x.oid = " + oid + ")"
}

// classInSchema is a class of which schema and name identify an object.
func classInSchema(oid uint32, table, kind, prefix, visible string) objectClass {
	schema, name := "c."+prefix+"namespace", "c."+prefix+"name"
	ident := "quote_ident(" + name + "::text)"
	return objectClass{oid: oid, table: table, kind: kind, schema: schema, name: name,
		identity: "quote_ident(" + schemaSQL(schema) + ") || '.' || " + ident,
		names:    schemaSQL(schema) + ", " + name + "::text",
		desc: "'" + kind + " ' || CASE WHEN pg_catalog." + visible + "(c.oid) THEN '' ELSE quote_ident(" +
			nameOf("pg_namespace", "nspname", schema) + ") || '.' END || " + ident}
}

// named is a class of which the name identifies an object.
func named(oid uint32, table, kind, name string) objectClass {
	name = "c." + name
	return objectClass{oid: oid, table: table, kind: kind, name: name,
		identity: "quote_ident(" + name + "::text)", names: name + "::text", desc: "'" + kind + " ' || " + name + "::text"}
}

func relationIdentitySQL(oid string) string {
	return "(SELECT quote_ident(" + schemaSQL("r.relnamespace") + ") || '.' || quote_ident(r.relname::text) FROM pg_catalog.pg_class r WHERE r.oid = " + oid + ")"
}

func relationNamesSQL(oid string) string {
	return "(SELECT " + schemaSQL("r.relnamespace") + " FROM pg_catalog.pg_class r WHERE r.oid = " + oid + "), " + nameOf("pg_class", "relname", oid)
}

// ofRelation is a class of the objects that belong to a relation.
func ofRelation(oid uint32, table, kind, name, relation string) objectClass {
	name, relation = "c."+name+"::text", "c."+relation
	return objectClass{oid: oid, table: table, kind: kind,
		identity: "quote_ident(" + name + ") || ' on ' || " + relationIdentitySQL(relation),
		names:    relationNamesSQL(relation) + ", " + name,
		desc:     "'" + kind + " ' || " + name + " || ' on ' || " + describeSQL + "(1259, " + relation + ", 0)"}
}

const (
	familyIdentitySQL = "(SELECT quote_ident(n.nspname::text) || '.' || quote_ident(f.opfname::text) || ' USING ' || a.amname FROM pg_catalog.pg_opfamily f JOIN pg_catalog.pg_namespace n ON n.oid = f.opfnamespace JOIN pg_catalog.pg_am a ON a.oid = f.opfmethod WHERE f.oid = %s)"
	familyNamesSQL    = "(SELECT a.amname::text FROM pg_catalog.pg_opfamily f JOIN pg_catalog.pg_am a ON a.oid = f.opfmethod WHERE f.oid = %[1]s), (SELECT n.nspname::text FROM pg_catalog.pg_opfamily f JOIN pg_catalog.pg_namespace n ON n.oid = f.opfnamespace WHERE f.oid = %[1]s), (SELECT f.opfname::text FROM pg_catalog.pg_opfamily f WHERE f.oid = %[1]s)"
)

// ofFamily is pg_amop or pg_amproc.
func ofFamily(oid uint32, table, noun, prefix, number, member, memberType string) objectClass {
	family, number := "c."+prefix+"family", "c."+number
	left, right := "c."+prefix+"lefttype", "c."+prefix+"righttype"
	return objectClass{oid: oid, table: table, kind: noun + " of access method",
		identity: "'" + noun + " ' || " + number + " || ' (' || " + typeMark(left) + " || ', ' || " + typeMark(right) + " || ') of ' || " + fmt.Sprintf(familyIdentitySQL, family),
		names:    fmt.Sprintf(familyNamesSQL, family) + ", " + number + "::text",
		args:     "ARRAY[" + typeMark(left) + ", " + typeMark(right) + "]",
		desc: "'" + noun + " ' || " + number + " || ' (' || format_type(" + left + ", NULL) || ', ' || format_type(" + right + ", NULL) || ') of ' || " +
			describeSQL + "(2753, " + family + ", 0) || ': ' || c." + member + "::pg_catalog.oid::pg_catalog." + memberType}
}

func inMethod(c objectClass, method string) objectClass {
	am := nameOf("pg_am", "amname", "c."+method)
	if c.kind == "operator class" {
		c.identity += " || ' USING ' || quote_ident(" + am + ")"
	} else {
		c.identity += " || ' USING ' || " + am
	}
	c.names = am + ", " + c.names
	c.desc += " || ' for access method ' || " + am
	return c
}

const (
	procArgTypesSQL = "(SELECT string_agg(chr(1) || u.t || chr(1), ',' ORDER BY u.o) FROM unnest(c.proargtypes::oid[]) WITH ORDINALITY u(t, o))"
	defaultACLOn    = "CASE c.defaclobjtype WHEN 'r' THEN '%[1]s' WHEN 'S' THEN 'sequences' WHEN 'f' THEN 'functions' WHEN 'T' THEN 'types' WHEN 'n' THEN 'schemas' WHEN 'L' THEN 'large objects' END"
	mappedUserSQL   = "CASE WHEN c.umuser = 0 THEN 'public' ELSE (SELECT x.rolname::text FROM pg_catalog.pg_authid x WHERE x.oid = c.umuser) END"
)

var objectClasses = func() map[uint32]*objectClass {
	server := nameOf("pg_foreign_server", "srvname", "c.umserver")
	aclSchema := "(SELECT x.nspname::text FROM pg_catalog.pg_namespace x WHERE x.oid = c.defaclnamespace)"
	list := []objectClass{
		{oid: describeClassRelation, table: "pg_class", other: "relation", schema: "c.relnamespace", name: "c.relname",
			kind: "(CASE c.relkind WHEN 'r' THEN 'table' WHEN 'p' THEN 'table' WHEN 'i' THEN 'index' WHEN 'I' THEN 'index' WHEN 'S' THEN 'sequence'" +
				" WHEN 't' THEN 'toast table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' WHEN 'c' THEN 'composite type'" +
				" WHEN 'f' THEN 'foreign table' ELSE 'relation' END)",
			identity: relationIdentitySQL("c.oid"), names: relationNamesSQL("c.oid"),
			desc: "CASE c.relkind WHEN 'r' THEN 'table ' WHEN 'p' THEN 'table ' WHEN 'i' THEN 'index ' WHEN 'I' THEN 'index ' WHEN 'S' THEN 'sequence ' WHEN 't' THEN 'toast table '" +
				" WHEN 'v' THEN 'view ' WHEN 'm' THEN 'materialized view ' WHEN 'c' THEN 'composite type ' WHEN 'f' THEN 'foreign table ' ELSE 'relation ' END || c.oid::pg_catalog.regclass"},
		{oid: pgProcRelOID, table: "pg_proc", other: "routine", schema: "c.pronamespace",
			kind:     "(CASE c.prokind WHEN 'a' THEN 'aggregate' WHEN 'p' THEN 'procedure' ELSE 'function' END)",
			identity: "quote_ident(" + nameOf("pg_namespace", "nspname", "c.pronamespace") + ") || '.' || quote_ident(c.proname::text) || '(' || coalesce(" + procArgTypesSQL + ", '') || ')'",
			names:    schemaSQL("c.pronamespace") + ", c.proname::text",
			args:     "ARRAY(SELECT chr(1) || u.t || chr(1) FROM unnest(c.proargtypes::oid[]) WITH ORDINALITY u(t, o) ORDER BY u.o)"},
		{oid: pgTypeRelOID, table: "pg_type", kind: "type", schema: "c.typnamespace", name: "c.typname",
			identity: typeMark("c.oid"), names: typeMark("c.oid")},
		{oid: pgCastRelOID, table: "pg_cast", kind: "cast",
			identity: "'(' || " + typeMark("c.castsource") + " || ' AS ' || " + typeMark("c.casttarget") + " || ')'",
			names:    typeMark("c.castsource"), args: "ARRAY[" + typeMark("c.casttarget") + "]",
			desc: "'cast from ' || format_type(c.castsource, NULL) || ' to ' || format_type(c.casttarget, NULL)"},
		classInSchema(3456, "pg_collation", "collation", "coll", "pg_collation_is_visible"),
		{oid: pgConstraintRelOID, table: "pg_constraint", other: "constraint", schema: "c.connamespace",
			kind:     "(CASE WHEN c.conrelid <> 0 THEN 'table constraint' ELSE 'domain constraint' END)",
			identity: "quote_ident(c.conname::text) || ' on ' || CASE WHEN c.conrelid <> 0 THEN " + relationIdentitySQL("c.conrelid") + " ELSE " + typeMark("c.contypid") + " END",
			names: "ARRAY[CASE WHEN c.conrelid <> 0 THEN " + schemaSQL("(SELECT r.relnamespace FROM pg_catalog.pg_class r WHERE r.oid = c.conrelid)") + " ELSE " + typeMark("c.contypid") + " END, " +
				nameOf("pg_class", "relname", "c.conrelid") + ", CASE WHEN c.conrelid <> 0 THEN c.conname::text END]",
			args: "ARRAY[CASE WHEN c.conrelid = 0 THEN c.conname::text END]",
			desc: "'constraint ' || c.conname || CASE WHEN c.conrelid <> 0 THEN ' on ' || " + describeSQL + "(1259, c.conrelid, 0) ELSE '' END"},
		classInSchema(2607, "pg_conversion", "conversion", "con", "pg_conversion_is_visible"),
		{oid: 2604, table: "pg_attrdef", kind: "default value", join: "JOIN pg_catalog.pg_attribute a ON a.attrelid = c.adrelid AND a.attnum = c.adnum",
			identity: "'for ' || " + relationIdentitySQL("c.adrelid") + " || '.' || quote_ident(a.attname::text)",
			names:    relationNamesSQL("c.adrelid") + ", a.attname::text",
			desc:     "'default value for ' || " + describeSQL + "(1259, c.adrelid, c.adnum)"},
		named(pgLanguageRelOID, "pg_language", "language", "lanname"),
		{oid: 2613, table: "pg_largeobject_metadata", kind: "large object",
			identity: "c.oid::text", names: "c.oid::text", desc: "'large object ' || c.oid"},
		{oid: pgOperatorRelOID, table: "pg_operator", kind: "operator", schema: "c.oprnamespace",
			identity: "quote_ident(" + nameOf("pg_namespace", "nspname", "c.oprnamespace") + ") || '.' || c.oprname || '(' || CASE WHEN c.oprleft = 0 THEN 'NONE' ELSE " + typeMark("c.oprleft") +
				" END || ',' || CASE WHEN c.oprright = 0 THEN 'NONE' ELSE " + typeMark("c.oprright") + " END || ')'",
			names: schemaSQL("c.oprnamespace") + ", c.oprname::text",
			args:  "array_remove(ARRAY[CASE WHEN c.oprleft <> 0 THEN " + typeMark("c.oprleft") + " END, CASE WHEN c.oprright <> 0 THEN " + typeMark("c.oprright") + " END], NULL)",
			desc:  "'operator ' || c.oid::pg_catalog.regoperator"},
		inMethod(classInSchema(pgOpclassRelOID, "pg_opclass", "operator class", "opc", "pg_opclass_is_visible"), "opcmethod"),
		inMethod(classInSchema(pgOpfamilyRelOID, "pg_opfamily", "operator family", "opf", "pg_opfamily_is_visible"), "opfmethod"),
		named(2601, "pg_am", "access method", "amname"),
		ofFamily(2602, "pg_amop", "operator", "amop", "amopstrategy", "amopopr", "regoperator"),
		ofFamily(2603, "pg_amproc", "function", "amproc", "amprocnum", "amproc", "regprocedure"),
		ofRelation(2618, "pg_rewrite", "rule", "rulename", "ev_class"),
		ofRelation(2620, "pg_trigger", "trigger", "tgname", "tgrelid"),
		{oid: describeClassNamespace, table: "pg_namespace", kind: "schema", name: "c.nspname",
			identity: "quote_ident(" + schemaSQL("c.oid") + ")", names: schemaSQL("c.oid"), desc: "'schema ' || c.nspname"},
		classInSchema(3381, "pg_statistic_ext", "statistics object", "stx", "pg_statistics_obj_is_visible"),
		classInSchema(3601, "pg_ts_parser", "text search parser", "prs", "pg_ts_parser_is_visible"),
		classInSchema(pgTSDictRelOID, "pg_ts_dict", "text search dictionary", "dict", "pg_ts_dict_is_visible"),
		classInSchema(3764, "pg_ts_template", "text search template", "tmpl", "pg_ts_template_is_visible"),
		classInSchema(pgTSConfigRelOID, "pg_ts_config", "text search configuration", "cfg", "pg_ts_config_is_visible"),
		named(describeClassAuthID, "pg_authid", "role", "rolname"),
		{oid: 1261, table: "pg_auth_members", kind: "role membership",
			identity: "'membership of role ' || " + roleSQL("c.member") + " || ' in role ' || " + roleSQL("c.roleid"),
			desc:     "'membership of role ' || " + roleSQL("c.member") + " || ' in role ' || " + roleSQL("c.roleid")},
		named(describeClassDatabase, "pg_database", "database", "datname"),
		named(1213, "pg_tablespace", "tablespace", "spcname"),
		named(pgFdwRelOID, "pg_foreign_data_wrapper", "foreign-data wrapper", "fdwname"),
		named(pgForeignServerRelOID, "pg_foreign_server", "server", "srvname"),
		{oid: 1418, table: "pg_user_mapping", kind: "user mapping",
			identity: "quote_ident(" + mappedUserSQL + ") || ' on server ' || " + server,
			names:    mappedUserSQL, args: "ARRAY[" + server + "]",
			desc: "'user mapping for ' || " + mappedUserSQL + " || ' on server ' || " + server},
		{oid: 826, table: "pg_default_acl", kind: "default acl",
			identity: "'for role ' || quote_ident(" + roleSQL("c.defaclrole") + ") || coalesce(' in schema ' || quote_ident(" + schemaSQL("c.defaclnamespace") + "), '') || ' on ' || " + fmt.Sprintf(defaultACLOn, "tables"),
			names:    roleSQL("c.defaclrole") + ", " + schemaSQL("c.defaclnamespace"), args: "ARRAY[c.defaclobjtype::text]",
			desc: "'default privileges on new ' || " + fmt.Sprintf(defaultACLOn, "relations") + " || ' belonging to role ' || " + roleSQL("c.defaclrole") + " || coalesce(' in schema ' || " + aclSchema + ", '')"},
		named(pgExtensionRelOID, "pg_extension", "extension", "extname"),
		named(3466, "pg_event_trigger", "event trigger", "evtname"),
		{oid: 6243, table: "pg_parameter_acl", kind: "parameter ACL", identity: "c.parname", names: "c.parname", desc: "'parameter ' || c.parname"},
		ofRelation(describeClassPolicy, "pg_policy", "policy", "polname", "polrelid"),
		named(6104, "pg_publication", "publication", "pubname"),
		{oid: 6237, table: "pg_publication_namespace", kind: "publication namespace",
			identity: nameOf("pg_namespace", "nspname", "c.pnnspid") + " || ' in publication ' || " + nameOf("pg_publication", "pubname", "c.pnpubid"),
			names:    nameOf("pg_namespace", "nspname", "c.pnnspid"), args: "ARRAY[" + nameOf("pg_publication", "pubname", "c.pnpubid") + "]",
			desc: "'publication of schema ' || " + nameOf("pg_namespace", "nspname", "c.pnnspid") + " || ' in publication ' || " + nameOf("pg_publication", "pubname", "c.pnpubid")},
		{oid: 6106, table: "pg_publication_rel", kind: "publication relation",
			identity: relationIdentitySQL("c.prrelid") + " || ' in publication ' || " + nameOf("pg_publication", "pubname", "c.prpubid"),
			names:    relationNamesSQL("c.prrelid"), args: "ARRAY[" + nameOf("pg_publication", "pubname", "c.prpubid") + "]",
			desc: "'publication of ' || " + describeSQL + "(1259, c.prrelid, 0) || ' in publication ' || " + nameOf("pg_publication", "pubname", "c.prpubid")},
		named(6100, "pg_subscription", "subscription", "subname"),
		{oid: 3576, table: "pg_transform", kind: "transform",
			identity: "'for ' || " + typeMark("c.trftype") + " || ' language ' || " + nameOf("pg_language", "lanname", "c.trflang"),
			names:    typeMark("c.trftype"), args: "ARRAY[" + nameOf("pg_language", "lanname", "c.trflang") + "]",
			desc: "'transform for ' || format_type(c.trftype, NULL) || ' language ' || " + nameOf("pg_language", "lanname", "c.trflang")},
	}
	byOID := make(map[uint32]*objectClass, len(list))
	for i := range list {
		byOID[list[i].oid] = &list[i]
	}
	return byOID
}()

// objectIdentity is what the functions say about an object. Without an identity there is
// no such object.
type objectIdentity struct {
	kind, schema, name, identity Datum
	names, args                  Datum
}

// formatTypeQualified is format_type_be_qualified.
func formatTypeQualified(ctx *Context, oid uint32) string {
	if name, ok := catalog.BuiltinFormatTypeName(oid); ok {
		switch strings.TrimSuffix(name, "[]") {
		case "json", "bit", "bit varying", "boolean", "character", "character varying", "real", "double precision", "smallint", "integer", "bigint", "numeric",
			"interval", "time without time zone", "time with time zone", "timestamp without time zone", "timestamp with time zone":
			return name // the names of SQL
		}
		return "pg_catalog." + name
	}
	if name, ok := userTypeNameForOID(ctx.Catalog, oid, func(string) bool { return true }); ok {
		return name
	}
	return "???"
}

func (c *objectClass) identify(ctx *Context, oid uint32, sub int32) (id objectIdentity, err error) {
	id = objectIdentity{kind: NewStringDatum(cmp.Or(c.other, c.kind)), schema: NullDatum, name: NullDatum, identity: NullDatum, names: NullDatum, args: NullDatum}
	kind, name, schema, names, args := c.kind, cmp.Or(c.name, "NULL"), "NULL", c.names, cmp.Or(c.args, "NULL::text[]")
	if !strings.HasPrefix(kind, "(") {
		kind = quoteLiteral(kind)
	}
	if c.schema != "" {
		schema = "quote_ident(" + nameOf("pg_namespace", "nspname", c.schema) + ")"
	}
	if !strings.HasPrefix(names, "ARRAY") {
		names = "ARRAY[" + names + "]::text[]"
	}
	rows, err := internalCatalogQuery(ctx, fmt.Sprintf("SELECT %s, %s, quote_ident(%s::text), %s, array_remove(%s, NULL), array_remove(%s, NULL) FROM pg_catalog.%s c %s WHERE c.oid = %d",
		kind, schema, name, c.identity, names, args, c.table, c.join, oid))
	if err != nil || len(rows) == 0 {
		return id, err
	}
	r := rows[0]
	id.kind = r[0]
	list := func(d Datum) ([]string, error) {
		if d.IsNull() {
			return nil, nil
		}
		elems, _, err := textArrayElems(d)
		return elems, err
	}
	nameList, err := list(r[4])
	if err != nil {
		return id, err
	}
	argList, err := list(r[5])
	if err != nil {
		return id, err
	}
	identity := r[3].StringValue()
	if c.oid == describeClassRelation && sub != 0 {
		id.kind = NewStringDatum(id.kind.StringValue() + " column")
		cols, err := internalCatalogQuery(ctx, fmt.Sprintf(
			"SELECT attname::text, quote_ident(attname::text) FROM pg_catalog.pg_attribute WHERE attrelid = %d AND attnum = %d AND NOT attisdropped", oid, sub))
		if err != nil || len(cols) == 0 {
			return id, err
		}
		identity += "." + cols[0][1].StringValue()
		nameList = append(nameList, cols[0][0].StringValue())
	}
	types := func(s string) string {
		return typeMarks.ReplaceAllStringFunc(s, func(m string) string {
			t, _ := strconv.ParseUint(strings.Trim(m, "\x01"), 10, 32)
			return formatTypeQualified(ctx, uint32(t))
		})
	}
	text := func(l []string) Datum {
		elems := make([]array.Elem, len(l))
		for i, s := range l {
			elems[i].Text = types(s)
		}
		return textArrayDatum(elems, false)
	}
	id.schema, id.name, id.identity = r[1], r[2], NewStringDatum(types(identity))
	id.names, id.args = text(nameList), text(argList)
	return id, nil
}

func identifiedObject(ctx *Context, args []Datum) (objectIdentity, error) {
	c := objectClasses[uint32(args[0].Int)]
	if c == nil {
		return objectIdentity{}, unsupportedObjectClass(uint32(args[0].Int))
	}
	return c.identify(ctx, uint32(args[1].Int), int32(args[2].Int))
}

func unsupportedObjectClass(class uint32) error {
	return &ExecError{Code: "XX000", Message: fmt.Sprintf("unsupported object class: %d", class)}
}

// identifyObject is pg_identify_object.
func identifyObject(ctx *Context, args []Datum) ([]Row, error) {
	id, err := identifiedObject(ctx, args)
	return []Row{{id.kind, id.schema, id.name, id.identity}}, err
}

// identifyObjectAsAddress is pg_identify_object_as_address.
func identifyObjectAsAddress(ctx *Context, args []Datum) ([]Row, error) {
	id, err := identifiedObject(ctx, args)
	return []Row{{id.kind, id.names, id.args}}, err
}

// describe is getObjectDescription for the classes that describeObject has no code for.
func (c *objectClass) describe(ctx *Context, oid uint32) (string, bool, error) {
	if c.desc == "" {
		return "", false, nil
	}
	rows, err := internalCatalogQuery(ctx, fmt.Sprintf("SELECT %s FROM pg_catalog.%s c %s WHERE c.oid = %d", c.desc, c.table, c.join, oid))
	if err != nil || len(rows) == 0 || rows[0][0].IsNull() {
		return "", false, err
	}
	return rows[0][0].StringValue(), true, nil
}

// unmappedKinds are the kinds of objects that have no name for pg_get_object_address.
var unmappedKinds = []string{"toast table", "composite type", "index column", "sequence column", "toast table column", "view column",
	"materialized view column", "composite type column", "role membership"}

func invalidAddress(format string, args ...any) error {
	return &ExecError{Code: "22023", Message: fmt.Sprintf(format, args...)}
}

// subObject is the address of an object or of a column of it.
type subObject struct {
	catalog.ObjectAddress
	sub int32
}

// objectAddressLookup is get_object_address.
type objectAddressLookup struct {
	ctx        *Context
	kind       string
	name, args []string
}

// getObjectAddress is pg_get_object_address.
func getObjectAddress(ctx *Context, args []Datum) ([]Row, error) {
	l := objectAddressLookup{ctx: ctx, kind: args[0].StringValue()}
	if slices.Contains(unmappedKinds, l.kind) {
		return nil, invalidAddress("unsupported object type \"%s\"", l.kind)
	}
	known := l.kind == "table column" || l.kind == "foreign table column"
	for _, k := range []string{"table", "index", "sequence", "view", "materialized view", "foreign table", "aggregate", "function", "procedure", "table constraint", "domain constraint"} {
		known = known || l.kind == k
	}
	for _, c := range objectClasses {
		known = known || l.kind == c.kind
	}
	if !known {
		return nil, invalidAddress("unrecognized object type \"%s\"", l.kind)
	}
	list := func(d Datum, null string) ([]string, error) {
		elems, nulls, err := textArrayElems(d)
		if err == nil && slices.Contains(nulls, true) {
			err = invalidAddress("%s", null)
		}
		return elems, err
	}
	const noNulls = "name or argument lists may not contain nulls"
	exactly := func(what string, l []string, n int) error {
		if len(l) != n {
			return invalidAddress("%s list length must be exactly %d", what, n)
		}
		return nil
	}
	atLeast := func(l []string, n int) error {
		if len(l) < n {
			return invalidAddress("name list length must be at least %d", n)
		}
		return nil
	}
	var err error
	names, nulls, err := textArrayElems(args[1])
	if err != nil {
		return nil, err
	}
	switch l.kind {
	case "type", "cast", "transform", "domain constraint", "large object":
		err = exactly("name", names, 1)
		if err == nil && nulls[0] && l.kind == "large object" {
			err = invalidAddress("large object OID may not be null")
		}
	default:
		if len(names) == 0 {
			err = atLeast(names, 1)
		}
	}
	if err != nil {
		return nil, err
	}
	if l.name, err = list(args[1], noNulls); err != nil {
		return nil, err
	}
	if l.args, err = list(args[2], noNulls); err != nil {
		return nil, err
	}
	switch l.kind {
	case "publication namespace", "user mapping":
		if err = exactly("name", l.name, 1); err == nil {
			err = exactly("argument", l.args, 1)
		}
	case "domain constraint", "cast", "publication relation", "default acl", "transform":
		err = exactly("argument", l.args, 1)
	case "operator family", "operator class":
		err = atLeast(l.name, 2)
	case "operator of access method", "function of access method":
		if err = atLeast(l.name, 3); err == nil {
			err = exactly("argument", l.args, 2)
		}
	case "operator":
		err = exactly("argument", l.args, 2)
	case "access method", "database", "event trigger", "extension", "foreign-data wrapper", "server", "language", "parameter ACL", "publication", "role", "schema",
		"subscription", "tablespace":
		err = exactly("name", l.name, 1)
	}
	if err != nil {
		return nil, err
	}
	addr, err := l.find()
	if err != nil {
		return nil, err
	}
	return []Row{{NewIntDatum(int64(addr.Class)), NewIntDatum(int64(addr.OID)), NewIntDatum(int64(addr.sub))}}, nil
}

// number is the first column of the first row, or 0.
func (l *objectAddressLookup) number(format string, args ...any) (uint32, error) {
	rows, err := internalCatalogQuery(l.ctx, fmt.Sprintf(format, args...))
	if ee, ok := planErrorAsExec(err).(*ExecError); ok {
		e := *ee
		e.Pos, e.AtStart = 0, false // of the query here
		return 0, &e
	}
	if err != nil || len(rows) == 0 || rows[0][0].IsNull() {
		return 0, err
	}
	return uint32(rows[0][0].Int), nil
}

func (l *objectAddressLookup) relation(names []string) (uint32, error) {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = `"` + strings.ReplaceAll(n, `"`, `""`) + `"`
	}
	if len(names) > 3 {
		return 0, &ExecError{Code: "42601", Message: "improper relation name (too many dotted names): " + strings.Join(names, ".")}
	}
	if len(names) == 3 && names[0] == l.ctx.CurrentDatabase {
		quoted = quoted[1:]
	}
	if im, ok := underlyingInMemory(l.ctx.Catalog); ok && len(quoted) == 2 {
		if s := names[len(names)-2]; s != "pg_temp" && im.SchemaOID(s, catalog.NamespaceDBOid(l.ctx.CurrentDatabaseOid)) == 0 {
			return 0, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", s)}
		}
	}
	return l.number("SELECT %s::pg_catalog.regclass::pg_catalog.oid", quoteLiteral(strings.Join(quoted, ".")))
}

func (l *objectAddressLookup) typeOID(name string) (uint32, error) {
	return l.number("SELECT %s::pg_catalog.regtype::pg_catalog.oid", quoteLiteral(name))
}

// deconstruct is DeconstructQualifiedName.
func (l *objectAddressLookup) deconstruct(names []string) (parser.ObjectName, error) {
	switch {
	case len(names) > 3:
		return parser.ObjectName{}, &ExecError{Code: "42601", Message: "improper qualified name (too many dotted names): " + strings.Join(names, ".")}
	case len(names) == 3 && names[0] != l.ctx.CurrentDatabase:
		return parser.ObjectName{}, &ExecError{Code: "0A000", Message: "cross-database references are not implemented: " + strings.Join(names, ".")}
	case len(names) == 3:
		names = names[1:]
	}
	if len(names) == 2 {
		return parser.ObjectName{Schema: names[0], Name: names[1]}, nil
	}
	return parser.ObjectName{Name: names[0]}, nil
}

// qualified finds a row of the class by the name that the search path may complete.
func (l *objectAddressLookup) qualified(c *objectClass, names []string, method uint32) (uint32, error) {
	n, err := l.deconstruct(names)
	if err != nil {
		return 0, err
	}
	im, _ := underlyingInMemory(l.ctx.Catalog)
	schemas := textSearchPath(l.ctx)
	if n.Schema != "" {
		if im != nil && im.SchemaOID(n.Schema, catalog.NamespaceDBOid(l.ctx.CurrentDatabaseOid)) == 0 {
			return 0, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", n.Schema)}
		}
		schemas = []string{n.Schema}
	}
	where, missing := "", ""
	switch c.kind {
	case "operator class":
		where = fmt.Sprintf(" AND c.opcmethod = %d", method)
	case "operator family":
		where = fmt.Sprintf(" AND c.opfmethod = %d", method)
	case "collation":
		where = " AND c.collencoding IN (-1, (SELECT d.encoding FROM pg_catalog.pg_database d WHERE d.datname = pg_catalog.current_database())) ORDER BY c.collencoding DESC"
	}
	for _, s := range schemas {
		oid, err := l.number("SELECT c.oid FROM pg_catalog.%s c JOIN pg_catalog.pg_namespace n ON n.oid = %s WHERE %s = %s AND n.nspname = %s%s",
			c.table, c.schema, c.name, quoteLiteral(n.Name), quoteLiteral(s), where)
		if err != nil || oid != 0 {
			return oid, err
		}
	}
	missing = fmt.Sprintf("%s \"%s\" does not exist", c.kind, strings.Join(names, "."))
	if method != 0 {
		am, _ := l.number("SELECT oid FROM pg_catalog.pg_am WHERE oid = %d", method)
		name, _ := catalog.AccessMethodNameByOID(am)
		missing += fmt.Sprintf(" for access method \"%s\"", name)
	}
	if c.kind == "collation" {
		missing = fmt.Sprintf("collation \"%s\" for encoding \"UTF8\" does not exist", strings.Join(names, "."))
	}
	return 0, &ExecError{Code: "42704", Message: missing}
}

// ofMethod is get_object_address_opcf.
func (l *objectAddressLookup) ofMethod(kind string, names []string) (addr subObject, err error) {
	c := classOfKind(kind)
	am, err := l.number("SELECT oid FROM pg_catalog.pg_am WHERE amname = %s", quoteLiteral(names[0]))
	if err == nil && am == 0 {
		err = undefinedObject("access method \"%s\" does not exist", names[0])
	}
	if err == nil {
		var index uint32
		index, err = l.number("SELECT oid FROM pg_catalog.pg_am WHERE oid = %d AND amtype = 'i'", am)
		if err == nil && index == 0 {
			err = &ExecError{Code: "55000", Message: fmt.Sprintf("access method \"%s\" is not of type INDEX", names[0])}
		}
	}
	if err != nil {
		return addr, err
	}
	addr.Class = c.oid
	addr.OID, err = l.qualified(c, names[1:], am)
	return addr, err
}

func classOfKind(kind string) *objectClass {
	for _, c := range objectClasses {
		if c.kind == kind {
			return c
		}
	}
	return nil
}

func (l *objectAddressLookup) find() (addr subObject, err error) {
	c := classOfKind(l.kind)
	if c != nil {
		addr.Class = c.oid
	}
	missing := func(code, format string, args ...any) {
		if err == nil && addr.OID == 0 {
			err = &ExecError{Code: code, Message: fmt.Sprintf(format, args...)}
		}
	}
	last := l.name[len(l.name)-1]
	owner := l.name[:len(l.name)-1]
	switch l.kind {
	case "table", "index", "sequence", "view", "materialized view", "foreign table":
		addr.Class = describeClassRelation
		if addr.OID, err = l.relation(l.name); err != nil {
			return addr, err
		}
		kinds := map[string]string{"table": "rp", "index": "iI", "sequence": "S", "view": "v", "materialized view": "m", "foreign table": "f"}[l.kind]
		fits, err := l.number("SELECT oid FROM pg_catalog.pg_class WHERE oid = %d AND strpos('%s', relkind::text) > 0", addr.OID, kinds)
		if err == nil && fits == 0 {
			article := "a"
			if l.kind == "index" {
				article = "an"
			}
			err = &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not %s %s", last, article, l.kind)}
		}
		return addr, err
	case "table column", "foreign table column", "default value":
		if len(owner) == 0 {
			return addr, &ExecError{Code: "42601", Message: "column name must be qualified"}
		}
		rel, err := l.relation(owner)
		if err != nil {
			return addr, err
		}
		att, err := l.number("SELECT attnum FROM pg_catalog.pg_attribute WHERE attrelid = %d AND attname = %s AND NOT attisdropped", rel, quoteLiteral(last))
		if err != nil {
			return addr, err
		}
		if l.kind != "default value" {
			if att == 0 {
				err = &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", last, strings.Join(owner, "."))}
			}
			addr.Class, addr.OID, addr.sub = describeClassRelation, rel, int32(att)
			return addr, err
		}
		addr.OID, err = l.number("SELECT oid FROM pg_catalog.pg_attrdef WHERE adrelid = %d AND adnum = %d", rel, int32(att))
		if err == nil && addr.OID == 0 {
			err = &ExecError{Code: "42703", Message: fmt.Sprintf("default value for column \"%s\" of relation \"%s\" does not exist", last, strings.Join(owner, "."))}
		}
		return addr, err
	case "rule", "trigger", "table constraint", "policy":
		if len(owner) == 0 {
			return addr, &ExecError{Code: "42601", Message: "must specify relation and object name"}
		}
		rel, err := l.relation(owner)
		if err != nil {
			return addr, err
		}
		q := map[string]string{"rule": "pg_rewrite WHERE ev_class = %d AND rulename = %s", "trigger": "pg_trigger WHERE tgrelid = %d AND tgname = %s",
			"table constraint": "pg_constraint WHERE conrelid = %d AND conname = %s", "policy": "pg_policy WHERE polrelid = %d AND polname = %s"}[l.kind]
		noun, _ := strings.CutPrefix(l.kind, "table ")
		if noun == "constraint" {
			addr.Class = pgConstraintRelOID
		}
		if addr.OID, err = l.number("SELECT oid FROM pg_catalog."+q, rel, quoteLiteral(last)); err == nil && addr.OID == 0 {
			owned := "table"
			if noun == "rule" {
				owned = "relation"
			}
			err = undefinedObject("%s \"%s\" for %s \"%s\" does not exist", noun, last, owned, owner[len(owner)-1])
		}
		return addr, err
	case "type":
		addr.OID, err = l.typeOID(last)
	case "domain constraint":
		addr.Class = pgConstraintRelOID
		var domain, isDomain uint32
		if domain, err = l.typeOID(last); err != nil {
			return addr, err
		}
		if isDomain, err = l.number("SELECT oid FROM pg_catalog.pg_type WHERE oid = %d AND typtype = 'd'", domain); err != nil {
			return addr, err
		} else if isDomain == 0 {
			return addr, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a domain", last)}
		}
		addr.OID, err = l.number("SELECT oid FROM pg_catalog.pg_constraint WHERE contypid = %d AND conname = %s", domain, quoteLiteral(l.args[0]))
		missing("42704", "constraint \"%s\" for domain %s does not exist", l.args[0],
			RegtypeName(l.ctx.Catalog, domain, func(schema string) bool { return !RegObjectSchemaVisible(l.ctx, schema) }))
	case "cast", "transform":
		var from, to uint32
		if from, err = l.typeOID(last); err != nil {
			return addr, err
		}
		if l.kind == "cast" {
			if to, err = l.typeOID(l.args[0]); err != nil {
				return addr, err
			}
			addr.OID, err = l.number("SELECT oid FROM pg_catalog.pg_cast WHERE castsource = %d AND casttarget = %d", from, to)
			missing("42704", "cast from type %s to type %s does not exist", formatTypeWithTypmod(l.ctx, from, -1), formatTypeWithTypmod(l.ctx, to, -1))
			return addr, err
		}
		if to, err = l.number("SELECT oid FROM pg_catalog.pg_language WHERE lanname = %s", quoteLiteral(l.args[0])); err != nil {
			return addr, err
		} else if to == 0 {
			return addr, undefinedObject("language \"%s\" does not exist", l.args[0])
		}
		addr.OID, err = l.number("SELECT oid FROM pg_catalog.pg_transform WHERE trftype = %d AND trflang = %d", from, to)
		missing("42704", "transform for type %s language \"%s\" does not exist", formatTypeWithTypmod(l.ctx, from, -1), l.args[0])
	case "aggregate", "function", "procedure":
		addr.Class = pgProcRelOID
		fargs := make([]parser.FunctionArg, len(l.args))
		for i, a := range l.args {
			if _, err := l.typeOID(a); err != nil {
				return addr, err
			}
			if fargs[i].Type, err = parser.ParseTypeName(a); err != nil {
				return addr, err
			}
		}
		n, err := l.deconstruct(l.name)
		if err != nil {
			return addr, err
		}
		addr.OID, err = functionCatalog(l.ctx).LookupFuncWithArgs(l.kind, n, fargs, false)
		return addr, parseFuncError(err)
	case "operator":
		var types [2]uint32
		for i, a := range l.args {
			if strings.EqualFold(a, "none") {
				continue
			}
			if types[i], err = l.typeOID(a); err != nil {
				return addr, err
			}
		}
		n, err := l.deconstruct(l.name)
		if err != nil {
			return addr, err
		}
		for _, o := range regoperCandidates(l.ctx, n.Schema, n.Name) {
			if o.left == types[0] && o.right == types[1] {
				addr.OID = o.oid
				return addr, nil
			}
		}
		return addr, &ExecError{Code: "42883", Message: "operator does not exist: " + operatorSignature(l.ctx, strings.Join(l.name, "."), types[0], types[1])}
	case "operator class", "operator family":
		return l.ofMethod(l.kind, l.name)
	case "operator of access method", "function of access method":
		family, err := l.ofMethod("operator family", owner)
		if err != nil {
			return addr, err
		}
		var types [2]uint32
		for i, a := range l.args {
			if types[i], err = l.typeOID(a); err != nil {
				return addr, err
			}
		}
		number, _ := strconv.Atoi(last)
		noun, _, _ := strings.Cut(l.kind, " ")
		q := "pg_amop WHERE amopfamily = %d AND amoplefttype = %d AND amoprighttype = %d AND amopstrategy = %d"
		if noun == "function" {
			q = "pg_amproc WHERE amprocfamily = %d AND amproclefttype = %d AND amprocrighttype = %d AND amprocnum = %d"
		}
		if addr.OID, err = l.number("SELECT oid FROM pg_catalog."+q, family.OID, types[0], types[1], number); err != nil || addr.OID != 0 {
			return addr, err
		}
		desc, _, err := classOfKind("operator family").describe(l.ctx, family.OID)
		if err == nil {
			err = undefinedObject("%s %d (%s, %s) of %s does not exist", noun, number, l.args[0], l.args[1], desc)
		}
		return addr, err
	case "large object":
		oid, err := l.number("SELECT %s::pg_catalog.oid", quoteLiteral(last))
		if err != nil {
			return addr, err
		}
		addr.OID = oid
		if _, _, found, err := loLookup(l.ctx, oid); err != nil || found {
			return addr, err
		}
		return addr, undefinedObject("large object %d does not exist", oid)
	case "user mapping":
		var user, server uint32
		if last != "public" {
			if user, err = l.number("SELECT oid FROM pg_catalog.pg_authid WHERE rolname = %s", quoteLiteral(last)); err != nil {
				return addr, err
			}
		}
		if last == "public" || user != 0 {
			if server, err = l.number("SELECT oid FROM pg_catalog.pg_foreign_server WHERE srvname = %s", quoteLiteral(l.args[0])); err != nil {
				return addr, err
			} else if server == 0 {
				return addr, undefinedObject("server \"%s\" does not exist", l.args[0])
			}
			addr.OID, err = l.number("SELECT oid FROM pg_catalog.pg_user_mapping WHERE umuser = %d AND umserver = %d", user, server)
		}
		missing("42704", "user mapping for user \"%s\" on server \"%s\" does not exist", last, l.args[0])
	case "publication namespace", "publication relation":
		var of uint32
		if l.kind == "publication relation" {
			of, err = l.relation(l.name)
		} else if of, err = l.number("SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = %s", quoteLiteral(last)); err == nil && of == 0 {
			err = &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", last)}
		}
		if err != nil {
			return addr, err
		}
		pub, err := l.number("SELECT oid FROM pg_catalog.pg_publication WHERE pubname = %s", quoteLiteral(l.args[0]))
		if err == nil && pub == 0 {
			err = undefinedObject("publication \"%s\" does not exist", l.args[0])
		}
		if err != nil {
			return addr, err
		}
		q, noun := "pg_publication_rel WHERE prrelid = %d AND prpubid = %d", "relation"
		if l.kind == "publication namespace" {
			q, noun = "pg_publication_namespace WHERE pnnspid = %d AND pnpubid = %d", "schema"
		}
		if addr.OID, err = l.number("SELECT oid FROM pg_catalog."+q, of, pub); err == nil && addr.OID == 0 {
			err = undefinedObject("publication %s \"%s\" in publication \"%s\" does not exist", noun, last, l.args[0])
		}
		return addr, err
	case "default acl":
		err = l.defaultACL(&addr)
	case "role", "database", "tablespace", "schema", "language", "foreign-data wrapper", "server", "event trigger", "parameter ACL", "access method", "publication",
		"subscription", "extension":
		column, code := cmp.Or(c.name, "c.parname"), "42704"
		switch l.kind {
		case "database":
			code = "3D000"
		case "schema":
			code = "3F000"
		}
		addr.OID, err = l.number("SELECT c.oid FROM pg_catalog.%s c WHERE %s = %s", c.table, column, quoteLiteral(last))
		missing(code, "%s \"%s\" does not exist", l.kind, last)
	default: // collation, conversion, statistics object and the kinds of the text search
		addr.OID, err = l.qualified(c, l.name, 0)
	}
	return addr, err
}

// defaultACL is get_object_address_defacl.
func (l *objectAddressLookup) defaultACL(addr *subObject) error {
	kinds := map[string]string{"r": "tables", "S": "sequences", "f": "functions", "T": "types", "n": "schemas", "L": "large objects"}
	first := l.args[0][:min(1, len(l.args[0]))]
	on, ok := kinds[first]
	if !ok {
		return &ExecError{Code: "22023", Message: fmt.Sprintf("unrecognized default ACL object type \"%s\"", first),
			Hint: `Valid object types are "r", "S", "f", "T", "n", "L".`}
	}
	schema := "0"
	if len(l.name) > 1 {
		schema = "(SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = " + quoteLiteral(l.name[1]) + ")"
	}
	var err error
	addr.OID, err = l.number("SELECT oid FROM pg_catalog.pg_default_acl WHERE defaclrole = (SELECT oid FROM pg_catalog.pg_authid WHERE rolname = %s) AND defaclnamespace = %s AND defaclobjtype = '%s'",
		quoteLiteral(l.name[0]), schema, first)
	switch {
	case err != nil || addr.OID != 0:
		return err
	case len(l.name) > 1:
		return undefinedObject("default ACL for user \"%s\" in schema \"%s\" on %s does not exist", l.name[0], l.name[1], on)
	}
	return undefinedObject("default ACL for user \"%s\" on %s does not exist", l.name[0], on)
}
