package executor

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// namedFunction is the function that a statement means. Both pointers are nil
// for a built-in one.
type namedFunction struct {
	oid uint32
	r   *catalog.Routine
	agg *catalog.UserAggregate
}

// routineName is a function as the statement spells it.
type routineName struct {
	kind, name string
	noList     bool
	args       *parser.FunctionArg // the first of the list
}

// foundRoutine is what lookupFuncWithArgs found; without both, nothing.
type foundRoutine struct {
	f   *namedFunction
	err error
}

func (f *namedFunction) builtin() bool { return f.r == nil && f.agg == nil }

// functionCatalog looks functions up for a statement about them. One that the
// transaction has dropped stays in the registry until the commit.
func functionCatalog(ctx *Context) *parsefunc.Catalog {
	cat := ctxPlanCatalogBase(ctx)
	if sp, ok := cat.(*catalog.SearchPathCatalog); !ok || sp.FindsAnywhere() {
		sp := catalog.WithSearchPath(ctx.Catalog, func() []string { return searchPathSchemas(ctx) })
		sp.DBOid = ctx.CurrentDatabaseOid
		cat = sp
	}
	c := parsefunc.NewCatalog(cat)
	if s, ok := ctx.Session.(*BasicSession); ok && len(s.deferRoutineDrops) > 0 {
		c.Dropped = func(oid uint32) bool {
			return slices.ContainsFunc(s.deferRoutineDrops, func(d DeferredRoutineDrop) bool { return d.Routine != nil && d.Routine.OID == oid })
		}
	}
	return c
}

// lookupFuncWithArgs is LookupFuncWithArgs. args is nil when the statement has no
// list. It returns nil for a missing function if missingOK is set.
//
// The owner check and the statement both come here. The name is looked up for the
// first of them only: another session may move or create functions in between, and
// the statement would change one that nobody checked.
func (o *ddlOp) lookupFuncWithArgs(kind string, name parser.ObjectName, args []parser.FunctionArg, missingOK bool) (*namedFunction, error) {
	key := routineName{kind: kind, name: name.String(), noList: args == nil}
	if len(args) > 0 {
		key.args = &args[0]
	}
	found, known := o.foundRoutines[key]
	if !known || found == (foundRoutine{}) && !missingOK {
		f, err := o.findFuncWithArgs(kind, name, args, missingOK)
		if known && err == nil && f != nil {
			return nil, concurrentUpdate()
		}
		found = foundRoutine{f, err}
		if o.foundRoutines == nil {
			o.foundRoutines = map[routineName]foundRoutine{}
		}
		o.foundRoutines[key] = found
	}
	return found.f, found.err
}

func (o *ddlOp) findFuncWithArgs(kind string, name parser.ObjectName, args []parser.FunctionArg, missingOK bool) (*namedFunction, error) {
	if name.Schema != "" {
		if err := checkSchemaUsage(o.ctx, name.Schema, 0); err != nil {
			return nil, err
		}
	}
	c := functionCatalog(o.ctx)
	oid, err := c.LookupFuncWithArgs(kind, name, args, missingOK)
	if err != nil || oid == 0 {
		return nil, parseFuncError(err)
	}
	f := &namedFunction{oid: oid, r: c.Routine(oid)}
	if f.r == nil {
		f.agg, _ = o.ctx.Catalog.LookupUserAggregateByOID(oid)
	}
	return f, nil
}

// createRoutine registers r. It replaces only the function whose owner it has
// checked, and returns that one, too.
func (o *ddlOp) createRoutine(rs *catalog.Routines, r *catalog.Routine, orReplace bool) (created, replaced *catalog.Routine, err error) {
	if !orReplace {
		created, err = rs.Create(r, false)
		return created, nil, err
	}
	var oid uint32
	if old, ok := rs.LookupWithArgModes(parser.ObjectName{Schema: r.Schema, Name: r.Name}, r.ArgTypes, r.ArgModes, r.DBOid); ok {
		if im, isMem := underlyingInMemory(o.ctx.Catalog); isMem && !im.HasPrivsOfRole(currentRoleOID(im, o.ctx), old.OwnerOrDefault()) {
			return nil, nil, notOwner("function", r.Name)
		}
		oid, replaced = old.OID, old
	}
	created, err = rs.CreateReplacing(r, oid)
	return created, replaced, err
}

