package executor

import (
	"cmp"
	"errors"
	"fmt"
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

// functionCatalog looks functions up for a statement about them.
func functionCatalog(ctx *Context) *parsefunc.Catalog {
	cat := ctxPlanCatalogBase(ctx)
	if sp, ok := cat.(*catalog.SearchPathCatalog); !ok || sp.FindsAnywhere() {
		sp := catalog.WithSearchPath(ctx.Catalog, func() []string { return searchPathSchemas(ctx) })
		sp.DBOid = ctx.CurrentDatabaseOid
		cat = sp
	}
	return parsefunc.NewCatalog(cat)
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
	args, err := columnTypeReferences(o.ctx, args)
	if err != nil {
		return nil, err
	}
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

// createRoutine registers r. It replaces only the function that it has checked, and
// returns that one, too.
func (o *ddlOp) createRoutine(rs *catalog.Routines, r *catalog.Routine, orReplace bool) (created, replaced *catalog.Routine, err error) {
	var oid uint32
	if replaced = o.sameSignature(rs, r); replaced != nil {
		if err := o.checkReplacement(replaced, r, orReplace); err != nil {
			return nil, nil, err
		}
		oid = replaced.OID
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
		case f.r.IsRangeConstructor():
			typ := formatTypeWithTypmod(o.ctx, f.r.ReturnTypeOID, -1)
			return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot drop function %s because type %s requires it", d.visibleRoutine(f.r), typ),
				Hint: fmt.Sprintf("You can drop type %s instead.", typ)}
		default:
			roots = append(roots, d.dropFunctionObject(o, f.r))
		}
	}
	if len(roots) == 0 {
		return nil
	}
	return o.performDeletions(roots, behavior)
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

// functionSignature is funcname_signature_string of a function under a name.
func (o *ddlOp) functionSignature(oid uint32, name string) string {
	return functionCatalog(o.ctx).FunctionSignature(oid, name)
}

// alterAggregate renames an aggregate, moves it or gives it away.
func (o *ddlOp) alterAggregate(s *parser.AlterFunctionStmt, a *catalog.UserAggregate) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return unsupported("ALTER AGGREGATE requires the catalog in memory")
	}
	changed := *a
	if s.RenameTo != "" || s.NewSchema != "" {
		changed.Name = cmp.Or(s.RenameTo, a.Name)
		schema := aggregateSchemaName(im, a)
		if s.NewSchema != "" {
			for _, name := range []string{s.NewSchema, schema} {
				if err := refuseTempMove(name); err != nil {
					return err
				}
			}
			if schema == s.NewSchema {
				return nil
			}
			schema = s.NewSchema
			changed.NamespaceOID = namespaceOIDForSchema(im, schema, o.ctx.CurrentDatabaseOid)
		}
		r := RoutineForAggregate(im, &changed, schema)
		if r.DBOid = a.DBOid; o.sameSignature(im.Routines(), r) != nil {
			return &ExecError{Code: "42723", Message: fmt.Sprintf("function %s already exists in schema \"%s\"", o.functionSignature(a.OID, changed.Name), schema)}
		}
	} else if s.NewOwner != "" {
		changed.Owner = o.currentDDLOwnerOID()
		if s.NewOwner != "current_user" {
			if changed.Owner, ok = im.RoleOID(s.NewOwner); !ok {
				return &ExecError{Code: "42704", Message: fmt.Sprintf("role \"%s\" does not exist", s.NewOwner)}
			}
		}
		if err := changeACLOwner(o.ctx, im, catalog.ObjectACLKey(a.DBOid, a.OID), a.OwnerOrDefault(), changed.Owner); err != nil {
			return err
		}
	} else {
		return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is an aggregate function", s.Name.String())}
	}
	catalog.Track(im, a)
	*a = changed
	updateAggregateProcRow(o.ctx, a)
	return nil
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
