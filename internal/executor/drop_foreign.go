package executor

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/aclitem"
)

// DROP of foreign-data wrappers, servers and foreign tables: RemoveObjects
// (dropcmds.c), RemoveRelations (tablecmds.c) and as much of dependency.c as
// their dependents need.

// dropObject is an object to delete, and how to find what depends on it.
type dropObject struct {
	class, oid uint32
	sub        int            // the column, 0 for the whole object
	table      *catalog.Table // the relation, or the one the object belongs to
	cols       []int          // columns of table, each of which takes the object along
	desc       string         // getObjectDescription
	auto       bool           // goes with what it depends on, unreported (a partition)
	ofType     uint32         // the composite type an attribute belongs to
	deps       func() []*dropObject
	drop       func() error
}

type dropTarget struct{ obj, dependee *dropObject }

// compareDropObjects is object_address_comparator: newest first.
func compareDropObjects(x, y *dropObject) int {
	return cmp.Or(cmp.Compare(y.oid, x.oid), cmp.Compare(x.class, y.class), cmp.Compare(x.sub, y.sub))
}

// planDrop is findDependentObjects for every root: what is to be deleted, in
// that order, dependents first. owner finds the extension an object belongs
// to: it goes in the object's place, or the object cannot be a root.
func planDrop(roots []*dropObject, owner func(*dropObject) *dropObject) ([]dropTarget, error) {
	type address struct {
		class, oid uint32
		sub        int
	}
	seen := map[address]*dropObject{}
	var list []dropTarget
	var failure error
	var visit func(obj, dependee *dropObject)
	visit = func(obj, dependee *dropObject) {
		a := address{obj.class, obj.oid, obj.sub}
		if prior := seen[a]; prior != nil {
			prior.auto = prior.auto || obj.auto
			return
		}
		if obj.sub != 0 && obj.class == depClassClass && seen[address{obj.class, obj.oid, 0}] != nil {
			return // the column goes with its table
		}
		if ext := owner(obj); ext != nil && seen[address{ext.class, ext.oid, 0}] == nil {
			switch {
			case dependee != nil:
				visit(ext, dependee)
			case !slices.ContainsFunc(roots, func(r *dropObject) bool { return r.class == ext.class && r.oid == ext.oid }) && failure == nil:
				failure = requiredByExtension(obj.desc, strings.TrimPrefix(ext.desc, "extension "))
			}
			return
		}
		seen[a] = obj
		if obj.deps != nil {
			deps := obj.deps()
			slices.SortStableFunc(deps, compareDropObjects)
			for _, dep := range deps {
				visit(dep, obj)
			}
		}
		list = append(list, dropTarget{obj, dependee})
	}
	for _, r := range roots {
		visit(r, nil)
	}
	return slices.DeleteFunc(list, func(t dropTarget) bool {
		ofTable := t.obj.table != nil && (t.obj.sub != 0 || t.obj.oid != t.obj.table.OID)
		return ofTable && seen[address{depClassClass, t.obj.table.OID, 0}] != nil ||
			t.obj.ofType != 0 && seen[address{depClassType, t.obj.ofType, 0}] != nil ||
			slices.ContainsFunc(t.obj.cols, func(c int) bool { return seen[address{depClassClass, t.obj.table.OID, c}] != nil })
	}), failure
}

// dropReport is the list of reportDependentObjects: everything in list that is
// not a root, back to front.
func dropReport(list []dropTarget, roots []*dropObject, cascade bool) []string {
	var lines []string
	for _, t := range slices.Backward(list) {
		if t.obj.auto || slices.ContainsFunc(roots, func(r *dropObject) bool { return r.class == t.obj.class && r.oid == t.obj.oid && r.sub == t.obj.sub }) {
			continue
		}
		if cascade {
			lines = append(lines, "drop cascades to "+t.obj.desc)
		} else {
			lines = append(lines, t.obj.desc+" depends on "+t.dependee.desc)
		}
	}
	return lines
}