// parseFuncError gives an error of the package parsefunc to the client.
func parseFuncError(err error) error {
	var e *parsefunc.Error
	if errors.As(err, &e) {
		return &ExecError{Code: e.Code, Message: e.Message, Detail: e.Detail, Hint: e.Hint}
	}
	return err
}

// missingRoutineNotice is does_not_exist_skipping for a function.
func (o *ddlOp) missingRoutineNotice(kind string, name parser.ObjectName, args []parser.FunctionArg) {
	if o.dropSchemaQualifiedNotice(name) {
		return
	}
	c := functionCatalog(o.ctx)
	for _, a := range args {
		if err := c.CheckTypeName(a.Type); err != nil {
			o.ctx.AddNotice(err.Error() + ", skipping")
			return
		}
	}
	o.ctx.AddNotice(fmt.Sprintf("%s %s does not exist, skipping", kind, skippedRoutine(name, args)))
}

// skippedRoutine is the function in the notice of DROP ... IF EXISTS, which
// shows the types as the grammar made them (TypeNameListToString).
func skippedRoutine(name parser.ObjectName, args []parser.FunctionArg) string {
	var parts []string
	for _, a := range args {
		if a.Mode == parser.FuncArgOut {
			continue
		}
		canon := dropCompatCanonicalType(a.Type.Name)
		if canon == "" {
			canon = a.Type.Name
		}
		part := dropCompatPGCatalogType(canon)
		if part == "" || a.Type.Schema != "" {
			part = canon
		}
		if a.Type.Schema != "" {
			part = a.Type.Schema + "." + a.Type.Name
		}
		if a.Type.IsArray {
			part += "[]"
		}
		parts = append(parts, part)
	}
	return name.String() + "(" + strings.Join(parts, ",") + ")"
}

// dropRoutines is DROP FUNCTION, DROP PROCEDURE and DROP ROUTINE: RemoveObjects.
func (o *ddlOp) dropRoutines(kind string, items []parser.DropFunctionItem, ifExists bool, behavior parser.DropBehavior) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	var roots []*dropObject
	for _, it := range items {
		f, err := o.lookupFuncWithArgs(kind, it.Name, it.Args, ifExists)
		if err != nil {
			return err
		}
		switch {
		case f == nil:
			o.missingRoutineNotice(kind, it.Name, it.Args)
			continue
		case kind == "function" && o.functionKind(f) == 'a':
			return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is an aggregate function", it.Name.String()),
				Hint: "Use DROP AGGREGATE to drop aggregate functions."}
		case f.builtin():
			return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot drop function %s because it is required by the database system",
				o.functionSignature(f.oid, it.Name.Name))}
		case f.agg != nil:
			roots = append(roots, d.dropAggregateObject(o, f.agg))
		default:
			if behavior != parser.DropCascade {
				if err := o.checkPartitionKeysUse(d, f.r); err != nil {
					return err
				}
			}
			roots = append(roots, d.dropRoutineRoot(o, f.r))
		}
	}
	if len(roots) == 0 {
		return nil
	}
	return o.performDeletions(roots, behavior)
}

// checkPartitionKeysUse refuses to drop a function that a partition key may call.
// The key is kept as text, so a table counts if it names a function like r.
func (o *ddlOp) checkPartitionKeysUse(d *foreignDDL, r *catalog.Routine) error {
	var tables []string
	for _, tbl := range d.im.AllTables(ctxSeqDBOid(o.ctx)) {
		if slices.ContainsFunc(tbl.PartitionKeyExprs, func(e parser.Expr) bool { return funcExprContainsName(e, strings.ToLower(r.Name)) }) {
			tables = append(tables, fmt.Sprintf("table %s depends on function %s", tbl.Name, routineDependencyDesc(r)))
		}
	}
	if len(tables) == 0 {
		return nil
	}
	return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot drop function %s because other objects depend on it", routineDependencyDesc(r)),
		Detail: strings.Join(tables, "\n"), Hint: "Use DROP ... CASCADE to drop the dependent objects too."}
}

// functionKind is pg_proc.prokind.
func (o *ddlOp) functionKind(f *namedFunction) byte {
	switch {
	case f.agg != nil:
		return 'a'
	case f.r == nil:
		if p := functionCatalog(o.ctx).Proc(f.oid); p != nil {
			return p.Kind
		}
	case f.r.IsProcedure:
		return 'p'
	}
	return 'f'
}

