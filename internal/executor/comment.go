package executor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/storage"
)

const (
	pgDescriptionRelOID    = 2609
	pgShdescriptionRelOID  = 2396
	pgStatisticExtClassOID = 3381
	pgDatabaseClassOID     = 1262
	pgAuthidClassOID       = 1260
	pgTablespaceClassOID   = 1213
	pgEventTriggerClassOID = 3466
	pgSubscriptionClassOID = 6100
	pgPublicationClassOID  = 6104
	pgCastClassOID         = 2605
	pgTransformClassOID    = 3576
	pgAmClassOID           = 2601
)

// PGDescriptionColumnsPG18 mirrors FormData_pg_description.
func PGDescriptionColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "objoid", Type: catalog.Type{Name: "oid"}},
		{Name: "classoid", Type: catalog.Type{Name: "oid"}},
		{Name: "objsubid", Type: catalog.Type{Name: "int4"}},
		{Name: "description", Type: catalog.Type{Name: "text"}},
	}
}

// PGShdescriptionColumnsPG18 mirrors FormData_pg_shdescription.
func PGShdescriptionColumnsPG18() []catalog.Column {
	return slices.Delete(PGDescriptionColumnsPG18(), 2, 3)
}

// setComment is CreateComments and CreateSharedComments: the comment and its
// catalog row. An empty text removes both.
func setComment(ctx *Context, class, oid uint32, sub int32, text string) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	old, had := im.GetComment(class, oid, sub, commentDBOid(ctx))
	im.SetComment(class, oid, sub, text, commentDBOid(ctx))
	if !had && text == "" || had && old == text {
		return nil
	}
	return storeCommentRow(ctx, class, oid, sub, text)
}

func storeCommentRow(ctx *Context, class, oid uint32, sub int32, text string) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	shared := catalog.IsSharedCommentClass(class)
	rel := storage.RelFileNode{DBOid: tableCatalogHeapDBOid(ctx), RelOid: pgDescriptionRelOID, Fork: storage.MainFork}
	cols := PGDescriptionColumnsPG18()
	row := Row{NewIntDatum(int64(oid)), NewIntDatum(int64(class)), NewIntDatum(int64(sub)), NewStringDatum(text)}
	if shared {
		rel.DBOid, rel.RelOid = 0, pgShdescriptionRelOID
		cols, row = PGShdescriptionColumnsPG18(), slices.Delete(row, 2, 3)
	}
	stampCatalogRows(ctx, rel, ctx.Tx.XID, func(data []byte) bool {
		return len(data) >= 12 && binary.LittleEndian.Uint32(data) == oid && binary.LittleEndian.Uint32(data[4:]) == class &&
			(shared || int32(binary.LittleEndian.Uint32(data[8:])) == sub)
	})
	if text == "" {
		return nil
	}
	if _, err := writeHeapRowCanonical(ctx, rel, cols, row); err != nil {
		return fmt.Errorf("comment: %w", err)
	}
	return nil
}

// StoreCommentRows writes the rows of the comments that the database of ctx
// got from its template. It has initdb's own already.
func StoreCommentRows(ctx *Context) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	for _, r := range im.OwnComments(commentDBOid(ctx)) {
		if err := storeCommentRow(ctx, r.ClassOID, r.ObjOID, r.ObjSubID, r.Description); err != nil {
			return err
		}
	}
	return nil
}