func runDrop(list []dropTarget) error {
	for _, t := range list {
		if t.obj.drop != nil {
			if err := t.obj.drop(); err != nil {
				return err
			}
		}
	}
	return nil
}

// performDeletions is performMultipleDeletions.
func (o *ddlOp) performDeletions(roots []*dropObject, behavior parser.DropBehavior) error {
	const maxReportedDeps = 100
	cascade := behavior == parser.DropCascade
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	list, err := planDrop(roots, func(obj *dropObject) *dropObject { return d.owningExtension(o, obj, behavior) })
	if err != nil {
		return err
	}
	lines := dropReport(list, roots, cascade)
	total := len(lines)
	if total > maxReportedDeps {
		rest := "\nand %d other objects (see server log for list)"
		if total == maxReportedDeps+1 {
			rest = "\nand %d other object (see server log for list)"
		}
		lines = lines[:maxReportedDeps]
		lines[maxReportedDeps-1] += fmt.Sprintf(rest, total-maxReportedDeps)
	}
	detail := strings.Join(lines, "\n")
	switch {
	case total > 0 && !cascade:
		msg := "cannot drop desired object(s) because other objects depend on them"
		if len(roots) == 1 {
			msg = fmt.Sprintf("cannot drop %s because other objects depend on it", roots[0].desc)
		}
		return &ExecError{Code: "2BP01", Message: msg, Detail: detail,
			Hint: "Use DROP ... CASCADE to drop the dependent objects too."}
	case total == 1:
		o.ctx.AddNotice(detail)
	case total > 1:
		o.ctx.AddNoticeWithDetail(fmt.Sprintf("drop cascades to %d other objects", total), detail)
	}
	for _, t := range list {
		if t.obj.sub == 0 {
			d.dropMembership(t.obj.class, t.obj.oid)
		}
	}
	return runDrop(list)
}

// dropMembership forgets that an object to be dropped belongs to an extension.
func (d *foreignDDL) dropMembership(class, oid uint32) {
	a := catalog.ObjectAddress{Class: class, OID: oid}
	if d.im.ExtensionOf(d.dbOid, a) != 0 {
		// The row goes with the object; failing to stamp it is no reason to
		// keep the object.
		_ = removeExtensionMember(d.ctx, d.im, a)
	}
}

// forget removes the comment and the ACL of a dropped object.
func (d *foreignDDL) forget(class, oid uint32) error {
	d.im.ForgetACL(catalog.ObjectACLKey(d.dbOid, oid))
	return setComment(d.ctx, class, oid, 0, "")
}

func (d *foreignDDL) dropWrapperObject(o *ddlOp, f *catalog.ForeignDataWrapper) *dropObject {
	return &dropObject{class: pgFdwRelOID, oid: f.OID, desc: "foreign-data wrapper " + f.Name,
		deps: func() (out []*dropObject) {
			for _, srv := range d.im.ListForeignServers(d.dbOid) {
				if srv.FdwName == f.Name {
					out = append(out, d.dropServerObject(o, srv))
				}
			}
			return out
		},
		drop: func() error {
			if !d.im.DropForeignDataWrapper(f.Name, d.dbOid) {
				return concurrentUpdate()
			}
			deleteForeignRowByOID(d.ctx, pgFdwRelOID, f.OID)
			return d.forget(pgFdwRelOID, f.OID)
		}}
}

func (d *foreignDDL) dropServerObject(o *ddlOp, srv *catalog.ForeignServer) *dropObject {
	return &dropObject{class: pgForeignServerRelOID, oid: srv.OID, desc: "server " + srv.Name,
		deps: func() (out []*dropObject) {
			for _, um := range d.im.ListUserMappings(d.dbOid) {
				if um.SrvName == srv.Name {
					out = append(out, d.dropMappingObject(um))
				}
			}
			for _, tbl := range d.im.ListForeignTables(srv.Name, d.dbOid) {
				out = append(out, d.dropTableObject(o, tbl))
			}
			return out
		},
		drop: func() error {
			if !d.im.DropForeignServer(srv.Name, d.dbOid) {
				return concurrentUpdate()
			}
			deleteForeignRowByOID(d.ctx, pgForeignServerRelOID, srv.OID)
			return d.forget(pgForeignServerRelOID, srv.OID)
		}}
}