// dropRoutineRoot is a function that a statement drops. In a transaction block
// it stays until the commit, since other sessions can call it until then; an
// extension's script must not find it any more.
func (d *foreignDDL) dropRoutineRoot(o *ddlOp, r *catalog.Routine) *dropObject {
	obj := d.dropFunctionObject(o, r)
	now := obj.drop
	obj.drop = func() error {
		if s, ok := o.ctx.Session.(*BasicSession); ok && s.InExplicitTransaction() && o.ctx.CurrentExtension == 0 {
			s.AddDeferredRoutineDrop(DeferredRoutineDrop{Routine: r, SavepointDepth: s.SavepointDepth()})
			return nil
		}
		if err := now(); err != nil {
			return err
		}
		funcStats.dropFunction(r.OID)
		return nil
	}
	return obj
}

// aggregateNamed finds an aggregate through the search path, which the registry
// does not know: it has one aggregate of a name.
func (o *ddlOp) aggregateNamed(name parser.ObjectName) (*catalog.UserAggregate, bool) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil, false
	}
	a, ok := im.LookupUserAggregateByName(catalog.AggregateLookupName(name))
	if !ok || catalog.IsTempSchemaName(name.Schema) {
		return a, ok
	}
	schema := cmpOrPublic(im.SchemaNameForOID(a.NamespaceOID))
	if name.Schema != "" && schema != name.Schema || name.Schema == "" && !RegObjectSchemaVisible(o.ctx, schema) {
		return nil, false
	}
	return a, true
}

func (d *foreignDDL) dropAggregateObject(o *ddlOp, a *catalog.UserAggregate) *dropObject {
	return &dropObject{class: depClassProc, oid: a.OID, desc: d.aggregateMember(a).desc,
		deps: func() []*dropObject { return nil },
		drop: func() error {
			if !d.im.DropUserAggregate(catalog.AggregateLookupName(parser.ObjectName{Schema: d.im.SchemaNameForOID(a.NamespaceOID), Name: a.Name})) {
				return concurrentUpdate()
			}
			deleteAggregateCatalogRows(d.ctx, a.OID)
			return nil
		}}
}

// functionSignature is funcname_signature_string of a function under a name.
func (o *ddlOp) functionSignature(oid uint32, name string) string {
	return functionCatalog(o.ctx).FunctionSignature(oid, name)
}

// alterAggregateAsFunction is ALTER FUNCTION or ALTER ROUTINE on an aggregate,
// which can be renamed, moved and given away.
func (o *ddlOp) alterAggregateAsFunction(s *parser.AlterFunctionStmt, a *catalog.UserAggregate) error {
	switch {
	case s.RenameTo != "":
		return o.execAlterAggregateRename(&parser.AlterAggregateRenameStmt{OldName: s.Name, NewName: s.RenameTo})
	case s.NewOwner != "":
		return o.execAlterAggregateOwner(&parser.AlterAggregateOwnerStmt{Name: s.Name, NewOwner: s.NewOwner})
	case s.NewSchema != "":
		return &ExecError{Code: "0A000", Message: "ALTER AGGREGATE SET SCHEMA is not supported"}
	}
	return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is an aggregate function", s.Name.String())}
}

// functionNamed is LookupFuncName and the pg_proc row of the function: that of a
// built-in one is made up for the caller to look at.
func functionNamed(ctx *Context, name parser.ObjectName, args ...string) (*catalog.Routine, error) {
	if name.Schema != "" {
		if err := checkSchemaUsage(ctx, name.Schema, 0); err != nil {
			return nil, err
		}
	}
	c := functionCatalog(ctx)
	oid, err := c.LookupFuncName(name, args...)
	if err != nil {
		return nil, parseFuncError(err)
	}
	return procRow(c, oid), nil
}

// procRow is the pg_proc row of a function.
func procRow(c *parsefunc.Catalog, oid uint32) *catalog.Routine {
	if r := c.Routine(oid); r != nil {
		return r
	}
	p := c.Proc(oid)
	if p == nil {
		return &catalog.Routine{OID: oid}
	}
	r := &catalog.Routine{OID: oid, Name: p.Name, Schema: "pg_catalog", Volatile: string(p.Volatile), ReturnsSet: p.RetSet, Strict: p.Strict,
		IsProcedure: p.Kind == 'p', IsWindow: p.Kind == 'w', ReturnType: catalog.Type{Name: c.GoopgTypeName(p.RetType)}}
	if p.Kind == 'a' {
		r.KindChar = "a"
	}
	for _, t := range p.ArgTypes {
		r.ArgTypes = append(r.ArgTypes, catalog.Type{Name: c.GoopgTypeName(t)})
	}
	return r
}
