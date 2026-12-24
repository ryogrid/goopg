package executor

import (
	"errors"
	"slices"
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
	errs = append(errs, o.dropTempRoutines(im, owner))
	if ctx.OnCommitDDL != nil {
		ctx.OnCommitDDL() // plans of these relations
	}
	return errors.Join(errs...)
}

// dropTempRoutines drops the routines of the session's temporary schema and
// what depends on them. The types, operators and aggregates there have no rows
// and nothing permanent depends on them: catalog.DropSessionTempObjects takes
// them from memory.
func (o *ddlOp) dropTempRoutines(im *catalog.InMemory, owner string) error {
	schema := catalog.TempSchemaName(owner)
	rs := routineRegistry(o.ctx)
	if rs == nil || im.TempNamespaceOID(owner) == 0 {
		return nil
	}
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	for _, a := range im.SessionTempObjects(owner) {
		d.forget(a.Class, a.OID) // comments have rows
	}
	var roots []*dropObject
	for _, r := range rs.List() {
		if r.Schema == schema {
			d.forget(pgProcRelOID, r.OID)
			roots = append(roots, d.dropFunctionObject(o, r))
		}
	}
	if len(roots) == 0 {
		return nil
	}
	return o.performDeletions(roots, parser.DropCascade)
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

// refuseTempSchema refuses a new object of a kind that goopg cannot keep to
// one session: it would become a permanent one.
func refuseTempSchema(kinds, schema string) error {
	if !isTempSchemaName(schema) {
		return nil
	}
	return &ExecError{Code: "0A000", Message: kinds + " in a temporary schema are not supported"}
}

// refuseTempFunction refuses a permanent object that calls a temporary
// function: PostgreSQL drops the object together with the function when the
// session ends, which goopg could not do after a crash.
func (o *ddlOp) refuseTempFunction(kind, schema string, fn parser.ObjectName) error {
	if !isTempSchemaName(fn.Schema) || isTempSchemaName(schema) {
		return nil
	}
	return &ExecError{Code: "0A000", Message: "a permanent " + kind + " cannot use the temporary function " + fn.String()}
}

// refuseTempCast refuses a cast of a temporary type or by a temporary function.
// A cast has no schema, so that all sessions would use it.
func (o *ddlOp) refuseTempCast(im *catalog.InMemory, s *parser.CompatNoopStmt) error {
	temp := isTempSchemaName(s.CastFuncName.Schema)
	for _, t := range s.ArgTypes {
		temp = temp || o.isTempType(im, t)
	}
	if !temp {
		return nil
	}
	return &ExecError{Code: "0A000", Message: "casts of a temporary type or by a temporary function are not supported"}
}

// refuseTempRefs refuses expressions of a permanent object that name a function,
// an operator or a type of a temporary schema. PostgreSQL drops such an object
// at the end of the session. goopg stores the text: in another session pg_temp
// is another schema, whose function anybody can write.
func (o *ddlOp) refuseTempRefs(im *catalog.InMemory, stmt parser.Stmt) error {
	if im.OwnTempSchema() == "" {
		return nil
	}
	kind, temp := "", false
	on := func(k string, table parser.ObjectName) {
		tbl, ok := o.lookupTableWithSearch(table)
		kind, temp = k, !ok || tbl.Temp
	}
	switch s := stmt.(type) {
	case *parser.CreateTableStmt:
		kind, temp = "table", s.Temporary || isTempSchemaName(s.Name.Schema) || s.SelectSource != nil
	case *parser.CreateViewStmt:
		kind, temp = "view", s.Temporary || isTempSchemaName(s.Name.Schema)
	case *parser.CreateMatViewStmt:
		kind = "materialized view"
	case *parser.CreateDomainStmt:
		kind, temp = "domain", isTempSchemaName(s.Schema)
	case *parser.AlterDomainStmt:
		kind, temp = "domain", isTempSchemaName(s.Schema) || o.isTempType(im, s.Name)
	case *parser.CreatePublicationStmt:
		kind = "publication"
	case *parser.CreateIndexStmt:
		on("index", s.Table)
	case *parser.CreateTriggerStmt:
		on("trigger", s.Table)
	case *parser.CreateRuleStmt:
		on("rule", s.Table)
	case *parser.CreatePolicyStmt:
		on("policy", s.Table)
	case *parser.CreateStatisticsStmt:
		on("statistics object", s.FromTable)
	case *parser.AlterTableStmt:
		on("table", s.Name)
	}
	if kind == "" || temp {
		return nil
	}
	stmts := []parser.Stmt{stmt}
	texts := expressionTexts(stmt)
	if s, ok := stmt.(*parser.CreateTableStmt); ok {
		for _, item := range s.BodyOrder {
			if err := o.refuseTempLike(im, s, item, &stmts, &texts); err != nil {
				return err
			}
		}
	}
	for _, text := range texts {
		if q, err := parser.Parse("SELECT " + text); err == nil {
			stmts = append(stmts, q...)
		}
	}
	var refs []parser.ObjectName
	for _, stmt := range stmts {
		refs = append(refs, parser.SchemaRefs(stmt)...)
		for name := range parser.BareNames(stmt) {
			refs = append(refs, parser.ObjectName{Name: name})
		}
	}
	var found *parser.ObjectName
	for i, ref := range refs {
		if oid, stored := catalog.StoredOID(ref.Schema); stored {
			// From an expression that LIKE copies.
			if r := im.Routines().LookupByOID(oid); r != nil && o.isOwnTempSchema(r.Schema) && found == nil {
				found = &parser.ObjectName{Schema: "pg_temp", Name: r.Name}
			}
			continue
		}
		if tbl, ok := o.lookupTableWithSearch(ref); ok {
			if tbl.Temp && kind == "view" {
				return nil // the view is a temporary one
			}
			continue
		}
		if found == nil && (o.isOwnTempSchema(ref.Schema) || ref.Schema == "" && o.isTempType(im, ref.Name)) {
			found = &refs[i]
		}
	}
	if found == nil {
		return nil
	}
	return &ExecError{Code: "0A000", Message: "a permanent " + kind + " cannot use " + found.String() + " of a temporary schema"}
}

// refuseTempLike adds what item of the table body, if it is LIKE of a temporary
// table, copies from it.
func (o *ddlOp) refuseTempLike(im *catalog.InMemory, s *parser.CreateTableStmt, item string, stmts *[]parser.Stmt, texts *[]string) error {
	for _, name := range s.LikeTables {
		key := "@@LIKE:" + name.String()
		src, ok := o.lookupTableWithSearch(name)
		if !ok || !src.Temp || item != key && !strings.HasPrefix(item, key+":") {
			continue
		}
		expr := func(e parser.Expr) {
			if e != nil {
				*stmts = append(*stmts, &parser.AlterTableStmt{Actions: []parser.AlterTableAction{{DefaultExpr: e}}})
			}
		}
		for i := range src.Columns {
			c := &src.Columns[i]
			if err := o.checkTypeFor(false, c.Type.Name); err != nil {
				return err
			}
			if strings.Contains(item, ":+defaults") {
				expr(c.DefaultExpr)
			}
			if strings.Contains(item, ":+generated") && c.GeneratedExpr != "" {
				*texts = append(*texts, c.GeneratedExpr)
			}
		}
		if strings.Contains(item, ":+constraints") {
			*texts = append(*texts, src.CheckConstraints...)
		}
		if strings.Contains(item, ":+indexes") {
			for _, idx := range im.IndexesOnTable(src, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
				for _, e := range idx.ColExprs {
					if e != nil {
						expr(*e)
					}
				}
				expr(idx.Predicate)
			}
		}
	}
	return nil
}

// expressionTexts are the expressions that a statement has as a text.
func expressionTexts(stmt parser.Stmt) (texts []string) {
	add := func(text string) {
		if text != "" {
			texts = append(texts, text)
		}
	}
	column := func(c *parser.ColumnDef) {
		add(c.CheckExpr)
		add(c.GeneratedExpr)
	}
	switch s := stmt.(type) {
	case *parser.CreateTableStmt:
		for i := range s.Columns {
			column(&s.Columns[i])
		}
		for _, c := range s.TableChecks {
			add(c)
		}
		for _, c := range s.TableNamedChecks {
			add(c.Expr)
		}
	case *parser.AlterTableStmt:
		for i := range s.Actions {
			add(s.Actions[i].CheckExpr)
			column(&s.Actions[i].Column)
		}
	case *parser.CreateDomainStmt:
		for _, c := range s.Checks {
			add(c.Expr)
		}
	case *parser.AlterDomainStmt:
		add(s.CheckExpr)
	}
	return texts
}

// refuseTempTypeName refuses the name of a permanent type for a temporary one
// (catalog.HasPermanentType).
func (o *ddlOp) refuseTempTypeName(schema, name string) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || !isTempSchemaName(schema) || !im.HasPermanentType(name, o.ctx.CurrentDatabaseOid) {
		return nil
	}
	return &ExecError{Code: "0A000", Message: "a temporary type cannot have the name of the permanent type " + name}
}

