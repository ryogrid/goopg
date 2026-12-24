package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// CREATE / ALTER of foreign-data wrappers, foreign servers and user mappings,
// DROP USER MAPPING and IMPORT FOREIGN SCHEMA: foreigncmds.c. The order of the
// checks is PostgreSQL's, since it decides which error a statement gets.

// foreignDDL is the state every one of these statements needs.
type foreignDDL struct {
	ctx   *Context
	im    *catalog.InMemory
	dbOid uint32 // namespace oid of the current database
	role  uint32 // GetUserId()
}

func (o *ddlOp) foreignDDL() (*foreignDDL, error) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil, &ExecError{Code: "0A000", Message: "foreign data is not supported on this catalog"}
	}
	return &foreignDDL{ctx: o.ctx, im: im, dbOid: catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid), role: o.currentDDLOwnerOID()}, nil
}

func (o *ddlOp) execForeignDDL(stmt parser.Stmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	switch s := stmt.(type) {
	case *parser.CreateFdwStmt:
		return d.createFdw(s)
	case *parser.AlterFdwStmt:
		switch {
		case s.RenameTo != "":
			return d.renameFdw(s.Name, s.RenameTo)
		case s.OwnerTo != nil:
			return d.alterFdwOwner(s.Name, *s.OwnerTo)
		}
		return d.alterFdw(s)
	case *parser.CreateForeignServerStmt:
		return d.createServer(s)
	case *parser.AlterForeignServerStmt:
		switch {
		case s.RenameTo != "":
			return d.renameServer(s.Name, s.RenameTo)
		case s.OwnerTo != nil:
			return d.alterServerOwner(s.Name, *s.OwnerTo)
		}
		return d.alterServer(s)
	case *parser.CreateUserMappingStmt:
		return d.createUserMapping(s)
	case *parser.AlterUserMappingStmt:
		return d.alterUserMapping(s)
	case *parser.DropUserMappingStmt:
		return d.dropUserMapping(s)
	case *parser.ImportForeignSchemaStmt:
		return d.importSchema(o, s)
	}
	return &ExecError{Code: "XX000", Message: fmt.Sprintf("unexpected foreign data statement %T", stmt)}
}

func undefinedObject(format string, args ...any) error {
	return &ExecError{Code: "42704", Message: fmt.Sprintf(format, args...)}
}

func duplicateObject(format string, args ...any) error {
	return &ExecError{Code: "42710", Message: fmt.Sprintf(format, args...)}
}

func insufficientPrivilege(hint, format string, args ...any) error {
	return &ExecError{Code: "42501", Message: fmt.Sprintf(format, args...), Hint: hint}
}

func (d *foreignDDL) superuser() bool { return d.im.IsSuperuser(d.role) }

func (d *foreignDDL) warn(msg string) { d.ctx.AddWarningWithHint("01000", msg, "") }

// owns is object_ownercheck for an object owned by owner.
func (d *foreignDDL) owns(owner uint32) bool {
	return d.im.HasPrivsOfRole(d.role, aclOwnerOrBootstrap(owner))
}

// roleOID is get_rolespec_oid; PUBLIC is 0, for user mappings only.
func (d *foreignDDL) roleOID(spec parser.RoleSpec) (uint32, error) {
	switch spec.Kind {
	case parser.RoleSpecCurrentRole, parser.RoleSpecCurrentUser:
		return d.role, nil
	case parser.RoleSpecSessionUser:
		spec.Name = d.ctx.SessionUserName()
	case parser.RoleSpecPublic:
		return 0, undefinedObject("role \"%s\" does not exist", "public")
	}
	oid, ok := d.im.RoleOID(spec.Name)
	if !ok {
		return 0, undefinedObject("role \"%s\" does not exist", spec.Name)
	}
	return oid, nil
}

