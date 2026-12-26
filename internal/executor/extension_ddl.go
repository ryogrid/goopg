package executor

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// CREATE EXTENSION and ALTER EXTENSION: extension.c.

func (d *foreignDDL) extension(name string) (catalog.Extension, error) {
	if e, ok := d.im.LookupExtension(name, d.ctx.CurrentDatabase); ok {
		return e, nil
	}
	return catalog.Extension{}, undefinedObject("extension \"%s\" does not exist", name)
}

func (d *foreignDDL) ownExtension(name string) (catalog.Extension, error) {
	e, err := d.extension(name)
	if err == nil && !d.owns(e.Owner) {
		err = insufficientPrivilege("", "must be owner of extension %s", name)
	}
	return e, err
}

func invalidParameter(format string, args ...any) error {
	return &ExecError{Code: "22023", Message: fmt.Sprintf(format, args...)}
}

func notInPrerequisiteState(format string, args ...any) error {
	return &ExecError{Code: "55000", Message: fmt.Sprintf(format, args...)}
}

func unsupported(format string, args ...any) error {
	return &ExecError{Code: "0A000", Message: fmt.Sprintf(format, args...)}
}

// execCreateExtension is CreateExtension.
func (o *ddlOp) execCreateExtension(s *parser.CreateExtensionStmt) error {
	if err := extension.CheckName(s.Name); err != nil {
		return extensionError(err)
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	if _, ok := d.im.LookupExtension(s.Name, o.ctx.CurrentDatabase); ok {
		if s.IfNotExists {
			o.ctx.AddNoticeFields("42710", fmt.Sprintf("extension \"%s\" already exists, skipping", s.Name), "", "")
			return nil
		}
		return duplicateObject("extension \"%s\" already exists", s.Name)
	}
	if o.ctx.CurrentExtension != 0 {
		return unsupported("nested CREATE EXTENSION is not supported")
	}
	if pos, repeated := s.Repeated(); repeated {
		return &ExecError{Code: "42601", Pos: pos, Message: "conflicting or redundant options"}
	}
	c := createExtension{ddlOp: o, d: d, cascade: s.Has("cascade")}
	if s.Has("schema") {
		c.schema = &s.Schema
	}
	var version *string
	if s.Has("version") {
		version = &s.Version
	}
	_, err = c.create(s.Name, version, nil)
	return err
}

// createExtension is one CREATE EXTENSION with what CASCADE passes on.
type createExtension struct {
	*ddlOp
	d       *foreignDDL
	schema  *string
	cascade bool
}

// create is CreateExtensionInternal.
func (c *createExtension) create(name string, wanted *string, parents []string) (catalog.Extension, error) {
	none := catalog.Extension{}
	control, err := findExtension(name)
	if err != nil {
		return none, err
	}
	version := control.DefaultVersion
	if wanted != nil {
		version = *wanted
	}
	if err := extension.CheckVersionName(version); err != nil {
		return none, extensionError(err)
	}
	start, updates, ok := control.InstallPath(version)
	if !ok {
		return none, invalidParameter("extension \"%s\" has no installation script nor update path for version \"%s\"", control.Name, version)
	}

	schema := ""
	if c.schema != nil {
		schema = *c.schema
		if err := c.requireSchema(schema, 0); err != nil {
			return none, err
		}
	}
	switch {
	case control.Schema != "":
		if c.schema != nil && schema != control.Schema && !c.cascade {
			return none, unsupported("extension \"%s\" must be installed in schema \"%s\"", control.Name, control.Schema)
		}
		schema = control.Schema
		if !c.ctx.Catalog.SchemaExists(schema, c.d.dbOid) {
			if err := c.runSQL("CREATE SCHEMA " + sqlkeywords.QuoteIdentifier(schema)); err != nil {
				return none, err
			}
		}
	case c.schema == nil:
		// fetch_search_path leaves out schemas without USAGE.
		for _, s := range searchPathSchemas(c.ctx) {
			if oid := c.d.im.SchemaOID(s, c.d.dbOid); oid != 0 &&
				aclAnyHeld(c.d.im, c.d.role, schemaACLObject(c.d.im, s, oid, c.d.dbOid), usagePriv) {
				schema = s
				break
			}
		}
		if schema == "" {
			return none, &ExecError{Code: "3F000", Message: "no schema has been selected to create in"}
		}
	}

	var requiredSchemas []string
	for _, req := range control.Requires {
		e, err := c.required(req, name, parents)
		if err != nil {
			return none, err
		}
		requiredSchemas = append(requiredSchemas, c.d.im.SchemaNameForOID(e.NamespaceOID))
	}

	e := catalog.Extension{Name: control.Name, Version: start, Owner: c.d.role, Relocatable: control.Relocatable,
		NamespaceOID: c.d.im.SchemaOID(schema, c.d.dbOid), Database: c.ctx.CurrentDatabase}
	if e.OID, err = c.d.im.CreateExtension(e); err != nil {
		return none, duplicateObject("%s", err.Error())
	}
	if err := storeExtensionRows(c.ctx, c.d.im, e); err != nil {
		return none, err
	}
	if control.Comment != "" {
		if err := setComment(c.ctx, pgExtensionRelOID, e.OID, 0, control.Comment); err != nil {
			return none, err
		}
	}
	if err := c.runExtensionScript(c.d, e.OID, control, "", start, requiredSchemas, schema); err != nil {
		return none, err
	}
	return e, c.applyExtensionUpdates(c.d, e, control, start, updates, c)
}

// required is get_required_extension.
func (c *createExtension) required(name, forExtension string, parents []string) (catalog.Extension, error) {
	if e, ok := c.d.im.LookupExtension(name, c.ctx.CurrentDatabase); ok {
		return e, nil
	}
	if !c.cascade {
		return catalog.Extension{}, &ExecError{Code: "42704", Message: fmt.Sprintf("required extension \"%s\" is not installed", name),
			Hint: "Use CREATE EXTENSION ... CASCADE to install required extensions too."}
	}
	if err := extension.CheckName(name); err != nil {
		return catalog.Extension{}, extensionError(err)
	}
	if slices.Contains(parents, name) {
		return catalog.Extension{}, &ExecError{Code: "42P19",
			Message: fmt.Sprintf("cyclic dependency detected between extensions \"%s\" and \"%s\"", name, forExtension)}
	}
	c.ctx.AddNotice(fmt.Sprintf("installing required extension \"%s\"", name))
	return c.create(name, nil, append(slices.Clone(parents), forExtension))
}

// execAlterExtension is ExecAlterExtensionStmt: ALTER EXTENSION ... UPDATE.
func (o *ddlOp) execAlterExtension(s *parser.AlterExtensionStmt) error {
	if o.ctx.CurrentExtension != 0 {
		return unsupported("nested ALTER EXTENSION is not supported")
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	e, err := d.ownExtension(s.Name)
	if err != nil {
		return err
	}
	control, err := findExtension(s.Name)
	if err != nil {
		return err
	}
	version := control.DefaultVersion
	if s.Options.Has("version") {
		version = s.Options.Version
	}
	if pos, repeated := s.Options.Repeated(); repeated {
		return &ExecError{Code: "42601", Pos: pos, Message: "conflicting or redundant options"}
	}
	if err := extension.CheckVersionName(version); err != nil {
		return extensionError(err)
	}
	if e.Version == version {
		o.ctx.AddNotice(fmt.Sprintf("version \"%s\" of extension \"%s\" is already installed", version, s.Name))
		return nil
	}
	updates := control.UpdatePath(e.Version, version)
	if updates == nil {
		return invalidParameter("extension \"%s\" has no update path from version \"%s\" to version \"%s\"", control.Name, e.Version, version)
	}
	return o.applyExtensionUpdates(d, e, control, e.Version, updates, nil)
}

// applyExtensionUpdates is ApplyExtensionUpdates. creating is the CREATE
// EXTENSION the updates belong to, if any.
func (o *ddlOp) applyExtensionUpdates(d *foreignDDL, e catalog.Extension, control *extension.Extension, from string, updates []string, creating *createExtension) error {
	for _, version := range updates {
		row, ok := d.im.UpdateExtension(e.OID, o.ctx.CurrentDatabase, func(e *catalog.Extension) {
			e.Relocatable, e.Version = control.Relocatable, version
		})
		if !ok {
			return concurrentUpdate()
		}
		var requiredSchemas []string
		for _, name := range control.Requires {
			c := creating
			if c == nil {
				c = &createExtension{ddlOp: o, d: d}
			}
			req, err := c.required(name, control.Name, nil)
			if err != nil {
				var ee *ExecError
				if creating == nil && errors.As(err, &ee) {
					ee.Hint = ""
				}
				return err
			}
			requiredSchemas = append(requiredSchemas, d.im.SchemaNameForOID(req.NamespaceOID))
		}
		if err := storeExtensionRows(o.ctx, d.im, row); err != nil {
			return err
		}
		schema := d.im.SchemaNameForOID(row.NamespaceOID)
		if err := o.runExtensionScript(d, e.OID, control, from, version, requiredSchemas, schema); err != nil {
			return err
		}
		from = version
	}
	return nil
}

var psqlEcho = regexp.MustCompile(`(?m)^\\echo.*$`)

// runExtensionScript is execute_extension_script.
func (o *ddlOp) runExtensionScript(d *foreignDDL, oid uint32, control *extension.Extension, from, version string, requiredSchemas []string, schema string) error {
	caller := o.ctx.EffectiveUserName()
	if control.Superuser && !d.superuser() {
		if !control.Trusted || !databasePrivHeld(d.im, d.role, o.ctx.CurrentDatabase, []privWant{{letter: 'C'}}) {
			verb := "create"
			if from != "" {
				verb = "update"
			}
			hint := "Must be superuser to " + verb + " this extension."
			if control.Trusted {
				hint = "Must have CREATE privilege on current database to " + verb + " this extension."
			}
			return insufficientPrivilege(hint, "permission denied to %s extension \"%s\"", verb, control.Name)
		}
		defer enterSecurityDefiner(&catalog.Routine{SecurityDefiner: true, Owner: catalog.BootstrapSuperuserOID}, o.ctx)()
	}

	quote := sqlkeywords.QuoteIdentifier
	path := quote(schema)
	for _, s := range requiredSchemas {
		if s != "pg_catalog" {
			path += ", " + quote(s)
		}
	}
	settings := []string{"check_function_bodies=off", "search_path=" + path + ", pg_temp"}
	if level, _ := o.ctx.GetSetting("client_min_messages"); level != "error" {
		settings = append(settings, "client_min_messages=warning")
	}
	if o.ctx.PushFunctionConfig != nil {
		pop, err := o.ctx.PushFunctionConfig(settings)
		if err != nil {
			return execErrorFromGUCError(0, err)
		}
		defer pop()
	}
	// Notices kept until the end of the statement would be sent with the
	// caller's client_min_messages.
	notices, detailed := len(o.ctx.Notices), len(o.ctx.NoticesWithDetail)
	defer func() {
		o.ctx.Notices, o.ctx.NoticesWithDetail = o.ctx.Notices[:notices], o.ctx.NoticesWithDetail[:detailed]
	}()

	o.ctx.CurrentExtension = oid
	defer func() { o.ctx.CurrentExtension = 0 }()

	sql := psqlEcho.ReplaceAllString(control.Script(from, version), "")
	const special = "\"$'\\"
	if strings.Contains(sql, "@extowner@") {
		if strings.ContainsAny(caller, special) {
			return &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid character in extension owner: must not contain any of \"%s\"", special)}
		}
		sql = strings.ReplaceAll(sql, "@extowner@", quote(caller))
	}
	substitute := func(token, name, extName string) error {
		if !strings.Contains(sql, token) {
			return nil
		}
		if strings.ContainsAny(name, special) {
			return &ExecError{Code: "22P02",
				Message: fmt.Sprintf("invalid character in extension \"%s\" schema: must not contain any of \"%s\"", extName, special)}
		}
		sql = strings.ReplaceAll(sql, token, quote(name))
		return nil
	}
	if !control.Relocatable {
		if err := substitute("@extschema@", schema, control.Name); err != nil {
			return err
		}
	}
	for i, req := range control.Requires {
		if err := substitute("@extschema:"+req+"@", requiredSchemas[i], req); err != nil {
			return err
		}
	}
	if control.ModulePathname != "" {
		sql = strings.ReplaceAll(sql, "MODULE_PATHNAME", control.ModulePathname)
	}
	return o.runScript(sql, control.ScriptFile(from, version))
}