func (d *foreignDDL) dropMappingObject(um *catalog.UserMapping) *dropObject {
	return &dropObject{class: pgUserMappingRelOID, oid: um.OID,
		desc: fmt.Sprintf("user mapping for %s on server %s", d.im.MappingUserName(um.UserOID), um.SrvName),
		drop: func() error {
			if !d.im.DropUserMapping(um.UserOID, um.SrvName, d.dbOid) {
				return concurrentUpdate()
			}
			deleteForeignRowByOID(d.ctx, pgUserMappingRelOID, um.OID)
			return nil
		}}
}

// dropTableObject is a table with its partitions, inheritance children, views
// and functions.
func (d *foreignDDL) dropTableObject(o *ddlOp, tbl *catalog.Table) *dropObject {
	name := parser.ObjectName{Schema: tbl.Schema, Name: tbl.Name}
	return &dropObject{class: depClassClass, oid: tbl.OID, table: tbl, desc: d.relationDesc(tbl),
		deps: func() (out []*dropObject) {
			for _, c := range d.im.PartitionChildren(tbl.OID, d.dbOid) {
				part := d.dropTableObject(o, c)
				part.auto = true
				out = append(out, part)
			}
			for _, c := range d.im.InheritanceChildren(tbl.OID, d.dbOid) {
				out = append(out, d.dropTableObject(o, c))
			}
			for _, v := range viewsReading(d.im, tbl, d.dbOid) {
				out = append(out, d.dropTableObject(o, v))
			}
			if tbl.RowTypeOID != 0 {
				typ := userType{oid: tbl.RowTypeOID, arrayOID: tbl.RowTypeOID - 1}
				if ownsRowType(d.im, tbl, d.dbOid) {
					typ.name = tbl.Name // what has no OID
				}
				row := d.typeDependents(o, typ,
					"type "+d.qualified(tbl.Schema, tbl.Name))
				out = append(out, &dropObject{class: depClassType, oid: tbl.RowTypeOID, desc: "type " + d.qualified(tbl.Schema, tbl.Name), auto: true,
					deps: func() []*dropObject { return row }})
			}
			out = append(out, d.storedUses(o, tbl.OID)...)
			for _, r := range functionsDependingOnTable(d.im, d.dbOid, name) {
				out = append(out, d.dropFunctionObject(o, r))
			}
			for _, seq := range ownedSequences(d.im, tbl.OID, "", d.dbOid) {
				owned := d.dropSequenceObject(o, sequenceRelation(d.im, seq, d.dbOid))
				owned.auto, owned.drop = true, nil // dropTableByRef drops it
				out = append(out, owned)
			}
			for _, st := range d.im.StatisticsObjectsForTable(tbl.OID, d.dbOid) {
				own := d.dropStatisticsObject(st)
				own.auto = true
				out = append(out, own)
			}
			return append(out, d.referencingKeys(o, tbl)...)
		},
		drop: func() error {
			if tbl.View != nil {
				return o.dropView(tbl)
			}
			return o.dropTableByRef(name, tbl)
		}}
}