func (d *foreignDDL) mappingUser(spec parser.RoleSpec) (uint32, error) {
	if spec.Kind == parser.RoleSpecPublic {
		return 0, nil
	}
	return d.roleOID(spec)
}

func (d *foreignDDL) wrapper(name string) (*catalog.ForeignDataWrapper, error) {
	if f, ok := d.im.LookupForeignDataWrapper(name, d.dbOid); ok {
		return f, nil
	}
	return nil, undefinedObject("foreign-data wrapper \"%s\" does not exist", name)
}

func (d *foreignDDL) server(name string) (*catalog.ForeignServer, error) {
	if s, ok := d.im.LookupForeignServer(name, d.dbOid); ok {
		return s, nil
	}
	return nil, undefinedObject("server \"%s\" does not exist", name)
}

// serverWrapper is GetForeignDataWrapper(server->fdwid).
func serverWrapper(im *catalog.InMemory, srv *catalog.ForeignServer) (*catalog.ForeignDataWrapper, error) {
	if f, ok := im.LookupForeignDataWrapper(srv.FdwName, srv.DBOid); ok {
		return f, nil
	}
	return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for foreign-data wrapper \"%s\"", srv.FdwName)}
}

var usagePriv = []privWant{{'U', false}}

// checkFdwUsage and checkServerUsage are object_aclcheck(..., ACL_USAGE) with
// aclcheck_error.
func (d *foreignDDL) checkFdwUsage(role uint32, f *catalog.ForeignDataWrapper) error {
	if aclAnyHeld(d.im, role, fdwACLObject(d.im, f), usagePriv) {
		return nil
	}
	return insufficientPrivilege("", "permission denied for foreign-data wrapper %s", f.Name)
}

func (d *foreignDDL) checkServerUsage(role uint32, s *catalog.ForeignServer) error {
	if aclAnyHeld(d.im, role, foreignServerACLObject(d.im, s), usagePriv) {
		return nil
	}
	return insufficientPrivilege("", "permission denied for foreign server %s", s.Name)
}

// transformGenericOptions merges an OPTIONS clause into old and has the
// wrapper's validator check the result.
func transformGenericOptions(ctx *Context, catalogOID uint32, old []string, changes []parser.FDWOptionChange, validatorOID uint32) ([]string, error) {
	merged := slices.Clone(old)
	for _, c := range changes {
		i := slices.IndexFunc(merged, func(o string) bool {
			name, _, _ := strings.Cut(o, "=")
			return name == c.Name
		})
		if i < 0 && (c.Verb == parser.FDWOptionDrop || c.Verb == parser.FDWOptionSet) {
			return nil, undefinedObject("option \"%s\" not found", c.Name)
		}
		switch {
		case c.Verb == parser.FDWOptionDrop:
			merged = slices.Delete(merged, i, i+1)
			continue
		case c.Verb == parser.FDWOptionAdd && i >= 0:
			return nil, duplicateObject("option \"%s\" provided more than once", c.Name)
		case strings.Contains(c.Name, "="):
			// "a=b=c" would be ambiguous in the catalog.
			return nil, &ExecError{Code: "22023", Message: fmt.Sprintf("invalid option name \"%s\": must not contain \"=\"", c.Name)}
		case i >= 0:
			merged[i] = c.Name + "=" + c.Value
			continue
		}
		merged = append(merged, c.Name+"="+c.Value)
	}
	if len(merged) == 0 {
		merged = nil
	}
	if err := callFDWValidator(ctx, validatorOID, merged, catalogOID); err != nil {
		return nil, err
	}
	return merged, nil
}

// newOptions is the stored form of a CREATE statement's OPTIONS clause, which
// transformGenericOptions has accepted.
func newOptions(changes []parser.FDWOptionChange) []string {
	var out []string
	for _, c := range changes {
		out = append(out, c.Name+"="+c.Value)
	}
	return out
}

// fdwFuncs is what parse_func_options returns.
type fdwFuncs struct {
	handlerGiven, validatorGiven bool
	handler, validator           uint32
}