// runScript is execute_sql_string.
func (o *ddlOp) runScript(sql, file string) error {
	texts, err := parser.SplitScript(sql)
	if err != nil {
		return scriptError(err, "", file, 0)
	}
	for _, t := range texts {
		if err := o.runSQL(t.SQL); err != nil {
			return scriptError(err, t.SQL, file, 1+strings.Count(sql[:t.Pos], "\n"))
		}
	}
	return nil
}

// scriptError is script_error_callback. PostgreSQL reports an error with a
// position as an internal query; goopg shows the statement as context instead.
func scriptError(err error, stmt, file string, line int) error {
	out := *scriptExecError(err)
	out.Pos = 0
	lines := []string{fmt.Sprintf("extension script file \"%s\"", file)}
	if line > 0 {
		lines = []string{fmt.Sprintf("SQL statement \"%s\"", stmt), fmt.Sprintf("%s, near line %d", lines[0], line)}
	}
	if out.Context != "" {
		lines = append([]string{out.Context}, lines...)
	}
	out.Context = strings.Join(lines, "\n")
	return &out
}

// scriptExecError is an error of parsing, planning or executing a statement.
func scriptExecError(err error) *ExecError {
	var ee *ExecError
	var se *parser.SyntaxError
	switch {
	case errors.As(planErrorAsExec(err), &ee):
	case errors.As(err, &se):
		ee = &ExecError{Code: cmp.Or(se.Code, "42601"), Message: se.Message, Hint: se.Hint, Pos: se.Pos}
		if !se.Raw {
			ee.Message = fmt.Sprintf("syntax error at or near \"%s\"", se.Message)
		}
	default:
		ee = &ExecError{Code: "XX000", Message: err.Error()}
	}
	return ee
}