func (d *foreignDDL) dropFunctionObject(o *ddlOp, r *catalog.Routine) *dropObject {
	return &dropObject{class: depClassProc, oid: r.OID, desc: "function " + d.visibleRoutine(r), auto: isRangeConstructor(r),
		deps: func() (out []*dropObject) {
			for _, f := range d.im.ListForeignDataWrappers(d.dbOid) {
				if f.HandlerOID == r.OID || f.ValidatorOID == r.OID {
					out = append(out, d.dropWrapperObject(o, f))
				}
			}
			deps := functionsDependingOnRoutineOID(d.im, r.OID)
			for _, f := range d.im.Routines().List() {
				if f.OID != r.OID && f.DBOid == d.dbOid && !slices.Contains(deps, f) &&
					slices.ContainsFunc(f.ArgDefaults, func(e string) bool { return expressionNames(r.OID, e) }) {
					deps = append(deps, f)
				}
			}
			for _, dep := range deps {
				out = append(out, d.dropFunctionObject(o, dep))
			}
			views := viewsUsing(d.ctx, d.im, d.dbOid, func(v *catalog.Table, u optimizer.Uses) bool { return slices.Contains(u.Routines, r.OID) },
				func(def string) bool { return mayCall(d.im, d.dbOid, def, r) })
			for _, v := range views {
				out = append(out, d.dropTableObject(o, v))
			}
			for _, op := range d.im.ListUserOperators(d.dbOid) {
				if op.FuncOID == r.OID {
					out = append(out, d.dropOperatorObject(o, op))
				}
			}
			for _, a := range d.aggregates() {
				if slices.Contains(a.FunctionOIDs(), r.OID) {
					out = append(out, d.dropAggregateObject(o, a))
				}
			}
			out = append(out, d.baseTypesUsing(o, r.OID)...)
			for _, t := range d.im.ListRangeTypes() {
				if t.SubtypeDiffOID == r.OID {
					out = append(out, d.dropTypeObject(o, rangeUserType(t)))
				}
			}
			for _, c := range d.im.ListCasts(d.dbOid) {
				if c.FuncOID == r.OID {
					out = append(out, d.dropCastObject(c))
				}
			}
			for _, v := range d.im.UserRelations(d.dbOid) {
				if v.View != nil && viewCalls(v, r.OID) {
					out = append(out, d.dropTableObject(o, v))
				}
			}
			out = append(out, d.storedUses(o, r.OID)...)
			return append(out, d.triggersOfFunction(r.OID)...)
		},
		drop: func() error {
			rs := routineRegistry(d.ctx)
			if rs == nil || rs.DropRoutine(r) != nil {
				return concurrentUpdate()
			}
			return o.walLogDropRoutine(r.OID)
		}}
}

func (d *foreignDDL) dropCastObject(c *catalog.Cast) *dropObject {
	return &dropObject{class: pgCastClassOID, oid: c.OID, desc: castDependencyDesc(d.ctx, c), auto: isRangeCast(d.im, c),
		drop: func() error { return dropCast(d.ctx, d.im, c) }}
}

// viewCalls reports whether the query of v calls the function or operator oid.
func viewCalls(v *catalog.Table, oid uint32) bool {
	return slices.ContainsFunc(parser.NameRefs(v.View), func(r parser.NameRef) bool {
		got, ok := catalog.StoredOID(r.Schema)
		return ok && got == oid && (r.Kind == parser.FunctionRef || r.Kind == parser.TableFunctionRef || r.Kind == parser.OperatorRef)
	})
}

// dropRoutineDependents is the part of DROP FUNCTION for what needs the
// function: wrappers, triggers, casts, views, stored expressions and other functions.
// The function itself is left to the caller.
func (o *ddlOp) dropRoutineDependents(r *catalog.Routine, behavior parser.DropBehavior) error {
	d, err := o.foreignDDL()
	if err != nil {
		return nil
	}
	fn := d.dropFunctionObject(o, r)
	if len(fn.deps()) == 0 {
		return nil
	}
	fn.drop = nil
	return o.performDeletions([]*dropObject{fn}, behavior)
}