func (d *foreignDDL) parseFuncOptions(opts []parser.FDWFuncOption) (fdwFuncs, error) {
	var f fdwFuncs
	var err error
	for _, o := range opts {
		given, oid, lookup := &f.handlerGiven, &f.handler, lookupFDWHandler
		if o.Name == "validator" {
			given, oid, lookup = &f.validatorGiven, &f.validator, lookupFDWValidator
		}
		if *given {
			return f, &ExecError{Code: "42601", Pos: o.Pos, Message: "conflicting or redundant options"}
		}
		*given = true
		if o.Func == nil {
			continue
		}
		if *oid, err = lookup(d.ctx, *o.Func); err != nil {
			return f, err
		}
	}
	return f, nil
}

// lookupFuncName is LookupFuncName: the user function of that name and exactly
// these argument types, in the first schema of the search path that has one.
func lookupFuncName(ctx *Context, name parser.ObjectName, argTypes ...string) *catalog.Routine {
	rs := routineRegistry(ctx)
	if rs == nil {
		return nil
	}
	schemas := []string{name.Schema}
	if name.Schema == "" {
		schemas = searchPathSchemas(ctx)
	}
	candidates := rs.LookupByName(name)
	for _, schema := range schemas {
		for _, r := range candidates {
			in, _ := routineInputParams(r)
			if r.Name == name.Name && r.Schema == schema && slices.EqualFunc(in, argTypes, func(t catalog.Type, want string) bool {
				got := strings.ToLower(t.Name)
				if t.IsArray && !strings.HasSuffix(got, "[]") {
					got += "[]"
				}
				return got == want
			}) {
				return r
			}
		}
	}
	return nil
}

// lookupFDWHandler is lookup_fdw_handler_func.
func lookupFDWHandler(ctx *Context, name parser.ObjectName) (uint32, error) {
	r := lookupFuncName(ctx, name)
	if r == nil {
		return 0, &ExecError{Code: "42883", Message: fmt.Sprintf("function %s() does not exist", name.String())}
	}
	if !strings.EqualFold(r.ReturnType.Name, "fdw_handler") {
		return 0, &ExecError{Code: "42809", Message: fmt.Sprintf("function %s must return type fdw_handler", name.String())}
	}
	return r.OID, nil
}

// lookupFDWValidator is lookup_fdw_validator_func. The return type is not
// checked, since the value is ignored.
func lookupFDWValidator(ctx *Context, name parser.ObjectName) (uint32, error) {
	// pg_catalog comes first in the search path.
	if oid, ok := builtinFDWValidatorOID(name); ok {
		return oid, nil
	}
	if r := lookupFuncName(ctx, name, "text[]", "oid"); r != nil {
		return r.OID, nil
	}
	return 0, &ExecError{Code: "42883", Message: fmt.Sprintf("function %s(text[], oid) does not exist", name.String())}
}

func (d *foreignDDL) createFdw(s *parser.CreateFdwStmt) error {
	if !d.superuser() {
		return insufficientPrivilege("Must be superuser to create a foreign-data wrapper.",
			"permission denied to create foreign-data wrapper \"%s\"", s.Name)
	}
	exists := duplicateObject("foreign-data wrapper \"%s\" already exists", s.Name)
	if _, ok := d.im.LookupForeignDataWrapper(s.Name, d.dbOid); ok {
		return exists
	}
	funcs, err := d.parseFuncOptions(s.FuncOptions)
	if err != nil {
		return err
	}
	opts, err := transformGenericOptions(d.ctx, fdwOptionsCatalogWrapper, nil, s.Options, funcs.validator)
	if err != nil {
		return err
	}
	f, added := d.im.AddForeignDataWrapper(catalog.ForeignDataWrapper{Name: s.Name, Owner: d.role, Options: opts,
		HandlerOID: funcs.handler, ValidatorOID: funcs.validator, DBOid: d.dbOid})
	if !added {
		return exists
	}
	if err := recordCurrentExtension(d.ctx, pgFdwRelOID, f.OID); err != nil {
		return err
	}
	return writeFdwCatalogRow(d.ctx, f)
}