// checkTypeFor checks a type that a new object uses: the right to use it, and
// for a permanent object (temp is false) that it is not a temporary type.
// PostgreSQL allows that one and drops the object, or its column, when the
// session ends; goopg does not write a temporary type to the catalogs, and
// after a crash nothing could read such a table.
func (o *ddlOp) checkTypeFor(temp bool, name string) error {
	if err := checkTypeUsage(o.ctx, name); err != nil || temp {
		return err
	}
	if im, ok := underlyingInMemory(o.ctx.Catalog); ok && o.isTempType(im, name) {
		return &ExecError{Code: "0A000", Message: "a permanent object cannot use the temporary type " + name}
	}
	return nil
}

// isTempType reports a type name that means a type of a temporary schema.
func (o *ddlOp) isTempType(im *catalog.InMemory, name string) bool {
	bare, _ := depTypeRef(name)
	if schema, _, ok := strings.Cut(name, "."); ok && !isTempSchemaName(strings.Trim(schema, `"`)) {
		return false
	}
	db := o.ctx.CurrentDatabaseOid
	if et, ok := im.LookupEnum(bare, db); ok && et.TempOwner != "" {
		return true
	}
	if d, ok := im.LookupDomain(bare, db); ok && d.TempOwner != "" {
		return true
	}
	if ct := im.LookupCompositeType(bare, db); ct != nil && ct.TempOwner != "" {
		return true
	}
	if rt, ok := im.LookupRangeType(bare, db); ok && rt.TempOwner != "" {
		return true
	}
	rt, ok := im.LookupRangeTypeByMultirangeName(bare, db)
	return ok && rt.TempOwner != ""
}

// refuseTempMove is CheckSetNamespace for one of the two schemas.
func refuseTempMove(schema string) error {
	if isTempSchemaName(schema) {
		return &ExecError{Code: "0A000", Message: "cannot move objects into or out of temporary schemas"}
	}
	return nil
}

// functionPath is the search path for functions and operators, which are not
// looked for in a temporary schema.
func functionPath(ctx *Context) []string {
	return slices.DeleteFunc(slices.Clone(searchPathSchemas(ctx)), isTempSchemaName)
}

// realTempSchema replaces pg_temp by the name of the session's temporary schema
// when that exists.
func realTempSchema(ctx *Context, schema string) string {
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		return im.RealSchemaName(schema)
	}
	return schema
}

// ownTempSchema is the session's temporary schema, "" when it has none.
func ownTempSchema(ctx *Context) string {
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		return im.OwnTempSchema()
	}
	return ""
}