// dropForeignObjects is DROP FOREIGN DATA WRAPPER / SERVER / FOREIGN TABLE.
func (o *ddlOp) dropForeignObjects(s *parser.DropCompatStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	var roots []*dropObject
	for _, n := range s.Names {
		var obj *dropObject
		switch strings.ToLower(s.ObjType) {
		case "foreign table":
			obj, err = d.dropForeignTableRoot(o, n, s.IfExists)
		case "server":
			var srv *catalog.ForeignServer
			if srv, err = d.server(n.String()); err == nil {
				obj = d.dropServerObject(o, srv)
				if !d.owns(srv.Owner) {
					return insufficientPrivilege("", "must be owner of foreign server %s", srv.Name)
				}
			}
		default:
			var f *catalog.ForeignDataWrapper
			if f, err = d.wrapper(n.String()); err == nil {
				obj = d.dropWrapperObject(o, f)
				if !d.owns(f.Owner) {
					return insufficientPrivilege("", "must be owner of foreign-data wrapper %s", f.Name)
				}
			}
		}
		if err != nil {
			if s.IfExists && execErrIs(err, "42704", "3F000") {
				o.ctx.AddNotice(err.(*ExecError).Message + ", skipping")
				continue
			}
			return err
		}
		if !slices.ContainsFunc(roots, func(r *dropObject) bool { return r.class == obj.class && r.oid == obj.oid }) {
			roots = append(roots, obj)
		}
	}
	return o.performDeletions(roots, s.Behavior)
}

func execErrIs(err error, codes ...string) bool {
	e, ok := err.(*ExecError)
	return ok && slices.Contains(codes, e.Code)
}

// dropForeignTableRoot is RemoveRelations' lookup of one name with
// RangeVarCallbackForDropRelation.
func (d *foreignDDL) dropForeignTableRoot(o *ddlOp, n parser.ObjectName, missingOK bool) (*dropObject, error) {
	tbl, ok := o.lookupTableWithSearch(n)
	if !ok {
		if n.Schema != "" && !d.im.SchemaExists(n.Schema, d.dbOid) {
			return nil, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", n.Schema)}
		}
		if _, isIndex := d.im.LookupIndex(n, d.dbOid); isIndex {
			return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a foreign table", n.Name),
				Hint: "Use DROP INDEX to remove an index."}
		}
		return nil, undefinedObject("foreign table \"%s\" does not exist", n.Name)
	}
	if err := dropWrongRelkind(tbl, "foreign table"); err != nil {
		return nil, err
	}
	if !d.owns(tbl.OwnerOID()) && !d.owns(d.im.SchemaOwnerOID(tbl.Schema, d.dbOid)) {
		return nil, insufficientPrivilege("", "must be owner of foreign table %s", tbl.Name)
	}
	return d.dropTableObject(o, tbl), nil
}

// dropWrongRelkind is DropErrorMsgWrongType: DROP <want> names a relation of
// another kind.
func dropWrongRelkind(tbl *catalog.Table, want string) error {
	kind := map[string]string{"S": "sequence", "m": "materialized view", "v": "view", "f": "foreign table"}[catalog.TableRelkind(tbl)]
	if kind == "" {
		kind = "table"
	}
	if kind == want {
		return nil
	}
	return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a %s", tbl.Name, want),
		Hint: fmt.Sprintf("Use DROP %s to remove a %s.", strings.ToUpper(kind), kind)}
}

// inheritedChildDesc describes a child that DROP TABLE ... CASCADE takes along.
func inheritedChildDesc(ctx *Context, child *catalog.Table) string {
	named := *child
	named.Name = dropCascadeObjectName(parser.ObjectName{Schema: child.Schema, Name: child.Name}, ctx)
	return relationDependencyDesc(&named)
}