func (d *foreignDDL) storeFdw(f catalog.ForeignDataWrapper) error {
	stored := d.im.UpdateForeignDataWrapper(f)
	if stored == nil {
		return concurrentUpdate()
	}
	return writeFdwCatalogRow(d.ctx, stored)
}

// concurrentUpdate is simple_heap_update's error when another transaction
// changed or removed the row after the statement read it.
func concurrentUpdate() error {
	return &ExecError{Code: "XX000", Message: "tuple concurrently updated"}
}

func (d *foreignDDL) alterFdw(s *parser.AlterFdwStmt) error {
	if !d.superuser() {
		return insufficientPrivilege("Must be superuser to alter a foreign-data wrapper.",
			"permission denied to alter foreign-data wrapper \"%s\"", s.Name)
	}
	old, err := d.wrapper(s.Name)
	if err != nil {
		return err
	}
	f := *old
	funcs, err := d.parseFuncOptions(s.FuncOptions)
	if err != nil {
		return err
	}
	if funcs.handlerGiven {
		f.HandlerOID = funcs.handler
		d.warn("changing the foreign-data wrapper handler can change behavior of existing foreign tables")
	}
	if funcs.validatorGiven {
		f.ValidatorOID = funcs.validator
		if f.ValidatorOID != 0 {
			d.warn("changing the foreign-data wrapper validator can cause the options for dependent objects to become invalid")
		}
	}
	if len(s.Options) > 0 {
		if f.Options, err = transformGenericOptions(d.ctx, fdwOptionsCatalogWrapper, f.Options, s.Options, f.ValidatorOID); err != nil {
			return err
		}
	}
	return d.storeFdw(f)
}

// renameFdw is AlterObjectRename_internal.
func (d *foreignDDL) renameFdw(name, newName string) error {
	f, err := d.wrapper(name)
	if err != nil {
		return err
	}
	if !d.owns(f.Owner) {
		return insufficientPrivilege("", "must be owner of foreign-data wrapper %s", name)
	}
	renamed := d.im.RenameForeignDataWrapper(f, newName)
	if renamed == nil {
		return duplicateObject("foreign-data wrapper \"%s\" already exists", newName)
	}
	return writeFdwCatalogRow(d.ctx, renamed)
}

func (d *foreignDDL) alterFdwOwner(name string, to parser.RoleSpec) error {
	newOwner, err := d.roleOID(to)
	if err != nil {
		return err
	}
	old, err := d.wrapper(name)
	if err != nil {
		return err
	}
	for _, c := range []struct {
		ok   bool
		hint string
	}{
		{d.superuser(), "Must be superuser to change owner of a foreign-data wrapper."},
		{d.im.IsSuperuser(newOwner), "The owner of a foreign-data wrapper must be a superuser."},
	} {
		if !c.ok {
			return insufficientPrivilege(c.hint, "permission denied to change owner of foreign-data wrapper \"%s\"", name)
		}
	}
	if aclOwnerOrBootstrap(old.Owner) == newOwner {
		return nil
	}
	if err := changeACLOwner(d.ctx, d.im, catalog.ObjectACLKey(old.DBOid, old.OID), aclOwnerOrBootstrap(old.Owner), newOwner); err != nil {
		return err
	}
	f := *old
	f.Owner = newOwner
	return d.storeFdw(f)
}