// runSQL executes one statement and discards its result.
func (o *ddlOp) runSQL(sql string) error {
	stmts, err := parser.Parse(sql)
	if err != nil {
		return err
	}
	for _, stmt := range stmts {
		if err := o.runStmt(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (o *ddlOp) runStmt(stmt parser.Stmt) error {
	plan, err := planNested(o.ctx, stmt)
	if err != nil {
		return err
	}
	if _, ok := plan.(*optimizer.Transaction); ok {
		return unsupported("transaction control statements are not allowed within an extension script")
	}
	op, err := buildStatementScoped(plan)
	if err != nil {
		return err
	}
	err = op.Open(o.ctx)
	for err == nil {
		_, err = op.Next()
	}
	op.Close()
	if err != EOF {
		return err
	}
	return nil
}

// checkReplacedMember is recordDependencyOnCurrentExtension's test of an object
// that CREATE OR REPLACE in an extension script finds.
func checkReplacedMember(ctx *Context, im *catalog.InMemory, obj catalog.ObjectAddress, desc string) error {
	ext := im.ExtensionOf(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), obj)
	if ctx.CurrentExtension == 0 || ext == ctx.CurrentExtension {
		return nil
	}
	if ext != 0 {
		return notInPrerequisiteState("%s is already a member of extension \"%s\"", desc, extensionName(ctx, im, ext))
	}
	return &ExecError{Code: "55000",
		Message: fmt.Sprintf("%s is not a member of extension \"%s\"", desc, extensionName(ctx, im, ctx.CurrentExtension)),
		Detail:  "An extension is not allowed to replace an object that it does not own."}
}

// checkExistingMember is checkMembershipInCurrentExtension.
func checkExistingMember(ctx *Context, im *catalog.InMemory, m *memberObject) error {
	ext := ctx.CurrentExtension
	if ext == 0 || im.ExtensionOf(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), m.addr) == ext {
		return nil
	}
	return &ExecError{Code: "55000",
		Message: fmt.Sprintf("%s is not a member of extension \"%s\"", m.desc, extensionName(ctx, im, ext)),
		Detail:  "An extension may only use CREATE ... IF NOT EXISTS to skip object creation if the conflicting object is one that it already owns."}
}

// recordCurrentExtension is recordDependencyOnCurrentExtension for a new
// object: what an extension script creates becomes a member.
func recordCurrentExtension(ctx *Context, class, oid uint32) error {
	if ctx.CurrentExtension == 0 {
		return nil
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	return addExtensionMember(ctx, im, catalog.ObjectAddress{Class: class, OID: oid}, ctx.CurrentExtension)
}

// recordNewMember is recordCurrentExtension for an object that may be a member already: an
// operator that was named before it was made.
func recordNewMember(ctx *Context, im *catalog.InMemory, class, oid uint32) error {
	if ctx.CurrentExtension == 0 || im.ExtensionOf(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), catalog.ObjectAddress{Class: class, OID: oid}) != 0 {
		return nil
	}
	return recordCurrentExtension(ctx, class, oid)
}

// recordRoutineMembership makes r a member unless it replaced one.
func (o *ddlOp) recordRoutineMembership(r, replaced *catalog.Routine) error {
	if o.ctx.CurrentExtension == 0 {
		return nil
	}
	if replaced == nil {
		return recordCurrentExtension(o.ctx, pgProcRelOID, r.OID)
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	m := d.routineMember(r)
	return checkReplacedMember(o.ctx, d.im, m.addr, m.desc)
}

// createMemberType makes the type a member of the extension whose script created it;
// err is what creating it returned.
func (o *ddlOp) createMemberType(name string, err error) error {
	if err != nil || o.ctx.CurrentExtension == 0 {
		return err
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	m := d.namedType(name)
	if m == nil {
		return nil
	}
	for _, a := range append([]catalog.ObjectAddress{m.addr}, m.types...) {
		if d.im.ExtensionOf(d.dbOid, a) == o.ctx.CurrentExtension {
			continue // was a shell
		}
		if err := addExtensionMember(o.ctx, d.im, a, o.ctx.CurrentExtension); err != nil {
			return err
		}
	}
	return nil
}

func addExtensionMember(ctx *Context, im *catalog.InMemory, obj catalog.ObjectAddress, ext uint32) error {
	im.SetExtensionMember(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), obj, ext)
	return writeDependRow(ctx, obj, catalog.ObjectAddress{Class: pgExtensionRelOID, OID: ext}, "e")
}

func removeExtensionMember(ctx *Context, im *catalog.InMemory, obj catalog.ObjectAddress) error {
	im.SetExtensionMember(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), obj, 0)
	return deleteDependRows(ctx, obj, true)
}

func extensionName(ctx *Context, im *catalog.InMemory, oid uint32) string {
	e, _ := im.ExtensionByOID(oid, ctx.CurrentDatabase)
	return e.Name
}

// execAlterExtensionSchema is AlterExtensionNamespace.
func (o *ddlOp) execAlterExtensionSchema(s *parser.AlterExtensionSchemaStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	e, err := d.extension(s.Name)
	if err != nil {
		return err
	}
	if err := o.lookupCreationNamespace(d, s.Schema); err != nil {
		return err
	}
	if !d.owns(e.Owner) {
		return insufficientPrivilege("", "must be owner of extension %s", s.Name)
	}
	nsOID := d.im.SchemaOID(s.Schema, d.dbOid)
	if d.im.ExtensionOf(d.dbOid, catalog.ObjectAddress{Class: describeClassNamespace, OID: nsOID}) == e.OID {
		return notInPrerequisiteState("cannot move extension \"%s\" into schema \"%s\" because the extension contains the schema", s.Name, s.Schema)
	}
	if nsOID == e.NamespaceOID {
		return nil
	}
	if !e.Relocatable {
		return unsupported("extension \"%s\" does not support SET SCHEMA", e.Name)
	}
	for _, dep := range d.dependentExtensions(e) {
		if x, ok := extension.Find(dep.Name); ok && slices.Contains(x.NoRelocate, e.Name) {
			return &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot SET SCHEMA of extension \"%s\" because other extensions prevent it", e.Name),
				Detail: fmt.Sprintf("Extension \"%s\" requests no relocation of extension \"%s\".", dep.Name, e.Name)}
		}
	}
	oldSchema := d.im.SchemaNameForOID(e.NamespaceOID)
	for _, obj := range d.im.ExtensionMembers(d.dbOid, e.OID) {
		m := d.memberByAddress(obj)
		if m == nil || m.schema == "" {
			continue // gone, or not in a schema
		}
		if m.schema == s.Schema && obj.Class == pgTypeRelOID {
			continue // moved with its array type
		}
		if m.schema != oldSchema {
			return &ExecError{Code: "0A000", Message: fmt.Sprintf("extension \"%s\" does not support SET SCHEMA", e.Name),
				Detail: fmt.Sprintf("%s is not in the extension's schema \"%s\"", m.desc, oldSchema)}
		}
		if err := o.moveMember(d, m, s.Schema); err != nil {
			return err
		}
	}
	row, ok := d.im.UpdateExtension(e.OID, o.ctx.CurrentDatabase, func(e *catalog.Extension) { e.NamespaceOID = nsOID })
	if !ok {
		return concurrentUpdate()
	}
	return storeExtensionRows(o.ctx, d.im, row)
}