// revokeAll takes away every privilege the roles have on an object of this
// database or on a shared one (RemoveRoleFromObjectACL).
func (d *foreignDDL) revokeAll(o *ddlOp, roles []uint32) error {
	names := make([]string, len(roles))
	for i, r := range roles {
		names[i] = d.im.RoleNameForOID(r)
	}
	var done *catalog.SharedDependency
	deps, err := sharedDependencies(d.ctx, d.im)
	if err != nil {
		return err
	}
	for _, dep := range deps {
		if dep.Type != 'a' || dep.DB != 0 && dep.DB != d.dbOid || !slices.Contains(roles, dep.Role) ||
			done != nil && done.Class == dep.Class && done.Obj == dep.Obj && done.Sub == dep.Sub {
			continue
		}
		if err := d.revokeFrom(o, dep, roles, names); err != nil {
			return err
		}
		done = &dep
	}
	return nil
}

func (d *foreignDDL) revokeFrom(o *ddlOp, dep catalog.SharedDependency, roles []uint32, names []string) error {
	spec := aclGrantSpec{revoke: true, cascade: true, allPrivs: true, grantees: roles}
	var t aclTarget
	switch dep.Class {
	case pgDefaultACLRelOID:
		for _, row := range d.im.DefaultACLs(d.dbOid) {
			if row.OID == dep.Obj {
				spec.privs = defaultACLClasses[row.ObjType].all()
				return setDefaultACL(d.ctx, d.im, row.RoleOID, row.SchemaOID, row.ObjType, spec)
			}
		}
		return nil
	case pgParameterACLRelOID:
		for _, p := range d.im.ParameterACLs() {
			if p.OID == dep.Obj {
				spec.privs, spec.class = parameterACLClass.all(), "parameter"
				return changeParameterACL(d.ctx, d.im, p.Name, spec)
			}
		}
		return nil
	case catalog.LargeObjectRelationId:
		return o.execLargeObjectACLChange(&parser.LargeObjectACLChange{Revoke: true, Cascade: true, Privileges: []string{"ALL"},
			Objects: []string{fmt.Sprint(dep.Obj)}, Grantees: names})
	case describeClassDatabase:
		t, _ = databaseACLTarget(d.im, strings.TrimPrefix(dep.Desc, "database "))
	case describeClassRelation:
		tbl, ok := d.im.LookupTableByOID(dep.Obj, d.dbOid)
		if !ok {
			return nil
		}
		t = aclRelationTarget(d.im, tbl)
	case describeClassNamespace:
		t = schemaACLTarget(d.im, d.im.SchemaNameForOID(dep.Obj), d.dbOid)
	case pgProcRelOID:
		if r := routineRegistry(d.ctx).LookupByOID(dep.Obj); r != nil {
			t = aclRoutineTarget(r)
		} else {
			t = builtinACLTarget(dep.Obj)
		}
	case pgTypeRelOID:
		oid, owner, _ := userTypeOwner(d.im, dep.Obj)
		t = typeACLTarget("", oid, owner)
	case pgTablespaceRelOID:
		name, _ := d.im.TablespaceNameByOID(dep.Obj)
		var err error
		if t, err = tablespaceACLTarget(d.ctx, name); err != nil {
			return err
		}
	case pgLanguageRelOID:
		name, _, _ := d.im.LanguageByOID(d.dbOid, dep.Obj)
		var err error
		if t, err = languageACLTarget(d.ctx, d.im, name); err != nil {
			return err
		}
	case pgFdwRelOID:
		t = fdwACLTarget(d.im.LookupForeignDataWrapperByOID(dep.Obj))
	case pgForeignServerRelOID:
		t = serverACLTarget(d.im.LookupForeignServerByOID(dep.Obj))
	default:
		return fmt.Errorf("revokeFrom: class %d", dep.Class)
	}
	spec.privs, spec.objName, spec.class = aclitem.MustMode(t.allowed), t.name, t.className()
	if t.table != nil {
		if err := o.lockPgClassRowForACL(d.im, t.obj.OID); err != nil {
			return err
		}
	}
	before := t.items(d.ctx, d.im)
	if err := o.changeACL(d.im, t, spec); err != nil || t.table == nil {
		return err
	}
	return o.changeColumnACLs(d.im, t, before, nil, spec)
}