func (d *foreignDDL) createServer(s *parser.CreateForeignServerStmt) error {
	exists := duplicateObject("server \"%s\" already exists", s.Name)
	if old, ok := d.im.LookupForeignServer(s.Name, d.dbOid); ok {
		if !s.IfNotExists {
			return exists
		}
		if err := checkExistingMember(d.ctx, d.im, d.serverMember(old)); err != nil {
			return err
		}
		d.ctx.AddNoticeFields("42710", fmt.Sprintf("server \"%s\" already exists, skipping", s.Name), "", "")
		return nil
	}
	fdw, err := d.wrapper(s.FdwName)
	if err != nil {
		return err
	}
	if err := d.checkFdwUsage(d.role, fdw); err != nil {
		return err
	}
	opts, err := transformGenericOptions(d.ctx, fdwOptionsCatalogServer, nil, s.Options, fdw.ValidatorOID)
	if err != nil {
		return err
	}
	srv, added := d.im.AddForeignServer(catalog.ForeignServer{Name: s.Name, Owner: d.role, FdwName: fdw.Name,
		Type: s.Type, Version: s.Version, Options: opts, DBOid: d.dbOid})
	if !added {
		return exists
	}
	if err := recordCurrentExtension(d.ctx, pgForeignServerRelOID, srv.OID); err != nil {
		return err
	}
	return writeForeignServerCatalogRow(d.ctx, srv)
}

func (d *foreignDDL) storeServer(s catalog.ForeignServer) error {
	stored := d.im.UpdateForeignServer(s)
	if stored == nil {
		return concurrentUpdate()
	}
	return writeForeignServerCatalogRow(d.ctx, stored)
}

func (d *foreignDDL) alterServer(s *parser.AlterForeignServerStmt) error {
	old, err := d.server(s.Name)
	if err != nil {
		return err
	}
	if !d.owns(old.Owner) {
		return insufficientPrivilege("", "must be owner of foreign server %s", s.Name)
	}
	srv := *old
	if s.HasVersion {
		srv.Version = s.Version
	}
	if len(s.Options) > 0 {
		fdw, err := serverWrapper(d.im, old)
		if err != nil {
			return err
		}
		if srv.Options, err = transformGenericOptions(d.ctx, fdwOptionsCatalogServer, srv.Options, s.Options, fdw.ValidatorOID); err != nil {
			return err
		}
	}
	return d.storeServer(srv)
}

func (d *foreignDDL) renameServer(name, newName string) error {
	srv, err := d.server(name)
	if err != nil {
		return err
	}
	if !d.owns(srv.Owner) {
		return insufficientPrivilege("", "must be owner of foreign server %s", name)
	}
	renamed := d.im.RenameForeignServer(srv, newName)
	if renamed == nil {
		return duplicateObject("server \"%s\" already exists", newName)
	}
	return writeForeignServerCatalogRow(d.ctx, renamed)
}

func (d *foreignDDL) alterServerOwner(name string, to parser.RoleSpec) error {
	newOwner, err := d.roleOID(to)
	if err != nil {
		return err
	}
	old, err := d.server(name)
	if err != nil {
		return err
	}
	if aclOwnerOrBootstrap(old.Owner) == newOwner {
		return nil
	}
	if !d.superuser() {
		if !d.owns(old.Owner) {
			return insufficientPrivilege("", "must be owner of foreign server %s", name)
		}
		if !d.im.MemberCanSetRole(d.role, newOwner) {
			return insufficientPrivilege("", "must be able to SET ROLE \"%s\"", d.im.RoleNameForOID(newOwner))
		}
		fdw, err := serverWrapper(d.im, old)
		if err != nil {
			return err
		}
		if err := d.checkFdwUsage(newOwner, fdw); err != nil {
			return err
		}
	}
	if err := changeACLOwner(d.ctx, d.im, catalog.ObjectACLKey(old.DBOid, old.OID), aclOwnerOrBootstrap(old.Owner), newOwner); err != nil {
		return err
	}
	srv := *old
	srv.Owner = newOwner
	return d.storeServer(srv)
}