// deleteCommentsOfDropped is DeleteComments for whatever the statement has
// dropped, with CASCADE too: the objects that are gone lose their comments.
func (o *ddlOp) deleteCommentsOfDropped() error {
	switch o.plan.Stmt.(type) {
	case *parser.DropTableStmt, *parser.DropIndexStmt, *parser.DropViewStmt, *parser.DropPublicationStmt, *parser.DropSubscriptionStmt,
		*parser.DropFunctionStmt, *parser.DropProcedureStmt, *parser.DropPolicyStmt, *parser.DropOwnedStmt, *parser.DropRuleStmt,
		*parser.DropTriggerStmt, *parser.DropCompatStmt, *parser.DropTablespaceStmt, *parser.DropTypeStmt, *parser.DropDomainStmt,
		*parser.AlterTableStmt, *parser.AlterDomainStmt:
	default:
		return nil
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	var exists *commentTargets
	for _, r := range im.CommentsForDB(commentDBOid(o.ctx)) {
		if r.ObjOID < catalog.FirstUserOID {
			continue
		}
		if exists == nil {
			d, err := o.foreignDDL()
			if err != nil {
				return err
			}
			exists = &commentTargets{d: d, pubSub: o.ctx.PubSub}
		}
		if exists.has(r) {
			continue
		}
		if err := setComment(o.ctx, r.ClassOID, r.ObjOID, r.ObjSubID, ""); err != nil {
			return err
		}
	}
	return nil
}

// commentTargets tells which objects with a comment still exist.
type commentTargets struct {
	d      *foreignDDL
	pubSub *catalog.PubSub
	subs   map[catalog.ObjectAddress]bool // the objects of relations and domains, on demand
}

func (c *commentTargets) has(r catalog.CommentRow) bool {
	im, db := c.d.im, c.d.dbOid
	switch r.ClassOID {
	case describeClassRelation:
		t, ok := im.LookupTableByOID(r.ObjOID, db)
		if !ok {
			if _, ok = im.LookupIndexByOID(r.ObjOID, db); !ok {
				ok = slices.ContainsFunc(im.AllCompositeTypes(), func(ct *catalog.CompositeType) bool { return ct.RelOID == r.ObjOID })
			}
			return ok
		}
		return int(r.ObjSubID) <= len(t.Columns)
	case 2606, 2620, 3256, 2618: // pg_constraint, pg_trigger, pg_policy, pg_rewrite
		if c.subs == nil {
			c.collect()
		}
		return c.subs[catalog.ObjectAddress{Class: r.ClassOID, OID: r.ObjOID}]
	case pgStatisticExtClassOID:
		_, ok := im.StatisticsByOID(r.ObjOID)
		return ok
	case 3456: // pg_collation
		return slices.ContainsFunc(im.ListUserCollationsForDBOid(db), func(u *catalog.UserCollation) bool { return u.OID == r.ObjOID })
	case pgConversionRelOID:
		return slices.ContainsFunc(im.ListUserConversionsForDBOid(db), func(u *catalog.UserConversion) bool { return u.OID == r.ObjOID })
	case pgOperatorRelOID, pgOpclassRelOID, pgOpfamilyRelOID, pgTSConfigRelOID, pgTSDictRelOID, pgProcRelOID,
		pgFdwRelOID, pgForeignServerRelOID, describeClassNamespace, pgTypeRelOID:
		return c.d.memberByAddress(catalog.ObjectAddress{Class: r.ClassOID, OID: r.ObjOID}) != nil
	case pgAuthidClassOID:
		_, ok := im.RoleNameAtOID(r.ObjOID)
		return ok
	case pgCastClassOID:
		return slices.ContainsFunc(im.ListCasts(db), func(x *catalog.Cast) bool { return x.OID == r.ObjOID })
	case pgTransformClassOID:
		return slices.ContainsFunc(im.ListTransforms(), func(x *catalog.Transform) bool { return x.OID == r.ObjOID })
	case pgAmClassOID:
		return slices.ContainsFunc(im.ListAccessMethods(), func(x *catalog.AccessMethod) bool { return x.OID == r.ObjOID })
	case pgEventTriggerClassOID:
		return slices.ContainsFunc(im.ListEventTriggers(), func(x *catalog.EventTrigger) bool { return x.OID == r.ObjOID })
	case pgPublicationClassOID:
		return c.pubSub == nil || slices.ContainsFunc(c.pubSub.PublicationsForDBOid(db), func(x *catalog.Publication) bool { return x.OID == r.ObjOID })
	case pgSubscriptionClassOID:
		return c.pubSub == nil || slices.ContainsFunc(c.pubSub.SubscriptionsForDBOid(db), func(x *catalog.Subscription) bool { return x.OID == r.ObjOID })
	}
	return true // its own DROP removes the comment
}

func (c *commentTargets) collect() {
	c.subs = map[catalog.ObjectAddress]bool{}
	add := func(class, oid uint32) { c.subs[catalog.ObjectAddress{Class: class, OID: oid}] = true }
	for _, t := range c.d.im.Relations(c.d.dbOid) {
		for _, x := range t.NamedChecks {
			add(2606, x.OID)
		}
		for _, x := range t.NotNullConstraints {
			add(2606, x.OID)
		}
		for _, x := range t.ForeignKeys {
			add(2606, x.OID)
		}
		for _, x := range t.Triggers {
			add(2620, x.OID)
		}
		for _, x := range t.Policies {
			add(3256, x.OID)
		}
		for _, x := range t.Rules {
			add(2618, x.OID)
		}
	}
	for _, i := range c.d.im.AllIndexes() {
		add(2606, i.OID)
	}
	for _, dom := range c.d.im.AllDomains() {
		add(2606, dom.NotNullOID)
		for _, x := range dom.Checks {
			add(2606, x.OID)
		}
	}
}

// commentOnNamed is COMMENT ON for the objects that a name alone, or a name
// and an access method, finds.
func (o *ddlOp) commentOnNamed(s *parser.CommentOnStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	im, name := d.im, s.ObjName.String()
	missing := func(kind string) error { return undefinedObject("%s \"%s\" does not exist", kind, name) }
	mustOwn := func(owner uint32) error {
		if d.owns(owner) {
			return nil
		}
		return notOwner(s.ObjKind, name)
	}
	var class, oid uint32
	switch s.ObjKind {
	case "database":
		var ok bool
		if oid, ok = im.ResolveDatabaseOid(name); !ok {
			// It may be that of a dump restored into a database of another name.
			o.ctx.AddWarningWithHint("3D000", fmt.Sprintf("database \"%s\" does not exist", name), "")
			return nil
		}
		class, err = pgDatabaseClassOID, mustOwn(im.DatabaseOwner(name))
		oid = catalog.PgDatabaseRowOid(oid)
	case "tablespace":
		var ok bool
		if oid, ok = im.LookupTablespaceOID(name); !ok {
			return missing("tablespace")
		}
		class, err = pgTablespaceClassOID, mustOwn(im.TablespaceOwner(name))
	case "role":
		var ok bool
		if oid, ok = im.RoleOID(name); !ok {
			return missing("role")
		}
		class, err = pgAuthidClassOID, o.ownsRole(d, oid, name)
	case "language":
		m := d.languageMember(strings.ToLower(name))
		if m == nil {
			return missing("language")
		}
		class, oid, err = pgLanguageRelOID, m.addr.OID, mustOwn(m.owner)
	case "event trigger":
		t, ok := im.LookupEventTrigger(name)
		if !ok || t == nil {
			return missing("event trigger")
		}
		class, oid, err = pgEventTriggerClassOID, t.OID, mustOwn(t.Owner)
	case "publication", "subscription":
		if o.ctx.PubSub == nil {
			return missing(s.ObjKind)
		}
		if s.ObjKind == "publication" {
			p, ok := o.ctx.PubSub.LookupPublication(name, d.dbOid)
			if !ok || p == nil {
				return missing("publication")
			}
			class, oid, err = pgPublicationClassOID, p.OID, mustOwn(p.Owner)
		} else {
			p, ok := o.ctx.PubSub.LookupSubscription(name, d.dbOid)
			if !ok || p == nil {
				return missing("subscription")
			}
			class, oid, err = pgSubscriptionClassOID, p.OID, mustOwn(p.Owner)
		}
	case "aggregate", "function", "procedure", "routine":
		m, rerr := o.namedRoutineOrAggregate(d, s.ObjKind, s.ObjName, s.Args)
		if rerr != nil {
			return rerr
		}
		class, oid, err = m.addr.Class, m.addr.OID, mustOwn(m.owner)
	case "operator", "operator class", "operator family", "text search configuration", "text search dictionary":
		m, merr := o.namedMember(d, s.ObjKind, s.ObjName, s.ArgTypes, s.UsingMethod)
		if merr != nil {
			return merr
		}
		class, oid, err = m.addr.Class, m.addr.OID, mustOwn(m.owner)
	case "transform":
		tf := im.LookupTransform(s.CastSource, s.UsingMethod)
		if d.languageMember(s.UsingMethod) == nil {
			return undefinedObject("language \"%s\" does not exist", s.UsingMethod)
		}
		if tf == nil {
			return undefinedObject("transform for type %s language \"%s\" does not exist", pgFormatTypeName(s.CastSource), s.UsingMethod)
		}
		if ok, typ := (&ddlPermissions{o: o, d: d}).ownsType(s.CastSource); !ok {
			err = notOwner("type", typ)
		}
		class, oid = pgTransformClassOID, tf.OID
	case "text search parser", "text search template":
		// The only ones are the built-in ones, which no catalog of goopg lists.
		return missing(s.ObjKind)
	}
	if err != nil {
		return err
	}
	return setComment(o.ctx, class, oid, 0, s.Description)
}

// namedMember finds the object that a name, with operand types or an access
// method, stands for.
func (o *ddlOp) namedMember(d *foreignDDL, kind string, name parser.ObjectName, args []string, method string) (*memberObject, error) {
	m, _, err := o.namedMembers(d, &parser.DropCompatStmt{ObjType: kind, Names: []parser.ObjectName{name}, ArgTypes: args, UsingMethod: method}, true)
	if err != nil {
		return nil, err
	}
	return m[0], nil
}

// namedRoutineOrAggregate is LookupFuncWithArgs.
func (o *ddlOp) namedRoutineOrAggregate(d *foreignDDL, kind string, name parser.ObjectName, args []parser.FunctionArg) (*memberObject, error) {
	if kind != "procedure" {
		if a, ok := d.im.LookupUserAggregateByName(name.Name); ok {
			if m := d.aggregateMember(a); name.Schema == "" || name.Schema == m.schema {
				return m, nil
			}
		}
		if kind == "aggregate" {
			sig := commentOnFuncSig(&parser.CommentOnStmt{ObjName: name, Args: args})
			if m, _ := o.namedRoutine(d, "routine", name, args, false); m != nil {
				return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("function %s is not an aggregate", sig)}
			}
			if len(args) == 0 {
				sig = name.String() + "(*)"
			}
			return nil, &ExecError{Code: "42883", Message: fmt.Sprintf("aggregate %s does not exist", sig)}
		}
	}
	m, err := o.namedRoutine(d, kind, name, args, true)
	if x := new(ExecError); kind == "routine" && errors.As(err, &x) {
		x.Message = strings.Replace(x.Message, "routine", "function", 1) // LookupFuncWithArgs
	}
	return m, err
}

