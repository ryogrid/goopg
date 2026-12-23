package executor

import (
	"errors"
	"sort"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// DropSessionTempRelations is RemoveTempRelations (namespace.c): it drops the
// relations in the session's temporary namespace, and the routines that use
// their rowtypes, in the transaction of ctx. DISCARD TEMP and the end of a
// session call it. The namespace itself stays.
//
// The drops are those of DROP TABLE and its siblings: an entry removed from
// the catalog alone leaves its catalog rows, files and sequences behind.
func DropSessionTempRelations(ctx *Context) error {
	defer recordCatalogChanges(ctx, false)()
	im, ok := ctx.Catalog.(*catalog.InMemory)
	owner := sessionTempOwner(ctx)
	if !ok || owner == "" {
		return nil
	}
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	rels := im.SessionTempRelations(owner, dbOid)
	if len(rels) == 0 {
		return nil
	}
	// PERFORM_DELETION_QUIETLY: no "drop cascades to".
	notices := len(ctx.Notices)
	defer func() {
		if len(ctx.Notices) > notices {
			ctx.Notices = ctx.Notices[:notices]
		}
	}()
	// dependency.c deletes newer objects first.
	sort.Slice(rels, func(i, j int) bool { return rels[i].OID > rels[j].OID })
	o := &ddlOp{ctx: ctx}
	var errs []error
	rowtypes := map[string]uint32{}
	for _, t := range rels {
		if cur, ok := im.LookupTableByOID(t.OID, dbOid); !ok || cur != t {
			continue // went with a table, as its sequence or view
		}
		name := parser.ObjectName{Schema: t.Schema, Name: t.Name}
		var err error
		switch {
		case t.IsSequence:
			seq := sequenceName(t)
			saveSequences(ctx, false, dbOid, seq)
			DropSequence(seq, dbOid)
			o.dropOwnedSequenceRelation(seq)
		case t.View != nil && !t.IsMatView:
			rowtypes[strings.ToLower(t.Name)] = t.OID
			err = o.execDropOneView(name, true, parser.DropCascade, 0, map[string]bool{})
		default:
			rowtypes[strings.ToLower(t.Name)] = t.OID
			err = o.dropTableByRef(name, t, false)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	dropRowtypeRoutines(ctx, im, rowtypes, dbOid)
	if ctx.OnCommitDDL != nil {
		ctx.OnCommitDDL() // plans of these relations
	}
	return errors.Join(errs...)
}

// dropRowtypeRoutines drops the routines that use the rowtype of a dropped
// temporary relation (name to OID). Without a pg_depend entry the type is
// known by name only: a routine older than the relation, or one whose name
// means another type as well, stays.
func dropRowtypeRoutines(ctx *Context, im *catalog.InMemory, rowtypes map[string]uint32, dbOid uint32) {
	rs := routineRegistry(ctx)
	if rs == nil {
		return
	}
	for name := range rowtypes {
		_, relation := im.LookupTable(parser.ObjectName{Name: name}, dbOid)
		if relation || isBuiltinTypeName(name) || isKnownUserType(im, name) {
			delete(rowtypes, name)
		}
	}
	sess, _ := ctx.Session.(*BasicSession)
	for name, relOID := range rowtypes {
		for _, r := range rs.RoutinesReferencingTypes([]string{name}, dbOid) {
			switch {
			case r.OID < relOID:
			case sess != nil && sess.InExplicitTransaction():
				sess.AddDeferredRoutineDrop(DeferredRoutineDrop{Routine: r, SavepointDepth: sess.SavepointDepth()})
			default:
				removeRoutine(ctx, r)
			}
		}
	}
}

// applyPendingTempDrop drops at once the temporary table of this name that the
// transaction has dropped already: its removal waits for the commit, which
// would find the table created now under the name.
func (o *ddlOp) applyPendingTempDrop(name parser.ObjectName) error {
	sess, ok := o.ctx.Session.(*BasicSession)
	if !ok {
		return nil
	}
	tbl, ok := o.ctx.Catalog.LookupTable(name, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	if !ok || !tbl.Temp {
		return nil
	}
	for i, d := range sess.pendingTableDrops {
		if d.Table == tbl {
			sess.pendingTableDrops = append(sess.pendingTableDrops[:i:i], sess.pendingTableDrops[i+1:]...)
			return o.dropTableByRefImmediate(d.Name, tbl)
		}
	}
	return nil
}

// tempSchema is the session's temporary schema, which exists afterwards
// (AccessTempTableNamespace). Without a session identity, in tests, it is "".
func (o *ddlOp) tempSchema() string {
	owner := sessionTempOwner(o.ctx)
	if im, ok := underlyingInMemory(o.ctx.Catalog); ok {
		im.EnsureTempNamespace(owner)
	}
	return catalog.TempSchemaName(owner)
}

// checkTempSchema refuses a temporary relation in another schema
// (RangeVarAdjustRelationPersistence).
func (o *ddlOp) checkTempSchema(name parser.ObjectName, pos int) error {
	if name.Schema == "" || o.isOwnTempSchema(name.Schema) {
		return nil
	}
	return &ExecError{Code: "42P16", Pos: pos, Message: "cannot create temporary relation in non-temporary schema"}
}

// isOwnTempSchema reports a schema name that means the session's temporary
// schema.
func (o *ddlOp) isOwnTempSchema(schema string) bool { return isOwnTempSchema(o.ctx, schema) }

func isOwnTempSchema(ctx *Context, schema string) bool {
	return schema == "pg_temp" || schema != "" && schema == catalog.TempSchemaName(sessionTempOwner(ctx))
}

// creationName is name for a relation to be made. With pg_temp first on the
// search path, one without a schema is made there.
func (o *ddlOp) creationName(name parser.ObjectName) parser.ObjectName {
	if name.Schema == "" && o.isOwnTempSchema(currentWritableSchema(o.ctx)) {
		name.Schema = "pg_temp"
	}
	return name
}

// explicitSchema is schema, or public for the "" the catalog stores for it, in
// a session with temporary relations: there a name without a schema means one
// of those first (catalog.ExplicitName).
func (o *ddlOp) explicitSchema(schema string) string {
	if schema != "" {
		return schema
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || im.TempNamespaceOID(sessionTempOwner(o.ctx)) == 0 {
		return ""
	}
	return "public"
}