// checkUserMappingDDL is user_mapping_ddl_aclcheck: a server's owner may act on
// any mapping, others on their own if they may use the server.
func (d *foreignDDL) checkUserMappingDDL(user uint32, srv *catalog.ForeignServer) error {
	if d.owns(srv.Owner) {
		return nil
	}
	if user == d.role {
		return d.checkServerUsage(d.role, srv)
	}
	return insufficientPrivilege("", "must be owner of foreign server %s", srv.Name)
}

func (d *foreignDDL) createUserMapping(s *parser.CreateUserMappingStmt) error {
	user, err := d.mappingUser(s.User)
	if err != nil {
		return err
	}
	srv, err := d.server(s.Server)
	if err != nil {
		return err
	}
	if err := d.checkUserMappingDDL(user, srv); err != nil {
		return err
	}
	exists := fmt.Sprintf("user mapping for \"%s\" already exists for server \"%s\"", d.im.MappingUserName(user), srv.Name)
	if _, ok := d.im.LookupUserMapping(user, srv.Name, d.dbOid); ok {
		if !s.IfNotExists {
			return duplicateObject("%s", exists)
		}
		d.ctx.AddNoticeFields("42710", exists+", skipping", "", "")
		return nil
	}
	fdw, err := serverWrapper(d.im, srv)
	if err != nil {
		return err
	}
	opts, err := transformGenericOptions(d.ctx, fdwOptionsCatalogUserMapping, nil, s.Options, fdw.ValidatorOID)
	if err != nil {
		return err
	}
	um, added := d.im.AddUserMapping(catalog.UserMapping{UserOID: user, SrvName: srv.Name, Options: opts, DBOid: d.dbOid})
	if !added {
		return duplicateObject("%s", exists)
	}
	return writeUserMappingCatalogRow(d.ctx, um)
}

func (d *foreignDDL) alterUserMapping(s *parser.AlterUserMappingStmt) error {
	user, err := d.mappingUser(s.User)
	if err != nil {
		return err
	}
	srv, err := d.server(s.Server)
	if err != nil {
		return err
	}
	old, ok := d.im.LookupUserMapping(user, srv.Name, d.dbOid)
	if !ok {
		return undefinedObject("user mapping for \"%s\" does not exist for server \"%s\"", d.im.MappingUserName(user), srv.Name)
	}
	if err := d.checkUserMappingDDL(user, srv); err != nil {
		return err
	}
	um := *old
	if len(s.Options) > 0 {
		fdw, err := serverWrapper(d.im, srv)
		if err != nil {
			return err
		}
		if um.Options, err = transformGenericOptions(d.ctx, fdwOptionsCatalogUserMapping, um.Options, s.Options, fdw.ValidatorOID); err != nil {
			return err
		}
	}
	stored := d.im.UpdateUserMapping(um)
	if stored == nil {
		return concurrentUpdate()
	}
	return writeUserMappingCatalogRow(d.ctx, stored)
}

// dropUserMapping is RemoveUserMapping. Nothing depends on a user mapping.
func (d *foreignDDL) dropUserMapping(s *parser.DropUserMappingStmt) error {
	user, err := d.mappingUser(s.User)
	if err != nil {
		if s.IfExists && s.User.Kind == parser.RoleSpecName {
			d.ctx.AddNotice(fmt.Sprintf("role \"%s\" does not exist, skipping", s.User.Name))
			return nil
		}
		return err
	}
	srv, err := d.server(s.Server)
	if err != nil {
		if s.IfExists {
			d.ctx.AddNotice(fmt.Sprintf("server \"%s\" does not exist, skipping", s.Server))
			return nil
		}
		return err
	}
	um, ok := d.im.LookupUserMapping(user, srv.Name, d.dbOid)
	if !ok {
		missing := fmt.Sprintf("user mapping for \"%s\" does not exist for server \"%s\"", d.im.MappingUserName(user), srv.Name)
		if !s.IfExists {
			return undefinedObject("%s", missing)
		}
		d.ctx.AddNotice(missing + ", skipping")
		return nil
	}
	if err := d.checkUserMappingDDL(user, srv); err != nil {
		return err
	}
	d.im.DropUserMapping(user, srv.Name, d.dbOid)
	deleteForeignRowByOID(d.ctx, pgUserMappingRelOID, um.OID)
	return nil
}