// ownsRole is check_object_ownership for a role: those with CREATEROLE and the
// admin option on it own it, and only superusers own a superuser.
func (o *ddlOp) ownsRole(d *foreignDDL, role uint32, name string) error {
	denied := func(format string, args ...any) error {
		return &ExecError{Code: "42501", Message: "permission denied",
			Detail: fmt.Sprintf("The current user must have the "+format+".", args...)}
	}
	attrs, _ := d.im.LookupRoleAttrs(d.im.RoleNameForOID(d.role))
	switch {
	case d.im.IsSuperuser(d.role):
		return nil
	case d.im.IsSuperuser(role):
		return denied("%s attribute", "SUPERUSER")
	case !attrs.CreateRole:
		return denied("%s attribute", "CREATEROLE")
	case !d.im.IsAdminOfRole(d.role, role):
		return denied("%s option on role \"%s\"", "ADMIN", name)
	}
	return nil
}

// builtinCommentTarget finds an object of initdb in pg_catalog, which most of
// goopg's registries leave out.
func (o *ddlOp) builtinCommentTarget(s *parser.CommentOnStmt) (class, oid uint32, ok bool) {
	if s.ObjName.Schema != "" && s.ObjName.Schema != "pg_catalog" {
		return 0, 0, false
	}
	typeOID := func(name string) uint32 {
		name = strings.TrimPrefix(name, "pg_catalog.")
		oid, ok := catalog.BuiltinTypnameOID(name)
		if !ok {
			oid, _ = catalog.BuiltinTypeOIDByFormatName(pgFormatTypeName(name))
		}
		return oid
	}
	name := s.ObjName.Name
	switch s.ObjKind {
	case "access method":
		class, oid = pgAmClassOID, catalog.AccessMethodOIDByName(name)
	case "aggregate", "function", "routine":
		args := make([]catalog.Type, len(s.Args))
		for i, a := range s.Args {
			args[i] = catalog.Type{Name: routineArgTypeName(a.Type)}
		}
		class = pgProcRelOID
		oid, _, _ = builtinFunctionOID(s.ObjName, args, s.Args != nil, 0)
	case "cast":
		class, oid = pgCastClassOID, catalog.BuiltinCastOID(typeOID(s.CastSource), typeOID(s.CastTarget))
	case "operator":
		if len(s.ArgTypes) != 2 {
			return 0, 0, false
		}
		var l uint32
		if s.ArgTypes[0] != "" {
			l = typeOID(s.ArgTypes[0])
		}
		r := typeOID(s.ArgTypes[1])
		class = pgOperatorRelOID
		for _, e := range catalog.BuiltinOperatorsByName(name) {
			if e.LeftType == l && e.RightType == r {
				oid = e.OID
			}
		}
	case "operator class":
		class, oid = pgOpclassRelOID, catalog.BuiltinOpclassOID(name, catalog.AccessMethodOIDByName(s.UsingMethod))
	case "operator family":
		class, oid = pgOpfamilyRelOID, catalog.BuiltinOpfamilyOID(name, catalog.AccessMethodOIDByName(s.UsingMethod))
	case "type":
		class, oid = pgTypeRelOID, typeOID(name)
	case "collation":
		d, err := regIdentifierInput(NewStringDatum("pg_catalog."+sqlkeywords.QuoteIdentifier(name)), "regcollation", o.ctx, 0)
		if err == nil && d.Kind == KindInt && d.Int > 0 && d.Int < int64(catalog.FirstUserOID) {
			class, oid = 3456, uint32(d.Int)
		}
	}
	return class, oid, oid != 0
}