// lookupCreationNamespace is LookupCreationNamespace.
func (o *ddlOp) lookupCreationNamespace(d *foreignDDL, schema string) error {
	if err := o.requireSchema(schema, 0); err != nil {
		return err
	}
	if !isTempSchemaName(schema) && !aclAnyHeld(d.im, d.role,
		schemaACLObject(d.im, schema, d.im.SchemaOID(schema, d.dbOid), d.dbOid), []privWant{{'C', false}}) {
		return insufficientPrivilege("", "permission denied for schema %s", schema)
	}
	return nil
}

// dependentExtensions lists the installed extensions that require e.
func (d *foreignDDL) dependentExtensions(e catalog.Extension) []catalog.Extension {
	var out []catalog.Extension
	for _, dep := range d.im.ListExtensions(d.ctx.CurrentDatabase) {
		if x, ok := extension.Find(dep.Name); ok && slices.Contains(x.Requires, e.Name) {
			out = append(out, dep)
		}
	}
	return out
}

// execAlterExtensionContents is ExecAlterExtensionContentsStmt: ALTER
// EXTENSION ... ADD / DROP.
func (o *ddlOp) execAlterExtensionContents(s *parser.AlterExtensionContentsStmt) error {
	kind := dropKind(s.Member)
	switch kind {
	case "database", "extension", "index", "publication", "role", "statistics", "subscription", "tablespace":
		return &ExecError{Code: "42P17", Message: "cannot add an object of this type to an extension"}
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	e, err := d.ownExtension(s.Name)
	if err != nil {
		return err
	}
	members, known, err := o.namedMembers(d, s.Member, true)
	if err != nil {
		return err
	}
	if !known {
		return unsupported("ALTER EXTENSION does not support objects of type %s", kind)
	}
	for _, m := range members {
		if !d.owns(m.owner) {
			return insufficientPrivilege("", "must be owner of %s %s", m.kind, m.name)
		}
		for _, obj := range append([]catalog.ObjectAddress{m.addr}, m.types...) {
			desc := m.desc
			if obj != m.addr {
				desc = "type " + RegtypeName(o.ctx.Catalog, obj.OID, func(schema string) bool { return !RegObjectSchemaVisible(o.ctx, schema) })
			}
			old := d.im.ExtensionOf(d.dbOid, obj)
			switch {
			case s.Add && old != 0:
				return notInPrerequisiteState("%s is already a member of extension \"%s\"", desc, extensionName(o.ctx, d.im, old))
			case s.Add && obj.Class == describeClassNamespace && obj.OID == e.NamespaceOID:
				return notInPrerequisiteState("cannot add schema \"%s\" to extension \"%s\" because the schema contains the extension", m.name, s.Name)
			case s.Add:
				err = addExtensionMember(o.ctx, d.im, obj, e.OID)
			case old != e.OID:
				return notInPrerequisiteState("%s is not a member of extension \"%s\"", desc, s.Name)
			default:
				err = removeExtensionMember(o.ctx, d.im, obj)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}