// importSchema is ImportForeignSchema.
func (d *foreignDDL) importSchema(o *ddlOp, s *parser.ImportForeignSchemaStmt) error {
	srv, err := d.server(s.Server)
	if err != nil {
		return err
	}
	if err := d.checkServerUsage(d.role, srv); err != nil {
		return err
	}
	// LookupCreationNamespace
	if err := o.requireSchema(s.LocalSchema, 0); err != nil {
		return err
	}
	if !isTempSchemaName(s.LocalSchema) && !aclAnyHeld(d.im, d.role,
		schemaACLObject(d.im, s.LocalSchema, d.im.SchemaOID(s.LocalSchema, d.dbOid), d.dbOid), []privWant{{'C', false}}) {
		return insufficientPrivilege("", "permission denied for schema %s", s.LocalSchema)
	}
	routine, err := optimizer.ServerRoutine(d.im, srv)
	if err != nil {
		return planErrorAsExec(err)
	}
	r, ok := routine.(FdwImportRoutine)
	if !ok {
		return &ExecError{Code: "HV00P", Message: fmt.Sprintf("foreign-data wrapper \"%s\" does not support IMPORT FOREIGN SCHEMA", srv.FdwName)}
	}
	commands, err := r.ImportForeignSchema(d.ctx, s, srv)
	if err != nil {
		return err
	}
	for _, cmd := range commands {
		if err := o.importTable(cmd, s, srv.FdwName); err != nil {
			return err
		}
	}
	return nil
}

// FdwImportRoutine is implemented by wrappers that support IMPORT FOREIGN
// SCHEMA.
type FdwImportRoutine interface {
	// ImportForeignSchema returns CREATE FOREIGN TABLE commands. Tables that
	// the statement excludes may be among them.
	ImportForeignSchema(ctx *Context, stmt *parser.ImportForeignSchemaStmt, srv *catalog.ForeignServer) ([]string, error)
}

// importTable executes a command that a wrapper made for IMPORT FOREIGN SCHEMA.
func (o *ddlOp) importTable(cmd string, s *parser.ImportForeignSchemaStmt, fdwName string) error {
	stmts, err := parser.Parse(cmd)
	if err != nil {
		return importError(err, cmd, "")
	}
	for _, stmt := range stmts {
		create, ok := stmt.(*parser.CreateTableStmt)
		if !ok || create.ForeignServer == "" {
			return &ExecError{Code: "XX000", Message: fmt.Sprintf("foreign-data wrapper \"%s\" returned incorrect statement type %T", fdwName, stmt)}
		}
		if !importable(create.Name.Name, s) {
			continue
		}
		create.Name.Schema = s.LocalSchema
		if err := o.runStmt(create); err != nil {
			return importError(err, cmd, create.Name.Name)
		}
	}
	return nil
}

// importable is IsImportableForeignTable.
func importable(table string, s *parser.ImportForeignSchemaStmt) bool {
	if s.ListType == parser.ImportAll {
		return true
	}
	listed := slices.ContainsFunc(s.Tables, func(n parser.ObjectName) bool { return n.Name == table })
	return listed == (s.ListType == parser.ImportLimitTo)
}

// importError is import_error_callback.
func importError(err error, cmd, table string) error {
	ee := *scriptExecError(err)
	if ee.Pos > 0 {
		ee.InternalQuery, ee.InternalPos, ee.Pos = cmd, ee.Pos, 0
	}
	if table == "" {
		return &ee
	}
	return WithErrorContext(&ee, fmt.Sprintf("importing foreign table \"%s\"", table))
}