func (o *ddlOp) tableKindWord(t *catalog.Table) string {
	im, _ := underlyingInMemory(o.ctx.Catalog)
	return (&foreignDDL{im: im}).tableMember(t).kind
}

// commentRelation is get_relation_by_qualified_name.
func (o *ddlOp) commentRelation(s *parser.CommentOnStmt) (uint32, error) {
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	if t, ok := o.lookupTableWithSearch(s.ObjName); ok && t != nil {
		if kind := o.tableKindWord(t); kind != s.ObjKind {
			return 0, notOfKind(s.ObjName.Name, s.ObjKind)
		}
		return t.OID, nil
	}
	idx, ok := o.ctx.Catalog.LookupIndex(s.ObjName, db)
	if !ok {
		idx, ok = o.lookupIndexWithSearch(s.ObjName)
	}
	if !ok || idx == nil {
		return 0, &ExecError{Code: "42P01", Pos: s.Pos(), Message: fmt.Sprintf("relation \"%s\" does not exist", s.ObjName.String())}
	}
	if s.ObjKind != "index" {
		return 0, notOfKind(s.ObjName.Name, s.ObjKind)
	}
	return idx.OID, nil
}

func notOfKind(name, kind string) error {
	article := "a"
	if kind == "index" {
		article = "an"
	}
	return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not %s %s", name, article, kind)}
}
